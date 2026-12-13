package hook

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
)

type exportedGeneration struct {
	ID       string            `json:"id"`
	Tags     map[string]string `json:"tags"`
	Metadata map[string]any    `json:"metadata"`
	Usage    map[string]any    `json:"usage"`
	Parents  []string          `json:"parent_generation_ids"`
	Raw      json.RawMessage   `json:"-"`
}

// generationSink collects every generation the hooks export, one slice per
// Stop.
type generationSink struct {
	mu   sync.Mutex
	gens []exportedGeneration
}

func (s *generationSink) take() []exportedGeneration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.gens
	s.gens = nil
	return out
}

func newGenerationSink(t *testing.T) *generationSink {
	t.Helper()
	sink, handler := setupGenerationSink(t)
	server := newTestServer(t, handler)
	t.Cleanup(server.Close)
	t.Setenv("AGENTO11Y_ENDPOINT", server.URL)
	return sink
}

// Run the Stop continuation tests through the SDK without a listening socket.
type generationTransport struct{ http.Handler }

func (tr generationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	w := httptest.NewRecorder()
	tr.ServeHTTP(w, r)
	return w.Result(), nil
}

func newContinuationSink(t *testing.T) *generationSink {
	t.Helper()
	sink, handler := setupGenerationSink(t)
	previous := http.DefaultTransport
	http.DefaultTransport = generationTransport{handler}
	t.Cleanup(func() { http.DefaultTransport = previous })
	t.Setenv("AGENTO11Y_ENDPOINT", "https://acme.invalid")
	return sink
}

func setupGenerationSink(t *testing.T) (*generationSink, http.Handler) {
	t.Helper()
	// Both spellings of every branded variable, and the standard OTel
	// endpoint, are pinned first, so nothing from the shell reaches a real
	// service.
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sink := &generationSink{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		var req struct {
			Generations []json.RawMessage `json:"generations"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("decode export body: %v", err)
		}
		sink.mu.Lock()
		for _, raw := range req.Generations {
			var g exportedGeneration
			if err := json.Unmarshal(raw, &g); err != nil {
				t.Errorf("decode generation: %v", err)
			}
			g.Raw = raw
			sink.gens = append(sink.gens, g)
		}
		sink.mu.Unlock()
		writeAcceptedGenerationResponse(t, w, body)
	})
	t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "tenant")
	t.Setenv("AGENTO11Y_AUTH_TOKEN", "token")
	return sink, handler
}

func byKind(t *testing.T, gens []exportedGeneration) (turns, compactions []exportedGeneration) {
	t.Helper()
	for _, g := range gens {
		if g.Tags[mapper.CallKindTag] == mapper.CallKindCompaction {
			compactions = append(compactions, g)
		} else {
			turns = append(turns, g)
		}
	}
	return turns, compactions
}

func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(strings.Join(lines, "\n") + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// An automatic compaction between model calls of a turn is exported at that
// turn's Stop, beside the turn, with the turn as its parent. The summary
// becomes the compaction's output and never the turn's prompt.
func TestStopExportsInlineCompaction(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}
	transcript := writeHookTranscript(t,
		`{"type":"session_meta","payload":{"id":"acme"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-1","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"exec","call_id":"c1"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":229000,"output_tokens":1000,"total_tokens":230000},"last_token_usage":{"input_tokens":229000,"output_tokens":1000,"total_tokens":230000}}}}`,
		`{"timestamp":"2026-11-02T09:10:00.000Z","type":"token_usage_record","payload":{"response_id":"resp_auto","turn_id":"turn-1","usage":{"input_tokens":230000,"cached_input_tokens":200000,"output_tokens":3000,"reasoning_output_tokens":100,"total_tokens":233000}}}`,
		`{"timestamp":"2026-11-02T09:10:00.020Z","type":"compacted","payload":{"message":"Nordwind summary","replacement_history":[],"compaction_response_id":"resp_auto","window_number":1,"latest_token_usage_record":{"response_id":"resp_auto","turn_id":"turn-1","usage":{"input_tokens":230000,"cached_input_tokens":200000,"output_tokens":3000,"reasoning_output_tokens":100,"total_tokens":233000}}}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-1","model":"gpt-5.5"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":229000,"output_tokens":1000,"total_tokens":230000},"last_token_usage":{"total_tokens":20000}}}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":250000,"output_tokens":1500,"total_tokens":251500},"last_token_usage":{"input_tokens":21000,"output_tokens":500,"total_tokens":21500}}}}`,
	)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "acme", TurnID: "turn-1", TranscriptPath: transcript, Model: "gpt-5.5", Prompt: "Ship the Acme release"}, cfg, logger)
	PostCompact(Payload{HookEventName: "PostCompact", SessionID: "acme", TurnID: "turn-1", TranscriptPath: transcript, Model: "gpt-5.5", Trigger: "auto"}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "acme", TurnID: "turn-1", TranscriptPath: transcript, Timestamp: "2026-11-02T09:11:00Z"}, cfg, logger)

	turns, compactions := byKind(t, sink.take())
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1)
	turn, c := turns[0], compactions[0]

	assert.Equal(t, mapper.GenerationID("acme", "turn-1"), turn.ID)
	assert.Empty(t, turn.Parents, "a mid-turn compaction does not become the turn's parent")
	assert.NotContains(t, string(turn.Raw), "Nordwind summary")
	assert.Contains(t, string(turn.Raw), "Ship the Acme release")

	assert.Equal(t, []string{turn.ID}, c.Parents)
	assert.Equal(t, "auto", c.Metadata["codex.compaction.reason"])
	assert.Equal(t, "hook", c.Metadata["codex.compaction.reason_source"])
	assert.Equal(t, "hook", c.Metadata["codex.compaction.model_source"])
	assert.EqualValues(t, 230000, jsonInt64(t, c.Metadata["codex.compaction.tokens_before"]))
	assert.EqualValues(t, 20000, jsonInt64(t, c.Metadata["codex.compaction.tokens_after"]))
	assert.EqualValues(t, 1, jsonInt64(t, c.Metadata["codex.compaction.window_number"]))
	assert.EqualValues(t, 233000, jsonInt64(t, c.Usage["total_tokens"]))
	assert.EqualValues(t, 200000, jsonInt64(t, c.Usage["cache_read_input_tokens"]))
	assert.Contains(t, string(c.Raw), "Nordwind summary")

	sess := fragment.LoadSessionTolerant("acme", logger)
	require.NotNil(t, sess)
	assert.Equal(t, []string{"compaction:resp_auto"}, sess.ExportedCompactions)
	assert.NotContains(t, sess.Compactions, "turn-1", "the hook entry is dropped once exported")
}

// A manual /compact runs as a turn of its own and gets no Stop, so the next
// turn's Stop exports it. That turn's parent is the compaction, the
// compaction's parent is the turn before, and a later Stop does not send it
// again.
func TestStopExportsManualCompactionOnce(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t,
		`{"type":"session_meta","payload":{"id":"acme"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-1","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":"done"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":49000,"output_tokens":1000,"total_tokens":50000},"last_token_usage":{"input_tokens":49000,"output_tokens":1000,"total_tokens":50000}}}}`,
	)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "acme", TurnID: "turn-1", TranscriptPath: transcript, Model: "gpt-5.5"}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "acme", TurnID: "turn-1", TranscriptPath: transcript}, cfg, logger)
	turns, compactions := byKind(t, sink.take())
	require.Len(t, turns, 1)
	require.Empty(t, compactions)

	appendLines(t, transcript,
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"type":"token_usage_record","payload":{"response_id":"resp_manual","turn_id":"turn-2","usage":{"input_tokens":50000,"output_tokens":800,"total_tokens":50800}}}`,
		`{"timestamp":"2026-11-02T10:00:00Z","type":"compacted","payload":{"message":"Nordwind summary","replacement_history":[],"compaction_response_id":"resp_manual","latest_token_usage_record":{"response_id":"resp_manual","turn_id":"turn-2","usage":{"input_tokens":50000,"output_tokens":800,"total_tokens":50800}}}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-2","model":"gpt-5.5"}}`,
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-2"}}`,
	)
	PostCompact(Payload{HookEventName: "PostCompact", SessionID: "acme", TurnID: "turn-2", TranscriptPath: transcript, Model: "gpt-5.5", Trigger: "manual"}, cfg, logger)
	appendLines(t, transcript,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-3"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-3","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	)
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "acme", TurnID: "turn-3", TranscriptPath: transcript, Model: "gpt-5.5"}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "acme", TurnID: "turn-3", TranscriptPath: transcript}, cfg, logger)

	turns, compactions = byKind(t, sink.take())
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1)
	c := compactions[0]
	assert.Equal(t, "manual", c.Metadata["codex.compaction.reason"])
	assert.Equal(t, []string{mapper.GenerationID("acme", "turn-1")}, c.Parents)
	assert.Equal(t, []string{c.ID}, turns[0].Parents, "the first turn after the compaction continues from it")
	assert.EqualValues(t, 50800, jsonInt64(t, c.Usage["total_tokens"]))
	assert.NotContains(t, string(c.Raw), "Nordwind summary", "metadata_only drops the summary")

	appendLines(t, transcript,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-4"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-4","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	)
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "acme", TurnID: "turn-4", TranscriptPath: transcript, Model: "gpt-5.5"}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "acme", TurnID: "turn-4", TranscriptPath: transcript}, cfg, logger)
	turns, compactions = byKind(t, sink.take())
	require.Len(t, turns, 1)
	assert.Empty(t, compactions, "an exported compaction is not sent again")
	assert.Empty(t, turns[0].Parents)
}

// A resumed session whose state was cleaned up still has its old compactions
// in the rollout. They predate the new session state and are not sent.
func TestStopSkipsCompactionsBeforeSessionState(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"turn-1"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"timestamp":"2026-10-01T08:00:00Z","type":"compacted","payload":{"message":"","compaction_response_id":"resp_old"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-9"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "resume", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "acme", TurnID: "turn-9", TranscriptPath: transcript, Model: "gpt-5.5"}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "acme", TurnID: "turn-9", TranscriptPath: transcript}, cfg, logger)
	turns, compactions := byKind(t, sink.take())
	require.Len(t, turns, 1)
	assert.Empty(t, compactions)
}

// Codex starts a new session for /clear with SessionStart source clear. The
// new session's first turn says so; later turns do not, and nothing links
// back to the cleared session.
func TestClearMarksFirstTurnOfNewSession(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "nordwind", Source: "clear", Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)

	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "nordwind", TurnID: "turn-1", Model: "gpt-5.5"}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "nordwind", TurnID: "turn-1"}, cfg, logger)
	first := sink.take()
	require.Len(t, first, 1)
	assert.Equal(t, "clear", first[0].Metadata[mapper.MetaSessionStartSource])
	assert.Empty(t, first[0].Parents)
	assert.NotContains(t, first[0].Metadata, "codex.previous_session_id")

	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "nordwind", TurnID: "turn-2", Model: "gpt-5.5"}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "nordwind", TurnID: "turn-2"}, cfg, logger)
	second := sink.take()
	require.Len(t, second, 1)
	assert.NotContains(t, second[0].Metadata, mapper.MetaSessionStartSource)
}

// A plain new session (startup, which /new also uses) carries no start source.
func TestStartupDoesNotMarkFirstTurn(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "lumen", Source: "startup"}, cfg, logger)
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "lumen", TurnID: "turn-1", Model: "gpt-5.5"}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "lumen", TurnID: "turn-1"}, cfg, logger)
	gens := sink.take()
	require.Len(t, gens, 1)
	assert.NotContains(t, gens[0].Metadata, mapper.MetaSessionStartSource)
}

func compactionLines(responseID, turnID, ts string) []string {
	return []string{
		`{"type":"token_usage_record","payload":{"response_id":"` + responseID + `","turn_id":"` + turnID + `","usage":{"input_tokens":1000,"output_tokens":100,"total_tokens":1100}}}`,
		`{"timestamp":"` + ts + `","type":"compacted","payload":{"message":"","compaction_response_id":"` + responseID + `","latest_token_usage_record":{"response_id":"` + responseID + `","turn_id":"` + turnID + `","usage":{"input_tokens":1000,"output_tokens":100,"total_tokens":1100}}}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	}
}

func turnLines(turnID string) []string {
	return []string{
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"` + turnID + `"}}`,
		`{"type":"turn_context","payload":{"turn_id":"` + turnID + `","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	}
}

func runTurn(t *testing.T, sessionID, turnID, transcript string, cfg config.Config, logger *log.Logger) {
	t.Helper()
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: sessionID, TurnID: turnID, TranscriptPath: transcript, Model: "gpt-5.5"}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: sessionID, TurnID: turnID, TranscriptPath: transcript}, cfg, logger)
}

func compactionIDs(t *testing.T, gens []exportedGeneration) []string {
	t.Helper()
	_, compactions := byKind(t, gens)
	ids := make([]string, 0, len(compactions))
	for _, c := range compactions {
		ids = append(ids, c.ID)
	}
	return ids
}

func scanOffset(t *testing.T, sessionID string, logger *log.Logger) int64 {
	t.Helper()
	sess := fragment.LoadSessionTolerant(sessionID, logger)
	require.NotNil(t, sess)
	require.NotNil(t, sess.CompactionScan)
	return sess.CompactionScan.Offset
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Size()
}

// Long sessions are the ones that compact, and their rollouts pass the live
// 32 MiB scan budget. Each Stop reads only the lines since the last Stop, so a
// compaction written past the budget is still exported.
func TestStopExportsCompactionPastTheLiveScanBudget(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	fill := fillerLines
	transcript := writeHookTranscript(t, append([]string{`{"type":"session_meta","payload":{"id":"acme"}}`}, append(turnLines("turn-1"), fill(40)...)...)...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	require.Len(t, sink.take(), 1)
	require.Equal(t, fileSize(t, transcript), scanOffset(t, "acme", logger))

	appendLines(t, transcript, append(append(turnLines("turn-2"), fill(30)...), compactionLines("resp_late", "turn-2", "2026-11-02T10:00:00Z")...)...)
	require.Greater(t, fileSize(t, transcript), int64(32*1024*1024), "the rollout must pass the live budget")
	runTurn(t, "acme", "turn-2", transcript, cfg, logger)

	turns, compactions := byKind(t, sink.take())
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1)
	assert.Equal(t, []string{mapper.GenerationID("acme", "turn-2")}, compactions[0].Parents)
	assert.Equal(t, fileSize(t, transcript), scanOffset(t, "acme", logger))
}

// fillerLines returns n rollout lines of 512 KiB each, under the live line cap
// but quick to pass the live byte budget.
func fillerLines(n int) []string {
	filler := `{"type":"response_item","payload":{"type":"message","role":"user","content":"` + strings.Repeat("x", 512*1024) + `"}}`
	lines := make([]string, n)
	for i := range lines {
		lines[i] = filler
	}
	return lines
}

// A resumed session whose state is gone rescans its rollout from the start,
// and a long one is past the live byte budget. A /compact right after the
// resume sits at the end of it. The next turn's Stop must still find it: that
// turn is the compaction's next turn, and a later Stop cannot give an already
// exported turn its parent edge.
func TestStopLinksTurnToCompactionPastTheBudgetOnAFreshScan(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	lines := append([]string{`{"type":"session_meta","payload":{"id":"acme"}}`}, turnLines("turn-1")...)
	transcript := writeHookTranscript(t, append(lines, fillerLines(70)...)...)
	require.Greater(t, fileSize(t, transcript), int64(32*1024*1024), "the rollout must pass the live budget")

	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "resume", TranscriptPath: transcript, Timestamp: "2026-11-04T08:00:00Z"}, cfg, logger)
	appendLines(t, transcript,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"type":"token_usage_record","payload":{"response_id":"resp_resume","turn_id":"turn-2","usage":{"input_tokens":90000,"output_tokens":900,"total_tokens":90900}}}`,
		`{"timestamp":"2026-11-04T08:05:00Z","type":"compacted","payload":{"message":"","compaction_response_id":"resp_resume","latest_token_usage_record":{"response_id":"resp_resume","turn_id":"turn-2","usage":{"input_tokens":90000,"output_tokens":900,"total_tokens":90900}}}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-2","model":"gpt-5.5"}}`,
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-2"}}`,
	)
	appendLines(t, transcript, turnLines("turn-3")...)
	runTurn(t, "acme", "turn-3", transcript, cfg, logger)
	turns3, compactions3 := byKind(t, sink.take())

	appendLines(t, transcript, turnLines("turn-4")...)
	runTurn(t, "acme", "turn-4", transcript, cfg, logger)
	turns4, compactions4 := byKind(t, sink.take())

	require.Len(t, turns3, 1)
	require.Len(t, turns4, 1)
	compactions := append(compactions3, compactions4...)
	require.Len(t, compactions, 1, "the compaction is exported once")
	c := compactions[0]
	assert.Equal(t, []string{mapper.GenerationID("acme", "turn-1")}, c.Parents)
	assert.Equal(t, []string{c.ID}, turns3[0].Parents, "the first turn after the compaction continues from it")
	assert.Len(t, compactions3, 1, "the Stop of the compaction's next turn exports it")
	assert.Empty(t, turns4[0].Parents)
	assert.Equal(t, fileSize(t, transcript), scanOffset(t, "acme", logger))
}

// One Stop reads at most compactionScanMaxBytes of the rollout. A scan past
// the cap stops there and saves its position; the turn is still exported, and
// each later Stop carries on from the saved position rather than starting
// over, until the compaction is found and exported once.
func TestStopBoundsTheCompactionScanAndSavesItsPosition(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	saved := compactionScanMaxBytes
	compactionScanMaxBytes = 1024 * 1024
	t.Cleanup(func() { compactionScanMaxBytes = saved })

	lines := append([]string{`{"type":"session_meta","payload":{"id":"acme"}}`}, turnLines("turn-1")...)
	lines = append(lines, fillerLines(4)...)
	lines = append(lines, compactionLines("resp_capped", "turn-1", "2026-11-02T09:10:00Z")...)
	transcript := writeHookTranscript(t, lines...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)

	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	turns, compactions := byKind(t, sink.take())
	require.Len(t, turns, 1, "the turn is exported even though the scan stopped at the cap")
	assert.Empty(t, compactions)
	first := scanOffset(t, "acme", logger)
	assert.GreaterOrEqual(t, first, compactionScanMaxBytes)
	assert.Less(t, first, fileSize(t, transcript), "the scan stops at the cap")

	appendLines(t, transcript, turnLines("turn-2")...)
	runTurn(t, "acme", "turn-2", transcript, cfg, logger)
	turns, compactions = byKind(t, sink.take())
	require.Len(t, turns, 1)
	assert.Empty(t, compactions)
	second := scanOffset(t, "acme", logger)
	assert.GreaterOrEqual(t, second-first, compactionScanMaxBytes, "the next Stop carries on from the saved position")
	assert.Less(t, second, fileSize(t, transcript))

	appendLines(t, transcript, turnLines("turn-3")...)
	runTurn(t, "acme", "turn-3", transcript, cfg, logger)
	turns, compactions = byKind(t, sink.take())
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1, "the compaction is exported once the scan reaches it")
	assert.Equal(t, []string{mapper.GenerationID("acme", "turn-1")}, compactions[0].Parents)
	assert.Equal(t, fileSize(t, transcript), scanOffset(t, "acme", logger))

	appendLines(t, transcript, turnLines("turn-4")...)
	runTurn(t, "acme", "turn-4", transcript, cfg, logger)
	assert.Empty(t, compactionIDs(t, sink.take()), "an exported compaction is not sent again")
}

// Every Stop moves the saved offset to the end of the rollout and exports the
// compactions written since, each once.
func TestStopExportsEachCompactionOnceWithTheSavedOffset(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, append(turnLines("turn-1"), compactionLines("resp_a", "turn-1", "2026-11-02T09:10:00Z")...)...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)

	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	first := compactionIDs(t, sink.take())
	require.Len(t, first, 1)
	assert.Equal(t, fileSize(t, transcript), scanOffset(t, "acme", logger))

	appendLines(t, transcript, append(turnLines("turn-2"), compactionLines("resp_b", "turn-2", "2026-11-02T09:20:00Z")...)...)
	runTurn(t, "acme", "turn-2", transcript, cfg, logger)
	second := compactionIDs(t, sink.take())
	require.Len(t, second, 1)
	assert.NotEqual(t, first[0], second[0])
	assert.Equal(t, fileSize(t, transcript), scanOffset(t, "acme", logger))

	appendLines(t, transcript, turnLines("turn-3")...)
	runTurn(t, "acme", "turn-3", transcript, cfg, logger)
	assert.Empty(t, compactionIDs(t, sink.take()))

	sess := fragment.LoadSessionTolerant("acme", logger)
	require.NotNil(t, sess)
	assert.Empty(t, sess.ReadyCompactions)
	assert.Equal(t, []string{"compaction:resp_a", "compaction:resp_b"}, sess.ExportedCompactions)
}

// When the session state is gone, as after a day idle, the next Stop rescans
// the rollout from the start. The new state's StartedAt keeps it from sending
// the compactions of the session's first life again; new ones still go out.
func TestStopAfterLostStateDoesNotResendOldCompactions(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, append(turnLines("turn-1"), compactionLines("resp_a", "turn-1", "2026-11-02T09:10:00Z")...)...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	require.Len(t, compactionIDs(t, sink.take()), 1)

	require.NoError(t, os.Remove(fragment.SessionFilePath("acme")))
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "resume", TranscriptPath: transcript, Timestamp: "2026-11-04T08:00:00Z"}, cfg, logger)
	appendLines(t, transcript, turnLines("turn-2")...)
	runTurn(t, "acme", "turn-2", transcript, cfg, logger)
	turns, compactions := byKind(t, sink.take())
	require.Len(t, turns, 1)
	assert.Empty(t, compactions, "a compaction from before the lost state is not sent again")
	sess := fragment.LoadSessionTolerant("acme", logger)
	require.NotNil(t, sess)
	assert.Empty(t, sess.ReadyCompactions, "skipped compactions do not pile up")

	appendLines(t, transcript, append(turnLines("turn-3"), compactionLines("resp_c", "turn-3", "2026-11-04T08:30:00Z")...)...)
	runTurn(t, "acme", "turn-3", transcript, cfg, logger)
	assert.Len(t, compactionIDs(t, sink.take()), 1)
}

// The exported keys only guard a rescan from the start, so they are capped,
// keeping the newest.
func TestStopCapsExportedCompactionKeys(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, append(turnLines("turn-1"), compactionLines("resp_new", "turn-1", "2026-11-02T09:10:00Z")...)...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	require.NoError(t, fragment.UpdateSession("acme", logger, func(s *fragment.Session) bool {
		for i := range fragment.MaxExportedCompactions {
			s.ExportedCompactions = append(s.ExportedCompactions, "compaction:resp_old_"+strconv.Itoa(i))
		}
		return true
	}))
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	require.Len(t, compactionIDs(t, sink.take()), 1)

	sess := fragment.LoadSessionTolerant("acme", logger)
	require.NotNil(t, sess)
	require.Len(t, sess.ExportedCompactions, fragment.MaxExportedCompactions)
	assert.Equal(t, "compaction:resp_new", sess.ExportedCompactions[len(sess.ExportedCompactions)-1])
	assert.Equal(t, "compaction:resp_old_1", sess.ExportedCompactions[0], "the oldest key is dropped")
}

// A session state removed by the stale cleanup, or unreadable, is recreated by
// the next hook, which need not be a SessionStart: an idle thread's next
// prompt fires none. The Stop that follows rescans the rollout from the start
// and must not send the compactions of the state's first life again. Ones
// written after the new state are still sent.
func TestStopAfterStateLostWithoutSessionStartDoesNotResendCompactions(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(t *testing.T)
	}{
		{"removed", func(t *testing.T) { require.NoError(t, os.Remove(fragment.SessionFilePath("acme"))) }},
		{"corrupt", func(t *testing.T) {
			require.NoError(t, os.WriteFile(fragment.SessionFilePath("acme"), []byte("{not json"), 0o600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := newGenerationSink(t)
			logger := log.New(io.Discard, "", 0)
			cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
			transcript := writeHookTranscript(t, append(turnLines("turn-1"), compactionLines("resp_a", "turn-1", "2026-11-02T09:10:00Z")...)...)
			SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
			runTurn(t, "acme", "turn-1", transcript, cfg, logger)
			require.Len(t, compactionIDs(t, sink.take()), 1)

			tc.lose(t)
			appendLines(t, transcript, turnLines("turn-2")...)
			UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "acme", TurnID: "turn-2", TranscriptPath: transcript, Model: "gpt-5.5", Prompt: "Check the Nordwind build"}, cfg, logger)
			Stop(Payload{HookEventName: "Stop", SessionID: "acme", TurnID: "turn-2", TranscriptPath: transcript}, cfg, logger)
			turns, compactions := byKind(t, sink.take())
			require.Len(t, turns, 1)
			assert.Empty(t, compactions, "a compaction from before the lost state is not sent again")

			later := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
			appendLines(t, transcript, append(turnLines("turn-3"), compactionLines("resp_c", "turn-3", later)...)...)
			runTurn(t, "acme", "turn-3", transcript, cfg, logger)
			assert.Len(t, compactionIDs(t, sink.take()), 1, "a compaction after the new state is sent")
		})
	}
}

// When the lost state is recreated by the PostCompact hook of a /compact, the
// compaction's record is a moment older than the new state. The hook saw it
// live, so it is still sent.
func TestStopSendsCompactionWhosePostCompactRecreatedTheState(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, turnLines("turn-1")...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	require.Len(t, sink.take(), 1)

	require.NoError(t, os.Remove(fragment.SessionFilePath("acme")))
	just := time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano)
	appendLines(t, transcript,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"type":"token_usage_record","payload":{"response_id":"resp_manual","turn_id":"turn-2","usage":{"input_tokens":50000,"output_tokens":800,"total_tokens":50800}}}`,
		`{"timestamp":"`+just+`","type":"compacted","payload":{"message":"","compaction_response_id":"resp_manual","latest_token_usage_record":{"response_id":"resp_manual","turn_id":"turn-2","usage":{"input_tokens":50000,"output_tokens":800,"total_tokens":50800}}}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-2","model":"gpt-5.5"}}`,
	)
	PostCompact(Payload{HookEventName: "PostCompact", SessionID: "acme", TurnID: "turn-2", TranscriptPath: transcript, Model: "gpt-5.5", Trigger: "manual"}, cfg, logger)
	appendLines(t, transcript, turnLines("turn-3")...)
	runTurn(t, "acme", "turn-3", transcript, cfg, logger)
	turns, compactions := byKind(t, sink.take())
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1)
	assert.Equal(t, "hook", compactions[0].Metadata["codex.compaction.reason_source"])
	assert.Equal(t, []string{compactions[0].ID}, turns[0].Parents)
}

// assertLinkGraph checks the parent edges of everything a test exported: each
// parent is a generation that was exported, and following parents never comes
// back to where it started.
func assertLinkGraph(t *testing.T, gens []exportedGeneration) {
	t.Helper()
	parents := map[string][]string{}
	for _, g := range gens {
		parents[g.ID] = g.Parents
	}
	for _, g := range gens {
		for _, p := range g.Parents {
			_, ok := parents[p]
			assert.True(t, ok, "generation %s has a parent %s that was never exported", g.ID, p)
		}
	}
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var visit func(id string) bool
	visit = func(id string) bool {
		switch state[id] {
		case visiting:
			return false
		case done:
			return true
		}
		state[id] = visiting
		for _, p := range parents[id] {
			if !visit(p) {
				return false
			}
		}
		state[id] = done
		return true
	}
	for id := range parents {
		assert.True(t, visit(id), "the parent edges from %s form a cycle", id)
	}
}

func manualCompactionLines(turnID, responseID, ts string) []string {
	return []string{
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"` + turnID + `"}}`,
		`{"type":"token_usage_record","payload":{"response_id":"` + responseID + `","turn_id":"` + turnID + `","usage":{"input_tokens":50000,"output_tokens":800,"total_tokens":50800}}}`,
		`{"timestamp":"` + ts + `","type":"compacted","payload":{"message":"","compaction_response_id":"` + responseID + `","latest_token_usage_record":{"response_id":"` + responseID + `","turn_id":"` + turnID + `","usage":{"input_tokens":50000,"output_tokens":800,"total_tokens":50800}}}}`,
		`{"type":"turn_context","payload":{"turn_id":"` + turnID + `","model":"gpt-5.5"}}`,
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"` + turnID + `"}}`,
	}
}

// Two compactions with no model activity between them, such as /compact run
// twice, form a chain: the turn before, the first compaction, the second, and
// the next turn. Neither compaction is left as a dead end.
func TestStopChainsConsecutiveCompactions(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, turnLines("turn-1")...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	all := sink.take()

	appendLines(t, transcript, manualCompactionLines("turn-2", "resp_first", "2026-11-02T10:00:00Z")...)
	appendLines(t, transcript, manualCompactionLines("turn-3", "resp_second", "2026-11-02T10:01:00Z")...)
	appendLines(t, transcript, turnLines("turn-4")...)
	runTurn(t, "acme", "turn-4", transcript, cfg, logger)
	gens := sink.take()
	all = append(all, gens...)

	turns, compactions := byKind(t, gens)
	require.Len(t, turns, 1)
	require.Len(t, compactions, 2)
	first, second := compactions[0], compactions[1]
	assert.Equal(t, []string{mapper.GenerationID("acme", "turn-1")}, first.Parents)
	assert.Equal(t, []string{first.ID}, second.Parents, "the second compaction continues from the first")
	assert.Equal(t, []string{second.ID}, turns[0].Parents)
	assertLinkGraph(t, all)
}

// A /compact as the last thing before exit is settled only by the next turn.
// When the state is lost and the session resumed, that compaction predates the
// new state and is skipped, so nothing may point at it: not the next turn,
// and not a second /compact run after the resume, which falls back to the
// turn before.
func TestStopLinksOnlyToExportedCompactions(t *testing.T) {
	for _, tc := range []struct {
		name          string
		secondCompact bool
	}{
		{"next turn", false},
		{"second compaction", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := newGenerationSink(t)
			logger := log.New(io.Discard, "", 0)
			cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
			transcript := writeHookTranscript(t, turnLines("turn-1")...)
			SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
			runTurn(t, "acme", "turn-1", transcript, cfg, logger)
			all := sink.take()
			appendLines(t, transcript, manualCompactionLines("turn-2", "resp_before_exit", "2026-11-02T10:00:00Z")...)

			require.NoError(t, os.Remove(fragment.SessionFilePath("acme")))
			SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "resume", TranscriptPath: transcript, Timestamp: "2026-11-04T08:00:00Z"}, cfg, logger)
			if tc.secondCompact {
				appendLines(t, transcript, manualCompactionLines("turn-3", "resp_after_resume", "2026-11-04T08:05:00Z")...)
			}
			appendLines(t, transcript, turnLines("turn-4")...)
			runTurn(t, "acme", "turn-4", transcript, cfg, logger)
			gens := sink.take()
			all = append(all, gens...)

			turns, compactions := byKind(t, gens)
			require.Len(t, turns, 1)
			if tc.secondCompact {
				require.Len(t, compactions, 1)
				assert.Equal(t, []string{mapper.GenerationID("acme", "turn-1")}, compactions[0].Parents)
				assert.Equal(t, []string{compactions[0].ID}, turns[0].Parents)
			} else {
				assert.Empty(t, compactions)
				assert.Empty(t, turns[0].Parents)
			}
			assertLinkGraph(t, all)
		})
	}
}

// A turn's PostCompact entry stays while any of its compactions is still
// waiting. Here the turn compacts twice: the first is settled and sent at the
// turn's Stop, the second only by the next turn, and it still gets the trigger
// the hook reported.
func TestStopKeepsHookEntryForAPendingCompactionOfTheSameTurn(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	lines := append(turnLines("turn-1"), compactionLines("resp_one", "turn-1", "2026-11-02T09:10:00Z")...)
	lines = append(lines, compactionLines("resp_two", "turn-1", "2026-11-02T09:20:00Z")[:2]...)
	transcript := writeHookTranscript(t, lines...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	PostCompact(Payload{HookEventName: "PostCompact", SessionID: "acme", TurnID: "turn-1", TranscriptPath: transcript, Model: "gpt-5.5", Trigger: "auto"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	_, compactions := byKind(t, sink.take())
	require.Len(t, compactions, 1)
	assert.Equal(t, "hook", compactions[0].Metadata["codex.compaction.reason_source"])

	appendLines(t, transcript, turnLines("turn-2")...)
	runTurn(t, "acme", "turn-2", transcript, cfg, logger)
	_, compactions = byKind(t, sink.take())
	require.Len(t, compactions, 1)
	assert.Equal(t, "hook", compactions[0].Metadata["codex.compaction.reason_source"], "the second compaction keeps the hook's trigger")

	sess := fragment.LoadSessionTolerant("acme", logger)
	require.NotNil(t, sess)
	assert.Empty(t, sess.Compactions, "the entry goes once no compaction of the turn is left")
}

// A compaction skipped as already exported also takes its turn's PostCompact
// entry with it, so the entries do not pile up in the session state.
func TestStopDropsHookEntryOfASkippedCompaction(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, append(turnLines("turn-1"), compactionLines("resp_a", "turn-1", "2026-11-02T09:10:00Z")...)...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	require.Len(t, compactionIDs(t, sink.take()), 1)

	// A rescan from the start finds the exported compaction again, and a
	// hook entry for its turn is still there.
	require.NoError(t, fragment.UpdateSession("acme", logger, func(s *fragment.Session) bool {
		s.CompactionScan = nil
		s.Compactions = map[string]fragment.CompactionHook{"turn-1": {Trigger: "auto", Model: "gpt-5.5"}}
		return true
	}))
	appendLines(t, transcript, turnLines("turn-2")...)
	runTurn(t, "acme", "turn-2", transcript, cfg, logger)
	assert.Empty(t, compactionIDs(t, sink.take()))
	sess := fragment.LoadSessionTolerant("acme", logger)
	require.NotNil(t, sess)
	assert.Empty(t, sess.Compactions)
}

// A /compact right before exit has no later turn to settle it and no Stop to
// send it. Codex runs SessionEnd when the thread shuts down, with the rollout
// flushed, and that sends it. A resumed session does not send it again.
func TestSessionEndExportsTheLastCompaction(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, turnLines("turn-1")...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	all := sink.take()

	appendLines(t, transcript, manualCompactionLines("turn-2", "resp_exit", "2026-11-02T10:00:00Z")...)
	PostCompact(Payload{HookEventName: "PostCompact", SessionID: "acme", TurnID: "turn-2", TranscriptPath: transcript, Model: "gpt-5.5", Trigger: "manual"}, cfg, logger)
	SessionEnd(Payload{HookEventName: "SessionEnd", SessionID: "acme", TranscriptPath: transcript}, cfg, logger)
	gens := sink.take()
	all = append(all, gens...)
	turns, compactions := byKind(t, gens)
	assert.Empty(t, turns)
	require.Len(t, compactions, 1)
	c := compactions[0]
	assert.Equal(t, []string{mapper.GenerationID("acme", "turn-1")}, c.Parents)
	assert.Equal(t, "manual", c.Metadata["codex.compaction.reason"])
	assert.Equal(t, "hook", c.Metadata["codex.compaction.reason_source"])
	assert.EqualValues(t, 50800, jsonInt64(t, c.Usage["total_tokens"]))

	sess := fragment.LoadSessionTolerant("acme", logger)
	require.NotNil(t, sess)
	assert.Equal(t, []string{"compaction:resp_exit"}, sess.ExportedCompactions)
	assert.Empty(t, sess.ReadyCompactions)
	require.NotNil(t, sess.CompactionScan)
	assert.Empty(t, sess.CompactionScan.Pending)
	assert.Empty(t, sess.Compactions)

	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "resume", TranscriptPath: transcript, Timestamp: "2026-11-03T09:00:00Z"}, cfg, logger)
	appendLines(t, transcript, turnLines("turn-3")...)
	runTurn(t, "acme", "turn-3", transcript, cfg, logger)
	gens = sink.take()
	all = append(all, gens...)
	turns, compactions = byKind(t, gens)
	require.Len(t, turns, 1)
	assert.Empty(t, compactions, "a compaction sent at session end is not sent again")
	assertLinkGraph(t, all)
}

// A session that ends with nothing waiting sends nothing.
func TestSessionEndWithoutPendingCompactionSendsNothing(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, append(turnLines("turn-1"), compactionLines("resp_a", "turn-1", "2026-11-02T09:10:00Z")...)...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	require.Len(t, compactionIDs(t, sink.take()), 1)

	SessionEnd(Payload{HookEventName: "SessionEnd", SessionID: "acme", TranscriptPath: transcript}, cfg, logger)
	assert.Empty(t, sink.take())
	SessionEnd(Payload{HookEventName: "SessionEnd", SessionID: "lumen"}, cfg, logger)
	assert.Empty(t, sink.take())
}

// A compaction sent at session end has no next turn yet. When the session is
// resumed, the first turn continues from it, and a /compact before that turn
// chains from it, without it being sent again.
func TestSessionEndCompactionLinksTheSessionAfterResume(t *testing.T) {
	for _, tc := range []struct {
		name          string
		secondCompact bool
	}{
		{"next turn", false},
		{"second compaction", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := newGenerationSink(t)
			logger := log.New(io.Discard, "", 0)
			cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
			transcript := writeHookTranscript(t, turnLines("turn-1")...)
			SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
			runTurn(t, "acme", "turn-1", transcript, cfg, logger)
			appendLines(t, transcript, manualCompactionLines("turn-2", "resp_exit", "2026-11-02T10:00:00Z")...)
			SessionEnd(Payload{HookEventName: "SessionEnd", SessionID: "acme", TranscriptPath: transcript}, cfg, logger)
			all := sink.take()
			_, ended := byKind(t, all)
			require.Len(t, ended, 1)
			first := ended[0]

			SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "resume", TranscriptPath: transcript, Timestamp: "2026-11-03T09:00:00Z"}, cfg, logger)
			if tc.secondCompact {
				appendLines(t, transcript, manualCompactionLines("turn-3", "resp_resume", "2026-11-03T09:05:00Z")...)
			}
			appendLines(t, transcript, turnLines("turn-4")...)
			runTurn(t, "acme", "turn-4", transcript, cfg, logger)
			gens := sink.take()
			all = append(all, gens...)
			turns, compactions := byKind(t, gens)
			require.Len(t, turns, 1)
			if tc.secondCompact {
				require.Len(t, compactions, 1, "only the new compaction is sent")
				assert.Equal(t, []string{first.ID}, compactions[0].Parents, "the new compaction chains from the one sent at session end")
				assert.Equal(t, []string{compactions[0].ID}, turns[0].Parents)
			} else {
				assert.Empty(t, compactions, "the compaction sent at session end is not sent again")
				assert.Equal(t, []string{first.ID}, turns[0].Parents, "the first turn after the resume continues from it")
			}
			assertLinkGraph(t, all)

			appendLines(t, transcript, turnLines("turn-5")...)
			runTurn(t, "acme", "turn-5", transcript, cfg, logger)
			turns, _ = byKind(t, sink.take())
			require.Len(t, turns, 1)
			assert.Empty(t, turns[0].Parents, "only the first turn after it links back")
		})
	}
}

// Codex kills a SessionEnd hook after 3 seconds. One deadline covers the whole
// hook, the OTel flush included, and the compaction is marked exported as soon
// as its own export is flushed, so a stalled OTLP endpoint can neither run the
// hook past the cap nor cost the mark.
func TestSessionEndStaysInsideItsDeadline(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, turnLines("turn-1")...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	require.Len(t, sink.take(), 1)

	release := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(stalled.Close)
	t.Cleanup(func() { close(release) })
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", stalled.URL)
	saved := sessionEndTimeout
	sessionEndTimeout = 500 * time.Millisecond
	t.Cleanup(func() { sessionEndTimeout = saved })

	appendLines(t, transcript, manualCompactionLines("turn-2", "resp_exit", "2026-11-02T10:00:00Z")...)
	start := time.Now()
	SessionEnd(Payload{HookEventName: "SessionEnd", SessionID: "acme", TranscriptPath: transcript}, cfg, logger)
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 1500*time.Millisecond, "the stalled OTel flush is cut off at the hook's deadline")
	assert.Len(t, compactionIDs(t, sink.take()), 1)
	sess := fragment.LoadSessionTolerant("acme", logger)
	require.NotNil(t, sess)
	assert.Equal(t, []string{"compaction:resp_exit"}, sess.ExportedCompactions)
}

// /compact then exit under metadata_only: SessionEnd keeps the compaction for
// the next turn after a resume, but never its summary, which this mode does
// not keep on disk.
func TestSessionEndKeepsNoSummaryUnderMetadataOnly(t *testing.T) {
	newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, turnLines("turn-1")...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	lines := manualCompactionLines("turn-2", "resp_exit", "2026-11-02T10:00:00Z")
	for i, l := range lines {
		lines[i] = strings.Replace(l, `"message":""`, `"message":"Summary of the Nordwind rollout work"`, 1)
	}
	appendLines(t, transcript, lines...)
	SessionEnd(Payload{HookEventName: "SessionEnd", SessionID: "acme", TranscriptPath: transcript}, cfg, logger)

	sess := fragment.LoadSessionTolerant("acme", logger)
	require.NotNil(t, sess)
	require.NotNil(t, sess.CompactionScan)
	require.NotNil(t, sess.CompactionScan.Trailing, "SessionEnd keeps the compaction for the next turn")
	assert.Empty(t, sess.CompactionScan.Trailing.Summary, "metadata_only must not keep the summary on disk")
}

// The generation sink must win over endpoints set in the shell, under the
// preferred AGENTO11Y_ names, the legacy SIGIL_ names, and the standard OTel
// name, so a test never sends telemetry to a real service.
func TestGenerationSinkOverridesShellEndpoints(t *testing.T) {
	const bogus = "http://127.0.0.1:9"
	for _, k := range []string{"AGENTO11Y_ENDPOINT", "SIGIL_ENDPOINT", "AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT"} {
		t.Setenv(k, bogus)
	}
	t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "acme-tenant")
	t.Setenv("AGENTO11Y_PROTOCOL", "otel")
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, turnLines("turn-1")...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	assert.Len(t, sink.take(), 1, "the export reaches the test server")
}

// Codex runs no Stop for an interrupted turn, so it is never exported. A
// /compact after it must not take it as its parent; with no exported turn in
// between, the compaction has none.
func TestStopDoesNotParentACompactionToAnInterruptedTurn(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcript := writeHookTranscript(t, turnLines("turn-1")...)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: "startup", TranscriptPath: transcript, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	runTurn(t, "acme", "turn-1", transcript, cfg, logger)
	all := sink.take()

	appendLines(t, transcript,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-2","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"exec","call_id":"c-nordwind"}}`,
		`{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-2","reason":"interrupted"}}`,
	)
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "acme", TurnID: "turn-2", TranscriptPath: transcript, Model: "gpt-5.5"}, cfg, logger)
	appendLines(t, transcript, manualCompactionLines("turn-3", "resp_after_interrupt", "2026-11-02T10:00:00Z")...)
	appendLines(t, transcript, turnLines("turn-4")...)
	runTurn(t, "acme", "turn-4", transcript, cfg, logger)
	gens := sink.take()
	all = append(all, gens...)

	turns, compactions := byKind(t, gens)
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1)
	assert.NotContains(t, compactions[0].Parents, mapper.GenerationID("acme", "turn-2"))
	assert.Equal(t, []string{compactions[0].ID}, turns[0].Parents)
	assertLinkGraph(t, all)
}

// The /clear marker belongs to the first turn that is exported. An interrupted
// first prompt gets no Stop, so the next turn carries the marker instead.
func TestClearMarkerSurvivesAnInterruptedFirstTurn(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "nordwind", Source: "clear", Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "nordwind", TurnID: "turn-1", Model: "gpt-5.5"}, cfg, logger)

	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "nordwind", TurnID: "turn-2", Model: "gpt-5.5"}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "nordwind", TurnID: "turn-2"}, cfg, logger)
	first := sink.take()
	require.Len(t, first, 1)
	assert.Equal(t, "clear", first[0].Metadata[mapper.MetaSessionStartSource])

	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "nordwind", TurnID: "turn-3", Model: "gpt-5.5"}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "nordwind", TurnID: "turn-3"}, cfg, logger)
	second := sink.take()
	require.Len(t, second, 1)
	assert.NotContains(t, second[0].Metadata, mapper.MetaSessionStartSource)
}

func TestMetadataOnlyKeepsPromptAndSummaryOutOfState(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	path := writeHookTranscript(t, turnLines("birke")...)
	p := Payload{SessionID: "acme", TurnID: "birke", Prompt: "Nordwind plan", TranscriptPath: path}
	UserPromptSubmit(t.Context(), io.Discard, p, cfg, logger)
	for _, name := range []string{fragment.SessionFilePath("acme"), fragment.FragmentFilePath("acme", "birke")} {
		raw, err := os.ReadFile(name)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), p.Prompt)
	}
	Stop(p, cfg, logger)
	session := Payload{SessionID: "acme", TranscriptPath: path, Source: "resume"}
	full := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}
	lines := manualCompactionLines("lumen", "resp_lumen", "")
	lines[2] = strings.Replace(lines[2], `"message":""`, `"message":"Birke notes"`, 1)
	appendLines(t, path, lines...)
	SessionEnd(session, full, logger)
	gens := sink.take()
	require.Len(t, gens, 2)
	for _, g := range gens {
		assert.NotContains(t, string(g.Raw), p.Prompt)
	}
	SessionStart(session, cfg, logger)
	raw, err := os.ReadFile(fragment.SessionFilePath("acme"))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "Birke notes")
}

func TestStopHookContinuationWithoutCompactions(t *testing.T) {
	sink := newContinuationSink(t)
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		require.NoError(t, provider.Shutdown(context.Background()))
	})

	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}
	path := writeHookTranscript(t, turnLines("birke")...)
	SessionStart(Payload{SessionID: "acme", TranscriptPath: path}, cfg, logger)
	p := Payload{SessionID: "acme", TurnID: "birke", TranscriptPath: path, Prompt: "Check Nordwind"}
	UserPromptSubmit(t.Context(), io.Discard, p, cfg, logger)
	initial := "Checking Nordwind"
	p.LastAssistantMessage = &initial
	Stop(p, cfg, logger)
	first := sink.take()
	require.Len(t, first, 1)
	assert.Equal(t, mapper.GenerationID("acme", "birke"), first[0].ID)
	assert.Contains(t, string(first[0].Raw), initial)
	assert.Equal(t, "false", first[0].Tags["codex.stop_hook_active"])

	spans.Reset()
	PostToolUse(Payload{SessionID: "acme", TurnID: "birke", ToolName: "lumen", ToolUseID: "lumen-1"}, cfg, logger)
	appendLines(t, path, `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":17,"output_tokens":5,"total_tokens":22}}}}`)
	final := "Nordwind checks passed"
	p.LastAssistantMessage, p.StopHookActive = &final, true
	Stop(p, cfg, logger)
	second := sink.take()
	require.Len(t, second, 1)
	assert.Equal(t, first[0].ID, second[0].ID)
	assert.Empty(t, second[0].Parents)
	assert.Contains(t, string(second[0].Raw), final)
	assert.NotContains(t, string(second[0].Raw), initial)
	assert.Contains(t, string(second[0].Raw), "lumen-1")
	assert.EqualValues(t, 22, jsonInt64(t, second[0].Usage["total_tokens"]))
	assert.Equal(t, "true", second[0].Tags["codex.stop_hook_active"])
	var tools []string
	for _, span := range spans.Ended() {
		if strings.HasPrefix(span.Name(), "execute_tool ") {
			tools = append(tools, span.Name())
		}
	}
	assert.Equal(t, []string{"execute_tool lumen"}, tools)
}

func TestRepeatedStopKeepsTurnParentAndExportsNewCompactionOnce(t *testing.T) {
	sink := newContinuationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}
	path := writeHookTranscript(t, turnLines("birke")...)
	SessionStart(Payload{SessionID: "acme", Source: "clear", TranscriptPath: path}, cfg, logger)
	appendLines(t, path, manualCompactionLines("lumen", "resp_lumen", "")...)
	appendLines(t, path, turnLines("nordwind")...)
	runTurn(t, "acme", "nordwind", path, cfg, logger)
	first, compact := byKind(t, sink.take())
	require.Len(t, compact, 1)
	require.Len(t, first, 1)
	assert.Equal(t, []string{compact[0].ID}, first[0].Parents)
	appendLines(t, path, compactionLines("resp_again", "nordwind", "")...)
	continued := "Nordwind continued"
	Stop(Payload{SessionID: "acme", TurnID: "nordwind", StopHookActive: true, LastAssistantMessage: &continued}, cfg, logger)
	again, later := byKind(t, sink.take())
	require.Len(t, again, 1)
	assert.Equal(t, first[0].ID, again[0].ID)
	assert.Equal(t, first[0].Parents, again[0].Parents)
	assert.Contains(t, string(again[0].Raw), continued)
	require.Len(t, later, 1)
	assert.NotEqual(t, compact[0].ID, later[0].ID)
	assert.Equal(t, []string{first[0].ID}, later[0].Parents)
	assert.Nil(t, fragment.LoadTolerant("acme", "nordwind", logger))
	runTurn(t, "acme", "birke-next", path, cfg, logger)
	next, repeated := byKind(t, sink.take())
	require.Len(t, next, 1)
	assert.Empty(t, next[0].Parents)
	assert.Empty(t, repeated)
}

func TestClearFirstStopWithoutPrompt(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	SessionStart(Payload{SessionID: "acme", Source: "clear"}, cfg, logger)
	Stop(Payload{SessionID: "acme", TurnID: "birke"}, cfg, logger)
	runTurn(t, "acme", "lumen", "", cfg, logger)
	gens := sink.take()
	require.Len(t, gens, 2)
	assert.Equal(t, "clear", gens[0].Metadata[mapper.MetaSessionStartSource])
	assert.NotContains(t, gens[1].Metadata, mapper.MetaSessionStartSource)
}

func TestResumeDoesNotParentToUninstrumentedTurn(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	path := writeHookTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"birke"}}`,
		`{"timestamp":"2026-11-01T08:00:00Z","type":"response_item","payload":{"type":"reasoning"}}`)
	SessionStart(Payload{SessionID: "acme", Source: "resume", TranscriptPath: path, Timestamp: "2026-11-02T09:00:00Z"}, cfg, logger)
	appendLines(t, path, manualCompactionLines("lumen", "resp_lumen", "2026-11-02T09:01:00Z")...)
	appendLines(t, path, turnLines("nordwind")...)
	runTurn(t, "acme", "nordwind", path, cfg, logger)
	gens := sink.take()
	turns, compact := byKind(t, gens)
	require.Len(t, compact, 1)
	require.Len(t, turns, 1)
	assert.Equal(t, []string{compact[0].ID}, turns[0].Parents)
	assertLinkGraph(t, gens)
}

func TestCompactionCyclesFromReplayedIDs(t *testing.T) {
	for _, key := range []string{"resp_lumen", "resp_birke"} {
		t.Run(key, func(t *testing.T) {
			sink := newGenerationSink(t)
			logger := log.New(io.Discard, "", 0)
			cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
			path := writeHookTranscript(t, turnLines("birke")...)
			SessionStart(Payload{SessionID: "acme", TranscriptPath: path}, cfg, logger)
			appendLines(t, path, manualCompactionLines("lumen", "resp_lumen", "")...)
			appendLines(t, path, turnLines("acme")...)
			runTurn(t, "acme", "acme", path, cfg, logger)
			appendLines(t, path, manualCompactionLines("nordwind", key, "")...)
			appendLines(t, path, turnLines("birke")...)
			runTurn(t, "acme", "birke", path, cfg, logger)
			gens := sink.take()
			assertLinkGraph(t, gens)
		})
	}
}

func TestCompactionKeyCannotParentItself(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	path := writeHookTranscript(t, turnLines("compaction:resp_lumen")...)
	SessionStart(Payload{SessionID: "acme", TranscriptPath: path}, cfg, logger)
	appendLines(t, path, manualCompactionLines("lumen", "resp_lumen", "")...)
	appendLines(t, path, turnLines("birke")...)
	runTurn(t, "acme", "birke", path, cfg, logger)
	gens := sink.take()
	require.Len(t, gens, 2)
	assertLinkGraph(t, gens)
}

func TestSessionEndFindsCompactionBeyondLiveBudget(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	path := writeHookTranscript(t, `{"type":"session_meta","payload":{"id":"acme"}}`)
	appendLines(t, path, turnLines("birke")...)
	appendLines(t, path, fillerLines(65)...)
	p := Payload{SessionID: "acme", Source: "resume", Timestamp: "2026-11-02T09:00:00Z", TranscriptPath: path}
	SessionStart(p, cfg, logger)
	appendLines(t, path, manualCompactionLines("lumen", "resp_lumen", "2026-11-02T09:01:00Z")...)
	SessionEnd(p, cfg, logger)
	assert.Len(t, compactionIDs(t, sink.take()), 1)
	assert.Equal(t, fileSize(t, path), scanOffset(t, "acme", logger))
}

func TestSessionEndOutOfTimeLeavesScanResumable(t *testing.T) {
	newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	path := writeHookTranscript(t, turnLines("birke")...)
	p := Payload{SessionID: "acme", TranscriptPath: path}
	SessionStart(p, cfg, logger)
	runTurn(t, "acme", "birke", path, cfg, logger)
	offset := scanOffset(t, "acme", logger)
	appendLines(t, path, fillerLines(4)...)
	saved := sessionEndTimeout
	sessionEndTimeout = time.Nanosecond
	t.Cleanup(func() { sessionEndTimeout = saved })
	SessionEnd(p, cfg, logger)
	assert.Equal(t, offset, scanOffset(t, "acme", logger))
}

func TestStopSettlesCompactionBeforeFinalResponseIsVisible(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	path := writeHookTranscript(t, turnLines("birke")...)
	SessionStart(Payload{SessionID: "acme", TranscriptPath: path}, cfg, logger)
	runTurn(t, "acme", "birke", path, cfg, logger)
	all := sink.take()
	appendLines(t, path, manualCompactionLines("lumen", "resp_lumen", "")...)
	appendLines(t, path, turnLines("nordwind")[:2]...)
	// The final response has started but its line is still incomplete.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"response_item",`)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	runTurn(t, "acme", "nordwind", path, cfg, logger)
	gens := sink.take()
	turns, compact := byKind(t, gens)
	require.Len(t, compact, 1)
	require.Len(t, turns, 1)
	assert.Equal(t, []string{compact[0].ID}, turns[0].Parents)
	assertLinkGraph(t, append(all, gens...))
	appendLines(t, path, `"payload":{"type":"reasoning"}}`)
	appendLines(t, path, turnLines("acme")...)
	runTurn(t, "acme", "acme", path, cfg, logger)
	next := sink.take()
	require.Len(t, next, 1)
	assert.Empty(t, next[0].Parents)
}

func TestStopRescanAfterRolloutMoveDoesNotReplayEvictedKeys(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	path := writeHookTranscript(t, turnLines("birke")...)
	SessionStart(Payload{SessionID: "acme", TranscriptPath: path}, cfg, logger)
	for i := range fragment.MaxExportedCompactions + 1 {
		appendLines(t, path, compactionLines("resp_"+strconv.Itoa(i), "birke", "")...)
	}
	runTurn(t, "acme", "birke", path, cfg, logger)
	require.Len(t, compactionIDs(t, sink.take()), fragment.MaxExportedCompactions+1)
	moved := path + ".lumen"
	require.NoError(t, os.Rename(path, moved))
	SessionStart(Payload{SessionID: "acme", Source: "resume", TranscriptPath: moved}, cfg, logger)
	appendLines(t, moved, manualCompactionLines("lumen", "resp_lumen", "")...)
	appendLines(t, moved, turnLines("nordwind")...)
	runTurn(t, "acme", "nordwind", moved, cfg, logger)
	turns, compact := byKind(t, sink.take())
	require.Len(t, compact, 1)
	require.Len(t, turns, 1)
	assert.Equal(t, []string{compact[0].ID}, turns[0].Parents)
}

func TestCompactionSurvivesInterruptedFollowingTurn(t *testing.T) {
	for _, exit := range []bool{false, true} {
		t.Run("exit="+strconv.FormatBool(exit), func(t *testing.T) {
			sink := newGenerationSink(t)
			logger := log.New(io.Discard, "", 0)
			cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
			path := writeHookTranscript(t, turnLines("birke")...)
			session := Payload{SessionID: "acme", TranscriptPath: path}
			SessionStart(session, cfg, logger)
			runTurn(t, "acme", "birke", path, cfg, logger)
			appendLines(t, path, manualCompactionLines("lumen", "resp_lumen", "")...)
			appendLines(t, path, turnLines("acme")...)
			UserPromptSubmit(t.Context(), io.Discard, Payload{SessionID: "acme", TurnID: "acme"}, cfg, logger)
			appendLines(t, path, `{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"acme","reason":"interrupted"}}`)
			if exit {
				SessionEnd(session, cfg, logger)
				session.Source = "resume"
				SessionStart(session, cfg, logger)
			}
			appendLines(t, path, turnLines("nordwind")...)
			runTurn(t, "acme", "nordwind", path, cfg, logger)
			gens := sink.take()
			turns, compact := byKind(t, gens)
			require.Len(t, turns, 2)
			require.Len(t, compact, 1)
			assert.Equal(t, []string{compact[0].ID}, turns[1].Parents)
			assertLinkGraph(t, gens)
		})
	}
}

func TestMetadataOnlyPostCompactCannotExportSummaryAfterModeChange(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	path := writeHookTranscript(t, turnLines("birke")...)
	session := Payload{SessionID: "acme", TranscriptPath: path}
	SessionStart(session, cfg, logger)
	runTurn(t, "acme", "birke", path, cfg, logger)
	lines := manualCompactionLines("lumen", "resp_lumen", "")
	lines[2] = strings.Replace(lines[2], `"message":""`, `"message":"Nordwind notes"`, 1)
	appendLines(t, path, lines...)
	PostCompact(Payload{SessionID: "acme", TurnID: "lumen", Trigger: "manual"}, cfg, logger)
	cfg.ContentCapture = agento11y.ContentCaptureModeFull
	SessionEnd(session, cfg, logger)
	_, compact := byKind(t, sink.take())
	require.Len(t, compact, 1)
	assert.NotContains(t, string(compact[0].Raw), "Nordwind notes")
	raw, err := os.ReadFile(fragment.SessionFilePath("acme"))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "Nordwind notes")
}

func TestSessionEndUsesLatestRolloutPath(t *testing.T) {
	for _, source := range []string{"Stop", "PostCompact"} {
		t.Run(source, func(t *testing.T) {
			sink := newGenerationSink(t)
			logger := log.New(io.Discard, "", 0)
			cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
			path := writeHookTranscript(t, turnLines("birke")...)
			SessionStart(Payload{SessionID: "acme", TranscriptPath: path}, cfg, logger)
			moved := path + ".nordwind"
			if source == "Stop" {
				require.NoError(t, os.Rename(path, moved))
				runTurn(t, "acme", "birke", moved, cfg, logger)
			} else {
				runTurn(t, "acme", "birke", path, cfg, logger)
				require.NoError(t, os.Rename(path, moved))
			}
			appendLines(t, moved, manualCompactionLines("lumen", "resp_lumen", "")...)
			if source == "PostCompact" {
				PostCompact(Payload{SessionID: "acme", TurnID: "lumen", TranscriptPath: moved, Trigger: "manual"}, cfg, logger)
			}
			SessionEnd(Payload{SessionID: "acme"}, cfg, logger)
			assert.Len(t, compactionIDs(t, sink.take()), 1)
		})
	}
}
