package cursor

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
	logs bytes.Buffer

	mu          sync.Mutex
	reject      func(g map[string]any) bool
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
		var request struct {
			Generations []map[string]any `json:"generations"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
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
	return h
}

func (h *linkHarness) setReject(fn func(g map[string]any) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reject = fn
}

func (h *linkHarness) send(event map[string]any) {
	h.t.Helper()
	event["conversation_id"] = h.conv
	raw, err := json.Marshal(event)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := Hook(context.Background(), bytes.NewReader(raw), &bytes.Buffer{}, log.New(&h.logs, "", 0)); err != nil {
		h.t.Fatalf("Hook(%s): %v", event["hook_event_name"], err)
	}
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

// assertNoCycles walks the parent edges of every stored copy of every
// generation and fails when one leads back to where it started.
func (h *linkHarness) assertNoCycles() {
	h.t.Helper()
	h.mu.Lock()
	parents := map[string]map[string]bool{}
	for _, g := range h.generations {
		id := g["id"].(string)
		if parents[id] == nil {
			parents[id] = map[string]bool{}
		}
		for _, p := range parentIDs(g) {
			parents[id][p] = true
		}
	}
	h.mu.Unlock()
	const (
		unseen = iota
		walking
		done
	)
	state := map[string]int{}
	var walk func(id string, path []string)
	walk = func(id string, path []string) {
		switch state[id] {
		case walking:
			h.t.Errorf("parent edges form a cycle: %v -> %s", path, id)
			return
		case done:
			return
		}
		state[id] = walking
		for p := range parents[id] {
			walk(p, append(path, id))
		}
		state[id] = done
	}
	for id := range parents {
		walk(id, nil)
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

// Two compactions before the next stop, as a long turn can fill the context
// twice, form a chain: turn, first compaction, second compaction, the turn
// that follows.
func TestHookSecondCompactionBeforeStopChainsToTheFirst(t *testing.T) {
	h := newLinkHarness(t, "conv-nordwind")

	h.turn("gen-1", "2026-11-07T09:00")
	h.submit("gen-2", "2026-11-07T09:10")
	h.compact("gen-2", "2026-11-07T09:10:20Z", 150000)
	h.compact("gen-2", "2026-11-07T09:10:40Z", 170000)
	h.stop("gen-2", "2026-11-07T09:10")

	order, byID, count := h.exported()
	if len(order) != 4 {
		t.Fatalf("exported %v, want gen-1, two compactions, gen-2\nhook log:\n%s", order, h.logs.String())
	}
	first, second := order[1], order[2]
	if count[first] != 1 || count[second] != 1 {
		t.Fatalf("compactions stored %v, want each once", count)
	}
	if got := parentIDs(byID[first]); !reflect.DeepEqual(got, []string{"gen-1"}) {
		t.Errorf("first compaction parents = %v, want gen-1", got)
	}
	if got := parentIDs(byID[second]); !reflect.DeepEqual(got, []string{first}) {
		t.Errorf("second compaction parents = %v, want the first %s", got, first)
	}
	if got := parentIDs(byID["gen-2"]); !reflect.DeepEqual(got, []string{second}) {
		t.Errorf("turn after the compactions parents = %v, want %s", got, second)
	}
	h.assertNoCycles()
}

// A turn that never reaches stop, because the window closed mid-turn, is
// exported by the sessionEnd sweep. When it follows a compaction it claims
// it, so the turn after the reopened chat does not.
func TestHookSweptTurnClaimsThePendingCompaction(t *testing.T) {
	h := newLinkHarness(t, "conv-lumen")

	h.turn("gen-1", "2026-11-08T11:00")
	h.submit("gen-2", "2026-11-08T11:10")
	h.compact("gen-2", "2026-11-08T11:10:30Z", 160000)
	h.sessionEnd("2026-11-08T11:15:00Z")
	h.turn("gen-3", "2026-11-08T12:00")

	order, byID, _ := h.exported()
	if len(order) != 4 || order[2] != "gen-2" {
		t.Fatalf("exported %v, want gen-1, compaction, gen-2 from the sweep, gen-3\nhook log:\n%s", order, h.logs.String())
	}
	compaction := order[1]
	if got := parentIDs(byID["gen-2"]); !reflect.DeepEqual(got, []string{compaction}) {
		t.Errorf("swept turn parents = %v, want the compaction %s", got, compaction)
	}
	if got := parentIDs(byID["gen-3"]); len(got) != 0 {
		t.Errorf("turn after the swept one parents = %v, want none", got)
	}
	h.assertNoCycles()
}

// A turn an earlier failed sweep left on disk is older than a compaction in
// the reopened chat. The next sweep exports it without claiming that
// compaction, which follows it, so the turn after the compaction keeps the
// link and the graph has no cycle.
func TestHookLeftoverTurnDoesNotClaimALaterCompaction(t *testing.T) {
	h := newLinkHarness(t, "conv-birke")

	h.turn("gen-1", "2026-11-10T09:00")
	h.submit("gen-2", "2026-11-10T09:10")
	h.setReject(func(g map[string]any) bool { return g["id"] == "gen-2" })
	h.sessionEnd("2026-11-10T09:15:00Z")
	h.setReject(nil)
	// The chat is reopened, compacted, and closed before the next prompt.
	h.compact("gen-3", "2026-11-10T10:00:00Z", 140000)
	h.sessionEnd("2026-11-10T10:05:00Z")
	h.turn("gen-3", "2026-11-10T10:10")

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
// holds it, still exports the stranded turn. It must also close that turn, so
// a late Grok Build tool hook, which names the conversation instead of the
// turn, does not bring the turn back and make the next sweep export it again.
func TestHookSweepClosesTheOpenTurnWhenACompactionIsLocked(t *testing.T) {
	h := newLinkHarness(t, "conv-lumen")

	h.turn("gen-1", "2026-11-12T07:00")
	h.submit("gen-2", "2026-11-12T07:10")
	h.setReject(isCompactionGeneration)
	h.compact("gen-2", "2026-11-12T07:10:30Z", 130000)
	h.setReject(nil)
	paths := fragment.CompactionFilePaths("conv-lumen")
	if len(paths) != 1 {
		t.Fatalf("saved compactions = %v, want one\nhook log:\n%s", paths, h.logs.String())
	}
	// Another hook holds the record.
	if err := os.WriteFile(paths[0]+".lock", []byte("pid=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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

// With two stranded turns after a compaction, the one in progress when it
// happened claims it, not the newer one. When that turn is the one the
// compaction follows, it cannot claim, and the next turn after the
// compaction does.
func TestHookSweepGivesTheCompactionToTheTurnItBelongsTo(t *testing.T) {
	t.Run("open turn first", func(t *testing.T) {
		h := newLinkHarness(t, "conv-acme")
		h.turn("gen-1", "2026-11-13T09:00")
		h.submit("gen-2", "2026-11-13T09:10")
		h.compact("gen-2", "2026-11-13T09:10:30Z", 150000)
		// The window crashed; the chat is reopened and crashes again.
		h.submit("gen-3", "2026-11-13T09:20")
		h.sessionEnd("2026-11-13T09:25:00Z")

		order, byID, _ := h.exported()
		if len(order) != 4 {
			t.Fatalf("exported %v\nhook log:\n%s", order, h.logs.String())
		}
		compaction := order[1]
		if got := parentIDs(byID["gen-2"]); !reflect.DeepEqual(got, []string{compaction}) {
			t.Errorf("gen-2 parents = %v, want the compaction %s", got, compaction)
		}
		if got := parentIDs(byID["gen-3"]); len(got) != 0 {
			t.Errorf("gen-3 parents = %v, want none", got)
		}
		h.assertNoCycles()
	})
	t.Run("falls through past the turn it follows", func(t *testing.T) {
		h := newLinkHarness(t, "conv-nordwind")
		h.turn("gen-1", "2026-11-13T10:00")
		h.submit("gen-2", "2026-11-13T10:10")
		// The first sweep fails, so gen-2 stays the open turn.
		h.setReject(func(g map[string]any) bool { return g["id"] == "gen-2" })
		h.sessionEnd("2026-11-13T10:15:00Z")
		h.setReject(nil)
		h.compact("gen-2", "2026-11-13T11:00:00Z", 120000)
		h.submit("gen-3", "2026-11-13T11:05")
		h.sessionEnd("2026-11-13T11:10:00Z")

		order, byID, _ := h.exported()
		if len(order) != 4 {
			t.Fatalf("exported %v\nhook log:\n%s", order, h.logs.String())
		}
		compaction := order[1]
		if got := parentIDs(byID[compaction]); !reflect.DeepEqual(got, []string{"gen-2"}) {
			t.Errorf("compaction parents = %v, want gen-2", got)
		}
		if got := parentIDs(byID["gen-3"]); !reflect.DeepEqual(got, []string{compaction}) {
			t.Errorf("gen-3 parents = %v, want the compaction %s", got, compaction)
		}
		h.assertNoCycles()
	})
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

func TestCompactionHooksIsolateWindowsAccount(t *testing.T) {
	// os.UserConfigDir uses APPDATA on Windows even with HOME and XDG set.
	t.Setenv("APPDATA", t.TempDir())
	newLinkHarness(t, "Acme")
	if os.Getenv("APPDATA") != os.Getenv("XDG_CONFIG_HOME") {
		t.Fatal("Windows account lookup still uses the inherited config directory")
	}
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
	if len(order) != 6 || count["Acme"] != 2 || len(parentIDs(gens["Acme"])) != 0 ||
		!reflect.DeepEqual(parentIDs(gens[order[2]]), []string{"Birke"}) ||
		!reflect.DeepEqual(parentIDs(gens["Lumen"]), []string{order[4]}) {
		t.Errorf("exports %v, counts %v, resumed turn parents %v", order, count, parentIDs(gens["Lumen"]))
	}
}
