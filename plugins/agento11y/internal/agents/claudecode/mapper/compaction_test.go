package mapper

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
)

// Line shapes as Claude Code writes them, with invented content. An
// auto-compaction lands between the prompt the user typed and the answer to
// it; /compact lands after the last answer, followed by the command records.
const (
	compactAssistant1 = `{"type":"assistant","uuid":"a1","sessionId":"sess-c","timestamp":"2026-06-01T10:00:05Z","version":"2.1.0","gitBranch":"main","requestId":"req-1","message":{"model":"claude-sonnet-5-5","id":"msg-1","content":[{"type":"text","text":"Done with the Acme report."}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":20}}}`
	compactPrompt2    = `{"type":"user","uuid":"u2","sessionId":"sess-c","timestamp":"2026-06-01T10:01:00Z","message":{"role":"user","content":"Now add the Nordwind numbers"}}`
	compactBoundary   = `{"type":"system","subtype":"compact_boundary","uuid":"cb-1","sessionId":"sess-c","timestamp":"2026-06-01T10:01:02Z","version":"2.1.0","gitBranch":"main","content":"Conversation compacted","compactMetadata":{"trigger":"auto","preTokens":180000,"postTokens":21000,"durationMs":1500,"precomputed":true}}`
	compactSummary    = `{"type":"user","uuid":"s1","parentUuid":"cb-1","sessionId":"sess-c","timestamp":"2026-06-01T10:01:02Z","isCompactSummary":true,"isVisibleInTranscriptOnly":true,"message":{"role":"user","content":"This session is being continued from a previous conversation. Summary: report for Acme, token AKIAIOSFODNN7EXAMPLE, config DB_PASSWORD=hunter2"}}`
	compactAssistant2 = `{"type":"assistant","uuid":"a2","sessionId":"sess-c","timestamp":"2026-06-01T10:01:30Z","version":"2.1.0","gitBranch":"main","requestId":"req-2","message":{"model":"claude-sonnet-5-5","id":"msg-2","content":[{"type":"text","text":"Added."}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":20}}}`
	manualBoundary    = `{"type":"system","subtype":"compact_boundary","uuid":"cb-2","sessionId":"sess-c","timestamp":"2026-06-01T10:02:00Z","version":"2.1.0","content":"Conversation compacted","compactMetadata":{"trigger":"manual","preTokens":30000,"postTokens":9000,"durationMs":4000}}`
	manualSummary     = `{"type":"user","uuid":"s2","parentUuid":"cb-2","sessionId":"sess-c","timestamp":"2026-06-01T10:02:00Z","isCompactSummary":true,"message":{"role":"user","content":"Summary of the Nordwind work."}}`
	manualCommand     = `{"type":"user","uuid":"u3","sessionId":"sess-c","timestamp":"2026-06-01T10:02:00Z","message":{"role":"user","content":"<command-name>/compact</command-name>"}}`
)

func readCompactionFixture(t *testing.T, lines ...string) ([]transcript.Line, int64, transcript.Titles) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sess-c.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _, titles, err := transcript.ReadWithTitles(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	coalesced, safe := Coalesce(raw)
	return coalesced, safe, titles
}

func TestProcess_AutoCompactionBetweenPromptAndAnswer(t *testing.T) {
	lines, _, titles := readCompactionFixture(t, compactAssistant1, compactPrompt2, compactBoundary, compactSummary, compactAssistant2)
	if len(titles.Compactions) != 1 || !strings.HasPrefix(titles.Compactions[0].Summary, "This session is being continued") {
		t.Fatalf("compactions = %+v", titles.Compactions)
	}

	st := &state.Session{}
	gens, _ := Process(lines, st, Options{SessionID: "sess-c", Titles: titles, ContentCapture: agento11y.ContentCaptureModeFull}, redact.New())
	if len(gens) != 3 {
		t.Fatalf("got %d generations, want turn, compaction, turn", len(gens))
	}
	turn1, compaction, turn2 := gens[0], gens[1], gens[2]

	if !IsCompaction(compaction) || IsCompaction(turn1) || IsCompaction(turn2) {
		t.Fatalf("call kinds: %v %v %v", turn1.Tags, compaction.Tags, turn2.Tags)
	}
	if compaction.Tags["git.branch"] != "main" {
		t.Errorf("compaction keeps the built-in tags, got %v", compaction.Tags)
	}
	wantMeta := map[string]any{
		"claude_code.compaction.reason":        "auto",
		"claude_code.compaction.tokens_before": int64(180000),
		"claude_code.compaction.tokens_after":  int64(21000),
		"claude_code.compaction.duration_ms":   int64(1500),
		"claude_code.compaction.precomputed":   true,
		"claude_code.compaction.model_source":  "session",
	}
	for k, v := range wantMeta {
		if compaction.Metadata[k] != v {
			t.Errorf("metadata[%s] = %v, want %v", k, compaction.Metadata[k], v)
		}
	}
	if compaction.Model.Name != "claude-sonnet-5-5" || compaction.Mode != agento11y.GenerationModeSync || compaction.OperationName != "generateText" {
		t.Errorf("model/mode/operation = %v %v %v", compaction.Model, compaction.Mode, compaction.OperationName)
	}
	if compaction.Usage != (agento11y.TokenUsage{}) {
		t.Errorf("usage is not in the transcript and must stay empty, got %+v", compaction.Usage)
	}
	if got := compaction.CompletedAt.Sub(compaction.StartedAt); got != 1500*time.Millisecond {
		t.Errorf("window = %v, want the compaction's duration", got)
	}
	if len(compaction.Input) != 0 || len(compaction.Output) != 1 {
		t.Fatalf("input/output = %v / %v", compaction.Input, compaction.Output)
	}
	if out := compaction.Output[0].Parts[0].Text; strings.Contains(out, "AKIAIOSFODNN7EXAMPLE") || strings.Contains(out, "hunter2") || !strings.Contains(out, "Acme") {
		t.Errorf("summary must be redacted but kept, got %q", out)
	}

	// The summary is not a prompt: the answer after the compaction keeps the
	// prompt the user typed before it.
	if got := turn2.Input[0].Parts[0].Text; got != "Now add the Nordwind numbers" {
		t.Errorf("turn after compaction has input %q", got)
	}
	// Chat, compaction, chat, as the dependency graph draws it.
	if len(compaction.ParentGenerationIDs) != 1 || compaction.ParentGenerationIDs[0] != turn1.ID {
		t.Errorf("compaction parents = %v, want the turn before", compaction.ParentGenerationIDs)
	}
	if len(turn2.ParentGenerationIDs) != 1 || turn2.ParentGenerationIDs[0] != compaction.ID {
		t.Errorf("turn parents = %v, want the compaction", turn2.ParentGenerationIDs)
	}
	if st.LastGenerationID != turn2.ID || len(st.ExportedCompactions) != 1 {
		t.Errorf("state = %q %v", st.LastGenerationID, st.ExportedCompactions)
	}

	// Mapping the same transcript again gives the same compaction ID.
	again, _ := Process(lines, &state.Session{}, Options{SessionID: "sess-c", Titles: titles}, nil)
	if again[1].ID != compaction.ID {
		t.Errorf("compaction ID not stable: %s vs %s", again[1].ID, compaction.ID)
	}
}

func TestProcess_CompactionMetadataOnlyDropsSummary(t *testing.T) {
	lines, _, titles := readCompactionFixture(t, compactAssistant1, compactPrompt2, compactBoundary, compactSummary, compactAssistant2)
	gens, _ := Process(lines, &state.Session{}, Options{SessionID: "sess-c", Titles: titles, ContentCapture: agento11y.ContentCaptureModeMetadataOnly}, nil)
	if len(gens) != 3 || !IsCompaction(gens[1]) {
		t.Fatalf("generations = %d", len(gens))
	}
	if len(gens[1].Output) != 0 {
		t.Errorf("metadata_only must not carry the summary, got %v", gens[1].Output)
	}
	if gens[1].Metadata["claude_code.compaction.tokens_before"] != int64(180000) {
		t.Errorf("metadata stays under metadata_only, got %v", gens[1].Metadata)
	}
}

func TestProcess_ManualCompactionAfterLastTurn(t *testing.T) {
	lines, safe, titles := readCompactionFixture(t, compactAssistant1, manualBoundary, manualSummary, manualCommand)

	// A live Stop holds a compaction after the last turn back: the offset
	// stays at the end of that turn, so the next read picks it up.
	gens, _ := Process(lines, &state.Session{}, Options{SessionID: "sess-c", Titles: titles}, nil)
	if len(gens) != 1 || IsCompaction(gens[0]) {
		t.Fatalf("live read: got %d generations", len(gens))
	}
	if safe != lines[len(lines)-1].EndOffset {
		t.Fatalf("safe offset %d is past the last turn", safe)
	}

	// SessionEnd has no later read and exports it.
	st := &state.Session{}
	gens, _ = Process(lines, st, Options{SessionID: "sess-c", Titles: titles, TrailingCompactions: true}, nil)
	if len(gens) != 2 || !IsCompaction(gens[1]) {
		t.Fatalf("session end: got %d generations", len(gens))
	}
	if gens[1].Metadata["claude_code.compaction.reason"] != "manual" {
		t.Errorf("reason = %v", gens[1].Metadata["claude_code.compaction.reason"])
	}
	if gens[1].Output[0].Parts[0].Text != "Summary of the Nordwind work." {
		t.Errorf("summary = %v", gens[1].Output)
	}

	// A resumed session reads it again from the same offset and must not
	// export it twice.
	gens, _ = Process(nil, st, Options{SessionID: "sess-c", Titles: titles, TrailingCompactions: true}, nil)
	if len(gens) != 0 {
		t.Errorf("re-read exported %d generations", len(gens))
	}
}

func TestProcess_CompactionOpeningARead(t *testing.T) {
	// The turn before the compaction went out in an earlier hook; the state
	// still names it and its model.
	lines, _, titles := readCompactionFixture(t, compactPrompt2, compactBoundary, compactSummary, compactAssistant2)
	st := &state.Session{LastGenerationID: "earlier-turn", LastModel: "claude-opus-5-5"}
	gens, _ := Process(lines, st, Options{SessionID: "sess-c", Titles: titles}, nil)
	if len(gens) != 2 || !IsCompaction(gens[0]) {
		t.Fatalf("got %d generations", len(gens))
	}
	if gens[0].ParentGenerationIDs[0] != "earlier-turn" || gens[0].Model.Name != "claude-opus-5-5" {
		t.Errorf("compaction parent/model = %v %v", gens[0].ParentGenerationIDs, gens[0].Model)
	}
}

func TestProcess_ClearedSessionMarksFirstGeneration(t *testing.T) {
	lines, _, titles := readCompactionFixture(t, compactAssistant1, compactAssistant2)
	st := &state.Session{StartSource: "clear", PreviousSessionID: "sess-old"}
	gens, _ := Process(lines, st, Options{SessionID: "sess-c", Titles: titles}, nil)
	if len(gens) != 2 {
		t.Fatalf("got %d generations", len(gens))
	}
	if gens[0].Metadata["claude_code.session_start_source"] != "clear" || gens[0].Metadata["claude_code.previous_session_id"] != "sess-old" {
		t.Errorf("first generation metadata = %v", gens[0].Metadata)
	}
	if gens[1].Metadata != nil {
		t.Errorf("only the first generation carries it, got %v", gens[1].Metadata)
	}
	gens, _ = Process(lines, st, Options{SessionID: "sess-c", Titles: titles}, nil)
	if gens[0].Metadata != nil {
		t.Errorf("a later read must not mark it again, got %v", gens[0].Metadata)
	}

	// A subagent run leaves the mark for the session's own first turn.
	sub := &state.Session{StartSource: "clear"}
	gens, _ = Process(lines, sub, Options{SessionID: "sess-c", Subagent: true}, nil)
	if gens[0].Metadata != nil || sub.StartSourceExported {
		t.Errorf("subagent run took the mark: %v", gens[0].Metadata)
	}
}

func TestProcess_BoundaryWithoutMetadata(t *testing.T) {
	bare := `{"type":"system","subtype":"compact_boundary","uuid":"cb-bare","sessionId":"sess-c","timestamp":"2026-06-01T10:01:02Z","version":"2.1.0"}`
	lines, _, titles := readCompactionFixture(t, compactAssistant1, compactPrompt2, bare, compactAssistant2)
	gens, _ := Process(lines, &state.Session{}, Options{SessionID: "sess-c", Titles: titles}, nil)
	if len(gens) != 3 || !IsCompaction(gens[1]) {
		t.Fatalf("got %d generations", len(gens))
	}
	if gens[1].Metadata["claude_code.compaction.reason"] != "auto" || gens[1].Metadata["claude_code.compaction.tokens_before"] != nil {
		t.Errorf("metadata = %v", gens[1].Metadata)
	}
}

func TestRememberCompactionIsBounded(t *testing.T) {
	var ids []string
	for i := range maxExportedCompactions + 10 {
		ids = rememberCompaction(ids, string(rune('a'+i%26))+strings.Repeat("x", i))
	}
	if len(ids) != maxExportedCompactions {
		t.Fatalf("kept %d ids", len(ids))
	}
	if last := ids[len(ids)-1]; !strings.HasSuffix(last, strings.Repeat("x", maxExportedCompactions+9)) {
		t.Errorf("newest id dropped")
	}
}

// Callers drop lines from a read (covered sidechains) and still move the
// offset to its end, so a compaction past the last kept line goes out too.
func TestProcess_CompactionsBeforeCoversDroppedLines(t *testing.T) {
	lines, _, titles := readCompactionFixture(t, compactAssistant1, manualBoundary, manualSummary, compactAssistant2)
	end := lines[len(lines)-1].EndOffset
	kept := lines[:1]
	gens, _ := Process(kept, &state.Session{}, Options{SessionID: "sess-c", Titles: titles}, nil)
	if len(gens) != 1 {
		t.Fatalf("without the read's end: %d generations", len(gens))
	}
	gens, _ = Process(kept, &state.Session{}, Options{SessionID: "sess-c", Titles: titles, CompactionsBefore: end}, nil)
	if len(gens) != 2 || !IsCompaction(gens[1]) {
		t.Fatalf("with the read's end: %d generations", len(gens))
	}
}

// /compact then quitting exports the compaction at SessionEnd, after the last
// turn. The next turn comes in a later hook run, after a resume, and must
// still name the compaction as its parent.
func TestProcess_TurnAfterCompactionFromEarlierRun(t *testing.T) {
	const (
		nextPrompt    = `{"type":"user","uuid":"u4","sessionId":"sess-c","timestamp":"2026-06-01T10:03:00Z","message":{"role":"user","content":"Go on with the Birke chapter"}}`
		nextAssistant = `{"type":"assistant","uuid":"a3","sessionId":"sess-c","timestamp":"2026-06-01T10:03:10Z","version":"2.1.0","requestId":"req-3","message":{"model":"claude-sonnet-5-5","id":"msg-3","content":[{"type":"text","text":"Written."}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":20}}}`
	)
	lines, _, titles := readCompactionFixture(t, compactAssistant1, manualBoundary, manualSummary, manualCommand, nextPrompt, nextAssistant)
	split := -1
	for i, l := range lines {
		if l.UUID == "u4" {
			split = i
		}
	}
	if split < 0 {
		t.Fatal("next prompt not found")
	}

	st := &state.Session{}
	first, _ := Process(lines[:split], st, Options{SessionID: "sess-c", Titles: titles, TrailingCompactions: true}, nil)
	if len(first) != 2 || !IsCompaction(first[1]) {
		t.Fatalf("first run: got %d generations", len(first))
	}
	compactionID := first[1].ID

	second, _ := Process(lines[split:], st, Options{SessionID: "sess-c", Titles: titles}, nil)
	if len(second) != 1 || IsCompaction(second[0]) {
		t.Fatalf("second run: got %d generations", len(second))
	}
	if got := second[0].ParentGenerationIDs; len(got) != 1 || got[0] != compactionID {
		t.Errorf("turn after the compaction has parents %v, want [%s]", got, compactionID)
	}

	// A turn that follows an ordinary turn keeps no parent.
	third, _ := Process(lines[split:], st, Options{SessionID: "sess-c", Titles: titles}, nil)
	for _, g := range third {
		if len(g.ParentGenerationIDs) != 0 {
			t.Errorf("turn after a turn has parents %v", g.ParentGenerationIDs)
		}
	}
}

// A boundary without a UUID falls back to its timestamp for its id; the same
// key keeps a re-read at a later SessionEnd from sending it twice.
func TestProcess_BoundaryWithoutUUIDIsExportedOnce(t *testing.T) {
	noUUID := `{"type":"system","subtype":"compact_boundary","sessionId":"sess-c","timestamp":"2026-06-01T10:02:00Z","version":"2.1.0","compactMetadata":{"trigger":"manual"}}`
	lines, _, titles := readCompactionFixture(t, compactAssistant1, noUUID)
	st := &state.Session{}
	first, _ := Process(lines, st, Options{SessionID: "sess-c", Titles: titles, TrailingCompactions: true}, nil)
	if len(first) != 2 || !IsCompaction(first[1]) {
		t.Fatalf("first SessionEnd: got %d generations", len(first))
	}
	again, _ := Process(nil, st, Options{SessionID: "sess-c", Titles: titles, TrailingCompactions: true}, nil)
	for _, g := range again {
		if IsCompaction(g) {
			t.Fatal("UUID-less compaction exported twice")
		}
	}
}

// Forked or resumed desktop transcripts can carry another session's id on
// their lines. The turn after a compaction exported in an earlier run still
// names it, whatever session id the hook reports.
func TestProcess_TurnAfterCompactionWhenLinesCarryAnotherSessionID(t *testing.T) {
	const (
		nextPrompt    = `{"type":"user","uuid":"u4","sessionId":"sess-c","timestamp":"2026-06-01T10:03:00Z","message":{"role":"user","content":"Go on with the Birke chapter"}}`
		nextAssistant = `{"type":"assistant","uuid":"a3","sessionId":"sess-c","timestamp":"2026-06-01T10:03:10Z","version":"2.1.0","requestId":"req-3","message":{"model":"claude-sonnet-5-5","id":"msg-3","content":[{"type":"text","text":"Written."}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":20}}}`
	)
	lines, _, titles := readCompactionFixture(t, compactAssistant1, manualBoundary, manualSummary, manualCommand, nextPrompt, nextAssistant)
	split := slices.IndexFunc(lines, func(l transcript.Line) bool { return l.UUID == "u4" })
	st := &state.Session{}
	opts := Options{SessionID: "hook-session", Titles: titles, TrailingCompactions: true}
	first, _ := Process(lines[:split], st, opts, nil)
	if len(first) != 2 || !IsCompaction(first[1]) {
		t.Fatalf("first run: got %d generations", len(first))
	}
	opts.TrailingCompactions = false
	second, _ := Process(lines[split:], st, opts, nil)
	if len(second) != 1 || len(second[0].ParentGenerationIDs) != 1 || second[0].ParentGenerationIDs[0] != first[1].ID {
		t.Fatalf("turn after the compaction has parents %v, want [%s]", second[0].ParentGenerationIDs, first[1].ID)
	}
}

// A subagent's boundary line need not carry isSidechain; its compaction is
// still tagged as a subagent's, like the subagent's turns.
func TestProcess_SubagentCompactionIsTaggedSubagent(t *testing.T) {
	lines, _, titles := readCompactionFixture(t, compactAssistant1, manualBoundary, manualSummary)
	gens, _ := Process(lines, &state.Session{}, Options{SessionID: "sess-c", Titles: titles, TrailingCompactions: true, Subagent: true}, nil)
	c := gens[slices.IndexFunc(gens, IsCompaction)]
	if c.Tags["subagent"] != "true" {
		t.Errorf("subagent compaction tags = %v, want subagent=true", c.Tags)
	}
}

// If the exported list no longer holds a compaction that the state still
// names as the last generation, reading it again must not make it its own
// parent.
func TestProcess_CompactionIsNeverItsOwnParent(t *testing.T) {
	lines, _, titles := readCompactionFixture(t, compactAssistant1, manualBoundary, manualSummary)
	st := &state.Session{}
	first, _ := Process(lines, st, Options{SessionID: "sess-c", Titles: titles, TrailingCompactions: true}, nil)
	c := first[slices.IndexFunc(first, IsCompaction)]
	replay := &state.Session{LastGenerationID: c.ID}
	again, _ := Process(nil, replay, Options{SessionID: "sess-c", Titles: titles, TrailingCompactions: true}, nil)
	for _, g := range again {
		if slices.Contains(g.ParentGenerationIDs, g.ID) {
			t.Fatalf("generation %s is its own parent", g.ID)
		}
	}
}

func TestProcessCompactionReplayAfterCacheEviction(t *testing.T) {
	lines, _, titles := readCompactionFixture(t, compactAssistant1, compactBoundary, compactSummary, manualBoundary, manualSummary, compactAssistant2)
	st := &state.Session{}
	opts := Options{SessionID: "sess-c", Titles: titles, TrailingCompactions: true}
	first, _ := Process(lines[:1], st, opts, nil)
	if len(first) != 3 {
		t.Fatalf("want turn and two compactions, got %d generations", len(first))
	}
	// A busy child can fill the recent list before the parent resumes.
	child := state.Session{ExportedCompactions: st.ExportedCompactions}
	for i := range maxExportedCompactions + 1 {
		c := titles.Compactions[0]
		c.Boundary.StartOffset = int64(i)
		c.Boundary.EndOffset = int64(i + 1)
		c.Boundary.UUID = fmt.Sprintf("birke-%d", i)
		Process(nil, &child, Options{SessionID: "sess-c", Subagent: true, TrailingCompactions: true, Titles: transcript.Titles{Compactions: []transcript.Compaction{c}}}, nil)
	}
	st.ExportedCompactions = child.ExportedCompactions
	next, _ := Process(lines[1:], st, opts, nil)
	if len(next) != 1 || !slices.Equal(next[0].ParentGenerationIDs, []string{first[2].ID}) {
		t.Fatalf("want one answer parented to the last compaction, got %+v", next)
	}
}

func TestProcessCompactionSummaryTextBlocks(t *testing.T) {
	summary := `{"type":"user","isCompactSummary":true,"message":{"content":[{"type":"text","text":"Acme"},{"type":"text","text":"Nordwind"}]}}`
	lines, _, titles := readCompactionFixture(t, compactBoundary, summary, compactAssistant2)
	gens, _ := Process(lines, &state.Session{}, Options{SessionID: "acme", Titles: titles}, nil)
	if got := gens[0].Output[0].Parts[0].Text; got != "Acme\nNordwind" {
		t.Fatalf("incomplete summary %q", got)
	}
}
