package local

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func replayPost(t *testing.T, s *Server, body any, status int, out any) {
	t.Helper()
	text, ok := body.(string)
	if !ok {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		text = string(data)
	}
	r := httptest.NewRequestWithContext(t.Context(), "POST", "http://127.0.0.1/api/v1/guards:replay", strings.NewReader(text))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	require.Equal(t, status, w.Code, w.Body.String())
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.NotContains(t, w.Body.String(), replayTestSecret)
	if out != nil {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), out))
	}
}

func TestReplayHTTP(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	t.Cleanup(s.Close)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	for i := range 19 {
		replayFixture(t, s, now.Add(-time.Hour), "session", fmt.Sprintf("gen%d", i), fmt.Sprintf("git push -f origin topic-%02d", i))
	}
	var scope replayScopeResponse
	replayPost(t, s, `{"op":"scope"}`, 200, &scope)
	require.Equal(t, 30, scope.Scope.Days)
	require.Equal(t, 19, scope.Coverage.Calls)
	require.Len(t, scope.Packs, 8)
	require.NotEmpty(t, scope.Commands[packGit])
	draft := guardDraft{Enabled: true, Edits: map[string]guardEdit{packGit: {Enabled: true}}}
	run := replayRunResponse{replayRun: &replayRun{replayComparison: &replayComparison{}}}
	replayPost(t, s, map[string]any{"op": "run", "scope": scope.Scope, "revision": scope.Revision, "draft": draft}, 200, &run)
	require.Equal(t, 19, run.Stats.Changed.Calls)
	require.Equal(t, 19, run.Page.Total)
	require.Len(t, run.Page.Rows, 8)
	require.NotEmpty(t, run.Review.Fingerprint)
	version := func() string {
		t.Helper()
		conversation, err := s.storage.ConversationDetail("session")
		require.NoError(t, err)
		require.Equal(t, "gen0", conversation.Generations[0].GenerationID)
		return conversation.Generations[0].RecordVersion
	}
	original := version()
	require.NotEmpty(t, original)
	replayFixture(t, s, now.Add(-time.Hour), "session", "gen0", "echo changed")
	require.NotEqual(t, original, version())
	seen := map[string]bool{}
	for page := run.Page; ; {
		for _, row := range page.Rows {
			require.False(t, seen[row.Key])
			seen[row.Key] = true
		}
		if page.Cursor == "" {
			break
		}
		var next replayPage
		replayPost(t, s, map[string]any{"op": "page", "runId": run.RunID, "cursor": page.Cursor}, 200, &next)
		require.Equal(t, 19, next.Total)
		page = next
	}
	require.Len(t, seen, 19)
	var page replayPage
	replayPost(t, s, map[string]any{"op": "page", "runId": run.RunID, "filter": "blocked", "search": "TOPIC-00"}, 200, &page)
	require.Equal(t, 1, page.Total)
	var detail replayDetail
	replayPost(t, s, map[string]any{"op": "detail", "runId": run.RunID, "key": page.Rows[0].Key}, 200, &detail)
	require.Equal(t, "gen0", detail.Row.Generation)
	require.Equal(t, original, detail.Row.RecordVersion)
	require.Equal(t, replayFrequency{19, 1}, detail.Frequency)
	for _, bad := range []map[string]any{
		{"op": "page", "cursor": run.Page.Cursor, "filter": "blocked"},
		{"op": "page", "cursor": run.Page.Cursor, "search": "topic"},
		{"op": "page", "cursor": "1"}, {"op": "detail", "key": "bad"}, {"op": "page", "filter": "unknown"},
	} {
		bad["runId"] = run.RunID
		replayPost(t, s, bad, 400, nil)
	}
	now = now.Add(replayIdle)
	replayPost(t, s, map[string]any{"op": "page", "runId": run.RunID}, 410, nil)
}

func TestReplayInvalidRequests(t *testing.T) {
	s, path, _ := newGuardsServer(t)
	t.Cleanup(s.Close)
	for _, bad := range []string{`{}`, `{"op":"save"}`, `{"op":"scope"} {}`, `{"op":"scope","op":"page"}`, `{"op":"scope","filter":"blocked"}`, `{"op":"scope","scope":{"days":0}}`, `{"op":"scope","scope":{"days":91}}`, `{"op":"scope","scope":{"before":"2999-01-01T00:00:00Z"}}`, `{"op":"scope","scope":{"unknown":true}}`, `{"op":"scope","scope":{"agents":["absent"]}}`, `{"op":"run","draft":{}}`, `{"op":"page"}`} {
		replayPost(t, s, bad, 400, nil)
	}
	replayPost(t, s, string(bytes.Repeat([]byte("x"), maxHookBodyBytes+1)), 413, nil)
	var scope replayScopeResponse
	replayPost(t, s, `{"op":"scope"}`, 200, &scope)
	for _, edit := range []string{`{"git":{}}`, `{"git":{"enabled":true,"excluded":["invalid"]}}`, `{"absent":{"enabled":true}}`, `{"git":{"enabled":true,"other":true}}`} {
		replayPost(t, s, map[string]any{"op": "run", "scope": scope.Scope, "revision": scope.Revision, "draft": map[string]any{"enabled": true, "edits": json.RawMessage(edit)}}, 400, nil)
	}
	replayPost(t, s, map[string]any{"op": "run", "scope": scope.Scope, "revision": "stale", "draft": guardDraft{Enabled: true}}, 409, nil)
	s.replays.scan.Lock()
	replayPost(t, s, `{"op":"scope"}`, 429, nil)
	s.replays.scan.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.replayResponse(ctx, replayRequest{Op: "scope", Scope: scope.Scope})
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, s.replays.entries)
	require.NoError(t, os.WriteFile(path, []byte("["+replayTestSecret), 0600))
	replayPost(t, s, `{"op":"scope"}`, 409, nil)
}
