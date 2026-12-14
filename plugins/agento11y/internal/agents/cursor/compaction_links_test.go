package cursor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
)

// linkHarness runs hook payloads for one conversation against a backend that
// stores every generation it accepts. reject makes it refuse a batch.
type linkHarness struct {
	t    *testing.T
	conv string
	url  string
	// base holds fields every payload carries unless it sets them itself.
	base map[string]any
	logs bytes.Buffer

	mu          sync.Mutex
	reject      func(g map[string]any) bool
	metrics     func(w http.ResponseWriter, body []byte)
	generations []map[string]any
}

func isolateCompactionHooks(t *testing.T) {
	t.Helper()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(state, "config"))
	t.Setenv("APPDATA", filepath.Join(state, "config"))
	t.Setenv("HOME", state)
}

func newLinkHarness(t *testing.T, conv string) *linkHarness {
	t.Helper()
	isolateCompactionHooks(t)

	h := &linkHarness{t: t, conv: conv}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.URL.Path == "/v1/metrics" {
			if h.metrics == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			h.metrics(w, body)
			return
		}
		var request struct {
			Generations []map[string]any `json:"generations"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		for _, g := range request.Generations {
			if h.reject != nil && h.reject(g) {
				http.Error(w, "rejected", http.StatusBadRequest)
				return
			}
		}
		results := make([]map[string]any, 0, len(request.Generations))
		for _, g := range request.Generations {
			h.generations = append(h.generations, g)
			results = append(results, map[string]any{"generation_id": g["id"], "accepted": true})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(server.Close)
	h.url = server.URL

	envconfig.PinAliasEnvBlank(t)
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	t.Setenv("SIGIL_PROTOCOL", "http")
	t.Setenv("SIGIL_USER_ID", "")
	t.Setenv("SIGIL_TAGS", "")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "full")
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("AGENTO11Y_AUTO_CODING_AGENT_TAGS", "false")
	// One retry instead of five keeps a rejected export at 0.1 s, not 3.1 s.
	t.Setenv("AGENTO11Y_MAX_RETRIES", "1")
	return h
}

func (h *linkHarness) setReject(fn func(g map[string]any) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reject = fn
}

// onMetrics serves the OTLP metrics posts with fn, under the harness lock.
func (h *linkHarness) onMetrics(fn func(w http.ResponseWriter, body []byte)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.metrics = fn
}

// send runs one hook and returns what it wrote to stdout.
func (h *linkHarness) send(event map[string]any) string {
	h.t.Helper()
	for k, v := range h.base {
		if _, ok := event[k]; !ok {
			event[k] = v
		}
	}
	event["conversation_id"] = h.conv
	raw, err := json.Marshal(event)
	if err != nil {
		h.t.Fatal(err)
	}
	var stdout bytes.Buffer
	if err := Hook(context.Background(), bytes.NewReader(raw), &stdout, log.New(&h.logs, "", 0)); err != nil {
		h.t.Fatalf("Hook(%s): %v", event["hook_event_name"], err)
	}
	return stdout.String()
}

func (h *linkHarness) submit(generationID, at string) {
	h.t.Helper()
	h.send(map[string]any{"hook_event_name": "beforeSubmitPrompt", "generation_id": generationID, "prompt": "next step for Acme", "timestamp": at + ":01Z"})
	h.send(map[string]any{"hook_event_name": "afterAgentResponse", "generation_id": generationID, "text": "done", "model": "gpt-5", "timestamp": at + ":02Z"})
}

func (h *linkHarness) stop(generationID, at string) {
	h.t.Helper()
	h.send(map[string]any{"hook_event_name": "stop", "generation_id": generationID, "model": "gpt-5", "status": "completed", "timestamp": at + ":03Z"})
}

func (h *linkHarness) turn(generationID, at string) {
	h.t.Helper()
	h.submit(generationID, at)
	h.stop(generationID, at)
}

func (h *linkHarness) compact(generationID, at string, tokens int) {
	h.t.Helper()
	h.send(map[string]any{"hook_event_name": "preCompact", "generation_id": generationID, "model": "gpt-5", "trigger": "auto", "context_tokens": tokens, "timestamp": at})
}

func (h *linkHarness) sessionEnd(at string) {
	h.t.Helper()
	h.send(map[string]any{"hook_event_name": "sessionEnd", "reason": "window_close", "timestamp": at})
}

// exported lists the stored generations in order, and how often each id was
// stored.
func (h *linkHarness) exported() (order []string, byID map[string]map[string]any, count map[string]int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	byID = map[string]map[string]any{}
	count = map[string]int{}
	for _, g := range h.generations {
		id := g["id"].(string)
		if count[id] == 0 {
			order = append(order, id)
		}
		byID[id] = g
		count[id]++
	}
	return order, byID, count
}

// stored counts every generation the backend stored, copies included.
func (h *linkHarness) stored() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.generations)
}

// assertNoCycles walks the parent edges of every stored copy of every
// generation and fails when one leads back to where it started.
func (h *linkHarness) assertNoCycles() {
	h.t.Helper()
	h.mu.Lock()
	parents := map[string][]string{}
	for _, g := range h.generations {
		id := g["id"].(string)
		parents[id] = append(parents[id], parentIDs(g)...)
	}
	h.mu.Unlock()
	state := map[string]int{} // 1 while walking, 2 when done
	var cyclic func(id string) bool
	cyclic = func(id string) bool {
		switch state[id] {
		case 1:
			return true
		case 2:
			return false
		}
		state[id] = 1
		if slices.ContainsFunc(parents[id], cyclic) {
			return true
		}
		state[id] = 2
		return false
	}
	for id := range parents {
		if cyclic(id) {
			h.t.Errorf("parent edges from %s form a cycle: %v", id, parents)
			return
		}
	}
}

func isCompactionGeneration(g map[string]any) bool {
	tags, _ := g["tags"].(map[string]any)
	return tags["cursor.call_kind"] == "compaction"
}

// A turn whose stop export fails is finished, and the sessionEnd sweep
// exports it later under the same id. A compaction between that turn and the
// next one follows it, not the turn before it.
func TestHookCompactionAfterFailedStopLinksTheFinishedTurn(t *testing.T) {
	h := newLinkHarness(t, "conv-acme")

	h.turn("gen-1", "2026-11-06T10:00")
	h.setReject(func(g map[string]any) bool { return g["id"] == "gen-2" })
	h.turn("gen-2", "2026-11-06T10:10")
	h.setReject(nil)
	h.compact("gen-2", "2026-11-06T10:15:00Z", 150000)
	h.turn("gen-3", "2026-11-06T10:20")
	h.sessionEnd("2026-11-06T10:30:00Z")

	order, byID, count := h.exported()
	if len(order) != 4 || count["gen-2"] != 1 {
		t.Fatalf("exported %v (%v), want gen-1, compaction, gen-3 and gen-2 from the sweep, each once\nhook log:\n%s", order, count, h.logs.String())
	}
	compaction := order[1]
	if !isCompactionGeneration(byID[compaction]) {
		t.Fatalf("second export %s is not the compaction: %v", compaction, order)
	}
	if got := parentIDs(byID[compaction]); !reflect.DeepEqual(got, []string{"gen-2"}) {
		t.Errorf("compaction parents = %v, want the finished turn gen-2", got)
	}
	if got := parentIDs(byID["gen-3"]); !reflect.DeepEqual(got, []string{compaction}) {
		t.Errorf("turn after the compaction parents = %v, want %s", got, compaction)
	}
	h.assertNoCycles()
}

// A turn an earlier failed sweep left on disk is older than a compaction in
// the reopened chat, and the compaction follows it. The next sweep exports it
// without claiming that compaction, and the next turn after the compaction
// takes it, whether a later sweep or that same sweep exports the turn.
func TestHookLeftoverTurnDoesNotClaimALaterCompaction(t *testing.T) {
	for _, tc := range []struct {
		name string
		next func(h *linkHarness)
	}{
		{"next turn after the sweep", func(h *linkHarness) {
			h.sessionEnd("2026-11-10T10:05:00Z")
			h.turn("gen-3", "2026-11-10T10:10")
		}},
		{"next turn in the same sweep", func(h *linkHarness) {
			h.submit("gen-3", "2026-11-10T10:05")
			h.sessionEnd("2026-11-10T10:10:00Z")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLinkHarness(t, "conv-birke")
			h.turn("gen-1", "2026-11-10T09:00")
			h.submit("gen-2", "2026-11-10T09:10")
			// The first sweep fails, so gen-2 stays on disk and stays the open turn.
			h.setReject(func(g map[string]any) bool { return g["id"] == "gen-2" })
			h.sessionEnd("2026-11-10T09:15:00Z")
			h.setReject(nil)
			// The chat is reopened and compacted.
			h.compact("gen-3", "2026-11-10T10:00:00Z", 140000)
			tc.next(h)

			order, byID, count := h.exported()
			if len(order) != 4 || count["gen-2"] != 1 {
				t.Fatalf("exported %v (%v), want gen-1, compaction, gen-2 from the sweep, gen-3, each once\nhook log:\n%s", order, count, h.logs.String())
			}
			compaction := order[1]
			if !isCompactionGeneration(byID[compaction]) {
				t.Fatalf("second export %s is not the compaction: %v", compaction, order)
			}
			if got := parentIDs(byID[compaction]); !reflect.DeepEqual(got, []string{"gen-2"}) {
				t.Errorf("compaction parents = %v, want the leftover turn gen-2", got)
			}
			if got := parentIDs(byID["gen-2"]); len(got) != 0 {
				t.Errorf("leftover turn parents = %v, want none", got)
			}
			if got := parentIDs(byID["gen-3"]); !reflect.DeepEqual(got, []string{compaction}) {
				t.Errorf("turn after the compaction parents = %v, want %s", got, compaction)
			}
			h.assertNoCycles()
		})
	}
}

// Cursor can deliver a preCompact again after the compaction was claimed by
// a turn or followed by another compaction. The compaction keeps the parent
// it was exported with, is not exported again, and no later turn claims it.
func TestHookRedeliveredCompactionKeepsItsEdge(t *testing.T) {
	h := newLinkHarness(t, "conv-acme")

	h.turn("gen-1", "2026-11-11T08:00")
	h.submit("gen-2", "2026-11-11T08:10")
	h.compact("gen-2", "2026-11-11T08:10:20Z", 150000)
	h.compact("gen-2", "2026-11-11T08:10:40Z", 170000)
	// The first compaction again, after the second followed it.
	h.compact("gen-2", "2026-11-11T08:10:20Z", 150000)
	h.stop("gen-2", "2026-11-11T08:10")
	// The second again, after gen-2 claimed it.
	h.compact("gen-2", "2026-11-11T08:10:40Z", 170000)
	h.turn("gen-3", "2026-11-11T08:20")

	order, _, count := h.exported()
	if len(order) != 5 {
		t.Fatalf("exported %v, want gen-1, two compactions, gen-2, gen-3\nhook log:\n%s", order, h.logs.String())
	}
	first, second := order[1], order[2]
	for _, id := range []string{first, second} {
		if count[id] != 1 {
			t.Errorf("compaction %s stored %d times, want once", id, count[id])
		}
	}
	want := map[string][]string{first: {"gen-1"}, second: {first}, "gen-2": {second}, "gen-3": nil}
	h.mu.Lock()
	for _, g := range h.generations {
		id := g["id"].(string)
		if w, ok := want[id]; ok && !reflect.DeepEqual(parentIDs(g), w) {
			t.Errorf("%s parents = %v, want %v", id, parentIDs(g), w)
		}
	}
	h.mu.Unlock()
	h.assertNoCycles()
}

// A sweep that cannot lock a compaction record, because a preCompact still
// holds it, leaves the record alone: not exported, not removed. It still
// exports a stranded turn, and must close it, so a late Grok Build tool hook,
// which names the conversation instead of the turn, does not bring the turn
// back and make the next sweep export it again. Each sweep that meets the
// lock waits out fragmentstore's 2 s lock timeout.
func TestHookSweepLeavesALockedCompactionAndClosesTheTurn(t *testing.T) {
	h := newLinkHarness(t, "conv-lumen")

	h.turn("gen-1", "2026-11-12T07:00")
	h.setReject(isCompactionGeneration)
	h.compact("gen-1", "2026-11-12T07:05:00Z", 130000)
	h.setReject(nil)
	paths := fragment.CompactionFilePaths("conv-lumen")
	if len(paths) != 1 {
		t.Fatalf("saved compactions = %v, want one\nhook log:\n%s", paths, h.logs.String())
	}
	// Another hook holds the record.
	if err := os.WriteFile(paths[0]+".lock", []byte("pid=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.sessionEnd("2026-11-12T07:06:00Z")
	order, byID, _ := h.exported()
	for _, id := range order {
		if isCompactionGeneration(byID[id]) {
			t.Errorf("sweep exported compaction %s, which another hook holds", id)
		}
	}
	if left := fragment.CompactionFilePaths("conv-lumen"); len(left) != 1 {
		t.Errorf("sweep removed a held compaction: %v", left)
	}
	if !strings.Contains(h.logs.String(), "is held by another hook, leaving it") {
		t.Errorf("sweep did not report the held compaction\nhook log:\n%s", h.logs.String())
	}

	h.submit("gen-2", "2026-11-12T07:10")
	h.sessionEnd("2026-11-12T07:15:00Z")
	h.send(map[string]any{"hook_event_name": "postToolUse", "generation_id": "conv-lumen", "tool_name": "Shell", "tool_use_id": "call-1", "timestamp": "2026-11-12T07:15:05Z"})
	if err := os.Remove(paths[0] + ".lock"); err != nil {
		t.Fatal(err)
	}
	h.sessionEnd("2026-11-12T07:20:00Z")

	order, _, count := h.exported()
	if count["gen-2"] != 1 {
		t.Fatalf("gen-2 stored %d times, want once (exported %v)\nhook log:\n%s", count["gen-2"], order, h.logs.String())
	}
	h.assertNoCycles()
}

// A turn that never reaches stop, because the window closed, is exported by
// the sessionEnd sweep. With two such turns after a compaction, the one in
// progress when it happened claims it, even when its start is unknown and a
// sort by start would put the newer turn first. The turn after the reopened
// chat finds the compaction claimed.
func TestHookSweepGivesTheCompactionToTheTurnInProgress(t *testing.T) {
	h := newLinkHarness(t, "conv-acme")
	h.turn("gen-1", "2026-11-13T09:00")
	// Timestamps the hooks cannot parse leave gen-2's start unknown.
	h.send(map[string]any{"hook_event_name": "beforeSubmitPrompt", "generation_id": "gen-2", "prompt": "next step for Acme", "timestamp": "2026-11-13 09:10:01"})
	h.send(map[string]any{"hook_event_name": "afterAgentResponse", "generation_id": "gen-2", "text": "done", "model": "gpt-5", "timestamp": "2026-11-13 09:10:02"})
	h.compact("gen-2", "2026-11-13T09:10:30Z", 150000)
	// The window crashed; the chat is reopened and crashes again.
	h.submit("gen-3", "2026-11-13T09:20")
	h.sessionEnd("2026-11-13T09:25:00Z")
	h.turn("gen-4", "2026-11-13T09:30")

	order, byID, _ := h.exported()
	if len(order) != 5 || !isCompactionGeneration(byID[order[1]]) {
		t.Fatalf("exported %v, want gen-1, compaction, the two swept turns, gen-4\nhook log:\n%s", order, h.logs.String())
	}
	compaction := order[1]
	if got := parentIDs(byID["gen-2"]); !reflect.DeepEqual(got, []string{compaction}) {
		t.Errorf("gen-2 parents = %v, want the compaction %s", got, compaction)
	}
	for _, id := range []string{"gen-3", "gen-4"} {
		if got := parentIDs(byID[id]); len(got) != 0 {
			t.Errorf("%s parents = %v, want none", id, got)
		}
	}
	h.assertNoCycles()
}

// A stop that arrives late, after the next turn was submitted and compacted,
// does not take that turn's compaction.
func TestHookLateStopDoesNotClaimTheNextTurnsCompaction(t *testing.T) {
	h := newLinkHarness(t, "conv-birke")
	h.submit("gen-1", "2026-11-14T08:00")
	h.submit("gen-2", "2026-11-14T08:05")
	h.compact("gen-2", "2026-11-14T08:05:30Z", 160000)
	h.stop("gen-1", "2026-11-14T08:00")
	h.stop("gen-2", "2026-11-14T08:05")

	order, byID, _ := h.exported()
	if len(order) != 3 {
		t.Fatalf("exported %v\nhook log:\n%s", order, h.logs.String())
	}
	compaction := order[0]
	if !isCompactionGeneration(byID[compaction]) {
		t.Fatalf("first export %s is not the compaction: %v", compaction, order)
	}
	if got := parentIDs(byID["gen-1"]); len(got) != 0 {
		t.Errorf("late gen-1 parents = %v, want none", got)
	}
	if got := parentIDs(byID["gen-2"]); !reflect.DeepEqual(got, []string{compaction}) {
		t.Errorf("gen-2 parents = %v, want the compaction %s", got, compaction)
	}
	h.assertNoCycles()
}

// Cursor does not always give beforeSubmitPrompt a generation_id, so the
// session names no open turn. The turn's first hook with an id creates its
// fragment, and a compaction later in that turn still belongs to it: the
// turn claims it, not the next one.
func TestHookMidTurnCompactionLinksWithoutAPromptGenerationID(t *testing.T) {
	h := newLinkHarness(t, "conv-birke")

	h.turn("gen-1", "2026-11-21T09:00")
	h.send(map[string]any{"hook_event_name": "beforeSubmitPrompt", "prompt": "next step for Acme", "timestamp": "2026-11-21T09:10:01Z"})
	h.send(map[string]any{"hook_event_name": "afterAgentThought", "generation_id": "gen-2", "text": "thinking", "timestamp": "2026-11-21T09:10:02Z"})
	h.compact("gen-2", "2026-11-21T09:10:30Z", 150000)
	h.send(map[string]any{"hook_event_name": "afterAgentResponse", "generation_id": "gen-2", "text": "done", "model": "gpt-5", "timestamp": "2026-11-21T09:10:40Z"})
	h.stop("gen-2", "2026-11-21T09:10")
	h.turn("gen-3", "2026-11-21T09:20")

	order, byID, _ := h.exported()
	if len(order) != 4 {
		t.Fatalf("exported %v, want gen-1, compaction, gen-2, gen-3\nhook log:\n%s", order, h.logs.String())
	}
	compaction := order[1]
	if got := parentIDs(byID["gen-2"]); !reflect.DeepEqual(got, []string{compaction}) {
		t.Errorf("gen-2 parents = %v, want its compaction %s", got, compaction)
	}
	if got := parentIDs(byID["gen-3"]); len(got) != 0 {
		t.Errorf("gen-3 parents = %v, want none", got)
	}
	h.assertNoCycles()
}

// A late tool keeps the conversation ID across sweeps. If that ID both
// parents a compaction and claims a later one, the chain becomes a cycle.
func TestHookLateToolCannotConsumeCompaction(t *testing.T) {
	h := newLinkHarness(t, "Acme")
	h.turn("Birke", "2026-11-21T09:00")
	h.send(map[string]any{"hook_event_name": "postToolUse", "generation_id": "Acme", "tool_name": "Lumen", "timestamp": "2026-11-21T09:01:00Z"})
	h.sessionEnd("2026-11-21T09:02:00Z")
	h.compact("Birke", "2026-11-21T09:03:00Z", 140000)
	h.turn("Nordwind", "2026-11-21T09:04")
	h.compact("Nordwind", "2026-11-21T09:05:00Z", 150000)
	h.send(map[string]any{"hook_event_name": "postToolUse", "generation_id": "Acme", "tool_name": "Birke", "timestamp": "2026-11-21T09:06:00Z"})
	h.sessionEnd("2026-11-21T09:07:00Z")
	h.turn("Lumen", "2026-11-21T09:08")

	h.assertNoCycles()
	order, gens, count := h.exported()
	if len(order) != 6 || !isCompactionGeneration(gens[order[2]]) || !isCompactionGeneration(gens[order[4]]) {
		t.Fatalf("exported %v, want Birke, the late tool Acme, a compaction, Nordwind, a compaction, Lumen\nhook log:\n%s", order, h.logs.String())
	}
	if count["Acme"] != 2 {
		t.Errorf("late tool Acme stored %d times, want once per sweep", count["Acme"])
	}
	if got := parentIDs(gens["Acme"]); len(got) != 0 {
		t.Errorf("late tool parents = %v, want none: it must not claim a compaction", got)
	}
	if got := parentIDs(gens[order[2]]); !reflect.DeepEqual(got, []string{"Birke"}) {
		t.Errorf("first compaction parents = %v, want the turn Birke, not the late tool", got)
	}
	if got := parentIDs(gens["Lumen"]); !reflect.DeepEqual(got, []string{order[4]}) {
		t.Errorf("resumed turn parents = %v, want the second compaction %s", got, order[4])
	}
}
