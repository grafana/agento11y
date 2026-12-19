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

func replayPost(t *testing.T, s *Server, body any, status int, out any) string {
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
	return w.Body.String()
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
	require.False(t, scope.Preparing)
	require.Equal(t, replayLimits{Calls: maxReplayCalls, ReadBytes: maxReplayReadBytes}, scope.Limits)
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

func TestReplaySQLiteWithoutRaw(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	t.Cleanup(s.Close)
	now := s.now()
	replayFixture(t, s, now.Add(-time.Hour), "s", "g", "echo [REDACTED]", "git reset --hard && rm -rf tmp", "git push --force")
	edits := map[string]guardEdit{packGit: {Enabled: true}, packDestructive: {Enabled: true}}
	want := cachedReplay(t, s, now, edits)
	require.NotEmpty(t, want.Stats.Gaps)
	require.Len(t, want.Stats.Commands, 3)
	require.Len(t, want.rows, 2)
	migrateReplayStorage(t, s.storage)
	_, err := s.storage.sql.db.Exec(`UPDATE generation SET raw=x'00'`)
	require.NoError(t, err)
	got := cachedReplay(t, s, now, edits)
	require.Equal(t, want.replayComparison, got.replayComparison)
	replayPut(t, s, replayApply{RunID: got.RunID, Revision: got.Revision, Fingerprint: got.Review.Fingerprint,
		Enforce: true, Confirmations: replayConfirmations{EnableMaster: got.Review.EnableMaster}}, 204)
}

func TestReplayPreparing(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	t.Cleanup(s.Close)
	replayFixture(t, s, s.now().Add(-time.Hour), "s", "g", "git reset --hard")
	draft := guardDraft{Enabled: true, Edits: map[string]guardEdit{packGit: {Enabled: true}}}
	apply := reviewedReplay(t, s, draft)
	check := func(calls int) {
		t.Helper()
		var scope replayScopeResponse
		replayPost(t, s, `{"op":"scope"}`, 200, &scope)
		require.True(t, scope.Preparing)
		require.Empty(t, scope.PreparationError)
		require.Equal(t, calls, scope.Coverage.Calls)
		require.NotEmpty(t, scope.Packs)
		body := replayPost(t, s, map[string]any{"op": "run", "scope": scope.Scope, "revision": scope.Revision, "draft": draft}, 503, nil)
		require.Contains(t, body, errReplayPreparing.Error())
		require.Contains(t, replayPut(t, s, apply, 503), errReplayPreparing.Error())
		_, err := s.storage.scanReplay(t.Context(), scope.Scope, func(replayOccurrence) error {
			t.Fatal("visited a call during preparation")
			return nil
		})
		require.ErrorIs(t, err, errReplayPreparing)
	}
	require.NoError(t, s.storage.openSQL(nil))
	t.Cleanup(func() { _ = s.storage.Close() })
	m := newStoreMigrator(s.storage)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.afterChunk = func() { check(0); cancel() }
	_, err := m.run(ctx)
	require.ErrorIs(t, err, context.Canceled)
	var scope replayScopeResponse
	replayPost(t, s, `{"op":"scope"}`, 200, &scope)
	require.False(t, scope.Preparing)
	require.Equal(t, 1, scope.Coverage.Calls)
	runTestMigration(t, s.storage)
	restoreSchema3(t, s.storage)
	require.NoError(t, s.storage.openSQL(nil))
	check(1)
	for _, tc := range []struct {
		probeErr error
		want     string
	}{
		{nil, "Free up disk space"},
		{fmt.Errorf("probe failed: %s", replayTestSecret), "Check server.log"},
	} {
		s.storage.freeBytes = func(string) (uint64, error) { return 0, tc.probeErr }
		require.Error(t, newStoreMigrator(s.storage).backfillReplay(t.Context()))
		s.storage.freeBytes = nil
		replayPost(t, s, `{"op":"scope"}`, 200, &scope)
		require.Contains(t, scope.PreparationError, tc.want)
		require.Contains(t, scope.PreparationError, "agento11y local restart")
		require.True(t, scope.Preparing)
		require.Equal(t, 1, scope.Coverage.Calls)
		run := map[string]any{"op": "run", "scope": scope.Scope, "revision": scope.Revision, "draft": draft}
		require.Contains(t, replayPost(t, s, run, 503, nil), tc.want)
		require.Contains(t, replayPut(t, s, apply, 503), tc.want)
		require.NoError(t, s.storage.Close())
		require.NoError(t, s.storage.openSQL(nil))
		check(1)
	}
	require.NoError(t, newStoreMigrator(s.storage).backfillReplay(t.Context()))
	replayPut(t, s, apply, 204)
}

func TestReplayHTTPLimits(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	t.Cleanup(s.Close)
	replayFixture(t, s, s.now().Add(-time.Hour), "s", "g", "pwd")
	var scope replayScopeResponse
	replayPost(t, s, `{"op":"scope"}`, 200, &scope)
	run := map[string]any{"op": "run", "scope": scope.Scope, "revision": scope.Revision, "draft": guardDraft{Enabled: true}}
	file := conversationFileFor(t, s.storage, "s")
	entry, err := s.storage.summaries.get(file)
	require.NoError(t, err)
	entry.generations[0].outputCalls = maxReplayCalls + 1
	require.Contains(t, replayPost(t, s, run, 422, nil), fmt.Sprintf("%d calls selected, %d allowed", maxReplayCalls+1, maxReplayCalls))
	migrateReplayStorage(t, s.storage)
	_, err = s.storage.sql.db.Exec(`UPDATE replay_record SET record_bytes=?`, maxReplayReadBytes+1)
	require.NoError(t, err)
	require.Contains(t, replayPost(t, s, run, 422, nil), fmt.Sprintf("%d bytes requested, %d allowed", maxReplayReadBytes+1, maxReplayReadBytes))
	w := httptest.NewRecorder()
	writeReplayError(w, context.DeadlineExceeded)
	require.Equal(t, 422, w.Code)
	require.Contains(t, w.Body.String(), "one-minute deadline")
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
