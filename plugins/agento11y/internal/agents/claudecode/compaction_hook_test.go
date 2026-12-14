package claudecode

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/subagent"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
)

// compactionGen is an exported generation with the tags that mark a
// compaction.
type compactionGen struct {
	exportedGeneration
	ResponseID string            `json:"response_id"`
	Tags       map[string]string `json:"tags"`
}

func (g compactionGen) isCompaction() bool { return g.Tags["claude_code.call_kind"] == "compaction" }

// Capture the SDK wire payload in memory, including across hook invocations.
type compactionExports struct {
	gens []compactionGen
	body bytes.Buffer
}

func (e *compactionExports) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	w := httptest.NewRecorder()
	var batch struct {
		Generations []compactionGen `json:"generations"`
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

func (e *compactionExports) compactions() []compactionGen {
	var out []compactionGen
	for _, g := range e.gens {
		if g.isCompaction() {
			out = append(out, g)
		}
	}
	return out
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

// boundaryLine is a compact_boundary line as Claude Code writes it. An
// agentID makes it a subagent's line.
func boundaryLine(uuid, agentID string) string {
	return `{"type":"system","subtype":"compact_boundary","uuid":"` + uuid + `","sessionId":"` + liveReviewSession + `",` + sidechain(agentID) +
		`"timestamp":"2025-06-01T12:00:10Z","version":"2.1.0","compactMetadata":{"trigger":"auto","preTokens":40000,"postTokens":8000,"durationMs":900}}` + "\n"
}

// summaryLine is the compact summary that follows the boundary; its uuid is
// "s-" and the boundary's.
func summaryLine(boundary, agentID, text string) string {
	content, _ := json.Marshal(text)
	return `{"type":"user","uuid":"s-` + boundary + `","parentUuid":"` + boundary + `","sessionId":"` + liveReviewSession + `",` + sidechain(agentID) +
		`"timestamp":"2025-06-01T12:00:10Z","isCompactSummary":true,"message":{"role":"user","content":` + string(content) + `}}` + "\n"
}

func compactionLines(uuid, agentID string) string {
	return boundaryLine(uuid, agentID) + summaryLine(uuid, agentID, "Summary of the Acme work.")
}

func sidechain(agentID string) string {
	if agentID == "" {
		return ""
	}
	return `"isSidechain":true,"agentId":"` + agentID + `",`
}

func childPath(path, agentID string) string {
	return filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-"+agentID+".jsonl")
}

func childTurn(requestID, messageID, stopReason, text string) string {
	return buildHookSidechainAssistantLineID(liveReviewSession, requestID, "child", "general-purpose", messageID, stopReason, []any{map[string]any{"type": "text", "text": text}}, 9) + "\n"
}

func userLine(uuid, content string, meta bool) string {
	return slashUserLine(liveReviewSession, uuid, "", hookFixtureTimestamp, meta, content) + "\n"
}

// settleReads sets the settle window and counts the hook's reads of path.
// onRead, when set, runs after each read with its number.
func settleReads(t *testing.T, path string, window time.Duration, onRead func(int)) *int {
	t.Helper()
	original, previous := readLiveComplete, transcriptSettleWindow
	t.Cleanup(func() { readLiveComplete, transcriptSettleWindow = original, previous })
	transcriptSettleWindow = window
	reads := 0
	readLiveComplete = func(p string, offset int64) ([]transcript.Line, int64, transcript.Titles, error) {
		lines, pos, titles, err := original(p, offset)
		if p == path {
			reads++
			if onRead != nil {
				onRead(reads)
			}
		}
		return lines, pos, titles, err
	}
	return &reads
}

func wantParents(t *testing.T, what string, g compactionGen, want ...string) {
	t.Helper()
	if !slices.Equal(g.ParentGenerationIDs, want) {
		t.Errorf("%s parents = %v, want %v", what, g.ParentGenerationIDs, want)
	}
}

func TestHookSessionStartRecordsClearSource(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()

	runHookForTest(t, hookInput{HookEventName: "SessionStart", SessionID: "sess-new", TranscriptPath: filepath.Join(dir, "sess-new.jsonl"), Source: "clear", Model: "claude-sonnet-5-5"})

	if st := state.Load("sess-new"); st.StartSource != "clear" {
		t.Fatalf("start source = %q, want clear", st.StartSource)
	}

	runHookForTest(t, hookInput{HookEventName: "SessionStart", SessionID: "sess-third", TranscriptPath: filepath.Join(dir, "sess-third.jsonl"), Source: "startup"})
	if st := state.Load("sess-third"); st.StartSource != "" {
		t.Fatalf("startup session got %q", st.StartSource)
	}
}

// /compact then /exit: Stop holds the compaction for a next turn, and
// SessionEnd sends it at once. Waiting out the settle window on the local
// command records would spend SessionEnd's short hook budget before the
// export.
func TestHookSessionEndExportsTrailingCompaction(t *testing.T) {
	path, exports := compactionEnv(t)
	reads := settleReads(t, path, time.Second, nil)
	liveReviewPut(t, path, buildHookUserJSONL(liveReviewSession, "write the Acme summary")+"\n"+
		buildHookAssistantJSONL(liveReviewSession, "req-1", "end_turn", "done", 5)+"\n"+
		compactionLines("cb-hook", "")+
		userLine("m-hook", "<local-command-caveat>Caveat: local command.</local-command-caveat>", true)+
		userLine("c-hook", "<command-name>/compact</command-name>", false)+
		userLine("o-hook", "<local-command-stdout>Compacted</local-command-stdout>", false))

	liveReviewHook(t, path, "Stop")
	if n := len(exports.compactions()); n != 0 {
		t.Fatalf("Stop exported %d compactions before a turn followed", n)
	}
	// A tool checkpoint from before the saved offset makes SessionEnd replay
	// the turn Stop exported. That turn is not held, so the compaction after
	// it still goes out.
	st := state.Load(liveReviewSession)
	if st.Tools.Offsets == nil {
		st.Tools.Offsets = map[string]int64{}
	}
	st.Tools.Offsets[toolPath(path)] = 0
	if err := state.Save(liveReviewSession, st); err != nil {
		t.Fatal(err)
	}

	*reads = 0
	liveReviewHook(t, path, "SessionEnd")
	if *reads != 1 {
		t.Errorf("SessionEnd read the transcript %d times, want 1: it waited for an answer to local command records", *reads)
	}
	if n := len(exports.compactions()); n != 1 {
		t.Fatalf("SessionEnd exported %d compactions, want 1", n)
	}
	if !strings.Contains(exports.body.String(), "claude_code.compaction.tokens_before") {
		t.Error("compaction went out without its metadata")
	}

	// A second SessionEnd, as after a resume, sends nothing new.
	liveReviewHook(t, path, "SessionEnd")
	if n := len(exports.compactions()); n != 1 {
		t.Fatalf("compaction exported %d times", n)
	}
}

// A subagent compacts its own context, and Claude Code logs that in the
// subagent's transcript. The compaction goes out once, under the subagent,
// between that subagent's turns. A background subagent keeps writing after
// its spawn returns, so its file is read in pieces: a compaction that opens a
// later piece still links to the turn the previous hook exported.
func TestHookExportsSubagentCompaction(t *testing.T) {
	for _, grow := range []bool{false, true} {
		t.Run(map[bool]string{false: "whole file", true: "growing file"}[grow], func(t *testing.T) {
			path, exports := compactionEnv(t)
			child := childPath(path, "child")
			// Two messages under one request ID: Unique renames the second turn,
			// so only the state knows the ID a compaction in a later hook links to.
			call := []any{map[string]any{"type": "tool_use", "id": "toolu_acme", "name": "Read", "input": map[string]any{}}}
			turn1 := buildHookSidechainAssistantLineID(liveReviewSession, "child-1", "child", "general-purpose", "m-1", "tool_use", call, 9) + "\n" +
				buildHookToolResultJSONL(liveReviewSession, "toolu_acme", "Acme files") + "\n" +
				childTurn("child-1", "m-1b", "end_turn", "read the Acme files")
			rest := compactionLines("cb-child", "child") + childTurn("child-2", "m-2", "end_turn", "found it")
			result := "agentId: child"
			if grow {
				result = "Async agent launched. " + result
				liveReviewPut(t, child, turn1)
			} else {
				liveReviewPut(t, child, turn1+rest)
			}
			liveReviewPut(t, path, liveReviewSpawn("spawn", "spawn-call", grow)+buildHookToolResultJSONL(liveReviewSession, "spawn-call", result)+"\n"+buildHookAssistantJSONL(liveReviewSession, "parent-close", "end_turn", "done", 5)+"\n")

			liveReviewHook(t, path, "Stop")
			if grow {
				var lastChild string
				for _, g := range exports.gens {
					if g.AgentName == "claude-code/general-purpose" {
						lastChild = g.ID
					}
				}
				if lastChild == "" {
					t.Fatal("first Stop did not export the subagent's first turns")
				}
				if got := state.Load(liveReviewSession).SubagentLastGenerations[subagent.FileKey(child)]; got != lastChild {
					t.Fatalf("state remembers the subagent's last turn as %q, want the exported %q", got, lastChild)
				}
				liveReviewPut(t, child, turn1+rest)
			}
			liveReviewHook(t, path, "Stop")
			liveReviewHook(t, path, "SessionEnd")

			compactions := exports.compactions()
			if len(compactions) != 1 {
				t.Fatalf("exported %d compactions, want 1", len(compactions))
			}
			c := compactions[0]
			var before compactionGen
			var after int
			for _, g := range exports.gens {
				if g.AgentName == "claude-code/general-purpose" && g.ResponseID == "child-1" {
					before = g
				}
				if slices.Equal(g.ParentGenerationIDs, []string{c.ID}) {
					after++
				}
			}
			if before.ID == "" || !strings.HasSuffix(before.ID, "#1") {
				t.Fatalf("subagent's second turn under child-1 = %q, want it renamed by Unique", before.ID)
			}
			wantParents(t, "compaction", c, before.ID)
			// The spawn said Explorer, the turns say general-purpose: the
			// compaction takes the turns' name.
			if c.AgentName != before.AgentName {
				t.Errorf("compaction agent = %v, turns = %v", c.AgentName, before.AgentName)
			}
			if after != 1 {
				t.Errorf("%d generations follow the compaction, want the subagent's next turn", after)
			}
			// A resumed session can read on in this subagent's transcript, so
			// its last turn must survive SessionEnd like its offset does.
			st := state.Load(liveReviewSession)
			if len(st.SubagentLastGenerations) == 0 {
				t.Errorf("SessionEnd dropped the subagent's last turn")
			}
			if len(st.SubagentOffsets) == 0 {
				t.Errorf("SessionEnd dropped the subagent's offset")
			}
		})
	}
}

// SessionEnd has no later read, so it sends the compactions left in the
// session transcript and in a subagent's, but not one behind a turn the read
// still holds: that turn has no stop reason yet, and the compaction waits with
// it so the two keep their order when a resumed session reads them. A
// background subagent can still be writing, so its file ends in a half-written
// line. An answer the user interrupts keeps no stop reason forever, but it is
// not being written: Claude Code writes the interrupt marker after it, so a
// /compact after it, right before exit, still goes out.
func TestHookSessionEndCompactionAfterTurnWithoutStopReason(t *testing.T) {
	turn1 := childTurn("child-1", "m-1", "end_turn", "read the Acme files")
	half := `{"type":"assistant","uuid":"child-half","sessionId":"` + liveReviewSession + `"`
	answer := buildHookUserJSONL(liveReviewSession, "write the Acme summary") + "\n" +
		buildHookAssistantJSONL(liveReviewSession, "req-1", "end_turn", "done", 5) + "\n" +
		buildHookUserJSONL(liveReviewSession, "now the Nordwind one") + "\n" +
		buildHookAssistantJSONL(liveReviewSession, "req-2", "", "starting on Nordw", 5) + "\n"
	command := userLine("c-int", "<command-name>/compact</command-name>", false) + userLine("o-int", "<local-command-stdout>Compacted</local-command-stdout>", false)
	for _, tc := range []struct {
		name, child, main string
		want              int
	}{
		{"subagent, after its last complete turn", turn1 + compactionLines("cb-tail", "child") + half, "", 1},
		{"subagent, after a held turn", turn1 + childTurn("child-held", "m-held", "", "still writing") + compactionLines("cb-tail", "child") + half, "", 0},
		{"session, after a streaming answer", "", answer + compactionLines("cb-int", "") + command, 0},
		{"session, after an interrupted answer", "", answer + buildHookUserJSONL(liveReviewSession, "[Request interrupted by user]") + "\n" + compactionLines("cb-int", "") + command, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, exports := compactionEnv(t)
			if tc.child != "" {
				liveReviewPut(t, childPath(path, "child"), tc.child)
				liveReviewPut(t, path, liveReviewSpawn("spawn", "spawn-call", true)+buildHookToolResultJSONL(liveReviewSession, "spawn-call", "Async agent launched. agentId: child")+"\n"+buildHookAssistantJSONL(liveReviewSession, "parent-close", "end_turn", "started it", 5)+"\n")
				liveReviewHook(t, path, "Stop")
			} else {
				liveReviewPut(t, path, tc.main)
			}
			liveReviewHook(t, path, "SessionEnd")
			if n := len(exports.compactions()); n != tc.want {
				t.Fatalf("SessionEnd exported %d compactions, want %d", n, tc.want)
			}
		})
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
	for _, tc := range []struct {
		name string
		raw  []transcript.Line
		want int64
	}{
		// Zero means no limit to Process, so a held line at the start of the
		// file must still give a positive limit.
		{"held turn at offset zero", []transcript.Line{{Type: "assistant", StartOffset: 0, EndOffset: 40}}, 1},
		{"answered tool call without a stop reason", []transcript.Line{toolUse, result("file contents for Acme")}, 10},
		{"interrupted tool call", []transcript.Line{toolUse, result("[Request interrupted by user for tool use]")}, math.MaxInt64},
		{"tool result quoting the marker", []transcript.Line{toolUse, result(`const interruptMarker = "[Request interrupted by user"`)}, 10},
	} {
		if got := firstHeldTurn(tc.raw, 0); got != tc.want {
			t.Errorf("%s: firstHeldTurn = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// /compact, /clear and /exit run locally and get no answer from the model,
// so a transcript that ends at their command line or output has nothing to
// wait for, and they do not release a held turn. A slash command that goes
// to the model, such as a skill, still waits.
func TestCompactionCommandVariants(t *testing.T) {
	skill := "<command-name>/acme-review</command-name>\n<command-message>acme-review</command-message>\n<command-args></command-args>"
	for _, tc := range []struct {
		content any
		settle  bool
	}{
		{slashRecord("/compact"), false},
		{slashRecord("/clear"), false},
		{slashRecord("/exit"), false},
		{[]any{map[string]any{"type": "text", "text": slashRecord("/compact")}}, false},
		{[]any{map[string]any{"type": "text", "text": "<local-command-stdout>Acme</local-command-stdout>"}}, false},
		{skill, true},
	} {
		var line transcript.Line
		if err := json.Unmarshal([]byte(slashUserLine(liveReviewSession, "acme", "", hookFixtureTimestamp, false, tc.content)), &line); err != nil {
			t.Fatal(err)
		}
		line.StartOffset, line.EndOffset = 20, 30
		if got := tailNeedsSettle(line, 0); got != tc.settle {
			t.Errorf("tailNeedsSettle = %v, want %v: %v", got, tc.settle, tc.content)
		}
		held := transcript.Line{Type: "assistant", StartOffset: 10, EndOffset: 20}
		if firstHeldTurn([]transcript.Line{held, line}, 0) != 10 {
			t.Errorf("command released a held turn: %v", tc.content)
		}
	}
}

func TestHookInterruptedChildBeforeCompaction(t *testing.T) {
	const marker = "[Request interrupted by user for tool use]"
	for _, result := range []string{marker, marker + "\nAcme output"} {
		t.Run(result, func(t *testing.T) {
			path, exports := compactionEnv(t)
			liveReviewPut(t, path, "")
			child := childPath(path, "birke")
			call := strings.Replace(buildHookAssistantToolUseJSONLAt(liveReviewSession, "birke", "lumen", "Read", hookFixtureTimestamp), `"stop_reason":"tool_use"`, `"stop_reason":null`, 1)
			prefix := call + "\n" + buildHookToolResultJSONL(liveReviewSession, "lumen", result) + "\n" + compactionLines("acme", "")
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
			if len(gens) != 3 {
				t.Fatalf("got %d generations on resume, want call, compaction, answer", len(gens))
			}
			if _, out := gens[0].usageTokens(); out != 7 {
				t.Error("first generation was not the tool call")
			}
			wantParents(t, "compaction", gens[1], gens[0].ID)
			wantParents(t, "answer", gens[2], gens[1].ID)
		})
	}
}

func TestHookSummaryCannotEmitSkillMetadata(t *testing.T) {
	path, exports := compactionEnv(t)
	t.Setenv("AGENTO11Y_CONTENT_CAPTURE_MODE", "metadata_only")
	rec := installGlobalSpanRecorder(t)
	liveReviewPut(t, path, boundaryLine("acme", "")+summaryLine("acme", "", "<command-name>/nordwind</command-name>")+
		slashUserLine(liveReviewSession, "lumen", "s-acme", hookFixtureTimestamp, true, "Base directory for this skill: Acme")+"\n"+
		buildHookAssistantJSONL(liveReviewSession, "acme-2", "end_turn", "Acme reply", 8)+"\n")
	liveReviewHook(t, path, "Stop")
	if len(exports.gens) != 2 {
		t.Errorf("got %d generations, want the compaction and the answer", len(exports.gens))
	}
	if strings.Contains(exports.body.String(), "nordwind") {
		t.Error("metadata_only export carries the compact summary")
	}
	if strings.Contains(exports.body.String(), "Acme reply") {
		t.Error("metadata_only export carries the answer text")
	}
	for _, span := range rec.Ended() {
		if spanAttr(span, "gen_ai.skill.name") == "nordwind" {
			t.Error("compact summary leaked as a skill name")
		}
	}
}

func TestHookCompactionAfterOffsetOnlyCheckpoint(t *testing.T) {
	path, exports := compactionEnv(t)
	child := childPath(path, "birke")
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
	liveReviewPut(t, path, mainTurn+compactionLines("acme", ""))
	liveReviewPut(t, child, childTurn+boundaryLine("birke", ""))
	liveReviewHook(t, path, "SessionEnd")
	gens := exports.gens
	if len(gens) != 4 {
		t.Fatalf("got %d generations, want two turns and their compactions", len(gens))
	}
	wantParents(t, "main compaction", gens[2], gens[0].ID)
	wantParents(t, "subagent compaction", gens[3], gens[1].ID)
	if gens[3].AgentName != gens[1].AgentName {
		t.Errorf("subagent compaction agent = %q, want the turn's %q", gens[3].AgentName, gens[1].AgentName)
	}
}

func TestSessionEndLocalCommandWaitsForHeldTurn(t *testing.T) {
	path, exports := compactionEnv(t)
	command := "<command-message>compact</command-message>\n<command-name>/compact</command-name>"
	prefix := buildHookAssistantJSONL(liveReviewSession, "lumen", "", "Acme", 5) + "\n" + compactionLines("acme", "") + userLine("birke", command, false)
	liveReviewPut(t, path, prefix)
	// The next poll sees the interrupt. Only that marker can release the compaction.
	reads := settleReads(t, path, time.Second, func(n int) {
		if n == 1 {
			liveReviewPut(t, path, prefix+buildHookUserJSONL(liveReviewSession, "[Request interrupted by user]")+"\n")
		}
	})
	liveReviewHook(t, path, "SessionEnd")
	if *reads != 2 {
		t.Errorf("SessionEnd took %d reads, want it to settle on the interrupt", *reads)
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
	liveReviewPut(t, path, before+compactionLines("acme", ""))
	liveReviewHook(t, path, "SessionEnd")
	if len(exports.gens) != 1 || len(exports.gens[0].ParentGenerationIDs) != 0 {
		t.Fatalf("compaction refers to an unexported answer: %+v", exports.gens)
	}
}
