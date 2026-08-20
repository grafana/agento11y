package local

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// A readView keeps the conversation revisions and the generations decoded on
// cache misses in the same snapshot. A nil transaction selects JSONL.
type readView struct {
	*Storage
	ctx   context.Context
	tx    *sql.Tx
	files []conversationFile
}

func (s *Storage) beginRead(ctx context.Context) (*readView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ready, err := s.sqliteReadsReady()
	if err != nil {
		return nil, err
	}
	v := &readView{Storage: s, ctx: ctx}
	if ready {
		// modernc starts a deferred transaction for read-only requests even
		// when writers use _txlock=immediate.
		v.tx, err = s.sql.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
	}
	return v, nil
}

func (v *readView) close() {
	if v.tx != nil {
		_ = v.tx.Rollback()
	}
}

const sqlFileQuery = `SELECT conv_id, sort_activity, activity, summary_revision, raw_bytes, COALESCE(skipped, 0)
	FROM conversation LEFT JOIN migrated_file USING (conv_id)`

// A file with no readable records has no conversation row. Replay still
// counts the skipped lines, and the list total counts the file.
const unlistedMigratedFiles = `FROM migrated_file m WHERE NOT EXISTS (SELECT 1 FROM conversation c WHERE c.conv_id = m.conv_id)`

func (v *readView) queryConversationFiles() ([]conversationFile, error) {
	if v.files != nil {
		return v.files, nil
	}
	if v.tx == nil {
		files, err := v.conversationFiles()
		if err != nil {
			return nil, err
		}
		v.summaries.prune(files)
		v.files = files
		return files, nil
	}
	rows, err := v.tx.QueryContext(v.ctx, sqlFileQuery+`
		UNION ALL SELECT conv_id, NULL, NULL, '', 0, skipped `+unlistedMigratedFiles+`
		ORDER BY sort_activity DESC, conv_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := []conversationFile{}
	for rows.Next() {
		file, err := scanSQLFile(rows)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	v.sqlSummaries.prune(files)
	v.summaries.prune(nil)
	v.files = files
	return files, nil
}

func scanSQLFile(row interface{ Scan(...any) error }) (conversationFile, error) {
	f := conversationFile{sql: true}
	var order, activity sql.NullTime
	if err := row.Scan(&f.id, &order, &activity, &f.revision, &f.size, &f.skipped); err != nil {
		return conversationFile{}, err
	}
	f.modTime, f.activity = order.Time, activity.Time
	return f, nil
}

func (v *readView) conversationFileByID(id string) (conversationFile, bool, error) {
	if v.tx != nil {
		f, err := scanSQLFile(v.tx.QueryRowContext(v.ctx, sqlFileQuery+` WHERE conv_id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return conversationFile{}, false, nil
		}
		return f, err == nil, err
	}
	path := filepath.Join(v.dir, ConversationsDir, id+".jsonl")
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return conversationFile{}, false, nil
	}
	return conversationFile{id: id, path: path, size: info.Size(), modTime: info.ModTime()}, true, nil
}

// reserve lets replay charge its byte budget only on a cache miss.
func (v *readView) summaryEntryContext(ctx context.Context, f conversationFile, reserve func() error) (*fileSummary, error) {
	if v.tx == nil {
		return v.summaries.getContext(ctx, f, reserve)
	}
	return v.sqlSummaries.getWithDecoder(ctx, f, reserve, v.decodeSQLSummary)
}

// decodeSQLSummary folds the columns and projection the write path stored,
// so a cold summary does not inflate or decode the raw records.
func (v *readView) decodeSQLSummary(ctx context.Context, f conversationFile) (*fileSummary, error) {
	return decodeConversationSummary(f, func(visit func(summaryRow)) (int, error) {
		rows, err := v.tx.QueryContext(ctx, `SELECT rowid, gen_time, provider, projection, activity, started_at, agent, model,
			in_tok, out_tok, total_tok, fresh_input, cache_read, cache_write, output, reasoning,
			call_error, title, workspace, branch, repo, captured_at, is_subagent
			FROM generation WHERE conv_id = ? ORDER BY rowid`, f.id)
		if err != nil {
			return f.skipped, err
		}
		defer rows.Close()
		for rows.Next() {
			var r summaryRow
			var projection sql.RawBytes
			if err := rows.Scan(&r.record, &r.timestamp, &r.provider, &projection, &r.Activity, &r.StartedAt, &r.Agent, &r.Model,
				&r.InputTokens, &r.OutputTokens, &r.TotalTokens, &r.FreshInput, &r.CacheRead, &r.CacheWrite, &r.Output, &r.Reasoning,
				&r.CallError, &r.Title, &r.Workspace, &r.Branch, &r.Repo, &r.CapturedAt, &r.IsSubagent); err != nil {
				return f.skipped, err
			}
			if err := json.Unmarshal(projection, &r.summaryProjection); err != nil || r.Invalid {
				return f.skipped, fmt.Errorf("local sqlite: invalid generation record %d", r.record)
			}
			if err := ctx.Err(); err != nil {
				return f.skipped, err
			}
			visit(r)
		}
		return f.skipped, rows.Err()
	})
}

// Row order preserves the first position of a re-exported generation. Tool
// results can refer to calls in an earlier generation.
func (v *readView) scanSQLRecords(ctx context.Context, id string, visit func(int, []byte) error) error {
	rows, err := v.tx.QueryContext(ctx, `SELECT rowid, raw_codec, raw FROM generation WHERE conv_id = ? ORDER BY rowid`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	var rowID int
	var codec string
	var stored sql.RawBytes
	for rows.Next() {
		if err := rows.Scan(&rowID, &codec, &stored); err != nil {
			return err
		}
		line, err := decodeSQLRaw(codec, stored)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(rowID, line); err != nil {
			return err
		}
	}
	return rows.Err()
}
