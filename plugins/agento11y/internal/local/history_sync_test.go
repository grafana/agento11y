package local

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/opencode/sessiondb/sessiondbtest"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
)

func TestHasLiveConversation(t *testing.T) {
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	ctx := context.Background()

	if live, err := store.HasLiveConversation(ctx, "conv-missing"); err != nil || live {
		t.Fatalf("missing conversation = (%v, %v), want (false, nil)", live, err)
	}

	writeRec := func(convID, genID string) {
		raw, err := json.Marshal(agento11y.Generation{
			ID:             genID,
			ConversationID: convID,
			AgentName:      "codex",
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rec := map[string]any{
			"received_at":     time.Now().UTC().Format(time.RFC3339Nano),
			"generation_id":   genID,
			"conversation_id": convID,
			"generation":      json.RawMessage(raw),
		}
		if err := store.Append(filepath.Join(ConversationsDir, convID+".jsonl"), rec); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	writeRec("conv-imported-only", "histgen-abc123")
	if live, err := store.HasLiveConversation(ctx, "conv-imported-only"); err != nil || live {
		t.Fatalf("histgen-only conversation = (%v, %v), want (false, nil)", live, err)
	}

	writeRec("conv-live", "live-gen-1")
	if live, err := store.HasLiveConversation(ctx, "conv-live"); err != nil || !live {
		t.Fatalf("live conversation = (%v, %v), want (true, nil)", live, err)
	}

	// Pre-cancelled context must fail promptly with context.Canceled.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if live, err := store.HasLiveConversation(cancelledCtx, "conv-live"); live || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled HasLiveConversation = (%v, %v), want (false, context.Canceled)", live, err)
	}

	// A scan/open error (e.g. a directory where a JSONL file is expected) must
	// surface an error rather than reporting non-live.
	dirPath := filepath.Join(store.Dir(), ConversationsDir, "conv-dir.jsonl")
	if err := os.MkdirAll(dirPath, 0o700); err != nil {
		t.Fatalf("mkdir dirPath: %v", err)
	}
	if live, err := store.HasLiveConversation(ctx, "conv-dir"); live || err == nil {
		t.Fatalf("directory conversation = (%v, %v), want (false, non-nil error)", live, err)
	}

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		writeRec("conv-unreadable", "live-gen-2")
		p := filepath.Join(store.Dir(), ConversationsDir, "conv-unreadable.jsonl")
		if err := os.Chmod(p, 0); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
		if live, err := store.HasLiveConversation(ctx, "conv-unreadable"); live || err == nil {
			t.Fatalf("unreadable conversation = (%v, %v), want (false, non-nil error)", live, err)
		}
	}
}

func TestHistorySyncAPI_GetPutValidation(t *testing.T) {
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.env")
	srv := NewServer(store, nil, cfgPath)
	t.Cleanup(srv.Close)

	getSync := func() HistorySyncStatus {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/api/v1/history/sync", nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status = %d, body=%q", rec.Code, rec.Body.String())
		}
		var st HistorySyncStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return st
	}

	// Default is disabled, 1h, all.
	got := getSync()
	if got.Enabled || got.Interval != "1h0m0s" || got.Agents != "all" {
		t.Fatalf("unexpected default sync status: %+v", got)
	}

	// Accept valid config and persist to config.env.
	putReq := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8765/api/v1/history/sync",
		bytes.NewBufferString(`{"enabled":true,"interval":"15m","agents":"codex,agy"}`))
	putReq.Header.Set("Content-Type", "application/json")
	putRec := httptest.NewRecorder()
	srv.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, body=%q", putRec.Code, putRec.Body.String())
	}
	var saved HistorySyncStatus
	if err := json.Unmarshal(putRec.Body.Bytes(), &saved); err != nil {
		t.Fatalf("decode saved: %v", err)
	}
	if !saved.Enabled || saved.Interval != "15m0s" || saved.Agents != "codex,agy" {
		t.Fatalf("unexpected saved status: %+v", saved)
	}

	// Reject malformed, empty, missing-enabled, short-interval, and
	// delimiter-only agents payloads, preserving the previous valid config.
	badBodies := []struct {
		name string
		body string
	}{
		{name: "empty body", body: ""},
		{name: "null body", body: "null"},
		{name: "empty object", body: `{}`},
		{name: "unknown field", body: `{"enabled":true,"agent":"codex"}`},
		{name: "null agents", body: `{"enabled":true,"agents":null}`},
		{name: "blank agents", body: `{"enabled":true,"agents":" "}`},
		{name: "interval below 5m floor", body: `{"enabled":true,"interval":"1m","agents":"all"}`},
		{name: "interval above 30d cap", body: `{"enabled":true,"interval":"2880h","agents":"all"}`},
		{name: "comma-only agents", body: `{"enabled":true,"interval":"1h","agents":","}`},
		{name: "spaced comma-only agents", body: `{"enabled":true,"interval":"1h","agents":" , "}`},
		{name: "unknown agent", body: `{"enabled":true,"interval":"1h","agents":"not-an-agent"}`},
		{name: "trailing JSON value", body: `{"enabled":false,"interval":"1h","agents":"all"}{}`},
	}
	for _, tc := range badBodies {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8765/api/v1/history/sync",
				bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("PUT %s status = %d, want 400 (body=%q)", tc.name, rec.Code, rec.Body.String())
			}
			after := getSync()
			if !after.Enabled || after.Interval != "15m0s" || after.Agents != "codex,agy" {
				t.Fatalf("rejected PUT %s clobbered previous config: %+v", tc.name, after)
			}
		})
	}

	// PUT /api/v1/config round-trip must preserve AGENTO11Y_HISTORY_SYNC_* keys.
	cfgPut := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8765/api/v1/config",
		bytes.NewBufferString(`{"settings":{"theme":"light","debug":true,"autoUpdate":true,"guards":"off"}}`))
	cfgPut.Header.Set("Content-Type", "application/json")
	cfgRec := httptest.NewRecorder()
	srv.ServeHTTP(cfgRec, cfgPut)
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/config status = %d, body=%q", cfgRec.Code, cfgRec.Body.String())
	}
	stored := dotenv.LoadDotenv(cfgPath, nil)
	if stored[historySyncEnabledKey] != "true" || stored[historySyncIntervalKey] != "15m0s" || stored[historySyncAgentsKey] != "codex,agy" {
		t.Fatalf("PUT /api/v1/config dropped history sync keys: %+v", stored)
	}
	afterCfg := getSync()
	if !afterCfg.Enabled || afterCfg.Interval != "15m0s" || afterCfg.Agents != "codex,agy" {
		t.Fatalf("sync status after PUT /api/v1/config = %+v", afterCfg)
	}

	// Invalid AGENTO11Y_HISTORY_SYNC_AGENTS in config.env must be preserved and
	// reported via last_error rather than silently normalised to "all".
	if err := os.WriteFile(cfgPath, []byte(
		"AGENTO11Y_HISTORY_SYNC_ENABLED=true\n"+
			"AGENTO11Y_HISTORY_SYNC_INTERVAL=1h\n"+
			"AGENTO11Y_HISTORY_SYNC_AGENTS=bogus-agent\n",
	), 0o600); err != nil {
		t.Fatalf("write invalid config: %v", err)
	}
	invalid := getSync()
	if invalid.Agents != "bogus-agent" {
		t.Fatalf("invalid config Agents = %q, want %q", invalid.Agents, "bogus-agent")
	}
	if len(invalid.ResolvedAgents) != 0 {
		t.Fatalf("invalid config ResolvedAgents = %v, want empty", invalid.ResolvedAgents)
	}
	if !strings.Contains(invalid.LastError, "bogus-agent") {
		t.Fatalf("invalid config LastError = %q, want validation error mentioning bogus-agent", invalid.LastError)
	}
}

func TestHistorySyncLookbackCalculation(t *testing.T) {
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		lastSuccess time.Time
		interval    time.Duration
		want        time.Duration
	}{
		{name: "first run uses 7d", lastSuccess: time.Time{}, interval: time.Hour, want: firstSyncLookbackWindow},
		{name: "steady 1h interval uses 24h floor", lastSuccess: now.Add(-time.Hour), interval: time.Hour, want: 24 * time.Hour},
		{name: "steady 24h interval uses 4x interval", lastSuccess: now.Add(-24 * time.Hour), interval: 24 * time.Hour, want: 96 * time.Hour},
		{name: "laptop sleep 10d widens to elapsed plus 1h", lastSuccess: now.Add(-10 * 24 * time.Hour), interval: time.Hour, want: 10*24*time.Hour + time.Hour},
		{name: "long sleep caps at 90d default since window", lastSuccess: now.Add(-120 * 24 * time.Hour), interval: time.Hour, want: history.DefaultSinceWindow},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := historySyncLookback(now, tc.lastSuccess, tc.interval); got != tc.want {
				t.Fatalf("historySyncLookback() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestHistorySyncTick_PreservesLookbackAcrossBusyAndSleep(t *testing.T) {
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	histRoot := filepath.Join(t.TempDir(), "projects", "proj")
	if err := os.MkdirAll(histRoot, 0o700); err != nil {
		t.Fatalf("mkdir histRoot: %v", err)
	}
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	writeCCSession(t, histRoot, "sess-1", now.Add(-1*time.Hour))

	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := os.WriteFile(cfgPath, []byte(
		"AGENTO11Y_HISTORY_SYNC_ENABLED=true\n"+
			"AGENTO11Y_HISTORY_SYNC_INTERVAL=1h\n"+
			"AGENTO11Y_HISTORY_SYNC_AGENTS=claude-code\n",
	), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	srv := NewServer(store, nil, cfgPath)
	srv.now = func() time.Time { return now }
	srv.SetLocalEndpoint("http://127.0.0.1:8765")
	t.Cleanup(func() {
		srv.Close()
		srv.waitImports()
		srv.waitBackground()
	})

	var gotSinces []time.Time
	srv.historySync.discoverOptsFn = func(_ history.AgentID, since time.Time) history.DiscoverOptions {
		gotSinces = append(gotSinces, since)
		return history.DiscoverOptions{
			Now:   srv.now,
			Roots: []string{filepath.Dir(histRoot)},
		}
	}

	// Hold the single-flight import slot so the first tick ends in skipped_busy.
	srv.importMu.Lock()
	srv.activeImport = "existing-manual-run"
	srv.importMu.Unlock()

	srv.runScheduledHistoryTick(context.Background())
	if st := srv.historySyncStatus(); st.LastStatus != "skipped_busy" {
		t.Fatalf("first tick status = %q, want skipped_busy", st.LastStatus)
	}
	if !srv.historySync.lastSuccessAt.IsZero() {
		t.Fatalf("skipped_busy advanced lastSuccessAt to %v", srv.historySync.lastSuccessAt)
	}

	// Free the slot and advance clock by 2h: because lastSuccessAt is still zero,
	// the retry still uses the full 7-day initial lookback window.
	srv.importMu.Lock()
	srv.activeImport = ""
	srv.importMu.Unlock()
	now = now.Add(2 * time.Hour)

	// Mark sess-1 live so this tick succeeds cleanly as idle and sets lastSuccessAt.
	seedLiveGeneration(t, store, "sess-1", "live-1", "claude-code")
	srv.runScheduledHistoryTick(context.Background())
	if st := srv.historySyncStatus(); st.LastStatus != "idle" {
		t.Fatalf("second tick status = %q, want idle", st.LastStatus)
	}
	wantSecondSince := now.Add(-firstSyncLookbackWindow)
	if len(gotSinces) != 2 || !gotSinces[1].Equal(wantSecondSince) {
		t.Fatalf("second tick since = %v, want %v", gotSinces, wantSecondSince)
	}

	// Simulate laptop sleep of 4 days: lookback must widen to 4d + 1h overlap.
	now = now.Add(4 * 24 * time.Hour)
	srv.runScheduledHistoryTick(context.Background())
	wantSince := now.Add(-(4*24*time.Hour + time.Hour))
	if len(gotSinces) != 3 || !gotSinces[2].Equal(wantSince) {
		t.Fatalf("post-sleep since = %v, want %v", gotSinces[2], wantSince)
	}
}

func TestHistorySyncTick_SkipsLiveAndDispatchesLocalImport(t *testing.T) {
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	seedLiveGeneration(t, store, "sess-live", "live-cc-1", "claude-code")

	histRoot := filepath.Join(t.TempDir(), "projects", "proj")
	if err := os.MkdirAll(histRoot, 0o700); err != nil {
		t.Fatalf("mkdir histRoot: %v", err)
	}
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	writeCCSession(t, histRoot, "sess-live", now.Add(-1*time.Hour))
	missedPath := writeCCSession(t, histRoot, "sess-missed", now.Add(-1*time.Hour))

	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := os.WriteFile(cfgPath, []byte(
		"AGENTO11Y_HISTORY_SYNC_ENABLED=true\n"+
			"AGENTO11Y_HISTORY_SYNC_INTERVAL=15m\n"+
			"AGENTO11Y_HISTORY_SYNC_AGENTS=claude-code\n",
	), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	srv := NewServer(store, nil, cfgPath)
	srv.now = func() time.Time { return now }
	srv.SetLocalEndpoint("http://127.0.0.1:8765")
	srv.historySync.discoverOptsFn = func(_ history.AgentID, since time.Time) history.DiscoverOptions {
		return history.DiscoverOptions{
			Now:   srv.now,
			Roots: []string{filepath.Dir(histRoot)},
		}
	}

	var mu sync.Mutex
	var gotPlans []history.ImportPlan
	var gotForwardHeader string
	done := make(chan struct{})
	srv.runPlannedImportFn = func(_ context.Context, cancel context.CancelFunc, runID string, plans []history.ImportPlan, _ int, _ history.Filter, _ bool, target history.Target) {
		defer cancel()
		mu.Lock()
		gotPlans = append([]history.ImportPlan(nil), plans...)
		gotForwardHeader = target.Headers[history.ForwardMarkerHeader]
		mu.Unlock()
		srv.updateImportRun(runID, func(r *ImportRun) { r.Status = importStatusCompleted })
		close(done)
	}
	t.Cleanup(func() {
		srv.Close()
		srv.waitImports()
		srv.waitBackground()
	})

	srv.runScheduledHistoryTick(context.Background())
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduled import did not run")
	}
	srv.waitImports()

	mu.Lock()
	defer mu.Unlock()
	if len(gotPlans) != 1 || len(gotPlans[0].Sessions) != 1 || gotPlans[0].Sessions[0].SourcePath != missedPath {
		t.Fatalf("dispatched plans = %+v, want only session at %s", gotPlans, missedPath)
	}
	if gotForwardHeader != "1" {
		t.Fatalf("ForwardMarkerHeader = %q, want \"1\" (local-only)", gotForwardHeader)
	}
	st := srv.historySyncStatus()
	if st.LastStatus != "completed" {
		t.Fatalf("unexpected sync status: %+v", st)
	}
}

func TestHistorySyncTick_OpenCodeSharedDBImportsOnlyNonLiveSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	seedLiveGeneration(t, store, "oc-live", "live-oc-1", "opencode")

	// Build a real shared opencode.db with two completed sessions.
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	db := sessiondbtest.New(t)
	created := now.Add(-2 * time.Hour).UnixMilli()
	updated := now.Add(-1 * time.Hour).UnixMilli()
	db.AddSession("oc-live", "", "Live session", "/work/live", created, updated)
	db.AddMessage("live-u1", "oc-live", created, created+1000, `{"role":"user","time":{"created":1}}`)
	db.AddPart("live-u1-p", "live-u1", "oc-live", created, created+1000, `{"type":"text","text":"hello live"}`)
	db.AddMessage("live-a1", "oc-live", created+1000, updated, `{"role":"assistant","time":{"created":2,"completed":3},"modelID":"claude-sonnet-4","providerID":"anthropic"}`)
	db.AddPart("live-a1-p", "live-a1", "oc-live", created+1000, updated, `{"type":"text","text":"reply live"}`)

	db.AddSession("oc-missed", "", "Missed session", "/work/missed", created, updated)
	db.AddMessage("missed-u1", "oc-missed", created, created+1000, `{"role":"user","time":{"created":1}}`)
	db.AddPart("missed-u1-p", "missed-u1", "oc-missed", created, created+1000, `{"type":"text","text":"hello missed"}`)
	db.AddMessage("missed-a1", "oc-missed", created+1000, updated, `{"role":"assistant","time":{"created":2,"completed":3},"modelID":"claude-sonnet-4","providerID":"anthropic"}`)
	db.AddPart("missed-a1-p", "missed-a1", "oc-missed", created+1000, updated, `{"type":"text","text":"reply missed"}`)
	old := now.Add(-1 * time.Hour)
	_ = os.Chtimes(db.Path, old, old)

	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := os.WriteFile(cfgPath, []byte(
		"AGENTO11Y_HISTORY_SYNC_ENABLED=true\n"+
			"AGENTO11Y_HISTORY_SYNC_INTERVAL=15m\n"+
			"AGENTO11Y_HISTORY_SYNC_AGENTS=opencode\n",
	), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	srv := NewServer(store, nil, cfgPath)
	srv.now = func() time.Time { return now }
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	srv.SetLocalEndpoint(ts.URL)
	srv.historySync.discoverOptsFn = func(_ history.AgentID, since time.Time) history.DiscoverOptions {
		return history.DiscoverOptions{
			Now:   srv.now,
			Roots: []string{db.Path},
		}
	}

	// Exercise the real scheduled import path (real runPlannedImport + real exporter).
	srv.runScheduledHistoryTick(context.Background())
	srv.waitImports()
	srv.Close()
	srv.waitBackground()

	// The uncaptured session must be imported into local storage.
	missedFile := filepath.Join(store.Dir(), ConversationsDir, "oc-missed.jsonl")
	missedData, err := os.ReadFile(missedFile)
	if err != nil {
		t.Fatalf("expected oc-missed conversation file to be imported: %v", err)
	}
	if !strings.Contains(string(missedData), "histgen-") {
		t.Fatalf("oc-missed file missing histgen record: %s", string(missedData))
	}

	// The live session sharing opencode.db must NOT have received any histgen turn.
	liveFile := filepath.Join(store.Dir(), ConversationsDir, "oc-live.jsonl")
	liveData, err := os.ReadFile(liveFile)
	if err != nil {
		t.Fatalf("read oc-live: %v", err)
	}
	if strings.Contains(string(liveData), "histgen-") {
		t.Fatalf("live OpenCode session was duplicated from shared opencode.db: %s", string(liveData))
	}

	st := srv.historySyncStatus()
	if st.LastStatus != "completed" {
		t.Fatalf("unexpected sync status: %+v", st)
	}
	if srv.historySync.lastSuccessAt.IsZero() {
		t.Fatal("completed scheduled import did not advance lastSuccessAt")
	}
}

func TestHistorySyncTick_CodexLinkedSubagentChecksParentLiveConversation(t *testing.T) {
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	parentID := "019a4a51-0000-7382-abb5-a9a4e8740116"
	childID := "019a4a51-1111-7382-abb5-a9a4e8740116"
	// Only the parent conversation file exists in local storage (live-captured).
	seedLiveGeneration(t, store, parentID, "live-codex-parent-1", "codex")

	root := t.TempDir()
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Hour).Format(time.RFC3339)

	parentBody := `{"timestamp":"` + ts + `","type":"session_meta","payload":{"id":"` + parentID + `","cwd":"/work/repo"}}` + "\n" +
		`{"timestamp":"` + ts + `","type":"turn_context","payload":{"turn_id":"turn-1","model":"gpt-5.5"}}` + "\n" +
		`{"timestamp":"` + ts + `","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"parent done"}]}}` + "\n"
	parentPath := filepath.Join(root, "rollout-2026-12-10T14-00-00-"+parentID+".jsonl")
	if err := os.WriteFile(parentPath, []byte(parentBody), 0o600); err != nil {
		t.Fatalf("write parent: %v", err)
	}
	_ = os.Chtimes(parentPath, now.Add(-time.Hour), now.Add(-time.Hour))

	childBody := `{"timestamp":"` + ts + `","type":"session_meta","payload":{"id":"` + childID + `","thread_source":"subagent","parent_session_id":"` + parentID + `","cwd":"/work/repo"}}` + "\n" +
		`{"timestamp":"` + ts + `","type":"turn_context","payload":{"turn_id":"turn-c1","model":"gpt-5.5"}}` + "\n" +
		`{"timestamp":"` + ts + `","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"child done"}]}}` + "\n"
	childPath := filepath.Join(root, "rollout-2026-12-10T14-00-05-"+childID+".jsonl")
	if err := os.WriteFile(childPath, []byte(childBody), 0o600); err != nil {
		t.Fatalf("write child: %v", err)
	}
	_ = os.Chtimes(childPath, now.Add(-time.Hour), now.Add(-time.Hour))

	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := os.WriteFile(cfgPath, []byte(
		"AGENTO11Y_HISTORY_SYNC_ENABLED=true\n"+
			"AGENTO11Y_HISTORY_SYNC_INTERVAL=15m\n"+
			"AGENTO11Y_HISTORY_SYNC_AGENTS=codex\n",
	), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	srv := NewServer(store, nil, cfgPath)
	srv.now = func() time.Time { return now }
	srv.SetLocalEndpoint("http://127.0.0.1:8765")
	srv.historySync.discoverOptsFn = func(_ history.AgentID, since time.Time) history.DiscoverOptions {
		return history.DiscoverOptions{
			Now:   srv.now,
			Roots: []string{root},
		}
	}
	dispatched := false
	srv.runPlannedImportFn = func(_ context.Context, cancel context.CancelFunc, _ string, _ []history.ImportPlan, _ int, _ history.Filter, _ bool, _ history.Target) {
		defer cancel()
		dispatched = true
	}
	t.Cleanup(func() {
		srv.Close()
		srv.waitImports()
		srv.waitBackground()
	})

	srv.runScheduledHistoryTick(context.Background())
	if dispatched {
		t.Fatal("linked Codex subagent was dispatched despite live parent conversation")
	}
	st := srv.historySyncStatus()
	if st.LastStatus != "idle" {
		t.Fatalf("sync status = %+v, want idle", st)
	}
}

func TestHistorySyncTick_ReChecksConfigBeforeDispatch(t *testing.T) {
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	histRoot := filepath.Join(t.TempDir(), "projects", "proj")
	if err := os.MkdirAll(histRoot, 0o700); err != nil {
		t.Fatalf("mkdir histRoot: %v", err)
	}
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	writeCCSession(t, histRoot, "sess-missed", now.Add(-1*time.Hour))

	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := os.WriteFile(cfgPath, []byte(
		"AGENTO11Y_HISTORY_SYNC_ENABLED=true\n"+
			"AGENTO11Y_HISTORY_SYNC_INTERVAL=15m\n"+
			"AGENTO11Y_HISTORY_SYNC_AGENTS=claude-code\n",
	), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	srv := NewServer(store, nil, cfgPath)
	srv.now = func() time.Time { return now }
	srv.SetLocalEndpoint("http://127.0.0.1:8765")
	srv.historySync.discoverOptsFn = func(_ history.AgentID, since time.Time) history.DiscoverOptions {
		// Simulate disabling auto-collect mid-discovery.
		_ = os.WriteFile(cfgPath, []byte("AGENTO11Y_HISTORY_SYNC_ENABLED=false\n"), 0o600)
		return history.DiscoverOptions{
			Now:   srv.now,
			Roots: []string{filepath.Dir(histRoot)},
		}
	}
	dispatched := false
	srv.runPlannedImportFn = func(_ context.Context, cancel context.CancelFunc, _ string, _ []history.ImportPlan, _ int, _ history.Filter, _ bool, _ history.Target) {
		defer cancel()
		dispatched = true
	}
	t.Cleanup(func() {
		srv.Close()
		srv.waitImports()
		srv.waitBackground()
	})

	srv.runScheduledHistoryTick(context.Background())
	if dispatched {
		t.Fatal("scheduled tick dispatched an import after auto-collect was disabled during discovery")
	}
}

func TestHistorySyncTick_DefersCandidateOnLiveCheckError(t *testing.T) {
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	// Create a directory at conversations/sess-err.jsonl so HasLiveConversation
	// returns a read error rather than (false, nil).
	if err := os.MkdirAll(filepath.Join(store.Dir(), ConversationsDir, "sess-err.jsonl"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	histRoot := filepath.Join(t.TempDir(), "projects", "proj")
	if err := os.MkdirAll(histRoot, 0o700); err != nil {
		t.Fatalf("mkdir histRoot: %v", err)
	}
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	writeCCSession(t, histRoot, "sess-err", now.Add(-1*time.Hour))

	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := os.WriteFile(cfgPath, []byte(
		"AGENTO11Y_HISTORY_SYNC_ENABLED=true\n"+
			"AGENTO11Y_HISTORY_SYNC_INTERVAL=15m\n"+
			"AGENTO11Y_HISTORY_SYNC_AGENTS=claude-code\n",
	), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	srv := NewServer(store, nil, cfgPath)
	srv.now = func() time.Time { return now }
	srv.SetLocalEndpoint("http://127.0.0.1:8765")
	srv.historySync.discoverOptsFn = func(_ history.AgentID, since time.Time) history.DiscoverOptions {
		return history.DiscoverOptions{
			Now:   srv.now,
			Roots: []string{filepath.Dir(histRoot)},
		}
	}
	dispatched := false
	srv.runPlannedImportFn = func(_ context.Context, cancel context.CancelFunc, _ string, _ []history.ImportPlan, _ int, _ history.Filter, _ bool, _ history.Target) {
		defer cancel()
		dispatched = true
	}
	t.Cleanup(func() {
		srv.Close()
		srv.waitImports()
		srv.waitBackground()
	})

	srv.runScheduledHistoryTick(context.Background())
	if dispatched {
		t.Fatal("candidate with live-check error was imported as non-live")
	}
	st := srv.historySyncStatus()
	if st.LastStatus != "error" || st.LastError == "" {
		t.Fatalf("unexpected sync status after live-check error: %+v", st)
	}
	if !srv.historySync.lastSuccessAt.IsZero() {
		t.Fatalf("live-check error advanced lastSuccessAt to %v", srv.historySync.lastSuccessAt)
	}
}

func seedLiveGeneration(t *testing.T, store *Storage, convID, genID, agentName string) {
	t.Helper()
	raw, err := json.Marshal(agento11y.Generation{
		ID:             genID,
		ConversationID: convID,
		AgentName:      agentName,
	})
	if err != nil {
		t.Fatalf("marshal live generation: %v", err)
	}
	if err := store.Append(filepath.Join(ConversationsDir, convID+".jsonl"), map[string]any{
		"received_at":     time.Now().UTC().Format(time.RFC3339Nano),
		"generation_id":   genID,
		"conversation_id": convID,
		"generation":      json.RawMessage(raw),
	}); err != nil {
		t.Fatalf("seed live: %v", err)
	}
}

func writeCCSession(t *testing.T, histRoot, id string, modTime time.Time) string {
	t.Helper()
	ts := modTime.UTC().Format(time.RFC3339)
	p := filepath.Join(histRoot, id+".jsonl")
	lines := `{"type":"user","uuid":"u1","sessionId":"` + id + `","timestamp":"` + ts + `","message":{"role":"user","content":"hi"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"` + id + `","timestamp":"` + ts + `","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"hello"}],"usage":{"input_tokens":10,"output_tokens":5}}}` + "\n"
	if err := os.WriteFile(p, []byte(lines), 0o600); err != nil {
		t.Fatalf("write session: %v", err)
	}
	_ = os.Chtimes(p, modTime, modTime)
	return p
}

func TestHistorySyncNextDelay(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	interval := time.Hour

	if got := historySyncNextDelay(now, time.Time{}, time.Time{}, interval); got != interval {
		t.Fatalf("fresh install delay = %v, want %v", got, interval)
	}
	if got := historySyncNextDelay(now, now.Add(-20*time.Minute), time.Time{}, interval); got != 40*time.Minute {
		t.Fatalf("mid-interval restart delay = %v, want 40m", got)
	}
	if got := historySyncNextDelay(now, now.Add(-8*24*time.Hour), time.Time{}, interval); got != 0 {
		t.Fatalf("overdue restart delay = %v, want 0", got)
	}
	// After a failed or started tick, lastRunAt prevents a tight loop even when
	// lastSuccessAt is still 8 days old.
	if got := historySyncNextDelay(now, now.Add(-8*24*time.Hour), now, interval); got != interval {
		t.Fatalf("post-tick backoff delay = %v, want %v", got, interval)
	}
}

func TestHistorySync_PersistsLastSuccessAcrossRestartAndCatchesUpEightDayGap(t *testing.T) {
	stateRoot := t.TempDir()
	store, err := NewStorage(stateRoot)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := dotenv.UpdateDotenv(cfgPath, func(_ map[string]string) map[string]string {
		return map[string]string{
			historySyncEnabledKey:  "true",
			historySyncIntervalKey: "1h",
			historySyncAgentsKey:   "claude-code",
		}
	}, nil); err != nil {
		t.Fatalf("write config: %v", err)
	}

	histRoot := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(histRoot, 0o700); err != nil {
		t.Fatalf("mkdir histRoot: %v", err)
	}

	// Server 1 completes an idle tick at t0 and persists last_success_at to disk.
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	srv1 := NewServer(store, nil, cfgPath)
	srv1.now = func() time.Time { return t0 }
	srv1.SetLocalEndpoint("http://127.0.0.1:8765")
	srv1.historySync.discoverOptsFn = func(_ history.AgentID, since time.Time) history.DiscoverOptions {
		return history.DiscoverOptions{
			Now:   srv1.now,
			Roots: []string{filepath.Dir(histRoot)},
		}
	}
	srv1.runScheduledHistoryTick(context.Background())
	srv1.Close()
	srv1.waitImports()
	srv1.waitBackground()

	statePath := filepath.Join(stateRoot, historySyncStateFile)
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("expected persisted history sync state at %s: %v", statePath, err)
	}

	// Write a session 6 hours after t0 -- 7d18h before t0+8d, which falls outside
	// the 7-day firstSyncLookbackWindow and would be missed if restart forgot t0.
	gapSessionTime := t0.Add(6 * time.Hour)
	writeCCSession(t, histRoot, "cc-gap-session", gapSessionTime)

	// Server 2 restarts 8 days later on the same Storage with StartHistorySync
	// enabled. It should wake up immediately, look back across the full 8-day
	// gap, dispatch cc-gap-session, and advance persisted last_success_at.
	tRestart := t0.Add(8 * 24 * time.Hour)
	srv2 := NewServer(store, nil, cfgPath)
	srv2.now = func() time.Time { return tRestart }
	srv2.SetLocalEndpoint("http://127.0.0.1:8765")

	var mu sync.Mutex
	var observedSince time.Time
	var dispatchedIDs []string
	dispatchedCh := make(chan struct{}, 1)

	srv2.historySync.discoverOptsFn = func(_ history.AgentID, since time.Time) history.DiscoverOptions {
		mu.Lock()
		observedSince = since
		mu.Unlock()
		return history.DiscoverOptions{
			Now:   srv2.now,
			Roots: []string{filepath.Dir(histRoot)},
		}
	}
	srv2.runPlannedImportFn = func(_ context.Context, cancel context.CancelFunc, runID string, plans []history.ImportPlan, _ int, _ history.Filter, _ bool, _ history.Target) {
		defer cancel()
		mu.Lock()
		for _, p := range plans {
			for _, s := range p.Sessions {
				dispatchedIDs = append(dispatchedIDs, s.SessionID)
			}
		}
		mu.Unlock()
		srv2.updateImportRun(runID, func(r *ImportRun) {
			r.Status = importStatusCompleted
		})
		select {
		case dispatchedCh <- struct{}{}:
		default:
		}
	}

	srv2.StartHistorySync()
	t.Cleanup(func() {
		srv2.Close()
		srv2.waitImports()
		srv2.waitBackground()
	})

	select {
	case <-dispatchedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for enabled scheduler to run catch-up tick on restart")
	}

	// Wait for the import goroutine wrapper to record and persist lastSuccessAt.
	deadline := time.Now().Add(2 * time.Second)
	for {
		srv2.historySync.mu.Lock()
		advanced := srv2.historySync.lastSuccessAt.Equal(tRestart)
		srv2.historySync.mu.Unlock()
		if advanced {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lastSuccessAt did not advance to %v", tRestart)
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	gotSince := observedSince
	gotIDs := append([]string(nil), dispatchedIDs...)
	mu.Unlock()

	wantMaxSince := t0.Add(-steadySyncOverlapWindow)
	if gotSince.After(wantMaxSince) {
		t.Fatalf("restart tick since = %v, want <= %v (must cover 8-day gap + 1h overlap)", gotSince, wantMaxSince)
	}
	if len(gotIDs) != 1 || gotIDs[0] != "cc-gap-session" {
		t.Fatalf("dispatched sessions = %v, want [cc-gap-session]", gotIDs)
	}

	// Shut down srv2 cleanly before restarting srv3 so the persisted state file
	// reflects the completed catch-up tick.
	srv2.Close()
	srv2.waitImports()
	srv2.waitBackground()

	// A third restart should load the updated tRestart watermark from disk.
	srv3 := NewServer(store, nil, cfgPath)
	defer srv3.Close()
	if !srv3.historySync.lastSuccessAt.Equal(tRestart) {
		t.Fatalf("reloaded lastSuccessAt = %v, want %v", srv3.historySync.lastSuccessAt, tRestart)
	}
}

func TestHistorySync_PartialFailureAndFutureClockCorrection(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	future := now.Add(30 * 24 * time.Hour)

	if got := historySyncLookback(now, future, time.Hour); got != history.DefaultSinceWindow {
		t.Fatalf("future lastSuccess lookback = %v, want %v", got, history.DefaultSinceWindow)
	}

	stateRoot := t.TempDir()
	store, err := NewStorage(stateRoot)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := dotenv.UpdateDotenv(cfgPath, func(_ map[string]string) map[string]string {
		return map[string]string{
			historySyncEnabledKey:  "true",
			historySyncIntervalKey: "1h",
			historySyncAgentsKey:   "claude-code",
		}
	}, nil); err != nil {
		t.Fatalf("write config: %v", err)
	}

	histRoot := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(histRoot, 0o700); err != nil {
		t.Fatalf("mkdir histRoot: %v", err)
	}
	writeCCSession(t, histRoot, "cc-partial", now.Add(-time.Hour))

	tPrev := now.Add(-8 * 24 * time.Hour)
	srv := NewServer(store, nil, cfgPath)
	srv.now = func() time.Time { return now }
	srv.SetLocalEndpoint("http://127.0.0.1:8765")
	srv.historySync.lastSuccessAt = tPrev
	srv.historySync.discoverOptsFn = func(_ history.AgentID, since time.Time) history.DiscoverOptions {
		return history.DiscoverOptions{
			Now:   srv.now,
			Roots: []string{filepath.Dir(histRoot)},
		}
	}
	srv.runPlannedImportFn = func(_ context.Context, cancel context.CancelFunc, runID string, _ []history.ImportPlan, _ int, _ history.Filter, _ bool, _ history.Target) {
		defer cancel()
		srv.updateImportRun(runID, func(r *ImportRun) {
			r.Status = importStatusCompleted
			r.Imported = 1
			r.Failed = 1
		})
	}
	srv.runScheduledHistoryTick(context.Background())
	srv.Close()
	srv.waitImports()
	srv.waitBackground()

	if !srv.historySync.lastSuccessAt.Equal(tPrev) {
		t.Fatalf("partial import advanced lastSuccessAt to %v, want %v", srv.historySync.lastSuccessAt, tPrev)
	}
	if st := srv.historySyncStatus(); st.LastStatus != "error" || st.LastError == "" {
		t.Fatalf("partial import status = %+v, want error", st)
	}

	// Verify future timestamp is replaced when a clean success occurs after clock correction.
	srv2 := NewServer(store, nil, cfgPath)
	defer srv2.Close()
	srv2.now = func() time.Time { return now }
	srv2.historySync.lastSuccessAt = future
	srv2.recordHistorySyncSuccess(0, now, "")
	if !srv2.historySync.lastSuccessAt.Equal(now) {
		t.Fatalf("clock-corrected lastSuccessAt = %v, want %v", srv2.historySync.lastSuccessAt, now)
	}
	if st := srv2.historySyncStatus(); st.LastStatus != "completed" || st.LastError != "" {
		t.Fatalf("completed status = %+v, want completed with empty error", st)
	}
}

func TestHistorySync_FreshInstallFirstRunDoesNotSlideDeadline(t *testing.T) {
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := dotenv.WriteDotenv(cfgPath, map[string]string{
		historySyncEnabledKey:  "true",
		historySyncIntervalKey: "5m",
		historySyncAgentsKey:   "claude-code",
	}, nil); err != nil {
		t.Fatalf("WriteDotenv: %v", err)
	}

	var clockMu sync.Mutex
	curNow := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	srv := NewServer(store, nil, cfgPath)
	defer srv.Close()
	srv.now = getNow
	srv.SetLocalEndpoint("http://127.0.0.1:8765")
	srv.historySync.configPollInterval = 10 * time.Millisecond
	emptyRoot := t.TempDir()
	srv.historySync.discoverOptsFn = func(_ history.AgentID, _ time.Time) history.DiscoverOptions {
		return history.DiscoverOptions{Now: getNow, Roots: []string{emptyRoot}}
	}
	srv.StartHistorySync()

	// Advance clock past the 5m initial deadline after several 10ms config polls.
	time.Sleep(40 * time.Millisecond)
	clockMu.Lock()
	curNow = curNow.Add(6 * time.Minute)
	clockMu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st := srv.historySyncStatus(); st.LastRunAt != "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("fresh install never ran its first scheduled tick; status=%+v", srv.historySyncStatus())
}

func TestHistorySync_CorruptStateRecoversAndOverwrites(t *testing.T) {
	stateRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(stateRoot, historySyncStateFile), []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt state: %v", err)
	}
	store, err := NewStorage(stateRoot)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := dotenv.WriteDotenv(cfgPath, map[string]string{
		historySyncEnabledKey:  "true",
		historySyncIntervalKey: "1h",
		historySyncAgentsKey:   "claude-code",
	}, nil); err != nil {
		t.Fatalf("WriteDotenv: %v", err)
	}

	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	srv := NewServer(store, nil, cfgPath)
	defer srv.Close()
	srv.now = func() time.Time { return now }
	srv.SetLocalEndpoint("http://127.0.0.1:8765")
	emptyRoot := t.TempDir()
	srv.historySync.discoverOptsFn = func(_ history.AgentID, _ time.Time) history.DiscoverOptions {
		return history.DiscoverOptions{Now: srv.now, Roots: []string{emptyRoot}}
	}

	srv.runScheduledHistoryTick(context.Background())
	if st := srv.historySyncStatus(); st.LastStatus != "idle" || st.LastError != "" {
		t.Fatalf("corrupt state did not recover cleanly: %+v", st)
	}
	if !srv.historySync.lastSuccessAt.Equal(now) {
		t.Fatalf("lastSuccessAt = %v, want %v", srv.historySync.lastSuccessAt, now)
	}
	reloaded, err := loadLastSuccessAt(filepath.Join(stateRoot, historySyncStateFile))
	if err != nil || !reloaded.Equal(now) {
		t.Fatalf("reloaded state = (%v, %v), want (%v, nil)", reloaded, err, now)
	}
}

func TestHistorySync_DiscoveryWarningPreservesLookbackForRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0000 does not block reads on Windows")
	}
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := dotenv.WriteDotenv(cfgPath, map[string]string{
		historySyncEnabledKey:  "true",
		historySyncIntervalKey: "1h",
		historySyncAgentsKey:   "claude-code",
	}, nil); err != nil {
		t.Fatalf("WriteDotenv: %v", err)
	}

	histRoot := filepath.Join(t.TempDir(), "projects", "proj")
	if err := os.MkdirAll(histRoot, 0o700); err != nil {
		t.Fatalf("mkdir histRoot: %v", err)
	}
	now := time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC)
	sixDaysAgo := now.Add(-6 * 24 * time.Hour)
	writeCCSession(t, histRoot, "sess-6d", sixDaysAgo)
	sessionFile := filepath.Join(histRoot, "sess-6d.jsonl")
	if err := os.Chmod(sessionFile, 0o000); err != nil {
		t.Fatalf("chmod unreadable: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(sessionFile, 0o600) })

	srv := NewServer(store, nil, cfgPath)
	t.Cleanup(func() {
		srv.Close()
		srv.waitImports()
		srv.waitBackground()
	})
	currentTime := now
	srv.now = func() time.Time { return currentTime }
	srv.SetLocalEndpoint("http://127.0.0.1:8765")
	srv.historySync.discoverOptsFn = func(_ history.AgentID, _ time.Time) history.DiscoverOptions {
		return history.DiscoverOptions{Now: srv.now, Roots: []string{filepath.Dir(histRoot)}}
	}

	var importedIDs []string
	var mu sync.Mutex
	srv.runPlannedImportFn = func(_ context.Context, cancel context.CancelFunc, runID string, plans []history.ImportPlan, _ int, _ history.Filter, _ bool, _ history.Target) {
		defer cancel()
		mu.Lock()
		for _, plan := range plans {
			for _, sess := range plan.Sessions {
				importedIDs = append(importedIDs, sess.SessionID)
			}
		}
		mu.Unlock()
		srv.updateImportRun(runID, func(r *ImportRun) {
			r.Status = importStatusCompleted
			r.Imported = 1
		})
	}

	// First tick sees the unreadable file, records idle with warning, and does
	// NOT advance lastSuccessAt so the 7-day lookback stays intact.
	srv.runScheduledHistoryTick(context.Background())
	if !srv.historySync.lastSuccessAt.IsZero() {
		t.Fatalf("discovery warning advanced lastSuccessAt to %v, want zero", srv.historySync.lastSuccessAt)
	}
	if st := srv.historySyncStatus(); st.LastStatus != "idle" || st.LastError == "" {
		t.Fatalf("status = %+v, want idle with discovery warning", st)
	}

	// Restore read access and run the next hourly tick. Because lastSuccessAt did
	// not advance, the 6-day-old session is still within the 7-day lookback.
	if err := os.Chmod(sessionFile, 0o600); err != nil {
		t.Fatalf("chmod readable: %v", err)
	}
	currentTime = now.Add(time.Hour)
	srv.runScheduledHistoryTick(context.Background())
	srv.waitImports()

	mu.Lock()
	gotIDs := append([]string(nil), importedIDs...)
	mu.Unlock()
	if len(gotIDs) != 1 || gotIDs[0] != "sess-6d" {
		t.Fatalf("imported sessions = %q, want [sess-6d] (status=%+v)", gotIDs, srv.historySyncStatus())
	}
	if !srv.historySync.lastSuccessAt.Equal(currentTime) {
		t.Fatalf("lastSuccessAt = %v, want %v after clean recovery tick", srv.historySync.lastSuccessAt, currentTime)
	}
}

func TestHistorySync_DisablePutAndImportRegistrationAreSerialized(t *testing.T) {
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.env")
	if err := dotenv.WriteDotenv(cfgPath, map[string]string{
		historySyncEnabledKey:  "true",
		historySyncIntervalKey: "1h",
		historySyncAgentsKey:   "claude-code",
	}, nil); err != nil {
		t.Fatalf("WriteDotenv: %v", err)
	}

	histRoot := filepath.Join(t.TempDir(), "projects", "proj")
	if err := os.MkdirAll(histRoot, 0o700); err != nil {
		t.Fatalf("mkdir histRoot: %v", err)
	}
	now := time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC)
	writeCCSession(t, histRoot, "sess-race", now.Add(-10*time.Minute))

	srv := NewServer(store, nil, cfgPath)
	t.Cleanup(func() {
		srv.Close()
		srv.waitImports()
		srv.waitBackground()
	})
	srv.now = func() time.Time { return now }
	srv.SetLocalEndpoint("http://127.0.0.1:8765")

	// Pause right after discovery finishes so we can hold configMu via a
	// concurrent disable PUT and verify no import is registered after PUT returns.
	discDone := make(chan struct{})
	releaseDisc := make(chan struct{})
	srv.historySync.discoverOptsFn = func(_ history.AgentID, _ time.Time) history.DiscoverOptions {
		close(discDone)
		<-releaseDisc
		return history.DiscoverOptions{Now: srv.now, Roots: []string{filepath.Dir(histRoot)}}
	}

	var startedMu sync.Mutex
	started := false
	srv.runPlannedImportFn = func(_ context.Context, cancel context.CancelFunc, runID string, _ []history.ImportPlan, _ int, _ history.Filter, _ bool, _ history.Target) {
		defer cancel()
		startedMu.Lock()
		started = true
		startedMu.Unlock()
		srv.updateImportRun(runID, func(r *ImportRun) {
			r.Status = importStatusCompleted
		})
	}

	tickDone := make(chan struct{})
	go func() {
		defer close(tickDone)
		srv.runScheduledHistoryTick(context.Background())
	}()

	<-discDone
	// Disable auto-collect via PUT before releasing discovery.
	req := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8765/api/v1/history/sync", strings.NewReader(`{"enabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status = %d: %s", rec.Code, rec.Body.String())
	}

	close(releaseDisc)
	<-tickDone
	srv.waitImports()

	startedMu.Lock()
	gotStarted := started
	startedMu.Unlock()
	if gotStarted {
		t.Fatal("scheduled import started after disable PUT returned 200 OK")
	}
}

func TestHistorySync_StartedDoesNotOverwriteTerminalStatus(t *testing.T) {
	store, err := NewStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	srv := NewServer(store, nil, "")
	defer srv.Close()
	srv.now = func() time.Time { return now }

	// Simulate a fast import finishing with an error before recordHistorySyncStarted runs.
	seq := srv.nextHistorySyncSeq()
	srv.recordHistorySyncTerminal(seq, "error", "export failed")
	srv.recordHistorySyncStarted(seq)

	if st := srv.historySyncStatus(); st.LastStatus != "error" || st.LastError != "export failed" {
		t.Fatalf("after terminal error + late started: got %+v, want error/export failed", st)
	}

	// Same check for fast completion.
	seq2 := srv.nextHistorySyncSeq()
	srv.recordHistorySyncSuccess(seq2, now, "")
	srv.recordHistorySyncStarted(seq2)

	if st := srv.historySyncStatus(); st.LastStatus != "completed" || st.LastError != "" {
		t.Fatalf("after terminal completed + late started: got %+v, want completed", st)
	}
}
