package local

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStoreMigrator(t *testing.T) {
	for _, tc := range []struct {
		name, separator string
		finalNewline    bool
	}{
		{"LF", "\n", true}, {"CRLF", "\r\n", true}, {"no final newline", "\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db := newMigrationTestStore(t)
			lines := []string{"", "not-json"}
			for _, record := range []struct{ id, genID, title string }{
				{"g1", "g1", "original"}, {"", "", "anonymous"}, {"g2", "g2", "second"}, {"", "g1", "updated"},
			} {
				line := migrationRecordLine(t, "c1", record.id, map[string]any{"id": record.genID, "conversation_title": record.title})
				lines = append(lines, strings.TrimSuffix(string(line), "\n"))
			}
			data := strings.Join(lines, tc.separator)
			if tc.finalNewline {
				data += tc.separator
			}
			path := s.Path(filepath.Join(ConversationsDir, "c1.jsonl"))
			appendRaw(t, path, data)
			s.sql = db
			m := newStoreMigrator(s)
			m.rows = 2
			_, err := m.run(t.Context())
			require.NoError(t, err)
			states, err := db.checkpoints(t.Context())
			require.NoError(t, err)
			state := states["c1"]
			want := sha256.Sum256([]byte(data))
			assert.Equal(t, want[:], state.digest)
			assert.EqualValues(t, len(data), state.size)
			assert.Equal(t, 1, state.skipped)
			var titles string
			require.NoError(t, db.db.QueryRow(`SELECT group_concat(title,',' ORDER BY rowid) FROM generation`).Scan(&titles))
			assert.Equal(t, "updated,anonymous,second", titles)
			original, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, data, string(original))
		})
	}
	t.Run("activation keeps both conversations and stops writing JSONL", func(t *testing.T) {
		s, db := newMigrationTestStore(t)
		for _, id := range []string{"c1", "c2"} {
			appendMigrationRecord(t, s, id, "g1", map[string]any{"id": "g1", "conversation_id": id})
		}
		s.sql = db
		hub := newEventHub()
		sub := hub.subscribe()
		require.NotNil(t, sub)
		migrateStoreOnStartup(t.Context(), s, hub)
		select {
		case <-sub.ch:
		default:
			t.Fatal("activation did not notify viewers")
		}
		require.True(t, s.sqlOnly)
		appendMigrationRecord(t, s, "c1", "g2", map[string]any{"id": "g2"})
		assert.Len(t, readLines(t, s.Path(filepath.Join(ConversationsDir, "c1.jsonl"))), 1)
		require.NoError(t, s.Close())
		reopened, err := NewStorage(s.Dir())
		require.NoError(t, err)
		require.NoError(t, reopened.openSQL(nil))
		t.Cleanup(func() { _ = reopened.Close() })
		require.True(t, reopened.sqlOnly)
		runTestMigration(t, reopened)
		assert.Equal(t, []string{"c1/g1", "c1/g2", "c2/g1"}, generationKeys(t, reopened.sql))
	})
	t.Run("summary fallback and file conversation ID", func(t *testing.T) {
		s, db := newMigrationTestStore(t)
		appendRaw(t, s.Path(filepath.Join(ConversationsDir, "c1.jsonl")), string(migrationRecordLine(t, "elsewhere", "g1", map[string]any{"id": "g1", "input": "not-an-array"})))
		s.sql = db
		runTestMigration(t, s)
		assert.Equal(t, []string{"c1/g1"}, generationKeys(t, db))
		detail, err := s.ConversationDetail("c1")
		require.NoError(t, err)
		require.NotNil(t, detail)
		require.Len(t, detail.Generations, 1)
	})
	t.Run("ingest during copy includes hot and new files", func(t *testing.T) {
		s, db := newMigrationTestStore(t)
		appendMigrationRecord(t, s, "a", "g", map[string]any{"id": "g"})
		s.sql = db
		m := newStoreMigrator(s)
		m.rows = 1
		m.afterChunk = func() {
			m.afterChunk = nil
			for range 3 {
				appendMigrationRecord(t, s, "a", "", map[string]any{"agent_name": "agent"})
			}
			appendMigrationRecord(t, s, "b", "g", map[string]any{"id": "g"})
			assert.Equal(t, []string{"a/g"}, generationKeys(t, db))
			detail, err := s.ConversationDetail("a")
			require.NoError(t, err)
			require.NotNil(t, detail)
			assert.Len(t, detail.Generations, 4)
		}
		_, err := m.run(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"a/", "a/", "a/", "a/g", "b/g"}, generationKeys(t, db))
	})
	t.Run("in-place rewrite that grows during copy is reimported", func(t *testing.T) {
		s, db := newMigrationTestStore(t)
		path := s.Path(filepath.Join(ConversationsDir, "c.jsonl"))
		require.NoError(t, os.WriteFile(path, migrationRecordLine(t, "c", "g", map[string]any{"id": "g", "conversation_title": "old"}), 0o600))
		s.sql = db
		m := newStoreMigrator(s)
		m.afterChunk = func() {
			m.afterChunk = nil
			rewritten := append(migrationRecordLine(t, "c", "g", map[string]any{"id": "g", "conversation_title": "new"}),
				migrationRecordLine(t, "c", "h", map[string]any{"id": "h"})...)
			require.NoError(t, os.WriteFile(path, rewritten, 0o600))
		}
		_, err := m.run(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"c/g", "c/h"}, generationKeys(t, db))
		var title string
		require.NoError(t, db.db.QueryRow(`SELECT title FROM generation WHERE gen_id='g'`).Scan(&title))
		assert.Equal(t, "new", title)
	})
	t.Run("failure in one file does not discard other progress", func(t *testing.T) {
		s, db := newMigrationTestStore(t)
		for _, id := range []string{"a", "b"} {
			appendMigrationRecord(t, s, id, "g", map[string]any{"id": "g"})
		}
		s.sql = db
		_, err := db.db.Exec(`CREATE TRIGGER reject_a BEFORE INSERT ON migrated_file WHEN NEW.conv_id='a' BEGIN SELECT RAISE(ABORT,'checkpoint error'); END`)
		require.NoError(t, err)
		_, err = newStoreMigrator(s).run(t.Context())
		require.ErrorContains(t, err, "checkpoint error")
		require.False(t, s.sqlOnly)
		assert.Equal(t, []string{"b/g"}, generationKeys(t, db))
		_, err = db.db.Exec(`DROP TRIGGER reject_a`)
		require.NoError(t, err)
		runTestMigration(t, s)
		assert.Equal(t, []string{"a/g", "b/g"}, generationKeys(t, db))
	})
	t.Run("failed activation leaves JSONL authoritative", func(t *testing.T) {
		s, db := newMigrationTestStore(t)
		appendMigrationRecord(t, s, "a", "g", map[string]any{"id": "g"})
		s.sql = db
		_, err := db.db.Exec(`CREATE TRIGGER reject_switch BEFORE INSERT ON meta WHEN NEW.k='active' BEGIN SELECT RAISE(ABORT,'activation error'); END`)
		require.NoError(t, err)
		_, err = newStoreMigrator(s).run(t.Context())
		require.ErrorContains(t, err, "activation error")
		require.False(t, s.sqlOnly)
		appendMigrationRecord(t, s, "a", "second", map[string]any{"id": "second"})
		assert.Equal(t, []string{"a/g"}, generationKeys(t, db))
		_, err = db.db.Exec(`DROP TRIGGER reject_switch`)
		require.NoError(t, err)
		runTestMigration(t, s)
		assert.Equal(t, []string{"a/g", "a/second"}, generationKeys(t, db))
	})
	for _, allow := range []int{0, 2} {
		t.Run(fmt.Sprintf("disk reserve after %d checks", allow), func(t *testing.T) {
			s, db := newMigrationTestStore(t)
			for range 3 {
				appendMigrationRecord(t, s, "a", "", map[string]any{"agent_name": "agent"})
			}
			s.sql = db
			checks := 0
			s.freeBytes = func(string) (uint64, error) {
				checks++
				if checks > allow {
					return 1, nil
				}
				return 2 * migrationDiskReserve, nil
			}
			m := newStoreMigrator(s)
			m.bytes = 1
			_, err := m.run(t.Context())
			require.ErrorContains(t, err, "free bytes")
			assert.False(t, s.sqlOnly)
			assert.Len(t, generationKeys(t, db), max(0, allow-1))
			s.freeBytes = nil
			runTestMigration(t, s)
			assert.Len(t, generationKeys(t, db), 3)
		})
	}
}

func TestReplayBackfill(t *testing.T) {
	s := newSQLiteStorage(t)
	const call = `{"output":[{"parts":[{"tool_call":{"name":"old"}}]}]}`
	initial := []generationRecord{sqlStoreRecord("a", "one", call), sqlStoreRecord("a", "two", call),
		sqlStoreRecord("a", "", call), sqlStoreRecord("b", "bad", `{"output":42}`), sqlStoreRecord("b", "none", `{}`)}
	require.NoError(t, s.sql.writeGenerations(initial))
	restoreSchema3(t, s)
	require.NoError(t, s.openSQL(nil))
	m := newStoreMigrator(s)
	s.freeBytes = func(string) (uint64, error) { return 0, nil }
	require.ErrorIs(t, m.backfillReplay(t.Context()), errDiskSpace)
	s.freeBytes = nil
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.bytes = 1
	m.afterChunk = cancel
	require.ErrorIs(t, m.backfillReplay(ctx), context.Canceled)
	require.Equal(t, 1, testSQLCount(t, s.sql, `SELECT count(*) FROM replay_record`))
	require.NoError(t, s.Close())
	require.NoError(t, s.openSQL(nil))
	require.Equal(t, 1, testSQLCount(t, s.sql, `SELECT v FROM meta WHERE k='replay_checkpoint'`))
	const replacement = `{"output":[{"parts":[{"tool_call":{"name":"new"}}]}]}`
	live := []generationRecord{sqlStoreRecord("a", "one", replacement), sqlStoreRecord("a", "two", `{}`), sqlStoreRecord("b", "new", call)}
	m = newStoreMigrator(s)
	m.rows = 1
	m.afterChunk = func() {
		m.afterChunk = nil
		require.NoError(t, s.sql.writeGenerations(live))
	}
	require.NoError(t, m.backfillReplay(t.Context()))
	require.Zero(t, testSQLCount(t, s.sql, `SELECT count(*) FROM meta WHERE k IN ('replay_checkpoint','replay_end')`))
	fresh := newSQLiteStorage(t)
	require.NoError(t, fresh.sql.writeGenerations(initial))
	require.NoError(t, fresh.sql.writeGenerations(live))
	records := func(store *sqlStore) string {
		var got string
		require.NoError(t, store.db.QueryRow(`SELECT group_concat(printf('%d:%s:%s:%d:%s:%s',rowid,conv_id,hex(digest),record_bytes,codec,hex(record)),',' ORDER BY rowid) FROM replay_record`).Scan(&got))
		return got
	}
	want := records(fresh.sql)
	require.Equal(t, want, records(s.sql))
	_, err := s.sql.db.Exec(`UPDATE meta SET v='old' WHERE k='replay_record_format';
		INSERT INTO meta VALUES('replay_checkpoint','4'),('replay_end','5'); UPDATE replay_record SET record=NULL`)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	require.NoError(t, s.openSQL(nil))
	require.Zero(t, testSQLCount(t, s.sql, `SELECT v FROM meta WHERE k='replay_checkpoint'`))
	require.NoError(t, newStoreMigrator(s).backfillReplay(t.Context()))
	require.Equal(t, want, records(s.sql))
}

func TestMigrationResume(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"unchanged", []string{"c/", "c/old"}},
		{"same size and mtime", []string{"c/", "c/new"}},
		{"shorter", []string{"c/"}},
		{"removed", nil},
		{"grown", []string{"c/", "c/", "c/old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db := newMigrationTestStore(t)
			first := migrationRecordLine(t, "c", "old", map[string]any{"id": "old", "conversation_title": "stale"})
			second := migrationRecordLine(t, "c", "", map[string]any{"agent_name": "anonymous"})
			path := s.Path(filepath.Join(ConversationsDir, "c.jsonl"))
			data := append(first, second...)
			require.NoError(t, os.WriteFile(path, data, 0600))
			s.sql = db
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m := newStoreMigrator(s)
			m.rows = 1
			m.afterChunk = cancel
			_, err := m.run(ctx)
			require.ErrorIs(t, err, context.Canceled)
			states, err := db.checkpoints(t.Context())
			require.NoError(t, err)
			assert.EqualValues(t, len(first), states["c"].size)
			require.NoError(t, s.Close())
			switch tc.name {
			case "same size and mtime":
				data = bytes.ReplaceAll(data, []byte("old"), []byte("new"))
				require.NoError(t, os.WriteFile(path, data, 0600))
				at := time.Unix(0, states["c"].mtime)
				require.NoError(t, os.Chtimes(path, at, at))
			case "shorter":
				require.NoError(t, os.WriteFile(path, second, 0600))
			case "removed":
				require.NoError(t, os.Remove(path))
			case "grown":
				appendRaw(t, path, string(second))
			}
			require.NoError(t, s.openSQL(nil))
			t.Cleanup(func() { _ = s.Close() })
			runTestMigration(t, s)
			assert.Equal(t, tc.want, generationKeys(t, s.sql))
		})
	}
}

func TestLegacyRecovery(t *testing.T) {
	s, db := newMigrationTestStore(t)
	path := s.Path(filepath.Join(ConversationsDir, "c.jsonl"))
	line := migrationRecordLine(t, "c", "g", map[string]any{"id": "g", "conversation_title": "original"})
	anon := migrationRecordLine(t, "c", "", map[string]any{"agent_name": "anon"})
	appendRaw(t, path, string(line)+string(line))
	s.sql = db
	runTestMigration(t, s)
	appendMigrationRecord(t, s, "c", "sql", map[string]any{"id": "sql"})
	appendRaw(t, path, string(anon)+string(line)+string(anon))
	appendRaw(t, s.Path(filepath.Join(ConversationsDir, "d.jsonl")), string(migrationRecordLine(t, "d", "g", map[string]any{"id": "g"})))
	reader, err := OpenStorageReadOnly(s.Dir())
	require.NoError(t, err)
	defer reader.Close()
	assert.ErrorContains(t, reader.LegacyWarning(""), "incomplete")
	assert.ErrorContains(t, reader.LegacyWarning("c"), "restart")
	assert.NoError(t, reader.LegacyWarning("other"))
	assert.Error(t, reader.AppendGeneration(generationRecord{ConversationID: "c", Generation: json.RawMessage(`{}`)}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := newStoreMigrator(s)
	m.rows = 1
	m.afterChunk = cancel
	_, err = m.run(ctx)
	require.ErrorIs(t, err, context.Canceled)
	for range 2 {
		runTestMigration(t, s)
	}
	assert.NoError(t, reader.LegacyWarning(""))
	want := []string{"c/", "c/", "c/g", "c/sql", "d/g"}
	assert.Equal(t, want, generationKeys(t, db))
	appendRaw(t, path, string(migrationRecordLine(t, "c", "g", map[string]any{"id": "g", "conversation_title": "conflict"})))
	runTestMigration(t, s)
	assert.ErrorContains(t, reader.LegacyWarning("c"), "conflicting")
	detail, err := s.ConversationDetail("c")
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Equal(t, "original", detail.Title)
	require.NoError(t, os.WriteFile(path, anon, 0600))
	_, err = newStoreMigrator(s).run(t.Context())
	require.ErrorContains(t, err, "manual recovery")
	assert.Equal(t, want, generationKeys(t, db))
	assert.FileExists(t, path)
}

func TestMigrationPreservesTail(t *testing.T) {
	for _, tail := range []string{`{"generation":`, `{"generation":{"id":"a"}}`} {
		t.Run(tail, func(t *testing.T) {
			s, db := newMigrationTestStore(t)
			path := s.Path(filepath.Join(ConversationsDir, "c.jsonl"))
			appendRaw(t, path, tail)
			appendMigrationRecord(t, s, "c", "b", map[string]any{"id": "b"})
			require.Equal(t, tail, readLines(t, path)[0])
			s.sql = db
			runTestMigration(t, s)
			assert.Contains(t, generationKeys(t, db), "c/b")
			assert.FileExists(t, path)
		})
	}
}

func appendRaw(t *testing.T, path, data string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = file.WriteString(data)
	require.NoError(t, err)
	require.NoError(t, file.Close())
}

func generationKeys(t *testing.T, store *sqlStore) []string {
	t.Helper()
	rows, err := store.db.Query(`SELECT conv_id || '/' || coalesce(gen_id,'') FROM generation ORDER BY conv_id,gen_id`)
	require.NoError(t, err)
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		require.NoError(t, rows.Scan(&key))
		keys = append(keys, key)
	}
	require.NoError(t, rows.Err())
	return keys
}

func newMigrationTestStore(t *testing.T) (*Storage, *sqlStore) {
	t.Helper()
	s := newStorage(t)
	store, err := openSQLStore(s.Dir(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return s, store
}

func appendMigrationRecord(t *testing.T, storage *Storage, convID, genID string, generation map[string]any) {
	t.Helper()
	require.NoError(t, storage.AppendGeneration(generationRecord{
		ReceivedAt: "2026-08-20T08:00:00Z", GenerationID: genID, ConversationID: convID, Generation: mustJSON(t, generation),
	}))
}

func migrationRecordLine(t *testing.T, convID, genID string, generation map[string]any) []byte {
	t.Helper()
	return append(mustJSON(t, generationRecord{
		ReceivedAt: "2026-08-20T08:00:00Z", GenerationID: genID, ConversationID: convID, Generation: mustJSON(t, generation),
	}), '\n')
}

func runTestMigration(t *testing.T, storage *Storage) {
	t.Helper()
	_, err := newStoreMigrator(storage).run(t.Context())
	require.NoError(t, err)
	require.True(t, storage.sqlOnly)
}
