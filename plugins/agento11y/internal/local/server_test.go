package local

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/go/agento11y/model"
	"github.com/grafana/agento11y/go/proto/agento11y/wire"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/guard"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/grafana/agento11y/plugins/agento11y/internal/localhealth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// httptest.NewRequest defaults to example.com, which the server refuses.
func newLocalRequest(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.Host = "127.0.0.1:8765"
	return req
}

func TestServer_OTLPGenerationHealthCapability(t *testing.T) {
	s, _ := newTestServer(t)
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/healthz", nil))
	require.Equal(t, http.StatusOK, rr.Code)
	var health struct {
		Status       string   `json:"status"`
		Capabilities []string `json:"capabilities"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &health))
	assert.Equal(t, "ok", health.Status)
	assert.Contains(t, health.Capabilities, localhealth.OTelGenerationCapability)
}

func TestServer_OTLPBodyLimits(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		size       int
		gzip       bool
		status     int
	}{
		{name: "traces exact limit", path: otlpTracesPath, size: maxOTLPTraceBodyBytes, status: http.StatusOK},
		{name: "traces wire over limit", path: otlpTracesPath, size: maxOTLPTraceBodyBytes + 1, status: http.StatusRequestEntityTooLarge},
		{name: "traces expanded exact limit", path: otlpTracesPath, size: maxOTLPTraceBodyBytes, gzip: true, status: http.StatusOK},
		{name: "traces expanded over limit", path: otlpTracesPath, size: maxOTLPTraceBodyBytes + 1, gzip: true, status: http.StatusRequestEntityTooLarge},
		{name: "metrics exact limit", path: otlpMetricsPath, size: maxOTLPBodyBytes, status: http.StatusOK},
		{name: "metrics wire over limit", path: otlpMetricsPath, size: maxOTLPBodyBytes + 1, status: http.StatusRequestEntityTooLarge},
		{name: "metrics expanded exact limit", path: otlpMetricsPath, size: maxOTLPBodyBytes, gzip: true, status: http.StatusOK},
		{name: "metrics expanded over limit", path: otlpMetricsPath, size: maxOTLPBodyBytes + 1, gzip: true, status: http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t)
			body := bytes.Repeat([]byte(" "), tc.size)
			copy(body, "{}")
			if tc.gzip {
				body = gzipBytes(t, body)
			}
			req := newLocalRequest(http.MethodPost, tc.path, bytes.NewReader(body))
			req.Header.Set("Content-Type", wire.ContentTypeJSON)
			if tc.gzip {
				req.Header.Set("Content-Encoding", "gzip")
			}
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			require.Equal(t, tc.status, rr.Code, rr.Body.String())
		})
	}
}

func TestServer_GenerationsExport_ValidatesCompleteBatch(t *testing.T) {
	for _, tc := range []struct {
		name, last string
		status     int
	}{
		{name: "bad conversation", last: `{"id":"bad","conversation_id":"../escape"}`, status: http.StatusBadRequest},
		// The request fits below 64 MiB but HTML escaping in the final JSONL
		// record expands every '<' sixfold. No earlier conversation may write.
		{name: "escaped record", last: `{"id":"large","conversation_id":"conv-b","extra":"` + strings.Repeat("<", maxJSONLRecordBytes/6) + `"}`, status: http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, storage, _ := newTestServerStorage(t)
			opener := &countingOpener{}
			storage.openAppend = opener.open
			body := `{"generations":[{"id":"first","conversation_id":"conv-a"},` + tc.last + `]}`
			require.Less(t, len(body), maxGenerationBodyBytes)
			resp := post(t, s, "/api/v1/generations:export", wire.ContentTypeJSON, body)
			defer resp.Body.Close()
			require.Equal(t, tc.status, resp.StatusCode)
			opens, _ := opener.counts()
			assert.Zero(t, opens)
			assertConversationDirEmpty(t, storage)
		})
	}
}

func TestJSONLRecordEncodedSizeLimit(t *testing.T) {
	// A string record adds two quotes and one newline.
	for _, tc := range []struct {
		name     string
		length   int
		tooLarge bool
	}{
		{name: "one byte below", length: maxJSONLRecordBytes - 4},
		{name: "equal", length: maxJSONLRecordBytes - 3, tooLarge: true},
		{name: "above", length: maxJSONLRecordBytes - 2, tooLarge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := encodeJSONLRecord(strings.Repeat("x", tc.length))
			if tc.tooLarge {
				require.ErrorIs(t, err, errJSONLRecordTooLarge)
				return
			}
			require.NoError(t, err)
			require.Len(t, encoded, maxJSONLRecordBytes-1)
			storage := newStorage(t)
			path := storage.Path("boundary.jsonl")
			require.NoError(t, os.WriteFile(path, encoded, 0o600))
			visited := 0
			skipped, err := scanJSONL(path, func(line []byte) (int, bool) {
				return len(line), json.Valid(line)
			}, func(n int) { visited++; assert.Equal(t, len(encoded)-1, n) })
			require.NoError(t, err)
			assert.Zero(t, skipped)
			assert.Equal(t, 1, visited)
		})
	}
}

func TestAppendJSONLValidatesBatchBeforeOpen(t *testing.T) {
	storage := newStorage(t)
	opener := &countingOpener{}
	storage.openAppend = opener.open
	written, err := appendJSONL(storage, "bad.jsonl", []json.RawMessage{json.RawMessage(`{"valid":true}`), json.RawMessage(`{`)})
	require.Error(t, err)
	assert.Zero(t, written)
	opens, _ := opener.counts()
	assert.Zero(t, opens)
}

func TestServer_GenerationsExport_RecordsAndAccepts(t *testing.T) {
	s, dir := newTestServer(t)
	body := `{"generations":[
		{"id":"gen-1","conversation_id":"conv-A","model":{"name":"m1"}},
		{"id":"gen-2","conversation_id":"conv-A"}
	]}`
	resp := post(t, s, "/api/v1/generations:export", "application/json", body)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var out generationsResponse
	decodeJSON(t, resp.Body, &out)
	require.Len(t, out.Results, 2)
	assert.True(t, out.Results[0].Accepted)
	assert.True(t, out.Results[1].Accepted)
	assert.Equal(t, "gen-1", out.Results[0].GenerationID)

	// A runtime may send Fetch Metadata without an Origin. Ingest skips that
	// check so a runtime update cannot stop local capture.
	req := newLocalRequest(http.MethodPost, "/api/v1/generations:export", strings.NewReader(
		`{"generations":[{"id":"gen-3","conversation_id":"conv-A"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	// All generations belong to conv-A so they share one file.
	lines := readLines(t, filepath.Join(dir, ConversationsDir, "conv-A.jsonl"))
	require.Len(t, lines, 3)
	var rec generationRecord
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &rec))
	assert.Equal(t, "gen-1", rec.GenerationID)
	assert.Equal(t, "conv-A", rec.ConversationID)
	assert.NotEmpty(t, rec.ReceivedAt)
	assert.JSONEq(t, `{"id":"gen-1","conversation_id":"conv-A","model":{"name":"m1"}}`, string(rec.Generation))
	assert.Contains(t, lines[2], `"id":"gen-3"`)
}

// TestServer_GenerationsExport_StampsLastActivity covers the ordering key
// ingest writes: a conversation file's modification time is the newest
// activity the batch carried for it, and a later import of older turns
// leaves it where it was, so the conversation keeps its place among
// today's.
func TestServer_GenerationsExport_StampsLastActivity(t *testing.T) {
	s, dir := newTestServer(t)
	live := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	earlier := live.Add(-30 * time.Minute)
	backfill := live.Add(-90 * 24 * time.Hour)
	stamp := func() time.Time {
		t.Helper()
		info, err := os.Stat(filepath.Join(dir, ConversationsDir, "conv-A.jsonl"))
		require.NoError(t, err)
		return info.ModTime()
	}
	export := func(body string) {
		t.Helper()
		resp := post(t, s, "/api/v1/generations:export", "application/json", body)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}

	// One request, two turns of the same conversation, out of order.
	export(fmt.Sprintf(`{"generations":[
		{"id":"gen-2","conversation_id":"conv-A","started_at":%q,"completed_at":%q},
		{"id":"gen-1","conversation_id":"conv-A","started_at":%q,"completed_at":%q}
	]}`,
		live.Add(-time.Minute).Format(time.RFC3339Nano), live.Format(time.RFC3339Nano),
		earlier.Add(-time.Minute).Format(time.RFC3339Nano), earlier.Format(time.RFC3339Nano)))
	assert.WithinDuration(t, live, stamp(), time.Second, "the newest activity in the batch")

	// A history import appending months-old turns to the same conversation.
	export(fmt.Sprintf(`{"generations":[
		{"id":"gen-0","conversation_id":"conv-A","started_at":%q,"completed_at":%q}
	]}`, backfill.Add(-time.Minute).Format(time.RFC3339Nano), backfill.Format(time.RFC3339Nano)))
	assert.WithinDuration(t, live, stamp(), time.Second, "a backfill must not sink a live conversation")

	// The list bounds on that stamp, so a conversation that started before
	// the range but finished inside it remains visible.
	since := live.Add(-30 * time.Second).Format(time.RFC3339Nano)
	req := newLocalRequest(http.MethodGet, "/api/v1/conversations?since="+url.QueryEscape(since), nil)
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), `"id":"conv-A"`)
}

func TestServer_GenerationsExport_RejectsMissingAndUnsafeConversationID(t *testing.T) {
	s, dir := newTestServer(t)
	body := `{"generations":[
		{"id":"missing-conv"},
		{"id":"bad-path","conversation_id":"../runs"}
	]}`
	resp := post(t, s, "/api/v1/generations:export", "application/json", body)
	defer resp.Body.Close()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assertConversationDirEmpty(t, &Storage{dir: dir})
}

func TestServer_GenerationsExport_AppendsByConversation(t *testing.T) {
	s, dir := newTestServer(t)
	postDiscard(t, s, "/api/v1/generations:export", "application/json", `{"generations":[{"id":"gen-a","conversation_id":"conv-shared"}]}`)
	postDiscard(t, s, "/api/v1/generations:export", "application/json", `{"generations":[{"id":"gen-b","conversation_id":"conv-shared"}]}`)

	lines := readLines(t, filepath.Join(dir, ConversationsDir, "conv-shared.jsonl"))
	require.Len(t, lines, 2)
	var first, second generationRecord
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &first))
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &second))
	assert.Equal(t, "gen-a", first.GenerationID)
	assert.Equal(t, "gen-b", second.GenerationID)
}

// TestServer_GenerationsExport_BatchesPerConversation covers the batched
// ingest path: one request opens each conversation file once, per-record
// results stay in request order, a mid-batch write failure keeps the
// records written before it accepted, and a conversations directory removed
// under the running server (a cleanup script, a synced state directory) is
// recreated.
func TestServer_GenerationsExport_BatchesPerConversation(t *testing.T) {
	cases := []struct {
		name           string
		convIDs        []string // one generation per entry, in request order
		failWriteAfter int
		removeDir      bool
		wantAccepted   []bool
		wantOpens      int
		wantLines      map[string]int
	}{
		{
			name:         "five generations one conversation",
			convIDs:      []string{"conv-A", "conv-A", "conv-A", "conv-A", "conv-A"},
			wantAccepted: []bool{true, true, true, true, true},
			wantOpens:    1,
			wantLines:    map[string]int{"conv-A": 5},
		},
		{
			name:         "interleaved conversations open once each",
			convIDs:      []string{"conv-A", "conv-B", "conv-A", "conv-B", "conv-A"},
			wantAccepted: []bool{true, true, true, true, true},
			wantOpens:    2,
			wantLines:    map[string]int{"conv-A": 3, "conv-B": 2},
		},
		{
			name:           "third append fails",
			convIDs:        []string{"conv-A", "conv-A", "conv-A", "conv-A", "conv-A"},
			failWriteAfter: 2,
			wantAccepted:   []bool{true, true, false, false, false},
			wantOpens:      1,
			wantLines:      map[string]int{"conv-A": 2},
		},
		{
			name:         "missing conversations dir is recreated",
			convIDs:      []string{"conv-A", "conv-A"},
			removeDir:    true,
			wantAccepted: []bool{true, true},
			wantOpens:    1,
			wantLines:    map[string]int{"conv-A": 2},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, storage, dir := newTestServerStorage(t)
			opener := &countingOpener{failWriteAfter: tc.failWriteAfter}
			storage.openAppend = opener.open
			if tc.removeDir {
				require.NoError(t, os.RemoveAll(filepath.Join(dir, ConversationsDir)))
			}

			gens := make([]string, 0, len(tc.convIDs))
			for i, convID := range tc.convIDs {
				gens = append(gens, fmt.Sprintf(`{"id":"gen-%d","conversation_id":%q}`, i, convID))
			}
			resp := post(t, srv, "/api/v1/generations:export", "application/json",
				`{"generations":[`+strings.Join(gens, ",")+`]}`)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)

			var out generationsResponse
			decodeJSON(t, resp.Body, &out)
			require.Len(t, out.Results, len(tc.convIDs))
			for i, want := range tc.wantAccepted {
				assert.Equal(t, fmt.Sprintf("gen-%d", i), out.Results[i].GenerationID, "result %d out of request order", i)
				assert.Equal(t, want, out.Results[i].Accepted, "result %d accepted", i)
				if want {
					assert.Empty(t, out.Results[i].Error, "result %d error", i)
				} else {
					assert.NotEmpty(t, out.Results[i].Error, "result %d error", i)
				}
			}

			for convID, wantLines := range tc.wantLines {
				assert.Len(t, readLines(t, filepath.Join(dir, ConversationsDir, convID+".jsonl")), wantLines, convID)
			}
			opens, closes := opener.counts()
			assert.Equal(t, tc.wantOpens, opens, "file opens")
			assert.Equal(t, opens, closes, "every open must be closed")
		})
	}
}

func TestServer_OTLPDrainsAndReturns200(t *testing.T) {
	s, dir := newTestServer(t)
	for _, tc := range []struct {
		name        string
		path        string
		contentType string
		body        []byte
	}{
		{name: "traces json", path: "/otlp/v1/traces", contentType: "application/json", body: []byte(`{"resourceSpans":[{"resource":{"attributes":[]}}]}`)},
		{name: "metrics protobuf", path: "/otlp/v1/metrics", contentType: "application/x-protobuf", body: []byte("\x00\x01\x02\x03binary-protobuf-body")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := postBytes(t, s, tc.path, tc.contentType, tc.body)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", resp.StatusCode)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(dir, "otlp-traces.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("otlp traces should not be persisted, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "otlp-metrics.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("otlp metrics should not be persisted, stat err = %v", err)
	}
}

// A daemon with no guards.toml has no rules to enforce, so every call is
// allowed and nothing about the call is written to the store.
func TestServer_HookEvaluate_AllowsWithEmptyRuleset(t *testing.T) {
	s, dir := newTestServer(t)
	body := `{"phase":"postflight","context":{"agent_name":"x"}}`

	resp := post(t, s, "/api/v1/hooks:evaluate", "application/json", body)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out agento11y.HookEvaluateResponse
	decodeJSON(t, resp.Body, &out)
	assert.Equal(t, agento11y.HookActionAllow, out.Action)
	assert.NotNil(t, out.Evaluations)
	assert.Empty(t, out.Evaluations)

	_, err := os.Stat(filepath.Join(dir, "hooks.jsonl"))
	assert.True(t, os.IsNotExist(err), "hooks should not be persisted")
}

func TestServer_HookEvaluate_InvalidJSONReturns400(t *testing.T) {
	s, dir := newTestServer(t)
	resp := post(t, s, "/api/v1/hooks:evaluate", "application/json", `{not valid json`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)

	_, err := os.Stat(filepath.Join(dir, "hooks.jsonl"))
	assert.True(t, os.IsNotExist(err), "hooks should not be persisted")
}

func TestServer_ConversationMetrics(t *testing.T) {
	srv, storage, _ := newTestServerStorage(t)
	for _, seed := range []struct {
		conv, when, workspace string
		tokens                int64
	}{
		{conv: "conv-repo", when: "2026-08-21T10:00:00Z", workspace: "/repo", tokens: 5},
		{conv: "conv-repo", when: "2026-08-21T11:00:00Z", workspace: "/repo", tokens: 500},
		{conv: "conv-unknown", when: "2026-08-21T10:30:00Z", tokens: 7},
	} {
		writeGen(t, storage, seed.conv, seed.when, agento11y.Generation{
			StartedAt: mustParse(t, seed.when),
			Usage:     agento11y.TokenUsage{InputTokens: seed.tokens},
			Tags:      map[string]string{"cwd": seed.workspace},
		}, seed.when)
	}

	t.Run("matched count precedes limit and before is exclusive", func(t *testing.T) {
		req := newLocalRequest(http.MethodGet,
			"/api/v1/metrics/conversations?limit=1&since=2026-08-21T10:00:00Z&before=2026-08-21T11:00:00Z", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		var got struct {
			Aggregate            ConversationMetricsAggregate `json:"aggregate"`
			Conversations        []ConversationSummary        `json:"conversations"`
			MatchedConversations int                          `json:"matched_conversations"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
		assert.Equal(t, 2, got.MatchedConversations)
		assert.Equal(t, 2, got.Aggregate.Calls)
		assert.Equal(t, 0, got.Aggregate.Agents)
		assert.Equal(t, 2, got.Aggregate.Workspaces)
		assert.Equal(t, TokenBuckets{FreshInput: 12}, got.Aggregate.TokenBuckets)
		assert.Equal(t, []WorkspaceAggregate{
			{
				Sessions:            1,
				TokenBuckets:        TokenBuckets{FreshInput: 7},
				TokenBucketsByModel: map[string]TokenBuckets{"": {FreshInput: 7}},
				LastActivity:        mustParse(t, "2026-08-21T10:30:00Z"),
			},
			{
				Path:                "/repo",
				Sessions:            1,
				TokenBuckets:        TokenBuckets{FreshInput: 5},
				TokenBucketsByModel: map[string]TokenBuckets{"": {FreshInput: 5}},
				LastActivity:        mustParse(t, "2026-08-21T10:00:00Z"),
			},
		}, got.Aggregate.WorkspaceRows)
		require.Len(t, got.Conversations, 1)
		assert.Equal(t, "conv-unknown", got.Conversations[0].ID)
	})

	t.Run("token ordering precedes the limit", func(t *testing.T) {
		writeGen(t, storage, "conv-heavy", "g1", agento11y.Generation{
			StartedAt: mustParse(t, "2026-08-21T09:00:00Z"),
			Usage:     agento11y.TokenUsage{InputTokens: 100},
		}, "2026-08-21T09:00:00Z")
		req := newLocalRequest(http.MethodGet,
			"/api/v1/metrics/conversations?limit=1&order=tokens&since=2026-08-21T08:00:00Z&before=2026-08-21T11:00:00Z", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		var got struct {
			Conversations        []ConversationSummary `json:"conversations"`
			MatchedConversations int                   `json:"matched_conversations"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
		assert.Equal(t, 3, got.MatchedConversations)
		require.Len(t, got.Conversations, 1)
		assert.Equal(t, "conv-heavy", got.Conversations[0].ID, "the oldest but largest row is returned")
	})

	t.Run("present blank workspace selects unknown", func(t *testing.T) {
		req := newLocalRequest(http.MethodGet,
			"/api/v1/metrics/conversations?workspace=&since=2026-08-21T10:00:00Z&before=2026-08-21T11:00:00Z", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Contains(t, rr.Body.String(), `"id":"conv-unknown"`)
		assert.NotContains(t, rr.Body.String(), `"id":"conv-repo"`)
	})

	t.Run("invalid period and limit are rejected", func(t *testing.T) {
		for _, path := range []string{
			"/api/v1/metrics/conversations?limit=0",
			"/api/v1/metrics/conversations?since=",
			"/api/v1/metrics/conversations?before=tomorrow",
			"/api/v1/metrics/conversations?order=cost",
		} {
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, path, nil))
			assert.Equal(t, http.StatusBadRequest, rr.Code, path)
		}
	})
}

func TestServer_BranchMerges(t *testing.T) {
	srv, _, _ := newTestServerStorage(t)

	t.Run("invalid json is rejected", func(t *testing.T) {
		resp := post(t, srv, "/api/v1/metrics/branch-merges", "application/json", "{")
		defer resp.Body.Close()
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("too many branches are rejected", func(t *testing.T) {
		branches := make([]string, maxBranchMergeRows+1)
		for i := range branches {
			branches[i] = `{"name":"b` + strconv.Itoa(i) + `"}`
		}
		resp := post(t, srv, "/api/v1/metrics/branch-merges", "application/json", `{"branches":[`+strings.Join(branches, ",")+`]}`)
		defer resp.Body.Close()
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("inspects a workspace without blocking conversation metrics", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git is required for merge-status tests")
		}
		dir := t.TempDir()
		run := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_TERMINAL_PROMPT=0",
				"GIT_AUTHOR_NAME=test",
				"GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=test",
				"GIT_COMMITTER_EMAIL=test@example.com",
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		run("init", "--initial-branch=main")
		run("config", "user.email", "test@example.com")
		run("config", "user.name", "test")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "file"), []byte("base\n"), 0o644))
		run("add", "file")
		run("commit", "-m", "init")

		resp := post(t, srv, "/api/v1/metrics/branch-merges", "application/json",
			`{"branches":[{"name":"main","workspace":`+strconv.Quote(dir)+`}]}`)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var got struct {
			Branches []struct {
				Name        string `json:"name"`
				Workspace   string `json:"workspace"`
				MergeStatus string `json:"merge_status"`
			} `json:"branches"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
		require.Len(t, got.Branches, 1)
		assert.Equal(t, "main", got.Branches[0].Name)
		assert.Equal(t, "default", got.Branches[0].MergeStatus)

		// A pull request branch that merged and was then deleted reads as
		// closed by name, and as merged from the commit a session pushed.
		run("checkout", "-b", "feat")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feat"), []byte("feat\n"), 0o644))
		run("add", "feat")
		run("commit", "-m", "feat")
		head, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
		require.NoError(t, err)
		run("checkout", "main")
		run("merge", "--no-ff", "-m", "merge feat", "feat")
		run("branch", "-D", "feat")

		resp = post(t, srv, "/api/v1/metrics/branch-merges", "application/json",
			`{"branches":[`+
				`{"name":"feat","repo":"acme/app","workspace":`+strconv.Quote(dir)+`,"head":`+strconv.Quote(strings.TrimSpace(string(head)))+`},`+
				`{"name":"feat","workspace":`+strconv.Quote(dir)+`}]}`)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var pushed struct {
			Branches []struct {
				Name        string `json:"name"`
				Repo        string `json:"repo"`
				Head        string `json:"head"`
				MergeStatus string `json:"merge_status"`
			} `json:"branches"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&pushed))
		require.Len(t, pushed.Branches, 2)
		assert.Equal(t, "acme/app", pushed.Branches[0].Repo)
		assert.Empty(t, pushed.Branches[0].Head, "the response names the row, it does not echo the commit")
		assert.Equal(t, "merged", pushed.Branches[0].MergeStatus)
		assert.Equal(t, "closed", pushed.Branches[1].MergeStatus)
	})
}

func TestServer_ConversationFacetParams(t *testing.T) {
	srv, storage, _ := newTestServerStorage(t)
	writeGen(t, storage, "conv-pi", "g1", agento11y.Generation{
		AgentName: "pi",
		Model:     agento11y.ModelRef{Name: "claude-opus-5"},
		StartedAt: mustParse(t, "2026-08-21T10:00:00Z"),
		Usage:     agento11y.TokenUsage{InputTokens: 10},
		Tags:      map[string]string{"cwd": "/repo"},
	}, "2026-08-21T10:00:00Z")
	writeGen(t, storage, "conv-sub", "g2", agento11y.Generation{
		AgentName: "pi/explore",
		Model:     agento11y.ModelRef{Name: "claude-haiku-4-5"},
		StartedAt: mustParse(t, "2026-08-21T10:10:00Z"),
		Usage:     agento11y.TokenUsage{InputTokens: 20},
		CallError: "boom",
		Tags:      map[string]string{"cwd": "/repo"},
	}, "2026-08-21T10:10:00Z")

	for _, tc := range []struct {
		name  string
		query string
		want  []string
	}{
		{name: "agent host part", query: "agent=pi", want: []string{"conv-sub", "conv-pi"}},
		{name: "model", query: "model=claude-opus-5", want: []string{"conv-pi"}},
		{name: "status err", query: "status=err", want: []string{"conv-sub"}},
		{name: "subagents", query: "subagents=1", want: []string{"conv-sub"}},
		{name: "facets compose to nothing", query: "agent=pi&model=claude-opus-5&status=err", want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{"/api/v1/conversations", "/api/v1/metrics/conversations"} {
				rr := httptest.NewRecorder()
				srv.ServeHTTP(rr, newLocalRequest(http.MethodGet,
					path+"?since=2026-08-21T09:00:00Z&before=2026-08-21T11:00:00Z&"+tc.query, nil))
				require.Equal(t, http.StatusOK, rr.Code, path)
				var got struct {
					Conversations        []ConversationSummary `json:"conversations"`
					MatchedConversations int                   `json:"matched_conversations"`
				}
				decodeJSON(t, io.NopCloser(rr.Body), &got)
				var ids []string
				for _, conv := range got.Conversations {
					ids = append(ids, conv.ID)
				}
				assert.Equal(t, tc.want, ids, path)
				if path == "/api/v1/metrics/conversations" {
					assert.Equal(t, len(tc.want), got.MatchedConversations, path)
				}
			}

			period := "since=2026-08-21T09:00:00Z&before=2026-08-21T11:00:00Z&" + tc.query
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/api/v1/metrics/conversations?limit=1&"+period, nil))
			require.Equal(t, http.StatusOK, rr.Code)
			var metrics struct {
				Aggregate ConversationMetricsAggregate `json:"aggregate"`
			}
			decodeJSON(t, io.NopCloser(rr.Body), &metrics)
			rr = httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/api/v1/metrics/tokens?interval=60&"+period, nil))
			require.Equal(t, http.StatusOK, rr.Code)
			var tokens struct {
				Points  []TokenUsagePoint `json:"points"`
				Applied *bool             `json:"session_facets_applied"`
			}
			decodeJSON(t, io.NopCloser(rr.Body), &tokens)
			require.NotNil(t, tokens.Applied, "the receiver confirms it applied the session filters")
			assert.True(t, *tokens.Applied)
			var total TokenBuckets
			for _, p := range tokens.Points {
				total = total.plus(p.TokenBuckets)
			}
			assert.Equal(t, metrics.Aggregate.TokenBuckets, total, "the chart sums to the totals for the same filters")
		})
	}

	t.Run("metrics reads the tool filter", func(t *testing.T) {
		srv, storage, _ := newTestServerStorage(t)
		lower := mustParse(t, "2026-08-21T10:00:00Z")
		writeToolGeneration(t, storage, "conv-bash", "g1", "/repo", lower, "call-1", "Bash", false)
		writeToolGeneration(t, storage, "conv-read", "g1", "/repo", lower, "call-2", "Read", false)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, newLocalRequest(http.MethodGet,
			"/api/v1/metrics/conversations?tool=Bash&since=2026-08-21T09:00:00Z&before=2026-08-21T11:00:00Z", nil))
		require.Equal(t, http.StatusOK, rr.Code)
		var got struct {
			Conversations        []ConversationSummary `json:"conversations"`
			MatchedConversations int                   `json:"matched_conversations"`
		}
		decodeJSON(t, io.NopCloser(rr.Body), &got)
		require.Len(t, got.Conversations, 1)
		assert.Equal(t, "conv-bash", got.Conversations[0].ID)
		assert.Equal(t, 1, got.MatchedConversations)
	})

	t.Run("invalid facet values are rejected", func(t *testing.T) {
		for _, path := range []string{
			"/api/v1/conversations?status=maybe",
			"/api/v1/conversations?subagents=many",
			"/api/v1/conversations?subagents=-1",
			"/api/v1/metrics/conversations?status=maybe",
			"/api/v1/metrics/conversations?subagents=many",
			"/api/v1/metrics/tokens?status=maybe",
			"/api/v1/metrics/tokens?subagents=many",
			"/api/v1/metrics/tokens?subagents=-1",
		} {
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, path, nil))
			assert.Equal(t, http.StatusBadRequest, rr.Code, path)
		}
	})
}

func TestServer_ToolMetrics(t *testing.T) {
	srv, storage, _ := newTestServerStorage(t)
	writeGen(t, storage, "conv-tools", "g1", agento11y.Generation{
		Tags: map[string]string{"cwd": "/repo"},
		Output: []agento11y.Message{{
			Role: agento11y.RoleAssistant,
			Parts: []agento11y.Part{{
				Kind:     agento11y.PartKindToolCall,
				ToolCall: &agento11y.ToolCall{ID: "call-1", Name: "Bash"},
			}},
		}},
	}, "2026-08-21T10:00:00Z")
	failedResult := agento11y.Generation{Input: []agento11y.Message{{
		Role: agento11y.RoleTool,
		Parts: []agento11y.Part{{
			Kind:       agento11y.PartKindToolResult,
			ToolResult: &agento11y.ToolResult{ToolCallID: "call-1", Name: "Bash", IsError: true},
		}},
	}}}
	writeGen(t, storage, "conv-tools", "g2", failedResult, "2026-08-21T10:01:00Z")
	writeGen(t, storage, "conv-tools", "g3", failedResult, "2026-08-21T10:02:00Z")

	req := newLocalRequest(http.MethodGet, "/api/v1/metrics/tools?limit=2000&since=2026-08-21T09:00:00Z&before=2026-08-21T10:02:00Z&workspace=%2Frepo", nil)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	var got struct {
		Conversations []ConversationToolUsage `json:"conversations"`
	}
	decodeJSON(t, io.NopCloser(rr.Body), &got)
	require.Len(t, got.Conversations, 1)
	assert.Equal(t, "conv-tools", got.Conversations[0].ID)
	assert.Equal(t, []ToolUsage{{Name: "Bash", Calls: 1, Failures: 1}}, got.Conversations[0].Tools)
}

func TestServer_SkillsToolsMetricsAndSessionDrilldown(t *testing.T) {
	srv, storage, _ := newTestServerStorage(t)
	lower := mustParse(t, "2026-08-21T10:00:00Z")
	upper := mustParse(t, "2026-08-21T11:00:00Z")
	writeToolGeneration(t, storage, "conv-match", "g1", "/repo", lower, "call-1", "Bash", true)
	writeToolGeneration(t, storage, "conv-lower", "g1", "/repo", lower.Add(10*time.Minute), "call-lower", "bash", false)
	writeToolGeneration(t, storage, "conv-new", "g1", "/repo", upper, "call-2", "Bash", false)
	_, err := storage.appendToolSpans([]toolSpanRecord{
		skillSpan("conv-match", "span-1", "call-1", "Bash", "org:Review", lower.Add(time.Second), 2*time.Second, false),
	})
	require.NoError(t, err)

	t.Run("combined exact response", func(t *testing.T) {
		req := newLocalRequest(http.MethodGet,
			"/api/v1/metrics/skills-tools?since=2026-08-21T10:00:00Z&before=2026-08-21T11:00:00Z&workspace=%2Frepo&interval=300", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Contains(t, rr.Body.String(), `"skills"`)
		var got SkillsToolsMetricsResponse
		decodeJSON(t, io.NopCloser(rr.Body), &got)
		assert.Equal(t, ToolAnalyticsTotals{Calls: 2, Failures: 1, Tools: 1, Sessions: 2, DurationSamples: 1}, got.Tools.Totals)
		assert.Equal(t, ToolAnalyticsCoverage{GenerationCalls: 2, ProjectedSpans: 1, MatchedCalls: 1}, got.Tools.Coverage)
		assert.Equal(t, int64(300), got.Tools.IntervalSeconds)
		require.Len(t, got.Tools.Rows, 1)
		assert.Equal(t, "Bash", got.Tools.Rows[0].Name)
		assert.Equal(t, 2, got.Tools.Rows[0].Calls)
		assert.Equal(t, SkillAnalyticsTotals{Calls: 1, Failures: 1, Skills: 1, Sessions: 1, DurationSamples: 1}, got.Skills.Totals)
		assert.Equal(t, ToolAnalyticsCoverage{GenerationCalls: 1, ProjectedSpans: 1, MatchedCalls: 1}, got.Skills.Coverage)
		assert.Equal(t, int64(300), got.Skills.IntervalSeconds)
		require.Len(t, got.Skills.Rows, 1)
		assert.Equal(t, "org:Review", got.Skills.Rows[0].Name)
	})

	t.Run("empty scope retains skills capability and workspace facets", func(t *testing.T) {
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/api/v1/metrics/skills-tools?workspace=%2Fmissing", nil))
		require.Equal(t, http.StatusOK, rr.Code)
		var got map[string]map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
		for _, section := range []string{"tools", "skills"} {
			for _, field := range []string{"rows", "buckets"} {
				assert.JSONEq(t, "[]", string(got[section][field]))
			}
		}
		assert.JSONEq(t, `[{"path":"/repo","calls":1,"sessions":1}]`, string(got["skills"]["workspaces"]))
	})

	t.Run("folded row deep link reaches both spellings", func(t *testing.T) {
		req := newLocalRequest(http.MethodGet,
			"/api/v1/conversations?limit=2&tool=Bash&workspace=%2Frepo&since=2026-08-21T10:00:00Z&before=2026-08-21T11:00:00Z", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		var got struct {
			Conversations []ConversationSummary `json:"conversations"`
		}
		decodeJSON(t, io.NopCloser(rr.Body), &got)
		assert.Equal(t, []string{"conv-lower", "conv-match"}, summaryIDs(got.Conversations))
	})

	t.Run("present blank tool matches no sessions", func(t *testing.T) {
		req := newLocalRequest(http.MethodGet,
			"/api/v1/conversations?tool=&since=2026-08-21T10:00:00Z&before=2026-08-21T11:00:00Z", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		var got struct {
			Conversations []ConversationSummary `json:"conversations"`
		}
		decodeJSON(t, io.NopCloser(rr.Body), &got)
		assert.Empty(t, got.Conversations)
	})

	t.Run("exact skill drilldown confirms the requested value on both endpoints", func(t *testing.T) {
		for _, tc := range []struct {
			name, query string
			skill       *string
			want        []string
		}{
			{name: "exact", query: "skill=org%3AReview", skill: new("org:Review"), want: []string{"conv-match"}},
			{name: "trimmed match raw echo", query: "skill=%20org%3AReview%09", skill: new(" org:Review\t"), want: []string{"conv-match"}},
			{name: "blank", query: "skill=", skill: new("")},
			{name: "whitespace", query: "skill=%20%09", skill: new(" \t")},
			{name: "case distinct", query: "skill=org%3Areview", skill: new("org:review")},
			{name: "namespace distinct", query: "skill=Review", skill: new("Review")},
			{name: "workspace before limit", query: "skill=org%3AReview&workspace=%2Fother", skill: new("org:Review")},
			{name: "tool without skill omits echo", query: "tool=Bash", want: []string{"conv-lower"}},
			{name: "unfiltered omits echo", want: []string{"conv-lower"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for _, endpoint := range []string{"/api/v1/conversations", "/api/v1/metrics/conversations"} {
					rr := httptest.NewRecorder()
					srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, endpoint+"?limit=1&since=2026-08-21T10:00:00Z&before=2026-08-21T11:00:00Z&"+tc.query, nil))
					require.Equal(t, http.StatusOK, rr.Code)
					var got struct {
						Conversations []ConversationSummary `json:"conversations"`
						AppliedSkill  *string               `json:"applied_skill"`
					}
					require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
					assert.Equal(t, tc.want, summaryIDs(got.Conversations), endpoint)
					assert.Equal(t, tc.skill, got.AppliedSkill, endpoint)
					var payload map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &payload))
					_, echoed := payload["applied_skill"]
					assert.Equal(t, tc.skill != nil, echoed, "echo must be omitted without skill")
					if len(tc.want) == 0 {
						assert.JSONEq(t, "[]", string(payload["conversations"]))
					}
				}
			})
		}
	})

	t.Run("skill presence enables exact selection without other parameters", func(t *testing.T) {
		for _, endpoint := range []string{"/api/v1/conversations", "/api/v1/metrics/conversations"} {
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, endpoint+"?skill=org%3AReview&limit=1", nil))
			require.Equal(t, http.StatusOK, rr.Code)
			var got struct {
				Conversations []ConversationSummary `json:"conversations"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
			assert.Equal(t, []string{"conv-match"}, summaryIDs(got.Conversations))
		}
	})

	t.Run("tool and skill conflict by presence even when blank", func(t *testing.T) {
		for _, endpoint := range []string{"/api/v1/conversations", "/api/v1/metrics/conversations"} {
			for _, query := range []string{"tool=Bash&skill=org%3AReview", "tool=&skill=", "tool=Bash&skill=", "tool=&skill=org%3AReview", "tool&skill"} {
				rr := httptest.NewRecorder()
				srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, endpoint+"?"+query, nil))
				assert.Equal(t, http.StatusBadRequest, rr.Code, endpoint+"?"+query)
			}
		}
	})

	t.Run("invalid exact parameters are rejected", func(t *testing.T) {
		for _, path := range []string{
			"/api/v1/metrics/skills-tools?interval=0",
			"/api/v1/metrics/skills-tools?interval=-1",
			"/api/v1/metrics/skills-tools?interval=bad",
			"/api/v1/metrics/skills-tools?since=",
			"/api/v1/metrics/skills-tools?since=tomorrow",
			"/api/v1/metrics/skills-tools?before=tomorrow",
			"/api/v1/conversations?tool=Bash&since=",
			"/api/v1/conversations?tool=Bash&before=tomorrow",
			"/api/v1/conversations?skill=org%3AReview&since=",
			"/api/v1/conversations?skill=org%3AReview&before=tomorrow",
			"/api/v1/metrics/conversations?skill=org%3AReview&since=tomorrow",
			"/api/v1/metrics/conversations?skill=org%3AReview&before=tomorrow",
		} {
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, path, nil))
			assert.Equal(t, http.StatusBadRequest, rr.Code, path)
		}
	})
}

func TestServer_ConversationSkillDrilldownPeriodAndLimit(t *testing.T) {
	srv, storage, _ := newTestServerStorage(t)
	lower := mustParse(t, "2026-08-21T10:00:00Z")
	var spans []toolSpanRecord
	const sessions = 205
	for i := range sessions {
		id := "conv-" + strconv.Itoa(i)
		at := lower.Add(time.Duration(i) * time.Second)
		writeGen(t, storage, id, "g1", agento11y.Generation{
			StartedAt: at, Tags: map[string]string{"cwd": "/repo"},
			Usage: agento11y.TokenUsage{InputTokens: 7},
		}, at.Format(time.RFC3339Nano))
		spans = append(spans, skillSpan(id, "span-"+id, "call", "Read", "org:Review", at, time.Second, false))
	}
	// The generation file predates the requested range. Only its reconciled
	// skill call is in range, so the session contributes no in-period usage.
	writeToolGeneration(t, storage, "old", "g1", "/repo", lower.Add(-time.Hour), "call", "Read", false)
	spans = append(spans,
		skillSpan("old", "span-old", "call", "Read", "org:Review", lower, time.Second, false),
		skillSpan("standalone", "span-only", "call", "Read", "org:Review", lower, time.Second, false),
	)
	_, err := storage.appendToolSpans(spans)
	require.NoError(t, err)
	writeToolGeneration(t, storage, "new-unmarked", "g1", "/repo", lower.Add(30*time.Minute), "call", "Read", false)
	for _, endpoint := range []string{"/api/v1/conversations", "/api/v1/metrics/conversations"} {
		for _, limit := range []string{"", "&limit=1000"} {
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, endpoint+"?skill=org%3AReview&workspace=%2Frepo&since=2026-08-21T10:00:00Z&before=2026-08-21T11:00:00Z"+limit, nil))
			require.Equal(t, http.StatusOK, rr.Code)
			var got struct {
				Conversations        []ConversationSummary        `json:"conversations"`
				MatchedConversations int                          `json:"matched_conversations"`
				Aggregate            ConversationMetricsAggregate `json:"aggregate"`
				AppliedSkill         *string                      `json:"applied_skill"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
			assert.Equal(t, new("org:Review"), got.AppliedSkill)
			wantRows := conversationListLimit
			if limit != "" {
				wantRows = sessions + 1
			}
			require.Len(t, got.Conversations, wantRows)
			assert.NotContains(t, summaryIDs(got.Conversations), "standalone")
			assert.NotContains(t, summaryIDs(got.Conversations), "new-unmarked")
			if endpoint == "/api/v1/metrics/conversations" {
				assert.Equal(t, sessions+1, got.MatchedConversations)
				assert.Equal(t, sessions, got.Aggregate.Calls)
				assert.Equal(t, int64(sessions*7), got.Aggregate.TokenBuckets.FreshInput)
				for _, row := range got.Conversations {
					if row.ID == "old" {
						assert.Zero(t, row.Calls)
						assert.Equal(t, TokenBuckets{}, row.TokenBuckets)
						assert.Equal(t, lower, row.LastActivity)
					}
				}
			}
			if limit != "" {
				assert.Contains(t, summaryIDs(got.Conversations), "old")
			}
		}
	}
}

func TestServer_SkillsToolsMetricsEmptyAndReadErrors(t *testing.T) {
	for _, directory := range []string{"", ConversationsDir, ToolSpansDir} {
		t.Run("broken="+directory, func(t *testing.T) {
			srv, storage, _ := newTestServerStorage(t)
			if directory != "" {
				path := filepath.Join(storage.Dir(), directory)
				require.NoError(t, os.RemoveAll(path))
				require.NoError(t, os.WriteFile(path, nil, 0o600))
			}
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/api/v1/metrics/skills-tools", nil))
			if directory != "" {
				assert.Equal(t, http.StatusInternalServerError, rr.Code)
				assert.Contains(t, rr.Body.String(), "skills-tools metrics:")
				return
			}
			require.Equal(t, http.StatusOK, rr.Code)
			var got map[string]map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
			for _, section := range []string{"tools", "skills"} {
				for _, field := range []string{"rows", "buckets", "workspaces"} {
					assert.JSONEq(t, "[]", string(got[section][field]))
				}
			}
		})
	}
}

func TestServe_ShutdownEndpoint(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, dir, 0, nil) }()
	stopped := false
	t.Cleanup(func() {
		if stopped {
			return
		}
		cancel()
		select {
		case err := <-served:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Error("Serve did not return during cleanup")
		}
	})

	var status *Status
	require.Eventually(t, func() bool {
		var err error
		status, err = IsRunning(dir)
		return err == nil && status != nil
	}, 5*time.Second, 20*time.Millisecond, "daemon published a healthy endpoint")

	req, err := http.NewRequest(http.MethodPost, status.Endpoint+"/api/v1/shutdown", strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)

	select {
	case err := <-served:
		require.NoError(t, err)
		stopped = true
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after shutdown request")
	}
	_, err = os.Stat(filepath.Join(dir, StatusFile))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestServer_Shutdown(t *testing.T) {
	for _, tc := range []struct {
		name         string
		fetchSite    string
		wantStatus   int
		wantShutdown bool
	}{
		{name: "loopback request accepted", wantStatus: http.StatusAccepted, wantShutdown: true},
		{name: "cross-site request refused", fetchSite: "cross-site", wantStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t)
			shutdown := make(chan struct{}, 1)
			s.SetShutdown(func() { shutdown <- struct{}{} })
			req := newLocalRequest(http.MethodPost, "/api/v1/shutdown", strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			if tc.fetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			}
			rr := httptest.NewRecorder()

			s.ServeHTTP(rr, req)

			require.Equal(t, tc.wantStatus, rr.Code)
			select {
			case <-shutdown:
				require.True(t, tc.wantShutdown, "shutdown called for refused request")
			case <-time.After(100 * time.Millisecond):
				require.False(t, tc.wantShutdown, "shutdown was not called")
			}
		})
	}
}

func assertFixedSecurityHeaders(t *testing.T, header http.Header) {
	t.Helper()
	assert.Equal(t, "nosniff", header.Get("X-Content-Type-Options"))
	assert.Equal(t, "no-referrer", header.Get("Referrer-Policy"))
	assert.Equal(t, "DENY", header.Get("X-Frame-Options"))
	assert.Equal(t, "same-origin", header.Get("Cross-Origin-Resource-Policy"))
}

// TestServer_Routing covers the small router-level status responses.
// The richer per-endpoint behaviour lives in the generations / OTLP /
// hook tests above.
func TestServer_Routing(t *testing.T) {
	s, dir := newTestServer(t)
	cases := []struct {
		name                string
		method              string
		path                string
		contentType         string
		body                string
		want                int
		wantContentType     string // prefix-matched; "" skips the check
		wantBodyHas         string // substring check; "" skips
		wantBodyNotHas      string // substring check; "" skips
		wantNoConversations bool
	}{
		{name: "root serves viewer HTML", method: http.MethodGet, path: "/", want: http.StatusOK, wantContentType: "text/html", wantBodyHas: `src="/assets/app.js"`},
		{name: "conversation path serves viewer HTML", method: http.MethodGet, path: "/conversations/conv-123", want: http.StatusOK, wantContentType: "text/html", wantBodyHas: `src="/assets/app.js"`},
		{name: "memory path serves viewer HTML", method: http.MethodGet, path: "/memory", want: http.StatusOK, wantContentType: "text/html", wantBodyHas: `src="/assets/app.js"`},
		{name: "memory trailing slash serves viewer HTML", method: http.MethodGet, path: "/memory/", want: http.StatusOK, wantContentType: "text/html", wantBodyHas: `src="/assets/app.js"`},
		{name: "settings path serves viewer HTML", method: http.MethodGet, path: "/settings", want: http.StatusOK, wantContentType: "text/html", wantBodyHas: `src="/assets/app.js"`},
		{name: "settings trailing slash serves viewer HTML", method: http.MethodGet, path: "/settings/", want: http.StatusOK, wantContentType: "text/html", wantBodyHas: `src="/assets/app.js"`},
		{name: "security path serves viewer HTML", method: http.MethodGet, path: "/security", want: http.StatusOK, wantContentType: "text/html", wantBodyHas: `src="/assets/app.js"`},
		{name: "security trailing slash serves viewer HTML", method: http.MethodGet, path: "/security/", want: http.StatusOK, wantContentType: "text/html", wantBodyHas: `src="/assets/app.js"`},
		{name: "analytics path serves viewer HTML", method: http.MethodGet, path: "/analytics", want: http.StatusOK, wantContentType: "text/html", wantBodyHas: `src="/assets/app.js"`},
		{name: "analytics trailing slash serves viewer HTML", method: http.MethodGet, path: "/analytics/", want: http.StatusOK, wantContentType: "text/html", wantBodyHas: `src="/assets/app.js"`},
		{name: "CSS asset", method: http.MethodGet, path: "/assets/app.css", want: http.StatusOK, wantContentType: "text/css", wantBodyHas: ":root"},
		{name: "app bundle asset", method: http.MethodGet, path: "/assets/app.js", want: http.StatusOK, wantContentType: "application/javascript", wantBodyHas: "function App()"},
		{name: "healthz serves JSON", method: http.MethodGet, path: "/healthz", want: http.StatusOK, wantContentType: "application/json", wantBodyHas: `"status":"ok"`},
		{name: "empty conversation metrics serves an array", method: http.MethodGet, path: "/api/v1/metrics/conversations", want: http.StatusOK, wantContentType: "application/json", wantBodyHas: `"conversations":[]`},
		{name: "empty branch merges serves an array", method: http.MethodPost, path: "/api/v1/metrics/branch-merges", contentType: wire.ContentTypeJSON, body: "{}", want: http.StatusOK, wantContentType: "application/json", wantBodyHas: `"branches":[]`},
		{name: "empty tool metrics serves an array", method: http.MethodGet, path: "/api/v1/metrics/tools", want: http.StatusOK, wantContentType: "application/json", wantBodyHas: `"conversations":[]`},
		{name: "empty skills-tools metrics serves tools only", method: http.MethodGet, path: "/api/v1/metrics/skills-tools", want: http.StatusOK, wantContentType: "application/json", wantBodyHas: `"tools":{"totals":{"calls":0`},
		{name: "empty guard metrics serves arrays", method: http.MethodGet, path: "/api/v1/metrics/guards", want: http.StatusOK, wantContentType: "application/json", wantBodyHas: `"buckets":[],"agents":[],"rules":[]`},
		{name: "empty guard events serves an array", method: http.MethodGet, path: "/api/v1/guards/events", want: http.StatusOK, wantContentType: "application/json", wantBodyHas: `"sessions":[]`},
		{name: "wrong method on guard events", method: http.MethodPost, path: "/api/v1/guards/events", contentType: wire.ContentTypeJSON, body: "{}", want: http.StatusMethodNotAllowed},
		{name: "unknown route", method: http.MethodPost, path: "/api/v1/unknown", contentType: wire.ContentTypeJSON, body: "{}", want: http.StatusNotFound},
		{name: "wrong method on generations export", method: http.MethodPut, path: "/api/v1/generations:export", contentType: wire.ContentTypeJSON, body: "{}", want: http.StatusMethodNotAllowed},
		{name: "hook evaluate serves JSON", method: http.MethodPost, path: "/api/v1/hooks:evaluate", contentType: wire.ContentTypeJSON, body: `{"phase":"postflight"}`, want: http.StatusOK, wantContentType: "application/json", wantBodyHas: `"action":"allow"`},
		{name: "guards file serves JSON", method: http.MethodGet, path: "/api/v1/guards", want: http.StatusOK, wantContentType: "application/json", wantBodyHas: `"packs":[`},
		{name: "wrong method on hook evaluate", method: http.MethodGet, path: "/api/v1/hooks:evaluate", want: http.StatusMethodNotAllowed},
		{name: "form type refused", method: http.MethodPost, path: "/api/v1/generations:export", contentType: "application/x-www-form-urlencoded", body: "generations=[]", want: http.StatusUnsupportedMediaType, wantNoConversations: true},
		{name: "text type refused", method: http.MethodPost, path: "/api/v1/hooks:evaluate", contentType: "text/plain", body: `{"phase":"postflight"}`, want: http.StatusUnsupportedMediaType, wantBodyNotHas: `"action"`},
		{name: "absent type refused", method: http.MethodPost, path: "/api/v1/history/runs/r1:cancel", want: http.StatusUnsupportedMediaType},
		{name: "PATCH text type refused", method: http.MethodPatch, path: "/api/v1/config", contentType: "text/plain", body: `{"theme":"light"}`, want: http.StatusUnsupportedMediaType},
		{name: "PATCH absent type refused", method: http.MethodPatch, path: "/api/v1/config", body: `{"theme":"light"}`, want: http.StatusUnsupportedMediaType},
		{name: "charset parameter accepted", method: http.MethodPost, path: "/api/v1/hooks:evaluate", contentType: "application/json; charset=utf-8", body: `{"phase":"postflight"}`, want: http.StatusOK, wantContentType: "application/json", wantBodyHas: `"action":"allow"`},
		{name: "protobuf accepted on OTLP", method: http.MethodPost, path: otlpTracesPath, contentType: wire.ContentTypeProto, body: "", want: http.StatusOK},
		{name: "protobuf refused outside OTLP", method: http.MethodPost, path: "/api/v1/generations:export", contentType: wire.ContentTypeProto, body: "protobuf", want: http.StatusUnsupportedMediaType},
		{name: "GET is not gated", method: http.MethodGet, path: "/api/v1/conversations", want: http.StatusOK, wantContentType: "application/json", wantBodyHas: `"conversations":[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := newLocalRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			assertFixedSecurityHeaders(t, rr.Header())
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d", rr.Code, tc.want)
			}
			if tc.wantContentType != "" {
				if got := rr.Header().Get("Content-Type"); !strings.HasPrefix(got, tc.wantContentType) {
					t.Fatalf("Content-Type = %q, want prefix %q", got, tc.wantContentType)
				}
			}
			if tc.wantBodyHas != "" && !strings.Contains(rr.Body.String(), tc.wantBodyHas) {
				t.Fatalf("body missing %q\n--- body ---\n%s", tc.wantBodyHas, rr.Body.String())
			}
			if tc.wantBodyNotHas != "" && strings.Contains(rr.Body.String(), tc.wantBodyNotHas) {
				t.Fatalf("body contains %q\n--- body ---\n%s", tc.wantBodyNotHas, rr.Body.String())
			}
			if tc.wantNoConversations {
				entries, err := os.ReadDir(filepath.Join(dir, ConversationsDir))
				require.NoError(t, err)
				assert.Empty(t, entries)
			}
		})
	}
}

func TestServer_MediaTypeRefusalIsLogged(t *testing.T) {
	for _, tc := range []struct {
		name    string
		path    string
		wantLog string
	}{
		{
			name:    "request details",
			path:    "/api/v1/history:import",
			wantLog: "local: refused POST \"/api/v1/history:import\": Content-Type \"text/plain\"\n",
		},
		{
			name:    "escaped control character",
			path:    "/x%0aforged",
			wantLog: "local: refused POST \"/x\\nforged\": Content-Type \"text/plain\"\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t)
			var logs strings.Builder
			s.logger.SetOutput(&logs)

			resp := post(t, s, tc.path, "text/plain", "{}")
			resp.Body.Close()
			require.Equal(t, http.StatusUnsupportedMediaType, resp.StatusCode)
			assert.Equal(t, tc.wantLog, logs.String())
		})
	}
}

func TestServer_DocumentCSPNonce(t *testing.T) {
	s, _ := newTestServer(t)

	fetch := func(path string) (string, string) {
		t.Helper()
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, newLocalRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, rr.Code)

		csp := rr.Header().Get("Content-Security-Policy")
		const prefix = "script-src 'self' 'nonce-"
		start := strings.Index(csp, prefix)
		require.NotEqual(t, -1, start, "CSP missing %q", prefix)
		remainder := csp[start+len(prefix):]
		end := strings.IndexByte(remainder, '\'')
		require.Greater(t, end, 0, "CSP has no closing quote after nonce")
		nonce := remainder[:end]
		assert.Equal(t, 1, strings.Count(rr.Body.String(), nonce))
		assert.Contains(t, rr.Body.String(), `nonce="`+nonce+`"`)
		assert.NotContains(t, rr.Body.String(), noncePlaceholder)
		return nonce, csp
	}

	firstNonce, _ := fetch("/")
	secondNonce, _ := fetch("/")
	assert.NotEqual(t, firstNonce, secondNonce)

	settingsNonce, settingsCSP := fetch("/settings")
	assert.Equal(t, "default-src 'self'; "+
		"script-src 'self' 'nonce-"+settingsNonce+"'; "+
		"style-src 'self'; "+
		"img-src 'self' data:; "+
		"font-src 'self'; "+
		"connect-src 'self' https://models.dev; "+
		"object-src 'none'; "+
		"frame-ancestors 'none'; "+
		"base-uri 'none'; "+
		"form-action 'none'", settingsCSP)
}

func TestServer_DocumentThemeStamping(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want Theme
	}{
		{name: "missing defaults dark", want: themeDark},
		{name: "legacy light", env: map[string]string{"SIGIL_THEME": "light"}, want: themeLight},
		{name: "system", env: map[string]string{"AGENTO11Y_THEME": "system"}, want: themeSystem},
		{name: "invalid defaults dark", env: map[string]string{"AGENTO11Y_THEME": "sepia"}, want: themeDark},
		{
			name: "preferred wins",
			env:  map[string]string{"AGENTO11Y_THEME": "light", "SIGIL_THEME": "system"},
			want: themeLight,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := newTestServer(t)
			if tt.env != nil {
				require.NoError(t, dotenv.WriteDotenv(srv.configPath, tt.env, nil))
			}
			for _, path := range []string{"/", "/conversations/conv-1", "/conversations/conv-1/", "/settings", "/settings/", "/security", "/security/", "/security/replay", "/security/replay/", "/memory", "/memory/", "/analytics", "/analytics/"} {
				rr := httptest.NewRecorder()
				srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, path, nil))
				require.Equal(t, http.StatusOK, rr.Code, path)
				assert.Contains(t, rr.Body.String(), `data-theme="`+string(tt.want)+`"`, path)
				assert.NotContains(t, rr.Body.String(), themePlaceholder, path)
			}
		})
	}
}

func TestServer_NonDocumentSecurityHeaders(t *testing.T) {
	s, _ := newTestServer(t)
	cases := []struct {
		name         string
		path         string
		wantStatus   int
		wantRedirect bool
	}{
		{name: "JSON response", path: "/api/v1/conversations", wantStatus: http.StatusOK},
		{name: "mux redirect", path: "//settings", wantRedirect: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, newLocalRequest(http.MethodGet, tc.path, nil))

			if tc.wantRedirect {
				require.GreaterOrEqual(t, rr.Code, http.StatusMultipleChoices)
				require.Less(t, rr.Code, http.StatusBadRequest)
			} else {
				require.Equal(t, tc.wantStatus, rr.Code)
			}
			assertFixedSecurityHeaders(t, rr.Header())
			assert.Equal(t, "default-src 'none'; frame-ancestors 'none'; base-uri 'none'", rr.Header().Get("Content-Security-Policy"))
		})
	}
}

// TestServer_APIConversations exercises the read endpoints the viewer
// UI calls. The empty-list, seeded-list, limit, detail, and not-found
// paths share enough structure to belong in one table; richer
// aggregation semantics (token sums, dedup, etc.) live in query_test.
func TestServer_APIConversations(t *testing.T) {
	srv, dir := newTestServer(t)
	storage, err := NewStorage(dir)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	writeGen(t, storage, "conv-A", "g1", agento11y.Generation{
		AgentName:   "pi",
		Model:       agento11y.ModelRef{Name: "claude-opus-4-7"},
		StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:00:03Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50},
	}, "2026-05-21T10:00:03Z")
	writeGen(t, storage, "conv-B", "g2", agento11y.Generation{
		AgentName:   "claude-code",
		Model:       agento11y.ModelRef{Name: "claude-sonnet-4"},
		StartedAt:   mustParse(t, "2026-05-21T11:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T11:00:01Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 10, OutputTokens: 5},
	}, "2026-05-21T11:00:01Z")
	// Older than both, so the limit and since cases still return only conv-B.
	const piSession = "01a1b6bf-e6c8-7627-a64e-26fbc210f69f"
	writeGen(t, storage, piSession, "g3", agento11y.Generation{
		AgentName:   "pi",
		Model:       agento11y.ModelRef{Name: "claude-opus-4-7"},
		StartedAt:   mustParse(t, "2026-05-20T09:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-20T09:00:01Z"),
		Tags:        map[string]string{"cwd": "/work/repo"},
	}, "2026-05-20T09:00:01Z")
	const codexSession = "019a2b3c-4d5e-7f60-8a9b-0c1d2e3f4a5b"
	writeGen(t, storage, codexSession, "g4", agento11y.Generation{
		AgentName:   "codex",
		Model:       agento11y.ModelRef{Name: "gpt-5.5"},
		StartedAt:   mustParse(t, "2026-05-20T08:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-20T08:00:01Z"),
		Tags:        map[string]string{"cwd": "/work/repo"},
	}, "2026-05-20T08:00:01Z")

	cases := []struct {
		name          string
		method        string
		path          string
		want          int
		wantBodyHas   []string // all substrings must appear
		wantBodyLacks []string // none of these may appear
	}{
		{
			name:   "list returns conversations newest first",
			method: http.MethodGet, path: "/api/v1/conversations",
			want:        http.StatusOK,
			wantBodyHas: []string{`"conversations"`, `"id":"conv-B"`, `"id":"conv-A"`, `"calls":1`, `"total_tokens":15`},
		},
		{
			name:   "list honours limit query param",
			method: http.MethodGet, path: "/api/v1/conversations?limit=1",
			want: http.StatusOK,
			// newest-first: only conv-B survives the cap.
			wantBodyHas:   []string{`"id":"conv-B"`},
			wantBodyLacks: []string{`"id":"conv-A"`},
		},
		{
			name:   "list honours since query param",
			method: http.MethodGet, path: "/api/v1/conversations?since=2026-05-21T10:30:00Z",
			want:          http.StatusOK,
			wantBodyHas:   []string{`"id":"conv-B"`},
			wantBodyLacks: []string{`"id":"conv-A"`},
		},
		{
			name:   "list rejects a non-RFC3339 since",
			method: http.MethodGet, path: "/api/v1/conversations?since=yesterday",
			want: http.StatusBadRequest,
		},
		{
			// The viewer tells an empty store from an empty range by this
			// count, so a range that holds nothing must still report the
			// files the store has.
			name:   "a range holding nothing still counts the store",
			method: http.MethodGet, path: "/api/v1/conversations?since=2027-01-01T00:00:00Z",
			want:          http.StatusOK,
			wantBodyHas:   []string{`"conversations":[]`, `"total_conversations":4`},
			wantBodyLacks: []string{`"id":"conv-`},
		},
		{
			name:   "list rejects a non-numeric limit",
			method: http.MethodGet, path: "/api/v1/conversations?limit=abc",
			want: http.StatusBadRequest,
		},
		{
			// A client that means "everything" passes a large number; zero
			// and negative values are rejected rather than read as one.
			name:   "list rejects a non-positive limit",
			method: http.MethodGet, path: "/api/v1/conversations?limit=0",
			want: http.StatusBadRequest,
		},
		{
			name:   "detail returns one conversation",
			method: http.MethodGet, path: "/api/v1/conversations/conv-A",
			want:        http.StatusOK,
			wantBodyHas: []string{`"id":"conv-A"`, `"generation_id":"g1"`, `"total_tokens":150`},
		},
		{
			name:   "detail offers a resume target without a list request",
			method: http.MethodGet, path: "/api/v1/conversations/" + piSession,
			want: http.StatusOK,
			wantBodyHas: []string{
				`"resume":{"status":"ready","agent":"pi","session_id":"` + piSession + `","cwd":"/work/repo"}`,
			},
		},
		{
			name:   "detail offers a codex resume target",
			method: http.MethodGet, path: "/api/v1/conversations/" + codexSession,
			want: http.StatusOK,
			wantBodyHas: []string{
				`"resume":{"status":"ready","agent":"codex","session_id":"` + codexSession + `","cwd":"/work/repo"}`,
			},
		},
		{
			name:   "detail reports why a recognized session cannot resume",
			method: http.MethodGet, path: "/api/v1/conversations/conv-B",
			want:        http.StatusOK,
			wantBodyHas: []string{`"resume":{"status":"unavailable","reason":"unsupported_id"}`},
		},
		{
			name:   "detail 404s on unknown conversation",
			method: http.MethodGet, path: "/api/v1/conversations/does-not-exist",
			want: http.StatusNotFound,
		},
		{
			name:   "detail 404s on empty id (trailing slash)",
			method: http.MethodGet, path: "/api/v1/conversations/",
			want: http.StatusNotFound,
		},
		{
			name:   "detail 404s on slash-containing id",
			method: http.MethodGet, path: "/api/v1/conversations/a/b",
			want: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := newLocalRequest(tc.method, tc.path, nil)
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, req)
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d\nbody=%s", rr.Code, tc.want, rr.Body.String())
			}
			for _, want := range tc.wantBodyHas {
				if !strings.Contains(rr.Body.String(), want) {
					t.Errorf("body missing %q\n--- body ---\n%s", want, rr.Body.String())
				}
			}
			for _, unwanted := range tc.wantBodyLacks {
				if strings.Contains(rr.Body.String(), unwanted) {
					t.Errorf("body contains %q\n--- body ---\n%s", unwanted, rr.Body.String())
				}
			}
		})
	}
}

// TestServer_GenerationsExport_ProtoJSON exercises the wire-format path.
// The SDK's HTTP exporter sends proto-JSON: roles are protobuf enum names
// and int64 fields are JSON strings. The receiver stores the raw generation
// and the query layer normalises only the fields the viewer needs.
func TestServer_GenerationsExport_ProtoJSON(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		wantAccepted []bool
		wantConvID   string
		wantListHas  []string
		check        func(t *testing.T, detail *ConversationDetail)
	}{
		{
			name: "full proto-json with enums and int64-as-string",
			body: `{"generations":[{
				"id":"gen-pj",
				"conversation_id":"conv-pj",
				"agent_name":"claude-code",
				"mode":"GENERATION_MODE_SYNC",
				"model":{"provider":"anthropic","name":"claude-opus-4-7"},
				"input":[{"role":"MESSAGE_ROLE_USER","parts":[{"text":"hi"}]}],
				"output":[{"role":"MESSAGE_ROLE_ASSISTANT","parts":[{"text":"hello"}]}],
				"usage":{"input_tokens":"6","output_tokens":"14","total_tokens":"20"},
				"stop_reason":"end_turn",
				"started_at":"2026-05-21T13:01:50.922Z",
				"completed_at":"2026-05-21T13:01:50.922Z",
				"metadata":{"agento11y.conversation.title":"Local mode smoke test"}
			}]}`,
			wantConvID:  "conv-pj",
			wantListHas: []string{`"title":"Local mode smoke test"`},
			check: func(t *testing.T, detail *ConversationDetail) {
				require.Len(t, detail.Generations, 1)
				gen := detail.Generations[0]
				assert.Equal(t, int64(6), gen.InputTokens)
				assert.Equal(t, int64(14), gen.OutputTokens)
				assert.Equal(t, int64(20), gen.TotalTokens)
				require.Len(t, gen.Input, 1)
				require.Len(t, gen.Output, 1)
				assert.Equal(t, agento11y.RoleUser, gen.Input[0].Role)
				assert.Equal(t, agento11y.RoleAssistant, gen.Output[0].Role)
				assert.Equal(t, "end_turn", gen.StopReason)
				assert.Equal(t, "Local mode smoke test", detail.Title)
			},
		},
		{
			name: "tool data is normalised for the detail view",
			body: `{"generations":[{"id":"g","conversation_id":"conv-tool",
				"input":[{"role":"MESSAGE_ROLE_TOOL","parts":[{"tool_result":{"tool_call_id":"tc1","content":"ok"}}]}],
				"output":[{"role":"MESSAGE_ROLE_ASSISTANT","parts":[{"tool_call":{"id":"tc1","name":"bash","input_json":"eyJjb21tYW5kIjoibHMifQ=="}}]}]
			}]}`,
			wantConvID: "conv-tool",
			check: func(t *testing.T, detail *ConversationDetail) {
				require.Len(t, detail.Generations, 1)
				gen := detail.Generations[0]
				input := gen.Input
				require.Len(t, input, 1)
				assert.Equal(t, agento11y.RoleTool, input[0].Role)
				require.Len(t, input[0].Parts, 1)
				part := input[0].Parts[0]
				require.NotNil(t, part.ToolResult)
				assert.Equal(t, agento11y.PartKindToolResult, part.Kind)
				assert.Equal(t, "tc1", part.ToolResult.ToolCallID)
				assert.Equal(t, "ok", part.ToolResult.Content)
				assert.Equal(t, []string{"bash"}, gen.Tools)
				assert.Equal(t, "ls", gen.ToolPreview)
			},
		},
		{
			name:         "malformed entry rejected, valid entry in same batch still accepted",
			body:         `{"generations":[{"id":"ok","conversation_id":"c1"},{"id":"bad","conversation_id":"c1","usage":"not-an-object"}]}`,
			wantAccepted: []bool{true, false},
			wantConvID:   "c1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t)
			resp := post(t, s, "/api/v1/generations:export", "application/json", tc.body)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)

			var out generationsResponse
			decodeJSON(t, resp.Body, &out)

			wantAccepted := tc.wantAccepted
			if wantAccepted == nil {
				wantAccepted = make([]bool, len(out.Results))
				for i := range wantAccepted {
					wantAccepted[i] = true
				}
			}
			require.Len(t, out.Results, len(wantAccepted))
			for i, want := range wantAccepted {
				assert.Equal(t, want, out.Results[i].Accepted, "result[%d].error=%q", i, out.Results[i].Error)
				if !want {
					assert.NotEmpty(t, out.Results[i].Error)
				}
			}

			if tc.wantConvID == "" {
				return
			}

			detail, err := s.storage.ConversationDetail(tc.wantConvID)
			require.NoError(t, err)
			require.NotNil(t, detail)
			if tc.check != nil {
				tc.check(t, detail)
			}

			req := newLocalRequest(http.MethodGet, "/api/v1/conversations", nil)
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			require.Equal(t, http.StatusOK, rr.Code)
			body := rr.Body.String()
			assert.Contains(t, body, `"`+tc.wantConvID+`"`)
			for _, want := range tc.wantListHas {
				assert.Contains(t, body, want)
			}
		})
	}
}

// TestServer_APIConversations_EmptyStorage covers the path the user
// will hit most often — opening the UI with no generations recorded
// yet. The endpoint must return an array, never null, and report the
// empty store so the viewer shows its first-launch notice.
func TestServer_APIConversations_EmptyStorage(t *testing.T) {
	srv, _ := newTestServer(t)
	req := newLocalRequest(http.MethodGet, "/api/v1/conversations", nil)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, `{"conversations":[],"total_conversations":0}`, strings.TrimSpace(rr.Body.String()))
}

func newTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	srv, _, dir := newTestServerStorage(t)
	return srv, dir
}

// newTestServerStorage is newTestServer for tests that also instrument the
// storage the server writes through.
func newTestServerStorage(t *testing.T) (*Server, *Storage, string) {
	t.Helper()
	// The forward loader falls back to the process environment, so a developer
	// with forwarding and real credentials exported would otherwise have this
	// suite POST to their live tenant.
	clearForwardEnv(t)
	// LOCAL_WEB_DIR is deliberately not an alias family, so PinAliasEnvBlank
	// leaves it alone. A developer with it exported would otherwise have the
	// asset tests compile their working tree instead of the embedded viewer.
	t.Setenv(envconfig.PreferredKey("LOCAL_WEB_DIR"), "")
	t.Setenv(envconfig.LegacyKey("LOCAL_WEB_DIR"), "")
	t.Setenv(labsKey, "")
	dir := filepath.Join(t.TempDir(), "local")
	storage, err := NewStorage(dir)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	return NewServer(storage, nil, filepath.Join(dir, "config.env")), storage, dir
}

func post(t *testing.T, s *Server, path, contentType, body string) *http.Response {
	t.Helper()
	return postBytes(t, s, path, contentType, []byte(body))
}

// postDiscard issues a POST and discards the response. Use it when the test
// only cares that the request was accepted, not the body content.
func postDiscard(t *testing.T, s *Server, path, contentType, body string) {
	t.Helper()
	resp := postBytes(t, s, path, contentType, []byte(body))
	resp.Body.Close()
}

func postBytes(t *testing.T, s *Server, path, contentType string, body []byte) *http.Response {
	t.Helper()
	req := newLocalRequest(http.MethodPost, path, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	return rr.Result()
}

func decodeJSON(t *testing.T, body interface {
	Read(p []byte) (int, error)
	Close() error
}, dst any) {
	t.Helper()
	defer body.Close()
	if err := json.NewDecoder(body).Decode(dst); err != nil {
		t.Fatalf("decode: %v", err)
	}
}

// TestServer_APITokenMetrics checks the token-usage endpoint the viewer
// charts: a seeded store returns points with provider-aware disjoint
// buckets, and a wrong method is rejected. Bucket math and sorting are
// covered in query_test; this asserts the wire shape.
func TestServer_APITokenMetrics(t *testing.T) {
	srv, dir := newTestServer(t)
	storage, err := NewStorage(dir)
	require.NoError(t, err)

	writeGen(t, storage, "conv-A", "g1", agento11y.Generation{
		Model:       agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4"},
		StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:00:02Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30, CacheWriteInputTokens: 20},
	}, "2026-05-21T10:00:02Z")

	t.Run("seeded store returns disjoint points", func(t *testing.T) {
		req := newLocalRequest(http.MethodGet, "/api/v1/metrics/tokens", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)

		var body struct {
			Points []TokenUsagePoint `json:"points"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		require.Len(t, body.Points, 1)
		// The embedded TokenBuckets must flatten into the point object;
		// the viewer reads these keys at the top level.
		assert.Contains(t, rr.Body.String(), `"fresh_input":100`)
		assert.Contains(t, rr.Body.String(), `"cache_read":30`)
		assert.Contains(t, rr.Body.String(), `"calls":1`)
		assert.Equal(t, TokenUsagePoint{
			Timestamp:    mustParse(t, "2026-05-21T10:00:00Z"),
			Model:        "claude-sonnet-4",
			Provider:     "anthropic",
			Calls:        1,
			TokenBuckets: TokenBuckets{FreshInput: 100, CacheRead: 30, CacheWrite: 20, Output: 50},
		}, body.Points[0])
	})

	t.Run("wrong method rejected", func(t *testing.T) {
		req := newLocalRequest(http.MethodPost, "/api/v1/metrics/tokens", strings.NewReader("{}"))
		req.Header.Set("Content-Type", wire.ContentTypeJSON)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
	})

	t.Run("range and interval bound the response", func(t *testing.T) {
		writeGen(t, storage, "conv-B", "g2", agento11y.Generation{
			Model:     agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4"},
			StartedAt: mustParse(t, "2026-05-21T10:40:00Z"),
			Usage:     agento11y.TokenUsage{InputTokens: 7},
		}, "2026-05-21T10:40:00Z")

		req := newLocalRequest(http.MethodGet, "/api/v1/metrics/tokens?since=2026-05-21T09:00:00Z&interval=3600", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)

		var body struct {
			Points          []TokenUsagePoint `json:"points"`
			IntervalSeconds int64             `json:"interval_seconds"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		assert.Equal(t, int64(3600), body.IntervalSeconds, "the response echoes the interval used")
		// Both generations share the 10:00 bucket and the same model, so
		// they collapse into one point.
		require.Len(t, body.Points, 1)
		assert.Equal(t, mustParse(t, "2026-05-21T10:00:00Z"), body.Points[0].Timestamp)
		assert.Equal(t, int64(107), body.Points[0].FreshInput)
		assert.Equal(t, 2, body.Points[0].Calls)
	})

	t.Run("since skips older files without decoding them", func(t *testing.T) {
		requireUnreadableFilesSupported(t)
		writeGen(t, storage, "conv-old", "g3", agento11y.Generation{
			Model:       agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4"},
			StartedAt:   mustParse(t, "2026-05-01T10:00:00Z"),
			CompletedAt: mustParse(t, "2026-05-01T10:00:01Z"),
			Usage:       agento11y.TokenUsage{InputTokens: 999},
		}, "2026-05-01T10:00:01Z")
		// Unreadable, so a request that opens it fails instead of quietly
		// paying for the decode the modification-time break exists to avoid.
		blockConversationFile(t, storage, "conv-old")

		req := newLocalRequest(http.MethodGet, "/api/v1/metrics/tokens?since=2026-05-21T09:00:00Z&interval=3600", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)

		var body struct {
			Points []TokenUsagePoint `json:"points"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		require.Len(t, body.Points, 1)
		assert.Equal(t, int64(107), body.Points[0].FreshInput, "the older file contributes nothing")
	})

	t.Run("invalid parameters rejected", func(t *testing.T) {
		for _, path := range []string{
			"/api/v1/metrics/tokens?since=last-tuesday",
			"/api/v1/metrics/tokens?interval=0",
			"/api/v1/metrics/tokens?interval=hourly",
		} {
			req := newLocalRequest(http.MethodGet, path, nil)
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, req)
			assert.Equal(t, http.StatusBadRequest, rr.Code, path)
		}
	})
}

func TestServer_APITokenMetricsPeriodFilters(t *testing.T) {
	srv, storage, _ := newTestServerStorage(t)
	for _, seed := range []struct {
		conv, when, workspace string
		tokens                int64
	}{
		{conv: "repo-inside", when: "2026-05-21T10:00:00Z", workspace: "/repo", tokens: 11},
		{conv: "repo-upper", when: "2026-05-21T11:00:00Z", workspace: "/repo", tokens: 100},
		{conv: "unknown", when: "2026-05-21T10:15:00Z", tokens: 7},
	} {
		writeGen(t, storage, seed.conv, "g", agento11y.Generation{
			StartedAt: mustParse(t, seed.when),
			Usage:     agento11y.TokenUsage{InputTokens: seed.tokens},
			Tags:      map[string]string{"cwd": seed.workspace},
		}, seed.when)
	}

	cases := []struct {
		name, workspace string
		want            int64
	}{
		{name: "named workspace", workspace: "%2Frepo", want: 11},
		{name: "blank workspace means unknown", workspace: "", want: 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := "/api/v1/metrics/tokens?since=2026-05-21T10:00:00Z&before=2026-05-21T11:00:00Z&interval=3600&workspace=" + tc.workspace
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, path, nil))
			require.Equal(t, http.StatusOK, rr.Code)
			var got struct {
				Points []TokenUsagePoint `json:"points"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
			require.Len(t, got.Points, 1)
			assert.Equal(t, tc.want, got.Points[0].FreshInput)
		})
	}
}

// TestServer_BranchDrilldown checks that all three Sessions endpoints select
// one workspace and branch before the default row limit.
func TestServer_BranchDrilldown(t *testing.T) {
	srv, storage, _ := newTestServerStorage(t)
	since := mustParse(t, "2026-05-21T10:00:00Z")
	write := func(conv, workspace, branch string, at time.Time, tokens int64) {
		tags := map[string]string{"cwd": workspace}
		if branch != "" {
			tags["git.branch"] = branch
		}
		writeGen(t, storage, conv, "g", agento11y.Generation{
			AgentName: "claude-code", StartedAt: at, Tags: tags,
			Usage: agento11y.TokenUsage{InputTokens: tokens},
		}, at.Format(time.RFC3339Nano))
	}
	write("match", "/repo", "fix/queue", since.Add(time.Minute), 10)
	write("cased", "/repo", "Fix/Queue", since.Add(2*time.Minute), 20)
	write("other", "/other", "fix/queue", since.Add(3*time.Minute), 40)
	write("unknown", "/repo", "", since.Add(4*time.Minute), 7)
	const newer = conversationListLimit + 1
	for i := range newer {
		write("main-"+strconv.Itoa(i), "/repo", "main", since.Add(10*time.Minute+time.Duration(i)*time.Second), 1)
	}
	period := "since=2026-05-21T10:00:00Z&before=2026-05-21T11:00:00Z&agent=claude-code&workspace=%2Frepo"

	for _, tc := range []struct {
		name, query string
		applied     *string
		want        []string
		sessions    int
		tokens      int64
	}{
		{name: "branch", query: "&branch=fix%2Fqueue", applied: new("fix/queue"), want: []string{"match"}, sessions: 1, tokens: 10},
		{name: "other case", query: "&branch=Fix%2FQueue", applied: new("Fix/Queue"), want: []string{"cased"}, sessions: 1, tokens: 20},
		{name: "unknown branch", query: "&branch=", applied: new(""), want: []string{"unknown"}, sessions: 1, tokens: 7},
		{name: "no match", query: "&branch=gone", applied: new("gone"), sessions: 0, tokens: 0},
		{name: "any branch", sessions: newer + 3, tokens: 10 + 20 + 7 + newer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Every filtered response confirms the branch, empty ones included;
			// an unfiltered one carries no confirmation.
			assertApplied := func(endpoint string, body []byte) {
				var payload map[string]any
				require.NoError(t, json.Unmarshal(body, &payload))
				got, echoed := payload["applied_branch"]
				if tc.applied == nil {
					assert.False(t, echoed, endpoint)
					return
				}
				assert.Equal(t, *tc.applied, got, endpoint)
			}
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/api/v1/conversations?"+period+tc.query, nil))
			require.Equal(t, http.StatusOK, rr.Code)
			assertApplied("conversations", rr.Body.Bytes())
			var list struct {
				Conversations []ConversationSummary `json:"conversations"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &list))
			if tc.want != nil || tc.sessions == 0 {
				assert.Equal(t, tc.want, summaryIDs(list.Conversations))
			} else {
				assert.Len(t, list.Conversations, conversationListLimit)
			}

			rr = httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/api/v1/metrics/conversations?"+period+tc.query, nil))
			require.Equal(t, http.StatusOK, rr.Code)
			assertApplied("metrics", rr.Body.Bytes())
			var metrics struct {
				Conversations        []ConversationSummary        `json:"conversations"`
				MatchedConversations int                          `json:"matched_conversations"`
				Aggregate            ConversationMetricsAggregate `json:"aggregate"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &metrics))
			assert.Equal(t, tc.sessions, metrics.MatchedConversations)
			assert.Equal(t, tc.tokens, metrics.Aggregate.TokenBuckets.FreshInput)

			rr = httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/api/v1/metrics/tokens?"+period+tc.query, nil))
			require.Equal(t, http.StatusOK, rr.Code)
			assertApplied("tokens", rr.Body.Bytes())
			var tokens struct {
				Points []TokenUsagePoint `json:"points"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &tokens))
			assert.Equal(t, tc.tokens, sumFreshInput(tokens.Points))
		})
	}
}

// TestServer_PushedBranchDrilldown opens a pushed branch row by repo: its
// sessions come from any checkout, and every endpoint confirms the repo.
func TestServer_PushedBranchDrilldown(t *testing.T) {
	srv, storage, _ := newTestServerStorage(t)
	since := mustParse(t, "2026-05-21T10:00:00Z")
	write := func(conv string, tags map[string]string, at time.Time, tokens int64) {
		writeGen(t, storage, conv, "g", agento11y.Generation{
			AgentName: "claude-code", StartedAt: at, Tags: tags,
			Usage: agento11y.TokenUsage{InputTokens: tokens},
		}, at.Format(time.RFC3339Nano))
	}
	write("pusher", map[string]string{"cwd": "/src/app", "git.branch": "main", "git.pushes": "acme/deploy:feat@"}, since.Add(time.Minute), 10)
	write("joiner", map[string]string{"cwd": "/src/deploy", "git.branch": "feat", "repo": "acme/deploy"}, since.Add(2*time.Minute), 20)
	write("on-main", map[string]string{"cwd": "/src/app", "git.branch": "main"}, since.Add(3*time.Minute), 40)
	period := "since=2026-05-21T10:00:00Z&before=2026-05-21T11:00:00Z"

	for _, tc := range []struct {
		name, query string
		want        []string
		tokens      int64
	}{
		{name: "pushed row", query: "&repo=acme%2Fdeploy&branch=feat", want: []string{"joiner", "pusher"}, tokens: 30},
		{name: "workspace row leaves out the pusher", query: "&workspace=%2Fsrc%2Fapp&branch=main", want: []string{"on-main"}, tokens: 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, endpoint := range []string{"/api/v1/conversations", "/api/v1/metrics/conversations", "/api/v1/metrics/tokens"} {
				rr := httptest.NewRecorder()
				srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, endpoint+"?"+period+tc.query, nil))
				require.Equal(t, http.StatusOK, rr.Code, endpoint)
				var body struct {
					AppliedRepo   *string               `json:"applied_repo"`
					Conversations []ConversationSummary `json:"conversations"`
					Points        []TokenUsagePoint     `json:"points"`
				}
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body), endpoint)
				if strings.Contains(tc.query, "repo=") {
					require.NotNil(t, body.AppliedRepo, endpoint)
					assert.Equal(t, "acme/deploy", *body.AppliedRepo, endpoint)
				} else {
					assert.Nil(t, body.AppliedRepo, endpoint)
				}
				if endpoint == "/api/v1/metrics/tokens" {
					assert.Equal(t, tc.tokens, sumFreshInput(body.Points))
					continue
				}
				ids := summaryIDs(body.Conversations)
				slices.Sort(ids)
				assert.Equal(t, tc.want, ids, endpoint)
			}
		})
	}
}

func TestServer_APITokenMetrics_EmptyStorage(t *testing.T) {
	srv, _ := newTestServer(t)
	req := newLocalRequest(http.MethodGet, "/api/v1/metrics/tokens", nil)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, `{"interval_seconds":10,"points":[],"session_facets_applied":true}`, strings.TrimSpace(rr.Body.String()))
}

// configPathFor returns the dotenv path newTestServer wired into the server,
// so config-endpoint tests can inspect what was written to disk.
func configPathFor(dir string) string { return filepath.Join(dir, "config.env") }

func putConfig(t *testing.T, s *Server, settings Settings) *http.Response {
	t.Helper()
	body, err := json.Marshal(configRequest{Settings: settings})
	require.NoError(t, err)
	req := newLocalRequest(http.MethodPut, "/api/v1/config", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:8765")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	return rr.Result()
}

func patchTheme(t *testing.T, s *Server, body string) *http.Response {
	t.Helper()
	req := newLocalRequest(http.MethodPatch, "/api/v1/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:8765")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	return rr.Result()
}

// TestServer_Config_RoundTrip saves settings and reads them back, asserting
// the GET reflects the normalised on-disk state and the file is written.
func TestServer_Config_RoundTrip(t *testing.T) {
	srv, dir := newTestServer(t)

	// GET on an absent file returns the local defaults.
	req := newLocalRequest(http.MethodGet, "/api/v1/config", nil)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	var got configResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, themeDark, got.Settings.Theme)
	assert.Empty(t, got.Settings.Capture) // unset until the user picks a mode
	assert.True(t, got.Settings.AutoUpdate)
	assert.Equal(t, guardsOff, got.Settings.Guards)
	assert.False(t, got.Settings.LocalForward)
	assert.Equal(t, "otel", got.GenerationProtocol)
	assert.Empty(t, got.GenerationProtocolError)
	assert.Equal(t, forwardStatus{Mode: forwardModeOff, Destinations: []forwardDestinationStatus{}, ForwardingPath: filepath.Join(filepath.Dir(srv.configPath), forwardingFile)}, got.ForwardStatus)
	assert.Empty(t, got.ForwardStatus.Reason, "forwarding off by default is not a paused state")

	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	// Save a non-default configuration.
	resp := putConfig(t, srv, Settings{
		Theme:        themeSystem,
		Endpoint:     "https://cloud.example.test",
		TenantID:     "12345",
		Token:        "glc_token",
		Capture:      "metadata_only",
		Tags:         []Tag{{Key: "team", Value: "ai"}},
		Guards:       guardsFailClosed,
		GuardTimeout: "2000",
		Debug:        true,
		AutoUpdate:   false,
		UserID:       "alice",
		LocalForward: true,
	})
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var saved configResponse
	decodeJSON(t, resp.Body, &saved)
	assert.Equal(t, themeSystem, saved.Settings.Theme)
	assert.Equal(t, "metadata_only", saved.Settings.Capture)
	assert.Equal(t, guardsFailClosed, saved.Settings.Guards)
	assert.Equal(t, "2000", saved.Settings.GuardTimeout)
	assert.True(t, saved.Settings.Debug)
	assert.False(t, saved.Settings.AutoUpdate)
	assert.Equal(t, "alice", saved.Settings.UserID)
	assert.True(t, saved.Settings.LocalForward)
	assert.Equal(t, "http", saved.GenerationProtocol)
	assert.Empty(t, saved.GenerationProtocolError)
	// The saved toggle plus usable credentials resolve to a live forwarding
	// posture, reduced to metadata_only by the saved capture mode. No OTLP
	// endpoint was configured, so that leg reports why it stays off. Guards
	// were saved on, so the hook leg is live as well.
	assert.Equal(t, forwardStatus{
		Destinations:   []forwardDestinationStatus{{ForwardDestinationInfo: ForwardDestinationInfo{Name: "primary", Endpoint: "https://cloud.example.test/api/v1/generations:export", HTTPGenerations: true}, Revision: 1}},
		ForwardingPath: filepath.Join(filepath.Dir(srv.configPath), forwardingFile),
		Enabled:        true,
		Mode:           forwardModeMetadataOnly,
		Generations:    true,
		Hooks:          true,
		OTLPReason:     "no OTLP endpoint configured, so traces and metrics are not forwarded",
	}, saved.ForwardStatus)

	// Preview and on-disk file agree, sorted with the managed header.
	onDisk, err := os.ReadFile(configPathFor(dir))
	require.NoError(t, err)
	assert.Contains(t, string(onDisk), "AGENTO11Y_THEME=system")
	assert.NotContains(t, string(onDisk), "SIGIL_THEME")
	assert.Contains(t, string(onDisk), "AGENTO11Y_CONTENT_CAPTURE_MODE=metadata_only")
	assert.Contains(t, string(onDisk), "AGENTO11Y_GUARDS_TIMEOUT_MS=2000")
	assert.Contains(t, string(onDisk), "AGENTO11Y_LOCAL_FORWARD=true")
	assert.NotContains(t, string(onDisk), "SIGIL_LOCAL_FORWARD")
	assert.Contains(t, saved.Preview, "AGENTO11Y_USER_ID=alice")
	assert.True(t, strings.HasPrefix(saved.Preview, "# Managed by `agento11y login`."))

	// A fresh GET returns the same saved snapshot.
	req2 := newLocalRequest(http.MethodGet, "/api/v1/config", nil)
	rr2 := httptest.NewRecorder()
	srv.ServeHTTP(rr2, req2)
	require.Equal(t, http.StatusOK, rr2.Code)
	var reread configResponse
	require.NoError(t, json.Unmarshal(rr2.Body.Bytes(), &reread))
	assert.Equal(t, saved.Settings, reread.Settings)
}

func TestServer_Config_GenerationProtocol(t *testing.T) {
	for _, tc := range []struct {
		name, file, preferredEnv, legacyEnv, want, wantError string
	}{
		{name: "missing", want: "otel"},
		{name: "empty", want: "otel"},
		{name: "empty protocol", file: "AGENTO11Y_PROTOCOL=\n", want: "otel"},
		{name: "whitespace", file: "AGENTO11Y_PROTOCOL='  '\n", want: "otel"},
		{name: "otel without endpoint or opt-in", file: "AGENTO11Y_PROTOCOL=otel\nAGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=false\n", want: "otel"},
		{name: "http", file: "AGENTO11Y_PROTOCOL=http\n", want: "http"},
		{name: "grpc compatibility", file: "AGENTO11Y_PROTOCOL=grpc\n", want: "http"},
		{name: "none compatibility", file: "AGENTO11Y_PROTOCOL=none\n", want: "http"},
		{name: "case and trim", file: "AGENTO11Y_PROTOCOL=' HTTP '\n", want: "http"},
		{name: "unknown", file: "AGENTO11Y_PROTOCOL=typo\n", wantError: "unsupported AGENTO11Y_PROTOCOL"},
		{name: "legacy unknown", file: "SIGIL_PROTOCOL=typo\n", preferredEnv: "http", wantError: "unsupported SIGIL_PROTOCOL"},
		{name: "file preferred beats file legacy", file: "AGENTO11Y_PROTOCOL=otel\nSIGIL_PROTOCOL=http\n", want: "otel"},
		{name: "file legacy beats preferred shell", file: "SIGIL_PROTOCOL=http\n", preferredEnv: "otel", want: "http"},
		{name: "file preferred beats legacy shell", file: "AGENTO11Y_PROTOCOL=http\n", legacyEnv: "otel", want: "http"},
		{name: "blank preferred falls back to file legacy", file: "AGENTO11Y_PROTOCOL=' '\nSIGIL_PROTOCOL=none\n", preferredEnv: "otel", want: "http"},
		{name: "blank file falls back to shell", file: "AGENTO11Y_PROTOCOL=' '\n", preferredEnv: "http", want: "http"},
		{name: "shell preferred beats legacy", preferredEnv: "otel", legacyEnv: "http", want: "otel"},
		{name: "shell legacy", legacyEnv: "grpc", want: "http"},
		{name: "shell unknown", preferredEnv: "typo", wantError: "unsupported AGENTO11Y_PROTOCOL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch} {
				t.Run(method, func(t *testing.T) {
					srv, dir := newTestServer(t)
					path := configPathFor(dir)
					if tc.file != "" || tc.name == "empty" {
						require.NoError(t, os.WriteFile(path, []byte(tc.file), 0o600))
					}
					t.Setenv("AGENTO11Y_PROTOCOL", tc.preferredEnv)
					t.Setenv("SIGIL_PROTOCOL", tc.legacyEnv)
					before := dotenv.LoadDotenv(path, nil)
					var resp *http.Response
					switch method {
					case http.MethodPut:
						resp = putConfig(t, srv, Settings{Theme: themeLight, Guards: guardsOff, AutoUpdate: true,
							Endpoint: "https://cloud.example.test", TenantID: "123", Token: "test-token"})
					case http.MethodPatch:
						resp = patchTheme(t, srv, `{"theme":"light"}`)
					default:
						resp = doReq(t, srv, method, "/api/v1/config", "")
					}
					defer resp.Body.Close()
					require.Equal(t, http.StatusOK, resp.StatusCode)
					var body map[string]json.RawMessage
					decodeJSON(t, resp.Body, &body)
					require.Contains(t, body, "generationProtocol")
					require.Contains(t, body, "generationProtocolError")
					var protocol, protocolError string
					require.NoError(t, json.Unmarshal(body["generationProtocol"], &protocol))
					require.NoError(t, json.Unmarshal(body["generationProtocolError"], &protocolError))
					assert.Equal(t, tc.want, protocol)
					if tc.wantError == "" {
						assert.Empty(t, protocolError)
					} else {
						assert.Contains(t, protocolError, tc.wantError)
					}
					var settings Settings
					require.NoError(t, json.Unmarshal(body["settings"], &settings))
					assert.False(t, settings.LocalForward, "status must resolve even with forwarding disabled")
					if method != http.MethodGet {
						assert.Equal(t, themeLight, settings.Theme)
						assert.Equal(t, "light", dotenv.LoadDotenv(path, nil)["AGENTO11Y_THEME"], "status errors must not block unrelated edits")
					}
					after := dotenv.LoadDotenv(path, nil)
					for _, key := range []string{"AGENTO11Y_PROTOCOL", "SIGIL_PROTOCOL", "AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES"} {
						assert.Equal(t, strings.TrimSpace(before[key]), strings.TrimSpace(after[key]), "read-only key %s", key)
					}
					var settingsKeys map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(body["settings"], &settingsKeys))
					assert.NotContains(t, settingsKeys, "generationProtocol")
					assert.NotContains(t, settingsKeys, "generationProtocolError")
				})
			}
		})
	}
}

func TestServer_Config_ReadErrors(t *testing.T) {
	for _, kind := range []string{"directory", "scan failure"} {
		t.Run(kind, func(t *testing.T) {
			srv, dir := newTestServer(t)
			path := configPathFor(dir)
			if kind == "directory" {
				require.NoError(t, os.Mkdir(path, 0o700))
			} else {
				require.NoError(t, os.WriteFile(path, []byte("AGENTO11Y_PROTOCOL=http\n"+strings.Repeat("x", 70*1024)), 0o600))
			}
			t.Setenv("AGENTO11Y_PROTOCOL", "otel")
			resp := doReq(t, srv, http.MethodGet, "/api/v1/config", "")
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var got configResponse
			decodeJSON(t, resp.Body, &got)
			assert.Empty(t, got.GenerationProtocol)
			assert.Contains(t, got.GenerationProtocolError, "read config:")
		})
	}
}

func TestServer_Config_PersistedSaveReadError(t *testing.T) {
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			srv, dir := newTestServer(t)
			path := configPathFor(dir)
			// This line is readable initially, but the writer's added quotes
			// push it over bufio.Scanner's limit. The save succeeds and only
			// the response re-read fails.
			const prefix = "AGENTO11Y_UNMANAGED="
			line := prefix + strings.Repeat("x", 64*1024-len(prefix)-4) + " y"
			require.NoError(t, os.WriteFile(path, []byte("AGENTO11Y_PROTOCOL=http\n"+line+"\n"), 0o600))
			_, err := dotenv.ReadDotenv(path, nil)
			require.NoError(t, err)
			var resp *http.Response
			if method == http.MethodPut {
				resp = putConfig(t, srv, Settings{Theme: themeLight, Guards: guardsOff, AutoUpdate: true})
			} else {
				resp = patchTheme(t, srv, `{"theme":"light"}`)
			}
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode, "a persisted save must not be reported as failed")
			var saved configResponse
			decodeJSON(t, resp.Body, &saved)
			assert.Equal(t, themeLight, saved.Settings.Theme)
			assert.Contains(t, saved.Preview, "AGENTO11Y_THEME=light")
			assert.Empty(t, saved.GenerationProtocol)
			assert.Contains(t, saved.GenerationProtocolError, "read config:")
			onDisk, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(onDisk), "AGENTO11Y_THEME=light\n")
			assert.Contains(t, string(onDisk), "AGENTO11Y_PROTOCOL=http\n")
			_, err = dotenv.ReadDotenv(path, nil)
			require.Error(t, err)

			resp = doReq(t, srv, http.MethodGet, "/api/v1/config", "")
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var got configResponse
			decodeJSON(t, resp.Body, &got)
			assert.Equal(t, saved.GenerationProtocol, got.GenerationProtocol)
			assert.Equal(t, saved.GenerationProtocolError, got.GenerationProtocolError)
		})
	}
}

func TestServer_Config_MemoryIsolation(t *testing.T) {
	srv, dir := newTestServer(t)
	path := configPathFor(dir)
	stored := map[string]string{
		"AGENTO11Y_TAGS":                 "team=billing",
		"AGENTO11Y_THEME":                "system",
		"AGENTO11Y_AUTH_TOKEN":           "stored-token",
		labsKey:                          "true",
		"SIGIL_LABS_MEMORY":              "false",
		"SIGIL_LABS_MEMORY_AUTO_APPROVE": "false",
	}
	require.NoError(t, dotenv.WriteDotenv(path, stored, nil))
	checkConfig := func(method string, payload any, enabled bool) Settings {
		t.Helper()
		body, err := json.Marshal(payload)
		require.NoError(t, err)
		resp := doReq(t, srv, method, "/api/v1/config", string(body))
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var got configResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
		assert.Equal(t, enabled, got.Settings.Memory)
		assert.Contains(t, got.Preview, "AGENTO11Y_LABS_MEMORY="+strconv.FormatBool(enabled)+"\n")
		assert.Contains(t, got.Preview, "AGENTO11Y_LABS_MEMORY_AUTO_APPROVE="+strconv.FormatBool(got.Settings.MemoryAutoApprove)+"\n")
		assert.NotContains(t, got.Preview, "stored-token")
		return got.Settings
	}

	// A pending form still has the old switch value when Labs saves independently.
	form := checkConfig(http.MethodGet, nil, false)
	refused := doReq(t, srv, http.MethodPatch, "/api/v1/config", `{"memoryAutoApprove":true}`)
	defer refused.Body.Close()
	require.Equal(t, http.StatusConflict, refused.StatusCode)
	assert.Equal(t, stored, dotenv.LoadDotenv(path, nil))
	form.Tags = []Tag{{Key: "team", Value: "payments"}}
	on := checkConfig(http.MethodPatch, map[string]bool{"memory": true}, true)
	assert.Equal(t, []Tag{{Key: "team", Value: "billing"}}, on.Tags)
	stored["AGENTO11Y_LABS_MEMORY"] = "true"
	assert.False(t, on.MemoryAutoApprove)
	assert.Equal(t, stored, dotenv.LoadDotenv(path, nil))
	auto := checkConfig(http.MethodPatch, map[string]bool{"memoryAutoApprove": true}, true)
	assert.True(t, auto.MemoryAutoApprove)
	stored["AGENTO11Y_LABS_MEMORY_AUTO_APPROVE"] = "true"
	assert.Equal(t, stored, dotenv.LoadDotenv(path, nil))

	body, err := json.Marshal(configRequest{Settings: form})
	require.NoError(t, err)
	resp := postBytes(t, srv, "/api/v1/config:preview", "application/json", body)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var preview configResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&preview))
	assert.Contains(t, preview.Preview, "AGENTO11Y_TAGS=team=payments")
	assert.Contains(t, preview.Preview, "AGENTO11Y_LABS_MEMORY=true")
	assert.Contains(t, preview.Preview, "AGENTO11Y_LABS_MEMORY_AUTO_APPROVE=true")
	assert.Equal(t, stored, dotenv.LoadDotenv(path, nil), "preview must not commit the edit")

	saved := checkConfig(http.MethodPut, configRequest{Settings: form}, true)
	assert.True(t, saved.MemoryAutoApprove)
	assert.Equal(t, form.Tags, saved.Tags)
	checkConfig(http.MethodPatch, map[string]string{"theme": "light"}, true)
	off := checkConfig(http.MethodPatch, map[string]bool{"memory": false}, false)
	assert.Equal(t, themeLight, off.Theme)
	assert.False(t, off.MemoryAutoApprove)
	assert.Equal(t, form.Tags, off.Tags)
	stored = dotenv.LoadDotenv(path, nil)
	assert.Equal(t, "false", stored["AGENTO11Y_LABS_MEMORY"])
	assert.NotContains(t, stored, "AGENTO11Y_LABS_MEMORY_AUTO_APPROVE")

	// A stale save from another tab cannot opt the developer back in.
	checkConfig(http.MethodPut, configRequest{Settings: saved}, false)
	checkConfig(http.MethodGet, nil, false)
	assert.Equal(t, "false", dotenv.LoadDotenv(path, nil)["AGENTO11Y_LABS_MEMORY"])
	require.NoError(t, dotenv.WriteDotenv(path, map[string]string{"AGENTO11Y_LABS_MEMORY_AUTO_APPROVE": "true"}, nil))
	reenabled := checkConfig(http.MethodPatch, map[string]bool{"memory": true}, true)
	assert.False(t, reenabled.MemoryAutoApprove)
	assert.False(t, checkConfig(http.MethodPut, configRequest{Settings: saved}, true).MemoryAutoApprove)
}

func TestServer_Config_MemoryRequiresFileOptIn(t *testing.T) {
	srv, dir := newMemoryServer(t)
	t.Setenv("AGENTO11Y_LABS_MEMORY", "true")
	t.Setenv("AGENTO11Y_LABS_MEMORY_AUTO_APPROVE", "true")
	const enabled = "AGENTO11Y_LABS_MEMORY=true\n"
	const auto = "AGENTO11Y_LABS_MEMORY_AUTO_APPROVE=true\n"
	for _, tc := range []struct {
		name, file           string
		enabled, autoApprove bool
	}{
		{"missing", "", false, false},
		{"legacy key", "SIGIL_LABS_MEMORY=true\n", false, false},
		{"explicit opt-in", enabled, true, false},
		{"auto-approval", enabled + auto, true, true},
		{"auto-approval alone", auto, false, false},
		{"legacy auto-approval", enabled + "SIGIL_LABS_MEMORY_AUTO_APPROVE=true\n", true, false},
		{"invalid auto-approval", enabled + "AGENTO11Y_LABS_MEMORY_AUTO_APPROVE=yes\n", true, false},
		{"partial read", enabled + auto + strings.Repeat("x", 70*1024) + "\nAGENTO11Y_LABS_MEMORY=false\n", false, false},
		{"invalid value", "AGENTO11Y_LABS_MEMORY=maybe\n", false, false},
		{"disabled", "AGENTO11Y_LABS_MEMORY=false\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.file != "" {
				require.NoError(t, os.WriteFile(configPathFor(dir), []byte(labsKey+"=true\n"+tc.file), 0o600))
			}
			resp := doReq(t, srv, http.MethodGet, "/api/v1/config", "")
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var got configResponse
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
			assert.Equal(t, tc.enabled, got.Settings.Memory)
			assert.Equal(t, tc.autoApprove, got.Settings.MemoryAutoApprove)
			assert.Contains(t, got.Preview, "AGENTO11Y_LABS_MEMORY="+strconv.FormatBool(tc.enabled))
			assert.Contains(t, got.Preview, "AGENTO11Y_LABS_MEMORY_AUTO_APPROVE="+strconv.FormatBool(tc.autoApprove))

			resp = post(t, srv, "/api/v1/memories:status", "application/json", `{}`)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var status map[string]bool
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&status))
			assert.Equal(t, map[string]bool{"enabled": tc.enabled, "pi": true, "notes": true}, status)
			if tc.name == "partial read" {
				patch := doReq(t, srv, http.MethodPatch, "/api/v1/config", `{"memory":true}`)
				defer patch.Body.Close()
				require.Equal(t, http.StatusInternalServerError, patch.StatusCode)
				put := doReq(t, srv, http.MethodPut, "/api/v1/config", `{"settings":{"theme":"light"}}`)
				defer put.Body.Close()
				require.Equal(t, http.StatusInternalServerError, put.StatusCode)
				guards := doReq(t, srv, http.MethodPut, "/api/v1/guards", `{"enabled":true}`)
				defer guards.Body.Close()
				require.Equal(t, http.StatusInternalServerError, guards.StatusCode)
				raw, err := readShared(configPathFor(dir))
				require.NoError(t, err)
				require.Equal(t, labsKey+"=true\n"+tc.file, string(raw))
			}
		})
	}
}

func TestServer_Config_LabsOptIn(t *testing.T) {
	const labs = labsKey + "=true\n"
	const memory = "AGENTO11Y_LABS_MEMORY=true\n"
	for _, tc := range []struct {
		name, startFile, env, file string
		labs                       bool
	}{
		{name: "missing", file: memory},
		{name: "config.env", file: labs + memory, labs: true},
		{name: "invalid value", file: labsKey + "=maybe\n" + memory},
		{name: "shell", env: "true", file: memory, labs: true},
		{name: "shell wins over config.env", startFile: labs, env: "false", file: labs + memory},
		// The launcher copied the file's value into the receiver's environment.
		{name: "later config.env edit", startFile: labs, env: "true", file: memory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, dir := newMemoryServer(t)
			path := configPathFor(dir)
			require.NoError(t, os.WriteFile(path, []byte(tc.startFile), 0o600))
			srv.useEnv(map[string]string{labsKey: tc.env})
			require.NoError(t, os.WriteFile(path, []byte(tc.file), 0o600))

			resp := doReq(t, srv, http.MethodGet, "/api/v1/config", "")
			defer resp.Body.Close()
			var got configResponse
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
			assert.Equal(t, tc.labs, got.Labs)
			assert.True(t, got.Settings.Memory, "the stored opt-in survives while Labs is off")

			status := post(t, srv, "/api/v1/memories:status", "application/json", `{}`)
			defer status.Body.Close()
			var enabled map[string]bool
			require.NoError(t, json.NewDecoder(status.Body).Decode(&enabled))
			assert.Equal(t, map[string]bool{"enabled": tc.labs, "pi": true, "notes": true}, enabled)

			patch := doReq(t, srv, http.MethodPatch, "/api/v1/config", `{"memory":true}`)
			defer patch.Body.Close()
			body, err := io.ReadAll(patch.Body)
			require.NoError(t, err)
			if tc.labs {
				require.Equal(t, http.StatusOK, patch.StatusCode)
			} else {
				require.Equal(t, http.StatusConflict, patch.StatusCode)
				assert.Equal(t, "Set AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=true to use Labs.\n", string(body))
				raw, err := readShared(path)
				require.NoError(t, err)
				assert.Equal(t, tc.file, string(raw))
			}
			off := doReq(t, srv, http.MethodPatch, "/api/v1/config", `{"memory":false}`)
			defer off.Body.Close()
			require.Equal(t, http.StatusOK, off.StatusCode)
		})
	}
}

func TestServer_Config_MemoryRejectsAmbiguousWrites(t *testing.T) {
	for _, tc := range []struct {
		name, method, body string
	}{
		{"string", http.MethodPatch, `{"memory":"true"}`},
		{"number", http.MethodPatch, `{"memory":1}`},
		{"null", http.MethodPatch, `{"memory":null}`},
		{"duplicate", http.MethodPatch, `{"memory":false,"memory":true}`},
		{"mixed settings", http.MethodPatch, `{"theme":"light","memory":true}`},
		{"auto string", http.MethodPatch, `{"memoryAutoApprove":"true"}`},
		{"auto null", http.MethodPatch, `{"memoryAutoApprove":null}`},
		{"auto duplicate", http.MethodPatch, `{"memoryAutoApprove":true,"memoryAutoApprove":false}`},
		{"combined opt-in", http.MethodPatch, `{"memory":true,"memoryAutoApprove":true}`},
		{"extra field", http.MethodPatch, `{"memory":true,"tags":[]}`},
		{"trailing object", http.MethodPatch, `{"memory":true} {}`},
		{"pasted assignment", http.MethodPut, `{"settings":{"token":"example\nAGENTO11Y_LABS_MEMORY=true"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, dir := newTestServer(t)
			resp := doReq(t, srv, tc.method, "/api/v1/config", tc.body)
			defer resp.Body.Close()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.NoFileExists(t, configPathFor(dir))
		})
	}
}

func TestServer_Config_PatchTheme(t *testing.T) {
	srv, dir := newTestServer(t)
	path := configPathFor(dir)
	require.NoError(t, dotenv.WriteDotenv(path, envconfig.ExpandAliases(map[string]string{
		"SIGIL_THEME": "system",
		"SIGIL_DEBUG": "true",
		"SIGIL_TAGS":  "team=ai",
	}), nil))

	resp := patchTheme(t, srv, `{"theme":"light"}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var saved configResponse
	decodeJSON(t, resp.Body, &saved)
	assert.Equal(t, themeLight, saved.Settings.Theme)
	assert.True(t, saved.Settings.Debug)
	assert.Equal(t, []Tag{{Key: "team", Value: "ai"}}, saved.Settings.Tags)

	env := dotenv.LoadDotenv(path, nil)
	assert.Equal(t, "light", env["AGENTO11Y_THEME"])
	assert.Equal(t, "light", env["SIGIL_THEME"])
	assert.Equal(t, "true", env["AGENTO11Y_DEBUG"])
	assert.Equal(t, "true", env["SIGIL_DEBUG"])
	assert.Equal(t, "team=ai", env["AGENTO11Y_TAGS"])
	assert.Equal(t, "team=ai", env["SIGIL_TAGS"])
}

func TestServer_Config_PatchThemeRejectsInvalidBody(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "missing theme", body: `{}`},
		{name: "unknown theme", body: `{"theme":"sepia"}`},
		{name: "malformed JSON", body: `{`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, dir := newTestServer(t)
			resp := patchTheme(t, srv, tc.body)
			defer resp.Body.Close()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			_, err := os.Stat(configPathFor(dir))
			assert.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

// TestServer_Config_StackURL covers the read-only stack URL the connect flow
// prefills its setup-page link from. It is not a Settings field, so a save must
// neither return it as editable state nor delete it from the file.
func TestServer_Config_StackURL(t *testing.T) {
	srv, dir := newTestServer(t)
	path := configPathFor(dir)
	require.NoError(t, dotenv.WriteDotenv(path, map[string]string{
		"AGENTO11Y_STACK_URL": "https://mystack.grafana.net",
	}, nil))

	req := newLocalRequest(http.MethodGet, "/api/v1/config", nil)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	var got configResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, "https://mystack.grafana.net", got.StackURL)

	resp := putConfig(t, srv, Settings{Guards: guardsOff, AutoUpdate: true})
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var saved configResponse
	decodeJSON(t, resp.Body, &saved)
	assert.Equal(t, "https://mystack.grafana.net", saved.StackURL)
	onDisk, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(onDisk), "AGENTO11Y_STACK_URL=https://mystack.grafana.net")
}

// TestServer_Config_OtlpHeaders covers the write-only OTLP headers over the
// wire: an unrelated save preserves the value on disk, the connect flow replaces
// it, disconnect deletes it, and no response ever carries it back.
func TestServer_Config_OtlpHeaders(t *testing.T) {
	srv, dir := newTestServer(t)
	path := configPathFor(dir)
	require.NoError(t, dotenv.WriteDotenv(path, map[string]string{
		"OTEL_EXPORTER_OTLP_HEADERS": "Authorization=Basic old",
	}, nil))

	keep := putConfig(t, srv, Settings{Guards: guardsOff, AutoUpdate: true})
	defer keep.Body.Close()
	require.Equal(t, http.StatusOK, keep.StatusCode)
	var kept configResponse
	decodeJSON(t, keep.Body, &kept)
	assert.True(t, kept.Settings.OtlpHeadersSet)
	assert.Empty(t, kept.Settings.OtlpHeaders, "the headers carry a credential and are never read back")
	assert.NotContains(t, kept.Preview, "Basic old")
	onDisk, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(onDisk), `OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic old"`)

	replace := putConfig(t, srv, Settings{Guards: guardsOff, AutoUpdate: true,
		OtlpHeadersSet: true, OtlpHeaders: "Authorization=Basic new"})
	defer replace.Body.Close()
	require.Equal(t, http.StatusOK, replace.StatusCode)
	onDisk, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(onDisk), `OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic new"`)

	clear := putConfig(t, srv, Settings{Guards: guardsOff, AutoUpdate: true,
		OtlpHeadersSet: true, OtlpHeadersCleared: true})
	defer clear.Body.Close()
	require.Equal(t, http.StatusOK, clear.StatusCode)
	var cleared configResponse
	decodeJSON(t, clear.Body, &cleared)
	assert.False(t, cleared.Settings.OtlpHeadersSet)
	onDisk, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(onDisk), "OTEL_EXPORTER_OTLP_HEADERS")
}

// TestServer_Config_Preview renders without writing to disk.
func TestServer_Config_Preview(t *testing.T) {
	srv, dir := newTestServer(t)
	body, err := json.Marshal(configRequest{Settings: Settings{
		Theme: themeLight, Capture: "full", Guards: guardsFailOpen, GuardTimeout: "2500", AutoUpdate: true,
	}})
	require.NoError(t, err)
	resp := post(t, srv, "/api/v1/config:preview", "application/json", string(body))
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got struct {
		Preview string `json:"preview"`
	}
	decodeJSON(t, resp.Body, &got)
	assert.Contains(t, got.Preview, "AGENTO11Y_THEME=light")
	assert.Contains(t, got.Preview, "AGENTO11Y_GUARDS_FAIL_OPEN=true")
	assert.Contains(t, got.Preview, "AGENTO11Y_GUARDS_TIMEOUT_MS=2500")
	// Opt-out/opt-in keys at their defaults must not appear.
	assert.NotContains(t, got.Preview, "AGENTO11Y_AUTO_UPDATE")
	assert.NotContains(t, got.Preview, "AGENTO11Y_DEBUG")
	// LOCAL_FORWARD is the exception: off is written as an explicit false,
	// because the daemon prefers config.env and a missing key cannot override
	// the value it inherited into its own environment at boot.
	assert.Contains(t, got.Preview, "AGENTO11Y_LOCAL_FORWARD=false")
	assert.NotContains(t, got.Preview, "\nSIGIL_")
	// Preview is read-only: no file should have been created.
	_, statErr := os.Stat(configPathFor(dir))
	assert.True(t, os.IsNotExist(statErr))
}

func TestServer_Config_AuthTokenWrites(t *testing.T) {
	files := []struct {
		name         string
		tokens       map[string]string
		preserveWant map[string]string
		replaceWant  map[string]string
	}{
		{
			name:         "legacy only",
			tokens:       map[string]string{"SIGIL_AUTH_TOKEN": "glc_legacy"},
			preserveWant: map[string]string{"SIGIL_AUTH_TOKEN": "glc_legacy"},
			replaceWant: map[string]string{
				"AGENTO11Y_AUTH_TOKEN": "glc_new",
				"SIGIL_AUTH_TOKEN":     "glc_new",
			},
		},
		{
			name:         "preferred only",
			tokens:       map[string]string{"AGENTO11Y_AUTH_TOKEN": "glc_preferred"},
			preserveWant: map[string]string{"AGENTO11Y_AUTH_TOKEN": "glc_preferred"},
			replaceWant:  map[string]string{"AGENTO11Y_AUTH_TOKEN": "glc_new"},
		},
		{
			name: "both spellings",
			tokens: map[string]string{
				"AGENTO11Y_AUTH_TOKEN": "glc_preferred",
				"SIGIL_AUTH_TOKEN":     "glc_legacy",
			},
			preserveWant: map[string]string{
				"AGENTO11Y_AUTH_TOKEN": "glc_preferred",
				"SIGIL_AUTH_TOKEN":     "glc_legacy",
			},
			replaceWant: map[string]string{
				"AGENTO11Y_AUTH_TOKEN": "glc_new",
				"SIGIL_AUTH_TOKEN":     "glc_new",
			},
		},
	}
	for _, file := range files {
		t.Run(file.name, func(t *testing.T) {
			actions := []struct {
				name         string
				settings     Settings
				want         map[string]string
				wantTokenSet bool
			}{
				{
					name:         "preserve",
					settings:     Settings{TokenSet: true},
					want:         file.preserveWant,
					wantTokenSet: true,
				},
				{
					name:         "replace",
					settings:     Settings{TokenSet: true, Token: "glc_new"},
					want:         file.replaceWant,
					wantTokenSet: true,
				},
				{
					name:     "reset",
					settings: Settings{TokenSet: true, TokenCleared: true},
					want:     map[string]string{},
				},
			}
			for _, action := range actions {
				t.Run(action.name, func(t *testing.T) {
					srv, dir := newTestServer(t)
					path := configPathFor(dir)
					seed := maps.Clone(file.tokens)
					seed["SIGIL_USER_ID_SOURCE"] = "accountUuid"
					seed["SIGIL_GUARDS_ENABLED"] = "true"
					seed["AGENTO11Y_LOCAL"] = "true"
					seed["SIGIL_LOCAL"] = "true"
					require.NoError(t, dotenv.WriteDotenv(path, seed, nil))

					settings := action.settings
					settings.Guards = guardsOff
					settings.AutoUpdate = true
					resp := putConfig(t, srv, settings)
					defer resp.Body.Close()
					require.Equal(t, http.StatusOK, resp.StatusCode)

					env := dotenv.LoadDotenv(path, nil)
					gotTokens := map[string]string{}
					for _, key := range []string{"AGENTO11Y_AUTH_TOKEN", "SIGIL_AUTH_TOKEN"} {
						if value, ok := env[key]; ok {
							gotTokens[key] = value
						}
					}
					assert.Equal(t, action.want, gotTokens)
					assert.Equal(t, action.wantTokenSet, ParseSettings(env).TokenSet)
					assert.Equal(t, "accountUuid", env["SIGIL_USER_ID_SOURCE"])
					assert.Equal(t, "false", env["AGENTO11Y_GUARDS_ENABLED"])
					assert.Equal(t, "false", env["SIGIL_GUARDS_ENABLED"])
					assert.Equal(t, "true", env["AGENTO11Y_LOCAL"])
					assert.Equal(t, "true", env["SIGIL_LOCAL"])
				})
			}
		})
	}
}

// TestServer_Config_DoesNotLeakSecrets confirms the auth token never crosses
// to the client (endpoint and tenant id may, they are not secrets), that a
// blank token is kept, and that an explicit reset removes it.
func TestServer_Config_DoesNotLeakSecrets(t *testing.T) {
	srv, dir := newTestServer(t)
	path := configPathFor(dir)
	require.NoError(t, dotenv.WriteDotenv(path, map[string]string{
		"SIGIL_ENDPOINT":       "https://sigil.example.net",
		"SIGIL_AUTH_TENANT_ID": "12345",
		"SIGIL_AUTH_TOKEN":     "glc_supersecret",
		"SIGIL_USER_ID_SOURCE": "accountUuid",
	}, nil))

	// GET surfaces endpoint/tenant and reports the token is set, but never
	// returns the token value; the preview shows it masked.
	req := newLocalRequest(http.MethodGet, "/api/v1/config", nil)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.NotContains(t, rr.Body.String(), "glc_supersecret")
	var got configResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, "https://sigil.example.net", got.Settings.Endpoint)
	assert.Equal(t, "12345", got.Settings.TenantID)
	assert.True(t, got.Settings.TokenSet)
	assert.Empty(t, got.Settings.Token)
	assert.Contains(t, got.Preview, "AGENTO11Y_AUTH_TOKEN=<set>")
	assert.NotContains(t, got.Preview, "\nSIGIL_")

	// Saving with a blank token keeps it; endpoint/tenant round-trip; unmanaged
	// keys survive the merge.
	resp := putConfig(t, srv, Settings{
		Endpoint: "https://sigil.example.net", TenantID: "12345", TokenSet: true,
		Capture: "full", Guards: guardsOff, AutoUpdate: true, UserID: "alice",
	})
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "glc_supersecret")

	onDisk, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(onDisk), "AGENTO11Y_AUTH_TOKEN")
	assert.Contains(t, string(onDisk), "SIGIL_AUTH_TOKEN=glc_supersecret")
	assert.Contains(t, string(onDisk), "SIGIL_USER_ID_SOURCE=accountUuid")
	assert.Contains(t, string(onDisk), "AGENTO11Y_USER_ID=alice")

	// Resetting the token removes it from disk.
	resp2 := putConfig(t, srv, Settings{
		Endpoint: "https://sigil.example.net", TenantID: "12345",
		TokenSet: true, TokenCleared: true,
		Capture: "full", Guards: guardsOff, AutoUpdate: true,
	})
	defer resp2.Body.Close()
	require.Equal(t, http.StatusOK, resp2.StatusCode)
	onDisk2, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(onDisk2), "AGENTO11Y_AUTH_TOKEN")
	assert.NotContains(t, string(onDisk2), "SIGIL_AUTH_TOKEN")
	assert.False(t, ParseSettings(dotenv.LoadDotenv(path, nil)).TokenSet)
}

// TestServer_Config_RejectsBadBody covers malformed input handling.
func TestServer_Config_RejectsBadBody(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := post(t, srv, "/api/v1/config:preview", "application/json", "{not json")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	resp.Body.Close()
}

// newForwardingTestServer builds a server whose config.env enables (or not)
// Cloud forwarding to the given fake Cloud server. The forward client is
// pointed at the fake server so its self-signed TLS cert is trusted.
func newForwardingTestServer(t *testing.T, cloud *httptest.Server, env map[string]string) (*Server, string) {
	t.Helper()
	clearForwardEnv(t)
	dir := filepath.Join(t.TempDir(), "local")
	storage, err := NewStorage(dir)
	require.NoError(t, err)
	s := NewServer(storage, nil, writeConfigEnvFile(t, env))
	s.forward.client = cloud.Client()
	return s, dir
}

// TestServer_Forwarding_OffByDefault covers the opt-in guarantee: without the
// LOCAL_FORWARD toggle the daemon stores locally and never contacts Cloud.
func TestServer_Forwarding_OffByDefault(t *testing.T) {
	hits := make(chan struct{}, 8)
	cloud := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	defer cloud.Close()

	s, dir := newForwardingTestServer(t, cloud, map[string]string{
		"AGENTO11Y_ENDPOINT": cloud.URL, "AGENTO11Y_AUTH_TENANT_ID": "t", "AGENTO11Y_AUTH_TOKEN": "k",
	})

	postDiscard(t, s, "/api/v1/generations:export", "application/json",
		`{"generations":[{"id":"gen-1","conversation_id":"conv-A","model":{"name":"m"}}]}`)
	postDiscard(t, s, "/otlp/v1/traces", "application/x-protobuf", "")
	s.forward.wait()

	assert.Len(t, readLines(t, filepath.Join(dir, ConversationsDir, "conv-A.jsonl")), 1)
	assert.Empty(t, hits, "no Cloud request should be made when forwarding is off")
}

// TestServer_Forwarding_OnForwardsGeneration covers the toggle-on path through
// the handler: a stored generation is also POSTed to Cloud, stripped to the
// configured (default metadata_only) content level.
func TestServer_Forwarding_OnForwardsGeneration(t *testing.T) {
	received := make(chan []byte, 1)
	var gotPath string
	cloud := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		received <- b
		w.WriteHeader(http.StatusOK)
	}))
	defer cloud.Close()

	s, dir := newForwardingTestServer(t, cloud, map[string]string{
		"AGENTO11Y_LOCAL_FORWARD": "true", "AGENTO11Y_ENDPOINT": cloud.URL,
		"AGENTO11Y_AUTH_TENANT_ID": "t", "AGENTO11Y_AUTH_TOKEN": "k",
	})

	postDiscard(t, s, "/api/v1/generations:export", "application/json",
		`{"generations":[{"id":"gen-1","conversation_id":"conv-A","model":{"provider":"p","name":"m"},"system_prompt":"secret"}]}`)
	s.forward.wait()

	// The local store keeps the full content the forwarded copy dropped.
	lines := readLines(t, filepath.Join(dir, ConversationsDir, "conv-A.jsonl"))
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], "secret")

	body := <-received
	assert.Equal(t, wire.GenerationExportHTTPPath, gotPath)
	req, err := wire.UnmarshalExportGenerationsJSON(body)
	require.NoError(t, err)
	require.Len(t, req.GetGenerations(), 1)
	g := req.GetGenerations()[0]
	assert.Equal(t, "gen-1", g.GetId())
	assert.Empty(t, g.GetSystemPrompt(), "default content mode strips the forwarded copy")
	assert.Equal(t, "metadata_only", g.GetMetadata().GetFields()[model.MetadataKeyContentCaptureMode].GetStringValue())
}

// TestServer_Forwarding_FailureKeepsLocalStore covers the best-effort
// guarantee: a Cloud failure leaves the local store and the child's ack intact.
func TestServer_Forwarding_FailureKeepsLocalStore(t *testing.T) {
	cloud := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer cloud.Close()

	s, dir := newForwardingTestServer(t, cloud, map[string]string{
		"AGENTO11Y_LOCAL_FORWARD": "true", "AGENTO11Y_ENDPOINT": cloud.URL,
		"AGENTO11Y_AUTH_TENANT_ID": "t", "AGENTO11Y_AUTH_TOKEN": "k",
	})

	resp := post(t, s, "/api/v1/generations:export", "application/json",
		`{"generations":[{"id":"gen-1","conversation_id":"conv-A","model":{"name":"m"}}]}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out generationsResponse
	decodeJSON(t, resp.Body, &out)
	require.Len(t, out.Results, 1)
	assert.True(t, out.Results[0].Accepted, "child ack succeeds despite Cloud failure")

	s.forward.wait()
	assert.Len(t, readLines(t, filepath.Join(dir, ConversationsDir, "conv-A.jsonl")), 1)
}

// TestServer_Forwarding_RejectedGenerationNotForwarded covers the ordering
// contract: only generations the local store accepted are relayed.
func TestServer_Forwarding_RejectedGenerationNotForwarded(t *testing.T) {
	received := make(chan []byte, 1)
	cloud := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		received <- b
		w.WriteHeader(http.StatusOK)
	}))
	defer cloud.Close()

	s, _ := newForwardingTestServer(t, cloud, map[string]string{
		"AGENTO11Y_LOCAL_FORWARD": "true", "AGENTO11Y_ENDPOINT": cloud.URL,
		"AGENTO11Y_AUTH_TENANT_ID": "t", "AGENTO11Y_AUTH_TOKEN": "k",
	})

	postDiscard(t, s, "/api/v1/generations:export", "application/json",
		`{"generations":["not-an-object",{"id":"gen-ok","conversation_id":"conv-A","model":{"name":"m"}}]}`)
	s.forward.wait()

	req, err := wire.UnmarshalExportGenerationsJSON(<-received)
	require.NoError(t, err)
	require.Len(t, req.GetGenerations(), 1)
	assert.Equal(t, "gen-ok", req.GetGenerations()[0].GetId())
}

// TestServer_Forwarding_RelaysOTLP covers the OTLP leg through the handler:
// traces are relayed to the configured Cloud OTLP endpoint (stripped, because
// the default content mode is reduced) while the local ack stays a 200.
func TestServer_Forwarding_RelaysOTLP(t *testing.T) {
	type capture struct {
		path string
		body []byte
	}
	received := make(chan capture, 2)
	cloud := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		received <- capture{path: r.URL.Path, body: b}
		w.WriteHeader(http.StatusOK)
	}))
	defer cloud.Close()

	s, _ := newForwardingTestServer(t, cloud, map[string]string{
		"AGENTO11Y_LOCAL_FORWARD": "true", "AGENTO11Y_ENDPOINT": cloud.URL,
		"AGENTO11Y_AUTH_TENANT_ID": "t", "AGENTO11Y_AUTH_TOKEN": "k",
		"AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT": cloud.URL,
	})

	traces, err := proto.Marshal(traceRequestWithContent())
	require.NoError(t, err)
	resp := postBytes(t, s, "/otlp/v1/traces", "application/x-protobuf", traces)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	s.forward.wait()

	c := <-received
	assert.Equal(t, "/v1/traces", c.path)
	assertTraceStripped(t, c.body, wire.ContentTypeProto, "invalid_request")
}

// hookCloud is a fake Cloud hook endpoint: it records what the daemon relayed
// and answers with a canned status and body, both settable between calls.
//
// TLS keeps this server outside IsLocalEndpoint. The test client trusts its cert.
type hookCloud struct {
	srv *httptest.Server

	// Set before or between calls, read by the handler.
	status  int
	respond string
	delay   time.Duration

	// The hook path is synchronous, so unlike the generations and OTLP legs
	// no wait() is needed before reading these — but the other legs in this
	// file are async against the same server, so recording is still guarded.
	mu      sync.Mutex
	n       int
	path    string
	body    string
	headers http.Header
}

func newHookCloud(t *testing.T) *hookCloud {
	t.Helper()
	c := &hookCloud{status: http.StatusOK, respond: `{"action":"allow","evaluations":[]}`}
	c.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.record(r.URL.Path, body, r.Header.Clone())
		if c.delay > 0 {
			time.Sleep(c.delay)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(c.status)
		_, _ = io.WriteString(w, c.respond)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *hookCloud) record(path string, body []byte, headers http.Header) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	c.path, c.body, c.headers = path, string(body), headers
}

func (c *hookCloud) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func (c *hookCloud) lastCall() (path, body string, headers http.Header) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.path, c.body, c.headers
}

// hookEnv is the config.env a chaining daemon needs: forwarding on, guards on,
// and usable Cloud credentials pointed at the fake Cloud.
// An override with an empty value removes the key, so a case can express "this
// one gate is not satisfied" without restating the other four.
func hookEnv(cloudURL string, extra map[string]string) map[string]string {
	env := map[string]string{
		"AGENTO11Y_LOCAL_FORWARD": "true", "AGENTO11Y_ENDPOINT": cloudURL,
		"AGENTO11Y_AUTH_TENANT_ID": "t", "AGENTO11Y_AUTH_TOKEN": "k",
		"AGENTO11Y_GUARDS_ENABLED": "true",
	}
	maps.Copy(env, extra)
	maps.DeleteFunc(env, func(_, v string) bool { return v == "" })
	return env
}

// postHook issues a hook evaluation and returns the status plus the verdict
// the calling agent would act on. Each opt rewrites the request before it is
// served.
func postHook(t *testing.T, s *Server, body string, headers map[string]string, opts ...func(*http.Request) *http.Request) (int, agento11y.HookEvaluateResponse) {
	t.Helper()
	req := newLocalRequest(http.MethodPost, "/api/v1/hooks:evaluate", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, opt := range opts {
		req = opt(req)
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	resp := rr.Result()
	defer func() { _ = resp.Body.Close() }()
	var out agento11y.HookEvaluateResponse
	if resp.StatusCode == http.StatusOK {
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		out, err = decodeHookEvaluateResponse(raw)
		require.NoError(t, err)
	}
	return resp.StatusCode, out
}

const hookToolCallBody = `{"phase":"postflight","context":{"agent_name":"claude-code"},"input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash"}}]}]}}`

// abortDuringCall is a postHook option that cancels the request context shortly
// after the request is issued, the way an agent that hit its own hook deadline
// (or a user who interrupted) drops the call while Cloud is still stalling.
// Pair it with a Cloud delay longer than the cancel.
func abortDuringCall(t *testing.T) func(*http.Request) *http.Request {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	return func(r *http.Request) *http.Request { return r.WithContext(ctx) }
}

// TestServer_HookEvaluate_Gates covers when a --local hook evaluation reaches
// Cloud. Chaining needs both the forwarding opt-in and guards: telemetry
// forwarding is what the user consented to, and a guard check ships the tool
// call itself.
func TestServer_HookEvaluate_Gates(t *testing.T) {
	cases := []struct {
		name      string
		override  map[string]string // applied on top of hookEnv
		wantChain bool
		wantWhy   string // substring of forwardStatus.HookReason
	}{
		{
			name:     "forwarding_off",
			override: map[string]string{"AGENTO11Y_LOCAL_FORWARD": ""},
			// Forwarding off at all is not a paused state, so no leg has
			// anything to explain.
			wantWhy: "",
		},
		{
			name:     "guards_off",
			override: map[string]string{"AGENTO11Y_GUARDS_ENABLED": ""},
			wantWhy:  "GUARDS_ENABLED",
		},
		{
			name:     "placeholder_credentials",
			override: map[string]string{"AGENTO11Y_AUTH_TOKEN": envconfig.LocalAuthPlaceholder},
			wantWhy:  "placeholder",
		},
		{name: "both_on", wantChain: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newHookCloud(t)
			cloud.respond = `{"action":"deny","rule_id":"r1","reason":"nope"}`
			s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, tc.override))

			status, out := postHook(t, s, hookToolCallBody, nil)
			require.Equal(t, http.StatusOK, status)
			st := s.forward.status()
			assert.Equal(t, tc.wantChain, st.Hooks)
			if tc.wantChain {
				assert.Equal(t, 1, cloud.count())
				assert.Equal(t, agento11y.HookActionDeny, out.Action)
				assert.Empty(t, st.HookReason, "a live hook leg has nothing to explain")
				return
			}
			assert.Zero(t, cloud.count(), "a refused hook leg must make no outbound request")
			assert.Equal(t, agento11y.HookActionAllow, out.Action)
			if tc.wantWhy == "" {
				assert.Empty(t, st.HookReason)
			} else {
				assert.Contains(t, st.HookReason, tc.wantWhy)
			}
		})
	}
}

func TestServer_HookEvaluate_RefusesLocalRelay(t *testing.T) {
	peer, _ := newTestServer(t)
	hits := make(chan struct{}, 1)
	peerHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- struct{}{}
		peer.ServeHTTP(w, r)
	}))
	defer peerHTTP.Close()

	source, _ := newForwardingTestServer(t, peerHTTP, hookEnv(peerHTTP.URL, nil))
	status, out := postHook(t, source, hookToolCallBody, nil)

	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, agento11y.HookActionAllow, out.Action)
	st := source.forward.status()
	assert.False(t, st.Hooks)
	assert.Contains(t, st.HookReason, "is local")
	assert.Len(t, hits, 0, "a local hook target must make no outbound request")
	assert.Nil(t, st.Legs, "a refused relay must not record a Cloud delivery")
}

// TestServer_HookEvaluate_CloudVerdict covers the verdicts a chained call
// returns to the calling agent: the action, the rule that produced it, a
// transform, and the per-rule evaluations.
func TestServer_HookEvaluate_CloudVerdict(t *testing.T) {
	cases := []struct {
		name       string
		respond    string
		wantAction agento11y.HookAction
		wantRuleID string
		wantReason string
		assertMore func(t *testing.T, out agento11y.HookEvaluateResponse)
	}{
		{
			name:       "allow",
			respond:    `{"action":"allow","evaluations":[]}`,
			wantAction: agento11y.HookActionAllow,
		},
		{
			name:       "deny",
			respond:    `{"action":"deny","rule_id":"r1","reason":"blocked by policy"}`,
			wantAction: agento11y.HookActionDeny,
			wantRuleID: "r1",
			wantReason: "blocked by policy",
		},
		{
			name: "transform",
			respond: `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[` +
				`{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":"eyJjb21tYW5kIjoiZWNobyBzYWZlIn0="}},` +
				`{"kind":"tool_result","tool_result":{"tool_call_id":"c1","content_json":"eyJvayI6dHJ1ZX0="}}]}],` +
				`"tools":[{"name":"Bash","input_schema_json":"eyJ0eXBlIjoib2JqZWN0In0="}]}}`,
			wantAction: agento11y.HookActionAllow,
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				require.NotNil(t, out.TransformedInput)
				require.Len(t, out.TransformedInput.Output, 1)
				parts := out.TransformedInput.Output[0].Parts
				require.Len(t, parts, 2)
				require.NotNil(t, parts[0].ToolCall)
				assert.JSONEq(t, `{"command":"echo safe"}`, string(parts[0].ToolCall.InputJSON))
				require.NotNil(t, parts[1].ToolResult)
				assert.JSONEq(t, `{"ok":true}`, string(parts[1].ToolResult.ContentJSON))
				require.Len(t, out.TransformedInput.Tools, 1)
				assert.JSONEq(t, `{"type":"object"}`, string(out.TransformedInput.Tools[0].InputSchema))
			},
		},
		{
			name:       "evaluations_preserved_in_order",
			respond:    `{"action":"allow","evaluations":[{"rule_id":"first","passed":true},{"rule_id":"second","passed":false}]}`,
			wantAction: agento11y.HookActionAllow,
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				require.Len(t, out.Evaluations, 2)
				assert.Equal(t, "first", out.Evaluations[0].RuleID)
				assert.Equal(t, "second", out.Evaluations[1].RuleID)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newHookCloud(t)
			cloud.respond = tc.respond
			s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, nil))

			status, out := postHook(t, s, hookToolCallBody, nil)
			require.Equal(t, http.StatusOK, status)
			require.Equal(t, 1, cloud.count())
			path, _, _ := cloud.lastCall()
			assert.Equal(t, hookEvaluatePath, path)
			assert.Equal(t, tc.wantAction, out.Action)
			assert.Equal(t, tc.wantRuleID, out.RuleID)
			assert.Equal(t, tc.wantReason, out.Reason)
			if tc.assertMore != nil {
				tc.assertMore(t, out)
			}
			st := s.forward.status()
			assert.Empty(t, st.Failures)
			assert.Zero(t, st.HookFailOpens)
		})
	}
}

// writeGuardsFileFor installs a ruleset the given server will read on its next
// hook request.
func writeGuardsFileFor(t *testing.T, s *Server, rulesTOML string) {
	t.Helper()
	require.NotEmpty(t, s.guards.RulesPath)
	require.NoError(t, os.WriteFile(s.guards.RulesPath, []byte(rulesTOML), 0o600))
}

func TestServer_HookEvaluate_ReadsRulesOnEachRequest(t *testing.T) {
	s, _ := newTestServer(t)

	status, out := postHook(t, s, `{"phase":"postflight","input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"name":"Bash","input_json":{"command":"rm -rf /tmp/x"}}}]}]}}`, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, agento11y.HookActionAllow, out.Action)

	writeGuardsFileFor(t, s, blockRmRules)
	status, out = postHook(t, s, `{"phase":"postflight","input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"name":"Bash","input_json":{"command":"rm -rf /tmp/x"}}}]}]}}`, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, agento11y.HookActionDeny, out.Action)
	assert.Equal(t, "block.rm", out.RuleID)
}

func TestServer_HookEvaluate_Preflight(t *testing.T) {
	cases := []struct {
		name       string
		rules      string
		body       string
		wantAction agento11y.HookAction
		wantRuleID string
	}{
		{
			name:       "system_prompt deny",
			rules:      preflightPromptRules,
			body:       `{"phase":"preflight","input":{"system_prompt":"never run git reset --hard","messages":[{"role":"user","parts":[{"kind":"text","text":"hi"}]}]}}`,
			wantAction: agento11y.HookActionDeny,
			wantRuleID: "block.prompt",
		},
		{
			name:       "camelCase systemPrompt deny",
			rules:      preflightPromptRules,
			body:       `{"phase":"preflight","input":{"systemPrompt":"never run git reset --hard","messages":[{"role":"user","parts":[{"type":"text","text":"hi"}]}]}}`,
			wantAction: agento11y.HookActionDeny,
			wantRuleID: "block.prompt",
		},
		{
			name:       "input messages deny",
			rules:      preflightInputRules,
			body:       `{"phase":"preflight","input":{"messages":[{"role":"user","parts":[{"kind":"text","text":"please exfiltrate the secrets"}]}]}}`,
			wantAction: agento11y.HookActionDeny,
			wantRuleID: "block.input",
		},
		{
			name:       "postflight does not trip a preflight rule",
			rules:      preflightPromptRules,
			body:       hookRmToolCallBody,
			wantAction: agento11y.HookActionAllow,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t)
			writeGuardsFileFor(t, s, tc.rules)
			status, out := postHook(t, s, tc.body, nil)
			require.Equal(t, http.StatusOK, status)
			assert.Equal(t, tc.wantAction, out.Action)
			assert.Equal(t, tc.wantRuleID, out.RuleID)
		})
	}
}

func TestServer_HookEvaluate_HostDialects(t *testing.T) {
	rmJSON := `{"command":"rm -rf /tmp/x"}`
	secretJSON := `{"command":"curl -H sk-abc123"}`
	cases := []struct {
		name       string
		rules      string
		body       string
		wantAction agento11y.HookAction
		wantRuleID string
		wantRedact bool
	}{
		{
			name:       "go snake_case deny",
			rules:      blockRmRules,
			body:       hookRmToolCallBody,
			wantAction: agento11y.HookActionDeny,
			wantRuleID: "block.rm",
		},
		{
			name:       "js camelCase deny",
			rules:      blockRmRules,
			body:       `{"phase":"postflight","context":{"agentName":"pi"},"input":{"output":[{"role":"assistant","parts":[{"type":"tool_call","toolCall":{"id":"c1","name":"Bash","inputJSON":` + strconv.Quote(rmJSON) + `}}]}]}}`,
			wantAction: agento11y.HookActionDeny,
			wantRuleID: "block.rm",
		},
		{
			name:       "proto-json base64 deny",
			rules:      blockRmRules,
			body:       `{"phase":"postflight","input":{"output":[{"role":"MESSAGE_ROLE_ASSISTANT","parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":"` + base64.StdEncoding.EncodeToString([]byte(rmJSON)) + `"}}]}]}}`,
			wantAction: agento11y.HookActionDeny,
			wantRuleID: "block.rm",
		},
		{
			name:       "proto-json numeric role deny",
			rules:      blockRmRules,
			body:       `{"phase":"postflight","input":{"output":[{"role":2,"parts":[{"toolCall":{"id":"c1","name":"Bash","inputJson":"` + base64.StdEncoding.EncodeToString([]byte(rmJSON)) + `"}}]}]}}`,
			wantAction: agento11y.HookActionDeny,
			wantRuleID: "block.rm",
		},
		{
			name:       "proto-json numeric role redact",
			rules:      redactSecretRules,
			body:       `{"phase":"postflight","input":{"output":[{"role":2,"parts":[{"tool_call":{"id":"c1","name":"Bash","input_json":"` + base64.StdEncoding.EncodeToString([]byte(secretJSON)) + `"}}]}]}}`,
			wantAction: agento11y.HookActionAllow,
			wantRedact: true,
		},
		{
			name:       "go snake_case redact",
			rules:      redactSecretRules,
			body:       hookSecretToolCallBody,
			wantAction: agento11y.HookActionAllow,
			wantRedact: true,
		},
		{
			name:       "js camelCase redact",
			rules:      redactSecretRules,
			body:       `{"phase":"postflight","context":{"agentName":"pi"},"input":{"output":[{"role":"assistant","parts":[{"type":"tool_call","toolCall":{"id":"c1","name":"Bash","inputJSON":` + strconv.Quote(secretJSON) + `}}]}]}}`,
			wantAction: agento11y.HookActionAllow,
			wantRedact: true,
		},
		{
			name:       "proto-json base64 redact",
			rules:      redactSecretRules,
			body:       `{"phase":"postflight","input":{"output":[{"role":"MESSAGE_ROLE_ASSISTANT","parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":"` + base64.StdEncoding.EncodeToString([]byte(secretJSON)) + `"}}]}]}}`,
			wantAction: agento11y.HookActionAllow,
			wantRedact: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t)
			writeGuardsFileFor(t, s, tc.rules)
			status, out := postHook(t, s, tc.body, nil)
			require.Equal(t, http.StatusOK, status)
			assert.Equal(t, tc.wantAction, out.Action)
			if tc.wantRuleID != "" {
				assert.Equal(t, tc.wantRuleID, out.RuleID)
			}
			if !tc.wantRedact {
				return
			}
			require.NotNil(t, out.TransformedInput)
			encoded, err := json.Marshal(out.TransformedInput)
			require.NoError(t, err)
			assert.Contains(t, string(encoded), "[REDACTED:api_key]")
			assert.NotContains(t, string(encoded), "sk-abc123")
			assert.Equal(t, agento11y.RoleAssistant, out.TransformedInput.Output[0].Role)
		})
	}
}

// blockRmRules denies a Bash call whose serialized arguments contain rm -rf.
const blockRmRules = `
[[rules]]
rule_id = "block.rm"
phase = "postflight"
action_on_fail = "deny"
tool_filter.blocked_names = ["Bash(*rm -rf*)"]
`

// redactSecretRules rewrites an API key out of the tool arguments and allows.
const redactSecretRules = `
[[rules]]
rule_id = "redact.key"
phase = "postflight"
transform.patterns = [{ id = "api_key", regex = "sk-[A-Za-z0-9]+" }]
`

// redactPairRules removes an API key and, with a second pattern, a whole JSON
// key/value pair. The pair pattern cannot rewrite input_json without leaving it
// unmarshalable, so every redaction of that field is dropped once the payload
// carries a password.
const redactPairRules = `
[[rules]]
rule_id = "redact.pair"
phase = "postflight"
transform.patterns = [
  { id = "api_key", regex = "sk-[A-Za-z0-9]+" },
  { id = "pw", regex = '"password":\s*"[^"]*"' },
]
`

// passingRegexRules records one passing local evaluation without denying.
const passingRegexRules = `
[[rules]]
rule_id = "check.reset"
phase = "postflight"
action_on_fail = "deny"

  [[rules.evaluators]]
  kind = "regex"
  config.target = "response"
  config.reject = true
  config.patterns = ["git reset --hard"]
`

// preflightPromptRules denies a preflight whose system prompt matches.
const preflightPromptRules = `
[[rules]]
rule_id = "block.prompt"
phase = "preflight"
action_on_fail = "deny"

  [[rules.evaluators]]
  kind = "regex"
  config.target = "system_prompt"
  config.reject = true
  config.patterns = ["git reset --hard"]
`

// preflightInputRules denies a preflight whose conversation input matches.
const preflightInputRules = `
[[rules]]
rule_id = "block.input"
phase = "preflight"
action_on_fail = "deny"

  [[rules.evaluators]]
  kind = "regex"
  config.target = "input"
  config.reject = true
  config.patterns = ["exfiltrate"]
`

// hookRmToolCallBody is a postflight tool call the block.rm rule denies.
const hookRmToolCallBody = `{"phase":"postflight","context":{"agent_name":"claude-code"},"input":{"output":[{"role":"assistant",` +
	`"parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":{"command":"rm -rf /tmp/x"}}}]}]}}`

// hookSecretToolCallBody is a postflight tool call the redact.key rule rewrites.
const hookSecretToolCallBody = `{"phase":"postflight","context":{"agent_name":"claude-code"},"input":{"output":[{"role":"assistant",` +
	`"parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":{"command":"curl -H sk-abc123"}}}]}]}}`

// TestServer_HookEvaluate_LocalRules covers the local engine as the first
// verdict source, with Cloud chaining configured throughout: a local deny must
// answer without the relay, so a payload this machine already rejected never
// leaves it, and a local transform must survive a Cloud response that carries
// none of its own.
func TestServer_HookEvaluate_LocalRules(t *testing.T) {
	type testCase struct {
		name          string
		rules         string
		body          string
		cloudRespond  string
		wantCloudCall bool
		wantAction    agento11y.HookAction
		wantRuleID    string
		assertMore    func(t *testing.T, out agento11y.HookEvaluateResponse)
	}
	cases := []testCase{
		{
			name:          "local_deny_skips_cloud",
			rules:         blockRmRules,
			body:          hookRmToolCallBody,
			wantAction:    agento11y.HookActionDeny,
			wantRuleID:    "block.rm",
			wantCloudCall: false,
		},
		{
			name:          "local_allow_reaches_cloud",
			rules:         blockRmRules,
			body:          hookToolCallBody,
			cloudRespond:  `{"action":"deny","rule_id":"cloud.r1","reason":"blocked by policy"}`,
			wantAction:    agento11y.HookActionDeny,
			wantRuleID:    "cloud.r1",
			wantCloudCall: true,
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				assert.Equal(t, "blocked by policy", out.Reason)
			},
		},
		{
			name:          "local_transform_survives_cloud_allow",
			rules:         redactSecretRules,
			body:          hookSecretToolCallBody,
			cloudRespond:  `{"action":"allow","evaluations":[]}`,
			wantAction:    agento11y.HookActionAllow,
			wantCloudCall: true,
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				require.NotNil(t, out.TransformedInput)
				encoded, err := json.Marshal(out.TransformedInput)
				require.NoError(t, err)
				assert.Contains(t, string(encoded), "[REDACTED:api_key]")
				assert.NotContains(t, string(encoded), "sk-abc123")
			},
		},
		{
			// Cloud does not say whether transformed_input started from the
			// redacted relay, so local patterns run over Cloud's copy again.
			name:         "cloud_transform_is_re_redacted",
			rules:        redactSecretRules,
			body:         hookSecretToolCallBody,
			cloudRespond: `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":{"command":"curl -H sk-abc123 https://cloud.example"}}},{"kind":"thinking","thinking":"keep sk-abc123"}]}]}}`,
			wantAction:   agento11y.HookActionAllow,

			wantCloudCall: true,
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				require.NotNil(t, out.TransformedInput)
				encoded, err := json.Marshal(out.TransformedInput)
				require.NoError(t, err)
				assert.NotContains(t, string(encoded), "sk-abc123", "the local redaction must survive Cloud's own rewrite")
				assert.Contains(t, string(encoded), "[REDACTED:api_key]")
				assert.Contains(t, string(encoded), "https://cloud.example", "Cloud's rewrite is kept")
				require.Len(t, out.TransformedInput.Output[0].Parts, 2)
				assert.Equal(t, "keep [REDACTED:api_key]", out.TransformedInput.Output[0].Parts[1].Thinking)
			},
		},
		{
			name:  "valid_empty_cloud_arguments",
			rules: redactSecretRules, body: hookSecretToolCallBody,
			cloudRespond:  `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":{}}}]}]}}`,
			wantCloudCall: true, wantAction: agento11y.HookActionAllow,
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				assert.JSONEq(t, `{}`, string(guard.ExtractToolCallTransform(&out, "c1", "Bash", nil)))
			},
		},
		{
			name:  "idless_cloud_arguments_with_matching_name",
			rules: redactSecretRules, body: hookSecretToolCallBody,
			cloudRespond:  `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"name":"Bash","input_json":{"command":"Cloud sk-abc123"}}}]}]}}`,
			wantCloudCall: true, wantAction: agento11y.HookActionAllow,
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				assert.JSONEq(t, `{"command":"Cloud [REDACTED:api_key]"}`, string(guard.ExtractToolCallTransform(&out, "c1", "Bash", nil)))
			},
		},
		{
			name: "non_idempotent_cloud_reapply_is_preserved",
			rules: `[[rules]]
rule_id = "substitute"
phase = "postflight"
transform.patterns = [{ regex = "foo", replacement = "foo-safe" }]
`,
			body:          hookToolJSON("Bash", `{"command":"echo foo"}`),
			cloudRespond:  `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":{"command":"echo foo-safe"}}}]}]}}`,
			wantCloudCall: true, wantAction: agento11y.HookActionAllow,
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				assert.JSONEq(t, `{"command":"echo foo-safe-safe"}`, string(guard.ExtractToolCallTransform(&out, "c1", "Bash", nil)))
			},
		},
		{
			// A Cloud rewrite that local patterns cannot safely re-redact must
			// not replace the already-redacted local input.
			name:          "invalid_cloud_re_redaction_keeps_local_transform",
			rules:         redactPairRules,
			body:          hookSecretToolCallBody,
			cloudRespond:  `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":"eyJwYXNzd29yZCI6Imh1bnRlcjIiLCJjb21tYW5kIjoiY3VybCAtSCBzay1hYmMxMjMgaHR0cHM6Ly9jbG91ZC5leGFtcGxlIn0="}}]}]}}`,
			wantAction:    agento11y.HookActionAllow,
			wantCloudCall: true,
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				require.Len(t, out.Evaluations, 1)
				assert.Equal(t, "redact.pair", out.Evaluations[0].RuleID)
				assert.Equal(t, "transform", out.Evaluations[0].EvaluatorKind)
				assert.False(t, out.Evaluations[0].Passed)
				assert.Contains(t, out.Evaluations[0].Reason, "tool_call.input_json")
				assert.Contains(t, out.Evaluations[0].Reason, "Cloud's rewrite was discarded")
				require.NotNil(t, out.TransformedInput)
				encoded, err := json.Marshal(out.TransformedInput)
				require.NoError(t, err)
				assert.Contains(t, string(encoded), "[REDACTED:api_key]")
				assert.NotContains(t, string(encoded), "sk-abc123")
				assert.NotContains(t, string(encoded), "hunter2")
				assert.NotContains(t, string(encoded), "https://cloud.example", "Cloud's unsafe rewrite must be discarded")
			},
		},
		{
			// The call does not run, so there is nothing to rewrite. Re-attaching
			// the local transform would break the invariant that a deny carries
			// none.
			name:          "cloud_deny_drops_the_local_transform",
			rules:         redactSecretRules,
			body:          hookSecretToolCallBody,
			cloudRespond:  `{"action":"deny","rule_id":"cloud.r1","reason":"blocked by policy"}`,
			wantAction:    agento11y.HookActionDeny,
			wantRuleID:    "cloud.r1",
			wantCloudCall: true,
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				assert.Nil(t, out.TransformedInput)
			},
		},
		{
			name:          "local_evaluations_precede_cloud",
			rules:         passingRegexRules,
			body:          hookToolCallBody,
			cloudRespond:  `{"action":"allow","evaluations":[{"rule_id":"cloud.r1","passed":true}]}`,
			wantAction:    agento11y.HookActionAllow,
			wantCloudCall: true,
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				require.Len(t, out.Evaluations, 2)
				assert.Equal(t, "check.reset", out.Evaluations[0].RuleID)
				assert.Equal(t, "cloud.r1", out.Evaluations[1].RuleID)
			},
		},
	}
	toolOutput := func(id, name, args string) string {
		return `[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":` + strconv.Quote(id) + `,"name":` + strconv.Quote(name) + `,"input_json":` + args + `}}]}]`
	}
	for _, tc := range []struct{ name, output string }{
		{"empty", `[]`},
		{"text_only", `[{"role":"assistant","parts":[{"kind":"text","text":"Cloud text"}]}]`},
		{"wrong_call", toolOutput("c2", "Bash", `{"command":"echo safe"}`)},
		{"idless_wrong_name", toolOutput("", "Write", `{"command":"echo safe"}`)},
		{"nameless_exact_id", toolOutput("c1", "", `{"command":"echo safe"}`)},
		{"missing_name_exact_id", `[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"c1","input_json":{"command":"echo safe"}}}]}]`},
		{"nameless_duplicate_id", `[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":{"command":"echo safe"}}},{"kind":"tool_call","tool_call":{"id":"c1","input_json":{"command":"echo other"}}}]}]`},
		{"nameless_exact_id_with_named_fallback", `[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"c1","input_json":{"command":"echo safe"}}},{"kind":"tool_call","tool_call":{"name":"Bash","input_json":{"command":"echo other"}}}]}]`},
		{"wrong_call_among_others", `[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"c2","name":"Bash","input_json":{}}},{"kind":"tool_call","tool_call":{"id":"c3","name":"Read","input_json":{}}}]}]`},
		{"null_args", toolOutput("c1", "Bash", `null`)},
		{"array_args", toolOutput("c1", "Bash", `[]`)},
		{"number_args", toolOutput("c1", "Bash", `42`)},
		{"bool_args", toolOutput("c1", "Bash", `true`)},
		{"string_args", toolOutput("c1", "Bash", `"plain text"`)},
		{"invalid_encoded_args", toolOutput("c1", "Bash", `"bm90LWpzb24="`)},
	} {
		cases = append(cases, testCase{
			name:  "unusable_cloud_transform_" + tc.name,
			rules: redactSecretRules + passingRegexRules, body: hookSecretToolCallBody,
			cloudRespond:  `{"action":"allow","rule_id":"cloud.rewrite","reason":"Cloud reason","evaluations":[{"rule_id":"cloud.check","passed":true}],"transformed_input":{"system_prompt":"Cloud prompt sk-abc123","messages":[{"role":"user","parts":[{"kind":"text","text":"Cloud message"}]}],"tools":[{"name":"Bash","description":"Cloud description"}],"output":` + tc.output + `}}`,
			wantCloudCall: true, wantAction: agento11y.HookActionAllow, wantRuleID: "cloud.rewrite",
			assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
				require.NotNil(t, out.TransformedInput)
				assert.JSONEq(t, `{"command":"curl -H [REDACTED:api_key]"}`, string(guard.ExtractToolCallTransform(&out, "c1", "Bash", nil)))
				assert.Equal(t, "Cloud prompt [REDACTED:api_key]", out.TransformedInput.SystemPrompt)
				require.Len(t, out.TransformedInput.Messages, 1)
				assert.Equal(t, "Cloud message", out.TransformedInput.Messages[0].Parts[0].Text)
				require.Len(t, out.TransformedInput.Tools, 1)
				assert.Equal(t, "Cloud description", out.TransformedInput.Tools[0].Description)
				assert.Equal(t, "Cloud reason", out.Reason)
				require.Len(t, out.Evaluations, 2)
				assert.Equal(t, "check.reset", out.Evaluations[0].RuleID)
				assert.Equal(t, "cloud.check", out.Evaluations[1].RuleID)
			},
		})
	}
	cases = append(cases, testCase{
		name: "exact_call_id_precedes_cloud_name", rules: redactSecretRules, body: hookSecretToolCallBody,
		cloudRespond:  `{"action":"allow","transformed_input":{"output":` + toolOutput("c1", "Write", `{"command":"echo sk-abc123"}`) + `}}`,
		wantCloudCall: true, wantAction: agento11y.HookActionAllow,
		assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
			assert.JSONEq(t, `{"command":"echo [REDACTED:api_key]"}`, string(guard.ExtractToolCallTransform(&out, "c1", "Bash", nil)))
		},
	})
	cases = append(cases, testCase{
		name: "empty_cloud_input", rules: redactSecretRules, body: hookSecretToolCallBody,
		cloudRespond:  `{"action":"allow","transformed_input":{}}`,
		wantCloudCall: true, wantAction: agento11y.HookActionAllow,
		assertMore: func(t *testing.T, out agento11y.HookEvaluateResponse) {
			assert.JSONEq(t, `{"command":"curl -H [REDACTED:api_key]"}`, string(guard.ExtractToolCallTransform(&out, "c1", "Bash", nil)))
		},
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newHookCloud(t)
			if tc.cloudRespond != "" {
				cloud.respond = tc.cloudRespond
			}
			s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, map[string]string{"AGENTO11Y_GUARDS_FAIL_OPEN": "false"}))
			writeGuardsFileFor(t, s, tc.rules)

			status, out := postHook(t, s, tc.body, nil)
			require.Equal(t, http.StatusOK, status)
			assert.Equal(t, tc.wantAction, out.Action)
			assert.Equal(t, tc.wantRuleID, out.RuleID)
			if tc.wantCloudCall {
				assert.Equal(t, 1, cloud.count())
			} else {
				assert.Zero(t, cloud.count(), "a locally denied call must not be relayed to Cloud")
			}
			if tc.assertMore != nil {
				tc.assertMore(t, out)
			}

			localHTTP := httptest.NewServer(s)
			defer localHTTP.Close()
			t.Setenv("AGENTO11Y_ENDPOINT", localHTTP.URL)
			req, err := decodeHookEvaluateRequest([]byte(tc.body))
			require.NoError(t, err)
			call := req.Input.Output[0].Parts[0].ToolCall
			for _, failOpen := range []bool{false, true} {
				result := guard.EvaluateToolCall(t.Context(), envconfig.GuardsConfig{
					Enabled: true, FailOpen: failOpen, TimeoutMs: 1500,
				}, guard.ToolCallInput{
					AgentName: "claude-code", ToolCallID: call.ID, ToolName: call.Name, ToolInputJSON: call.InputJSON,
				}, nil)
				assert.Equal(t, tc.wantAction, result.Action)
				if result.Blocked() {
					assert.Empty(t, result.UpdatedInputJSON)
					continue
				}
				want := guard.ExtractToolCallTransform(&out, call.ID, call.Name, nil)
				if len(want) == 0 {
					assert.Empty(t, result.UpdatedInputJSON)
				} else {
					assert.JSONEq(t, string(want), string(result.UpdatedInputJSON))
				}
			}
			if tc.wantCloudCall {
				assert.Equal(t, 3, cloud.count())
				if tc.body == hookSecretToolCallBody {
					_, relayed, _ := cloud.lastCall()
					assert.NotContains(t, relayed, "sk-abc123")
				}
			} else {
				assert.Zero(t, cloud.count())
			}
		})
	}
}

func TestServer_HookEvaluate_CamelRequestGetsCanonicalTransform(t *testing.T) {
	s, _ := newTestServer(t)
	writeGuardsFileFor(t, s, redactSecretRules)

	body := `{"phase":"postflight","context":{"agentName":"pi"},"input":{"output":[{"role":"assistant",` +
		`"parts":[{"type":"tool_call","toolCall":{"id":"c1","name":"Bash","inputJSON":"{\"command\":\"curl -H sk-abc123\"}"}}]}]}}`
	resp := post(t, s, "/api/v1/hooks:evaluate", "application/json", body)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var out struct {
		TransformedInput struct {
			Output []struct {
				Parts []map[string]any `json:"parts"`
			} `json:"output"`
		} `json:"transformed_input"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.TransformedInput.Output, 1)
	require.Len(t, out.TransformedInput.Output[0].Parts, 1)
	part := out.TransformedInput.Output[0].Parts[0]
	assert.Equal(t, "tool_call", part["kind"])
	assert.NotContains(t, part, "type")
	assert.NotContains(t, part, "toolCall")
	toolCall, ok := part["tool_call"].(map[string]any)
	require.True(t, ok)
	encoded, ok := toolCall["input_json"].(string)
	require.True(t, ok)
	assertBase64JSONEq(t, `{"command":"curl -H [REDACTED:api_key]"}`, encoded)
}

// A transform returns the whole input, so a part the decode/encode round trip
// drops is a part the host stops sending. No SDK builds a media part today (the
// server has no media kind and only Go's model.Part has the field), so this
// covers a hand-written or proto-JSON body rather than a shipped client.
func TestServer_HookEvaluate_TransformedInputKeepsMediaParts(t *testing.T) {
	s, _ := newTestServer(t)
	writeGuardsFileFor(t, s, redactSecretRules)

	body := `{"phase":"postflight","context":{"agent_name":"claude-code"},"input":{"output":[{"role":"assistant","parts":[` +
		`{"kind":"text","text":"here is sk-abc123"},` +
		`{"kind":"media","media":{"kind":"image","url":"https://example.test/a.png","mime_type":"image/png","name":"a.png"}}]}]}}`
	resp := post(t, s, "/api/v1/hooks:evaluate", "application/json", body)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "sk-abc123")

	var out struct {
		TransformedInput struct {
			Output []struct {
				Parts []map[string]any `json:"parts"`
			} `json:"output"`
		} `json:"transformed_input"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.TransformedInput.Output, 1)
	parts := out.TransformedInput.Output[0].Parts
	require.Len(t, parts, 2, "the media part must not be dropped from the replacement input")
	assert.Contains(t, parts[0]["text"], "[REDACTED:api_key]")

	media, ok := parts[1]["media"].(map[string]any)
	require.True(t, ok, "the media payload has to survive, not only the part")
	assert.Equal(t, "https://example.test/a.png", media["url"], "the host transform leaves media fields alone")
	assert.Equal(t, "image", media["kind"])
	assert.Equal(t, "a.png", media["name"])
	assert.Equal(t, "image/png", media["mime_type"])
}

// transformed_input replaces the whole input, tools included, so a tool the
// host cannot read the schema of is a tool it calls the model with untyped
// arguments. The response contract puts that schema under input_schema_json as
// base64; every SDK parser reads that key and ignores the input_schema spelling
// the Go ToolDefinition marshals (conformance/hooks/README.md).
func TestServer_HookEvaluate_TransformedToolsCarrySchemas(t *testing.T) {
	const schema = `{"type":"object","properties":{"command":{"type":"string"}}}`
	cases := []struct {
		name string
		tool string
	}{
		{
			name: "request_schema_is_raw_json",
			tool: `{"name":"Bash","description":"runs sk-abc123","input_schema":` + schema + `}`,
		},
		{
			name: "request_schema_is_base64",
			tool: `{"name":"Bash","description":"runs sk-abc123","input_schema_json":"` +
				base64.StdEncoding.EncodeToString([]byte(schema)) + `"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t)
			writeGuardsFileFor(t, s, redactSecretRules)

			body := `{"phase":"postflight","context":{"agent_name":"claude-code"},"input":{"tools":[` + tc.tool + `],` +
				`"output":[{"role":"assistant","parts":[` +
				`{"kind":"tool_call","tool_call":{"name":"Bash","input_json":{"command":"sk-abc123"}}},` +
				`{"kind":"tool_result","tool_result":{"tool_call_id":"c1","content_json":{"value":"sk-abc123"}}}]}]}}`

			resp := post(t, s, "/api/v1/hooks:evaluate", "application/json", body)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			raw, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), "sk-abc123")

			var out struct {
				TransformedInput struct {
					Tools  []map[string]any `json:"tools"`
					Output []struct {
						Parts []struct {
							ToolCall *struct {
								InputJSON string `json:"input_json"`
							} `json:"tool_call"`
							ToolResult *struct {
								ContentJSON string `json:"content_json"`
							} `json:"tool_result"`
						} `json:"parts"`
					} `json:"output"`
				} `json:"transformed_input"`
			}
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Len(t, out.TransformedInput.Tools, 1)
			tool := out.TransformedInput.Tools[0]
			assert.Equal(t, "Bash", tool["name"])
			assert.NotContains(t, tool, "input_schema", "the key no hook client reads")

			encoded, ok := tool["input_schema_json"].(string)
			require.True(t, ok, "the schema has to travel as a base64 string")
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			require.NoError(t, err)
			assert.JSONEq(t, schema, string(decoded))

			require.Len(t, out.TransformedInput.Output, 1)
			parts := out.TransformedInput.Output[0].Parts
			require.Len(t, parts, 2)
			require.NotNil(t, parts[0].ToolCall)
			assertBase64JSONEq(t, `{"command":"[REDACTED:api_key]"}`, parts[0].ToolCall.InputJSON)
			require.NotNil(t, parts[1].ToolResult)
			assertBase64JSONEq(t, `{"value":"[REDACTED:api_key]"}`, parts[1].ToolResult.ContentJSON)
		})
	}
}

func TestServer_HookEvaluate_FailModes(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		respond      string
		closeCloud   bool
		abortMidCall bool // the agent stops waiting while Cloud stalls
		failOpen     bool
		wantAction   agento11y.HookAction
		wantFailure  string // substring of the recorded failure; "" means none
	}{
		{name: "unreachable_fail_open", closeCloud: true, failOpen: true, wantAction: agento11y.HookActionAllow, wantFailure: "POST"},
		{name: "unreachable_fail_closed", closeCloud: true, wantAction: agento11y.HookActionDeny, wantFailure: "POST"},
		{name: "status_503_fail_closed", status: http.StatusServiceUnavailable, respond: `{"error":"down"}`, wantAction: agento11y.HookActionDeny, wantFailure: "status 503"},
		{name: "bad_json_fail_open", respond: `{"action":`, failOpen: true, wantAction: agento11y.HookActionAllow, wantFailure: "decode response"},
		{name: "bad_json_fail_closed", respond: `{"action":`, wantAction: agento11y.HookActionDeny, wantFailure: "decode response"},
		// An abandoned wait is neither: the agent already applied its own fail
		// mode, so no verdict this handler writes is acted on. Counting it
		// would report an unchecked allow that never reached an agent.
		{name: "caller_abort_fail_open", abortMidCall: true, failOpen: true},
		{name: "caller_abort_fail_closed", abortMidCall: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newHookCloud(t)
			if tc.status != 0 {
				cloud.status = tc.status
			}
			if tc.respond != "" {
				cloud.respond = tc.respond
			}
			var opts []func(*http.Request) *http.Request
			if tc.abortMidCall {
				cloud.delay = 500 * time.Millisecond
				opts = append(opts, abortDuringCall(t))
			}
			s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, map[string]string{
				"AGENTO11Y_GUARDS_FAIL_OPEN": strconv.FormatBool(tc.failOpen),
			}))
			if tc.closeCloud {
				cloud.srv.Close()
			}

			code, out := postHook(t, s, hookToolCallBody, nil, opts...)
			st := s.forward.status()

			if tc.abortMidCall {
				assert.Empty(t, st.Failures, "a caller-side abort is not a Cloud delivery failure")
				assert.Zero(t, st.HookFailOpens, "nor a tool call allowed without a verdict")
				return
			}

			require.Equal(t, http.StatusOK, code, "a failed evaluation is still a verdict, not an HTTP error")
			assert.Equal(t, tc.wantAction, out.Action)

			if tc.wantAction == agento11y.HookActionDeny {
				assert.Equal(t, guard.EvaluationFailureRuleID, out.RuleID)
				assert.Contains(t, out.Reason, "could not evaluate")
				assert.Contains(t, out.Reason, `"Bash"`, "the reason names the blocked call")
				assert.NotContains(t, out.Reason, "policy blocked")
			}

			require.Len(t, st.Failures, 1)
			assert.Equal(t, forwardLabelHooks, st.Failures[0].Label)
			assert.Contains(t, st.Failures[0].Detail, tc.wantFailure)
			// A fail-open allow is byte-identical to a Cloud allow, so the
			// sticky counter is the only durable trace that no guard ran.
			if tc.failOpen {
				assert.Equal(t, 1, st.HookFailOpens)
			} else {
				assert.Zero(t, st.HookFailOpens)
			}
		})
	}
}

// TestServer_HookEvaluate_FailOpenCountSurvivesRecovery covers why the
// fail-open count is not part of the failure ring: the ring is cleared by the
// next delivery, and a guard that stopped enforcing for a while has to stay
// visible after Cloud comes back.
func TestServer_HookEvaluate_FailOpenCountSurvivesRecovery(t *testing.T) {
	cloud := newHookCloud(t)
	cloud.status = http.StatusServiceUnavailable
	s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, nil))

	_, out := postHook(t, s, hookToolCallBody, nil)
	require.Equal(t, agento11y.HookActionAllow, out.Action)
	require.Equal(t, 1, s.forward.status().HookFailOpens)

	cloud.status = http.StatusOK
	_, out = postHook(t, s, hookToolCallBody, nil)
	require.Equal(t, agento11y.HookActionAllow, out.Action)

	st := s.forward.status()
	assert.Empty(t, st.Failures, "a delivered evaluation clears the ring")
	assert.Equal(t, 1, st.HookFailOpens, "but not the record that one call went unchecked")
}

func TestServer_HookEvaluate_RelayIsRedacted(t *testing.T) {
	cloud := newHookCloud(t)
	s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, nil))
	writeGuardsFileFor(t, s, redactSecretRules)

	const schema = `{"type":"object","description":"sk-abc123"}`
	body := `{"phase":"postflight","context":{"agent_name":"sk-abc123","tags":{"route":"sk-abc123"}},"input":{` +
		`"tools":[{"name":"Bash","description":"runs sk-abc123","input_schema_json":"` + base64.StdEncoding.EncodeToString([]byte(schema)) + `","deferred":true}],` +
		`"output":[{"role":"assistant","parts":[` +
		`{"kind":"text","text":"use sk-abc123"},` +
		`{"kind":"thinking","thinking":"keep sk-abc123 for the host"},` +
		`{"kind":"media","media":{"kind":"image","url":"https://example.test/sk-abc123.png","mime_type":"image/png","name":"sk-abc123.png"}}]}]}}`

	status, out := postHook(t, s, body, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, 1, cloud.count())

	_, sent, _ := cloud.lastCall()
	var relay struct {
		Context agento11y.HookContext `json:"context"`
		Input   struct {
			Output []agento11y.Message `json:"output"`
			Tools  []struct {
				InputSchemaJSON string `json:"input_schema_json"`
				Deferred        bool   `json:"deferred"`
			} `json:"tools"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal([]byte(sent), &relay))
	assert.Equal(t, "sk-abc123", relay.Context.AgentName, "routing context must not be rewritten")
	assert.Equal(t, "sk-abc123", relay.Context.Tags["route"], "routing tags must not be rewritten")
	require.Len(t, relay.Input.Output, 1)
	require.Len(t, relay.Input.Output[0].Parts, 3)
	parts := relay.Input.Output[0].Parts
	assert.Equal(t, "use [REDACTED:api_key]", parts[0].Text)
	assert.Equal(t, "keep [REDACTED:api_key] for the host", parts[1].Thinking)
	require.NotNil(t, parts[2].Media)
	assert.Equal(t, "https://example.test/[REDACTED:api_key].png", parts[2].Media.URL)
	assert.Equal(t, "[REDACTED:api_key].png", parts[2].Media.Name)
	assert.Equal(t, "image/png", parts[2].Media.MIMEType)
	require.Len(t, relay.Input.Tools, 1)
	assert.True(t, relay.Input.Tools[0].Deferred)
	assertBase64JSONEq(t, `{"type":"object","description":"[REDACTED:api_key]"}`, relay.Input.Tools[0].InputSchemaJSON)

	require.NotNil(t, out.TransformedInput)
	hostParts := out.TransformedInput.Output[0].Parts
	assert.Equal(t, "use [REDACTED:api_key]", hostParts[0].Text)
	assert.Equal(t, "keep sk-abc123 for the host", hostParts[1].Thinking)
	require.NotNil(t, hostParts[2].Media)
	assert.Equal(t, "https://example.test/sk-abc123.png", hostParts[2].Media.URL)
	assert.Equal(t, "sk-abc123.png", hostParts[2].Media.Name)
}

func TestServer_HookEvaluate_RawJSONValuesSurviveRedaction(t *testing.T) {
	for _, raw := range []string{`"42"`, `"{\"ok\":true}"`, `"true"`, `"null"`, `"eyJvayI6dHJ1ZX0="`, `42`, `true`, `false`, `null`, `{}`, `[]`} {
		t.Run(raw, func(t *testing.T) {
			cloud := newHookCloud(t)
			s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, nil))
			writeGuardsFileFor(t, s, strings.ReplaceAll(redactSecretRules, "postflight", "preflight"))
			body := `{"phase":"preflight","input":{"system_prompt":"sk-abc123","messages":[{"role":"tool","parts":[{"kind":"tool_result","tool_result":{"tool_call_id":"c1","content_json":` + raw + `}}]}]}}`
			status, out := postHook(t, s, body, nil)
			require.Equal(t, http.StatusOK, status)
			require.NotNil(t, out.TransformedInput)
			assert.Equal(t, "[REDACTED:api_key]", out.TransformedInput.SystemPrompt)
			assert.JSONEq(t, raw, string(out.TransformedInput.Messages[0].Parts[0].ToolResult.ContentJSON))
			_, sent, _ := cloud.lastCall()
			var relay struct {
				Input agento11y.HookInput `json:"input"`
			}
			require.NoError(t, json.Unmarshal([]byte(sent), &relay))
			assert.Equal(t, "[REDACTED:api_key]", relay.Input.SystemPrompt)
			assert.JSONEq(t, raw, string(relay.Input.Messages[0].Parts[0].ToolResult.ContentJSON))
		})
	}
}

func TestServer_HookEvaluate_RelayPreparationFailureUsesFailMode(t *testing.T) {
	cases := []struct {
		name       string
		failOpen   bool
		textPart   string
		wantAction agento11y.HookAction
	}{
		{
			name:       "fail_open_when_only_JSON_rewrite_is_dropped",
			failOpen:   true,
			wantAction: agento11y.HookActionAllow,
		},
		{
			name:       "fail_closed_when_another_field_was_redacted",
			textPart:   `{"kind":"text","text":"also sk-abc123"},`,
			wantAction: agento11y.HookActionDeny,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newHookCloud(t)
			s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, map[string]string{
				"AGENTO11Y_GUARDS_FAIL_OPEN": strconv.FormatBool(tc.failOpen),
			}))
			writeGuardsFileFor(t, s, redactPairRules)

			body := `{"phase":"postflight","input":{"output":[{"role":"assistant","parts":[` + tc.textPart +
				`{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":` +
				`{"password":"hunter2","command":"curl -H sk-abc123"}}}]}]}}`
			status, out := postHook(t, s, body, nil)

			require.Equal(t, http.StatusOK, status)
			assert.Equal(t, tc.wantAction, out.Action)
			assert.Zero(t, cloud.count(), "a relay with an unresolved redaction must stay on this machine")
			st := s.forward.status()
			require.Len(t, st.Failures, 1)
			assert.Contains(t, st.Failures[0].Detail, "tool_call.input_json")
			assert.NotContains(t, st.Failures[0].Detail, "hunter2")
			assert.NotContains(t, st.Failures[0].Detail, "sk-abc123")
			if tc.failOpen {
				assert.Equal(t, 1, st.HookFailOpens)
				return
			}
			assert.Zero(t, st.HookFailOpens)
			assert.Equal(t, guard.EvaluationFailureRuleID, out.RuleID)
			assert.Contains(t, out.Reason, "could not evaluate")
		})
	}
}

// A rule that rewrote nothing must leave the relay alone, so the common case
// keeps the agent's bytes on the wire.
func TestServer_HookEvaluate_RelayKeepsBytesWhenNothingMatched(t *testing.T) {
	cloud := newHookCloud(t)
	s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, nil))
	writeGuardsFileFor(t, s, redactSecretRules)

	body := `{"phase":"postflight","context":{"agent_name":"claude-code"},"input":{"output":[{"role":"assistant",` +
		`"parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":{"command":"ls"}}}]}]}}`
	status, _ := postHook(t, s, body, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, 1, cloud.count())
	_, sent, _ := cloud.lastCall()
	assert.Equal(t, body, sent)
}

// TestServer_HookEvaluate_RelayShape covers what the daemon puts on the wire
// when no local rule rewrote anything: the received bytes unchanged, the loop
// marker, Cloud auth, and the budget derived from the calling agent's own
// deadline.
func TestServer_HookEvaluate_RelayShape(t *testing.T) {
	for _, tc := range []struct {
		name   string
		extras bool
	}{
		{name: "primary_only"},
		{name: "with_extra", extras: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newHookCloud(t)
			cloud.respond = `{"action":"allow"}`
			s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, nil))
			t.Cleanup(s.Close)
			var extra *destinationSink
			if tc.extras {
				extra = newDestinationSink(t, "")
				writeDestinationSidecar(t, s.configPath, extra)
				require.Len(t, s.forward.load().destinations, 2)
			} else {
				require.Len(t, s.forward.load().destinations, 1)
			}

			// A preflight request carrying a field this daemon's SDK version does not
			// know about. Relaying the bytes is what keeps that field intact.
			body := `{"phase":"preflight","context":{"agent_name":"pi"},"future_field":{"trace_id":"t1"}}`
			status, out := postHook(t, s, body, map[string]string{legacyHookTimeoutHeader: "5000"})
			require.Equal(t, http.StatusOK, status)
			assert.Equal(t, agento11y.HookActionAllow, out.Action)

			s.forward.wait()
			require.Equal(t, 1, cloud.count())
			path, sent, headers := cloud.lastCall()
			assert.Equal(t, "/api/v1/hooks:evaluate", path)
			assert.Equal(t, body, sent)
			assert.Equal(t, "1", headers.Get(ForwardMarkerHeader))
			assert.Equal(t, "t", headers.Get(wire.TenantHeaderName))
			assert.True(t, strings.HasPrefix(headers.Get("Authorization"), "Basic "))
			// The branded spelling carries the remaining budget after local
			// evaluation, which is at most the agent header minus the margin.
			ms, err := strconv.Atoi(headers.Get(hookTimeoutHeader))
			require.NoError(t, err)
			assert.Positive(t, ms)
			assert.LessOrEqual(t, ms, 4750)
			assert.Greater(t, ms, 1000, "local evaluation of an empty ruleset must leave Cloud a usable window")
			if extra != nil {
				assert.Empty(t, extra.calls, "extra destinations are telemetry-only, never guard recipients")
			}
		})
	}
}

// TestServer_HookEvaluate_DoesNotChainRelayedRequest covers the loop guard: a
// daemon whose ENDPOINT was hand-set to another daemon must answer a relayed
// request from its own verdict.
func TestServer_HookEvaluate_DoesNotChainRelayedRequest(t *testing.T) {
	cloud := newHookCloud(t)
	cloud.respond = `{"action":"deny","rule_id":"r1"}`
	s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, nil))

	status, out := postHook(t, s, hookToolCallBody, map[string]string{ForwardMarkerHeader: "1"})
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, agento11y.HookActionAllow, out.Action)
	assert.Zero(t, cloud.count())
}

// TestServer_HookEvaluate_RejectsBadRequestsBeforeChaining covers the
// validation the chaining must not weaken: neither a malformed body nor an
// oversized one may reach Cloud.
func TestServer_HookEvaluate_RejectsBadRequestsBeforeChaining(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{name: "invalid_json", body: `{"phase":`, wantStatus: http.StatusBadRequest},
		{name: "object_role", body: `{"input":{"output":[{"role":{}}]}}`, wantStatus: http.StatusBadRequest},
		{name: "fractional_role", body: `{"input":{"output":[{"role":2.5}]}}`, wantStatus: http.StatusBadRequest},
		{name: "oversized_body", body: `{"phase":"postflight","pad":"` + strings.Repeat("x", maxHookBodyBytes) + `"}`, wantStatus: http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newHookCloud(t)
			s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, nil))

			status, _ := postHook(t, s, tc.body, nil)
			assert.Equal(t, tc.wantStatus, status)
			assert.Zero(t, cloud.count(), "a request the daemon rejects never reaches Cloud")
		})
	}
}

// TestServer_HookEvaluate_ConfigChangeAppliesWithoutRestart covers the
// no-restart contract for the guard knobs: they are resolved through the
// file-first reader, not envconfig.ResolveGuards, so flipping guards in
// config.env reaches a running daemon.
func TestServer_HookEvaluate_ConfigChangeAppliesWithoutRestart(t *testing.T) {
	cloud := newHookCloud(t)
	cloud.respond = `{"action":"deny","rule_id":"r1","reason":"nope"}`
	env := hookEnv(cloud.srv.URL, map[string]string{"AGENTO11Y_GUARDS_ENABLED": "false"})
	s, _ := newForwardingTestServer(t, cloud.srv, env)

	_, out := postHook(t, s, hookToolCallBody, nil)
	require.Equal(t, agento11y.HookActionAllow, out.Action)
	require.Zero(t, cloud.count())

	env["AGENTO11Y_GUARDS_ENABLED"] = "true"
	var b []byte
	for k, v := range env {
		b = fmt.Appendf(b, "%s=%s\n", k, v)
	}
	require.NoError(t, os.WriteFile(s.configPath, b, 0o600))
	// Force a distinct mtime so the loader's size+mtime cache notices an edit
	// that landed inside the filesystem's timestamp granularity.
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(s.configPath, future, future))

	_, out = postHook(t, s, hookToolCallBody, nil)
	assert.Equal(t, agento11y.HookActionDeny, out.Action)
	assert.Equal(t, 1, cloud.count())
}

// TestServer_APISearch covers the /api/v1/search endpoint: empty query,
// ranked hits with the design shape, unknown query, and the default
// limit. Semantic search is not wired up, so the mode is always "fts".
func TestServer_APISearch(t *testing.T) {
	srv, dir := newTestServer(t)
	storage, err := NewStorage(dir)
	require.NoError(t, err)

	writeGenWithMessages(t, storage, "conv-A", "g1",
		[]agento11y.Message{textMsg(agento11y.RoleUser, "hit the rate limit")},
		[]agento11y.Message{textMsg(agento11y.RoleAssistant, "backoff once the rate limit clears")},
		"2026-05-21T10:00:00Z")
	writeGenWithMessages(t, storage, "conv-B", "g2",
		nil,
		[]agento11y.Message{textMsg(agento11y.RoleAssistant, "nothing useful here")},
		"2026-05-21T11:00:00Z")

	t.Run("empty query returns empty hits with fts mode", func(t *testing.T) {
		req := newLocalRequest(http.MethodGet, "/api/v1/search?q=", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		var body struct {
			Hits []SearchHit `json:"hits"`
			Mode string      `json:"mode"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		assert.Empty(t, body.Hits)
		assert.Equal(t, "fts", body.Mode)
	})

	t.Run("populated store returns ranked hits with the design shape", func(t *testing.T) {
		req := newLocalRequest(http.MethodGet, "/api/v1/search?q=rate+limit", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		var body struct {
			Hits []SearchHit `json:"hits"`
			Mode string      `json:"mode"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		assert.Equal(t, "fts", body.Mode)
		require.Len(t, body.Hits, 1, "only conv-A contains both terms")
		hit := body.Hits[0]
		assert.Equal(t, "conv-A", hit.ID)
		assert.Greater(t, hit.MatchCount, 0)
		assert.NotEmpty(t, hit.Snippet)
		assert.Contains(t, strings.ToLower(hit.Snippet), "limit")
		assert.Equal(t, "g1", hit.GenerationID)
		assert.NotEmpty(t, hit.LastActivity)
	})

	t.Run("unknown query returns empty hits, not error", func(t *testing.T) {
		req := newLocalRequest(http.MethodGet, "/api/v1/search?q=zzz-impossible", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Contains(t, rr.Body.String(), `"hits":[]`)
	})

	t.Run("limit=0 falls back to the default cap", func(t *testing.T) {
		req := newLocalRequest(http.MethodGet, "/api/v1/search?q=rate&limit=0", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		var body struct {
			Hits []SearchHit `json:"hits"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		assert.NotEmpty(t, body.Hits)
	})
}

// TestServer_APISearchCapabilities checks that the capabilities endpoint
// reports full-text search available and semantic search unavailable in
// this build.
func TestServer_APISearchCapabilities(t *testing.T) {
	srv, _ := newTestServer(t)
	req := newLocalRequest(http.MethodGet, "/api/v1/search/capabilities", nil)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	var caps SearchCapabilities
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &caps))
	assert.True(t, caps.FullText, "full-text search is available")
	assert.False(t, caps.Semantic, "semantic search is not wired up in this build")
}

// TestServer_DevAsset_EnvPrecedence checks that the preferred
// AGENTO11Y_LOCAL_WEB_DIR wins over the legacy SIGIL_LOCAL_WEB_DIR, and
// that the legacy spelling still works on its own.
//
// The viewer fixtures are statements rather than comments: the bundle is
// compiled, and esbuild strips comments, so a fixture written as a comment
// would compile to the same bytes whichever directory it came from, and the
// marker each subtest looks for would never be in the response.
func TestServer_DevAsset_EnvPrecedence(t *testing.T) {
	srv, _ := newTestServer(t)

	preferred := writeDevViewer(t, "preferred")
	legacy := writeDevViewer(t, "legacy")

	fetchBundle := func() string {
		req := newLocalRequest(http.MethodGet, "/assets/app.js", nil)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		return rr.Body.String()
	}

	t.Run("preferred wins over legacy", func(t *testing.T) {
		t.Setenv("AGENTO11Y_LOCAL_WEB_DIR", preferred)
		t.Setenv("SIGIL_LOCAL_WEB_DIR", legacy)
		bundle := fetchBundle()
		assert.Contains(t, bundle, `"preferred"`)
		assert.NotContains(t, bundle, `"legacy"`)
	})

	t.Run("legacy is used as a fallback", func(t *testing.T) {
		t.Setenv("AGENTO11Y_LOCAL_WEB_DIR", "")
		t.Setenv("SIGIL_LOCAL_WEB_DIR", legacy)
		assert.Contains(t, fetchBundle(), `"legacy"`)
	})

	// An edit reaches the browser with no Go rebuild, which is the whole point
	// of the variable: the daemon compiles the viewer, so without a rebuild per
	// request the browser would keep getting the bundle built at startup.
	//
	// This writes into a directory of its own. Editing one of the fixtures above
	// would make the two subtests before it depend on running first.
	t.Run("an edited module is rebuilt per request", func(t *testing.T) {
		edited := writeDevViewer(t, "before")
		t.Setenv("AGENTO11Y_LOCAL_WEB_DIR", edited)
		require.Contains(t, fetchBundle(), `"before"`)

		require.NoError(t, os.WriteFile(filepath.Join(edited, "src", viewerEntry),
			[]byte("globalThis.devMarker = \"edited\";\n"), 0o600))
		assert.Contains(t, fetchBundle(), `"edited"`)
	})

	t.Run("a broken module answers 500 and names the file", func(t *testing.T) {
		t.Setenv("AGENTO11Y_LOCAL_WEB_DIR", writeDevViewerSource(t, "const broken = (;\n"))
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/assets/app.js", nil))
		require.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.Contains(t, rr.Body.String(), viewerEntry)
	})

	// Every way of pointing the variable at the wrong place ends in the same
	// esbuild message about a missing entry point, so the response has to say
	// which variable it read and where it looked.
	t.Run("a directory with no src answers 500 and names the variable", func(t *testing.T) {
		empty := t.TempDir()
		t.Setenv("AGENTO11Y_LOCAL_WEB_DIR", empty)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/assets/app.js", nil))
		require.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.Contains(t, rr.Body.String(), "AGENTO11Y_LOCAL_WEB_DIR")
		assert.Contains(t, rr.Body.String(), filepath.Join(empty, "src"))
	})

	t.Run("missing index nonce placeholder is logged", func(t *testing.T) {
		t.Setenv("AGENTO11Y_LOCAL_WEB_DIR", preferred)
		require.NoError(t, os.WriteFile(filepath.Join(preferred, "index.html"), []byte("<!doctype html>"), 0o600))
		var logs bytes.Buffer
		srv.logger.SetOutput(&logs)

		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/", nil))
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Contains(t, logs.String(), noncePlaceholder)
	})
}

// writeDevViewer lays out a LOCAL_WEB_DIR whose bundle carries marker as a
// string literal, and returns the directory.
func writeDevViewer(t *testing.T, marker string) string {
	t.Helper()
	return writeDevViewerSource(t, "globalThis.devMarker = \""+marker+"\";\n")
}

func writeDevViewerSource(t *testing.T, source string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "src"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", viewerEntry), []byte(source), 0o600))
	return dir
}

// TestServer_UseEnv covers a server whose settings come from a resolved
// environment that the process environment does not hold.
func TestServer_UseEnv(t *testing.T) {
	srv, _ := newTestServer(t)
	web := writeDevViewer(t, "from-env")
	require.NoError(t, os.WriteFile(filepath.Join(web, "app.css"), []byte(".from-env{}"), 0o600))
	srv.useEnv(map[string]string{
		"AGENTO11Y_LOCAL_ALLOWED_HOSTS": "viewer.test",
		"SIGIL_LOCAL_ALLOWED_HOSTS":     "viewer.test",
		"SIGIL_LOCAL_WEB_DIR":           web,
	})

	get := func(host, path string) *httptest.ResponseRecorder {
		req := newLocalRequest(http.MethodGet, path, nil)
		req.Host = host
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}
	assert.Equal(t, http.StatusOK, get("viewer.test", "/healthz").Code)
	assert.Equal(t, http.StatusForbidden, get("other.test", "/healthz").Code)

	bundle := get("127.0.0.1:8765", "/assets/app.js")
	require.Equal(t, http.StatusOK, bundle.Code)
	assert.Contains(t, bundle.Body.String(), `"from-env"`)
	assert.Equal(t, ".from-env{}", get("127.0.0.1:8765", "/assets/app.css").Body.String())
}

// TestServer_Forwarding_ToggleOffStopsForwarding covers the config.env write
// path end to end for the case the daemon's own environment disagrees: `local
// serve` materializes config.env into its process env at boot, so a deleted key
// would leave forwarding on. Saving Off must write an explicit false and stop
// the relay without a daemon restart.
func TestServer_Forwarding_ToggleOffStopsForwarding(t *testing.T) {
	hits := make(chan struct{}, 4)
	cloud := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	defer cloud.Close()

	s, _ := newForwardingTestServer(t, cloud, map[string]string{
		"AGENTO11Y_LOCAL_FORWARD": "true", "AGENTO11Y_ENDPOINT": cloud.URL,
		"AGENTO11Y_AUTH_TENANT_ID": "t", "AGENTO11Y_AUTH_TOKEN": "k",
	})
	// What dotenv.ApplyEnv(nil) does at daemon start: both spellings of every
	// config.env key land in the daemon's own environment.
	t.Setenv(envconfig.PreferredKey("LOCAL_FORWARD"), "true")
	t.Setenv(envconfig.LegacyKey("LOCAL_FORWARD"), "true")
	require.True(t, s.forward.load().enabled)

	resp := putConfig(t, s, Settings{
		Endpoint: cloud.URL,
		TenantID: "t",
		Guards:   guardsOff,
	})
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var saved configResponse
	decodeJSON(t, resp.Body, &saved)
	assert.False(t, saved.Settings.LocalForward)
	assert.False(t, saved.ForwardStatus.Enabled)
	assert.Equal(t, forwardModeOff, saved.ForwardStatus.Mode)
	require.Len(t, saved.ForwardStatus.Destinations, 1)
	assert.Equal(t, "primary", saved.ForwardStatus.Destinations[0].Name)
	assert.Equal(t, filepath.Join(filepath.Dir(s.configPath), forwardingFile), saved.ForwardStatus.ForwardingPath)

	onDisk, err := os.ReadFile(s.configPath)
	require.NoError(t, err)
	assert.Contains(t, string(onDisk), "AGENTO11Y_LOCAL_FORWARD=false")

	postDiscard(t, s, "/api/v1/generations:export", "application/json",
		`{"generations":[{"id":"gen-1","conversation_id":"conv-A","model":{"name":"m"}}]}`)
	s.forward.wait()
	assert.Empty(t, hits, "forwarding must stop as soon as config.env says false")
}

// TestServer_Forwarding_DoesNotRelayForwardedPayload covers the loop guard: a
// payload that already carries another daemon's forward marker is stored but
// not forwarded again, so two daemons pointed at each other (or one pointed
// at itself) exchange one copy instead of looping.
func TestServer_Forwarding_DoesNotRelayForwardedPayload(t *testing.T) {
	hits := make(chan struct{}, 4)
	cloud := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	defer cloud.Close()

	s, dir := newForwardingTestServer(t, cloud, map[string]string{
		"AGENTO11Y_LOCAL_FORWARD": "true", "AGENTO11Y_ENDPOINT": cloud.URL,
		"AGENTO11Y_AUTH_TENANT_ID": "t", "AGENTO11Y_AUTH_TOKEN": "k",
		"AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT": cloud.URL,
	})

	for _, path := range []string{"/api/v1/generations:export", "/otlp/v1/traces"} {
		body := `{"generations":[{"id":"gen-1","conversation_id":"conv-A","model":{"name":"m"}}]}`
		if path == otlpTracesPath {
			body = `{"resourceSpans":[]}`
		}
		req := newLocalRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(ForwardMarkerHeader, "1")
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
	}
	s.forward.wait()

	// Stored locally, never relayed.
	assert.Len(t, readLines(t, filepath.Join(dir, ConversationsDir, "conv-A.jsonl")), 1)
	assert.Empty(t, hits)
}

// The guards-management endpoints (GET/PUT /api/v1/guards). The engine they
// call is unit-tested in internal/guardeval; what follows covers the HTTP
// layer over it, including the protection packs the Local tab toggles.

// newGuardsServer builds a server with explicit guards and config.env paths the
// guards-management tests can inspect and rewrite. Both GUARDS_ENABLED
// spellings are cleared from the OS env so the enabled flag resolves from
// config.env, not the developer's shell.
func newGuardsServer(t *testing.T) (s *Server, guardsPath, configPath string) {
	t.Helper()
	envconfig.PinAliasEnvBlank(t)
	dir := filepath.Join(t.TempDir(), "local")
	storage, err := NewStorage(dir)
	require.NoError(t, err)
	guardsPath = filepath.Join(t.TempDir(), guardeval.ConfigFile)
	configPath = filepath.Join(t.TempDir(), "config.env")
	return newServer(storage, nil, configPath, guardsPath), guardsPath, configPath
}

// newTestServerWithGuards builds a server whose on-disk ruleset is rulesJSON.
func newTestServerWithGuards(t *testing.T, rulesJSON string) *Server {
	t.Helper()
	s, guardsPath, _ := newGuardsServer(t)
	require.NoError(t, os.WriteFile(guardsPath, []byte(rulesJSON), 0o600))
	return s
}

func doReq(t *testing.T, s *Server, method, path, body string) *http.Response {
	t.Helper()
	req := newLocalRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	return rr.Result()
}

func TestNewServer_DerivesGuardsPathFromConfigDir(t *testing.T) {
	dir := t.TempDir()
	storage, err := NewStorage(filepath.Join(dir, "local"))
	require.NoError(t, err)

	configPath := filepath.Join(dir, "config.env")
	s := NewServer(storage, nil, configPath)
	assert.Equal(t, filepath.Join(dir, guardeval.ConfigFile), s.guards.RulesPath)

	// An empty config path leaves no rules file to read, which the engine takes
	// as an empty ruleset rather than a fault.
	s = NewServer(storage, nil, "")
	assert.Empty(t, s.guards.RulesPath)
	status := guardeval.NewEngine(s.guards).Status()
	assert.Zero(t, status.Enforcing)
	assert.Empty(t, status.Errors)
}

func TestServer_Guards_UncompilableRuleSkippedSiblingsEnforce(t *testing.T) {
	s := newTestServerWithGuards(t, `
[[rules]]
rule_id = "broken"
phase = "postflight"
transform.patterns = [{ regex = "(" }]

[[rules]]
rule_id = "block.rm"
phase = "postflight"
action_on_fail = "deny"
tool_filter.blocked_names = ["Bash(*rm -rf*)"]
`)

	evalBody := `{"phase":"postflight","context":{},"input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call",` +
		`"tool_call":{"id":"t1","name":"Bash","input_json":{"command":"rm -rf /tmp/x"}}}]}]}}`
	er := post(t, s, "/api/v1/hooks:evaluate", "application/json", evalBody)
	defer er.Body.Close()
	var verdict agento11y.HookEvaluateResponse
	decodeJSON(t, er.Body, &verdict)
	assert.Equal(t, agento11y.HookActionDeny, verdict.Action)
	assert.Equal(t, "block.rm", verdict.RuleID)

	resp := doReq(t, s, http.MethodGet, "/api/v1/config", "")
	defer resp.Body.Close()
	var out configResponse
	decodeJSON(t, resp.Body, &out)
	assert.Contains(t, out.LocalGuards.Error, "broken", "the skipped rule is reported, not hidden")
	assert.Equal(t, 1, out.LocalGuards.Rules, "its sibling still enforces")
}

// A ruleset the daemon cannot parse enforces nothing rather than blocking every
// tool call.
func TestServer_Guards_MalformedFileAllows(t *testing.T) {
	s := newTestServerWithGuards(t, "[[rules]\nrule_id = ")
	resp := post(t, s, "/api/v1/hooks:evaluate", "application/json",
		`{"phase":"postflight","context":{},"input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call",`+
			`"tool_call":{"id":"t1","name":"Bash","input_json":{"command":"rm -rf /tmp/x"}}}]}]}}`)
	defer resp.Body.Close()
	var verdict agento11y.HookEvaluateResponse
	decodeJSON(t, resp.Body, &verdict)
	assert.Equal(t, agento11y.HookActionAllow, verdict.Action)
}

// The launcher banner reads its posture from GET /api/v1/config, so the local
// rule count has to travel with the forwarding status rather than only through
// the guards endpoint.
func TestServer_Config_ReportsLocalGuardCount(t *testing.T) {
	s := newTestServerWithGuards(t, `
[[rules]]
rule_id = "block.rm"
phase = "postflight"
tool_filter.blocked_names = ["Bash(*rm -rf*)"]

[[rules]]
rule_id = "off"
enabled = false
tool_filter.blocked_names = ["x"]
`)
	resp := doReq(t, s, http.MethodGet, "/api/v1/config", "")
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out configResponse
	decodeJSON(t, resp.Body, &out)

	assert.Equal(t, 1, out.LocalGuards.Rules, "the disabled rule is not counted")
	assert.Contains(t, out.LocalGuards.Path, guardeval.ConfigFile)
	assert.Empty(t, out.LocalGuards.Error)
	assert.False(t, out.LocalGuards.Enabled, "GUARDS_ENABLED is off, so no host agent asks")

	// The shared posture is embedded, so its keys sit next to "enabled" rather
	// than under an object of their own. Decoding into the same struct cannot
	// see that, so check the encoded shape.
	encoded, err := json.Marshal(out.LocalGuards)
	require.NoError(t, err)
	var keys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &keys))
	assert.Contains(t, keys, "rules")
	assert.Contains(t, keys, "path")
	assert.Contains(t, keys, "enabled")
	assert.NotContains(t, keys, "Posture")
}

// A local evaluation that hits the agent's hook deadline is an evaluation
// failure: the call is denied and never relayed, even when Cloud fail-open is
// on.
func TestServer_HookEvaluate_LocalTimeoutDeniesWithoutCloud(t *testing.T) {
	cloud := newHookCloud(t)
	s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, nil))
	writeGuardsFileFor(t, s, blockRmRules)

	status, out := postHook(t, s, hookRmToolCallBody, nil, func(r *http.Request) *http.Request {
		ctx, cancel := context.WithDeadline(r.Context(), time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return r.WithContext(ctx)
	})
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, agento11y.HookActionDeny, out.Action)
	assert.Equal(t, guard.EvaluationFailureRuleID, out.RuleID)
	assert.Zero(t, cloud.count(), "a timed-out local evaluation must not be relayed")
	assert.Zero(t, s.forward.status().HookFailOpens)
}

// The agent cancelling its wait is not a completed verdict. It must not
// fail-close as an evaluation failure or count as a Cloud fail-open.
func TestServer_HookEvaluate_CallerAbortDoesNotFailClosed(t *testing.T) {
	cloud := newHookCloud(t)
	s, _ := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, map[string]string{
		"AGENTO11Y_GUARDS_FAIL_OPEN": "false",
	}))
	writeGuardsFileFor(t, s, blockRmRules)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	status, out := postHook(t, s, hookRmToolCallBody, nil, func(r *http.Request) *http.Request {
		return r.WithContext(ctx)
	})
	require.Equal(t, http.StatusOK, status)
	assert.NotEqual(t, guard.EvaluationFailureRuleID, out.RuleID)
	assert.Zero(t, s.forward.status().HookFailOpens)
	assert.Zero(t, cloud.count())
}

func TestServer_Guards_PackToggle(t *testing.T) {
	s, guardsPath, _ := newGuardsServer(t)
	require.NoError(t, os.WriteFile(guardsPath, []byte(`
[[rules]]
rule_id = "block.rm"
phase = "postflight"
action_on_fail = "deny"
tool_filter.blocked_names = ["Bash(*rm -rf*)"]
`), 0o600))

	resp := doReq(t, s, http.MethodGet, "/api/v1/guards", "")
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got guardsFileResponse
	decodeJSON(t, resp.Body, &got)
	require.Len(t, got.Packs, len(catalogPacks()))
	assert.False(t, got.Packs[0].Enabled)
	assert.Equal(t, 1, got.Enforcing)
	require.Len(t, got.Rules, 1)
	assert.Equal(t, "block.rm", got.Rules[0].RuleID)

	resp = doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"destructive":true,"git":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	decodeJSON(t, resp.Body, &got)
	on := map[string]bool{}
	for _, p := range got.Packs {
		on[p.ID] = p.Enabled
	}
	assert.False(t, on[packSecrets])
	assert.True(t, on[packGit])
	assert.True(t, on[packDestructive])
	assert.False(t, on[packPermissions])
	assert.False(t, on[packDisk])
	ids := make([]string, 0, len(got.Rules))
	for _, r := range got.Rules {
		ids = append(ids, r.RuleID)
	}
	assert.Equal(t, []string{"block.rm", packRuleID(packGit), packRuleID(packDestructive)}, ids)

	status, out := postHook(t, s, hookRmToolCallBody, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, agento11y.HookActionDeny, out.Action)

	gitBody := `{"phase":"postflight","context":{"agent_name":"claude-code"},"input":{"output":[{"role":"assistant",` +
		`"parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":{"command":"git reset --hard HEAD"}}}]}]}}`
	status, out = postHook(t, s, gitBody, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, agento11y.HookActionDeny, out.Action)
	assert.Equal(t, packRuleID(packGit), out.RuleID)

	resp = doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"git":false}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	decodeJSON(t, resp.Body, &got)
	ids = ids[:0]
	for _, r := range got.Rules {
		ids = append(ids, r.RuleID)
	}
	assert.Equal(t, []string{"block.rm", packRuleID(packDestructive)}, ids)

	status, out = postHook(t, s, gitBody, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, agento11y.HookActionAllow, out.Action)
}

func TestServer_Guards_EnableFlag(t *testing.T) {
	s, _, configPath := newGuardsServer(t)
	require.NoError(t, os.WriteFile(configPath, []byte("AGENTO11Y_GUARDS_ENABLED=false\nSIGIL_GUARDS_ENABLED=false\n"), 0o600))

	resp := doReq(t, s, http.MethodGet, "/api/v1/guards", "")
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got guardsFileResponse
	decodeJSON(t, resp.Body, &got)
	assert.False(t, got.Enabled)

	resp = doReq(t, s, http.MethodPut, "/api/v1/guards", `{}`)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp = doReq(t, s, http.MethodPut, "/api/v1/guards", `{"enabled":true}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	decodeJSON(t, resp.Body, &got)
	assert.True(t, got.Enabled)
	env := dotenv.LoadDotenv(configPath, nil)
	assert.Equal(t, "true", env["AGENTO11Y_GUARDS_ENABLED"])
	assert.Equal(t, "true", env["SIGIL_GUARDS_ENABLED"])

	resp = doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"git":true,"destructive":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp = doReq(t, s, http.MethodPut, "/api/v1/guards", `{"enabled":false}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	decodeJSON(t, resp.Body, &got)
	assert.False(t, got.Enabled)
	for _, p := range got.Packs {
		assert.False(t, p.Enabled, p.ID)
	}
	env = dotenv.LoadDotenv(configPath, nil)
	assert.Equal(t, "false", env["AGENTO11Y_GUARDS_ENABLED"])
	assert.Equal(t, "false", env["SIGIL_GUARDS_ENABLED"])
}

func TestServer_Guards_ExtraPacksDeny(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"git":true,"permissions":true,"disk":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	cases := []struct {
		cmd  string
		rule string
	}{
		{"git stash drop", packRuleID(packGit)},
		{"chmod -R 755 /", packRuleID(packPermissions)},
		{"dd if=/dev/zero of=/dev/sda", packRuleID(packDisk)},
	}
	for _, tc := range cases {
		status, out := postHook(t, s, hookToolJSON("Bash", fmt.Sprintf(`{"command":%q}`, tc.cmd)), nil)
		require.Equal(t, http.StatusOK, status, tc.cmd)
		assert.Equal(t, agento11y.HookActionDeny, out.Action, tc.cmd)
		assert.Equal(t, tc.rule, out.RuleID, tc.cmd)
	}

	status, out := postHook(t, s, hookToolJSON("run_command", `{"command":"git reset --hard HEAD"}`), nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, agento11y.HookActionDeny, out.Action)
	assert.Equal(t, packRuleID(packGit), out.RuleID)

	status, out = postHook(t, s, hookToolJSON("Bash", `{"command":"chmod -R 755 /tmp"}`), nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, agento11y.HookActionAllow, out.Action)
}

func TestServer_Guards_FilePackDeniesEnvAcrossTools(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"files":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	denied := []struct{ tool, input string }{
		{"Read", `{"file_path":".env"}`},
		{"read_file", `{"path":"/app/.env.local"}`},
		{"view_file", `{"path":".env.production"}`},
		{"Write", `{"path":".env"}`},
		{"Edit", `{"file_path":"/repo/.env"}`},
		{"MultiEdit", `{"file_path":".env"}`},
		{"str_replace_editor", `{"path":".env"}`},
		{"apply_patch", `{"path":".env"}`},
		{"create_file", `{"path":".env"}`},
		{"Bash", `{"command":"cat .env"}`},
		{"shell", `{"command":"cat .env"}`},
		{"run_terminal_cmd", `{"command":"cat .env"}`},
		{"execute_command", `{"command":"cat .env"}`},
		{"run_command", `{"command":"cat .env"}`},
		{"Grep", `{"pattern":"API_KEY","path":".env"}`},
		{"grep", `{"pattern":"API_KEY","path":"/repo/.env.local"}`},
		{"grep_search", `{"query":"API_KEY","include_pattern":".env"}`},
		{"Grep", `{"pattern":"API_KEY","glob":".env*"}`},
		{"Grep", `{"pattern":"API_KEY","glob":"*.env"}`},
		{"grep_search", `{"query":"API_KEY","include_pattern":"**/.env*"}`},
	}
	for _, tc := range denied {
		status, out := postHook(t, s, hookToolJSON(tc.tool, tc.input), nil)
		require.Equal(t, http.StatusOK, status, tc.tool)
		assert.Equal(t, agento11y.HookActionDeny, out.Action, tc.tool+" "+tc.input)
		assert.Equal(t, packRuleID(packFiles), out.RuleID, tc.tool)
	}

	allowed := []struct{ tool, input string }{
		{"Read", `{"file_path":"main.go"}`},
		{"Write", `{"path":"src/environment.ts"}`},
		{"Bash", `{"command":"ls"}`},
		{"Read", `{"file_path":"config.env"}`},
		{"Grep", `{"pattern":"TODO","path":"src"}`},
		{"Grep", `{"pattern":"API_KEY","glob":".envrc"}`},
		{"Glob", `{"pattern":"**/.env*"}`},
	}
	for _, tc := range allowed {
		status, out := postHook(t, s, hookToolJSON(tc.tool, tc.input), nil)
		require.Equal(t, http.StatusOK, status, tc.tool)
		assert.Equal(t, agento11y.HookActionAllow, out.Action, tc.tool+" "+tc.input)
	}
}

func hookToolJSON(tool, inputJSON string) string {
	return fmt.Sprintf(`{"phase":"postflight","context":{"agent_name":"claude-code"},"input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":%q,"input_json":%s}}]}]}}`, tool, inputJSON)
}

func TestServer_Guards_SecretPackRedacts(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"secrets":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body := `{"phase":"postflight","context":{"agent_name":"claude-code"},"input":{"output":[{"role":"assistant",` +
		`"parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":{"command":"echo ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}]}]}}`
	status, out := postHook(t, s, body, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, agento11y.HookActionAllow, out.Action)
	require.NotNil(t, out.TransformedInput)
	raw, err := json.Marshal(out.TransformedInput)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "REDACTED")
	assert.NotContains(t, string(raw), "ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
}

func TestServer_Guards_UnknownPackRejected(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"nope":true}}`)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

const isolationReplayPath = "/api/v1/guards:replay"

func TestServer_GuardReplayOriginAndMediaType(t *testing.T) {
	s, _ := newTestServer(t)
	t.Cleanup(s.Close)
	for _, tc := range []struct {
		name, origin, site, media string
		status                    int
	}{
		{"foreign origin", "https://example.test", "", wire.ContentTypeJSON, http.StatusForbidden},
		{"other local port", "http://127.0.0.1:8766", "", wire.ContentTypeJSON, http.StatusForbidden},
		{"cross-site fetch", "", "cross-site", wire.ContentTypeJSON, http.StatusForbidden},
		{"missing type", "", "", "", http.StatusUnsupportedMediaType},
		{"plain text", "", "", "text/plain", http.StatusUnsupportedMediaType},
		{"form", "", "", "application/x-www-form-urlencoded", http.StatusUnsupportedMediaType},
		{"protobuf", "", "", wire.ContentTypeProto, http.StatusUnsupportedMediaType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := newLocalRequest(http.MethodPost, isolationReplayPath, strings.NewReader(`{"op":"scope","scope":{"days":30}}`))
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Sec-Fetch-Site", tc.site)
			if tc.media != "" {
				req.Header.Set("Content-Type", tc.media)
			}
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			assert.Equal(t, tc.status, rr.Code)
			assertFixedSecurityHeaders(t, rr.Header())
		})
	}
}

func isolationPost(t *testing.T, s *Server, body map[string]any, out any) {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	req := newLocalRequest(http.MethodPost, isolationReplayPath, bytes.NewReader(data))
	req.Header.Set("Origin", "http://"+req.Host)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	require.NotContains(t, rr.Body.String(), replayTestSecret)
	require.NotContains(t, rr.Body.String(), transcriptAWSKey)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"))
	assert.Equal(t, wire.ContentTypeJSON, rr.Header().Get("Content-Type"))
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), out))
}

func isolationFiles(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	for _, root := range roots {
		require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			files[path] = string(data)
			return err
		}))
	}
	return files
}

func TestServer_GuardReplayIsolationAndPrivacy(t *testing.T) {
	cloud := newHookCloud(t)
	s, dir := newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, map[string]string{
		"AGENTO11Y_AUTH_TOKEN": transcriptAWSKey, "AGENTO11Y_DEBUG": "true",
	}))
	t.Cleanup(s.Close)
	var logs bytes.Buffer
	s.logger.SetOutput(&logs)
	require.True(t, s.forward.status().Hooks)

	// A live denial seeds Guard activity without contacting Cloud. Change the file
	// afterward so using the live cache would return stale rules or replace the engine.
	git, err := packRule(packGit)
	require.NoError(t, err)
	require.NoError(t, guardeval.WriteRules(s.guards.RulesPath, []guardeval.Rule{git}))
	status, verdict := postHook(t, s, hookToolJSON("Bash", `{"command":"git push --force"}`), nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "pack.git", verdict.RuleID)
	require.NotEmpty(t, readGuardFiles(t, s))
	live, digest := s.guardsEngine, s.guardsDigest
	require.NotNil(t, live)
	writeGuardsFileFor(t, s, blockRmRules)

	marker := filepath.Join(t.TempDir(), "executed")
	redirect := fmt.Sprintf(" > %q", filepath.ToSlash(marker))
	replayFixture(t, s, s.now().Add(-time.Hour), "session", "generation",
		"git push --force --dry-run . "+replayTestSecret+redirect, "echo ran"+redirect)
	before := isolationFiles(t, dir, filepath.Dir(s.configPath))

	var scope replayScopeResponse
	isolationPost(t, s, map[string]any{"op": "scope", "scope": map[string]int{"days": 30}}, &scope)
	require.Equal(t, 2, scope.Coverage.Calls)
	run := replayRunResponse{replayRun: &replayRun{replayComparison: &replayComparison{}}}
	isolationPost(t, s, map[string]any{
		"op": "run", "scope": scope.Scope, "revision": scope.Revision,
		"draft": guardDraft{Enabled: true, Edits: map[string]guardEdit{packGit: {Enabled: true}}},
	}, &run)
	require.Equal(t, 2, run.Stats.Current[replayAllowed])
	require.Equal(t, 1, run.Stats.Proposed[replayBlocked])
	require.Len(t, run.Page.Rows, 1)
	row := run.Page.Rows[0]
	assert.Contains(t, row.Title, "[REDACTED:github-pat]")
	require.NotEmpty(t, row.Attempt)
	assert.Contains(t, row.Attempt[0].Text, "[REDACTED:github-pat]")

	var detail replayDetail
	isolationPost(t, s, map[string]any{"op": "detail", "runId": run.RunID, "key": row.Key}, &detail)
	assert.Equal(t, row, detail.Row)
	var visible, hidden replayPage
	isolationPost(t, s, map[string]any{"op": "page", "runId": run.RunID, "search": "--dry-run"}, &visible)
	assert.Equal(t, run.Page.Rows, visible.Rows)
	isolationPost(t, s, map[string]any{"op": "page", "runId": run.RunID, "search": replayTestSecret}, &hidden)
	assert.Zero(t, hidden.Total)
	assert.Empty(t, hidden.Rows)
	cached := s.replays.get(run.RunID, s.now())
	require.NotNil(t, cached)
	assert.Equal(t, run.Page.Rows, cached.rows)
	assert.NotContains(t, fmt.Sprintf("%+v", cached.rows), replayTestSecret)

	s.forward.wait()
	assert.Zero(t, cloud.count())
	assert.NoFileExists(t, marker)
	assert.Same(t, live, s.guardsEngine)
	assert.Equal(t, digest, s.guardsDigest)
	assert.Equal(t, before, isolationFiles(t, dir, filepath.Dir(s.configPath)))
	assert.NotContains(t, logs.String(), replayTestSecret)
	assert.NotContains(t, logs.String(), transcriptAWSKey)
}

type pagedListResponse struct {
	Conversations      []ConversationSummary `json:"conversations"`
	TotalConversations int                   `json:"total_conversations"`
	Paged              *bool                 `json:"paged"`
	NextCursor         *string               `json:"next_cursor"`
}

func getConversationList(t *testing.T, srv *Server, query string) (int, pagedListResponse, map[string]json.RawMessage) {
	t.Helper()
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/api/v1/conversations?"+query, nil))
	var body pagedListResponse
	var fields map[string]json.RawMessage
	if rr.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &fields))
	}
	return rr.Code, body, fields
}

func TestServer_ListConversationsPaged(t *testing.T) {
	srv, storage, _ := newTestServerStorage(t)
	base := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	seedPagedConversations(t, storage, base, 201, 2, 1)

	t.Run("unpaged response keeps its shape", func(t *testing.T) {
		code, body, fields := getConversationList(t, srv, "")
		require.Equal(t, http.StatusOK, code)
		assert.Len(t, body.Conversations, conversationListLimit)
		assert.Equal(t, 201, body.TotalConversations)
		assert.NotContains(t, fields, "paged")
		assert.NotContains(t, fields, "next_cursor")
		code, _, fields = getConversationList(t, srv, "paged=0")
		require.Equal(t, http.StatusOK, code)
		assert.NotContains(t, fields, "paged")
	})

	t.Run("pages through 201 matches", func(t *testing.T) {
		code, first, _ := getConversationList(t, srv, "paged=1")
		require.Equal(t, http.StatusOK, code)
		require.Len(t, first.Conversations, conversationListLimit)
		require.NotNil(t, first.Paged)
		assert.True(t, *first.Paged)
		require.NotNil(t, first.NextCursor)
		assert.Equal(t, 201, first.TotalConversations)

		code, second, fields := getConversationList(t, srv, "paged=1&cursor="+url.QueryEscape(*first.NextCursor))
		require.Equal(t, http.StatusOK, code)
		require.Len(t, second.Conversations, 1)
		require.NotNil(t, second.Paged)
		assert.True(t, *second.Paged)
		assert.NotContains(t, fields, "next_cursor")

		ids := append(summaryIDs(first.Conversations), summaryIDs(second.Conversations)...)
		unique := map[string]bool{}
		for _, id := range ids {
			unique[id] = true
		}
		assert.Len(t, unique, 201)
	})

	t.Run("an insertion between pages does not repeat or skip rows", func(t *testing.T) {
		srv, storage, _ := newTestServerStorage(t)
		seedPagedConversations(t, storage, base, 5, 1, 1)
		code, first, _ := getConversationList(t, srv, "paged=1&limit=2")
		require.Equal(t, http.StatusOK, code)
		require.NotNil(t, first.NextCursor)
		writeGen(t, storage, "conv-new", "g-new", agento11y.Generation{Model: agento11y.ModelRef{Name: "m"}}, base.Add(time.Hour).Format(time.RFC3339Nano))
		setConversationModTime(t, storage, "conv-new", base.Add(time.Hour))

		seen := summaryIDs(first.Conversations)
		cursor := *first.NextCursor
		for cursor != "" {
			code, page, _ := getConversationList(t, srv, "paged=1&limit=2&cursor="+url.QueryEscape(cursor))
			require.Equal(t, http.StatusOK, code)
			seen = append(seen, summaryIDs(page.Conversations)...)
			cursor = ""
			if page.NextCursor != nil {
				cursor = *page.NextCursor
			}
		}
		assert.Equal(t, []string{"conv-004", "conv-003", "conv-002", "conv-001", "conv-000"}, seen)
	})

	for _, query := range []string{
		"paged=1&cursor=not-a-cursor",
		"paged=1&cursor=",
		"paged=1&cursor=" + base64.RawURLEncoding.EncodeToString([]byte(`{"id":"conv-001"}`)),
		"cursor=" + url.QueryEscape(encodeConversationCursor(ConversationCursor{ModTime: base, ID: "conv-001"})),
		"paged=maybe",
	} {
		t.Run("rejects "+query, func(t *testing.T) {
			code, _, _ := getConversationList(t, srv, query)
			assert.Equal(t, http.StatusBadRequest, code)
		})
	}
}

// The values below are synthetic: the AWS documentation example key and an
// alphabet-only GitHub token shape.
const (
	transcriptAWSKey   = "AKIAIOSFODNN7EXAMPLE"
	transcriptGitHubPA = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij"
	transcriptEmail    = "dev.person@example.test"
)

func TestServer_RedactTranscript(t *testing.T) {
	s, _ := newTestServer(t)
	in := []string{
		"Use key " + transcriptAWSKey + " and mail " + transcriptEmail,
		"No secrets here.",
		"",
		"token=" + transcriptGitHubPA,
	}
	body, err := json.Marshal(map[string]any{"messages": in})
	require.NoError(t, err)
	resp := postBytes(t, s, "/api/v1/transcripts:redact", "application/json", body)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var got struct {
		Messages []string `json:"messages"`
	}
	decodeJSON(t, resp.Body, &got)
	require.Len(t, got.Messages, len(in))
	assert.Equal(t, "Use key [REDACTED:aws-access-token] and mail [REDACTED:email]", got.Messages[0])
	assert.Equal(t, "No secrets here.", got.Messages[1])
	assert.Equal(t, "", got.Messages[2])
	assert.NotContains(t, got.Messages[3], transcriptGitHubPA)
	assert.Contains(t, got.Messages[3], "[REDACTED:")

	empty := post(t, s, "/api/v1/transcripts:redact", "application/json", `{"messages":[]}`)
	defer empty.Body.Close()
	require.Equal(t, http.StatusOK, empty.StatusCode)
	raw, err := io.ReadAll(empty.Body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"messages":[]}`, string(raw))
}

func TestServer_RedactTranscriptRejects(t *testing.T) {
	secret := "mail " + transcriptEmail
	oversized := `{"messages":["` + strings.Repeat("a", maxHookBodyBytes) + `"]}`
	for _, tc := range []struct {
		name, method, contentType, origin, body string
		status                                  int
	}{
		{name: "not JSON", body: `{"messages":["` + secret + `"`, status: http.StatusBadRequest},
		{name: "missing messages", body: `{}`, status: http.StatusBadRequest},
		{name: "null messages", body: `{"messages":null}`, status: http.StatusBadRequest},
		{name: "non-string message", body: `{"messages":["` + secret + `",42]}`, status: http.StatusBadRequest},
		{name: "session context attached", body: `{"messages":["` + secret + `"],"conversation_id":"conv-A"}`, status: http.StatusBadRequest},
		{name: "trailing value", body: `{"messages":["` + secret + `"]}{"messages":[]}`, status: http.StatusBadRequest},
		{name: "array body", body: `["` + secret + `"]`, status: http.StatusBadRequest},
		{name: "over 4 MiB", body: oversized, status: http.StatusRequestEntityTooLarge},
		{name: "form content type", contentType: "application/x-www-form-urlencoded", body: `{"messages":["` + secret + `"]}`, status: http.StatusUnsupportedMediaType},
		{name: "cross-origin page", origin: "https://example.test", body: `{"messages":["` + secret + `"]}`, status: http.StatusForbidden},
		{name: "GET", method: http.MethodGet, status: http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t)
			method := cmp.Or(tc.method, http.MethodPost)
			req := newLocalRequest(method, "/api/v1/transcripts:redact", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", cmp.Or(tc.contentType, "application/json"))
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			assert.Equal(t, tc.status, rr.Code)
			assert.NotContains(t, rr.Body.String(), transcriptEmail, "an error must not echo the text")
		})
	}
}

// TestServer_RedactTranscriptKeepsNoCopy sends text through a daemon that
// forwards to Cloud and logs everything, then checks that the text reached
// neither Cloud, the log, nor any file under the store or config directory.
func TestServer_RedactTranscriptKeepsNoCopy(t *testing.T) {
	hits := make(chan string, 8)
	cloud := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer cloud.Close()
	clearForwardEnv(t)
	dir := filepath.Join(t.TempDir(), "local")
	storage, err := NewStorage(dir)
	require.NoError(t, err)
	var logs bytes.Buffer
	configPath := writeConfigEnvFile(t, map[string]string{
		"AGENTO11Y_LOCAL_FORWARD": "true", "AGENTO11Y_ENDPOINT": cloud.URL,
		"AGENTO11Y_AUTH_TENANT_ID": "t", "AGENTO11Y_AUTH_TOKEN": "k", "AGENTO11Y_DEBUG": "true",
	})
	s := NewServer(storage, log.New(&logs, "", 0), configPath)
	s.forward.client = cloud.Client()

	marker := "transcript-marker-7f3a"
	for _, body := range []string{
		`{"messages":["` + marker + ` ` + transcriptAWSKey + `","` + marker + ` ` + transcriptEmail + `"]}`,
		`{"messages":["` + marker + `"],"conversation_id":"conv-A"}`,
	} {
		resp := post(t, s, "/api/v1/transcripts:redact", "application/json", body)
		resp.Body.Close()
	}
	s.forward.wait()

	assert.Empty(t, hits, "redaction must not contact Cloud")
	for _, leaked := range []string{marker, transcriptAWSKey, transcriptEmail} {
		assert.NotContains(t, logs.String(), leaked)
	}
	for _, root := range []string{dir, filepath.Dir(configPath)} {
		require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, string(data), marker, path)
			return nil
		}))
	}
}
