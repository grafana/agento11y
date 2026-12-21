package local

import (
	"bytes"
	"compress/flate"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/chatstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestSQLStore(t testing.TB) (*sqlStore, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := openSQLStore(dir, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store, dir
}

func sqlStoreRecord(convID, genID, generation string) generationRecord {
	return generationRecord{
		ConversationID: convID, GenerationID: genID, ReceivedAt: "2024-01-01T00:00:00Z",
		Generation: json.RawMessage(generation),
	}
}

func testSQLConversation(t testing.TB, store *sqlStore, id string) sqlConversation {
	t.Helper()
	c, err := scanSQLConversation(store.db.QueryRow(`SELECT `+conversationColumns+` FROM conversation WHERE conv_id = ?`, id))
	require.NoError(t, err)
	return c
}

func testSQLCount(t testing.TB, store *sqlStore, query string, args ...any) int {
	t.Helper()
	var count int
	require.NoError(t, store.db.QueryRow(query, args...).Scan(&count))
	return count
}

func TestSQLStoreConfig(t *testing.T) {
	store, _ := newTestSQLStore(t)
	ctx := t.Context()
	for range 2 {
		conn, err := store.db.Conn(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		for query, want := range map[string]string{
			`PRAGMA journal_mode`:                         "wal",
			`PRAGMA synchronous`:                          "2",
			`PRAGMA busy_timeout`:                         "5000",
			`SELECT v FROM meta WHERE k='schema_version'`: sqlSchemaVersion,
			`SELECT count(*) FROM meta WHERE k='active'`:  "0",
		} {
			var got string
			require.NoError(t, conn.QueryRowContext(ctx, query).Scan(&got))
			assert.Equal(t, want, got, query)
		}
	}
}

func TestSQLStoreFileModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permission bits")
	}
	store, dir := newTestSQLStore(t)
	require.NoError(t, store.writeGenerations([]generationRecord{sqlStoreRecord("c", "g", `{}`)}))
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(filepath.Join(dir, DatabaseFile+suffix))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), info.Name())
	}
}

func TestSQLStoreTransactionsBeginImmediate(t *testing.T) {
	first, dir := newTestSQLStore(t)
	second, err := openSQLStore(dir, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })
	ctx := t.Context()
	writer, err := first.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = writer.Rollback() }()

	conn, err := second.db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(ctx, `PRAGMA busy_timeout=1`)
	require.NoError(t, err)
	// Neither connection has issued a write. Only BEGIN IMMEDIATE takes the
	// writer lock this early. A read transaction can still get a snapshot.
	other, err := conn.BeginTx(ctx, nil)
	if err == nil {
		_ = other.Rollback()
		t.Fatal("second writer acquired the lock")
	}
	require.ErrorContains(t, err, "locked")
	reader, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	var version string
	require.NoError(t, reader.QueryRow(`SELECT v FROM meta WHERE k='schema_version'`).Scan(&version))
	require.NoError(t, reader.Rollback())
}

func TestSQLStoreReadOnly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "local #42%")
	reader, err := openSQLStoreReadOnly(dir, nil)
	require.NoError(t, err)
	require.Nil(t, reader)
	require.NoDirExists(t, dir)
	require.NoError(t, os.Mkdir(dir, 0o700))
	store, err := openSQLStore(dir, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.writeGenerations([]generationRecord{sqlStoreRecord("c", "g", `{}`)}))

	for _, phase := range []string{"live WAL", "closed writer"} {
		t.Run(phase, func(t *testing.T) {
			before, err := os.ReadDir(dir)
			require.NoError(t, err)
			db, err := os.ReadFile(filepath.Join(dir, DatabaseFile))
			require.NoError(t, err)
			reader, err := openSQLStoreReadOnly(dir, nil)
			require.NoError(t, err)
			require.NotNil(t, reader)
			assert.Equal(t, 1, testSQLCount(t, reader, `SELECT count(*) FROM generation`))
			_, err = reader.db.Exec(`DELETE FROM generation`)
			require.Error(t, err)
			require.NoError(t, reader.Close())
			after, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, after, len(before))
			for i := range before {
				assert.Equal(t, before[i].Name(), after[i].Name())
			}
			got, err := os.ReadFile(filepath.Join(dir, DatabaseFile))
			require.NoError(t, err)
			assert.Equal(t, db, got)
		})
		require.NoError(t, store.Close())
	}
}

func restoreSchema3(t *testing.T, s *Storage) {
	t.Helper()
	_, err := s.sql.db.Exec(`DROP TABLE replay_record; DELETE FROM meta WHERE k='replay_record_format'; UPDATE meta SET v='3' WHERE k='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, s.Close())
}

func TestSQLStoreUpgrade(t *testing.T) {
	s := newSQLiteStorage(t)
	require.NoError(t, s.sql.writeGenerations([]generationRecord{sqlStoreRecord("a", "g", `{}`)}))
	restoreSchema3(t, s)
	before, err := os.ReadFile(s.Path(DatabaseFile))
	require.NoError(t, err)
	reader, err := OpenStorageReadOnly(s.Dir())
	require.NoError(t, err)
	page, total, err := reader.ListConversations(t.Context(), ConversationListOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, page, 1)
	require.Equal(t, 3, testSQLCount(t, reader.sql, `SELECT v FROM meta WHERE k='schema_version'`))
	require.NoError(t, reader.Close())
	after, err := os.ReadFile(s.Path(DatabaseFile))
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.NoError(t, s.openSQL(nil))
	require.Equal(t, 4, testSQLCount(t, s.sql, `SELECT v FROM meta WHERE k='schema_version'`))
	require.Zero(t, testSQLCount(t, s.sql, `SELECT v FROM meta WHERE k='replay_checkpoint'`))
	require.Equal(t, 1, testSQLCount(t, s.sql, `SELECT v FROM meta WHERE k='replay_end'`))
}

func TestSQLStoreRejectsUnknownSchemaWithoutChanges(t *testing.T) {
	const data = sqlSchema + `INSERT INTO migrated_file(conv_id,size,mtime,digest,skipped) VALUES('c',1,2,x'ABCD',0);`
	const current = `INSERT INTO meta VALUES('schema_version','` + sqlSchemaVersion + `');`
	for name, schema := range map[string]string{
		"missing meta":    `CREATE TABLE generation(raw BLOB); INSERT INTO generation VALUES(x'ABCD');`,
		"missing version": data,
		"old version":     data + `INSERT INTO meta VALUES('schema_version','1');`,
		"no projection":   data + `INSERT INTO meta VALUES('schema_version','2');`,
		"future version":  data + `INSERT INTO meta VALUES('schema_version','999');`,
		"missing table":   data + current + `DROP TABLE generation;`,
		"missing replay":  data + current + `DROP TABLE replay_record;`,
		"missing index":   data + current + `DROP INDEX idx_generation_point;`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, DatabaseFile)
			db, err := sql.Open("sqlite", chatstore.URI(path))
			require.NoError(t, err)
			_, err = db.Exec(schema)
			require.NoError(t, err)
			require.NoError(t, db.Close())
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			reader, err := openSQLStoreReadOnly(dir, nil)
			require.ErrorContains(t, err, "schema")
			require.Nil(t, reader)
			writer, err := openSQLStore(dir, nil)
			require.ErrorContains(t, err, "schema")
			require.Nil(t, writer)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Len(t, files, 1)
		})
	}
}

func TestSQLStoreOriginalEnvelope(t *testing.T) {
	line := []byte(`{ "unknown": true, "generation_id":"g", "conversation_id":"c", "generation": {"id":"g","conversation_title":"<needle>"}, "received_at":"2024-01-01T02:00:00+02:00" }`)
	decoded, ok := decodeGenerationRecord(line)
	require.True(t, ok)
	row, err := sqlGenerationFromStored(decoded.record, decoded.gen, line)
	require.NoError(t, err)
	assert.Equal(t, rawCodecDeflate, row.RawCodec)
	assert.Equal(t, "2024-01-01T00:00:00Z", row.ReceivedAt)
	assert.EqualValues(t, len(line), row.RawBytes)
	got, err := decodeSQLRaw(row.RawCodec, row.Raw)
	require.NoError(t, err)
	assert.Equal(t, line, got)

	row, err = sqlGenerationFromRecord(decoded.record)
	require.NoError(t, err)
	got, err = decodeSQLRaw(row.RawCodec, row.Raw)
	require.NoError(t, err)
	want, err := json.Marshal(decoded.record)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.EqualValues(t, len(want), row.RawBytes)
	_, err = decodeSQLRaw("unknown", row.Raw)
	assert.Error(t, err)
	_, err = decodeSQLRaw(rawCodecDeflate, row.Raw[:len(row.Raw)/2])
	assert.Error(t, err)
}

func TestSQLRawDecodeLimit(t *testing.T) {
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, flate.BestSpeed)
	require.NoError(t, err)
	block := make([]byte, 64<<10)
	for n := 0; n <= maxJSONLRecordBytes; n += len(block) {
		_, err := w.Write(block)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	got, err := decodeSQLRaw(rawCodecDeflate, buf.Bytes())
	assert.ErrorIs(t, err, errJSONLRecordTooLarge)
	assert.Nil(t, got)
}

func TestSQLGenerationPointNS(t *testing.T) {
	store, _ := newTestSQLStore(t)
	for _, tc := range []struct {
		name, received, generation string
		want                       sql.NullInt64
	}{
		{"start", "", `{"started_at":"1970-01-01T02:00:00.000000001+02:00","completed_at":"1970-01-02T00:00:00Z"}`, sql.NullInt64{Int64: 1, Valid: true}},
		{"completion", "", `{"completed_at":"1969-12-31T23:59:59Z"}`, sql.NullInt64{Int64: -1_000_000_000, Valid: true}},
		{"receipt", "1970-01-01T00:00:00Z", `{}`, sql.NullInt64{Valid: true}},
		{"zero", "", `{}`, sql.NullInt64{}},
		{"out of range", "", `{"started_at":"2500-01-01T00:00:00Z"}`, sql.NullInt64{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := sqlStoreRecord("c", tc.name, tc.generation)
			rec.ReceivedAt = tc.received
			require.NoError(t, store.writeGenerations([]generationRecord{rec}))
			var got sql.NullInt64
			require.NoError(t, store.db.QueryRow(`SELECT point_ns FROM generation WHERE gen_id=?`, tc.name).Scan(&got))
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSQLStoreIdentityAndFTS(t *testing.T) {
	store, _ := newTestSQLStore(t)
	require.NoError(t, store.writeGenerations([]generationRecord{
		sqlStoreRecord("a", "g", `{"conversation_title":"obsolete"}`),
		sqlStoreRecord("b", "g", `{"conversation_title":"elsewhere"}`),
		sqlStoreRecord("a", " g ", `{"conversation_title":"spaced"}`),
		sqlStoreRecord("a", "", `{}`),
		sqlStoreRecord("a", "  ", `{"id":" "}`),
	}))
	var original int64
	require.NoError(t, store.db.QueryRow(`SELECT rowid FROM generation WHERE conv_id='a' AND gen_id='g'`).Scan(&original))
	require.NoError(t, store.writeGenerations([]generationRecord{
		sqlStoreRecord("a", "g", `{"conversation_title":"intermediate"}`),
		sqlStoreRecord("a", "  ", `{"id":"g","conversation_title":"replacement"}`),
	}))
	assert.Equal(t, 4, testSQLConversation(t, store, "a").Calls)
	assert.Equal(t, "replacement", testSQLConversation(t, store, "a").Title)
	assert.Equal(t, "elsewhere", testSQLConversation(t, store, "b").Title)
	assert.Equal(t, 2, testSQLCount(t, store, `SELECT count(*) FROM generation WHERE gen_id IS NULL`))
	assert.Equal(t, 1, testSQLCount(t, store, `SELECT count(*) FROM generation WHERE gen_id=' g '`))
	assert.Equal(t, 0, testSQLCount(t, store, `SELECT count(*) FROM gen_fts WHERE gen_fts MATCH 'obsolete OR intermediate'`))
	var id int64
	require.NoError(t, store.db.QueryRow(`SELECT g.rowid FROM gen_fts JOIN generation g ON g.rowid=gen_fts.rowid
		WHERE gen_fts MATCH 'repl*' AND gen_fts.conv_id='a' AND g.gen_id='g'`).Scan(&id))
	assert.Equal(t, original, id)
}

func TestSQLStoreBatchPopulatesRowIDs(t *testing.T) {
	store, _ := newTestSQLStore(t)
	rows := make([]sqlGeneration, 201)
	for i := range rows {
		var id string
		if i%2 == 1 {
			id = fmt.Sprintf("g%d", i)
		}
		row, err := sqlGenerationFromRecord(sqlStoreRecord("c", id, fmt.Sprintf(`{"conversation_title":"word%d"}`, i)))
		require.NoError(t, err)
		rows[i] = row
	}
	for round := 1; round <= 2; round++ {
		tx, err := store.db.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		require.NoError(t, applySQLGenerations(t.Context(), tx, rows))
		require.NoError(t, tx.Commit())
		for i, row := range rows {
			require.Positive(t, row.RowID)
			assert.Equal(t, 1, testSQLCount(t, store, `SELECT count(*) FROM gen_fts WHERE rowid=? AND gen_fts MATCH ?`, row.RowID, fmt.Sprintf("word%d", i)))
			rows[i].RowID = 0
		}
		assert.Equal(t, 101*round+100, testSQLConversation(t, store, "c").Calls)
	}
}

func TestSQLStoreReplayRecords(t *testing.T) {
	s, store := newMigrationTestStore(t)
	s.sql = store
	const first = `{"output":[{"parts":[{"tool_call":{"name":"first"}}]}]}`
	const next = `{"input":[{"parts":[{"text":"prompt"}]}],"output":[{"parts":[{"text":"answer"},{"tool_call":{"name":"next"}}]}]}`
	require.NoError(t, store.writeGenerations([]generationRecord{
		sqlStoreRecord("a", "g", first), sqlStoreRecord("a", "remove", first),
		sqlStoreRecord("a", "", first), sqlStoreRecord("a", "", first),
		sqlStoreRecord("b", "bad", `{"output":42}`),
	}))
	id := testSQLCount(t, store, `SELECT rowid FROM generation WHERE gen_id='g'`)
	require.Equal(t, 5, testSQLCount(t, store, `SELECT count(*) FROM replay_record`))
	require.NoError(t, store.writeGenerations([]generationRecord{
		sqlStoreRecord("a", "g", next), sqlStoreRecord("a", "remove", `{}`),
	}))
	var digest, data []byte
	var codec string
	require.NoError(t, store.db.QueryRow(`SELECT digest,codec,record FROM replay_record WHERE rowid=?`, id).Scan(&digest, &codec, &data))
	line, err := decodeSQLRaw(codec, data)
	require.NoError(t, err)
	require.Contains(t, string(line), `"next"`)
	for _, removed := range []string{"first", "prompt", "answer"} {
		require.NotContains(t, string(line), removed)
	}
	raw, err := encodeJSONLRecord(sqlStoreRecord("a", "g", next))
	require.NoError(t, err)
	require.Equal(t, recordVersion(raw[:len(raw)-1]), recordVersionFromDigest(digest))
	require.Equal(t, 4, testSQLCount(t, store, `SELECT count(*) FROM replay_record`))
	require.Equal(t, 2, testSQLCount(t, store, `SELECT count(*) FROM replay_record r JOIN generation g ON g.rowid=r.rowid WHERE g.gen_id IS NULL`))
	require.NoError(t, newStoreMigrator(s).reset(t.Context(), "a"))
	require.Equal(t, 1, testSQLCount(t, store, `SELECT count(*) FROM replay_record`))
	require.Equal(t, 1, testSQLCount(t, store, `SELECT count(*) FROM replay_record WHERE conv_id='b' AND record IS NULL`))
}

func TestSQLStoreRollsBackGenerationSummaryAndFTS(t *testing.T) {
	store, _ := newTestSQLStore(t)
	require.NoError(t, store.writeGenerations([]generationRecord{sqlStoreRecord("c", "g", `{"conversation_title":"original","output":[{"parts":[{"tool_call":{}}]}]}`)}))
	before := testSQLConversation(t, store, "c")
	_, err := store.db.Exec(`CREATE TRIGGER reject_summary BEFORE UPDATE ON conversation BEGIN SELECT RAISE(ABORT,'summary failed'); END`)
	require.NoError(t, err)
	err = store.writeGenerations([]generationRecord{
		sqlStoreRecord("c", "g", `{"conversation_title":"replacement"}`),
		sqlStoreRecord("c", "new", `{"conversation_title":"appended"}`),
	})
	require.ErrorContains(t, err, "summary failed")
	assert.Equal(t, before, testSQLConversation(t, store, "c"))
	assert.Equal(t, 1, testSQLCount(t, store, `SELECT count(*) FROM replay_record WHERE record IS NOT NULL`))
	assert.Equal(t, 1, testSQLCount(t, store, `SELECT count(*) FROM generation`))
	assert.Equal(t, 1, testSQLCount(t, store, `SELECT count(*) FROM generation WHERE body='original'`))
	assert.Equal(t, 1, testSQLCount(t, store, `SELECT count(*) FROM gen_fts WHERE gen_fts MATCH 'original'`))
	assert.Equal(t, 0, testSQLCount(t, store, `SELECT count(*) FROM gen_fts WHERE gen_fts MATCH 'appended OR replacement'`))
}

func TestApplySQLGenerationsCancelled(t *testing.T) {
	store, _ := newTestSQLStore(t)
	row, err := sqlGenerationFromRecord(sqlStoreRecord("c", "g", `{}`))
	require.NoError(t, err)
	tx, err := store.db.Begin()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, applySQLGenerations(ctx, tx, []sqlGeneration{row}), context.Canceled)
	var count int
	require.NoError(t, tx.QueryRow(`SELECT count(*) FROM generation`).Scan(&count))
	assert.Zero(t, count)
	require.NoError(t, tx.Rollback())
}

func TestSQLStoreIncrementalMatchesRecompute(t *testing.T) {
	store, _ := newTestSQLStore(t)
	records := []generationRecord{
		sqlStoreRecord("c", "first", `{"agent_name":"z/reviewer","model":{"name":"z"},"call_error":"failed",
			"conversation_title":"First","tags":{"cwd":"/first","git.branch":"main","repo":"r"},
			"started_at":"2023-01-02T00:00:00Z","usage":{"input_tokens":8,"output_tokens":3,"reasoning_tokens":1}}`),
		sqlStoreRecord("c", "second", `{"agent_name":"a","model":{"name":"a"},"conversation_title":"Second",
			"tags":{"cwd":"/second"},"started_at":"2023-01-01T00:00:00Z","completed_at":"2023-01-03T00:00:00Z",
			"metadata":{"agento11y.import.backfill":true},"usage":{"input_tokens":4,"cache_read_input_tokens":2}}`),
		sqlStoreRecord("c", "third", `{"agent_name":"a","model":{"name":"a"},"usage":{"cache_write_input_tokens":3}}`),
	}
	var total int64
	for _, rec := range records {
		require.NoError(t, store.writeGenerations([]generationRecord{rec}))
		line, err := json.Marshal(rec)
		require.NoError(t, err)
		total += int64(len(line))
	}
	before := testSQLConversation(t, store, "c")
	assert.Equal(t, total, before.RawBytes)
	assert.Equal(t, 3, before.Calls)
	assert.EqualValues(t, 12, before.InputTokens)
	assert.Equal(t, `["a","z/reviewer"]`, before.Agents)
	assert.Equal(t, `["a","z"]`, before.Models)
	assert.Equal(t, "First", before.Title)
	assert.Equal(t, "/first", before.Workspace)
	assert.Equal(t, "main", before.Branch)
	assert.Equal(t, "r", before.Repo)
	assert.Equal(t, 1, before.Subagents)
	assert.Equal(t, "err", before.Status)
	assert.Equal(t, "2023-01-01", before.StartedAt.Format(time.DateOnly))
	assert.Equal(t, "2023-01-02", before.LastCaptureAt.Format(time.DateOnly))
	assert.Equal(t, "2024-01-01", before.Activity.Format(time.DateOnly))
	assert.Equal(t, before.Activity, before.SortActivity)

	_, err := store.db.Exec(`CREATE TABLE changed(id TEXT);
		CREATE TRIGGER count_summaries AFTER UPDATE ON conversation BEGIN INSERT INTO changed VALUES(NEW.conv_id); END`)
	require.NoError(t, err)
	require.NoError(t, store.writeGenerations(records))
	assert.Equal(t, 1, testSQLCount(t, store, `SELECT count(*) FROM changed`))
	after := testSQLConversation(t, store, "c")
	assert.NotEmpty(t, after.Revision)
	assert.NotEqual(t, before.Revision, after.Revision)
	before.Revision = after.Revision
	assert.Equal(t, before, after)

	require.NoError(t, store.writeGenerations([]generationRecord{sqlStoreRecord("c", "first", `{}`)}))
	replaced := testSQLConversation(t, store, "c")
	assert.Equal(t, "Second", replaced.Title)
	assert.Equal(t, "/second", replaced.Workspace)
	assert.Equal(t, "ok", replaced.Status)
	assert.Equal(t, `["a"]`, replaced.Agents)
	assert.Zero(t, replaced.Subagents)
	assert.Zero(t, replaced.LastCaptureAt)
	assert.EqualValues(t, 4, replaced.InputTokens)
}

func TestSQLStoreAppendDoesNotRescanEarlierRows(t *testing.T) {
	store, _ := newTestSQLStore(t)
	require.NoError(t, store.writeGenerations([]generationRecord{sqlStoreRecord("c", "first", `{"usage":{"input_tokens":1}}`)}))
	// Only a rescan can pick up this change. A new generation must add to
	// the stored total, while a replacement must recompute from the rows.
	_, err := store.db.Exec(`UPDATE generation SET in_tok=100 WHERE gen_id='first'`)
	require.NoError(t, err)
	second := sqlStoreRecord("c", "second", `{"usage":{"input_tokens":2}}`)
	require.NoError(t, store.writeGenerations([]generationRecord{second}))
	assert.EqualValues(t, 3, testSQLConversation(t, store, "c").InputTokens)
	require.NoError(t, store.writeGenerations([]generationRecord{second}))
	assert.EqualValues(t, 102, testSQLConversation(t, store, "c").InputTokens)
}

func TestSQLStoreFutureActivityKeepsOriginalSortTime(t *testing.T) {
	store, _ := newTestSQLStore(t)
	before := time.Now().UTC()
	future := before.Add(24 * time.Hour)
	rec := sqlStoreRecord("c", "future", `{}`)
	rec.ReceivedAt = future.Format(time.RFC3339Nano)
	earlier := sqlStoreRecord("c", "earlier", `{}`)
	earlier.ReceivedAt = future.Add(-time.Hour).Format(time.RFC3339Nano)
	require.NoError(t, store.writeGenerations([]generationRecord{earlier, rec}))
	first := testSQLConversation(t, store, "c")
	assert.Equal(t, future, first.Activity)
	assert.False(t, first.SortActivity.Before(before))
	assert.False(t, first.SortActivity.After(time.Now()))
	backfill := sqlStoreRecord("c", "backfill", `{}`)
	for _, next := range []generationRecord{backfill, backfill, rec, earlier} {
		require.NoError(t, store.writeGenerations([]generationRecord{next}))
		got := testSQLConversation(t, store, "c")
		assert.Equal(t, first.Activity, got.Activity)
		assert.Equal(t, first.SortActivity, got.SortActivity)
	}
}

func BenchmarkSQLStore1000IndividualAppends(b *testing.B) {
	store, _ := newTestSQLStore(b)
	records := make([]generationRecord, 1000)
	for i := range records {
		records[i] = sqlStoreRecord("", fmt.Sprintf("g%d", i), `{"agent_name":"agent","model":{"name":"model"},"usage":{"input_tokens":10}}`)
	}
	var first, last time.Duration
	var iteration int
	b.ReportAllocs()
	for b.Loop() {
		iteration++
		id := fmt.Sprintf("c%d", iteration)
		start := time.Now()
		for i := range records {
			if i == 900 {
				start = time.Now()
			}
			records[i].ConversationID = id
			if err := store.writeGenerations(records[i : i+1]); err != nil {
				b.Fatal(err)
			}
			if i == 99 {
				first += time.Since(start)
			}
		}
		last += time.Since(start)
	}
	b.ReportMetric(float64(first.Nanoseconds())/float64(100*b.N), "ns/early-append")
	b.ReportMetric(float64(last.Nanoseconds())/float64(100*b.N), "ns/late-append")
}
