package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/transcript"
)

// Invented transcript pieces. Turn 1 starts an automatic compaction that only
// completes after turn 1 stopped; turn 2 runs a manual one that completes
// while turn 2 is still running.
var (
	compactionTurn1 = []string{
		`{"type":"session.start","id":"ev-1","timestamp":"2026-05-18T12:00:00Z","data":{"sessionId":"sess","copilotVersion":"1.0.60"}}`,
		`{"type":"user.message","id":"ev-2","timestamp":"2026-05-18T12:00:01Z","data":{"content":"refactor the Acme billing module","interactionId":"int-1"}}`,
		`{"type":"assistant.message","id":"ev-3","timestamp":"2026-05-18T12:00:08Z","data":{"messageId":"msg-1","model":"claude-sonnet-4.6","content":"refactored","interactionId":"int-1","turnId":"0","outputTokens":40,"requestId":"req-1"}}`,
		`{"type":"session.compaction_start","id":"ev-4","timestamp":"2026-05-18T12:00:10Z","data":{"trigger":"threshold"}}`,
	}
	compactionTurn2 = []string{
		`{"type":"session.compaction_complete","id":"ev-5","timestamp":"2026-05-18T12:01:10Z","data":{"success":true,"trigger":"threshold","requestId":"cmp-req-1","checkpointNumber":1,"preCompactionTokens":150000,"postCompactionTokens":40000,"messagesRemoved":90,"summaryContent":"Nordwind summary one","compactionTokensUsed":{"model":"claude-sonnet-4.6","inputTokens":151000,"outputTokens":3000,"cacheReadTokens":20000,"duration":45000,"provider":{"id":"copilot"}}}}`,
		`{"type":"user.message","id":"ev-6","timestamp":"2026-05-18T12:02:00Z","data":{"content":"now add tests","interactionId":"int-2"}}`,
		`{"type":"session.compaction_start","id":"ev-7","timestamp":"2026-05-18T12:02:05Z","data":{"trigger":"manual"}}`,
		`{"type":"session.compaction_complete","id":"ev-8","timestamp":"2026-05-18T12:02:30Z","data":{"success":true,"trigger":"manual","requestId":"cmp-req-2","checkpointNumber":2,"preCompactionTokens":60000,"postCompactionTokens":20000,"summaryContent":"Nordwind summary two","compactionTokensUsed":{"model":"claude-sonnet-4.6","inputTokens":61000,"outputTokens":1200}}}`,
		`{"type":"assistant.message","id":"ev-9","timestamp":"2026-05-18T12:02:40Z","data":{"messageId":"msg-2","model":"claude-sonnet-4.6","content":"tests added","interactionId":"int-2","turnId":"1","outputTokens":30,"requestId":"req-2"}}`,
	}
	compactionTurn3 = []string{
		`{"type":"user.message","id":"ev-10","timestamp":"2026-05-18T12:03:00Z","data":{"content":"ship it","interactionId":"int-3"}}`,
		`{"type":"assistant.message","id":"ev-11","timestamp":"2026-05-18T12:03:05Z","data":{"messageId":"msg-3","model":"claude-sonnet-4.6","content":"shipped","interactionId":"int-3","turnId":"2","outputTokens":10,"requestId":"req-3"}}`,
	}
)

type exportedGeneration struct {
	ID                  string            `json:"id"`
	ParentGenerationIDs []string          `json:"parent_generation_ids"`
	Tags                map[string]string `json:"tags"`
	Metadata            map[string]any    `json:"metadata"`
	Input               []json.RawMessage `json:"input"`
	Output              []json.RawMessage `json:"output"`
	StopReason          string            `json:"stop_reason"`
}

type generationRecorder struct {
	mu     sync.Mutex
	bodies []string
	gens   []exportedGeneration
}

func (r *generationRecorder) capture(t *testing.T) func(string) {
	return func(body string) {
		var req struct {
			Generations []exportedGeneration `json:"generations"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &req))
		r.mu.Lock()
		defer r.mu.Unlock()
		r.bodies = append(r.bodies, body)
		r.gens = append(r.gens, req.Generations...)
	}
}

// take returns what was exported since the last call.
func (r *generationRecorder) take() ([]exportedGeneration, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	gens, body := r.gens, strings.Join(r.bodies, "\n")
	r.gens, r.bodies = nil, nil
	return gens, body
}

func appendTranscript(t *testing.T, path string, lines []string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(strings.Join(lines, "\n") + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func setupCompactionExport(t *testing.T, mode agento11y.ContentCaptureMode) (*generationRecorder, string, config.Config) {
	t.Helper()
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", mode.String())
	rec := &generationRecorder{}
	server := newAcceptedGenerationServer(t, rec.capture(t))
	t.Cleanup(server.Close)
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	return rec, filepath.Join(t.TempDir(), "events.jsonl"), config.Config{ContentCapture: mode}
}

func runTurn(cfg config.Config, logger *log.Logger, transcriptPath, prompt, promptAt, stopAt string) {
	UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"` + promptAt + `"`), Prompt: prompt}, cfg, logger)
	Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: "sess", Timestamp: []byte(`"` + stopAt + `"`), StopReasonJSON: "end_turn", TranscriptPathJSON: transcriptPath}, cfg, logger)
}

func splitByKind(gens []exportedGeneration) (turns, compactions []exportedGeneration) {
	for _, g := range gens {
		if g.Tags["copilot.call_kind"] == "compaction" {
			compactions = append(compactions, g)
		} else {
			turns = append(turns, g)
		}
	}
	return turns, compactions
}

func TestStopExportsCompactionsWithParentEdges(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeFull)
	logger := log.New(io.Discard, "", 0)
	turn1ID := mapper.GenerationID("sess", "turn-000001")
	turn2ID := mapper.GenerationID("sess", "turn-000002")
	turn3ID := mapper.GenerationID("sess", "turn-000003")

	SessionStart(Payload{HookEventNameJSON: "SessionStart", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:00Z"`), SourceValue: "new"}, cfg, logger)

	// Turn 1: the compaction has started but not completed.
	appendTranscript(t, transcriptPath, compactionTurn1)
	runTurn(cfg, logger, transcriptPath, "refactor the Acme billing module", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
	gens, _ := rec.take()
	turns, compactions := splitByKind(gens)
	require.Len(t, turns, 1)
	require.Empty(t, compactions)
	assert.Equal(t, turn1ID, turns[0].ID)
	assert.Empty(t, turns[0].ParentGenerationIDs)
	// Copilot sends source=new for a plain launch too, so no /clear marker.
	assert.NotContains(t, turns[0].Metadata, "copilot.session_start_source")
	assert.NotContains(t, turns[0].Metadata, "copilot.previous_session_id")

	// Turn 2: both compactions complete in the transcript now.
	appendTranscript(t, transcriptPath, compactionTurn2)
	runTurn(cfg, logger, transcriptPath, "now add tests", "2026-05-18T12:02:00Z", "2026-05-18T12:02:45Z")
	gens, body := rec.take()
	turns, compactions = splitByKind(gens)
	require.Len(t, turns, 1)
	require.Len(t, compactions, 2)
	autoGen, manualGen := compactions[0], compactions[1]
	if autoGen.Metadata["copilot.compaction.reason"] != "auto" {
		autoGen, manualGen = manualGen, autoGen
	}
	assert.Equal(t, "auto", autoGen.Metadata["copilot.compaction.reason"])
	assert.Equal(t, "manual", manualGen.Metadata["copilot.compaction.reason"])
	// The auto compaction started during turn 1 and finished before turn 2.
	assert.Equal(t, []string{turn1ID}, autoGen.ParentGenerationIDs)
	assert.Equal(t, []string{autoGen.ID}, turns[0].ParentGenerationIDs)
	// The manual one started and finished during turn 2.
	assert.Equal(t, []string{turn2ID}, manualGen.ParentGenerationIDs)
	assert.Contains(t, body, "Nordwind summary one")
	assert.Contains(t, body, "Nordwind summary two")
	for _, raw := range turns[0].Input {
		assert.NotContains(t, string(raw), "Nordwind summary", "the summary is not the next turn's prompt")
	}

	// Turn 3: no compaction is sent again, and turn 3 follows the manual one.
	appendTranscript(t, transcriptPath, compactionTurn3)
	runTurn(cfg, logger, transcriptPath, "ship it", "2026-05-18T12:03:00Z", "2026-05-18T12:03:10Z")
	gens, _ = rec.take()
	turns, compactions = splitByKind(gens)
	require.Len(t, turns, 1)
	assert.Empty(t, compactions, "compactions exported by an earlier Stop are not sent again")
	assert.Equal(t, turn3ID, turns[0].ID)
	assert.Equal(t, []string{manualGen.ID}, turns[0].ParentGenerationIDs)

	session := fragment.LoadSessionTolerant("sess", logger)
	require.NotNil(t, session)
	assert.Len(t, session.ExportedCompactions, 2)
	require.NotNil(t, session.LastCompaction)
	assert.Equal(t, manualGen.ID, session.LastCompaction.GenerationID)
}

func startSession(cfg config.Config, logger *log.Logger, source, at string) {
	SessionStart(Payload{HookEventNameJSON: "SessionStart", SessionIDJSON: "sess", Timestamp: []byte(`"` + at + `"`), SourceValue: source}, cfg, logger)
}

func TestStopDoesNotResendCompactionsAfterResume(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeFull)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendTranscript(t, transcriptPath, compactionTurn1)
	appendTranscript(t, transcriptPath, compactionTurn2)

	runTurn(cfg, logger, transcriptPath, "now add tests", "2026-05-18T12:02:00Z", "2026-05-18T12:02:45Z")
	first, _ := rec.take()
	_, firstCompactions := splitByKind(first)
	require.Len(t, firstCompactions, 2)

	// A compaction that completes after the last Stop goes out at sessionEnd,
	// the last point before the session state is dropped.
	appendTranscript(t, transcriptPath, []string{
		`{"type":"session.compaction_start","id":"ev-12","timestamp":"2026-05-18T12:02:50Z","data":{"trigger":"threshold"}}`,
		`{"type":"session.compaction_complete","id":"ev-13","timestamp":"2026-05-18T12:02:55Z","data":{"success":true,"trigger":"threshold","requestId":"cmp-req-late","summaryContent":"Nordwind late summary"}}`,
	})
	SessionEnd(Payload{HookEventNameJSON: "SessionEnd", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:03:00Z"`)}, cfg, logger)
	// Only the scan and what it exported outlive the session.
	carried := fragment.LoadSessionTolerant("sess", logger)
	require.NotNil(t, carried)
	assert.Empty(t, carried.ActiveTurnID)
	assert.Equal(t, 1, carried.NextTurnIndex, "a resumed turn does not reuse a turn id")
	require.NotNil(t, carried.CompactionScan)
	assert.Len(t, carried.ExportedCompactions, 3)
	atEnd, endBody := rec.take()
	endTurns, endCompactions := splitByKind(atEnd)
	assert.Empty(t, endTurns)
	require.Len(t, endCompactions, 1, "only the late compaction is new at sessionEnd")
	late := endCompactions[0]
	// It follows the manual compaction that ran during the last turn.
	assert.Equal(t, []string{compactionID("cmp-req-2")}, late.ParentGenerationIDs)
	assert.Equal(t, "session", late.Metadata["copilot.compaction.model_source"])
	assert.Contains(t, endBody, `"name":"claude-sonnet-4.6"`)
	assert.Contains(t, endBody, "Nordwind late summary")

	// A resume then writes to the same events.jsonl. Nothing of the first
	// life is sent again, but a compaction after the resume is.
	SessionEnd(Payload{HookEventNameJSON: "SessionEnd", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:03:01Z"`)}, cfg, logger)
	again, _ := rec.take()
	assert.Empty(t, again, "a second sessionEnd has nothing new to send")
	startSession(cfg, logger, "resume", "2026-05-18T12:10:00Z")
	appendTranscript(t, transcriptPath, []string{
		`{"type":"user.message","id":"ev-20","timestamp":"2026-05-18T12:10:01Z","data":{"content":"keep going","interactionId":"int-4"}}`,
		`{"type":"session.compaction_start","id":"ev-21","timestamp":"2026-05-18T12:10:02Z","data":{"trigger":"manual"}}`,
		`{"type":"session.compaction_complete","id":"ev-22","timestamp":"2026-05-18T12:10:20Z","data":{"success":true,"trigger":"manual","requestId":"cmp-req-3","summaryContent":"Nordwind summary three"}}`,
		`{"type":"assistant.message","id":"ev-23","timestamp":"2026-05-18T12:10:30Z","data":{"messageId":"msg-4","model":"claude-sonnet-4.6","content":"kept going","interactionId":"int-4","turnId":"3","outputTokens":10,"requestId":"req-4"}}`,
	})
	runTurn(cfg, logger, transcriptPath, "keep going", "2026-05-18T12:10:01Z", "2026-05-18T12:10:40Z")
	second, body := rec.take()
	turns, secondCompactions := splitByKind(second)
	require.Len(t, turns, 1)
	require.Len(t, secondCompactions, 1, "only the compaction after the resume is new")
	assert.Equal(t, "manual", secondCompactions[0].Metadata["copilot.compaction.reason"])
	assert.Equal(t, []string{turns[0].ID}, secondCompactions[0].ParentGenerationIDs)
	assert.NotContains(t, body, "Nordwind summary one")
	assert.NotContains(t, body, "Nordwind summary two")
	assert.NotContains(t, body, "Nordwind late summary")
	for _, g := range append(firstCompactions, late) {
		assert.NotEqual(t, g.ID, secondCompactions[0].ID)
	}
}

// A long session's transcript outgrows the per-Stop byte budget. The scan
// goes on from where it stopped, so a compaction past the budget is still
// exported, once, and an oversized line on the way costs only itself.
func TestStopFindsCompactionPastTheByteBudget(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")

	f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	// About 33 MiB of invented tool output, in lines under the 1 MiB cap,
	// plus one line over it.
	filler := `{"type":"tool.execution_complete","id":"ev-f","timestamp":"2026-05-18T12:00:02Z","data":{"result":"` + strings.Repeat("x", 512*1024) + `"}}` + "\n"
	for range 66 {
		_, err = f.WriteString(filler)
		require.NoError(t, err)
	}
	_, err = f.WriteString(`{"type":"tool.execution_complete","id":"ev-big","data":{"result":"` + strings.Repeat("y", 2*1024*1024) + `"}}` + "\n")
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"session.compaction_complete","id":"ev-c","timestamp":"2026-05-18T12:00:20Z","data":{"success":true,"trigger":"threshold","requestId":"cmp-req-far","preCompactionTokens":150000}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	var compactions []exportedGeneration
	foundAt := -1
	for i := range 3 {
		promptAt := fmt.Sprintf("2026-05-18T12:00:%02dZ", 21+10*i)
		stopAt := fmt.Sprintf("2026-05-18T12:00:%02dZ", 29+10*i)
		runTurn(cfg, logger, transcriptPath, "keep going", promptAt, stopAt)
		gens, _ := rec.take()
		_, got := splitByKind(gens)
		if len(got) > 0 && foundAt < 0 {
			foundAt = i
		}
		compactions = append(compactions, got...)
	}
	assert.Equal(t, 1, foundAt, "the first Stop stops at the budget, the second reads on")
	require.Len(t, compactions, 1)
	assert.Equal(t, mapper.CompactionGenerationID("sess", transcript.Compaction{RequestID: "cmp-req-far"}), compactions[0].ID)
}

// A first install finds a transcript that already holds compactions; they
// predate the plugin and are not exported.
func TestStopSkipsCompactionsFromBeforeTheSessionState(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeFull)
	logger := log.New(io.Discard, "", 0)
	appendTranscript(t, transcriptPath, compactionTurn1)
	appendTranscript(t, transcriptPath, compactionTurn2)
	appendTranscript(t, transcriptPath, compactionTurn3)

	runTurn(cfg, logger, transcriptPath, "ship it", "2026-05-18T12:03:00Z", "2026-05-18T12:03:10Z")
	gens, _ := rec.take()
	turns, compactions := splitByKind(gens)
	require.Len(t, turns, 1)
	assert.Empty(t, compactions)
	assert.Empty(t, turns[0].ParentGenerationIDs)
}

func TestStopCompactionMetadataOnlyLeavesOutSummary(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendTranscript(t, transcriptPath, compactionTurn1)
	appendTranscript(t, transcriptPath, compactionTurn2)

	runTurn(cfg, logger, transcriptPath, "now add tests", "2026-05-18T12:02:00Z", "2026-05-18T12:02:45Z")
	gens, body := rec.take()
	_, compactions := splitByKind(gens)
	require.Len(t, compactions, 2)
	for _, g := range compactions {
		assert.Empty(t, g.Output)
		assert.Empty(t, g.Input)
		assert.NotNil(t, g.Metadata["copilot.compaction.tokens_before"])
	}
	assert.NotContains(t, body, "Nordwind summary")
	assert.NotContains(t, body, "now add tests")
}

func endSession(cfg config.Config, logger *log.Logger, at string) {
	SessionEnd(Payload{HookEventNameJSON: "SessionEnd", SessionIDJSON: "sess", Timestamp: []byte(`"` + at + `"`)}, cfg, logger)
}

// appendFiller writes about 33 MiB of invented tool output, more than one
// Stop's scan budget.
func appendFiller(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	filler := `{"type":"tool.execution_complete","id":"ev-f","timestamp":"2026-05-18T12:00:02Z","data":{"result":"` + strings.Repeat("x", 512*1024) + `"}}` + "\n"
	for range 66 {
		_, err = f.WriteString(filler)
		require.NoError(t, err)
	}
	require.NoError(t, f.Close())
}

// A resumed session writes to the same events.jsonl. The scan goes on from
// where the earlier life stopped instead of rereading the file from the
// start, so a compaction after the resume is found by the first Stop even
// when the old part of the file is larger than one Stop's budget.
func TestResumeGoesOnScanningWhereTheLastSessionStopped(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendFiller(t, transcriptPath)
	runTurn(cfg, logger, transcriptPath, "summarise the Acme logs", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
	endSession(cfg, logger, "2026-05-18T12:01:00Z")
	_, _ = rec.take()

	startSession(cfg, logger, "resume", "2026-05-18T12:10:00Z")
	appendTranscript(t, transcriptPath, []string{
		`{"type":"user.message","id":"ev-30","timestamp":"2026-05-18T12:10:01Z","data":{"content":"keep going","interactionId":"int-5"}}`,
		`{"type":"session.compaction_start","id":"ev-31","timestamp":"2026-05-18T12:10:02Z","data":{"trigger":"manual"}}`,
		`{"type":"session.compaction_complete","id":"ev-32","timestamp":"2026-05-18T12:10:20Z","data":{"success":true,"trigger":"manual","requestId":"cmp-req-resumed"}}`,
	})
	runTurn(cfg, logger, transcriptPath, "keep going", "2026-05-18T12:10:01Z", "2026-05-18T12:10:40Z")
	gens, _ := rec.take()
	turns, compactions := splitByKind(gens)
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1, "the first Stop after the resume finds the new compaction")
	assert.Equal(t, mapper.CompactionGenerationID("sess", transcript.Compaction{RequestID: "cmp-req-resumed"}), compactions[0].ID)
	assert.Equal(t, []string{turns[0].ID}, compactions[0].ParentGenerationIDs)

	runTurn(cfg, logger, transcriptPath, "and again", "2026-05-18T12:11:00Z", "2026-05-18T12:11:10Z")
	endSession(cfg, logger, "2026-05-18T12:12:00Z")
	gens, _ = rec.take()
	_, compactions = splitByKind(gens)
	assert.Empty(t, compactions, "the compaction is not sent twice")
}

// A compaction that completes after the last Stop goes out at sessionEnd.
// When that export fails it is not counted as done: the resumed session
// sends it, once, even though it completed before the resume.
func TestFailedSessionEndCompactionIsSentAfterResume(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeFull)
	endpoint := os.Getenv("SIGIL_ENDPOINT")
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendTranscript(t, transcriptPath, compactionTurn1)
	runTurn(cfg, logger, transcriptPath, "refactor the Acme billing module", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
	_, _ = rec.take()

	late := []string{
		`{"type":"session.compaction_start","id":"ev-40","timestamp":"2026-05-18T12:00:40Z","data":{"trigger":"threshold"}}`,
		`{"type":"session.compaction_complete","id":"ev-41","timestamp":"2026-05-18T12:00:50Z","data":{"success":true,"trigger":"threshold","requestId":"cmp-req-unsent","summaryContent":"Nordwind unsent summary"}}`,
	}
	appendTranscript(t, transcriptPath, late)
	t.Setenv("SIGIL_ENDPOINT", "://bad-endpoint")
	endSession(cfg, logger, "2026-05-18T12:01:00Z")
	t.Setenv("SIGIL_ENDPOINT", endpoint)
	gens, _ := rec.take()
	require.Empty(t, gens)

	startSession(cfg, logger, "resume", "2026-05-18T12:10:00Z")
	appendTranscript(t, transcriptPath, compactionTurn3)
	runTurn(cfg, logger, transcriptPath, "ship it", "2026-05-18T12:10:01Z", "2026-05-18T12:10:10Z")
	gens, body := rec.take()
	turns, compactions := splitByKind(gens)
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1, "the compaction whose export failed is sent after the resume")
	unsentID := mapper.CompactionGenerationID("sess", transcript.Compaction{RequestID: "cmp-req-unsent"})
	assert.Equal(t, unsentID, compactions[0].ID)
	assert.Equal(t, []string{mapper.GenerationID("sess", "turn-000001")}, compactions[0].ParentGenerationIDs)
	assert.Equal(t, []string{unsentID}, turns[0].ParentGenerationIDs)
	assert.Contains(t, body, "Nordwind unsent summary")

	endSession(cfg, logger, "2026-05-18T12:11:00Z")
	gens, _ = rec.take()
	assert.Empty(t, gens, "it is not sent twice")
}

// A compaction can finish after the session started but before its first
// exported turn, for example a /compact typed right after a resume whose
// state the stale cleanup removed. No turn precedes it, but the first turn
// runs on the compacted context and follows it.
func TestFirstTurnFollowsCompactionBeforeIt(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeFull)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "resume", "2026-05-18T12:00:00Z")
	appendTranscript(t, transcriptPath, []string{
		`{"type":"session.compaction_start","id":"ev-50","timestamp":"2026-05-18T12:00:05Z","data":{"trigger":"manual"}}`,
		`{"type":"session.compaction_complete","id":"ev-51","timestamp":"2026-05-18T12:00:20Z","data":{"success":true,"trigger":"manual","requestId":"cmp-req-first"}}`,
		`{"type":"user.message","id":"ev-52","timestamp":"2026-05-18T12:00:30Z","data":{"content":"check the Nordwind invoices","interactionId":"int-6"}}`,
		`{"type":"assistant.message","id":"ev-53","timestamp":"2026-05-18T12:00:35Z","data":{"messageId":"msg-6","model":"claude-sonnet-4.6","content":"checked","interactionId":"int-6","turnId":"0","outputTokens":10,"requestId":"req-6"}}`,
	})
	runTurn(cfg, logger, transcriptPath, "check the Nordwind invoices", "2026-05-18T12:00:30Z", "2026-05-18T12:00:40Z")
	gens, _ := rec.take()
	turns, compactions := splitByKind(gens)
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1)
	firstID := mapper.CompactionGenerationID("sess", transcript.Compaction{RequestID: "cmp-req-first"})
	assert.Equal(t, firstID, compactions[0].ID)
	assert.Empty(t, compactions[0].ParentGenerationIDs, "no turn ran before it")
	assert.Equal(t, []string{firstID}, turns[0].ParentGenerationIDs)
}

// assertNoParentCycle walks the parent edges from every exported generation
// and fails if one reaches itself. A later export of the same id replaces
// the earlier one, as it does on the server.
func assertNoParentCycle(t *testing.T, gens []exportedGeneration) {
	t.Helper()
	parents := make(map[string][]string, len(gens))
	for _, g := range gens {
		parents[g.ID] = g.ParentGenerationIDs
	}
	for start := range parents {
		seen := map[string]bool{}
		stack := append([]string(nil), parents[start]...)
		for len(stack) > 0 {
			id := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			require.NotEqual(t, start, id, "generation %s is its own ancestor", start)
			if seen[id] {
				continue
			}
			seen[id] = true
			stack = append(stack, parents[id]...)
		}
	}
}

// A compaction from the previous life reaches the resumed session (its
// sessionEnd export failed, or the scan budget ran out). Its parent is a
// turn of that life; the resumed turn follows it. The resumed turn must not
// reuse the old turn's id, or it becomes its own ancestor.
func TestResumeWithEarlierCompactionHasNoParentCycle(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	endpoint := os.Getenv("SIGIL_ENDPOINT")
	logger := log.New(io.Discard, "", 0)
	var all []exportedGeneration
	collect := func() {
		gens, _ := rec.take()
		all = append(all, gens...)
	}

	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	// Turn 1 starts a compaction that completes only after its Stop.
	appendTranscript(t, transcriptPath, compactionTurn1)
	runTurn(cfg, logger, transcriptPath, "refactor the Acme billing module", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
	collect()
	appendTranscript(t, transcriptPath, []string{
		`{"type":"session.compaction_complete","id":"ev-61","timestamp":"2026-05-18T12:01:10Z","data":{"success":true,"trigger":"threshold","requestId":"cmp-req-carried"}}`,
	})
	t.Setenv("SIGIL_ENDPOINT", "://bad-endpoint")
	endSession(cfg, logger, "2026-05-18T12:03:00Z")
	t.Setenv("SIGIL_ENDPOINT", endpoint)
	collect()

	startSession(cfg, logger, "resume", "2026-05-18T12:10:00Z")
	appendTranscript(t, transcriptPath, compactionTurn3)
	runTurn(cfg, logger, transcriptPath, "ship it", "2026-05-18T12:10:01Z", "2026-05-18T12:10:10Z")
	runTurn(cfg, logger, transcriptPath, "and again", "2026-05-18T12:11:00Z", "2026-05-18T12:11:10Z")
	endSession(cfg, logger, "2026-05-18T12:12:00Z")
	collect()

	turns, compactions := splitByKind(all)
	require.Len(t, compactions, 1, "the compaction goes out once")
	assert.Equal(t, []string{mapper.GenerationID("sess", "turn-000001")}, compactions[0].ParentGenerationIDs)
	turnIDs := map[string]bool{}
	for _, g := range turns {
		assert.False(t, turnIDs[g.ID], "turn id %s exported twice", g.ID)
		turnIDs[g.ID] = true
	}
	assert.Len(t, turnIDs, 3)
	assertNoParentCycle(t, all)
}

func compactionLines(id, startAt, completeAt, requestID string) []string {
	return []string{
		`{"type":"session.compaction_start","id":"` + id + `-s","timestamp":"` + startAt + `","data":{"trigger":"threshold"}}`,
		`{"type":"session.compaction_complete","id":"` + id + `-c","timestamp":"` + completeAt + `","data":{"success":true,"trigger":"threshold","requestId":"` + requestID + `"}}`,
	}
}

func compactionID(requestID string) string {
	return mapper.CompactionGenerationID("sess", transcript.Compaction{RequestID: requestID})
}

func turnGenID(n int) string {
	return mapper.GenerationID("sess", fmt.Sprintf("turn-%06d", n))
}

func parentsByID(gens []exportedGeneration) map[string][]string {
	out := make(map[string][]string, len(gens))
	for _, g := range gens {
		out[g.ID] = g.ParentGenerationIDs
	}
	return out
}

// A turn whose export fails is still a turn that ran, and the compaction
// that started during it follows it, not the turn before.
func TestCompactionDuringAFailedTurnFollowsThatTurn(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	endpoint := os.Getenv("SIGIL_ENDPOINT")
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendTranscript(t, transcriptPath, compactionTurn1[:3])
	runTurn(cfg, logger, transcriptPath, "refactor the Acme billing module", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
	t.Setenv("SIGIL_ENDPOINT", "://bad-endpoint")
	runTurn(cfg, logger, transcriptPath, "now add tests", "2026-05-18T12:01:00Z", "2026-05-18T12:01:30Z")
	t.Setenv("SIGIL_ENDPOINT", endpoint)
	appendTranscript(t, transcriptPath, compactionLines("ev-a", "2026-05-18T12:01:10Z", "2026-05-18T12:01:50Z", "cmp-after-failed"))
	runTurn(cfg, logger, transcriptPath, "ship it", "2026-05-18T12:02:00Z", "2026-05-18T12:02:30Z")
	gens, _ := rec.take()
	assertNoParentCycle(t, gens)
	parents := parentsByID(gens)
	assert.Equal(t, []string{turnGenID(2)}, parents[compactionID("cmp-after-failed")])
	assert.Equal(t, []string{compactionID("cmp-after-failed")}, parents[turnGenID(3)])
}

// Several compactions between two turns form one chain: the turn, each
// compaction after the one before it, then the next turn after the last.
func TestCompactionsBetweenTwoTurnsFormAChain(t *testing.T) {
	cases := map[string]struct {
		afterTurn1 []string
		beforeStop []string
	}{
		"both read at the next Stop": {
			beforeStop: append(compactionLines("ev-a", "2026-05-18T12:00:40Z", "2026-05-18T12:00:50Z", "cmp-chain-1"),
				compactionLines("ev-b", "2026-05-18T12:01:00Z", "2026-05-18T12:01:10Z", "cmp-chain-2")...),
		},
		"the first one read at the Stop of the turn it interrupted": {
			afterTurn1: compactionLines("ev-a", "2026-05-18T12:00:10Z", "2026-05-18T12:00:20Z", "cmp-chain-1"),
			beforeStop: compactionLines("ev-b", "2026-05-18T12:00:40Z", "2026-05-18T12:00:50Z", "cmp-chain-2"),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
			logger := log.New(io.Discard, "", 0)
			startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
			appendTranscript(t, transcriptPath, compactionTurn1[:3])
			appendTranscript(t, transcriptPath, tc.afterTurn1)
			runTurn(cfg, logger, transcriptPath, "refactor the Acme billing module", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
			appendTranscript(t, transcriptPath, tc.beforeStop)
			runTurn(cfg, logger, transcriptPath, "now add tests", "2026-05-18T12:02:00Z", "2026-05-18T12:02:30Z")
			runTurn(cfg, logger, transcriptPath, "ship it", "2026-05-18T12:03:00Z", "2026-05-18T12:03:30Z")
			gens, _ := rec.take()
			assertNoParentCycle(t, gens)
			parents := parentsByID(gens)
			assert.Equal(t, []string{turnGenID(1)}, parents[compactionID("cmp-chain-1")])
			assert.Equal(t, []string{compactionID("cmp-chain-1")}, parents[compactionID("cmp-chain-2")])
			assert.Equal(t, []string{compactionID("cmp-chain-2")}, parents[turnGenID(2)])
			assert.Empty(t, parents[turnGenID(3)])
		})
	}
}

// The first turn after a resume runs on the context the last compaction of
// the earlier life left, whether the last Stop or sessionEnd exported it.
func TestResumedFirstTurnFollowsTheLastCompaction(t *testing.T) {
	cases := map[string]struct {
		duringTurn []string
		afterStop  []string
		want       string
	}{
		"completed during the last turn": {
			duringTurn: compactionLines("ev-a", "2026-05-18T12:00:10Z", "2026-05-18T12:00:20Z", "cmp-last-stop"),
			want:       "cmp-last-stop",
		},
		"exported at sessionEnd": {
			afterStop: compactionLines("ev-b", "2026-05-18T12:00:40Z", "2026-05-18T12:00:50Z", "cmp-last-end"),
			want:      "cmp-last-end",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
			logger := log.New(io.Discard, "", 0)
			startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
			appendTranscript(t, transcriptPath, compactionTurn1[:3])
			appendTranscript(t, transcriptPath, tc.duringTurn)
			runTurn(cfg, logger, transcriptPath, "refactor the Acme billing module", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
			appendTranscript(t, transcriptPath, tc.afterStop)
			endSession(cfg, logger, "2026-05-18T12:01:00Z")

			startSession(cfg, logger, "resume", "2026-05-18T12:10:00Z")
			runTurn(cfg, logger, transcriptPath, "keep going", "2026-05-18T12:10:01Z", "2026-05-18T12:10:30Z")
			runTurn(cfg, logger, transcriptPath, "and again", "2026-05-18T12:11:00Z", "2026-05-18T12:11:30Z")
			gens, _ := rec.take()
			assertNoParentCycle(t, gens)
			parents := parentsByID(gens)
			assert.Equal(t, []string{turnGenID(1)}, parents[compactionID(tc.want)])
			assert.Equal(t, []string{compactionID(tc.want)}, parents[turnGenID(2)], "the first resumed turn follows the compaction")
			assert.Empty(t, parents[turnGenID(3)])
		})
	}
}

// The scan can fall more than one piece behind (a first install in a long
// session). A compaction from turn 1 that only turn 3's Stop reads is not
// turn 3's parent: turn 2 ran on it and is already exported.
func TestLaggingScanDoesNotLinkTheWrongTurn(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendFiller(t, transcriptPath)
	appendFiller(t, transcriptPath)
	appendTranscript(t, transcriptPath, compactionLines("ev-a", "2026-05-18T12:00:10Z", "2026-05-18T12:00:20Z", "cmp-lagging"))
	runTurn(cfg, logger, transcriptPath, "summarise the Nordwind logs", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
	runTurn(cfg, logger, transcriptPath, "go on", "2026-05-18T12:01:00Z", "2026-05-18T12:01:30Z")
	runTurn(cfg, logger, transcriptPath, "and on", "2026-05-18T12:02:00Z", "2026-05-18T12:02:30Z")
	gens, _ := rec.take()
	assertNoParentCycle(t, gens)
	parents := parentsByID(gens)
	require.Contains(t, parents, compactionID("cmp-lagging"), "the third Stop reads the compaction")
	assert.Equal(t, []string{turnGenID(1)}, parents[compactionID("cmp-lagging")])
	assert.Empty(t, parents[turnGenID(3)], "turn 3 did not run right after it")
}

// failCompactionEnqueue makes the export of one compaction fail with err,
// the first times attempts, or every attempt when times is negative.
func failCompactionEnqueue(t *testing.T, requestID string, err error, times int) {
	t.Helper()
	orig := recordCompaction
	id := compactionID(requestID)
	recordCompaction = func(ctx context.Context, client *agento11y.Client, start agento11y.GenerationStart, gen agento11y.Generation, callErr error, tools func(context.Context)) error {
		if gen.ID == id && times != 0 {
			times--
			return err
		}
		return orig(ctx, client, start, gen, callErr, tools)
	}
	t.Cleanup(func() { recordCompaction = orig })
}

// A compaction that failed to enqueue is read again at the next Stop and
// sent then. The turn that ran on it already took it as its parent; the
// later turn does not take it too.
func TestRetriedCompactionParentsOnlyOneTurn(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	failCompactionEnqueue(t, "cmp-retried", fmt.Errorf("%w: queue full", agento11y.ErrEnqueueFailed), 1)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendTranscript(t, transcriptPath, compactionTurn1[:3])
	runTurn(cfg, logger, transcriptPath, "refactor the Acme billing module", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
	appendTranscript(t, transcriptPath, compactionLines("ev-a", "2026-05-18T12:00:40Z", "2026-05-18T12:00:50Z", "cmp-retried"))
	runTurn(cfg, logger, transcriptPath, "now add tests", "2026-05-18T12:01:00Z", "2026-05-18T12:01:30Z")
	runTurn(cfg, logger, transcriptPath, "ship it", "2026-05-18T12:02:00Z", "2026-05-18T12:02:30Z")
	gens, _ := rec.take()
	assertNoParentCycle(t, gens)
	_, compactions := splitByKind(gens)
	require.Len(t, compactions, 1, "sent once, at the retry")
	parents := parentsByID(gens)
	assert.Equal(t, []string{compactionID("cmp-retried")}, parents[turnGenID(2)])
	assert.Empty(t, parents[turnGenID(3)])
}

// A compaction the SDK rejects as invalid can never be sent. It must not
// hold the scan back, or every later Stop rereads the same piece and never
// reaches the compactions after it.
func TestRejectedCompactionDoesNotStallTheScan(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	failCompactionEnqueue(t, "cmp-rejected", fmt.Errorf("%w: model is required", agento11y.ErrValidationFailed), -1)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendTranscript(t, transcriptPath, compactionLines("ev-a", "2026-05-18T12:00:02Z", "2026-05-18T12:00:03Z", "cmp-rejected"))
	appendFiller(t, transcriptPath)
	appendTranscript(t, transcriptPath, compactionLines("ev-b", "2026-05-18T12:00:04Z", "2026-05-18T12:00:05Z", "cmp-behind"))
	for i := range 3 {
		runTurn(cfg, logger, transcriptPath, "keep going", fmt.Sprintf("2026-05-18T12:0%d:01Z", i+1), fmt.Sprintf("2026-05-18T12:0%d:30Z", i+1))
	}
	gens, _ := rec.take()
	assertNoParentCycle(t, gens)
	_, compactions := splitByKind(gens)
	require.Len(t, compactions, 1, "the compaction behind the rejected one is reached")
	assert.Equal(t, compactionID("cmp-behind"), compactions[0].ID)
}

// A session whose transcript was never read still ends with turns. A resume
// goes on numbering them, so no turn id of the earlier life is reused.
func TestResumeWithoutTranscriptKeepsTurnNumbering(t *testing.T) {
	rec, _, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	runTurn(cfg, logger, "", "refactor the Acme billing module", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
	endSession(cfg, logger, "2026-05-18T12:01:00Z")
	startSession(cfg, logger, "resume", "2026-05-18T12:10:00Z")
	runTurn(cfg, logger, "", "keep going", "2026-05-18T12:10:01Z", "2026-05-18T12:10:30Z")
	gens, _ := rec.take()
	require.Len(t, gens, 2)
	assert.NotEqual(t, gens[0].ID, gens[1].ID)
	assert.Equal(t, turnGenID(2), gens[1].ID)
}

// Copilot gives the sessionEnd hook 10 seconds (launch.go, hooks.json). A
// backend that does not answer must not keep the compaction export past
// that, or the hook is killed before it saves anything.
func TestSessionEndCompactionExportStaysWithinHookTimeout(t *testing.T) {
	_, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendTranscript(t, transcriptPath, compactionTurn1[:3])
	runTurn(cfg, logger, transcriptPath, "refactor the Acme billing module", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
	appendTranscript(t, transcriptPath, compactionLines("ev-a", "2026-05-18T12:00:40Z", "2026-05-18T12:00:50Z", "cmp-slow-backend"))

	release := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		hanging.Close()
	})
	t.Setenv("SIGIL_ENDPOINT", hanging.URL)

	began := time.Now()
	endSession(cfg, logger, "2026-05-18T12:01:00Z")
	assert.Less(t, time.Since(began), 9*time.Second, "sessionEnd ends inside the hook timeout")
	carried := fragment.LoadSessionTolerant("sess", logger)
	require.NotNil(t, carried)
	assert.NotContains(t, carried.ExportedCompactions, "compaction:cmp-slow-backend", "an unconfirmed export is not counted as done")
}

// A fresh session can run /compact and exit without a prompt, so no Stop
// ever scanned the transcript. sessionEnd reads it from the start then,
// skipping what predates the session, and the resumed first turn follows the
// compaction.
func TestSessionEndExportsCompactionBeforeTheFirstTurn(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	appendTranscript(t, transcriptPath, compactionLines("ev-old", "2026-05-18T11:00:00Z", "2026-05-18T11:00:10Z", "cmp-before-session"))
	SessionStart(Payload{HookEventNameJSON: "SessionStart", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:00Z"`), SourceValue: "new", TranscriptPathJSON: transcriptPath}, cfg, logger)
	appendTranscript(t, transcriptPath, compactionLines("ev-a", "2026-05-18T12:00:05Z", "2026-05-18T12:00:15Z", "cmp-no-prompt"))
	endSession(cfg, logger, "2026-05-18T12:01:00Z")
	gens, _ := rec.take()
	_, compactions := splitByKind(gens)
	require.Len(t, compactions, 1, "only the compaction of this session goes out")
	assert.Equal(t, compactionID("cmp-no-prompt"), compactions[0].ID)
	assert.Empty(t, compactions[0].ParentGenerationIDs)

	startSession(cfg, logger, "resume", "2026-05-18T12:10:00Z")
	runTurn(cfg, logger, transcriptPath, "summarise the Nordwind invoices", "2026-05-18T12:10:01Z", "2026-05-18T12:10:30Z")
	later, _ := rec.take()
	all := append(gens, later...)
	assertNoParentCycle(t, all)
	turns, again := splitByKind(later)
	assert.Empty(t, again, "it is not sent twice")
	require.Len(t, turns, 1)
	assert.Equal(t, []string{compactionID("cmp-no-prompt")}, turns[0].ParentGenerationIDs)
}

// A background compaction can outlast the turn that started it. Its parent
// is the turn running at its recorded compaction_start, not at the start
// inferred from the summarizing call's duration, which falls in a later turn.
func TestBackgroundCompactionParentUsesRecordedStart(t *testing.T) {
	rec, transcriptPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendTranscript(t, transcriptPath, []string{
		`{"type":"session.compaction_start","id":"ev-a-s","timestamp":"2026-05-18T12:00:10Z","data":{"trigger":"threshold"}}`,
	})
	runTurn(cfg, logger, transcriptPath, "refactor the Acme billing module", "2026-05-18T12:00:01Z", "2026-05-18T12:00:15Z")
	runTurn(cfg, logger, transcriptPath, "now add tests", "2026-05-18T12:00:20Z", "2026-05-18T12:00:40Z")
	appendTranscript(t, transcriptPath, []string{
		`{"type":"session.compaction_complete","id":"ev-a-c","timestamp":"2026-05-18T12:01:10Z","data":{"success":true,"trigger":"threshold","requestId":"cmp-background","compactionTokensUsed":{"model":"claude-sonnet-4.6","inputTokens":1000,"outputTokens":100,"duration":45000}}}`,
	})
	runTurn(cfg, logger, transcriptPath, "ship it", "2026-05-18T12:02:00Z", "2026-05-18T12:02:30Z")
	gens, _ := rec.take()
	assertNoParentCycle(t, gens)
	parents := parentsByID(gens)
	assert.Equal(t, []string{turnGenID(1)}, parents[compactionID("cmp-background")])
	assert.Empty(t, parents[turnGenID(2)])
	assert.Equal(t, []string{compactionID("cmp-background")}, parents[turnGenID(3)])
}

func TestCompactionClockRollbackCannotCreateParentCycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	appendTranscript(t, path, compactionLines("Acme", "2026-05-18T12:00:30Z", "2026-05-18T12:00:10Z", "Birke"))
	session := &fragment.Session{SessionID: "sess", StartedAt: "2026-05-18T12:00:00Z"}
	turn := fragment.TurnMark{GenerationID: turnGenID(1), StartedAt: "2026-05-18T12:00:20Z"}
	plan := planCompactions(path, session.SessionID, session, &turn, agento11y.ContentCaptureModeMetadataOnly, stopScanPieces, log.Default())
	require.Len(t, plan.items, 1)
	assert.Equal(t, compactionID("Birke"), plan.turnParentID)
	assert.Empty(t, plan.items[0].parentID, "the compaction cannot also follow the turn")
	gen := mapper.MapCompaction(mapper.CompactionInputs{Compaction: plan.items[0].compaction, Session: session}).Generation
	assert.Equal(t, gen.CompletedAt, gen.StartedAt)
	assert.Equal(t, true, gen.Metadata["copilot.compaction.start_time_approximate"])
}

func TestSessionEndUsesLatestTranscriptPath(t *testing.T) {
	for _, changedAt := range []string{"sessionStart", "sessionEnd"} {
		t.Run(changedAt, func(t *testing.T) {
			rec, oldPath, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
			logger := log.New(io.Discard, "", 0)
			appendTranscript(t, oldPath, compactionTurn1[:3])
			startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
			runTurn(cfg, logger, oldPath, "", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
			endSession(cfg, logger, "2026-05-18T12:01:00Z")

			path := filepath.Join(t.TempDir(), "events.jsonl")
			start := Payload{SessionIDJSON: "sess", SourceValue: "resume", TranscriptPathJSON: oldPath, Timestamp: []byte(`"2026-05-18T12:02:00Z"`)}
			end := Payload{SessionIDJSON: "sess"}
			if changedAt == "sessionStart" {
				start.TranscriptPathJSON = path
			} else {
				end.TranscriptPathJSON = path
			}
			SessionStart(start, cfg, logger)
			appendTranscript(t, path, compactionLines("Acme", "2026-05-18T12:02:10Z", "2026-05-18T12:02:30Z", "Birke"))
			SessionEnd(end, cfg, logger)
			gens, _ := rec.take()
			_, compactions := splitByKind(gens)
			require.Len(t, compactions, 1)
			assert.Equal(t, compactionID("Birke"), compactions[0].ID)
		})
	}
}

func TestStopReusesTranscriptOnResume(t *testing.T) {
	rec, path, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendTranscript(t, path, compactionTurn1)
	runTurn(cfg, logger, path, "", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
	endSession(cfg, logger, "2026-05-18T12:01:00Z")
	startSession(cfg, logger, "resume", "2026-05-18T12:02:00Z")
	appendTranscript(t, path, compactionTurn2[:1])
	runTurn(cfg, logger, "", "", "2026-05-18T12:03:00Z", "2026-05-18T12:03:30Z")
	gens, _ := rec.take()
	require.Len(t, gens, 3)
	assert.Equal(t, []string{compactionID("cmp-req-1")}, parentsByID(gens)[turnGenID(2)])
}

func TestSessionEndScansWhileStopIsPending(t *testing.T) {
	rec, path, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	appendTranscript(t, path, compactionTurn1)
	runTurn(cfg, logger, path, "", "2026-05-18T12:00:01Z", "2026-05-18T12:00:30Z")
	_, _ = rec.take()

	appendTranscript(t, path, compactionTurn2)
	UserPromptSubmit(Payload{SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:02:00Z"`)}, cfg, logger)
	endSession(cfg, logger, "2026-05-18T12:02:45Z")
	gens, body := rec.take()
	turns, compactions := splitByKind(gens)
	require.Len(t, compactions, 2)
	assert.Empty(t, turns)
	assert.NotContains(t, body, "Nordwind summary")
	parents := parentsByID(gens)
	assert.Equal(t, []string{turnGenID(1)}, parents[compactionID("cmp-req-1")])
	assert.Equal(t, []string{turnGenID(2)}, parents[compactionID("cmp-req-2")])

	Stop(Payload{SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:02:46Z"`)}, cfg, logger)
	later, _ := rec.take()
	require.Len(t, later, 1)
	assert.Equal(t, turnGenID(2), later[0].ID)
	assert.Equal(t, []string{compactionID("cmp-req-1")}, later[0].ParentGenerationIDs)
	assertNoParentCycle(t, append(gens, later...))
}

func TestTranscriptReplayAfterManyCompactions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	session := &fragment.Session{SessionID: "sess", StartedAt: "2026-05-18T12:00:00Z"}
	var lines []string
	for i := range 257 {
		id := fmt.Sprintf("Birke-%d", i)
		at := time.Date(2026, 5, 18, 12, i, 1, 0, time.UTC)
		lines = append(lines, compactionLines(id, at.Format(time.RFC3339), at.Add(time.Second).Format(time.RFC3339), id)...)
	}
	appendTranscript(t, path, lines)
	first := planCompactions(path, session.SessionID, session, nil, agento11y.ContentCaptureModeMetadataOnly, stopScanPieces, log.Default())
	require.Len(t, first.items, 257)
	recordExport(session, first.items, first.scan)
	resumed := carriedSession(session, nil, nil)
	other := filepath.Join(t.TempDir(), "events.jsonl")
	appendTranscript(t, other, lines)
	replay := planCompactions(other, session.SessionID, resumed, nil, agento11y.ContentCaptureModeFull, stopScanPieces, log.Default())
	assert.Empty(t, replay.items, "a new path or capture mode must not re-export old generations")
}

func TestResumeDropsInterruptedTurnContent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	full := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}
	SessionStart(Payload{SessionIDJSON: "sess", InitialPromptJSON: "Nordwind invoices", Timestamp: []byte(`"2026-05-18T12:00:00Z"`)}, full, logger)
	UserPromptSubmit(Payload{SessionIDJSON: "sess", Prompt: "Acme", Timestamp: []byte(`"2026-05-18T12:00:01Z"`)}, full, logger)
	endSession(full, logger, "2026-05-18T12:01:00Z")

	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	startSession(cfg, logger, "resume", "2026-05-18T12:02:00Z")
	s := fragment.LoadSessionTolerant("sess", logger)
	require.NotNil(t, s)
	assert.Empty(t, s.ActiveTurnID)
	assert.Empty(t, s.InitialPrompt)
	UserPromptSubmit(Payload{SessionIDJSON: "sess", Prompt: "Birke"}, cfg, logger)
	f := fragment.LoadTolerant("sess", "turn-000002", logger)
	require.NotNil(t, f)
	assert.Empty(t, f.InitialPrompt)
	assert.Empty(t, f.Prompt)
}

func TestBacklogKeepsNextTurnParentAndExportsTailAtSessionEnd(t *testing.T) {
	rec, path, cfg := setupCompactionExport(t, agento11y.ContentCaptureModeMetadataOnly)
	logger := log.New(io.Discard, "", 0)
	startSession(cfg, logger, "new", "2026-05-18T12:00:00Z")
	for range 5 {
		appendFiller(t, path)
	}
	appendTranscript(t, path, compactionLines("Acme", "2026-05-18T12:00:03Z", "2026-05-18T12:00:10Z", "Birke"))
	runTurn(cfg, logger, path, "", "2026-05-18T12:00:20Z", "2026-05-18T12:00:30Z")
	before, _ := rec.take()
	require.Len(t, before, 1, "Stop still only exports one piece")
	assert.Equal(t, []string{compactionID("Birke")}, before[0].ParentGenerationIDs)
	endSession(cfg, logger, "2026-05-18T12:01:00Z")
	after, _ := rec.take()
	require.Len(t, after, 1)
	assert.Equal(t, compactionID("Birke"), after[0].ID)
	assert.Empty(t, after[0].ParentGenerationIDs)
}

func TestOpenCompactionKeepsParentPastTurnHistoryLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	session := &fragment.Session{SessionID: "sess", StartedAt: "2026-05-18T12:00:00Z"}
	lines := compactionLines("Acme", "2026-05-18T12:00:01Z", "2026-05-18T12:01:00Z", "Birke")
	appendTranscript(t, path, lines[:1])
	for i := 1; i <= fragment.MaxTurnMarks+2; i++ {
		turn := fragment.TurnMark{GenerationID: turnGenID(i), StartedAt: fmt.Sprintf("2026-05-18T12:00:%02dZ", i)}
		plan := planCompactions(path, session.SessionID, session, &turn, agento11y.ContentCaptureModeMetadataOnly, stopScanPieces, log.Default())
		rememberFinishedTurn(session, turn, nil)
		recordExport(session, plan.items, plan.scan)
	}
	appendTranscript(t, path, lines[1:])
	plan := planCompactions(path, session.SessionID, session, nil, agento11y.ContentCaptureModeMetadataOnly, sessionEndScanPieces, log.Default())
	require.Len(t, plan.items, 1)
	assert.Equal(t, turnGenID(1), plan.items[0].parentID)
}

func TestStopPathIsOnlyCarriedForCompactions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	appendTranscript(t, path, []string{
		`{"type":"user.message","data":{"content":"Acme"}}`,
		`{"type":"assistant.message","data":{"content":"Nordwind"}}`,
	})
	session := &fragment.Session{SessionID: "sess", StartedAt: "2026-05-18T12:00:00Z"}
	first := fragment.TurnMark{GenerationID: turnGenID(1), StartedAt: "2026-05-18T12:00:01Z"}
	plan := planCompactions(path, "sess", session, &first, agento11y.ContentCaptureModeFull, stopScanPieces, log.Default())
	rememberFinishedTurn(session, first, &fragment.Fragment{TranscriptPath: path})
	recordExport(session, plan.items, plan.scan)

	next := &fragment.Fragment{SessionID: "sess", TurnID: "turn-000002", Prompt: "Acme"}
	applySessionDefaults(next, session)
	enrichFromTranscript(next, log.Default())
	got := mapper.Map(mapper.Inputs{Fragment: next, Session: session, ContentCapture: agento11y.ContentCaptureModeFull})
	assert.Empty(t, got.Generation.Output)
	assert.Equal(t, false, got.Generation.Metadata["copilot.transcript_path_present"])
	assert.NotContains(t, got.Generation.Metadata, "copilot.session_transcript_path_present")

	appendTranscript(t, path, compactionLines("Birke", "2026-05-18T12:00:02Z", "2026-05-18T12:00:03Z", "Lumen"))
	late := planCompactions("", "sess", session, nil, agento11y.ContentCaptureModeFull, sessionEndScanPieces, log.Default())
	require.Len(t, late.items, 1)
	assert.Equal(t, first.GenerationID, late.items[0].parentID)
}

func TestInterruptedSessionDoesNotParentCompactionToDiscardedTurn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("AGENTO11Y_ENDPOINT", "https://acme.invalid")
	t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "Birke")
	t.Setenv("AGENTO11Y_AUTH_TOKEN", "Lumen")
	var sent []agento11y.Generation
	orig := recordCompaction
	recordCompaction = func(_ context.Context, _ *agento11y.Client, _ agento11y.GenerationStart, gen agento11y.Generation, _ error, _ func(context.Context)) error {
		sent = append(sent, gen)
		return nil
	}
	t.Cleanup(func() { recordCompaction = orig })

	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	path := filepath.Join(t.TempDir(), "events.jsonl")
	SessionStart(Payload{SessionIDJSON: "sess", TranscriptPathJSON: path, Timestamp: []byte(`"2026-05-18T12:00:00Z"`)}, cfg, logger)
	UserPromptSubmit(Payload{SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`)}, cfg, logger)
	appendTranscript(t, path, compactionLines("Acme", "2026-05-18T12:00:02Z", "2026-05-18T12:00:03Z", "Birke"))
	SessionEnd(Payload{SessionIDJSON: "sess", ReasonValue: "abort"}, cfg, logger)
	startSession(cfg, logger, "resume", "2026-05-18T12:01:00Z")

	require.Len(t, sent, 1)
	assert.Equal(t, compactionID("Birke"), sent[0].ID)
	assert.Empty(t, sent[0].ParentGenerationIDs)
}
