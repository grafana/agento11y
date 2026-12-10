package local

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/opencode/sessiondb/sessiondbtest"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	colmetric "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

// TestHistoryConversationTitleKeyMatches pins the one duplicated string in the
// import path. history declares the conversation-title metadata key for its
// export path and cannot import this package, because this package imports it.
// If the two spellings ever drift, an imported conversation loses its title in
// the viewer with nothing failing.
func TestHistoryConversationTitleKeyMatches(t *testing.T) {
	assert.Equal(t, metadataKeyConversationTitle, history.MetaConversationTitle)
}

// TestHistoryForwardMarkerHeaderMatches pins the other duplicated string. The
// importer sets the marker, this package reads it, and a drift would send every
// imported turn to Grafana Cloud with nothing failing.
func TestHistoryForwardMarkerHeaderMatches(t *testing.T) {
	assert.Equal(t, ForwardMarkerHeader, history.ForwardMarkerHeader)
}

// isolateHistoryState points XDG_STATE_HOME at a temp dir so ledger and prompt
// writes never touch the developer's real state root, and clears the agent
// roots so discovery sees only what a test writes.
func isolateHistoryState(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("OPENCODE_DB", "")
	t.Setenv("HOME", dir)
	// os.UserHomeDir reads USERPROFILE on Windows, and the Codex importer
	// finds its root through it.
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "claude"))
	return dir
}

// writeHistoryTranscript writes a Claude transcript with turns assistant turns,
// under the isolated CLAUDE_CONFIG_DIR, and returns its path.
func writeHistoryTranscript(t *testing.T, sessionID string, turns int, lastActivity time.Time) string {
	t.Helper()
	line := func(fields map[string]any) string {
		data, err := json.Marshal(fields)
		require.NoError(t, err)
		return string(data) + "\n"
	}
	var body strings.Builder
	start := lastActivity.Add(-time.Duration(turns) * time.Minute)
	for i := range turns {
		ts := start.Add(time.Duration(i) * time.Minute)
		body.WriteString(line(map[string]any{
			"type": "user", "sessionId": sessionID, "cwd": "/work/repo",
			"timestamp": ts.Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": fmt.Sprintf("question %d", i)},
		}))
		body.WriteString(line(map[string]any{
			"type": "assistant", "sessionId": sessionID, "cwd": "/work/repo",
			"timestamp": ts.Add(30 * time.Second).Format(time.RFC3339),
			"requestId": fmt.Sprintf("req-%d", i),
			"message": map[string]any{
				"model": "claude-sonnet-4-20250514", "stop_reason": "end_turn",
				"usage":   map[string]any{"input_tokens": 10, "output_tokens": 5},
				"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("answer %d", i)}},
			},
		}))
	}

	path := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "-work-repo", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(body.String()), 0o600))
	require.NoError(t, os.Chtimes(path, lastActivity, lastActivity))
	return path
}

// newHistoryServer boots a daemon over a real listener with its own address
// wired in. An import exports through that address.
func newHistoryServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv, _ := newTestServer(t)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Close)
	srv.SetLocalEndpoint(ts.URL)
	return srv, ts
}

func getJSON(t *testing.T, s *Server, path string, dst any) int {
	t.Helper()
	req := newLocalRequest(http.MethodGet, path, nil)
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	if dst != nil && rr.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), dst))
	}
	return rr.Code
}

func TestHistoryAgentsEndpointComesFromTheRegistry(t *testing.T) {
	srv, _ := newTestServer(t)
	var got struct {
		Agents []struct {
			ID          string   `json:"id"`
			DisplayName string   `json:"display_name"`
			Aliases     []string `json:"aliases"`
		} `json:"agents"`
	}
	require.Equal(t, http.StatusOK, getJSON(t, srv, "/api/v1/history/agents", &got))

	specs := history.Specs()
	require.Len(t, got.Agents, len(specs))
	require.NotEmpty(t, specs, "no importers registered; this test proves nothing")
	for i, spec := range specs {
		assert.Equal(t, string(spec.ID), got.Agents[i].ID)
		assert.Equal(t, spec.DisplayName, got.Agents[i].DisplayName)
		wantAliases := spec.Aliases
		if wantAliases == nil {
			wantAliases = []string{}
		}
		assert.Equal(t, wantAliases, got.Agents[i].Aliases)
	}
}

func TestHistoryOfferAndDismiss(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newTestServer(t)
	writeHistoryTranscript(t, "sess-1", 2, time.Now().Add(-2*time.Hour))

	type offerResponse struct {
		Offers []historyOffer `json:"offers"`
	}
	claudeOffer := func() historyOffer {
		t.Helper()
		var got offerResponse
		require.Equal(t, http.StatusOK, getJSON(t, srv, "/api/v1/history/offer", &got))
		for _, o := range got.Offers {
			if o.Agent == string(history.AgentClaudeCode) {
				return o
			}
		}
		t.Fatal("no claude-code offer in the response")
		return historyOffer{}
	}

	offer := claudeOffer()
	assert.True(t, offer.Show, "an offer with discoverable history should show")
	assert.Equal(t, 1, offer.Sessions)
	assert.Positive(t, offer.Turns)

	resp := post(t, srv, "/api/v1/history/offer:dismiss", "application/json", `{"agent":"claude-code"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()

	assert.False(t, claudeOffer().Show, "a dismissed offer must not come back")
}

func TestHistoryOfferStopsAfterACompletedImport(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	writeHistoryTranscript(t, "sess-1", 2, time.Now().Add(-2*time.Hour))

	runID := startImport(t, srv, `{"agent":"claude-code"}`)
	run := waitForTerminalRun(t, srv, runID)
	require.Equal(t, importStatusCompleted, run.Status)

	var got struct {
		Offers []historyOffer `json:"offers"`
	}
	require.Equal(t, http.StatusOK, getJSON(t, srv, "/api/v1/history/offer", &got))
	for _, o := range got.Offers {
		assert.False(t, o.Show, "agent %s still offers an import after one completed", o.Agent)
	}
}

// TestHistoryImportFailsWhenNothingLands covers a run whose every turn failed.
// Reporting it as completed would hide the failure and answer the one-time
// offer, so the banner would never come back.
func TestHistoryImportFailsWhenNothingLands(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	// This fixture exercises per-turn HTTP export failures, not an OTLP health check.
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	// Point the import at an endpoint that refuses every export.
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	defer broken.Close()
	srv.SetLocalEndpoint(broken.URL)
	writeHistoryTranscript(t, "sess-1", 2, time.Now().Add(-2*time.Hour))

	run := waitForTerminalRun(t, srv, startImport(t, srv, `{"agent":"claude-code"}`))
	require.Equal(t, importStatusFailed, run.Status)
	assert.Equal(t, 2, run.Failed)
	assert.Zero(t, run.Imported)
	assert.NotEmpty(t, run.Error)

	var got struct {
		Offers []historyOffer `json:"offers"`
	}
	require.Equal(t, http.StatusOK, getJSON(t, srv, "/api/v1/history/offer", &got))
	shown := false
	for _, o := range got.Offers {
		if o.Agent == "claude-code" {
			shown = o.Show
		}
	}
	assert.True(t, shown, "a failed import answered the offer, so the banner never comes back")
}

// TestHistoryImportKeepsTheOfferWhenNothingIsSelected covers a run whose
// source paths discovery no longer finds. It imports nothing, so it answers
// nothing, and the one-time offer has to survive it.
func TestHistoryImportKeepsTheOfferWhenNothingIsSelected(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	writeHistoryTranscript(t, "sess-1", 2, time.Now().Add(-2*time.Hour))

	body := `{"agent":"claude-code","source_paths":["/elsewhere/sess-gone.jsonl"]}`
	run := waitForTerminalRun(t, srv, startImport(t, srv, body))
	require.Equal(t, importStatusFailed, run.Status)
	assert.Equal(t, 1, run.Missing)
	assert.NotEmpty(t, run.Warnings)
	assert.Zero(t, run.Selected)
	assert.Zero(t, run.Imported)

	var got struct {
		Offers []historyOffer `json:"offers"`
	}
	require.Equal(t, http.StatusOK, getJSON(t, srv, "/api/v1/history/offer", &got))
	shown := false
	for _, o := range got.Offers {
		if o.Agent == "claude-code" {
			shown = o.Show
		}
	}
	assert.True(t, shown, "an import that selected nothing answered the offer, so the banner never comes back")
}

func TestHistoryPlanIsMetadataOnly(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newTestServer(t)
	writeHistoryTranscript(t, "sess-1", 3, time.Now().Add(-2*time.Hour))

	var plan struct {
		Agent    string               `json:"agent"`
		Since    string               `json:"since"`
		Sessions []historySessionJSON `json:"sessions"`
		Skipped  []map[string]any     `json:"skipped"`
		Warnings []string             `json:"warnings"`
	}
	require.Equal(t, http.StatusOK, getJSON(t, srv, "/api/v1/history/plan?agent=claude-code", &plan))
	require.Len(t, plan.Sessions, 1)
	sess := plan.Sessions[0]
	assert.Equal(t, "sess-1", sess.SessionID)
	assert.Equal(t, "sess-1", sess.Title, "the title must be the session ID, never prompt text")
	assert.Equal(t, "/work/repo", sess.Workspace)
	assert.Equal(t, 3, sess.TurnCount)

	// Nothing in the response may echo transcript content.
	req := newLocalRequest(http.MethodGet, "/api/v1/history/plan?agent=claude-code", nil)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	for _, forbidden := range []string{"question 0", "answer 0"} {
		assert.NotContains(t, rr.Body.String(), forbidden)
	}
}

// TestHistoryPlanDefaultsToNinetyDays pins the lower bound the viewer opens
// with, which is also what keeps a first import from filling a linear-scan
// store with every turn ever recorded.
func TestHistoryPlanDefaultsToNinetyDays(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newTestServer(t)
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	srv.now = func() time.Time { return now }
	writeHistoryTranscript(t, "sess-old", 2, now.Add(-120*24*time.Hour))
	writeHistoryTranscript(t, "sess-new", 2, now.Add(-2*24*time.Hour))

	var plan struct {
		Since    string               `json:"since"`
		Sessions []historySessionJSON `json:"sessions"`
		Skipped  []map[string]any     `json:"skipped"`
	}
	require.Equal(t, http.StatusOK, getJSON(t, srv, "/api/v1/history/plan?agent=claude-code", &plan))
	assert.Equal(t, now.Add(-history.DefaultSinceWindow).Format(time.RFC3339), plan.Since)
	require.Len(t, plan.Sessions, 1)
	assert.Equal(t, "sess-new", plan.Sessions[0].SessionID)
	require.Len(t, plan.Skipped, 1)
	assert.Equal(t, string(history.SkipOutOfRange), plan.Skipped[0]["reason"])

	// An explicit lower bound overrides the default.
	plan.Sessions = nil
	path := "/api/v1/history/plan?agent=claude-code&since=" + now.Add(-200*24*time.Hour).Format(time.RFC3339)
	require.Equal(t, http.StatusOK, getJSON(t, srv, path, &plan))
	assert.Len(t, plan.Sessions, 2)
}

func writeHistoryOpenCodeV2(t *testing.T, opts ...sessiondbtest.Option) *sessiondbtest.Builder {
	t.Helper()
	db := sessiondbtest.New(t, append(opts, sessiondbtest.WithSessionV2())...)
	t.Setenv("OPENCODE_DB", db.Path)
	at := time.Now().Add(-2 * time.Hour).UnixMilli()
	db.AddSessionV2("v2-private", "private-v2-title", "/work/repo", at, at+1000)
	db.AddV2Message("v2-user", "v2-private", "user", 0, at, at,
		`{"text":"private-v2-prompt","metadata":{"secret":"private-v2-metadata"}}`)
	db.AddV2Message("v2-assistant", "v2-private", "assistant", 1, at, at+1000,
		fmt.Sprintf(`{"time":{"created":%d,"completed":%d},"model":{"id":"test-model","providerID":"test-provider"},"content":[{"type":"text","text":"private-v2-answer"},{"type":"tool","id":"call","name":"test-tool","state":{"status":"completed","input":{},"content":[{"type":"text","text":"private-v2-tool-result"}]}}],"metadata":{"secret":"private-v2-metadata"}}`, at, at+1000))
	return db
}

func TestHistoryOpenCodeV2PlanPrivacy(t *testing.T) {
	tests := []struct {
		name    string
		mixed   bool
		claimed bool
	}{
		{name: "native"},
		{name: "completed migration", mixed: true},
		{name: "durable claim", claimed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir := isolateHistoryState(t)
			srv, _ := newTestServer(t)
			opts := []sessiondbtest.Option{sessiondbtest.WithoutV1()}
			if tt.mixed {
				opts = []sessiondbtest.Option{sessiondbtest.WithMigrationState()}
			}
			db := writeHistoryOpenCodeV2(t, opts...)
			if tt.mixed {
				db.AddSession("legacy-only", "", "private-legacy-title", "/work/repo", 1, 2)
				db.SetMigrationState(`{"phase":"completed"}`)
			}
			if tt.claimed {
				claim := time.Now().Add(-24 * time.Hour).UnixMilli()
				db.SetV2Claim("v2-private", &claim)
			}

			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, newLocalRequest(http.MethodGet, "/api/v1/history/plan?agent=opencode", nil))
			require.Equal(t, http.StatusOK, rr.Code)
			var plan struct {
				Sessions []historySessionJSON `json:"sessions"`
				Skipped  []map[string]any     `json:"skipped"`
				Warnings []string             `json:"warnings"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &plan))
			require.Empty(t, plan.Warnings)
			if tt.claimed {
				require.Empty(t, plan.Sessions)
				require.Len(t, plan.Skipped, 1)
				assert.Equal(t, string(history.SkipActiveSession), plan.Skipped[0]["reason"])
			} else {
				require.Len(t, plan.Sessions, 1)
				assert.Equal(t, "v2-private", plan.Sessions[0].Title)
				assert.Equal(t, db.Path, plan.Sessions[0].SourcePath)
				assert.Equal(t, 1, plan.Sessions[0].TurnCount)
			}
			for _, secret := range []string{"private-v2-title", "private-v2-prompt", "private-v2-answer", "private-v2-tool-result", "private-v2-metadata", "private-legacy-title"} {
				assert.NotContains(t, rr.Body.String(), secret)
			}
			assert.Empty(t, srv.historyEndpoint())
			_, err := os.Stat(filepath.Join(stateDir, "agento11y", "history"))
			assert.True(t, os.IsNotExist(err), "plan created history state: %v", err)
			detail, err := srv.storage.ConversationDetail("v2-private")
			require.NoError(t, err)
			assert.Nil(t, detail)
		})
	}
}

func TestHistoryOpenCodeV2SourceChanges(t *testing.T) {
	tests := []struct {
		name        string
		change      func(*testing.T, *sessiondbtest.Builder)
		warning     string
		wantMissing int
		wantFailed  int
		wantRead    bool
		allSources  bool
	}{
		{
			name: "unsupported",
			change: func(t *testing.T, db *sessiondbtest.Builder) {
				_, err := db.DB.Exec(`alter table session_message drop column seq`)
				require.NoError(t, err)
			},
			warning: "missing column seq", wantMissing: 1,
		},
		{
			name: "migrating",
			change: func(_ *testing.T, db *sessiondbtest.Builder) {
				db.SetMigrationState(`{"phase":"sessions","cursor":"private-migration-cursor"}`)
			},
			warning: "migration is in progress", wantMissing: 1,
		},
		{
			name: "deleted session with retained legacy",
			change: func(t *testing.T, db *sessiondbtest.Builder) {
				_, err := db.DB.Exec(`delete from session_v2`)
				require.NoError(t, err)
			},
			warning: "no longer available or eligible", wantMissing: 1,
		},
		{
			name: "unavailable database",
			change: func(t *testing.T, db *sessiondbtest.Builder) {
				require.NoError(t, db.DB.Close())
				require.NoError(t, os.Remove(db.Path))
			},
			warning: "no longer available or eligible", wantMissing: 1,
		},
		{
			name: "new execution claim",
			change: func(_ *testing.T, db *sessiondbtest.Builder) {
				claim := time.Now().Add(-24 * time.Hour).UnixMilli()
				db.SetV2Claim("v2-private", &claim)
			},
			warning: "no longer available or eligible", wantMissing: 1,
		},
		{
			name: "read failure",
			change: func(t *testing.T, db *sessiondbtest.Builder) {
				_, err := db.DB.Exec(`update session_message set data = '{"text":{"secret":"private-malformed-payload"}}' where type = 'user'`)
				require.NoError(t, err)
			},
			warning: "invalid JSON projection", wantFailed: 1, wantRead: true,
		},
		{
			name: "discovery and read warnings",
			change: func(t *testing.T, db *sessiondbtest.Builder) {
				_, err := db.DB.Exec(`update session_message set data = '{"text":{"secret":"private-malformed-payload"}}' where type = 'user'`)
				require.NoError(t, err)
				other := sessiondbtest.New(t, sessiondbtest.WithoutV1(), sessiondbtest.WithSessionV2(), sessiondbtest.WithoutColumn("session_message", "seq"))
				t.Setenv("XDG_DATA_HOME", t.TempDir())
				root := filepath.Join(os.Getenv("XDG_DATA_HOME"), "opencode")
				require.NoError(t, os.MkdirAll(root, 0o700))
				require.NoError(t, other.DB.Close())
				require.NoError(t, os.Rename(other.Path, filepath.Join(root, "opencode-unsupported.db")))
			},
			warning: "missing column seq", wantFailed: 1, wantRead: true,
		},
		{
			name: "unsupported with implicit selection",
			change: func(t *testing.T, db *sessiondbtest.Builder) {
				_, err := db.DB.Exec(`alter table session_message drop column seq`)
				require.NoError(t, err)
			},
			warning: "missing column seq", allSources: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateHistoryState(t)
			srv, ts := newHistoryServer(t)
			db := writeHistoryOpenCodeV2(t, sessiondbtest.WithMigrationState())
			db.AddSession("legacy-only", "", "private-legacy-title", "/work/repo", 1, 2)
			db.SetMigrationState(`{"phase":"completed"}`)
			var plan struct {
				Sessions []historySessionJSON `json:"sessions"`
			}
			require.Equal(t, http.StatusOK, getJSON(t, srv, "/api/v1/history/plan?agent=opencode", &plan))
			require.Len(t, plan.Sessions, 1)
			tt.change(t, db)

			logs, err := os.CreateTemp(t.TempDir(), "import-log")
			require.NoError(t, err)
			t.Cleanup(func() { _ = logs.Close() })
			srv.logger.SetOutput(logs)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			stream := openEventStream(t, ctx, ts.URL)
			defer stream.close()
			require.NoError(t, stream.waitForComment(2*time.Second))
			body := fmt.Sprintf(`{"agent":"opencode","source_paths":[%q]}`, plan.Sessions[0].SourcePath)
			if tt.allSources {
				body = `{"agent":"opencode"}`
			}
			runID := startImport(t, srv, body)
			run := waitForTerminalRun(t, srv, runID)
			require.Equal(t, importStatusFailed, run.Status)
			assert.Equal(t, tt.wantMissing, run.Missing)
			assert.Equal(t, tt.wantFailed, run.Failed)
			assert.Zero(t, run.Imported)
			assert.NotEmpty(t, run.Error)
			assert.Contains(t, strings.Join(run.Warnings, "\n"), tt.warning)
			if tt.wantRead {
				assert.Equal(t, 1, run.Selected)
				assert.Contains(t, strings.Join(run.Warnings, "\n"), "invalid JSON projection")
			} else {
				assert.Zero(t, run.Selected)
			}

			var status ImportRun
			require.Equal(t, http.StatusOK, getJSON(t, srv, "/api/v1/history/runs/"+runID, &status))
			assert.Equal(t, run, status)
			for {
				event, err := stream.nextEvent(5 * time.Second)
				require.NoError(t, err)
				if event.Import != nil && event.Import.terminal() {
					assert.Equal(t, run, *event.Import)
					break
				}
			}
			logged, err := os.ReadFile(logs.Name())
			require.NoError(t, err)
			for _, warning := range run.Warnings {
				assert.Contains(t, string(logged), warning)
			}
			raw, err := json.Marshal(status)
			require.NoError(t, err)
			for _, secret := range []string{"private-v2-title", "private-v2-prompt", "private-v2-answer", "private-v2-tool-result", "private-v2-metadata", "private-legacy-title", "private-migration-cursor", "private-malformed-payload"} {
				assert.NotContains(t, string(raw), secret)
				assert.NotContains(t, string(logged), secret)
			}
			show, err := history.ShouldOfferPrompt(history.AgentOpenCode)
			require.NoError(t, err)
			assert.True(t, show)
			for _, id := range []string{"v2-private", "legacy-only"} {
				detail, err := srv.storage.ConversationDetail(id)
				require.NoError(t, err)
				assert.Nil(t, detail)
			}
		})
	}
}

func TestHistoryOpenCodeV2RejectsUndiscoveredPath(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	discovered := writeHistoryOpenCodeV2(t, sessiondbtest.WithoutV1())
	other := writeHistoryOpenCodeV2(t, sessiondbtest.WithoutV1())
	t.Setenv("OPENCODE_DB", discovered.Path)

	body := fmt.Sprintf(`{"agent":"opencode","source_paths":[%q]}`, other.Path)
	run := waitForTerminalRun(t, srv, startImport(t, srv, body))
	assert.Equal(t, importStatusFailed, run.Status)
	assert.Equal(t, 1, run.Discovered)
	assert.Equal(t, 1, run.Missing)
	assert.Zero(t, run.Selected)
	assert.Zero(t, run.Imported)
	detail, err := srv.storage.ConversationDetail("v2-private")
	require.NoError(t, err)
	assert.Nil(t, detail)
}

func TestHistoryImportWarningSnapshots(t *testing.T) {
	srv, _ := newTestServer(t)
	run := ImportRun{RunID: "warnings", Status: importStatusRunning, Warnings: []string{"original"}}
	require.NoError(t, srv.startImportRun(run, func() {}, func() {}))
	run.Warnings[0] = "changed input"
	first, ok := srv.importRunState(run.RunID)
	require.True(t, ok)
	require.Equal(t, []string{"original"}, first.Warnings)
	first.Warnings[0] = "changed status"
	updated, ok := srv.applyImportRun(run.RunID, func(r *ImportRun) { r.Warnings[0] = "updated" })
	require.True(t, ok)
	updated.Warnings[0] = "changed update"
	last, ok := srv.importRunState(run.RunID)
	require.True(t, ok)
	assert.Equal(t, []string{"updated"}, last.Warnings)
	assert.Equal(t, []string{"changed status"}, first.Warnings)
}

func TestHistoryPlanRejectsBadInput(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newTestServer(t)
	tests := []struct {
		name string
		path string
	}{
		{name: "unknown agent", path: "/api/v1/history/plan?agent=aider"},
		{name: "bad since", path: "/api/v1/history/plan?agent=claude-code&since=yesterday"},
		{name: "bad max_sessions", path: "/api/v1/history/plan?agent=claude-code&max_sessions=-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, http.StatusBadRequest, getJSON(t, srv, tt.path, nil))
		})
	}
}

// writeHistoryCodexRollout writes a one-turn Codex rollout under the isolated
// HOME and returns its path.
func writeHistoryCodexRollout(t *testing.T, sessionID string, lastActivity time.Time) string {
	t.Helper()
	record := func(at time.Time, typ string, payload map[string]any) string {
		data, err := json.Marshal(map[string]any{"timestamp": at.UTC().Format(time.RFC3339), "type": typ, "payload": payload})
		require.NoError(t, err)
		return string(data) + "\n"
	}
	start := lastActivity.Add(-time.Minute)
	body := record(start, "session_meta", map[string]any{"id": sessionID, "cwd": "/work/repo"}) +
		record(start, "turn_context", map[string]any{"turn_id": "turn-1", "cwd": "/work/repo", "model": "gpt-5.5"}) +
		record(start.Add(time.Second), "event_msg", map[string]any{"type": "user_message", "message": "run the tests"}) +
		record(lastActivity, "response_item", map[string]any{
			"type": "message", "role": "assistant",
			"content": []map[string]any{{"type": "output_text", "text": "The tests pass."}},
		}) +
		record(lastActivity, "event_msg", map[string]any{
			"type": "token_count",
			"info": map[string]any{
				"total_token_usage": map[string]any{"input_tokens": 100, "output_tokens": 20, "total_tokens": 120},
				"last_token_usage":  map[string]any{"input_tokens": 100, "output_tokens": 20, "total_tokens": 120},
			},
		})
	day := lastActivity.UTC()
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	path := filepath.Join(home, ".codex", "sessions", day.Format("2006"), day.Format("01"), day.Format("02"),
		"rollout-"+day.Format("2006-01-02T15-04-05")+"-"+sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	require.NoError(t, os.Chtimes(path, lastActivity, lastActivity))
	return path
}

func historyOffersByAgent(t *testing.T, srv *Server) map[string]historyOffer {
	t.Helper()
	var got struct {
		Offers []historyOffer `json:"offers"`
	}
	require.Equal(t, http.StatusOK, getJSON(t, srv, "/api/v1/history/offer", &got))
	out := make(map[string]historyOffer, len(got.Offers))
	for _, o := range got.Offers {
		out[o.Agent] = o
	}
	return out
}

func TestHistoryPlanWithoutAnAgentCoversEveryAgent(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newTestServer(t)
	writeHistoryTranscript(t, "sess-claude", 2, time.Now().Add(-3*time.Hour))
	writeHistoryCodexRollout(t, "sess-codex", time.Now().Add(-2*time.Hour))

	var got struct {
		Agent  string             `json:"agent"`
		Agents []historyPlanAgent `json:"agents"`
		Since  string             `json:"since"`
		Items  []struct {
			Agent     string `json:"agent"`
			SessionID string `json:"session_id"`
		} `json:"sessions"`
	}
	require.Equal(t, http.StatusOK, getJSON(t, srv, "/api/v1/history/plan", &got))
	assert.Empty(t, got.Agent, "a plan over every agent names none")
	assert.NotEmpty(t, got.Since)

	require.Len(t, got.Agents, len(history.Specs()), "every registered agent gets an entry, even one with nothing found")
	byAgent := map[string]historyPlanAgent{}
	for _, a := range got.Agents {
		byAgent[a.Agent] = a
	}
	assert.Equal(t, 1, byAgent["claude-code"].Sessions)
	assert.Equal(t, 2, byAgent["claude-code"].Turns)
	assert.Equal(t, "Claude Code", byAgent["claude-code"].DisplayName)
	assert.Equal(t, 1, byAgent["codex"].Sessions)
	assert.NotNil(t, byAgent["codex"].Warnings, "warnings must encode as a list, not null")
	assert.Empty(t, byAgent["codex"].Warnings)

	require.Len(t, got.Items, 2)
	assert.Equal(t, "codex", got.Items[0].Agent, "sessions are most recent first across agents")
	assert.Equal(t, "sess-codex", got.Items[0].SessionID)
	assert.Equal(t, "claude-code", got.Items[1].Agent)
}

func TestHistoryImportWithoutAnAgentImportsEveryAgent(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	writeHistoryTranscript(t, "sess-claude", 2, time.Now().Add(-3*time.Hour))
	writeHistoryCodexRollout(t, "sess-codex", time.Now().Add(-2*time.Hour))

	run := waitForTerminalRun(t, srv, startImport(t, srv, `{}`))
	require.Equal(t, importStatusCompleted, run.Status, "error: %s, warnings: %v", run.Error, run.Warnings)
	assert.Empty(t, run.Agent)
	assert.Empty(t, run.CurrentAgent, "a finished run is importing no agent")
	assert.Equal(t, 2, run.Selected)
	assert.Equal(t, 2, run.Sessions)
	assert.Equal(t, 3, run.Imported)
	assert.Zero(t, run.Failed)

	require.Len(t, run.Agents, len(history.Specs()))
	byAgent := map[string]ImportAgentRun{}
	for _, a := range run.Agents {
		byAgent[a.Agent] = a
	}
	assert.Equal(t, ImportAgentRun{Agent: "claude-code", DisplayName: "Claude Code", Selected: 1, Sessions: 1, Imported: 2}, byAgent["claude-code"])
	assert.Equal(t, 1, byAgent["codex"].Imported)
	assert.Equal(t, 1, byAgent["codex"].Sessions)

	detail, err := srv.storage.ConversationDetail("sess-claude")
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Len(t, detail.Generations, 2)

	offers := historyOffersByAgent(t, srv)
	assert.False(t, offers["claude-code"].Show, "the import answered the Claude Code offer")
	assert.False(t, offers["codex"].Show, "the import answered the Codex offer")

	rerun := waitForTerminalRun(t, srv, startImport(t, srv, `{}`))
	require.Equal(t, importStatusCompleted, rerun.Status)
	assert.Zero(t, rerun.Imported)
	assert.Equal(t, 3, rerun.Skipped, "each agent's ledger skips what it already imported")
}

func TestHistoryImportOfNamedAgentsLeavesTheOthers(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	writeHistoryTranscript(t, "sess-claude", 2, time.Now().Add(-3*time.Hour))
	writeHistoryCodexRollout(t, "sess-codex", time.Now().Add(-2*time.Hour))

	run := waitForTerminalRun(t, srv, startImport(t, srv, `{"agents":["codex","codex"]}`))
	require.Equal(t, importStatusCompleted, run.Status, "error: %s, warnings: %v", run.Error, run.Warnings)
	require.Len(t, run.Agents, 1, "an agent named twice is imported once")
	assert.Equal(t, "codex", run.Agents[0].Agent)
	assert.Equal(t, "codex", run.Agent, "a run over one agent names it")
	assert.Equal(t, 1, run.Imported)

	detail, err := srv.storage.ConversationDetail("sess-claude")
	require.NoError(t, err)
	assert.Nil(t, detail, "an agent the request did not name must not be imported")

	offers := historyOffersByAgent(t, srv)
	assert.True(t, offers["claude-code"].Show, "the Claude Code offer must survive an import of Codex")
	assert.False(t, offers["codex"].Show)
}

func TestHistoryImportRejectsAnUnknownAgentInTheList(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	resp := post(t, srv, "/api/v1/history:import", "application/json", `{"agents":["codex","aider"]}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	resp.Body.Close()

	srv.importMu.Lock()
	runs := len(srv.importRuns)
	srv.importMu.Unlock()
	assert.Zero(t, runs, "a rejected import must not register a run")
}

func TestHistoryImportRunsAsynchronously(t *testing.T) {
	type sessionFixture struct {
		id           string
		turns        int
		lastActivity time.Duration
	}
	tests := []struct {
		name        string
		since       time.Duration
		sessions    []sessionFixture
		want        map[string]int
		notImported []string
	}{
		{
			name: "default bound",
			sessions: []sessionFixture{
				{id: "sess-before-default", turns: 2, lastActivity: -120 * 24 * time.Hour},
				{id: "sess-default", turns: 3, lastActivity: -2 * time.Hour},
			},
			want:        map[string]int{"sess-default": 3},
			notImported: []string{"sess-before-default"},
		},
		{
			name:  "explicit bound",
			since: -24 * time.Hour,
			sessions: []sessionFixture{
				{id: "sess-before-bound", turns: 2, lastActivity: -25 * time.Hour},
				// The first turn predates the bound; the last follows it.
				{id: "sess-overlaps-bound", turns: 3, lastActivity: -24*time.Hour + time.Minute},
				{id: "sess-after-bound", turns: 2, lastActivity: -2 * time.Hour},
			},
			want: map[string]int{
				"sess-overlaps-bound": 3,
				"sess-after-bound":    2,
			},
			notImported: []string{"sess-before-bound"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateHistoryState(t)
			srv, _ := newHistoryServer(t)
			now := time.Now().UTC().Truncate(time.Second)
			srv.now = func() time.Time { return now }
			for _, session := range tt.sessions {
				writeHistoryTranscript(t, session.id, session.turns, now.Add(session.lastActivity))
			}

			body := `{"agent":"claude-code"}`
			if tt.since != 0 {
				body = fmt.Sprintf(`{"agent":"claude-code","since":%q}`, now.Add(tt.since).Format(time.RFC3339))
			}
			run := waitForTerminalRun(t, srv, startImport(t, srv, body))
			assert.Equal(t, importStatusCompleted, run.Status)
			assert.Equal(t, len(tt.want), run.Selected)
			assert.Zero(t, run.Failed)
			assert.NotEmpty(t, run.FinishedAt)

			wantTurns := 0
			for sessionID, turns := range tt.want {
				wantTurns += turns
				detail, err := srv.storage.ConversationDetail(sessionID)
				require.NoError(t, err)
				require.NotNil(t, detail)
				assert.Len(t, detail.Generations, turns)
			}
			assert.Equal(t, wantTurns, run.Imported)
			for _, sessionID := range tt.notImported {
				detail, err := srv.storage.ConversationDetail(sessionID)
				require.NoError(t, err)
				assert.Nil(t, detail)
			}
		})
	}
}

// A transport or listener change must not replay already imported turns.
func TestHistoryImportIsIdempotent(t *testing.T) {
	for _, tc := range []struct{ name, first, second string }{
		{name: "HTTP to implicit OTel", first: "http"},
		{name: "HTTP to explicit OTel", first: "http", second: "otel"},
		{name: "implicit OTel to HTTP", second: "http"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateHistoryState(t)
			srv, _ := newHistoryServer(t)
			t.Setenv("AGENTO11Y_PROTOCOL", tc.first)
			writeHistoryTranscript(t, "sess-1", 2, time.Now().Add(-2*time.Hour))

			first := waitForTerminalRun(t, srv, startImport(t, srv, `{"agent":"claude-code"}`))
			require.Equal(t, importStatusCompleted, first.Status)
			require.Equal(t, 2, first.Imported)

			t.Setenv("AGENTO11Y_PROTOCOL", tc.second)
			otherPort := httptest.NewServer(srv)
			t.Cleanup(otherPort.Close)
			srv.SetLocalEndpoint(otherPort.URL)
			second := waitForTerminalRun(t, srv, startImport(t, srv, `{"agent":"claude-code"}`))
			require.Equal(t, importStatusCompleted, second.Status)
			assert.Equal(t, 0, second.Imported)
			assert.Equal(t, 2, second.Skipped)

			detail, err := srv.storage.ConversationDetail("sess-1")
			require.NoError(t, err)
			assert.Len(t, detail.Generations, 2, "a skipped rerun must not add entries")
		})
	}
}

func TestHistoryImportRejectsASecondRun(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	writeHistoryTranscript(t, "sess-1", 2, time.Now().Add(-2*time.Hour))

	// Occupy the slot with a run that will not finish on its own.
	blocked := ImportRun{RunID: "blocking-run", Agent: "claude-code", Status: importStatusRunning}
	require.NoError(t, srv.startImportRun(blocked, func() {}, func() {}))

	resp := post(t, srv, "/api/v1/history:import", "application/json", `{"agent":"claude-code"}`)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	resp.Body.Close()

	state, ok := srv.importRunState("blocking-run")
	require.True(t, ok, "the active run must survive a rejected second import")
	assert.Equal(t, importStatusRunning, state.Status)
}

// TestHistoryImportRefusedAfterWaitImports covers an import requested while
// teardown waits for imports. Joining a WaitGroup that is already being waited
// on is a race, so the receiver refuses the import instead.
func TestHistoryImportRefusedAfterWaitImports(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	srv.Close()
	srv.waitImports()

	resp := post(t, srv, "/api/v1/history:import", "application/json", `{"agent":"claude-code"}`)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	resp.Body.Close()

	srv.importMu.Lock()
	runs := len(srv.importRuns)
	srv.importMu.Unlock()
	assert.Zero(t, runs, "a refused import must not register a run")
}

// TestHistoryImportMatchesSelectionAgainstFreshDiscovery covers a stale plan:
// the daemon imports the sessions discovery still finds and counts the rest as
// missing rather than opening a path the request named.
func TestHistoryImportMatchesSelectionAgainstFreshDiscovery(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	kept := writeHistoryTranscript(t, "sess-kept", 2, time.Now().Add(-2*time.Hour))
	writeHistoryTranscript(t, "sess-gone", 2, time.Now().Add(-3*time.Hour))

	body := fmt.Sprintf(`{"agent":"claude-code","source_paths":[%q,%q]}`, kept, "/elsewhere/sess-gone.jsonl")
	run := waitForTerminalRun(t, srv, startImport(t, srv, body))
	assert.Equal(t, importStatusCompleted, run.Status)
	assert.Equal(t, 1, run.Selected)
	assert.Equal(t, 1, run.Missing, "a source path discovery no longer finds must be reported, not read")
	assert.NotEmpty(t, run.Warnings)
	assert.Equal(t, 2, run.Imported)

	gone, err := srv.storage.ConversationDetail("sess-gone")
	require.NoError(t, err)
	assert.Nil(t, gone, "the unmatched session must not be imported")
}

func TestSelectHistorySessionsKeepsEverySessionFromASharedSource(t *testing.T) {
	discovered := []history.SessionPreview{
		{SessionID: "one", SourcePath: "/data/opencode.db"},
		{SessionID: "two", SourcePath: "/data/opencode.db"},
		{SessionID: "other", SourcePath: "/data/other.db"},
	}
	tests := []struct {
		name        string
		paths       []string
		wantIDs     []string
		wantMissing int
	}{
		{name: "shared source", paths: []string{"/data/opencode.db"}, wantIDs: []string{"one", "two"}},
		{name: "missing source", paths: []string{"/data/opencode.db", "/data/gone.db"}, wantIDs: []string{"one", "two"}, wantMissing: 1},
		{name: "duplicate source", paths: []string{"/data/opencode.db", "/data/opencode.db"}, wantIDs: []string{"one", "two"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			selected, missing := selectHistorySessions(discovered, tc.paths)
			gotIDs := make([]string, len(selected))
			for i, sess := range selected {
				gotIDs[i] = sess.SessionID
			}
			assert.Equal(t, tc.wantIDs, gotIDs)
			assert.Equal(t, tc.wantMissing, missing)
		})
	}
}

func TestHistoryImportPublishesProgressOverSSE(t *testing.T) {
	isolateHistoryState(t)
	srv, ts := newHistoryServer(t)
	writeHistoryTranscript(t, "sess-1", 3, time.Now().Add(-2*time.Hour))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream := openEventStream(t, ctx, ts.URL)
	defer stream.close()
	require.NoError(t, stream.waitForComment(2*time.Second))

	runID := startImport(t, srv, `{"agent":"claude-code"}`)

	var last *ImportRun
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := stream.nextEvent(5 * time.Second)
		require.NoError(t, err)
		if ev.Import == nil {
			continue
		}
		assert.Equal(t, runID, ev.Import.RunID)
		last = ev.Import
		if ev.Import.Status == importStatusCompleted || ev.Import.Status == importStatusFailed {
			break
		}
	}
	require.NotNil(t, last, "no import event arrived on the stream")
	assert.Equal(t, importStatusCompleted, last.Status)
	assert.Equal(t, 3, last.Imported)
}

func TestHistoryImportCancelKeepsPartialProgress(t *testing.T) {
	isolateHistoryState(t)
	srv, ts := newHistoryServer(t)
	// An in-process import of a small fixture finishes in milliseconds, so the
	// cancel would race the run. Exporting through a delaying proxy makes each
	// batch take long enough for the cancel to arrive mid-run; the proxy is
	// otherwise transparent, marker header included. Turns are spread over
	// many sessions because a batch is confirmed per session, so a single
	// session would be one request however many turns it holds.
	srv.SetLocalEndpoint(newSlowIngestProxy(t, ts.URL, 30*time.Millisecond))
	const (
		sessions     = 20
		turnsEach    = 2
		expectedRuns = sessions * turnsEach
	)
	for i := range sessions {
		writeHistoryTranscript(t, fmt.Sprintf("sess-%02d", i), turnsEach, time.Now().Add(-2*time.Hour))
	}

	runID := startImport(t, srv, `{"agent":"claude-code"}`)
	// Cancel as soon as the run reports its first exported turn, so it stops
	// with sessions still to go.
	waitFor(t, 10*time.Second, func() bool {
		run, ok := srv.importRunState(runID)
		return ok && run.Imported > 0
	})
	resp := post(t, srv, "/api/v1/history/runs/"+runID+":cancel", "application/json", "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	resp.Body.Close()

	run := waitForTerminalRun(t, srv, runID)
	require.Equal(t, importStatusCancelled, run.Status)
	assert.Positive(t, run.Imported, "a cancelled run keeps the turns it already exported")
	require.Less(t, run.Imported, expectedRuns, "the cancel arrived after the run had finished")

	// A rerun resumes: the ledger already holds the exported turns, so they
	// come back as skipped rather than as duplicates.
	rerun := waitForTerminalRun(t, srv, startImport(t, srv, `{"agent":"claude-code"}`))
	require.Equal(t, importStatusCompleted, rerun.Status)
	assert.Equal(t, run.Imported, rerun.Skipped)
	assert.Equal(t, expectedRuns, rerun.Imported+rerun.Skipped)

	for i := range sessions {
		detail, err := srv.storage.ConversationDetail(fmt.Sprintf("sess-%02d", i))
		require.NoError(t, err)
		assert.Len(t, detail.Generations, turnsEach, "one entry per source turn after a cancel and a rerun")
	}
}

func TestHistoryRunStatusUnknownRun(t *testing.T) {
	srv, _ := newTestServer(t)
	assert.Equal(t, http.StatusNotFound, getJSON(t, srv, "/api/v1/history/runs/nope", nil))

	resp := post(t, srv, "/api/v1/history/runs/nope:cancel", "application/json", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp.Body.Close()
}

func TestHistoryRunListIsBounded(t *testing.T) {
	srv, _ := newTestServer(t)
	for i := range historyRunHistory + 5 {
		run := ImportRun{RunID: fmt.Sprintf("run-%d", i), Agent: "claude-code", Status: importStatusRunning}
		require.NoError(t, srv.startImportRun(run, func() {}, func() {}))
		srv.updateImportRun(run.RunID, func(r *ImportRun) { r.Status = importStatusCompleted })
	}
	srv.importMu.Lock()
	kept := len(srv.importRuns)
	srv.importMu.Unlock()
	assert.Equal(t, historyRunHistory, kept)

	_, ok := srv.importRunState("run-0")
	assert.False(t, ok, "the oldest run should have been dropped")
	_, ok = srv.importRunState(fmt.Sprintf("run-%d", historyRunHistory+4))
	assert.True(t, ok, "the newest run must be retained")
}

// TestHistoryImportNeverForwardsToCloud is the privacy guarantee. With
// forwarding enabled and credentials configured, an import must put nothing on
// the wire while the local store keeps the full content.
func TestHistoryImportNeverForwardsToCloud(t *testing.T) {
	for _, tc := range []struct{ name, protocol string }{
		{name: "implicit OTel"},
		{name: "HTTP", protocol: "http"},
		{name: "OTel", protocol: "otel"},
	} {
		t.Run(tc.name, func(t *testing.T) { testHistoryImportNeverForwardsToCloud(t, tc.protocol) })
	}
}

func testHistoryImportNeverForwardsToCloud(t *testing.T, protocol string) {
	isolateHistoryState(t)
	clearForwardEnv(t)
	t.Setenv("AGENTO11Y_PROTOCOL", protocol)
	t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", "")
	t.Setenv("AGENTO11Y_HEADERS", "Authorization=Bearer ambient-generation,X-Ambient=secret")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer ambient-otlp,X-Ambient=secret")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "Authorization=Bearer ambient-trace")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", "Authorization=Bearer ambient-metric")

	var cloudRequests atomic.Int64
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cloudRequests.Add(1)
		t.Errorf("the fake Cloud endpoint received %s %s during an import", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer cloud.Close()
	// A local import must derive the daemon's /otlp destination rather than
	// inherit any Cloud collector, even the per-signal SDK settings.
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", cloud.URL+"/otlp")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", cloud.URL+"/ambient")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", cloud.URL+"/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", cloud.URL+"/v1/metrics")

	configPath := writeConfigEnvFile(t, map[string]string{
		"AGENTO11Y_LOCAL_FORWARD":               "true",
		"AGENTO11Y_ENDPOINT":                    cloud.URL,
		"AGENTO11Y_AUTH_TENANT_ID":              "12345",
		"AGENTO11Y_AUTH_TOKEN":                  "glc_forwarding_token",
		"AGENTO11Y_CONTENT_CAPTURE_MODE":        "full",
		"AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT": cloud.URL + "/otlp",
	})
	storage, err := NewStorage(filepath.Join(t.TempDir(), "local"))
	require.NoError(t, err)
	srv := NewServer(storage, nil, configPath)
	t.Cleanup(srv.Close)
	var traces, generationHTTP atomic.Int64
	var metricNames sync.Map
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			assert.Empty(t, r.Header.Get("Authorization"), "local history must replace Cloud authorization")
			assert.Empty(t, r.Header.Get("X-Ambient"))
			assert.Equal(t, "1", r.Header.Get(ForwardMarkerHeader))
			switch r.URL.Path {
			case "/otlp/v1/traces":
				traces.Add(1)
			case "/otlp/v1/metrics":
				reader := io.Reader(r.Body)
				if r.Header.Get("Content-Encoding") == "gzip" {
					gz, err := gzip.NewReader(reader)
					if !assert.NoError(t, err) {
						return
					}
					defer gz.Close()
					reader = gz
				}
				body, err := io.ReadAll(reader)
				if !assert.NoError(t, err) {
					return
				}
				var request colmetric.ExportMetricsServiceRequest
				if !assert.NoError(t, proto.Unmarshal(body, &request)) {
					return
				}
				for _, resource := range request.ResourceMetrics {
					for _, scope := range resource.ScopeMetrics {
						for _, metric := range scope.Metrics {
							metricNames.Store(metric.Name, true)
						}
					}
				}
				r.Body = io.NopCloser(strings.NewReader(string(body)))
				r.Header.Del("Content-Encoding")
			case "/api/v1/generations:export":
				generationHTTP.Add(1)
			}
		}
		srv.ServeHTTP(w, r)
	}))
	defer ts.Close()
	srv.SetLocalEndpoint(ts.URL)

	// The daemon must be forwarding, or this test would pass for the wrong
	// reason.
	fwd, err := srv.forward.resolve()
	require.NoError(t, err)
	require.True(t, fwd.enabled, "forwarding is off, so this test proves nothing")

	writeHistoryTranscript(t, "sess-private", 3, time.Now().Add(-2*time.Hour))
	writeHistoryOpenCodeV2(t, sessiondbtest.WithoutV1())
	v2run := waitForTerminalRun(t, srv, startImport(t, srv, `{"agent":"opencode"}`))
	require.Equal(t, importStatusCompleted, v2run.Status)
	require.Equal(t, 1, v2run.Imported)
	require.Empty(t, v2run.Warnings)

	run := waitForTerminalRun(t, srv, startImport(t, srv, `{"agent":"claude-code"}`))
	require.Equal(t, importStatusCompleted, run.Status)
	require.Equal(t, 3, run.Imported)

	// Forwarding is asynchronous, so give a leaked request time to arrive.
	time.Sleep(300 * time.Millisecond)
	assert.Zero(t, cloudRequests.Load(), "an import must send nothing to Grafana Cloud")

	detail, err := storage.ConversationDetail("sess-private")
	require.NoError(t, err)
	require.Len(t, detail.Generations, 3)
	raw, err := json.Marshal(detail)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "answer 0", "the local store must keep the full imported content")

	v2detail, err := storage.ConversationDetail("v2-private")
	require.NoError(t, err)
	require.NotNil(t, v2detail)
	require.Len(t, v2detail.Generations, 1)
	raw, err = json.Marshal(v2detail)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "private-v2-answer")
	assert.Contains(t, string(raw), "private-v2-prompt")
	assert.Positive(t, traces.Load(), "the SDK must send traces with the no-forward header")
	// Operational metrics may still be sent, but backfilled usage must not
	// appear as live usage at import time.
	for _, name := range []string{
		"gen_ai.client.token.usage",
		"gen_ai.client.operation.duration",
		"gen_ai.client.tool_calls_per_operation",
	} {
		_, recorded := metricNames.Load(name)
		assert.False(t, recorded, "history recorded live metric %s", name)
	}
	if protocol != "http" {
		assert.Zero(t, generationHTTP.Load(), "OTel must not also export HTTP generations")
	} else {
		assert.Positive(t, generationHTTP.Load())
	}
}

// TestHistoryImportReadsTheServerEnvironment covers a server whose settings
// come from useEnv: the import takes its transport from there, not from the
// process environment.
func TestHistoryImportReadsTheServerEnvironment(t *testing.T) {
	isolateHistoryState(t)
	clearForwardEnv(t)
	srv, _ := newTestServer(t)
	srv.useEnv(map[string]string{
		"AGENTO11Y_PROTOCOL":                     "otel",
		"SIGIL_PROTOCOL":                         "otel",
		"AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES": "true",
	})
	var traces, generationHTTP atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/otlp/v1/traces":
			traces.Add(1)
		case "/api/v1/generations:export":
			generationHTTP.Add(1)
		}
		srv.ServeHTTP(w, r)
	}))
	defer ts.Close()
	srv.SetLocalEndpoint(ts.URL)
	writeHistoryTranscript(t, "sess-env", 2, time.Now().Add(-2*time.Hour))

	run := waitForTerminalRun(t, srv, startImport(t, srv, `{"agent":"claude-code"}`))
	require.Equal(t, importStatusCompleted, run.Status, run.Error)
	require.Equal(t, 2, run.Imported)
	assert.Positive(t, traces.Load(), "the import must export over OTLP")
	assert.Zero(t, generationHTTP.Load(), "the import must not export HTTP generations")
}

// TestHistoryImportRecreatesTheConversationsDirectory covers the store
// recovering from its directory being removed while the daemon runs.
func TestHistoryImportRecreatesTheConversationsDirectory(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	writeHistoryTranscript(t, "sess-1", 2, time.Now().Add(-2*time.Hour))

	require.NoError(t, os.RemoveAll(filepath.Join(srv.storage.Dir(), ConversationsDir)))

	run := waitForTerminalRun(t, srv, startImport(t, srv, `{"agent":"claude-code"}`))
	require.Equal(t, importStatusCompleted, run.Status)
	assert.Equal(t, 2, run.Imported)

	detail, err := srv.storage.ConversationDetail("sess-1")
	require.NoError(t, err)
	assert.Len(t, detail.Generations, 2)
}

// startImport posts an import request and returns the run ID.
func startImport(t *testing.T, s *Server, body string) string {
	t.Helper()
	resp := post(t, s, "/api/v1/history:import", "application/json", body)
	defer resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	var got struct {
		RunID  string `json:"run_id"`
		Status string `json:"status"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
	require.NotEmpty(t, got.RunID)
	assert.Equal(t, importStatusPending, got.Status)
	return got.RunID
}

func waitForTerminalRun(t *testing.T, s *Server, runID string) ImportRun {
	t.Helper()
	var run ImportRun
	waitFor(t, 30*time.Second, func() bool {
		state, ok := s.importRunState(runID)
		if !ok {
			return false
		}
		run = state
		return state.terminal()
	})
	return run
}

// newSlowIngestProxy returns the URL of a reverse proxy in front of target
// that delays every request by delay.
func newSlowIngestProxy(t *testing.T, target string, delay time.Duration) string {
	t.Helper()
	u, err := url.Parse(target)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(u)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}
