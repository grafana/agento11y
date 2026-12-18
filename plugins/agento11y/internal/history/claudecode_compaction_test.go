package history

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	claudemapper "github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/mapper"
)

func claudeCompactionLine(sessionID, ts, uuid, trigger string) string {
	return `{"type":"system","subtype":"compact_boundary","uuid":"` + uuid + `","sessionId":"` + sessionID + `","timestamp":"` + ts + `","cwd":"/work/repo","version":"2.1.0","compactMetadata":{"trigger":"` + trigger + `","preTokens":90000,"postTokens":12000,"durationMs":2000}}` + "\n" +
		`{"type":"user","uuid":"` + uuid + `-summary","parentUuid":"` + uuid + `","sessionId":"` + sessionID + `","timestamp":"` + ts + `","isCompactSummary":true,"message":{"role":"user","content":"Summary of the Acme build work."}}` + "\n"
}

// Turns imported before compactions were exported keep their IDs, so a
// re-import adds the compactions instead of duplicating every later turn.
func TestClaudeImportCompactionsKeepTurnIDs(t *testing.T) {
	root, sid := t.TempDir(), "sess-compaction-import"
	path := filepath.Join(root, "-work-repo", sid+".jsonl")
	turn1 := claudeUserLine(sid, "/work/repo", "2026-01-10T12:00:00Z", "explain the build") +
		claudeAssistantLine(sid, "/work/repo", "2026-01-10T12:00:10Z", "req-1", "It compiles.", nil)
	turn2 := claudeUserLine(sid, "/work/repo", "2026-01-10T12:01:00Z", "and the tests?") +
		claudeAssistantLine(sid, "/work/repo", "2026-01-10T12:01:10Z", "req-2", "They pass.", nil)

	imp := claudeImporterAt(root)
	turns := func() []HistoricalGeneration {
		preview, _, err := imp.Preview(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		return collectTurns(t, imp, preview)
	}

	writeFile(t, path, turn1+turn2)
	before := turns()

	writeFile(t, path, turn1+claudeCompactionLine(sid, "2026-01-10T12:00:30Z", "cb-a", "manual")+turn2+claudeCompactionLine(sid, "2026-01-10T12:02:00Z", "cb-b", "auto"))
	after := turns()

	var turnIDs, compactions []HistoricalGeneration
	for _, gen := range after {
		if claudemapper.IsCompaction(gen.Gen) {
			compactions = append(compactions, gen)
		} else {
			turnIDs = append(turnIDs, gen)
		}
	}
	if len(before) != 2 || len(turnIDs) != 2 || len(compactions) != 2 {
		t.Fatalf("before=%d turns=%d compactions=%d", len(before), len(turnIDs), len(compactions))
	}
	for i := range before {
		if before[i].Gen.ID != turnIDs[i].Gen.ID {
			t.Errorf("turn %d ID changed: %s -> %s", i, before[i].Gen.ID, turnIDs[i].Gen.ID)
		}
	}
	// Parent links follow the import IDs: chat, compaction, chat, compaction.
	if p := compactions[0].Gen.ParentGenerationIDs; len(p) != 1 || p[0] != turnIDs[0].Gen.ID {
		t.Errorf("first compaction parents = %v", p)
	}
	if p := turnIDs[1].Gen.ParentGenerationIDs; len(p) != 1 || p[0] != compactions[0].Gen.ID {
		t.Errorf("turn after compaction parents = %v", p)
	}
	if compactions[0].Gen.ID == compactions[1].Gen.ID || compactions[0].Gen.ID == turnIDs[1].Gen.ID {
		t.Errorf("compaction IDs collide")
	}
	// The summary is not imported as the second turn's prompt.
	if got := turnIDs[1].Gen.Input[0].Parts[0].Text; got != "and the tests?" {
		t.Errorf("second turn input = %q", got)
	}
}

// A subagent's own compaction is imported under the subagent, tagged as
// the subagent's, between its turns.
func TestClaudeImportSubagentCompaction(t *testing.T) {
	root, sid := t.TempDir(), "sess-sub-compaction"
	project := filepath.Join(root, "-work-repo")
	agentID := "a0000000000000001"
	spawn := claudeLine(map[string]any{
		"type": "assistant", "sessionId": sid, "cwd": "/work/repo", "timestamp": "2026-01-10T12:00:10Z", "requestId": "req-1",
		"message": map[string]any{
			"model": "claude-sonnet-4-20250514", "stop_reason": "tool_use",
			"usage":   map[string]any{"input_tokens": 10, "output_tokens": 5},
			"content": []map[string]any{{"type": "tool_use", "id": "tu_agent", "name": "Agent", "input": map[string]any{"subagent_type": "explorer"}}},
		},
	})
	parentPath := writeFile(t, filepath.Join(project, sid+".jsonl"),
		claudeUserLine(sid, "/work/repo", "2026-01-10T12:00:00Z", "search the Acme repo")+spawn+
			claudeToolResultLine(sid, "tu_agent", "agentId: "+agentID+"\nfound it")+
			claudeAssistantLine(sid, "/work/repo", "2026-01-10T12:05:00Z", "req-2", "Summarised.", nil))
	side := func(ts, request, text string) string {
		return claudeLine(map[string]any{
			"type": "assistant", "sessionId": sid, "isSidechain": true, "agentId": agentID, "attributionAgent": "explorer",
			"timestamp": ts, "requestId": request,
			"message": map[string]any{
				"model": "claude-sonnet-4-20250514", "stop_reason": "end_turn",
				"usage":   map[string]any{"input_tokens": 10, "output_tokens": 7},
				"content": []map[string]any{{"type": "text", "text": text}},
			},
		})
	}
	// The boundary line does not say isSidechain; the import knows the file.
	writeFile(t, filepath.Join(project, sid, "subagents", "agent-"+agentID+".jsonl"), side("2026-01-10T12:01:00Z", "req-side-1", "read files")+
		claudeCompactionLine(sid, "2026-01-10T12:02:00Z", "cb-side", "auto")+
		side("2026-01-10T12:03:00Z", "req-side-2", "found it"))

	imp := claudeImporterAt(root)
	preview, _, err := imp.Preview(context.Background(), parentPath)
	if err != nil {
		t.Fatal(err)
	}
	var compaction HistoricalGeneration
	turns := map[string]HistoricalGeneration{}
	for _, gen := range collectTurns(t, imp, preview) {
		if claudemapper.IsCompaction(gen.Gen) {
			compaction = gen
		} else {
			turns[gen.Gen.ResponseID] = gen
		}
	}
	if compaction.Gen.ID == "" {
		t.Fatal("the subagent's compaction was not imported")
	}
	if compaction.Gen.Tags["subagent"] != "true" {
		t.Errorf("compaction tags = %v, want subagent=true", compaction.Gen.Tags)
	}
	if !strings.HasPrefix(compaction.Gen.AgentName, "claude-code/") {
		t.Errorf("compaction agent = %q, want the subagent", compaction.Gen.AgentName)
	}
	if p, want := compaction.Gen.ParentGenerationIDs, turns["req-side-1"].Gen.ID; !slices.Equal(p, []string{want}) {
		t.Errorf("compaction parents = %v, want the subagent's first turn %s", p, want)
	}
	if p := turns["req-side-2"].Gen.ParentGenerationIDs; !slices.Equal(p, []string{compaction.Gen.ID}) {
		t.Errorf("subagent's next turn parents = %v, want the compaction", p)
	}
}

func TestClaudeImportMirroredCompaction(t *testing.T) {
	root, sid := t.TempDir(), "acme"
	parent := filepath.Join(root, sid+".jsonl")
	child := filepath.Join(root, sid, "subagents", "agent-birke.jsonl")
	turn := func(id string) string {
		return claudeAssistantLine(sid, "acme", "2026-01-10T12:00:10Z", id, "Nordwind", nil)
	}
	side := strings.ReplaceAll(turn("birke-1")+claudeCompactionLine(sid, "2026-01-10T12:00:20Z", "lumen", "auto")+turn("birke-2"), `"sessionId"`, `"isSidechain":true,"agentId":"birke","sessionId"`)
	writeFile(t, parent, turn("acme-1")+side+turn("acme-2"))
	writeFile(t, child, side)
	imp := claudeImporterAt(root)
	preview, _, err := imp.Preview(context.Background(), parent)
	if err != nil {
		t.Fatal(err)
	}
	gens := collectTurns(t, imp, preview)
	if len(gens) != 5 {
		t.Fatalf("got %d generations, want two main turns and the child's turn, compaction and answer", len(gens))
	}
	if gens[3].Source.SourcePath != child || !claudemapper.IsCompaction(gens[3].Gen) {
		t.Fatalf("generation 3 = %s from %s, want the child's compaction", gens[3].Gen.ID, gens[3].Source.SourcePath)
	}
	if p := gens[3].Gen.ParentGenerationIDs; !slices.Equal(p, []string{gens[2].Gen.ID}) {
		t.Errorf("child compaction parents = %v, want the child's turn", p)
	}
	if p := gens[1].Gen.ParentGenerationIDs; len(p) != 0 {
		t.Errorf("second main turn parents = %v, want none: the mirrored compaction is the child's", p)
	}
}

func TestClaudeImportChildCannotParentItsOwnCompaction(t *testing.T) {
	root, sid := t.TempDir(), "acme"
	parent := filepath.Join(root, sid+".jsonl")
	child := filepath.Join(root, sid, "subagents", "agent-birke.jsonl")
	writeFile(t, parent, claudeAssistantLine(sid, "acme", "2026-01-10T12:00:10Z", "acme-1", "Nordwind", nil))
	call := claudeLine(map[string]any{
		"type": "assistant", "sessionId": sid, "requestId": "birke-1", "timestamp": "2026-01-10T12:00:30Z",
		"message": map[string]any{
			"model": "lumen", "stop_reason": "tool_use", "usage": map[string]any{"output_tokens": 5},
			"content": []map[string]any{{"type": "tool_use", "name": "Agent", "id": "lumen", "input": map[string]any{}}},
		},
	})
	// A nested agent reports the directory it shares with its caller.
	writeFile(t, child, claudeCompactionLine(sid, "2026-01-10T12:00:20Z", "birke", "auto")+call+
		claudeToolResultLine(sid, "lumen", "Transcript dir: "+filepath.Dir(child)))
	imp := claudeImporterAt(root)
	preview, _, err := imp.Preview(context.Background(), parent)
	if err != nil {
		t.Fatal(err)
	}
	gens := collectTurns(t, imp, preview)
	if len(gens) != 3 || len(gens[1].Gen.ParentGenerationIDs) != 0 || len(gens[2].Gen.ParentGenerationIDs) != 1 || gens[2].Gen.ParentGenerationIDs[0] != gens[1].Gen.ID {
		t.Fatal("a child compaction cannot point forward to the turn that follows it")
	}
}

func TestClaudePreviewCountsCompactions(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "acme.jsonl")
	writeFile(t, path, claudeAssistantLine("acme", "birke", "2026-01-10T12:00:00Z", "lumen", "Acme", nil)+
		claudeCompactionLine("acme", "2026-01-10T12:00:10Z", "birke", "manual"))
	writeFile(t, filepath.Join(root, "acme", "subagents", "agent-birke.jsonl"),
		claudeCompactionLine("acme", "2026-01-10T12:00:20Z", "nordwind", "auto"))
	imp := claudeImporterAt(root)
	preview, _, err := imp.Preview(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(collectTurns(t, imp, preview)); preview.TurnCount != n || n != 3 {
		t.Fatalf("preview counted %d turns, import produced %d, want 3", preview.TurnCount, n)
	}
}
