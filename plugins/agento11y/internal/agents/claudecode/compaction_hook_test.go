package claudecode

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
)

func TestHookClearLinksTheNewSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()

	// Claude Code ends the old session with reason clear, then starts the new
	// one with source clear, both in the same project directory.
	runHookForTest(t, hookInput{HookEventName: "SessionEnd", SessionID: "sess-old", TranscriptPath: filepath.Join(dir, "sess-old.jsonl"), Reason: "clear"})
	runHookForTest(t, hookInput{HookEventName: "SessionStart", SessionID: "sess-new", TranscriptPath: filepath.Join(dir, "sess-new.jsonl"), Source: "clear", Model: "claude-sonnet-5-5"})

	st := state.Load("sess-new")
	if st.StartSource != "clear" || st.PreviousSessionID != "sess-old" {
		t.Fatalf("state = %q %q, want clear from sess-old", st.StartSource, st.PreviousSessionID)
	}

	// A plain startup in that project afterwards is not a clear and finds no
	// marker left.
	runHookForTest(t, hookInput{HookEventName: "SessionStart", SessionID: "sess-third", TranscriptPath: filepath.Join(dir, "sess-third.jsonl"), Source: "startup"})
	if st := state.Load("sess-third"); st.StartSource != "" || st.PreviousSessionID != "" {
		t.Fatalf("startup session got %q %q", st.StartSource, st.PreviousSessionID)
	}
}

func TestHookSessionEndExportsTrailingCompaction(t *testing.T) {
	// The real settle window: /compact then /exit must not wait it out, or
	// SessionEnd's short hook budget can end the hook before the export.
	prev := transcriptSettleWindow
	transcriptSettleWindow = 2 * time.Second
	t.Cleanup(func() { transcriptSettleWindow = prev })
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var (
		mu     sync.Mutex
		bodies []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/generations:export" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		acceptGenerationExport(w, r)
	}))
	defer server.Close()
	setHookExportEnv(t, server.URL)

	sessionID := "sess-compact"
	path := filepath.Join(t.TempDir(), sessionID+".jsonl")
	text := strings.Join([]string{
		buildHookUserJSONL(sessionID, "write the Acme summary"),
		buildHookAssistantJSONL(sessionID, "req-1", "end_turn", "done", 5),
		`{"type":"system","subtype":"compact_boundary","uuid":"cb-hook","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","version":"2.1.0","compactMetadata":{"trigger":"manual","preTokens":40000,"postTokens":8000,"durationMs":3000}}`,
		`{"type":"user","uuid":"s-hook","parentUuid":"cb-hook","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","isCompactSummary":true,"message":{"role":"user","content":"Summary of the Acme work."}}`,
		`{"type":"user","uuid":"m-hook","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","isMeta":true,"message":{"role":"user","content":"<local-command-caveat>Caveat: local command.</local-command-caveat>"}}`,
		`{"type":"user","uuid":"c-hook","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","message":{"role":"user","content":"<command-name>/compact</command-name>"}}`,
		`{"type":"user","uuid":"o-hook","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","message":{"role":"user","content":"<local-command-stdout>Compacted</local-command-stdout>"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	runHookForTest(t, hookInput{HookEventName: "Stop", SessionID: sessionID, TranscriptPath: path})
	mu.Lock()
	stopBodies := strings.Join(bodies, "\n")
	mu.Unlock()
	if strings.Contains(stopBodies, "claude_code.call_kind") {
		t.Fatalf("Stop exported the compaction before a turn followed it")
	}

	started := time.Now()
	logs := runHookForTest(t, hookInput{HookEventName: "SessionEnd", SessionID: sessionID, TranscriptPath: path, Reason: "prompt_input_exit"})
	if took := time.Since(started); took > time.Second {
		t.Errorf("SessionEnd waited %v on local command records", took)
	}
	mu.Lock()
	all := strings.Join(bodies, "\n")
	mu.Unlock()
	if !strings.Contains(all, "claude_code.call_kind") || !strings.Contains(all, "claude_code.compaction.tokens_before") {
		t.Fatalf("SessionEnd did not export the compaction; logs: %s", logs)
	}

	// A second SessionEnd, as after a resume, sends nothing new.
	mu.Lock()
	before := len(bodies)
	mu.Unlock()
	runHookForTest(t, hookInput{HookEventName: "SessionEnd", SessionID: sessionID, TranscriptPath: path})
	mu.Lock()
	defer mu.Unlock()
	for _, body := range bodies[before:] {
		if strings.Contains(body, "claude_code.call_kind") {
			t.Fatalf("compaction exported twice")
		}
	}
}

// A subagent compacts its own context, and Claude Code logs that in the
// subagent's transcript. The compaction goes out once, under the subagent,
// between that subagent's turns.
func TestHookExportsSubagentCompaction(t *testing.T) {
	path, _ := liveReviewEnv(t)
	var (
		mu   sync.Mutex
		gens []map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/generations:export" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Generations []map[string]any `json:"generations"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		gens = append(gens, req.Generations...)
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		acceptGenerationExport(w, r)
	}))
	defer server.Close()
	setHookExportEnv(t, server.URL)

	child := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-child.jsonl")
	childText := strings.Join([]string{
		buildHookSidechainAssistantLineID(liveReviewSession, "child-1", "child", "general-purpose", "m-1", "end_turn", []any{map[string]any{"type": "text", "text": "read the Acme files"}}, 9),
		`{"type":"system","subtype":"compact_boundary","uuid":"cb-child","sessionId":"` + liveReviewSession + `","isSidechain":true,"agentId":"child","timestamp":"2025-06-01T12:00:20Z","version":"2.1.0","compactMetadata":{"trigger":"auto","preTokens":150000,"postTokens":20000,"durationMs":900}}`,
		`{"type":"user","uuid":"s-child","parentUuid":"cb-child","sessionId":"` + liveReviewSession + `","isSidechain":true,"agentId":"child","timestamp":"2025-06-01T12:00:20Z","isCompactSummary":true,"message":{"role":"user","content":"Summary of the Nordwind search."}}`,
		buildHookSidechainAssistantLineID(liveReviewSession, "child-2", "child", "general-purpose", "m-2", "end_turn", []any{map[string]any{"type": "text", "text": "found it"}}, 9),
	}, "\n") + "\n"
	liveReviewPut(t, child, childText)
	liveReviewPut(t, path, liveReviewSpawn("spawn", "spawn-call", false)+buildHookToolResultJSONL(liveReviewSession, "spawn-call", "agentId: child")+"\n"+buildHookAssistantJSONL(liveReviewSession, "parent-close", "end_turn", "done", 5)+"\n")

	liveReviewHook(t, path, "Stop")
	liveReviewHook(t, path, "Stop")
	liveReviewHook(t, path, "SessionEnd")

	mu.Lock()
	defer mu.Unlock()
	byID := map[string]map[string]any{}
	var compactions []map[string]any
	for _, g := range gens {
		byID[g["id"].(string)] = g
		if tags, _ := g["tags"].(map[string]any); tags["claude_code.call_kind"] == "compaction" {
			compactions = append(compactions, g)
		}
	}
	if len(compactions) != 1 {
		t.Fatalf("exported %d compactions, want 1", len(compactions))
	}
	c := compactions[0]
	parents, _ := c["parent_generation_ids"].([]any)
	if len(parents) != 1 {
		t.Fatalf("compaction parents = %v", c["parent_generation_ids"])
	}
	before := byID[parents[0].(string)]
	if before == nil || before["agent_name"] != "claude-code/general-purpose" {
		t.Fatalf("compaction parent %v is not the subagent's turn", parents[0])
	}
	// The spawn said Explorer, the turns say general-purpose: the compaction
	// takes the turns' name.
	if c["agent_name"] != before["agent_name"] {
		t.Errorf("compaction agent = %v, turns = %v", c["agent_name"], before["agent_name"])
	}
	var after int
	for _, g := range gens {
		if ps, _ := g["parent_generation_ids"].([]any); len(ps) == 1 && ps[0] == c["id"] {
			after++
		}
	}
	if after != 1 {
		t.Errorf("%d generations follow the compaction, want the subagent's next turn", after)
	}
	// A resumed session can read on in this subagent's transcript, so its
	// last turn must survive SessionEnd like its offset does.
	if st := state.Load(liveReviewSession); len(st.SubagentLastGenerations) == 0 || len(st.SubagentOffsets) == 0 {
		t.Errorf("SessionEnd dropped the subagent's last turn: last=%v offsets=%v", st.SubagentLastGenerations, st.SubagentOffsets)
	}
}

// When a request ID repeats inside one subagent read, Unique renames the
// later turn, and the later one is the subagent's last turn.
func TestLastGenerationIndexPicksTheLastMatch(t *testing.T) {
	gens := []agento11y.Generation{{ID: "req-1"}, {ID: "req-2"}, {ID: "req-1"}}
	if got := lastGenerationIndex(gens, "req-1"); got != 2 {
		t.Errorf("lastGenerationIndex = %d, want 2", got)
	}
	if got := lastGenerationIndex(gens, "missing"); got != -1 {
		t.Errorf("lastGenerationIndex(missing) = %d, want -1", got)
	}
}

// A background subagent keeps writing after its spawn returns, so its file is
// read in pieces. A compaction that opens a later piece still links to the
// turn the previous hook exported.
func TestHookExportsGrowingSubagentCompaction(t *testing.T) {
	path, _ := liveReviewEnv(t)
	var (
		mu   sync.Mutex
		gens []map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/generations:export" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Generations []map[string]any `json:"generations"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		gens = append(gens, req.Generations...)
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		acceptGenerationExport(w, r)
	}))
	defer server.Close()
	setHookExportEnv(t, server.URL)

	child := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-child.jsonl")
	turn1 := buildHookSidechainAssistantLineID(liveReviewSession, "child-1", "child", "general-purpose", "m-1", "end_turn", []any{map[string]any{"type": "text", "text": "read the Acme files"}}, 9) + "\n"
	liveReviewPut(t, child, turn1)
	liveReviewPut(t, path, liveReviewSpawn("spawn", "spawn-call", true)+buildHookToolResultJSONL(liveReviewSession, "spawn-call", "Async agent launched. agentId: child")+"\n"+buildHookAssistantJSONL(liveReviewSession, "parent-close", "end_turn", "started it", 5)+"\n")
	liveReviewHook(t, path, "Stop")

	mu.Lock()
	var turn1ID string
	for _, g := range gens {
		if g["agent_name"] == "claude-code/general-purpose" {
			turn1ID, _ = g["id"].(string)
		}
	}
	mu.Unlock()
	if turn1ID == "" {
		t.Fatal("first Stop did not export the subagent's first turn")
	}

	liveReviewPut(t, child, turn1+strings.Join([]string{
		`{"type":"system","subtype":"compact_boundary","uuid":"cb-grow","sessionId":"` + liveReviewSession + `","isSidechain":true,"agentId":"child","timestamp":"2025-06-01T12:00:20Z","version":"2.1.0","compactMetadata":{"trigger":"auto","preTokens":150000,"postTokens":20000}}`,
		`{"type":"user","uuid":"s-grow","parentUuid":"cb-grow","sessionId":"` + liveReviewSession + `","isSidechain":true,"agentId":"child","timestamp":"2025-06-01T12:00:20Z","isCompactSummary":true,"message":{"role":"user","content":"Summary of the Nordwind search."}}`,
		buildHookSidechainAssistantLineID(liveReviewSession, "child-2", "child", "general-purpose", "m-2", "end_turn", []any{map[string]any{"type": "text", "text": "found it"}}, 9),
	}, "\n")+"\n")
	liveReviewHook(t, path, "Stop")
	liveReviewHook(t, path, "SessionEnd")

	mu.Lock()
	defer mu.Unlock()
	var compactions []map[string]any
	for _, g := range gens {
		if tags, _ := g["tags"].(map[string]any); tags["claude_code.call_kind"] == "compaction" {
			compactions = append(compactions, g)
		}
	}
	if len(compactions) != 1 {
		t.Fatalf("exported %d compactions, want 1", len(compactions))
	}
	parents, _ := compactions[0]["parent_generation_ids"].([]any)
	if len(parents) != 1 || parents[0] != turn1ID {
		t.Errorf("compaction parents = %v, want the turn the first Stop exported (%s)", parents, turn1ID)
	}
	if compactions[0]["agent_name"] != "claude-code/general-purpose" {
		t.Errorf("compaction agent = %v", compactions[0]["agent_name"])
	}
}

// A background subagent can still be writing when the session ends, so its
// file ends in a half-written line. SessionEnd has no later read, so a
// compaction after the subagent's last complete turn goes out now.
func TestHookSessionEndExportsSubagentCompactionBeforeHalfWrittenLine(t *testing.T) {
	path, _ := liveReviewEnv(t)
	var (
		mu   sync.Mutex
		gens []map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/generations:export" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Generations []map[string]any `json:"generations"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		gens = append(gens, req.Generations...)
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		acceptGenerationExport(w, r)
	}))
	defer server.Close()
	setHookExportEnv(t, server.URL)

	child := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-child.jsonl")
	liveReviewPut(t, child, strings.Join([]string{
		buildHookSidechainAssistantLineID(liveReviewSession, "child-1", "child", "general-purpose", "m-1", "end_turn", []any{map[string]any{"type": "text", "text": "read the Acme files"}}, 9),
		`{"type":"system","subtype":"compact_boundary","uuid":"cb-tail","sessionId":"` + liveReviewSession + `","isSidechain":true,"agentId":"child","timestamp":"2025-06-01T12:00:20Z","version":"2.1.0","compactMetadata":{"trigger":"auto","preTokens":150000,"postTokens":20000}}`,
		`{"type":"user","uuid":"s-tail","parentUuid":"cb-tail","sessionId":"` + liveReviewSession + `","isSidechain":true,"agentId":"child","timestamp":"2025-06-01T12:00:20Z","isCompactSummary":true,"message":{"role":"user","content":"Summary of the Nordwind search."}}`,
	}, "\n")+"\n"+`{"type":"assistant","uuid":"child-half","sessionId":"`+liveReviewSession+`"`)
	liveReviewPut(t, path, liveReviewSpawn("spawn", "spawn-call", true)+buildHookToolResultJSONL(liveReviewSession, "spawn-call", "Async agent launched. agentId: child")+"\n"+buildHookAssistantJSONL(liveReviewSession, "parent-close", "end_turn", "started it", 5)+"\n")

	liveReviewHook(t, path, "Stop")
	liveReviewHook(t, path, "SessionEnd")

	mu.Lock()
	defer mu.Unlock()
	var compactions int
	for _, g := range gens {
		if tags, _ := g["tags"].(map[string]any); tags["claude_code.call_kind"] == "compaction" {
			compactions++
		}
	}
	if compactions != 1 {
		t.Fatalf("exported %d compactions, want the subagent's compaction once", compactions)
	}
}

// A compaction that follows a turn the growing read still holds waits with
// that turn, also at SessionEnd, so the turn and the compaction keep their
// order when a resumed session reads them.
func TestHookSessionEndHoldsSubagentCompactionAfterHeldTurn(t *testing.T) {
	path, _ := liveReviewEnv(t)
	var (
		mu   sync.Mutex
		gens []map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/generations:export" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Generations []map[string]any `json:"generations"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		gens = append(gens, req.Generations...)
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		acceptGenerationExport(w, r)
	}))
	defer server.Close()
	setHookExportEnv(t, server.URL)

	child := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-child.jsonl")
	liveReviewPut(t, child, strings.Join([]string{
		buildHookSidechainAssistantLineID(liveReviewSession, "child-1", "child", "general-purpose", "m-1", "end_turn", []any{map[string]any{"type": "text", "text": "read the Acme files"}}, 9),
		buildHookSidechainAssistantLineID(liveReviewSession, "child-held", "child", "general-purpose", "m-held", "", []any{map[string]any{"type": "text", "text": "still writing"}}, 9),
		`{"type":"system","subtype":"compact_boundary","uuid":"cb-tail","sessionId":"` + liveReviewSession + `","isSidechain":true,"agentId":"child","timestamp":"2025-06-01T12:00:20Z","version":"2.1.0","compactMetadata":{"trigger":"auto","preTokens":150000,"postTokens":20000}}`,
		`{"type":"user","uuid":"s-tail","parentUuid":"cb-tail","sessionId":"` + liveReviewSession + `","isSidechain":true,"agentId":"child","timestamp":"2025-06-01T12:00:20Z","isCompactSummary":true,"message":{"role":"user","content":"Summary of the Nordwind search."}}`,
	}, "\n")+"\n"+`{"type":"assistant","uuid":"child-half","sessionId":"`+liveReviewSession+`"`)
	liveReviewPut(t, path, liveReviewSpawn("spawn", "spawn-call", true)+buildHookToolResultJSONL(liveReviewSession, "spawn-call", "Async agent launched. agentId: child")+"\n"+buildHookAssistantJSONL(liveReviewSession, "parent-close", "end_turn", "started it", 5)+"\n")

	liveReviewHook(t, path, "Stop")
	liveReviewHook(t, path, "SessionEnd")

	mu.Lock()
	defer mu.Unlock()
	var compactions int
	for _, g := range gens {
		if tags, _ := g["tags"].(map[string]any); tags["claude_code.call_kind"] == "compaction" {
			compactions++
		}
	}
	// The turn before the compaction is still streaming (no stop reason), so
	// the growing read holds it and the compaction waits with it: exported
	// now, it would link past that turn.
	if compactions != 0 {
		t.Fatalf("exported %d compactions ahead of the held turn before them", compactions)
	}
}

// At SessionEnd the session transcript sends its remaining compactions too,
// but not one behind a turn that is still streaming: that turn has no stop
// reason yet, the read holds it, and the compaction waits with it.
func TestHookSessionEndHoldsCompactionAfterStreamingTurn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var (
		mu     sync.Mutex
		bodies []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/generations:export" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		acceptGenerationExport(w, r)
	}))
	defer server.Close()
	setHookExportEnv(t, server.URL)

	sessionID := "sess-streaming"
	path := filepath.Join(t.TempDir(), sessionID+".jsonl")
	text := strings.Join([]string{
		buildHookUserJSONL(sessionID, "write the Acme summary"),
		buildHookAssistantJSONL(sessionID, "req-1", "end_turn", "done", 5),
		buildHookAssistantJSONL(sessionID, "req-2", "", "still writing", 5),
		`{"type":"system","subtype":"compact_boundary","uuid":"cb-stream","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","version":"2.1.0","compactMetadata":{"trigger":"auto","preTokens":40000,"postTokens":8000}}`,
		`{"type":"user","uuid":"s-stream","parentUuid":"cb-stream","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","isCompactSummary":true,"message":{"role":"user","content":"Summary of the Acme work."}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	runHookForTest(t, hookInput{HookEventName: "SessionEnd", SessionID: sessionID, TranscriptPath: path})
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(strings.Join(bodies, "\n"), "claude_code.call_kind") {
		t.Fatal("SessionEnd exported a compaction ahead of the streaming turn before it")
	}
}

// A hook can read from before the saved offset, to replay lines for a tool
// it still tracks. At SessionEnd those replayed turns were exported long ago
// and are not held, so a compaction after the saved offset still goes out.
func TestHookSessionEndSendsCompactionWhenTheReadReplaysExportedTurns(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var (
		mu     sync.Mutex
		bodies []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/generations:export" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		acceptGenerationExport(w, r)
	}))
	defer server.Close()
	setHookExportEnv(t, server.URL)

	sessionID := "sess-replay"
	path := filepath.Join(t.TempDir(), sessionID+".jsonl")
	first := strings.Join([]string{
		buildHookUserJSONL(sessionID, "write the Acme summary"),
		buildHookAssistantJSONL(sessionID, "req-1", "end_turn", "done", 5),
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	runHookForTest(t, hookInput{HookEventName: "Stop", SessionID: sessionID, TranscriptPath: path})

	// A tool checkpoint from before the saved offset makes the next read
	// start at the beginning of the transcript again.
	st := state.Load(sessionID)
	if st.Offset == 0 {
		t.Fatal("Stop did not save an offset")
	}
	if st.Tools.Offsets == nil {
		st.Tools.Offsets = map[string]int64{}
	}
	st.Tools.Offsets[toolPath(path)] = 0
	if err := state.Save(sessionID, st); err != nil {
		t.Fatal(err)
	}

	more := strings.Join([]string{
		`{"type":"system","subtype":"compact_boundary","uuid":"cb-replay","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","version":"2.1.0","compactMetadata":{"trigger":"manual","preTokens":40000,"postTokens":8000}}`,
		`{"type":"user","uuid":"s-replay","parentUuid":"cb-replay","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","isCompactSummary":true,"message":{"role":"user","content":"Summary of the Acme work."}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(first+more), 0o600); err != nil {
		t.Fatal(err)
	}
	runHookForTest(t, hookInput{HookEventName: "SessionEnd", SessionID: sessionID, TranscriptPath: path})

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(strings.Join(bodies, "\n"), "claude_code.call_kind") {
		t.Fatal("SessionEnd held back the compaction behind a turn it had already exported")
	}
}

// An answer the user interrupts keeps no stop reason, forever. It is not a
// turn still being written: Claude Code writes the interrupt marker after it.
// A /compact after it, right before exit, still goes out at SessionEnd.
func TestHookSessionEndSendsCompactionAfterInterruptedAnswer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var (
		mu     sync.Mutex
		bodies []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/generations:export" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		acceptGenerationExport(w, r)
	}))
	defer server.Close()
	setHookExportEnv(t, server.URL)

	sessionID := "sess-interrupt"
	path := filepath.Join(t.TempDir(), sessionID+".jsonl")
	text := strings.Join([]string{
		buildHookUserJSONL(sessionID, "write the Acme summary"),
		buildHookAssistantJSONL(sessionID, "req-1", "end_turn", "done", 5),
		buildHookUserJSONL(sessionID, "now the Nordwind one"),
		buildHookAssistantJSONL(sessionID, "req-2", "", "starting on Nordw", 5),
		buildHookUserJSONL(sessionID, "[Request interrupted by user]"),
		`{"type":"system","subtype":"compact_boundary","uuid":"cb-int","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","version":"2.1.0","compactMetadata":{"trigger":"manual","preTokens":40000,"postTokens":8000}}`,
		`{"type":"user","uuid":"s-int","parentUuid":"cb-int","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","isCompactSummary":true,"message":{"role":"user","content":"Summary of the Acme work."}}`,
		`{"type":"user","uuid":"c-int","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","message":{"role":"user","content":"<command-name>/compact</command-name>"}}`,
		`{"type":"user","uuid":"o-int","sessionId":"` + sessionID + `","timestamp":"2025-06-01T12:00:10Z","message":{"role":"user","content":"<local-command-stdout>Compacted</local-command-stdout>"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	runHookForTest(t, hookInput{HookEventName: "SessionEnd", SessionID: sessionID, TranscriptPath: path})
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(strings.Join(bodies, "\n"), "claude_code.call_kind") {
		t.Fatal("SessionEnd held the compaction back behind the interrupted answer")
	}
}

func TestFirstHeldTurnAtOffsetZeroStillHoldsCompactions(t *testing.T) {
	raw := []transcript.Line{{Type: "assistant", StartOffset: 0, EndOffset: 40}}
	if got := firstHeldTurn(raw, 0); got <= 0 {
		t.Fatalf("firstHeldTurn = %d, want a positive limit: zero means no limit to Process", got)
	}
}

// A tool call Claude Code wrote without a stop reason is answered by its tool
// result and then continues; the read holds it until the next assistant line.
// A compaction after that tool result waits with the turn at SessionEnd. An
// interrupted tool call ends the turn, so a compaction after it goes out.
func TestFirstHeldTurnToolResultsAndInterrupts(t *testing.T) {
	toolUse := transcript.Line{Type: "assistant", StartOffset: 10, EndOffset: 20}
	result := func(text string) transcript.Line {
		msg, _ := json.Marshal(map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "toolu_1", "content": text}}})
		return transcript.Line{Type: "user", StartOffset: 20, EndOffset: 30, Message: msg}
	}
	if got := firstHeldTurn([]transcript.Line{toolUse, result("file contents for Acme")}, 0); got != 10 {
		t.Errorf("answered tool call without a stop reason: firstHeldTurn = %d, want it held at 10", got)
	}
	if got := firstHeldTurn([]transcript.Line{toolUse, result("[Request interrupted by user for tool use]")}, 0); got != math.MaxInt64 {
		t.Errorf("interrupted tool call: firstHeldTurn = %d, want no held turn", got)
	}
	quoted := `const interruptMarker = "[Request interrupted by user"`
	if got := firstHeldTurn([]transcript.Line{toolUse, result(quoted)}, 0); got != 10 {
		t.Errorf("tool result quoting the marker: firstHeldTurn = %d, want it still held at 10", got)
	}
}

// /compact, /clear and /exit run locally and get no answer from the model,
// so a transcript that ends at their command line has nothing to wait for. A
// slash command that goes to the model, such as a skill, still waits.
func TestTailNeedsSettleOnCommandLines(t *testing.T) {
	line := func(content string) transcript.Line {
		msg, _ := json.Marshal(map[string]any{"role": "user", "content": content})
		return transcript.Line{Type: "user", Message: msg, StartOffset: 100, EndOffset: 200}
	}
	for _, local := range []string{"/compact", "/clear", "/exit"} {
		l := line("<command-name>" + local + "</command-name>\n<command-message>" + strings.TrimPrefix(local, "/") + "</command-message>\n<command-args></command-args>")
		if tailNeedsSettle(l, 0) {
			t.Errorf("%s: waits for an answer that never comes", local)
		}
	}
	if !tailNeedsSettle(line("<command-name>/acme-review</command-name>\n<command-message>acme-review</command-message>\n<command-args></command-args>"), 0) {
		t.Error("a slash command the model answers must still wait for the answer")
	}
}

const acmeBoundary = `{"type":"system","subtype":"compact_boundary","sessionId":"` + liveReviewSession + `","uuid":"acme","timestamp":"2025-06-01T12:00:10Z"}` + "\n"
const acmeSummary = `{"type":"user","sessionId":"` + liveReviewSession + `","parentUuid":"acme","isCompactSummary":true,"message":{"content":"Acme summary"}}` + "\n"

// Capture the SDK wire payload in memory, including across hook invocations.
type compactionExports struct {
	gens []exportedGeneration
	body bytes.Buffer
}

func (e *compactionExports) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	w := httptest.NewRecorder()
	var batch struct {
		Generations []exportedGeneration `json:"generations"`
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &batch); err != nil {
		return nil, err
	}
	e.body.Write(data)
	e.gens = append(e.gens, batch.Generations...)
	r.Body = io.NopCloser(bytes.NewReader(data))
	acceptGenerationExport(w, r)
	return w.Result(), nil
}

func compactionEnv(t *testing.T) (string, *compactionExports) {
	t.Helper()
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old := http.DefaultTransport
	exports := &compactionExports{}
	http.DefaultTransport = exports
	t.Cleanup(func() { http.DefaultTransport = old })
	setHookExportEnv(t, "https://acme.invalid")
	return filepath.Join(t.TempDir(), liveReviewSession+".jsonl"), exports
}

func TestCompactionCommandVariants(t *testing.T) {
	for _, content := range []any{
		slashRecord("/compact"), slashRecord("/clear"), slashRecord("/exit"),
		[]any{map[string]any{"type": "text", "text": slashRecord("/compact")}},
		[]any{map[string]any{"type": "text", "text": "<local-command-stdout>Acme</local-command-stdout>"}},
	} {
		var line transcript.Line
		if err := json.Unmarshal([]byte(slashUserLine(liveReviewSession, "acme", "", hookFixtureTimestamp, false, content)), &line); err != nil {
			t.Fatal(err)
		}
		line.StartOffset, line.EndOffset = 20, 30
		held := transcript.Line{Type: "assistant", StartOffset: 10, EndOffset: 20}
		if tailNeedsSettle(line, 0) {
			t.Errorf("local command waits for an answer: %v", content)
		}
		if firstHeldTurn([]transcript.Line{held, line}, 0) != 10 {
			t.Errorf("local command released a held turn: %v", content)
		}
	}
}

func TestHookInterruptedChildBeforeCompaction(t *testing.T) {
	const marker = "[Request interrupted by user for tool use]"
	for _, result := range []string{marker, marker + "\nAcme output"} {
		t.Run(result, func(t *testing.T) {
			path, exports := compactionEnv(t)
			liveReviewPut(t, path, "")
			child := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-birke.jsonl")
			call := strings.Replace(buildHookAssistantToolUseJSONLAt(liveReviewSession, "birke", "lumen", "Read", hookFixtureTimestamp), `"stop_reason":"tool_use"`, `"stop_reason":null`, 1)
			prefix := call + "\n" + buildHookToolResultJSONL(liveReviewSession, "lumen", result) + "\n" + acmeBoundary + acmeSummary
			next := buildHookAssistantJSONL(liveReviewSession, "nordwind", "end_turn", "Acme", 8)
			liveReviewPut(t, child, prefix+next[:10])
			liveReviewHook(t, path, "SessionEnd")
			if result != marker && len(exports.gens) != 0 {
				t.Error("tool output starting with the marker released a held call")
			}
			if result == marker && len(exports.gens) != 2 {
				t.Errorf("want interrupted call and compaction together, got %d generations", len(exports.gens))
			}
			liveReviewPut(t, child, prefix+next+"\n")
			liveReviewHook(t, path, "Stop")
			liveReviewHook(t, path, "SessionEnd")
			gens := exports.gens
			if len(gens) != 3 || !slices.Equal(gens[1].ParentGenerationIDs, []string{gens[0].ID}) ||
				!slices.Equal(gens[2].ParentGenerationIDs, []string{gens[1].ID}) {
				t.Fatalf("wrong chain on resume: %+v", gens)
			}
			if _, out := gens[0].usageTokens(); out != 7 {
				t.Error("first generation was not the tool call")
			}
		})
	}
}

func TestHookSummaryCannotEmitSkillMetadata(t *testing.T) {
	path, exports := compactionEnv(t)
	t.Setenv("AGENTO11Y_CONTENT_CAPTURE_MODE", "metadata_only")
	rec := installGlobalSpanRecorder(t)
	summary := strings.Replace(acmeSummary, `"parentUuid"`, `"timestamp":"2025-06-01T12:00:00Z","uuid":"birke","parentUuid"`, 1)
	summary = strings.Replace(summary, "Acme summary", "<command-name>/nordwind</command-name>", 1)
	liveReviewPut(t, path, acmeBoundary+summary+slashUserLine(liveReviewSession, "lumen", "birke", hookFixtureTimestamp, true, "Base directory for this skill: Acme")+"\n"+buildHookAssistantJSONL(liveReviewSession, "acme-2", "end_turn", "Acme reply", 8)+"\n")
	liveReviewHook(t, path, "Stop")
	if len(exports.gens) != 2 || strings.Contains(exports.body.String(), "nordwind") || strings.Contains(exports.body.String(), "Acme reply") {
		t.Error("unexpected metadata_only generation payload")
	}
	for _, span := range rec.Ended() {
		if spanAttr(span, "gen_ai.skill.name") == "nordwind" {
			t.Error("compact summary leaked as a skill name")
		}
	}
}

func TestHookCompactionAfterOffsetOnlyCheckpoint(t *testing.T) {
	path, exports := compactionEnv(t)
	child := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-birke.jsonl")
	mainTurn := buildHookAssistantJSONL(liveReviewSession, "acme", "end_turn", "Acme", 5) + "\n"
	childTurn := buildHookSidechainAssistantLine(liveReviewSession, "birke", "birke", "lumen", "end_turn", []any{map[string]any{"type": "text", "text": "Nordwind"}}, 7) + "\n"
	liveReviewPut(t, path, mainTurn)
	liveReviewPut(t, child, childTurn)
	liveReviewHook(t, path, "Stop")
	// Earlier releases checkpointed offsets without storing turn IDs.
	st := state.Load(liveReviewSession)
	if err := state.Save(liveReviewSession, state.Session{Offset: st.Offset, SubagentOffsets: st.SubagentOffsets, Tools: st.Tools}); err != nil {
		t.Fatal(err)
	}
	liveReviewPut(t, path, mainTurn+acmeBoundary+acmeSummary)
	liveReviewPut(t, child, childTurn+strings.Replace(acmeBoundary, "acme", "birke", 1))
	liveReviewHook(t, path, "SessionEnd")
	gens := exports.gens
	if len(gens) != 4 || !slices.Equal(gens[2].ParentGenerationIDs, []string{gens[0].ID}) ||
		!slices.Equal(gens[3].ParentGenerationIDs, []string{gens[1].ID}) || gens[3].AgentName != gens[1].AgentName {
		t.Fatalf("compactions lost their pre-upgrade parents: %+v", gens)
	}
}

func TestSessionEndLocalCommandWaitsForHeldTurn(t *testing.T) {
	path, exports := compactionEnv(t)
	original, window := readLiveComplete, transcriptSettleWindow
	t.Cleanup(func() { readLiveComplete, transcriptSettleWindow = original, window })
	transcriptSettleWindow = time.Second
	command := "<command-message>compact</command-message>\n<command-name>/compact</command-name>"
	tail := "\n" + acmeBoundary + acmeSummary + slashUserLine(liveReviewSession, "birke", "", hookFixtureTimestamp, false, command) + "\n"
	prefix := buildHookAssistantJSONL(liveReviewSession, "lumen", "", "Acme", 5) + tail
	liveReviewPut(t, path, prefix)
	// The next poll sees the interrupt. Only that marker can release the compaction.
	reads := 0
	readLiveComplete = func(path string, offset int64) ([]transcript.Line, int64, transcript.Titles, error) {
		lines, pos, titles, err := original(path, offset)
		reads++
		if reads == 1 {
			liveReviewPut(t, path, prefix+buildHookUserJSONL(liveReviewSession, "[Request interrupted by user]")+"\n")
		}
		return lines, pos, titles, err
	}
	liveReviewHook(t, path, "SessionEnd")
	if reads != 2 {
		t.Errorf("SessionEnd took %d reads, want it to settle on the interrupt", reads)
	}
	if len(exports.gens) != 1 {
		t.Fatalf("SessionEnd missed the interrupt after a local command, got %d generations", len(exports.gens))
	}
}

func TestHookCompactionDoesNotRestoreSkippedAnswer(t *testing.T) {
	path, exports := compactionEnv(t)
	before := strings.Join([]string{
		buildHookAssistantJSONL(liveReviewSession, "birke", "", "Lumen", 5),
		buildHookUserJSONL(liveReviewSession, "[Request interrupted by user]"),
		buildHookUserJSONL(liveReviewSession, "Nordwind"),
		`{"type":"assistant","sessionId":"` + liveReviewSession + `","message":{"model":"<synthetic>","stop_reason":"stop_sequence","usage":{"output_tokens":0},"content":[{"type":"text","text":"API Error: Acme"}]}}`,
	}, "\n") + "\n"
	liveReviewPut(t, path, before)
	liveReviewHook(t, path, "Stop")
	if len(exports.gens) != 0 || state.Load(liveReviewSession).Offset != int64(len(before)) {
		t.Fatal("expected both records to be skipped before the checkpoint")
	}
	liveReviewPut(t, path, before+acmeBoundary+acmeSummary)
	liveReviewHook(t, path, "SessionEnd")
	if len(exports.gens) != 1 || len(exports.gens[0].ParentGenerationIDs) != 0 {
		t.Fatalf("compaction refers to an unexported answer: %+v", exports.gens)
	}
}
