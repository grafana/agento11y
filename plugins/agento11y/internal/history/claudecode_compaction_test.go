package history

import (
	"context"
	"path/filepath"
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

// A subagent's own compaction is imported under the subagent, between its
// turns, and the parent's turns keep their IDs.
func TestClaudeImportSubagentCompaction(t *testing.T) {
	root, sid := t.TempDir(), "sess-sub-compaction"
	project := filepath.Join(root, "-work-repo")
	agentID := "a0000000000000001"
	subPath := filepath.Join(project, sid, "subagents", "agent-"+agentID+".jsonl")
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
	subTurns := side("2026-01-10T12:01:00Z", "req-side-1", "read files") + side("2026-01-10T12:03:00Z", "req-side-2", "found it")

	imp := claudeImporterAt(root)
	turns := func() []HistoricalGeneration {
		preview, _, err := imp.Preview(context.Background(), parentPath)
		if err != nil {
			t.Fatal(err)
		}
		return collectTurns(t, imp, preview)
	}

	writeFile(t, subPath, subTurns)
	before := turns()

	writeFile(t, subPath, side("2026-01-10T12:01:00Z", "req-side-1", "read files")+
		claudeCompactionLine(sid, "2026-01-10T12:02:00Z", "cb-side", "auto")+
		side("2026-01-10T12:03:00Z", "req-side-2", "found it"))
	after := turns()

	var compaction *HistoricalGeneration
	others := map[string]bool{}
	for i, gen := range after {
		if claudemapper.IsCompaction(gen.Gen) {
			compaction = &after[i]
			continue
		}
		others[gen.Gen.ID] = true
	}
	if compaction == nil || len(after) != len(before)+1 {
		t.Fatalf("before=%d after=%d, want one more generation, a compaction", len(before), len(after))
	}
	for _, gen := range before {
		if !others[gen.Gen.ID] {
			t.Errorf("turn %s changed its ID", gen.Gen.ID)
		}
	}
	if !strings.HasPrefix(compaction.Gen.AgentName, "claude-code/") {
		t.Errorf("compaction agent = %q, want the subagent", compaction.Gen.AgentName)
	}
	var subFirst, subSecond HistoricalGeneration
	for _, gen := range after {
		switch gen.Gen.ResponseID {
		case "req-side-1":
			subFirst = gen
		case "req-side-2":
			subSecond = gen
		}
	}
	if p := compaction.Gen.ParentGenerationIDs; len(p) != 1 || p[0] != subFirst.Gen.ID {
		t.Errorf("compaction parents = %v, want the subagent's first turn %s", p, subFirst.Gen.ID)
	}
	if p := subSecond.Gen.ParentGenerationIDs; len(p) != 1 || p[0] != compaction.Gen.ID {
		t.Errorf("subagent's next turn parents = %v, want the compaction", p)
	}
}
