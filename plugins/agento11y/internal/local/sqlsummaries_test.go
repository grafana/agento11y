package local

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSQLiteSummaryCache(t *testing.T) {
	when := mustParse(t, "2026-08-21T10:00:00Z")
	replacement := func() agento11y.Generation {
		return agento11y.Generation{StartedAt: when, Usage: agento11y.TokenUsage{InputTokens: 20}}
	}
	for _, tc := range []struct {
		name    string
		change  func(*testing.T, *Storage)
		want    map[string]int64
		changed map[string]bool
	}{
		{name: "unchanged", want: map[string]int64{"c1": 10, "c2": 1}},
		{
			name: "local upsert at unchanged activity",
			change: func(t *testing.T, storage *Storage) {
				writeGen(t, storage, "c1", "g1", replacement(), when.Format(time.RFC3339Nano))
			},
			want: map[string]int64{"c1": 20, "c2": 1}, changed: map[string]bool{"c1": true},
		},
		{
			name: "other writer upsert at unchanged activity",
			change: func(t *testing.T, storage *Storage) {
				writer, err := NewStorage(storage.Dir())
				require.NoError(t, err)
				require.NoError(t, writer.openSQL(nil))
				t.Cleanup(func() { _ = writer.Close() })
				writeGen(t, writer, "c1", "g1", replacement(), when.Format(time.RFC3339Nano))
			},
			want: map[string]int64{"c1": 20, "c2": 1}, changed: map[string]bool{"c1": true},
		},
		{
			name: "older append leaves activity unchanged",
			change: func(t *testing.T, storage *Storage) {
				gen := replacement()
				gen.StartedAt = when.Add(-time.Hour)
				writeGen(t, storage, "c1", "older", gen, when.Format(time.RFC3339Nano))
			},
			want: map[string]int64{"c1": 30, "c2": 1}, changed: map[string]bool{"c1": true},
		},
		{
			name: "generation IDs are local to a conversation",
			change: func(t *testing.T, storage *Storage) {
				writeGen(t, storage, "c2", "g1", replacement(), when.Format(time.RFC3339Nano))
			},
			want: map[string]int64{"c1": 10, "c2": 21}, changed: map[string]bool{"c2": true},
		},
		{
			name: "rolled back changes keep cached projections",
			change: func(t *testing.T, storage *Storage) {
				row, err := sqlGenerationFromRecord(generationRecord{
					ConversationID: "c1", GenerationID: "g1", Generation: mustJSON(t, replacement()),
					ReceivedAt: when.Format(time.RFC3339Nano),
				})
				require.NoError(t, err)
				tx, err := storage.sql.db.BeginTx(t.Context(), nil)
				require.NoError(t, err)
				require.NoError(t, applySQLGenerations(t.Context(), tx, []sqlGeneration{row}))
				require.NoError(t, tx.Rollback())
			},
			want: map[string]int64{"c1": 10, "c2": 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage := newSQLiteStorage(t)
			for _, seed := range []struct {
				conv, id string
				tokens   int64
			}{{"c1", "g1", 10}, {"c2", "g2", 1}} {
				writeGen(t, storage, seed.conv, seed.id, agento11y.Generation{
					StartedAt: when, Usage: agento11y.TokenUsage{InputTokens: seed.tokens},
				}, when.Format(time.RFC3339Nano))
			}
			first := loadTestSummaries(t, storage)
			if tc.change != nil {
				tc.change(t, storage)
			}
			second := loadTestSummaries(t, storage)
			require.Len(t, second, len(tc.want))
			assert.Equal(t, len(tc.want), cachedSummaryCount(&storage.sqlSummaries))
			for id, tokens := range tc.want {
				require.Contains(t, second, id)
				assert.Equal(t, tokens, second[id].summary.InputTokens)
				if tc.changed[id] {
					assert.NotSame(t, first[id], second[id], "changed conversation %s", id)
				} else {
					assert.Same(t, first[id], second[id], "unchanged conversation %s", id)
				}
				assert.Equal(t, first[id].summary.LastActivity, second[id].summary.LastActivity)
			}
		})
	}
}

func loadTestSummaries(t *testing.T, s *Storage) map[string]*fileSummary {
	t.Helper()
	v, err := s.beginRead(t.Context())
	require.NoError(t, err)
	defer v.close()
	if s.sql != nil {
		require.NotNil(t, v.tx)
	}
	files, err := v.queryConversationFiles()
	require.NoError(t, err)
	entries := make(map[string]*fileSummary, len(files))
	for _, file := range files {
		entries[file.id], err = v.summaryEntryContext(t.Context(), file, nil)
		require.NoError(t, err)
	}
	return entries
}

func TestSQLiteReadViewKeepsRevisionAndGenerationsTogether(t *testing.T) {
	s := newSQLiteStorage(t)
	const when = "2026-08-21T10:00:00Z"
	write := func(tokens int64, title string) {
		writeGen(t, s, "c", "g", agento11y.Generation{
			StartedAt: mustParse(t, when), Usage: agento11y.TokenUsage{InputTokens: tokens},
			ConversationTitle: title,
		}, when)
	}
	write(10, "original")
	v, err := s.beginRead(t.Context())
	require.NoError(t, err)
	defer v.close()
	files, err := v.queryConversationFiles()
	require.NoError(t, err)
	require.Len(t, files, 1)

	terms := []string{"original"}
	bodies, err := v.tx.QueryContext(t.Context(), `SELECT rowid, conv_id, body FROM generation`)
	require.NoError(t, err)
	scores, err := scoreSearchRows(bodies, terms)
	require.NoError(t, err)
	require.True(t, scores["c"].matchesAll())

	// The re-export commits between scoring and snippet retrieval, and
	// between the revision lookup and cold decode.
	write(20, "replacement")
	hits := []SearchHit{{ID: "c"}}
	require.NoError(t, v.loadSearchHits(hits, scores, terms))
	assert.Equal(t, "original", hits[0].Snippet)
	entry, err := v.summaryEntryContext(t.Context(), files[0], nil)
	require.NoError(t, err)
	assert.Equal(t, int64(10), entry.summary.InputTokens)
	rows, _, total, err := v.listConversationsSQL(t.Context(), ConversationListOptions{}, 1)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(10), rows[0].TokenBucketsByModel[""].FreshInput)
	points, _, err := v.tokenUsagePointsSQL(t.Context(), TokenUsageOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(10), sumFreshInput(points))
	assert.Equal(t, int64(20), loadTestSummaries(t, s)["c"].summary.InputTokens)
}

func TestSQLiteSummaryRetriesDecodeFailure(t *testing.T) {
	s := newSQLiteStorage(t)
	writeGen(t, s, "c", "g", agento11y.Generation{}, "2026-08-21T10:00:00Z")
	_, err := s.sql.db.Exec(`UPDATE generation SET raw_codec = 'unknown'`)
	require.NoError(t, err)
	points, _, err := s.TokenUsagePoints(t.Context(), TokenUsageOptions{})
	require.NoError(t, err, "the plain chart needs only indexed times and usage columns")
	require.Len(t, points, 1)
	_, err = s.ConversationDetailContext(t.Context(), "c")
	require.ErrorContains(t, err, "unknown raw codec")
	_, err = s.sql.db.Exec(`UPDATE generation SET projection = x'00'`)
	require.NoError(t, err)
	opts := ConversationListOptions{Exact: true}
	_, _, err = s.ListConversations(t.Context(), opts)
	require.ErrorContains(t, err, "invalid generation record")
	assert.Zero(t, cachedSummaryCount(&s.sqlSummaries))
	_, err = s.sql.db.Exec(`UPDATE generation SET projection = '{}'`)
	require.NoError(t, err)
	rows, _, err := s.ListConversations(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, []string{"c"}, summaryIDs(rows))
}

func TestSQLiteSortActivityOnlyOrdersTheList(t *testing.T) {
	s := newSQLiteStorage(t)
	at := mustParse(t, "2026-08-21T10:00:00Z")
	future := at.AddDate(100, 0, 0)
	clamped := at.Add(-time.Hour)
	for id, started := range map[string]time.Time{"older": at.Add(-2 * time.Hour), "future": future, "newer": at} {
		writeGen(t, s, id, "g", agento11y.Generation{AgentName: "pi", StartedAt: started}, started.Format(time.RFC3339Nano))
	}
	_, err := s.sql.db.Exec(`UPDATE conversation SET sort_activity=? WHERE conv_id='future'`, clamped)
	require.NoError(t, err)
	for _, exact := range []bool{false, true} {
		opts := ConversationListOptions{Limit: 2, Exact: exact}
		page, next, _, err := s.ListConversationsPage(t.Context(), opts)
		require.NoError(t, err)
		require.Equal(t, []string{"newer", "future"}, summaryIDs(page))
		assert.Equal(t, future, page[1].LastActivity)
		require.NotNil(t, next)
		assert.Equal(t, clamped, next.ModTime)
		opts.After = next
		page, _, _, err = s.ListConversationsPage(t.Context(), opts)
		require.NoError(t, err)
		assert.Equal(t, []string{"older"}, summaryIDs(page))
		opts.Since = future
		rows, _, err := s.ListConversations(t.Context(), opts)
		require.NoError(t, err)
		assert.Equal(t, []string{"future"}, summaryIDs(rows))
	}
	assertTokenPointsMatchMetrics(t, s, ConversationListOptions{Agent: "pi", Since: future})
}

func TestSQLiteSummarySkippedLines(t *testing.T) {
	s, db := newMigrationTestStore(t)
	const received = "2026-08-21T12:00:00.123456789+02:00"
	writeGen(t, s, "partial", "g", agento11y.Generation{}, received)
	appendRaw(t, s.Path(filepath.Join(ConversationsDir, "partial.jsonl")), "bad\n")
	appendRaw(t, s.Path(filepath.Join(ConversationsDir, "invalid.jsonl")), "bad\ntruncated")
	s.sql = db
	runTestMigration(t, s)
	require.NoError(t, os.Rename(s.Path(ConversationsDir), s.Path("hidden")))

	entries := loadTestSummaries(t, s)
	require.Len(t, entries, 2)
	assert.True(t, entries["partial"].ok)
	assert.Equal(t, mustParse(t, received).UTC(), entries["partial"].summary.LastActivity, "SQLite keeps the instant in UTC")
	assert.Equal(t, 1, entries["partial"].skipped)
	assert.False(t, entries["invalid"].ok)
	assert.Equal(t, 2, entries["invalid"].skipped)
	for _, exact := range []bool{false, true} {
		rows, total, err := s.ListConversations(t.Context(), ConversationListOptions{Exact: exact})
		require.NoError(t, err)
		assert.Equal(t, []string{"partial"}, summaryIDs(rows))
		assert.Equal(t, 2, total)
	}
	detail, err := s.ConversationDetailContext(t.Context(), "invalid")
	require.ErrorContains(t, err, "2 unreadable record(s)")
	assert.Nil(t, detail)
	detail, err = s.ConversationDetailContext(t.Context(), "partial")
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Len(t, detail.Generations, 1)
}
