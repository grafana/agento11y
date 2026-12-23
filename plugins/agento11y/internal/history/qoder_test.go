package history

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// qoderAssistantLine builds one Qoder assistant line with the key order the
// real CLI writes: message.id first, no requestId, one content block per
// line. Intermediate fragments carry usage:null and no stop_reason.
func qoderAssistantLine(sessionID, msgID, block, stopReason string, usage string) string {
	return fmt.Sprintf(`{"type":"assistant","sessionId":%q,"timestamp":"2026-01-10T12:00:10Z","version":"1.2.3","cwd":"/work/repo","message":{"id":%q,"model":"mode-abc","content":[%s],"stop_reason":%q,"usage":%s}}`+"\n",
		sessionID, msgID, block, stopReason, usage)
}

func writeQoderSession(t *testing.T, root, project, sessionID string) string {
	t.Helper()
	path := filepath.Join(root, project, sessionID+".jsonl")
	body := claudeUserLine(sessionID, "/work/repo", "2026-01-10T12:00:00Z", "explain the build") +
		claudeLine(map[string]any{"type": "workspace-directories", "sessionId": sessionID}) +
		qoderAssistantLine(sessionID, "chatcmpl-1", `{"type":"thinking","thinking":"reading the makefile"}`, "", "null") +
		qoderAssistantLine(sessionID, "chatcmpl-1", `{"type":"tool_use","id":"tu-1","name":"Bash","input":{"command":"make"}}`, "tool_use", `{"input_tokens":100,"output_tokens":25}`) +
		claudeToolResultLine(sessionID, "tu-1", "ok") +
		qoderAssistantLine(sessionID, "chatcmpl-2", `{"type":"text","text":"It compiles."}`, "end_turn", `{"input_tokens":120,"output_tokens":30}`)
	return writeFile(t, path, body)
}

func qoderImporterAt(t *testing.T, root string) *claudeImporter {
	t.Helper()
	imp, ok := NewImporter(AgentQoder)
	if !ok {
		t.Fatal("qoder importer not registered")
	}
	c := imp.(*claudeImporter)
	c.roots = []string{root}
	return c
}

func TestQoderRoots(t *testing.T) {
	setHomeDir(t, "/home/tester")
	t.Setenv("CLAUDE_CONFIG_DIR", "/custom/claude")
	imp, ok := NewImporter(AgentQoder)
	if !ok {
		t.Fatal("qoder importer not registered")
	}
	want := []string{filepath.Join("/home/tester", ".qoder", "projects")}
	if got := imp.Roots(); !slices.Equal(got, want) {
		t.Fatalf("Roots() = %v, want %v (CLAUDE_CONFIG_DIR must not apply)", got, want)
	}
}

func TestQoderPreviewAndTurns(t *testing.T) {
	root := t.TempDir()
	path := writeQoderSession(t, root, "-work-repo", "qo-sess")
	imp := qoderImporterAt(t, root)

	sess, ok, err := imp.Preview(context.Background(), path)
	if err != nil || !ok {
		t.Fatalf("Preview: ok=%v err=%v", ok, err)
	}
	if sess.Agent != AgentQoder {
		t.Fatalf("Preview.Agent = %q, want qoder", sess.Agent)
	}
	// Two model requests, not four assistant lines: the count groups by the
	// shared message id Qoder writes instead of requestId.
	if sess.TurnCount != 2 {
		t.Fatalf("Preview.TurnCount = %d, want 2", sess.TurnCount)
	}

	gens := collectTurns(t, imp, sess)
	if len(gens) != 2 {
		t.Fatalf("Turns produced %d generations, want 2", len(gens))
	}
	for _, g := range gens {
		if g.Source.Agent != AgentQoder || g.Gen.AgentName != "qoder" {
			t.Fatalf("identity = %q/%q, want qoder", g.Source.Agent, g.Gen.AgentName)
		}
		if g.Gen.Model.Provider != "qoder" || g.Gen.Model.Name != "mode-abc" {
			t.Fatalf("model = %+v, want qoder/mode-abc", g.Gen.Model)
		}
		if g.Gen.UserID != "" {
			t.Fatalf("UserID = %q, want empty (no Claude account lookup)", g.Gen.UserID)
		}
	}
	// The thinking fragment and the tool_use terminal line share chatcmpl-1
	// and must land in one generation, as live capture exports them.
	first := gens[0].Gen
	if len(first.Output) != 1 || len(first.Output[0].Parts) != 2 {
		t.Fatalf("first generation output = %+v, want merged thinking+tool_use", first.Output)
	}
	if first.ResponseID != "chatcmpl-1" {
		t.Fatalf("ResponseID = %q, want chatcmpl-1", first.ResponseID)
	}

	// Deterministic IDs, distinct from what the claude-code importer mints
	// for the same file, so the two ledgers never collide.
	again := collectTurns(t, imp, sess)
	for i := range gens {
		if gens[i].Gen.ID != again[i].Gen.ID {
			t.Fatalf("generation %d ID changed across runs", i)
		}
	}
	claudeGens := collectTurns(t, claudeImporterAt(root), sess)
	if len(claudeGens) != len(gens) {
		t.Fatalf("claude-code import produced %d generations, want %d", len(claudeGens), len(gens))
	}
	for i := range gens {
		if gens[i].Gen.ID == claudeGens[i].Gen.ID {
			t.Fatalf("generation %d ID collides with the claude-code import", i)
		}
	}
}

func TestQoderMatch(t *testing.T) {
	imp := qoderImporterAt(t, t.TempDir())
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/p/sess.jsonl", true},
		{"/p/notes.txt", false},
		{"/p/sess/subagents/agent-1.jsonl", false},
	} {
		if got := imp.Match(tc.path); got != tc.want {
			t.Errorf("Match(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestQoderSpecListed(t *testing.T) {
	for _, spec := range Specs() {
		if spec.ID == AgentQoder {
			if !strings.Contains(spec.DisplayName, "Qoder") {
				t.Fatalf("DisplayName = %q", spec.DisplayName)
			}
			return
		}
	}
	t.Fatal("qoder spec not registered")
}