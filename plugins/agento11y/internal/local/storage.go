// Package local implements the in-process HTTP receiver used by
// `agento11y pi --local` and `agento11y claude --local`. It stores generation
// exports in SQLite under the agento11y state root, without requiring a
// Grafana Cloud or local stack deployment.
package local

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/xdg"
)

// File names under the local state root. Kept exported so tests and docs
// can reference the canonical paths.
const (
	// ConversationsDir holds one JSONL file per conversation. Each line
	// is a generationRecord; the filename is <conversation_id>.jsonl.
	ConversationsDir = "conversations"

	StatusFile = "server.json"
	LockFile   = "server.lock"
	// ServeLockFile is held by a receiver for as long as it serves the store.
	// The OS drops the lock when the process dies.
	ServeLockFile = "serve.lock"

	// maxJSONLRecordBytes is also the scanner buffer limit. A complete encoded
	// record, including its newline, must be strictly smaller than this.
	maxJSONLRecordBytes = 64 * 1024 * 1024
)

// StateDir returns the root directory for local capture data.
func StateDir() string {
	return filepath.Join(xdg.AppStateRoot(), "local")
}

// Storage owns the local SQLite store and any legacy JSONL files being
// migrated. It serialises legacy appends so concurrent handlers cannot
// interleave lines.
type Storage struct {
	dir string

	// logger reports lines a read skipped. nil discards them; the daemon
	// attaches its logger through SetLogger before it serves.
	logger *log.Logger

	// openAppend is replaceable by tests that simulate JSONL write failures.
	openAppend func(path string) (io.WriteCloser, error)

	freeBytes func(dir string) (uint64, error)

	sql      *sqlStore
	readOnly bool

	// Activation waits for appends to finish before publishing the new source.
	modeMu            sync.RWMutex
	sqlOnly           bool
	migrating         atomic.Bool
	modeErr           error
	replayBackfillErr error

	sqlSummaries summaryCache

	summaries         summaryCache
	toolSpans         toolSpanCache
	toolSpansAppendMu sync.Mutex

	// One mutex per file path. We don't expect contention high enough to
	// need finer locking; this just stops interleaved JSON lines.
	mu    sync.Mutex
	locks map[string]*sync.Mutex
	// Only the background copy needs to track appends, including short writes.
	dirty map[string]struct{}
}

// NewStorage returns a Storage rooted at dir. The directory, the
// conversations subdir, and their parents are created with 0o700
// permissions on first use.
func NewStorage(dir string) (*Storage, error) {
	if dir == "" {
		return nil, fmt.Errorf("local storage: empty dir")
	}
	if err := os.MkdirAll(filepath.Join(dir, ConversationsDir), 0o700); err != nil {
		return nil, fmt.Errorf("local storage: mkdir %s: %w", dir, err)
	}
	return &Storage{dir: dir, locks: map[string]*sync.Mutex{}}, nil
}

// OpenStorage opens a writable store for a receiver with exclusive access to dir.
func OpenStorage(dir string, logger *log.Logger) (*Storage, error) {
	s, err := NewStorage(dir)
	if err != nil {
		return nil, err
	}
	if err := s.openSQL(logger); err != nil {
		return nil, err
	}
	return s, nil
}

// OpenStorageReadOnly returns a read-only handle rooted at dir without
// creating dir or any subdirectories. Callers that only inspect existing
// local conversations use this so reading on a fresh machine never leaves
// empty state directories behind. Close the handle when done.
func OpenStorageReadOnly(dir string) (*Storage, error) {
	if dir == "" {
		return nil, fmt.Errorf("local storage: empty dir")
	}
	store, err := openSQLStoreReadOnly(dir, nil)
	if err != nil {
		return nil, err
	}
	s := &Storage{dir: dir, locks: map[string]*sync.Mutex{}, sql: store, readOnly: true}
	if store != nil {
		s.sqlOnly, err = store.active()
		if err != nil {
			_ = store.Close()
			return nil, err
		}
	}
	return s, nil
}

// Dir returns the storage root directory.
func (s *Storage) Dir() string { return s.dir }

// SetLogger attaches a logger for read-side diagnostics. Call it before
// the first read; a Storage without one stays silent.
func (s *Storage) SetLogger(logger *log.Logger) { s.logger = logger }

// logSkipped reports lines a read could not decode. skipped counts one
// request, and what names that read in the log line. An interrupted append
// leaves a truncated tail, which costs at most one line per file, so a
// count above the number of files the request read means the store holds
// records this build cannot read.
func (s *Storage) logSkipped(what string, skipped int) {
	if skipped == 0 {
		return
	}
	s.logf("local: %s: skipped %d unparseable lines", what, skipped)
}

// logf writes one diagnostic line, and does nothing on a Storage with no
// logger.
func (s *Storage) logf(format string, args ...any) {
	if s.logger == nil {
		return
	}
	s.logger.Printf(format, args...)
}

// Path returns the absolute path for the named JSONL file in this Storage.
func (s *Storage) Path(name string) string {
	return filepath.Join(s.dir, name)
}

// Append writes one JSON-encoded record followed by a newline to the named file.
func (s *Storage) Append(name string, record any) error {
	_, err := appendJSONL(s, name, []any{record})
	return err
}

// appendJSONL writes records through one locked open and close cycle.
func appendJSONL[T any](s *Storage, name string, records []T) (int, error) {
	if len(records) == 0 {
		return 0, nil
	}
	path := s.Path(name)
	lock := s.lockFor(path)
	lock.Lock()
	defer lock.Unlock()
	return writeJSONL(s, path, name, records)
}

// An interrupted append must not turn the next accepted record into part of
// the torn line. Leave even an undecodable tail available for recovery.
func prepareGenerationAppend(path string) (time.Time, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if !info.Mode().IsRegular() {
		return time.Time{}, fmt.Errorf("local storage: %s is not a regular file", path)
	}
	if info.Size() == 0 {
		return time.Time{}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, err
	}
	var last [1]byte
	_, err = f.ReadAt(last[:], info.Size()-1)
	_ = f.Close()
	if err != nil {
		return time.Time{}, err
	}
	if last[0] != '\n' {
		out, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return time.Time{}, err
		}
		_, err = out.WriteString("\n")
		if err := errors.Join(err, out.Close()); err != nil {
			return time.Time{}, err
		}
	}
	return info.ModTime(), nil
}

var errJSONLRecordTooLarge = errors.New("encoded JSONL record too large")

func encodeJSONLRecord(record any) ([]byte, error) {
	data, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	if len(data)+1 >= maxJSONLRecordBytes {
		return nil, fmt.Errorf("%w: %d bytes including newline (must be < %d)", errJSONLRecordTooLarge, len(data)+1, maxJSONLRecordBytes)
	}
	return append(data, '\n'), nil
}

// Validate the whole batch so a bad later record cannot leave an accepted prefix.
func writeJSONL[T any](s *Storage, path, name string, records []T) (int, error) {
	if s.readOnly {
		return 0, errors.New("local storage: read-only handle")
	}
	encoded := make([][]byte, len(records))
	for i, record := range records {
		data, err := encodeJSONLRecord(record)
		if err != nil {
			return 0, fmt.Errorf("local storage: marshal %s: %w", name, err)
		}
		encoded[i] = data
	}
	f, err := s.openForAppend(path)
	if err != nil {
		return 0, err
	}
	for i, data := range encoded {
		n, err := f.Write(data)
		if err == nil && n != len(data) {
			err = io.ErrShortWrite
		}
		if err != nil {
			_ = f.Close()
			return i, fmt.Errorf("local storage: write %s: %w", path, err)
		}
	}
	if err := f.Close(); err != nil {
		// A failed close cannot promise any record is durable. A retry may
		// duplicate records, which generation reads reconcile by identity.
		return 0, fmt.Errorf("local storage: close %s: %w", path, err)
	}
	return len(records), nil
}

// openForAppend opens path for appending, recreating the parent directory
// when it is gone (a user or another tool removed it under the running
// daemon) and retrying the open once.
func (s *Storage) openForAppend(path string) (io.WriteCloser, error) {
	open := s.openAppend
	if open == nil {
		open = openAppendFile
	}
	f, err := open(path)
	if err == nil {
		return f, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("local storage: open %s: %w", path, err)
	}
	if mkErr := os.MkdirAll(filepath.Dir(path), 0o700); mkErr != nil {
		return nil, fmt.Errorf("local storage: mkdir %s: %w", filepath.Dir(path), mkErr)
	}
	f, err = open(path)
	if err != nil {
		return nil, fmt.Errorf("local storage: open %s: %w", path, err)
	}
	return f, nil
}

func openAppendFile(path string) (io.WriteCloser, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

func (s *Storage) lockFor(path string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, ok := s.locks[path]
	if !ok {
		lock = &sync.Mutex{}
		s.locks[path] = lock
	}
	return lock
}

func (s *Storage) AppendGeneration(rec generationRecord) error {
	_, err := s.AppendGenerations(rec.ConversationID, []generationRecord{rec})
	return err
}

// AppendGenerations stores one conversation batch and returns the prefix
// accepted by ingest: recs[:n] was written. JSONL can return a short prefix;
// SQLite-only writes return either zero or the full batch.
func (s *Storage) AppendGenerations(convID string, recs []generationRecord) (int, error) {
	if convID == "" {
		return 0, fmt.Errorf("local storage: empty conversation_id")
	}
	if !validConversationID(convID) {
		return 0, fmt.Errorf("local storage: unsafe conversation_id %q", convID)
	}
	if len(recs) == 0 {
		return 0, nil
	}
	for _, rec := range recs {
		if rec.ConversationID != convID {
			return 0, fmt.Errorf("local storage: record conversation_id %q does not match batch %q", rec.ConversationID, convID)
		}
	}
	if s.readOnly {
		return 0, errors.New("local storage: read-only handle")
	}
	s.modeMu.RLock()
	defer s.modeMu.RUnlock()
	if s.modeErr != nil {
		return 0, s.modeErr
	}
	if s.sqlOnly {
		if err := s.sql.writeGenerations(recs); err != nil {
			return 0, fmt.Errorf("local storage: write SQLite: %w", err)
		}
		return len(recs), nil
	}

	name := filepath.Join(ConversationsDir, convID+".jsonl")
	path := s.Path(name)
	lock := s.lockFor(path)
	lock.Lock()
	defer lock.Unlock()

	s.mu.Lock()
	if s.dirty != nil {
		s.dirty[convID] = struct{}{}
	}
	s.mu.Unlock()
	previous, err := prepareGenerationAppend(path)
	if err != nil {
		return 0, err
	}
	written, err := writeJSONL(s, path, name, recs)
	if activity := newestGenerationActivity(recs[:written]); !activity.IsZero() {
		if previous.After(activity) {
			activity = previous
		}
		if now := time.Now(); activity.After(now) {
			activity = now
		}
		if stampErr := os.Chtimes(path, activity, activity); stampErr != nil {
			s.logf("local: stamp activity for %s: %v", convID, stampErr)
		}
	}
	s.summaries.invalidate(path)
	return written, err
}

func newestGenerationActivity(recs []generationRecord) time.Time {
	var newest time.Time
	for _, rec := range recs {
		var gen summaryGeneration
		if json.Unmarshal(rec.Generation, &gen.summaryGenerationCore) != nil {
			gen = summaryGeneration{}
		}
		if activity := recordActivity(gen, rec.ReceivedAt); activity.After(newest) {
			newest = activity
		}
	}
	return newest
}

func (s *Storage) sqliteReadsReady() (bool, error) {
	s.modeMu.RLock()
	defer s.modeMu.RUnlock()
	return s.sqlOnly, s.modeErr
}

func (s *Storage) Close() error {
	if s.sql == nil {
		return nil
	}
	return s.sql.Close()
}

// writeFileAtomic writes data to dir/name through a temp file and a
// rename, so a concurrent reader sees either the old file or the new one
// and never a half-written one. The file ends up at 0o600 whatever the
// caller's umask is.
func writeFileAtomic(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, name+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	// A no-op once the rename below succeeds; on any earlier return it keeps
	// a failed write from leaving the temp file behind.
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return replaceFile(tmp, filepath.Join(dir, name))
}

func validConversationID(id string) bool {
	if id == "" || strings.ContainsAny(id, `<>:"/\|?*`) || strings.HasSuffix(id, ".") || strings.HasSuffix(id, " ") {
		return false
	}
	if strings.IndexFunc(id, func(r rune) bool { return r >= 0 && r < 32 }) >= 0 {
		return false
	}

	name, _, _ := strings.Cut(id, ".")
	name = strings.ToUpper(name)
	switch name {
	case "CON", "PRN", "AUX", "NUL":
		return false
	}
	if strings.HasPrefix(name, "COM") || strings.HasPrefix(name, "LPT") {
		switch name[3:] {
		case "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
			return false
		}
	}
	return true
}
