package cursor

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
)

// Cursor's preCompact hook (https://cursor.com/docs/agent/hooks) fires before
// it summarizes the context, on /compact and when the context fills up. It
// carries counts but no summary and no token usage, and nothing follows it.
// Each one must export as its own generation between the turns around it.
func TestHookPreCompactExportsCompactionGenerations(t *testing.T) {
	h := newLinkHarness(t, "conv-nordwind")
	h.base = map[string]any{
		"workspace_roots": []string{t.TempDir()},
		"user_email":      "robin@example.com",
		"cursor_version":  "2.0.1",
	}
	preCompact := func(generationID, trigger, at string) {
		t.Helper()
		out := h.send(map[string]any{
			"hook_event_name":       "preCompact",
			"generation_id":         generationID,
			"model":                 "claude-sonnet-4-6",
			"trigger":               trigger,
			"context_usage_percent": 92.5,
			// A count sent as a float must decode and still count as whole.
			"context_tokens":      json.Number("185000.0"),
			"context_window_size": 200000,
			"message_count":       61,
			"messages_to_compact": 55,
			"is_first_compaction": trigger == "auto",
			"timestamp":           at,
		})
		if out != "" {
			t.Errorf("preCompact is observational, wrote %q", out)
		}
	}

	h.send(map[string]any{"hook_event_name": "sessionStart", "session_id": "conv-nordwind", "timestamp": "2026-11-02T09:00:00Z"})
	h.turn("gen-1", "2026-11-02T09:00")
	// The context fills up in the middle of the second turn.
	h.submit("gen-2", "2026-11-02T09:10")
	preCompact("gen-2", "auto", "2026-11-02T09:10:30Z")
	h.stop("gen-2", "2026-11-02T09:10")
	// The user runs /compact between turns. Cursor delivering the same
	// payload twice must not export it twice.
	preCompact("gen-3", "manual", "2026-11-02T09:20:00Z")
	preCompact("gen-3", "manual", "2026-11-02T09:20:00Z")
	h.turn("gen-3", "2026-11-02T09:21")
	h.turn("gen-4", "2026-11-02T09:30")

	order, byID, count := h.exported()
	if len(order) != 6 || h.stored() != 6 {
		t.Fatalf("exported %v (%v), want 6 generations, each once\nhook log:\n%s", order, count, h.logs.String())
	}
	if !reflect.DeepEqual([]string{order[0], order[2], order[4], order[5]}, []string{"gen-1", "gen-2", "gen-3", "gen-4"}) {
		t.Fatalf("turn ids out of order: %v", order)
	}
	turn1, auto, turn2, manual, turn3, turn4 := byID[order[0]], byID[order[1]], byID[order[2]], byID[order[3]], byID[order[4]], byID[order[5]]
	if !strings.Contains(h.logs.String(), "already handled, skipping the repeated delivery") {
		t.Errorf("redelivered preCompact was not skipped\nhook log:\n%s", h.logs.String())
	}
	if auto["id"] == manual["id"] || strings.HasPrefix(auto["id"].(string), "gen-") {
		t.Errorf("compaction ids = %v, %v", auto["id"], manual["id"])
	}

	for _, c := range []struct {
		gen    map[string]any
		reason string
		parent string
	}{
		{auto, "auto", "gen-1"},
		{manual, "manual", "gen-2"},
	} {
		if got := exportedSessionFields(c.gen); got["cursor.call_kind"] != "compaction" || got["user_id"] != "robin@example.com" || got["version"] != "2.0.1" {
			t.Errorf("%s: session fields = %v", c.reason, got)
		}
		if model, _ := c.gen["model"].(map[string]any); model["name"] != "claude-sonnet-4-6" {
			t.Errorf("%s: model = %v, want the payload's", c.reason, c.gen["model"])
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

	// The first turn after each compaction points at it; the turn after that
	// is back to having no parent.
	if parents := parentIDs(turn2); !reflect.DeepEqual(parents, []string{auto["id"].(string)}) {
		t.Errorf("turn after auto compaction: parents = %v", parents)
	}
	if parents := parentIDs(turn3); !reflect.DeepEqual(parents, []string{manual["id"].(string)}) {
		t.Errorf("turn after manual compaction: parents = %v", parents)
	}
	if parents := parentIDs(turn4); len(parents) != 0 || len(parentIDs(turn1)) != 0 {
		t.Errorf("unrelated turns got parents: %v / %v", parentIDs(turn1), parents)
	}

	// The prompt after a compaction is still only what the user typed.
	if raw, _ := json.Marshal(turn3["input"]); !strings.Contains(string(raw), "next step for Acme") || strings.Count(string(raw), `"text"`) != 1 {
		t.Errorf("turn after compaction input = %s", raw)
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
	h := newLinkHarness(t, "conv-acme")

	h.turn("gen-1", "2026-11-03T10:00")
	h.compact("gen-1", "2026-11-03T10:05:00Z", 150000)
	h.setReject(func(g map[string]any) bool { return g["id"] == "gen-2" })
	h.turn("gen-2", "2026-11-03T10:10")
	if !strings.Contains(h.logs.String(), "gen=gen-2 (preserving fragment for sessionEnd retry)") {
		t.Fatalf("stop export of gen-2 did not fail\nhook log:\n%s", h.logs.String())
	}
	h.setReject(nil)
	h.sessionEnd("2026-11-03T10:15:00Z")
	h.compact("gen-3", "2026-11-03T10:20:00Z", 150000)
	h.turn("gen-3", "2026-11-03T10:25")

	order, byID, count := h.exported()
	if len(order) != 5 || h.stored() != 5 || order[2] != "gen-2" {
		t.Fatalf("exported %v (%v), want gen-1, compaction, gen-2 (from the sweep), compaction, gen-3\nhook log:\n%s", order, count, h.logs.String())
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
	h := newLinkHarness(t, "conv-lumen")
	compact := func(generationID, at string) {
		t.Helper()
		h.send(map[string]any{"hook_event_name": "preCompact", "generation_id": generationID, "trigger": "manual", "context_tokens": 120000, "timestamp": at})
	}
	pending := func() int { return len(fragment.CompactionFilePaths("conv-lumen")) }

	h.turn("gen-1", "2026-11-04T08:00")
	h.setReject(isCompactionGeneration)
	compact("gen-2", "2026-11-04T08:05:00Z")
	if !strings.Contains(h.logs.String(), "(preserving compaction for sessionEnd retry)") || pending() != 1 {
		t.Fatalf("failed preCompact export left %d records\nhook log:\n%s", pending(), h.logs.String())
	}
	h.setReject(nil)
	h.turn("gen-2", "2026-11-04T08:10")
	h.sessionEnd("2026-11-04T08:15:00Z")
	if pending() != 0 {
		t.Fatalf("sweep left %d compaction records\nhook log:\n%s", pending(), h.logs.String())
	}
	compact("gen-3", "2026-11-04T08:20:00Z")
	if pending() != 0 {
		t.Fatalf("confirmed preCompact export left %d records", pending())
	}
	h.sessionEnd("2026-11-04T08:25:00Z")

	order, byID, count := h.exported()
	var compactions []string
	for _, id := range order {
		if isCompactionGeneration(byID[id]) && count[id] == 1 {
			compactions = append(compactions, id)
		}
	}
	if len(compactions) != 2 || byID["gen-2"] == nil {
		t.Fatalf("exported %v (%v), want two compactions, each once, and gen-2\nhook log:\n%s", order, count, h.logs.String())
	}
	retried, later := byID[compactions[0]], byID[compactions[1]]
	if got := parentIDs(retried); !reflect.DeepEqual(got, []string{"gen-1"}) {
		t.Errorf("retried compaction parents = %v, want gen-1", got)
	}
	if got := parentIDs(byID["gen-2"]); !reflect.DeepEqual(got, []string{compactions[0]}) {
		t.Errorf("turn after the retried compaction parents = %v, want %v", got, compactions[0])
	}
	if got := parentIDs(later); !reflect.DeepEqual(got, []string{"gen-2"}) {
		t.Errorf("later compaction parents = %v, want gen-2", got)
	}
	metadata, _ := retried["metadata"].(map[string]any)
	if metadata["cursor.compaction.reason"] != "manual" || metadata["cursor.compaction.tokens_before"] != float64(120000) {
		t.Errorf("retried compaction metadata = %v", metadata)
	}
}
