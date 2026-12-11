package history

import (
	"context"
	"path/filepath"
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
