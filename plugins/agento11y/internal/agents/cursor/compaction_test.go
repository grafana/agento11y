package cursor

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
)

// Cursor's preCompact hook (https://cursor.com/docs/agent/hooks) fires before
// it summarizes the context, on /compact and when the context fills up. It
// carries counts but no summary and no token usage, and nothing follows it.
// Each one must export as its own generation between the turns around it.
func TestHookPreCompactExportsCompactionGenerations(t *testing.T) {
	for _, mode := range []string{"full", "metadata_only"} {
		t.Run(mode, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(state, "config"))
			t.Setenv("HOME", state)
			workspace := t.TempDir()

			var (
				mu          sync.Mutex
				generations []map[string]any
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Generations []map[string]any `json:"generations"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, "invalid json", http.StatusBadRequest)
					return
				}
				results := make([]map[string]any, 0, len(request.Generations))
				mu.Lock()
				for _, g := range request.Generations {
					generations = append(generations, g)
					results = append(results, map[string]any{"generation_id": g["id"], "accepted": true})
				}
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
			}))
			defer server.Close()

			envconfig.PinAliasEnvBlank(t)
			t.Setenv("SIGIL_ENDPOINT", server.URL)
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "token")
			t.Setenv("SIGIL_PROTOCOL", "http")
			t.Setenv("SIGIL_USER_ID", "")
			t.Setenv("SIGIL_TAGS", "")
			t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", mode)
			t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
			t.Setenv("AGENTO11Y_AUTO_CODING_AGENT_TAGS", "false")

			base := map[string]any{
				"conversation_id": "conv-nordwind",
				"workspace_roots": []string{workspace},
				"user_email":      "robin@example.com",
				"cursor_version":  "2.0.1",
			}
			var logs bytes.Buffer
			send := func(event map[string]any) {
				t.Helper()
				payload := maps.Clone(base)
				maps.Copy(payload, event)
				raw, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				var stdout bytes.Buffer
				if err := Hook(context.Background(), bytes.NewReader(raw), &stdout, log.New(&logs, "", 0)); err != nil {
					t.Fatalf("Hook(%s): %v", event["hook_event_name"], err)
				}
				if event["hook_event_name"] == "preCompact" && stdout.Len() != 0 {
					t.Errorf("preCompact is observational, wrote %q", stdout.String())
				}
			}
			submit := func(generationID, prompt, at string) {
				t.Helper()
				send(map[string]any{"hook_event_name": "beforeSubmitPrompt", "generation_id": generationID, "prompt": prompt, "timestamp": at + ":01Z"})
			}
			finish := func(generationID, at string) {
				t.Helper()
				send(map[string]any{"hook_event_name": "afterAgentResponse", "generation_id": generationID, "text": "done", "model": "gpt-5", "timestamp": at + ":02Z"})
				send(map[string]any{"hook_event_name": "stop", "generation_id": generationID, "model": "gpt-5", "status": "completed", "loop_count": 0, "timestamp": at + ":03Z"})
			}
			preCompact := func(generationID, trigger, at string) map[string]any {
				return map[string]any{
					"hook_event_name":       "preCompact",
					"generation_id":         generationID,
					"model":                 "gpt-5",
					"trigger":               trigger,
					"context_usage_percent": 92.5,
					"context_tokens":        185000,
					"context_window_size":   200000,
					"message_count":         61,
					"messages_to_compact":   55,
					"is_first_compaction":   trigger == "auto",
					"timestamp":             at,
				}
			}

			send(map[string]any{"hook_event_name": "sessionStart", "session_id": "conv-nordwind", "timestamp": "2026-11-02T09:00:00Z"})
			submit("gen-1", "map the Acme invoice flow", "2026-11-02T09:00")
			finish("gen-1", "2026-11-02T09:00")
			// The context fills up in the middle of the second turn.
			submit("gen-2", "now refactor it", "2026-11-02T09:10")
			send(preCompact("gen-2", "auto", "2026-11-02T09:10:30Z"))
			finish("gen-2", "2026-11-02T09:10")
			// The user runs /compact between turns. Cursor delivering the same
			// payload twice must not export it twice.
			manual := preCompact("gen-3", "manual", "2026-11-02T09:20:00Z")
			send(manual)
			send(manual)
			submit("gen-3", "add tests", "2026-11-02T09:21")
			finish("gen-3", "2026-11-02T09:21")
			submit("gen-4", "update the docs", "2026-11-02T09:30")
			finish("gen-4", "2026-11-02T09:30")

			mu.Lock()
			defer mu.Unlock()
			var ids []string
			for _, g := range generations {
				ids = append(ids, g["id"].(string))
			}
			if len(generations) != 6 {
				t.Fatalf("exported %v, want 6 generations\nhook log:\n%s", ids, logs.String())
			}
			turn1, auto, turn2, manual1, turn3, turn4 := generations[0], generations[1], generations[2], generations[3], generations[4], generations[5]
			if turn1["id"] != "gen-1" || turn2["id"] != "gen-2" || turn3["id"] != "gen-3" || turn4["id"] != "gen-4" {
				t.Fatalf("turn ids out of order: %v", ids)
			}
			if !strings.Contains(logs.String(), "already handled, skipping the repeated delivery") {
				t.Errorf("redelivered preCompact was not skipped\nhook log:\n%s", logs.String())
			}
			if auto["id"] == manual1["id"] || strings.HasPrefix(auto["id"].(string), "gen-") {
				t.Errorf("compaction ids = %v, %v", auto["id"], manual1["id"])
			}

			for _, c := range []struct {
				gen    map[string]any
				reason string
				parent string
			}{
				{auto, "auto", "gen-1"},
				{manual1, "manual", "gen-2"},
			} {
				if got := exportedSessionFields(c.gen); got["cursor.call_kind"] != "compaction" || got["user_id"] != "robin@example.com" || got["version"] != "2.0.1" {
					t.Errorf("%s: session fields = %v", c.reason, got)
				}
				metadata, _ := c.gen["metadata"].(map[string]any)
				if metadata["cursor.compaction.reason"] != c.reason ||
					metadata["cursor.compaction.tokens_before"] != float64(185000) ||
					metadata["cursor.compaction.context_window_size"] != float64(200000) ||
					metadata["cursor.compaction.context_usage_percent"] != 92.5 ||
					metadata["cursor.compaction.message_count"] != float64(61) ||
					metadata["cursor.compaction.messages_to_compact"] != float64(55) {
					t.Errorf("%s: metadata = %v", c.reason, metadata)
				}
				if parents := parentIDs(c.gen); !reflect.DeepEqual(parents, []string{c.parent}) {
					t.Errorf("%s: parents = %v, want %s", c.reason, parents, c.parent)
				}
				// The SDK always sends a usage object; it must hold no counts.
				if usage, _ := c.gen["usage"].(map[string]any); c.gen["output"] != nil || c.gen["input"] != nil || len(usage) != 0 {
					t.Errorf("%s: output=%v input=%v usage=%v, want none", c.reason, c.gen["output"], c.gen["input"], c.gen["usage"])
				}
				if c.gen["stop_reason"] != "end_turn" || c.gen["operation_name"] != "generateText" {
					t.Errorf("%s: stop_reason=%v operation=%v", c.reason, c.gen["stop_reason"], c.gen["operation_name"])
				}
			}

			// The first turn after each compaction points at it; the turn
			// after that is back to having no parent.
			if parents := parentIDs(turn2); !reflect.DeepEqual(parents, []string{auto["id"].(string)}) {
				t.Errorf("turn after auto compaction: parents = %v", parents)
			}
			if parents := parentIDs(turn3); !reflect.DeepEqual(parents, []string{manual1["id"].(string)}) {
				t.Errorf("turn after manual compaction: parents = %v", parents)
			}
			if parents := parentIDs(turn4); len(parents) != 0 || len(parentIDs(turn1)) != 0 {
				t.Errorf("unrelated turns got parents: %v / %v", parentIDs(turn1), parents)
			}

			// The prompt after a compaction is still only what the user typed.
			raw, _ := json.Marshal(turn3["input"])
			if mode == "metadata_only" {
				if turn3["input"] != nil {
					t.Errorf("metadata_only turn input = %s", raw)
				}
			} else if !strings.Contains(string(raw), "add tests") || strings.Count(string(raw), `"text"`) != 1 {
				t.Errorf("turn after compaction input = %s", raw)
			}
		})
	}
}

func parentIDs(gen map[string]any) []string {
	raw, _ := gen["parent_generation_ids"].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, _ := v.(string)
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// A turn whose stop export fails is exported later by the sessionEnd sweep.
// It must keep the compaction it follows as its parent, and count as the
// latest turn for the next compaction.
func TestHookCompactionEdgesSurviveFailedStopExport(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(state, "config"))
	t.Setenv("HOME", state)

	var (
		mu          sync.Mutex
		generations []map[string]any
		rejecting   = true
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Generations []map[string]any `json:"generations"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, g := range request.Generations {
			if rejecting && g["id"] == "gen-2" {
				http.Error(w, "rejected", http.StatusBadRequest)
				return
			}
		}
		results := make([]map[string]any, 0, len(request.Generations))
		for _, g := range request.Generations {
			generations = append(generations, g)
			results = append(results, map[string]any{"generation_id": g["id"], "accepted": true})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer server.Close()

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

	var logs bytes.Buffer
	send := func(event map[string]any) {
		t.Helper()
		event["conversation_id"] = "conv-acme"
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if err := Hook(context.Background(), bytes.NewReader(raw), &bytes.Buffer{}, log.New(&logs, "", 0)); err != nil {
			t.Fatalf("Hook(%s): %v", event["hook_event_name"], err)
		}
	}
	turn := func(generationID, at string) {
		t.Helper()
		send(map[string]any{"hook_event_name": "beforeSubmitPrompt", "generation_id": generationID, "prompt": "next step", "timestamp": at + ":01Z"})
		send(map[string]any{"hook_event_name": "afterAgentResponse", "generation_id": generationID, "text": "done", "model": "gpt-5", "timestamp": at + ":02Z"})
		send(map[string]any{"hook_event_name": "stop", "generation_id": generationID, "model": "gpt-5", "status": "completed", "timestamp": at + ":03Z"})
	}
	compact := func(generationID, at string) {
		t.Helper()
		send(map[string]any{"hook_event_name": "preCompact", "generation_id": generationID, "model": "gpt-5", "trigger": "auto", "context_tokens": 150000, "timestamp": at})
	}

	turn("gen-1", "2026-11-03T10:00")
	compact("gen-1", "2026-11-03T10:05:00Z")
	turn("gen-2", "2026-11-03T10:10")
	if !strings.Contains(logs.String(), "gen=gen-2 (preserving fragment for sessionEnd retry)") {
		t.Fatalf("stop export of gen-2 did not fail\nhook log:\n%s", logs.String())
	}
	mu.Lock()
	rejecting = false
	mu.Unlock()
	send(map[string]any{"hook_event_name": "sessionEnd", "reason": "window_close", "timestamp": "2026-11-03T10:15:00Z"})
	compact("gen-3", "2026-11-03T10:20:00Z")
	turn("gen-3", "2026-11-03T10:25")

	mu.Lock()
	defer mu.Unlock()
	byID := map[string]map[string]any{}
	var order []string
	for _, g := range generations {
		id := g["id"].(string)
		byID[id] = g
		order = append(order, id)
	}
	if len(generations) != 5 || order[2] != "gen-2" {
		t.Fatalf("exported %v, want gen-1, compaction, gen-2 (from the sweep), compaction, gen-3\nhook log:\n%s", order, logs.String())
	}
	first, second := order[1], order[3]
	if got := parentIDs(byID["gen-2"]); !reflect.DeepEqual(got, []string{first}) {
		t.Errorf("swept turn parents = %v, want the compaction before it %s", got, first)
	}
	if got := parentIDs(byID[second]); !reflect.DeepEqual(got, []string{"gen-2"}) {
		t.Errorf("second compaction parents = %v, want the swept turn", got)
	}
	if got := parentIDs(byID["gen-3"]); !reflect.DeepEqual(got, []string{second}) {
		t.Errorf("turn after second compaction parents = %v, want %s", got, second)
	}
}

// preCompact is the only compaction signal, so a failed export must wait on
// disk for the sessionEnd sweep, which exports it once with the id and parent
// preCompact gave it. A confirmed export leaves nothing behind.
func TestHookFailedPreCompactExportIsRetriedAtSessionEnd(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(state, "config"))
	t.Setenv("HOME", state)

	var (
		mu          sync.Mutex
		generations []map[string]any
		rejecting   bool
	)
	isCompaction := func(g map[string]any) bool {
		tags, _ := g["tags"].(map[string]any)
		return tags["cursor.call_kind"] == "compaction"
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Generations []map[string]any `json:"generations"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, g := range request.Generations {
			if rejecting && isCompaction(g) {
				http.Error(w, "rejected", http.StatusBadRequest)
				return
			}
		}
		results := make([]map[string]any, 0, len(request.Generations))
		for _, g := range request.Generations {
			generations = append(generations, g)
			results = append(results, map[string]any{"generation_id": g["id"], "accepted": true})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer server.Close()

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

	var logs bytes.Buffer
	send := func(event map[string]any) {
		t.Helper()
		event["conversation_id"] = "conv-lumen"
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if err := Hook(context.Background(), bytes.NewReader(raw), &bytes.Buffer{}, log.New(&logs, "", 0)); err != nil {
			t.Fatalf("Hook(%s): %v", event["hook_event_name"], err)
		}
	}
	turn := func(generationID, at string) {
		t.Helper()
		send(map[string]any{"hook_event_name": "beforeSubmitPrompt", "generation_id": generationID, "prompt": "next step", "timestamp": at + ":01Z"})
		send(map[string]any{"hook_event_name": "stop", "generation_id": generationID, "model": "gpt-5", "status": "completed", "timestamp": at + ":03Z"})
	}
	compact := func(generationID, at string) {
		t.Helper()
		send(map[string]any{"hook_event_name": "preCompact", "generation_id": generationID, "trigger": "manual", "context_tokens": 120000, "timestamp": at})
	}
	sessionEnd := func(at string) {
		t.Helper()
		send(map[string]any{"hook_event_name": "sessionEnd", "reason": "window_close", "timestamp": at})
	}
	pending := func() int { return len(fragment.CompactionFilePaths("conv-lumen")) }

	turn("gen-1", "2026-11-04T08:00")
	mu.Lock()
	rejecting = true
	mu.Unlock()
	compact("gen-2", "2026-11-04T08:05:00Z")
	if !strings.Contains(logs.String(), "(preserving compaction for sessionEnd retry)") || pending() != 1 {
		t.Fatalf("failed preCompact export left %d records\nhook log:\n%s", pending(), logs.String())
	}
	mu.Lock()
	rejecting = false
	mu.Unlock()
	turn("gen-2", "2026-11-04T08:10")
	sessionEnd("2026-11-04T08:15:00Z")
	if pending() != 0 {
		t.Fatalf("sweep left %d compaction records\nhook log:\n%s", pending(), logs.String())
	}
	compact("gen-3", "2026-11-04T08:20:00Z")
	if pending() != 0 {
		t.Fatalf("confirmed preCompact export left %d records", pending())
	}
	sessionEnd("2026-11-04T08:25:00Z")

	mu.Lock()
	defer mu.Unlock()
	var compactions []map[string]any
	var turn2 map[string]any
	for _, g := range generations {
		if isCompaction(g) {
			compactions = append(compactions, g)
		}
		if g["id"] == "gen-2" {
			turn2 = g
		}
	}
	if len(compactions) != 2 || turn2 == nil {
		t.Fatalf("exported %d compactions (want 2, each once), turn 2 found=%v\nhook log:\n%s", len(compactions), turn2 != nil, logs.String())
	}
	retried, later := compactions[0], compactions[1]
	if got := parentIDs(retried); !reflect.DeepEqual(got, []string{"gen-1"}) {
		t.Errorf("retried compaction parents = %v, want gen-1", got)
	}
	if got := parentIDs(turn2); !reflect.DeepEqual(got, []string{retried["id"].(string)}) {
		t.Errorf("turn after the retried compaction parents = %v, want %v", got, retried["id"])
	}
	if got := parentIDs(later); !reflect.DeepEqual(got, []string{"gen-2"}) {
		t.Errorf("later compaction parents = %v, want gen-2", got)
	}
	metadata, _ := retried["metadata"].(map[string]any)
	if metadata["cursor.compaction.reason"] != "manual" || metadata["cursor.compaction.tokens_before"] != float64(120000) {
		t.Errorf("retried compaction metadata = %v", metadata)
	}
}
