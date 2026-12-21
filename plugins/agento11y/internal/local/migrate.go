package local

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"os"
	"path/filepath"
)

const (
	migrationRowsPerTransaction  = 200
	migrationBytesPerTransaction = 16 << 20
	// A 400-file sample used 0.6 database bytes per input byte. Allow extra for the WAL.
	migrationDiskFactor  = 0.8
	migrationDiskReserve = 1 << 30
)

func (s *sqlStore) active() (bool, error) {
	var value string
	err := s.db.QueryRow(`SELECT v FROM meta WHERE k='active'`).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if value != "1" {
		return false, errors.New("local sqlite: invalid active store marker")
	}
	return true, nil
}

func (s *Storage) openSQL(logger *log.Logger) error {
	store, err := openSQLStore(s.dir, logger)
	if err != nil {
		return err
	}
	s.sql = store
	s.replayBackfillErr = nil
	if err := s.selectSource(); err != nil {
		_ = s.Close()
		return err
	}
	return nil
}

func (s *Storage) selectSource() error {
	active, err := s.sql.active()
	if err != nil {
		return err
	}
	s.sqlOnly = active
	if active {
		return nil
	}
	// An interrupted import can leave rows behind even if the user has
	// since removed every source file. Reconcile those in the worker.
	var started bool
	if err := s.sql.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM migrated_file)`).Scan(&started); err != nil || started {
		return err
	}
	dir, err := os.Open(s.Path(ConversationsDir))
	if err != nil {
		return err
	}
	defer dir.Close()
	if _, err := dir.ReadDir(1); !errors.Is(err, io.EOF) {
		return err
	}
	return s.activate(context.Background())
}

// The caller excludes appends until the outcome of the commit is known.
func (s *Storage) activate(ctx context.Context) error {
	_, err := s.sql.db.ExecContext(ctx, `INSERT INTO meta(k,v) VALUES('active','1')`)
	if err == nil {
		s.sqlOnly = true
		return nil
	}
	s.sqlOnly, s.modeErr = s.sql.active()
	if s.sqlOnly {
		return nil
	}
	return errors.Join(err, s.modeErr)
}

// The digest covers physical bytes, including skipped lines and delimiters.
// A generation upsert may replace an earlier row without advancing a row count.
type migratedFile struct {
	size, mtime        int64
	digest             []byte
	skipped, conflicts int
	// Only reuse a running hash for appends observed in this process.
	hash hash.Hash
	info os.FileInfo
}

func (s *sqlStore) checkpoints(ctx context.Context) (map[string]migratedFile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT conv_id,size,mtime,digest,skipped,conflicts FROM migrated_file`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := make(map[string]migratedFile)
	for rows.Next() {
		var id string
		var file migratedFile
		if err := rows.Scan(&id, &file.size, &file.mtime, &file.digest, &file.skipped, &file.conflicts); err != nil {
			return nil, err
		}
		states[id] = file
	}
	return states, rows.Err()
}

// CLI reads must not run a migration or silently substitute an old JSONL
// snapshot for an active database. An empty id checks the whole search scope.
func (s *Storage) LegacyWarning(id string) error {
	active, err := s.sqliteReadsReady()
	if err != nil || !active {
		return err
	}
	if id != "" {
		if !validConversationID(id) {
			return nil // ConversationDetail reports the invalid ID.
		}
		path := s.Path(filepath.Join(ConversationsDir, id+".jsonl"))
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		var state migratedFile
		err = s.sql.db.QueryRow(`SELECT size,mtime,conflicts FROM migrated_file WHERE conv_id=?`, id).Scan(&state.size, &state.mtime, &state.conflicts)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return state.warning(path, info.Size(), info.ModTime().UnixNano(), err == nil)
	}
	states, err := s.sql.checkpoints(context.Background())
	if err != nil {
		return err
	}
	files, err := s.conversationFiles()
	if err != nil {
		return err
	}
	for _, file := range files {
		state, ok := states[file.id]
		if err := state.warning(file.path, file.size, file.modTime.UnixNano(), ok); err != nil {
			return err
		}
	}
	return nil
}

func (state migratedFile) warning(path string, size, mtime int64, known bool) error {
	if state.conflicts > 0 {
		return fmt.Errorf("results may be incomplete: the local receiver retained conflicting records in %s for manual recovery", path)
	}
	if !known || size != state.size || mtime != state.mtime {
		return errors.New("results may be incomplete: stop older receivers and run 'agento11y local restart' to import pending history; check server.log for conflicts")
	}
	return nil
}

type storeMigrator struct {
	storage     *Storage
	states      map[string]migratedFile
	additive    bool
	rows, bytes int
	afterChunk  func()
}

func newStoreMigrator(s *Storage) *storeMigrator {
	return &storeMigrator{storage: s, rows: migrationRowsPerTransaction, bytes: migrationBytesPerTransaction}
}

func migrateStoreOnStartup(ctx context.Context, storage *Storage, hub *eventHub) {
	changed, err := newStoreMigrator(storage).run(ctx)
	if changed {
		hub.broadcast(changeEvent{})
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		storage.logf("local: SQLite migration incomplete, will retry on next start: %v", err)
	}
}

func (m *storeMigrator) backfillReplay(ctx context.Context) error {
	for {
		done, err := m.backfillReplayChunk(ctx)
		if err != nil || done {
			m.storage.modeMu.Lock()
			m.storage.replayBackfillErr = err
			m.storage.modeMu.Unlock()
			return err
		}
		if m.afterChunk != nil {
			m.afterChunk()
		}
	}
}

func (m *storeMigrator) backfillReplayChunk(ctx context.Context) (bool, error) {
	store := m.storage.sql
	store.writeMu.Lock()
	defer store.writeMu.Unlock()
	// BEGIN IMMEDIATE excludes re-exports until the derived records and the
	// checkpoint commit together. Release the writer between chunks.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var last, end int64
	err = tx.QueryRowContext(ctx, `SELECT v, (SELECT v FROM meta WHERE k='replay_end') FROM meta WHERE k='replay_checkpoint'`).Scan(&last, &end)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if err := m.checkFreeSpace(migrationDiskReserve); err != nil {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid,conv_id,raw_bytes,raw_codec,raw FROM generation
		WHERE rowid>? AND rowid<=? ORDER BY rowid LIMIT ?`, last, end, m.rows)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var total int
	var batch []sqlGeneration
	for rows.Next() {
		var row sqlGeneration
		var size int
		var codec string
		var raw []byte
		if err := rows.Scan(&row.RowID, &row.ConvID, &size, &codec, &raw); err != nil {
			return false, err
		}
		if len(batch) > 0 && total+size > m.bytes {
			break
		}
		line, err := decodeSQLRaw(codec, raw)
		if err != nil {
			return false, err
		}
		row.Replay, err = reduceReplayRecord(line)
		if err != nil {
			return false, err
		}
		batch = append(batch, row)
		total += size
		last = row.RowID
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	for _, row := range batch {
		if err := putReplayRecord(ctx, tx, row.RowID, row.ConvID, row.Replay); err != nil {
			return false, err
		}
	}
	done := last >= end || len(batch) == 0
	if done {
		_, err = tx.ExecContext(ctx, `DELETE FROM meta WHERE k IN ('replay_checkpoint','replay_end')`)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE meta SET v=? WHERE k='replay_checkpoint'`, last)
	}
	if err != nil {
		return false, err
	}
	return done, tx.Commit()
}

var errDiskSpace = errors.New("insufficient disk space")

func (m *storeMigrator) checkFreeSpace(need uint64) error {
	probe := m.storage.freeBytes
	if probe == nil {
		probe = freeDiskBytes
	}
	free, err := probe(m.storage.dir)
	if err != nil {
		return fmt.Errorf("check free disk space: %w", err)
	}
	if free < need {
		return fmt.Errorf("%w: SQLite migration needs %d free bytes in %s, %d available", errDiskSpace, need, m.storage.dir, free)
	}
	return nil
}

func (m *storeMigrator) run(ctx context.Context) (bool, error) {
	s := m.storage
	var err error
	m.additive, err = s.sqliteReadsReady()
	if err != nil {
		return false, err
	}
	if !m.additive {
		s.migrating.Store(true)
		defer s.migrating.Store(false)
	}
	m.states, err = s.sql.checkpoints(ctx)
	if err != nil {
		return false, err
	}
	if !m.additive {
		// Drain writes that started before tracking, including appends to
		// files the first directory listing has not seen yet.
		s.modeMu.Lock()
		s.dirty = make(map[string]struct{})
		s.modeMu.Unlock()
		defer func() { s.mu.Lock(); s.dirty = nil; s.mu.Unlock() }()
	}
	files, err := s.conversationFiles()
	if err != nil {
		return false, err
	}
	var remaining int64
	for _, f := range files {
		remaining += max(0, f.size-m.states[f.id].size)
	}
	if remaining > 0 {
		if err := m.checkFreeSpace(uint64(float64(remaining)*migrationDiskFactor) + migrationDiskReserve); err != nil {
			return false, err
		}
	}
	changed := false
	var failed []error
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return changed, err
		}
		before, known := m.states[f.id]
		if err := m.copyFile(ctx, f.id, false); err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", filepath.Base(f.path), err))
			if errors.Is(err, errDiskSpace) {
				break
			}
		}
		after := m.states[f.id]
		if after.conflicts > before.conflicts {
			s.logf("local: kept %d conflicting records in %s for manual recovery", after.conflicts-before.conflicts, f.path)
		}
		changed = changed || m.additive && (!known || after.size != before.size)
	}
	if len(failed) != 0 || m.additive {
		return changed, errors.Join(failed...)
	}
	// Reconcile changes made outside the receiver during the first pass.
	// Concurrent receiver appends are tracked even after this listing.
	files, err = s.conversationFiles()
	if err != nil {
		return false, err
	}
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		seen[f.id] = true
		if old, ok := m.states[f.id]; !ok || f.size != old.size || f.modTime.UnixNano() != old.mtime {
			if err := m.copyFile(ctx, f.id, false); err != nil {
				return false, err
			}
		}
	}
	for id := range m.states {
		if !seen[id] {
			if err := m.reset(ctx, id); err != nil {
				return false, err
			}
		}
	}
	if err := m.finish(ctx); err != nil {
		return false, err
	}
	s.summaries.prune(nil)
	return true, nil
}

var errCatchUp = errors.New("more than one migration chunk pending")

func (m *storeMigrator) finish(ctx context.Context) error {
	s := m.storage
	for {
		s.modeMu.Lock()
		// Every append holds modeMu for reading until its dirty entry and
		// bytes are both visible. Never scan a backlog while blocking ingest.
		dirty := s.dirty
		s.dirty = make(map[string]struct{})
		var err error
		if len(dirty) > 1 {
			err = errCatchUp
		} else {
			for id := range dirty {
				err = m.copyFile(ctx, id, true)
			}
		}
		if err == nil {
			err = s.activate(ctx)
		}
		s.modeMu.Unlock()
		if !errors.Is(err, errCatchUp) {
			return err
		}
		for id := range dirty {
			if err := m.copyFile(ctx, id, false); err != nil {
				return err
			}
		}
	}
}

func (m *storeMigrator) reset(ctx context.Context, id string) error {
	if m.additive {
		// An equal-size replacement can also preserve the original timestamp.
		// Keep the warning visible to the CLI even when its stat matches.
		_, err := m.storage.sql.db.ExecContext(ctx, `UPDATE migrated_file SET conflicts=max(1,conflicts) WHERE conv_id=?`, id)
		return errors.Join(errors.New("legacy prefix changed after activation; retained file for manual recovery"), err)
	}
	tx, err := m.storage.sql.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`DELETE FROM gen_fts WHERE rowid IN (SELECT rowid FROM generation WHERE conv_id=?)`,
		`DELETE FROM replay_record WHERE rowid IN (SELECT rowid FROM generation WHERE conv_id=?)`,
		`DELETE FROM generation WHERE conv_id=?`,
		`DELETE FROM conversation WHERE conv_id=?`,
		`DELETE FROM migrated_file WHERE conv_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	delete(m.states, id)
	return nil
}

func (state migratedFile) canExtend(info os.FileInfo) bool {
	return state.hash != nil && os.SameFile(info, state.info) &&
		(state.size < info.Size() || state.size == info.Size() && state.mtime == info.ModTime().UnixNano())
}

func verifiedPrefix(ctx context.Context, f *os.File, info os.FileInfo, state *migratedFile, final bool) (bool, error) {
	if state.size < 0 || state.size > info.Size() {
		return false, nil
	}
	if state.size > 0 && state.size < info.Size() {
		var boundary [2]byte
		if _, err := f.ReadAt(boundary[:], state.size-1); err != nil {
			return false, err
		}
		if boundary[0] != '\n' && boundary[1] != '\n' {
			return false, nil
		}
	}
	// An in-place rewrite can also grow the same inode. Only the final copy,
	// which holds modeMu and so blocks ingest, trusts that growth as an append.
	if final && state.canExtend(info) {
		return true, nil
	}
	h := sha256.New()
	r := io.NewSectionReader(f, 0, state.size)
	for left := state.size; left > 0; {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, err := io.CopyN(h, r, min(left, 1<<20))
		if err != nil {
			return false, err
		}
		left -= n
	}
	state.hash = h
	return bytes.Equal(h.Sum(nil), state.digest), nil
}

func (m *storeMigrator) copyFile(ctx context.Context, id string, final bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validConversationID(id) {
		return fmt.Errorf("invalid legacy conversation ID %q", id)
	}
	path := filepath.Join(m.storage.dir, ConversationsDir, id+".jsonl")
	lock := m.storage.lockFor(path)
	lock.Lock()
	info, err := os.Lstat(path)
	lock.Unlock()
	state, known := m.states[id]
	if errors.Is(err, os.ErrNotExist) {
		if !known {
			return nil
		}
		return m.reset(ctx, id)
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular conversation file")
	}
	if final {
		if info.Size()-state.size > int64(m.bytes) || (known && !state.canExtend(info)) {
			return errCatchUp
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if known {
		verified, err := verifiedPrefix(ctx, f, info, &state, final)
		if err != nil {
			return err
		}
		if !verified {
			if final {
				return errCatchUp
			}
			if err := m.reset(ctx, id); err != nil {
				return err
			}
			state = migratedFile{}
			known = false
		}
	}
	state.info = info
	if state.hash == nil {
		state.hash = sha256.New()
	}
	if known && state.size == info.Size() && state.mtime == info.ModTime().UnixNano() {
		m.states[id] = state
		return nil
	}
	state.mtime = info.ModTime().UnixNano()
	r := io.NewSectionReader(f, state.size, info.Size()-state.size)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), maxJSONLRecordBytes)
	scanner.Split(func(data []byte, eof bool) (int, []byte, error) {
		if n := bytes.IndexByte(data, '\n'); n >= 0 {
			return n + 1, data[:n+1], nil
		}
		if eof && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	var chunk []sqlGeneration
	var lines, nbytes int
	flush := func() error {
		state.digest = state.hash.Sum(nil)
		if err := m.writeChunk(ctx, id, &state, chunk); err != nil {
			return err
		}
		m.states[id] = state
		clear(chunk)
		chunk = chunk[:0]
		lines, nbytes = 0, 0
		if m.afterChunk != nil {
			m.afterChunk()
		}
		return ctx.Err()
	}
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		physical := scanner.Bytes()
		if lines >= m.rows || (lines > 0 && nbytes+len(physical) > m.bytes) {
			if final {
				// The running hash includes uncommitted lines. Reverify outside the lock.
				if old, ok := m.states[id]; ok {
					old.hash = nil
					m.states[id] = old
				}
				return errCatchUp
			}
			if err := flush(); err != nil {
				return err
			}
		}
		_, _ = state.hash.Write(physical)
		state.size += int64(len(physical))
		lines++
		nbytes += len(physical)
		line := bytes.TrimSuffix(bytes.TrimSuffix(physical, []byte("\n")), []byte("\r"))
		if len(line) == 0 {
			continue
		}
		decoded, ok := decodeGenerationRecord(line)
		if !ok {
			state.skipped++
			continue
		}
		row, err := sqlGenerationFromStored(decoded.record, decoded.gen, line)
		if err != nil {
			return err
		}
		row.ConvID = id
		chunk = append(chunk, row)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if state.size != info.Size() {
		return io.ErrUnexpectedEOF
	}
	return flush()
}

func (m *storeMigrator) writeChunk(ctx context.Context, id string, state *migratedFile, rows []sqlGeneration) error {
	if err := m.checkFreeSpace(migrationDiskReserve); err != nil {
		return err
	}
	tx, err := m.storage.sql.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if m.additive {
		rows, err = unseenGenerations(ctx, tx, id, state, rows)
		if err != nil {
			return err
		}
	}
	if len(rows) > 0 {
		if err := applySQLGenerations(ctx, tx, rows); err != nil {
			return err
		}
	} else if m.additive {
		if _, err := tx.ExecContext(ctx, `UPDATE conversation SET summary_revision=hex(randomblob(16)) WHERE conv_id=?`, id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO migrated_file(conv_id,size,mtime,digest,skipped,conflicts) VALUES(?,?,?,?,?,?)
		ON CONFLICT(conv_id) DO UPDATE SET size=excluded.size,mtime=excluded.mtime,digest=excluded.digest,skipped=excluded.skipped,conflicts=excluded.conflicts`, id, state.size, state.mtime, state.digest, state.skipped, state.conflicts)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// After activation a second exporter may have changed the same generation.
// Receipt timestamps cannot settle which copy the user wants to keep.
func unseenGenerations(ctx context.Context, tx *sql.Tx, id string, state *migratedFile, rows []sqlGeneration) ([]sqlGeneration, error) {
	kept := rows[:0]
	seen := map[string][]byte{}
	for _, row := range rows {
		if row.GenID == nil {
			kept = append(kept, row)
			continue
		}
		key := *row.GenID
		raw, ok := seen[key]
		codec := row.RawCodec
		if !ok {
			err := tx.QueryRowContext(ctx, `SELECT raw,raw_codec FROM generation WHERE conv_id=? AND gen_id=?`, id, key).Scan(&raw, &codec)
			if errors.Is(err, sql.ErrNoRows) {
				kept = append(kept, row)
				seen[key] = row.Raw
				continue
			}
			if err != nil {
				return nil, err
			}
		}
		old, err := decodeSQLRaw(codec, raw)
		if err != nil {
			return nil, err
		}
		incoming, err := decodeSQLRaw(row.RawCodec, row.Raw)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(old, incoming) {
			state.conflicts++
		}
	}
	return kept, nil
}
