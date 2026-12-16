package local

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Memory is additive. A receiver can open a version 3 database before or
// during JSONL migration. Read-only conversation clients need no new tables.
const memorySchema = `
CREATE TABLE IF NOT EXISTS memory_note (
	rowid INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, revision INTEGER NOT NULL,
	status TEXT NOT NULL, kind TEXT NOT NULL, directory TEXT NOT NULL, problem TEXT NOT NULL, fix TEXT NOT NULL,
	agent TEXT NOT NULL, conversation TEXT NOT NULL, generation TEXT NOT NULL, call TEXT NOT NULL,
	created_at DATETIME NOT NULL, updated_at DATETIME NOT NULL, approved_at DATETIME NOT NULL,
	auto_approved INTEGER NOT NULL, expires_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS memory_scope ON memory_note(directory, status, expires_at);
CREATE INDEX IF NOT EXISTS memory_expiry ON memory_note(expires_at);
CREATE VIRTUAL TABLE IF NOT EXISTS memory_fts USING fts5(
	problem, content='', contentless_delete=1, tokenize='ascii'
);
CREATE TRIGGER IF NOT EXISTS memory_delete AFTER DELETE ON memory_note BEGIN
	DELETE FROM memory_fts WHERE rowid=old.rowid;
END;
CREATE TABLE IF NOT EXISTS memory_retrieval (
	note TEXT NOT NULL REFERENCES memory_note(id) ON DELETE CASCADE,
	agent TEXT NOT NULL, conversation TEXT NOT NULL, generation TEXT NOT NULL, call TEXT NOT NULL,
	at DATETIME NOT NULL, earlier INTEGER NOT NULL,
	UNIQUE(note, conversation, generation, call)
);
CREATE TABLE IF NOT EXISTS memory_pending (
	note TEXT NOT NULL REFERENCES memory_note(id) ON DELETE CASCADE,
	session TEXT NOT NULL, host TEXT NOT NULL, call TEXT NOT NULL, agent TEXT NOT NULL,
	tool TEXT NOT NULL, at DATETIME NOT NULL, digest TEXT NOT NULL, version TEXT NOT NULL,
	generation TEXT NOT NULL DEFAULT '', conversation TEXT NOT NULL DEFAULT '',
	export_agent TEXT NOT NULL DEFAULT '', delivered INTEGER NOT NULL DEFAULT 0,
	UNIQUE(session, host, call, note)
);
CREATE INDEX IF NOT EXISTS memory_pending_note ON memory_pending(note);
CREATE INDEX IF NOT EXISTS memory_pending_time ON memory_pending(at);
CREATE TABLE IF NOT EXISTS memory_project (
	note TEXT PRIMARY KEY REFERENCES memory_note(id) ON DELETE CASCADE,
	scope TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS memory_project_scope ON memory_project(scope);
CREATE VIRTUAL TABLE IF NOT EXISTS memory_text USING fts5(
	problem, fix, content='', contentless_delete=1, tokenize='porter unicode61'
);
CREATE TRIGGER IF NOT EXISTS memory_text_insert AFTER INSERT ON memory_note WHEN new.status='saved' BEGIN
	INSERT INTO memory_text(rowid, problem, fix) VALUES(new.rowid,new.problem,new.fix);
END;
CREATE TRIGGER IF NOT EXISTS memory_text_update AFTER UPDATE OF status,problem,fix ON memory_note BEGIN
	DELETE FROM memory_text WHERE rowid=old.rowid;
	INSERT INTO memory_text(rowid, problem, fix) SELECT new.rowid,new.problem,new.fix WHERE new.status='saved';
END;
CREATE TRIGGER IF NOT EXISTS memory_text_delete AFTER DELETE ON memory_note BEGIN
	DELETE FROM memory_text WHERE rowid=old.rowid;
END;
INSERT INTO memory_text(rowid, problem, fix)
	SELECT n.rowid,n.problem,n.fix FROM memory_note n WHERE n.status='saved'
	AND NOT EXISTS (SELECT 1 FROM memory_text WHERE rowid=n.rowid);`

type memoryTx struct {
	*sql.Tx
	now time.Time
}

func (s *sqlStore) memoryTransaction(ctx context.Context, now time.Time, readOnly bool, run func(memoryTx) error) error {
	if !readOnly {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(memoryTx{tx, now.UTC()}); err != nil {
		return err
	}
	return tx.Commit()
}

func (tx memoryTx) prune() error {
	if _, err := tx.Exec(`DELETE FROM memory_note WHERE expires_at <= ?`, tx.now); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM memory_pending WHERE at <= ?`, tx.now.Add(-memoryLifetime))
	return err
}

const memoryColumns = `id, revision, status, kind, directory, problem, fix, agent, conversation, generation, call,
	created_at, updated_at, approved_at, auto_approved, expires_at`

const memoryReadColumns = memoryColumns + `, coalesce((SELECT scope FROM memory_project WHERE note=memory_note.id),'')`

func scanMemory(row interface{ Scan(...any) error }) (memoryNote, error) {
	var n memoryNote
	var problem, fix string
	err := row.Scan(&n.ID, &n.Revision, &n.Status, &n.Kind, &n.Directory, &problem, &fix,
		&n.Source.Agent, &n.Source.Conversation, &n.Source.Generation, &n.Source.Call,
		&n.CreatedAt, &n.UpdatedAt, &n.ApprovedAt, &n.AutoApproved, &n.ExpiresAt, &n.project)
	n.loadText(problem, fix)
	n.Worktrees = n.project != ""
	n.Source.At = n.CreatedAt
	if err == nil && !n.valid() {
		return memoryNote{}, errMemoryUnavailable
	}
	return n, err
}

func (tx memoryTx) note(id string) (memoryNote, error) {
	n, err := scanMemory(tx.QueryRow(`SELECT `+memoryReadColumns+` FROM memory_note WHERE id=? AND expires_at>?`, id, tx.now))
	if errors.Is(err, sql.ErrNoRows) {
		return memoryNote{}, errMemoryConflict
	}
	return n, err
}

func (tx memoryTx) list() ([]memoryNote, error) {
	rows, err := tx.Query(`SELECT `+memoryReadColumns+` FROM memory_note WHERE expires_at>? ORDER BY rowid`, tx.now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	notes := []memoryNote{}
	for rows.Next() {
		n, err := scanMemory(rows)
		if err != nil {
			return nil, err
		}
		notes = append(notes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return notes, tx.retrievals(notes, true)
}

func (tx memoryTx) retrievals(notes []memoryNote, all bool) error {
	if len(notes) == 0 {
		return nil
	}
	byID := make(map[string]*memoryNote, len(notes))
	var args []any
	for i := range notes {
		byID[notes[i].ID] = &notes[i]
		if !all {
			args = append(args, notes[i].ID)
		}
	}
	query := `SELECT note, agent, conversation, generation, call, at, earlier FROM memory_retrieval`
	if !all {
		query += ` WHERE note IN (` + strings.Repeat("?,", len(args)-1) + `?)`
	}
	rows, err := tx.Query(query+` ORDER BY rowid`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var r memorySource
		if err := rows.Scan(&id, &r.Agent, &r.Conversation, &r.Generation, &r.Call, &r.At, &r.Earlier); err != nil {
			return err
		}
		if n := byID[id]; n != nil {
			if r.Generation == "" || r.Call == "" || !validConversationID(r.Conversation) || r.Agent == "" || r.At.IsZero() || n.Status != "saved" {
				return errMemoryUnavailable
			}
			n.Retrievals = append(n.Retrievals, r)
		}
	}
	return rows.Err()
}

func (tx memoryTx) add(source memorySource, dir, problem, fix string, proposal, autoApprove bool) (*memoryNote, error) {
	if err := memoryText(fix); err != nil {
		return nil, err
	}
	return tx.insertNote(source, dir, problem, fix, "", proposal, autoApprove)
}

func (tx memoryTx) insertNote(source memorySource, dir, problem, fix, project string, proposal, autoApprove bool) (*memoryNote, error) {
	if err := memoryText(problem, dir, source.Agent, source.Conversation, source.Call); err != nil {
		return nil, err
	}
	problem, fix = strings.TrimSpace(problem), strings.TrimSpace(fix)
	if proposal {
		var duplicate bool
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM memory_note n LEFT JOIN memory_project p ON p.note=n.id
			WHERE ((p.scope IS NULL AND ?='' AND n.directory=?) OR p.scope=?) AND n.problem=? AND n.fix=? AND n.expires_at>?)`,
			project, dir, project, problem, fix, tx.now).Scan(&duplicate)
		if err != nil || duplicate {
			return nil, err
		}
	}
	n := memoryNote{ID: uuid.NewString(), Revision: 1, Directory: dir, project: project, Worktrees: project != "",
		Kind: "agent_proposal", Status: "pending", Source: source, CreatedAt: tx.now, UpdatedAt: tx.now, ExpiresAt: tx.now.Add(memoryLifetime)}
	n.loadText(problem, fix)
	if !proposal {
		n.Kind = "manual_save"
	}
	if !proposal || autoApprove {
		n.approve(tx.now)
		n.AutoApproved = proposal
	}
	_, err := tx.Exec(`INSERT INTO memory_note (`+memoryColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		n.ID, n.Revision, n.Status, n.Kind, n.Directory, problem, fix, source.Agent, source.Conversation, source.Generation,
		source.Call, n.CreatedAt, n.UpdatedAt, n.ApprovedAt, n.AutoApproved, n.ExpiresAt)
	if err != nil {
		return nil, err
	}
	if n.Worktrees {
		if _, err := tx.Exec(`INSERT INTO memory_project(note,scope) VALUES(?,?)`, n.ID, project); err != nil {
			return nil, err
		}
	}
	return &n, tx.index(n)
}

// Only legacy diagnostic lookups use this index.
func (tx memoryTx) index(n memoryNote) error {
	if n.Status != "saved" || n.Fix == "" {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO memory_fts(rowid, problem) SELECT rowid, ? FROM memory_note WHERE id=?`,
		strings.Join(parseMemoryDiagnostic(n.Problem).tokens(), " "), n.ID)
	return err
}

func (tx memoryTx) change(id, action string, revision int, problem, fix string) error {
	n, err := tx.note(id)
	if err != nil {
		return err
	}
	if n.Revision != revision {
		return errMemoryConflict
	}
	previous, previousFix := n.fields()
	switch {
	case action == "edit":
		if err := memoryText(problem); err != nil {
			return err
		}
		if fix != "" {
			if err := memoryText(fix); err != nil {
				return err
			}
		}
		problem, fix = strings.TrimSpace(problem), strings.TrimSpace(fix)
		if problem != previous || fix != previousFix {
			if _, err := tx.Exec(`UPDATE memory_retrieval SET earlier=1 WHERE note=?`, id); err != nil {
				return err
			}
		}
		if (problem != previous || fix != previousFix) && n.Status == "saved" {
			if _, err := tx.Exec(`DELETE FROM memory_fts WHERE rowid=(SELECT rowid FROM memory_note WHERE id=?)`, id); err != nil {
				return err
			}
			n.Problem, n.Fix = problem, fix
			if err := tx.index(n); err != nil {
				return err
			}
		}
		previous, previousFix = problem, fix
	case action == "approve" && n.Status == "pending":
		if dir, err := memoryDirectory(n.Directory); err != nil || dir != n.Directory || (n.Worktrees && memoryProject(dir) != n.project) {
			return errMemoryScope
		}
		n.approve(tx.now)
		if err := tx.index(n); err != nil {
			return err
		}
	case action == "renew" && n.Status == "saved":
		n.ExpiresAt = tx.now.Add(memoryLifetime)
	case action == "dismiss" && n.Status == "pending", action == "delete" && n.Status == "saved":
		_, err := tx.Exec(`DELETE FROM memory_note WHERE id=?`, id)
		return err
	default:
		return errMemoryInvalid
	}
	_, err = tx.Exec(`UPDATE memory_note SET revision=revision+1, updated_at=?, status=?, problem=?, fix=?, approved_at=?, expires_at=? WHERE id=?`,
		tx.now, n.Status, previous, previousFix, n.ApprovedAt, n.ExpiresAt, id)
	return err
}
