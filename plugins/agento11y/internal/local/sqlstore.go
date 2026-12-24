package local

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/chatstore"
	"modernc.org/sqlite"
)

const (
	DatabaseFile   = "conversations.db"
	sqlInBatchSize = 500

	schemaVersionKey = "schema_version"
	// Version 1 used a global generation ID and stored only the inner generation.
	// Version 2 had no summary projection, so summaries decoded every raw record.
	// Version 3 had no Replay records.
	sqlSchemaVersion = "4"
	replayFormatKey  = "replay_record_format"
)

const replaySchema = `
CREATE TABLE replay_record (
	rowid INTEGER PRIMARY KEY, conv_id TEXT NOT NULL, digest BLOB NOT NULL,
	record_bytes INTEGER NOT NULL, codec TEXT NOT NULL, record BLOB
);`

const sqlSchema = `
CREATE TABLE meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE migrated_file (
	conv_id TEXT PRIMARY KEY, size INTEGER NOT NULL, mtime INTEGER NOT NULL,
	digest BLOB NOT NULL, skipped INTEGER NOT NULL, conflicts INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE conversation (
	conv_id TEXT PRIMARY KEY, title TEXT NOT NULL,
	activity DATETIME NOT NULL, sort_activity DATETIME NOT NULL, started_at DATETIME NOT NULL,
	calls INTEGER NOT NULL, in_tok INTEGER NOT NULL, out_tok INTEGER NOT NULL, total_tok INTEGER NOT NULL,
	fresh_input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL,
	output INTEGER NOT NULL, reasoning INTEGER NOT NULL,
	agents TEXT NOT NULL, models TEXT NOT NULL, status TEXT NOT NULL,
	workspace TEXT NOT NULL, branch TEXT NOT NULL, repo TEXT NOT NULL, subagents INTEGER NOT NULL,
	last_capture_at DATETIME NOT NULL, summary_revision TEXT NOT NULL, raw_bytes INTEGER NOT NULL
);
CREATE INDEX idx_conversation_activity ON conversation(sort_activity DESC, conv_id);
CREATE TABLE generation (
	rowid INTEGER PRIMARY KEY, conv_id TEXT NOT NULL, gen_id TEXT, received_at TEXT NOT NULL,
	activity DATETIME NOT NULL, started_at DATETIME NOT NULL, completed_at DATETIME NOT NULL, point_ns INTEGER,
	agent TEXT NOT NULL, model TEXT NOT NULL, provider TEXT NOT NULL,
	in_tok INTEGER NOT NULL, out_tok INTEGER NOT NULL, total_tok INTEGER NOT NULL,
	fresh_input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL,
	output INTEGER NOT NULL, reasoning INTEGER NOT NULL, call_error TEXT NOT NULL, title TEXT NOT NULL,
	workspace TEXT NOT NULL, branch TEXT NOT NULL, repo TEXT NOT NULL,
	captured_at DATETIME NOT NULL, is_subagent INTEGER NOT NULL, gen_time DATETIME NOT NULL, projection BLOB NOT NULL,
	raw_bytes INTEGER NOT NULL, raw_codec TEXT NOT NULL, body TEXT NOT NULL, raw BLOB NOT NULL,
	UNIQUE(conv_id, gen_id)
);
-- Holds every column a summary or a totals recompute reads, so those reads
-- skip the table pages and the transcript overflow pages.
CREATE INDEX idx_generation_conversation ON generation(conv_id, rowid, gen_time, provider, projection, activity, started_at,
	agent, model, in_tok, out_tok, total_tok, fresh_input, cache_read, cache_write, output, reasoning,
	call_error, title, workspace, branch, repo, captured_at, is_subagent, raw_bytes);
-- Covers the token chart query, so it does not read the wide generation rows.
CREATE INDEX idx_generation_point ON generation(point_ns, model, provider, fresh_input, cache_read, cache_write, output, reasoning, conv_id);
CREATE VIRTUAL TABLE gen_fts USING fts5(
	gen_id UNINDEXED, conv_id UNINDEXED, body,
	content='', contentless_unindexed=1, contentless_delete=1, tokenize='unicode61'
);` + replaySchema

type sqlConversation struct {
	conversationTotals
	ConvID         string
	SortActivity   time.Time
	Agents, Models string
	Revision       string
	RawBytes       int64
}

const conversationColumns = `conv_id, title, activity, sort_activity, started_at,
	calls, in_tok, out_tok, total_tok, fresh_input, cache_read, cache_write, output, reasoning,
	agents, models, status, workspace, branch, repo, subagents, last_capture_at, summary_revision, raw_bytes`

func scanSQLConversation(row interface{ Scan(...any) error }) (sqlConversation, error) {
	var c sqlConversation
	err := row.Scan(&c.ConvID, &c.Title, &c.Activity, &c.SortActivity, &c.StartedAt,
		&c.Calls, &c.InputTokens, &c.OutputTokens, &c.TotalTokens, &c.FreshInput, &c.CacheRead, &c.CacheWrite, &c.Output, &c.Reasoning,
		&c.Agents, &c.Models, &c.Status, &c.Workspace, &c.Branch, &c.Repo, &c.Subagents, &c.LastCaptureAt, &c.Revision, &c.RawBytes)
	return c, err
}

type sqlGeneration struct {
	generationStats
	RowID       int64
	ConvID      string
	GenID       *string
	ReceivedAt  string
	CompletedAt time.Time
	PointNS     *int64
	Provider    string
	GenTime     time.Time
	Projection  []byte
	RawBytes    int64
	RawCodec    string
	Body        string
	Raw         []byte
	Replay      *sqlReplayRecord
}

type sqlReplayRecord struct {
	digest [sha256.Size]byte
	size   int
	data   []byte
}

type sqlStore struct {
	db      *sql.DB
	writeMu sync.Mutex
}

const sqlOptions = "?_busy_timeout=5000&_time_format=sqlite&_timezone=UTC"

// A read-only SQLite connection still needs the WAL and shared memory files.
// Keep them when the last writer closes so a reader need not create them.
// immutable=1 would ignore commits in a live writer's WAL.
type walConnector struct{ driver.Connector }

func (c walConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.(sqlite.FileControl).FileControlPersistWAL("main", 1); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func openSQLStore(dir string, logger *log.Logger) (*sqlStore, error) {
	// Check the version before changing the journal mode or opening a writer
	// that could checkpoint a database from another build.
	existing, err := openSQLStoreReadOnly(dir, logger)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, DatabaseFile)
	if existing != nil {
		if err := existing.Close(); err != nil {
			return nil, err
		}
	} else {
		// SQLite copies the database permissions to its journal and WAL files.
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			if err := f.Close(); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("local sqlite: create %s: %w", path, err)
		}
	}
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Lstat(name)
		if errors.Is(err, os.ErrNotExist) && name != path {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("local sqlite: %s is not a regular file", name)
		}
		if info.Mode().Perm()&0o077 != 0 {
			if err := os.Chmod(name, 0o600); err != nil {
				return nil, err
			}
		}
	}
	connector, err := sqlite.NewConnector(chatstore.URI(path) + sqlOptions + "&mode=rw&_journal_mode=WAL&_synchronous=FULL&_txlock=immediate&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	store := &sqlStore{db: sql.OpenDB(walConnector{connector})}
	var mode string
	if err := store.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("local sqlite: open %s: %w", path, err)
	}
	if mode != "wal" {
		_ = store.Close()
		return nil, fmt.Errorf("local sqlite: %s uses journal mode %q, want WAL", path, mode)
	}
	if existing == nil {
		err = store.createSchema()
	} else {
		err = store.upgradeSchema()
	}
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("local sqlite: initialize schema: %w", err)
	}
	return store, nil
}

func (s *sqlStore) createSchema() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(sqlSchema); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO meta(k, v) VALUES (?, ?), (?, ?)`, schemaVersionKey, sqlSchemaVersion, replayFormatKey, replayRecordFormat); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *sqlStore) upgradeSchema() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var version, format string
	if err := tx.QueryRow(`SELECT v, coalesce((SELECT v FROM meta WHERE k=?),'') FROM meta WHERE k=?`,
		replayFormatKey, schemaVersionKey).Scan(&version, &format); err != nil {
		return err
	}
	switch version {
	case "3":
		if _, err := tx.Exec(replaySchema); err != nil {
			return err
		}
	case sqlSchemaVersion:
		if format == replayRecordFormat {
			return nil
		}
	default:
		return fmt.Errorf("unsupported schema version %q", version)
	}
	// Later inserts already have records. Rebuild older rows in the background,
	// including any left over from an interrupted rebuild of a different format.
	if _, err := tx.Exec(`INSERT OR REPLACE INTO meta(k,v) VALUES (?,?), (?,?),
		('replay_checkpoint',0), ('replay_end',(SELECT coalesce(max(rowid),0) FROM generation))`,
		schemaVersionKey, sqlSchemaVersion, replayFormatKey, replayRecordFormat); err != nil {
		return err
	}
	return tx.Commit()
}

func openSQLStoreReadOnly(dir string, _ *log.Logger) (*sqlStore, error) {
	path := filepath.Join(dir, DatabaseFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("local sqlite: %s is not a regular file", path)
	}
	db, err := sql.Open("sqlite", chatstore.URI(path)+sqlOptions+"&mode=ro&_query_only=on")
	if err != nil {
		return nil, err
	}
	var populated bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM sqlite_schema)`).Scan(&populated); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("local sqlite: read %s: %w", path, err)
	}
	if !populated {
		return nil, db.Close()
	}
	if err := checkSQLSchema(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("local sqlite: %s: %w", path, err)
	}
	return &sqlStore{db: db}, nil
}

func checkSQLSchema(db *sql.DB) error {
	var version string
	if err := db.QueryRow(`SELECT v FROM meta WHERE k = ?`, schemaVersionKey).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version != sqlSchemaVersion && version != "3" {
		return fmt.Errorf("unsupported schema version %q, want 3 or %s", version, sqlSchemaVersion)
	}
	if version == sqlSchemaVersion {
		if _, err := db.Exec(`SELECT rowid,conv_id,digest,record_bytes,codec,record FROM replay_record LIMIT 0`); err != nil {
			return fmt.Errorf("invalid Replay schema: %w", err)
		}
	}
	_, err := db.Exec(`
		SELECT ` + conversationColumns + ` FROM conversation INDEXED BY idx_conversation_activity LIMIT 0;
		SELECT rowid, conv_id, gen_id, ` + generationFields + ` FROM generation INDEXED BY idx_generation_conversation LIMIT 0;
		SELECT point_ns FROM generation INDEXED BY idx_generation_point LIMIT 0;
		SELECT conv_id, size, mtime, digest, skipped, conflicts FROM migrated_file LIMIT 0;
		SELECT rowid, gen_id, conv_id, body FROM gen_fts LIMIT 0;`)
	if err != nil {
		return fmt.Errorf("invalid schema: %w", err)
	}
	return nil
}

func (s *sqlStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *sqlStore) writeGenerations(recs []generationRecord) error {
	if len(recs) == 0 {
		return nil
	}
	rows := make([]sqlGeneration, len(recs))
	for i, rec := range recs {
		row, err := sqlGenerationFromRecord(rec)
		if err != nil {
			return err
		}
		rows[i] = row
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := applySQLGenerations(context.Background(), tx, rows); err != nil {
		return err
	}
	return tx.Commit()
}

func sqlGenerationFromRecord(rec generationRecord) (sqlGeneration, error) {
	line, err := encodeJSONLRecord(rec)
	if err != nil {
		return sqlGeneration{}, err
	}
	gen, err := decodeStoredGeneration(rec.Generation, rec.ConversationID)
	if err != nil {
		return sqlGeneration{}, fmt.Errorf("local sqlite: decode generation: %w", err)
	}
	return sqlGenerationFromStored(rec, gen, line[:len(line)-1])
}

func sqlGenerationFromStored(rec generationRecord, gen storedGeneration, line []byte) (sqlGeneration, error) {
	if len(line) > maxJSONLRecordBytes {
		return sqlGeneration{}, errJSONLRecordTooLarge
	}
	var genID *string
	if id := (scannedGenerationRecord{record: rec, gen: gen}).generationID(); id != "" {
		genID = &id
	}
	var pointNS *int64
	if point := generationTime(gen.summaryGeneration, rec.ReceivedAt); nanosRepresentable(point) {
		ns := point.UnixNano()
		pointNS = &ns
	}
	received := rec.ReceivedAt
	if at, err := time.Parse(time.RFC3339Nano, received); err == nil {
		received = at.UTC().Format(time.RFC3339Nano)
	}
	stats := statsForGeneration(gen.summaryGeneration, rec.ReceivedAt)
	stats.Activity = stats.Activity.UTC()
	stats.StartedAt = stats.StartedAt.UTC()
	stats.CapturedAt = stats.CapturedAt.UTC()
	// storedGeneration's message fields hide the tool parts the summary decoder
	// reads under the same JSON keys, so decode the line again.
	projection := summaryProjection{Invalid: true}
	if r, ok := decodeNumberedSummary(line, 0); ok {
		projection = projectSummary(r)
	}
	encoded, err := json.Marshal(projection)
	if err != nil {
		return sqlGeneration{}, err
	}
	replay, err := reduceReplayRecord(line)
	if err != nil {
		return sqlGeneration{}, err
	}
	return sqlGeneration{
		generationStats: stats,
		Replay:          replay,
		ConvID:          rec.ConversationID,
		GenID:           genID,
		ReceivedAt:      received,
		CompletedAt:     gen.CompletedAt.UTC(),
		PointNS:         pointNS,
		Provider:        gen.Model.Provider,
		GenTime:         generationTime(gen.summaryGeneration, rec.ReceivedAt).UTC(),
		Projection:      encoded,
		RawBytes:        int64(len(line)),
		RawCodec:        rawCodecDeflate,
		Body:            generationSearchBody(gen),
		Raw:             deflateRaw(line),
	}, nil
}

func generationSearchBody(gen storedGeneration) string {
	var fragments []string
	visitGenerationSearchText(gen, func(text string) {
		if text != "" {
			fragments = append(fragments, text)
		}
	})
	return strings.Join(fragments, "\n")
}

func visitGenerationSearchText(gen storedGeneration, visit func(string)) {
	visit(gen.AgentName)
	visit(gen.modelName())
	visit(gen.title())
	for _, msg := range gen.inputMessages() {
		visitMessageParts(msg, visit)
	}
	for _, msg := range gen.outputMessages() {
		visitMessageParts(msg, visit)
	}
}

func applySQLGenerations(ctx context.Context, tx *sql.Tx, rows []sqlGeneration) error {
	type change struct {
		rows    []*sqlGeneration
		rebuild bool
		moved   map[int64]bool
	}
	changes := make(map[string]*change)
	for i := range rows {
		row := &rows[i]
		replaced, moved, err := putSQLGeneration(ctx, tx, row)
		if err != nil {
			return err
		}
		c := changes[row.ConvID]
		if c == nil {
			c = &change{moved: map[int64]bool{}}
			changes[row.ConvID] = c
		}
		c.rows = append(c.rows, row)
		c.rebuild = c.rebuild || replaced
		if moved {
			c.moved[row.RowID] = true
		}
	}
	now := time.Now().UTC()
	for id, change := range changes {
		prev, err := scanSQLConversation(tx.QueryRowContext(ctx, `SELECT `+conversationColumns+` FROM conversation WHERE conv_id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			prev = sqlConversation{ConvID: id}
		} else if err != nil {
			return err
		}
		var summary sqlConversationSummary
		if change.rebuild {
			err = summary.recompute(ctx, tx, prev, change.moved, now)
		} else {
			err = summary.appendRows(prev, change.rows, now)
		}
		if err != nil {
			return err
		}
		if err := summary.save(ctx, tx); err != nil {
			return err
		}
	}
	return ctx.Err()
}

const generationFields = `received_at, activity, started_at, completed_at, point_ns, agent, model, provider,
	in_tok, out_tok, total_tok, fresh_input, cache_read, cache_write, output, reasoning,
	call_error, title, workspace, branch, repo, captured_at, is_subagent, gen_time, projection, raw_bytes, raw_codec, body, raw`

// moved reports a new generation or a changed activity.
func putSQLGeneration(ctx context.Context, tx *sql.Tx, row *sqlGeneration) (replaced, moved bool, err error) {
	const values = `?, ?, ?, ?, ?, ?, ?, ?,
		?, ?, ?, ?, ?, ?, ?, ?,
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?`
	args := []any{row.ReceivedAt, row.Activity, row.StartedAt, row.CompletedAt, row.PointNS, row.Agent, row.Model, row.Provider,
		row.InputTokens, row.OutputTokens, row.TotalTokens, row.FreshInput, row.CacheRead, row.CacheWrite, row.Output, row.Reasoning,
		row.CallError, row.Title, row.Workspace, row.Branch, row.Repo, row.CapturedAt, row.IsSubagent, row.GenTime, row.Projection,
		row.RawBytes, row.RawCodec, row.Body, row.Raw,
		row.ConvID, row.GenID}
	// RETURNING distinguishes an append from a re-export without an ID lookup.
	// An UPDATE keeps the first rowid, which orders turns and joins the search index.
	err = tx.QueryRowContext(ctx, `INSERT INTO generation (`+generationFields+`, conv_id, gen_id)
		VALUES (`+values+`, ?, ?) ON CONFLICT(conv_id, gen_id) DO NOTHING RETURNING rowid`, args...).Scan(&row.RowID)
	moved = true
	if errors.Is(err, sql.ErrNoRows) {
		replaced = true
		var activity time.Time
		err = tx.QueryRowContext(ctx, `SELECT activity FROM generation WHERE conv_id = ? AND gen_id = ?`, row.ConvID, row.GenID).Scan(&activity)
		if err == nil {
			moved = !activity.Equal(row.Activity)
			err = tx.QueryRowContext(ctx, `UPDATE generation SET (`+generationFields+`) = (`+values+`)
			WHERE conv_id = ? AND gen_id = ? RETURNING rowid`, args...).Scan(&row.RowID)
		}
	}
	if err != nil {
		return false, false, err
	}
	if replaced || row.Replay != nil {
		if err := putReplayRecord(ctx, tx, row.RowID, row.ConvID, row.Replay); err != nil {
			return false, false, err
		}
	}
	if replaced {
		if _, err := tx.ExecContext(ctx, `DELETE FROM gen_fts WHERE rowid = ?`, row.RowID); err != nil {
			return false, false, err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO gen_fts(rowid, gen_id, conv_id, body) VALUES (?, ?, ?, ?)`,
		row.RowID, row.GenID, row.ConvID, ftsIndexText(row.Body))
	return replaced, moved, err
}

func putReplayRecord(ctx context.Context, tx *sql.Tx, id int64, convID string, rec *sqlReplayRecord) error {
	if rec == nil {
		_, err := tx.ExecContext(ctx, `DELETE FROM replay_record WHERE rowid=?`, id)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO replay_record(rowid,conv_id,digest,record_bytes,codec,record)
		VALUES(?,?,?,?,?,?) ON CONFLICT(rowid) DO UPDATE SET conv_id=excluded.conv_id, digest=excluded.digest,
		record_bytes=excluded.record_bytes, codec=excluded.codec, record=excluded.record`,
		id, convID, rec.digest[:], rec.size, rawCodecDeflate, rec.data)
	return err
}

type sqlConversationSummary struct {
	sqlConversation
	agents, models map[string]struct{}
}

func (c *sqlConversationSummary) appendRows(prev sqlConversation, rows []*sqlGeneration, now time.Time) error {
	c.sqlConversation = prev
	agents, err := decodeSQLStringList(prev.Agents)
	if err != nil {
		return err
	}
	models, err := decodeSQLStringList(prev.Models)
	if err != nil {
		return err
	}
	c.agents, c.models = map[string]struct{}{}, map[string]struct{}{}
	for _, agent := range agents {
		c.agents[agent] = struct{}{}
	}
	for _, model := range models {
		c.models[model] = struct{}{}
	}
	for _, row := range rows {
		c.add(row, now)
	}
	return nil
}

func (c *sqlConversationSummary) recompute(ctx context.Context, tx *sql.Tx, prev sqlConversation, moved map[int64]bool, now time.Time) error {
	c.ConvID, c.Status = prev.ConvID, "ok"
	c.agents, c.models = map[string]struct{}{}, map[string]struct{}{}
	rows, err := tx.QueryContext(ctx, `SELECT rowid, activity, started_at, agent, model,
		in_tok, out_tok, total_tok, fresh_input, cache_read, cache_write, output, reasoning,
		call_error, title, workspace, branch, repo, captured_at, is_subagent, raw_bytes
		FROM generation WHERE conv_id = ? ORDER BY rowid`, c.ConvID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row sqlGeneration
		if err := rows.Scan(&row.RowID, &row.Activity, &row.StartedAt, &row.Agent, &row.Model,
			&row.InputTokens, &row.OutputTokens, &row.TotalTokens, &row.FreshInput, &row.CacheRead, &row.CacheWrite, &row.Output, &row.Reasoning,
			&row.CallError, &row.Title, &row.Workspace, &row.Branch, &row.Repo, &row.CapturedAt, &row.IsSubagent, &row.RawBytes); err != nil {
			return err
		}
		// Recomputing a summary must not move an old future timestamp to the
		// top of the list when a re-export leaves its activity unchanged.
		capAt := prev.SortActivity
		if moved[row.RowID] {
			capAt = now
		}
		c.add(&row, capAt)
	}
	return rows.Err()
}

func (c *sqlConversationSummary) add(row *sqlGeneration, capAt time.Time) {
	c.conversationTotals.add(&row.generationStats, c.agents, c.models)
	c.RawBytes += row.RawBytes
	order := row.Activity
	if order.After(capAt) {
		order = capAt
	}
	if order.After(c.SortActivity) {
		c.SortActivity = order
	}
}

func (c *sqlConversationSummary) save(ctx context.Context, tx *sql.Tx) error {
	agents, _ := json.Marshal(sortedKeys(c.agents))
	models, _ := json.Marshal(sortedKeys(c.models))
	// Re-exports can change analytics without changing activity or row count.
	c.Revision = uuid.NewString()
	_, err := tx.ExecContext(ctx, `INSERT INTO conversation (`+conversationColumns+`) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(conv_id) DO UPDATE SET
		title=excluded.title, activity=excluded.activity, sort_activity=excluded.sort_activity, started_at=excluded.started_at,
		calls=excluded.calls, in_tok=excluded.in_tok, out_tok=excluded.out_tok, total_tok=excluded.total_tok,
		fresh_input=excluded.fresh_input, cache_read=excluded.cache_read, cache_write=excluded.cache_write,
		output=excluded.output, reasoning=excluded.reasoning, agents=excluded.agents, models=excluded.models,
		status=excluded.status, workspace=excluded.workspace, branch=excluded.branch, repo=excluded.repo,
		subagents=excluded.subagents, last_capture_at=excluded.last_capture_at, summary_revision=excluded.summary_revision,
		raw_bytes=excluded.raw_bytes`,
		c.ConvID, c.Title, c.Activity, c.SortActivity, c.StartedAt,
		c.Calls, c.InputTokens, c.OutputTokens, c.TotalTokens, c.FreshInput, c.CacheRead, c.CacheWrite, c.Output, c.Reasoning,
		string(agents), string(models), c.Status, c.Workspace, c.Branch, c.Repo, c.Subagents, c.LastCaptureAt, c.Revision, c.RawBytes)
	return err
}
