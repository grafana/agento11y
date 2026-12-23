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
	"sync/atomic"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/codexlog"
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
	// failing makes every export fail with a 503 while it is set.
	failing atomic.Bool
}

func (s *generationSink) take() []exportedGeneration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.gens
	s.gens = nil
	return out
}

// generationTransport serves the SDK's generation exports in process, with no
// listening socket.
type generationTransport struct{ http.Handler }

func (tr generationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	w := httptest.NewRecorder()
	tr.ServeHTTP(w, r)
	return w.Result(), nil
}

// newGenerationSink routes the SDK's generation exports into the sink. Both
// spellings of every branded variable, and the standard OTel endpoint, are
// pinned first, and the SDK's requests never leave the process, so nothing
// from the shell reaches a real service.
func newGenerationSink(t *testing.T) *generationSink {
	t.Helper()
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AGENTO11Y_ENDPOINT", "https://acme.invalid")
	t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "tenant")
	t.Setenv("AGENTO11Y_AUTH_TOKEN", "token")
	sink := &generationSink{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sink.failing.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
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
	previous := http.DefaultTransport
	http.DefaultTransport = generationTransport{handler}
	t.Cleanup(func() { http.DefaultTransport = previous })
	return sink
}

// testSession is Codex session acme over one rollout, exporting to a
// generation sink, with metadata_only capture unless a test changes cfg.
type testSession struct {
	t      *testing.T
	sink   *generationSink
	logger *log.Logger
	cfg    config.Config
	path   string
}

// newSession starts session acme with source over a rollout of lines, or
// without a rollout when there are none. SessionStart of a new session keeps
// nothing that depends on the capture mode, so a test may change cfg after.
func newSession(t *testing.T, source string, lines ...string) *testSession {
	t.Helper()
	s := &testSession{
		t:      t,
		sink:   newGenerationSink(t),
		logger: log.New(io.Discard, "", 0),
		cfg:    config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly},
	}
	if len(lines) > 0 {
		s.path = writeHookTranscript(t, lines...)
	}
	s.start(source, "2026-11-02T09:00:00Z")
	return s
}

func (s *testSession) start(source, ts string) {
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "acme", Source: source, TranscriptPath: s.path, Timestamp: ts}, s.cfg, s.logger)
}

func (s *testSession) prompt(turnID string) {
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "acme", TurnID: turnID, TranscriptPath: s.path, Model: "gpt-5.5"}, s.cfg, s.logger)
}

func (s *testSession) stop(turnID string) {
	Stop(Payload{HookEventName: "Stop", SessionID: "acme", TurnID: turnID, TranscriptPath: s.path}, s.cfg, s.logger)
}

// continueTurn is the Stop that follows a Stop hook continuing the turn.
func (s *testSession) continueTurn(turnID string) {
	continued := "continued"
	Stop(Payload{HookEventName: "Stop", SessionID: "acme", TurnID: turnID, TranscriptPath: s.path, StopHookActive: true, LastAssistantMessage: &continued}, s.cfg, s.logger)
}

// turn runs a whole turn: its prompt and its Stop.
func (s *testSession) turn(turnID string) {
	s.t.Helper()
	runTurn(s.t, "acme", turnID, s.path, s.cfg, s.logger)
}

func (s *testSession) postCompact(turnID, trigger string) {
	PostCompact(Payload{HookEventName: "PostCompact", SessionID: "acme", TurnID: turnID, TranscriptPath: s.path, Model: "gpt-5.5", Trigger: trigger}, s.cfg, s.logger)
}

func (s *testSession) end() {
	SessionEnd(Payload{HookEventName: "SessionEnd", SessionID: "acme", TranscriptPath: s.path}, s.cfg, s.logger)
}

func (s *testSession) appendLines(lines ...string) {
	s.t.Helper()
	appendLines(s.t, s.path, lines...)
}

// take returns what was exported since the last take, turns and compactions
// apart.
func (s *testSession) take() (turns, compactions []exportedGeneration) {
	s.t.Helper()
	return byKind(s.t, s.sink.take())
}

func (s *testSession) state() *fragment.Session {
	s.t.Helper()
	sess := fragment.LoadSessionTolerant("acme", s.logger)
	require.NotNil(s.t, sess)
	return sess
}

func (s *testSession) loseState() {
	s.t.Helper()
	require.NoError(s.t, os.Remove(fragment.SessionFilePath("acme")))
}

// moveRollout renames the rollout, as Codex does when it archives one.
func (s *testSession) moveRollout(suffix string) {
	s.t.Helper()
	moved := s.path + suffix
	require.NoError(s.t, os.Rename(s.path, moved))
	s.path = moved
}

func (s *testSession) scanOffset() int64 {
	s.t.Helper()
	sess := s.state()
	require.NotNil(s.t, sess.CompactionScan)
	return sess.CompactionScan.Offset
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
	appendPartial(t, path, strings.Join(lines, "\n")+"\n")
}

// appendPartial appends text as is, so it can end in a line Codex is still
// writing.
func appendPartial(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(text)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// An automatic compaction between model calls of a turn is exported at that
// turn's Stop, beside the turn, with the turn as its parent. The summary
// becomes the compaction's output and never the turn's prompt.
func TestStopExportsInlineCompaction(t *testing.T) {
	s := newSession(t, "startup",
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
	s.cfg.ContentCapture = agento11y.ContentCaptureModeFull
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "acme", TurnID: "turn-1", TranscriptPath: s.path, Model: "gpt-5.5", Prompt: "Ship the Acme release"}, s.cfg, s.logger)
	s.postCompact("turn-1", "auto")
	s.stop("turn-1")

	turns, compactions := s.take()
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

	sess := s.state()
	assert.Equal(t, []string{"compaction:resp_auto"}, sess.ExportedCompactions)
	assert.NotContains(t, sess.Compactions, "turn-1", "the hook entry is dropped once exported")
}

// A manual /compact runs as a turn of its own and gets no Stop, so the next
// turn's Stop exports it. That turn's parent is the compaction, the
// compaction's parent is the turn before, and a later Stop does not send it
// again.
func TestStopExportsManualCompactionOnce(t *testing.T) {
	s := newSession(t, "startup",
		`{"type":"session_meta","payload":{"id":"acme"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-1","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":"done"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":49000,"output_tokens":1000,"total_tokens":50000},"last_token_usage":{"input_tokens":49000,"output_tokens":1000,"total_tokens":50000}}}}`,
	)
	s.turn("turn-1")
	turns, compactions := s.take()
	require.Len(t, turns, 1)
	require.Empty(t, compactions)

	s.appendLines(withSummary(manualCompactionLines("turn-2", "resp_manual", "2026-11-02T10:00:00Z"), "Nordwind summary")...)
	s.postCompact("turn-2", "manual")
	s.appendLines(turnLines("turn-3")...)
	s.turn("turn-3")

	turns, compactions = s.take()
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1)
	c := compactions[0]
	assert.Equal(t, "manual", c.Metadata["codex.compaction.reason"])
	assert.Equal(t, []string{mapper.GenerationID("acme", "turn-1")}, c.Parents)
	assert.Equal(t, []string{c.ID}, turns[0].Parents, "the first turn after the compaction continues from it")
	assert.EqualValues(t, 50800, jsonInt64(t, c.Usage["total_tokens"]))
	assert.NotContains(t, string(c.Raw), "Nordwind summary", "metadata_only drops the summary")

	s.appendLines(turnLines("turn-4")...)
	s.turn("turn-4")
	turns, compactions = s.take()
	require.Len(t, turns, 1)
	assert.Empty(t, compactions, "an exported compaction is not sent again")
	assert.Empty(t, turns[0].Parents)
}

// Codex starts a new session for /clear with SessionStart source clear. The
// first turn that is exported says so, also when the first prompt was
// interrupted and got no Stop, or a Stop came without a prompt hook, and
// again when a Stop hook continues that turn and it is exported once more.
// Later turns do not, and nothing links back to the cleared session. A plain new
// session (startup, which /new also uses) carries no start source.
func TestClearMarksTheFirstExportedTurn(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		run          func(s *testSession)
		want         []any
	}{
		{"clear", "clear", func(s *testSession) { s.turn("turn-1"); s.turn("turn-2") }, []any{"clear", nil}},
		{"startup", "startup", func(s *testSession) { s.turn("turn-1") }, []any{nil}},
		{"interrupted first turn", "clear", func(s *testSession) { s.prompt("turn-1"); s.turn("turn-2"); s.turn("turn-3") }, []any{"clear", nil}},
		{"first Stop without a prompt", "clear", func(s *testSession) { s.stop("turn-1"); s.turn("turn-2") }, []any{"clear", nil}},
		{"continued first turn", "clear", func(s *testSession) { s.turn("turn-1"); s.continueTurn("turn-1"); s.turn("turn-2") }, []any{"clear", "clear", nil}},
		{"continued later turn", "clear", func(s *testSession) { s.turn("turn-1"); s.turn("turn-2"); s.continueTurn("turn-2") }, []any{"clear", nil, nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(t, tc.source)
			tc.run(s)
			var got []any
			for _, g := range s.sink.take() {
				got = append(got, g.Metadata[mapper.MetaSessionStartSource])
				assert.Empty(t, g.Parents)
				assert.NotContains(t, g.Metadata, "codex.previous_session_id")
			}
			assert.Equal(t, tc.want, got)
		})
	}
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

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Size()
}

// liveBudget stands in for the live 32 MiB byte budget, so a rollout past it
// is a few fillerLines.
const liveBudget = 64 * 1024

func lowerLiveBudget(t *testing.T) {
	saved := liveScanOptions
	liveScanOptions = func() codexlog.ScanOptions {
		opts := saved()
		opts.MaxBytes = liveBudget
		return opts
	}
	t.Cleanup(func() { liveScanOptions = saved })
}

// fillerLines returns n rollout lines of 32 KiB each, under the live line cap.
func fillerLines(n int) []string {
	filler := `{"type":"response_item","payload":{"type":"message","role":"user","content":"` + strings.Repeat("x", 32*1024) + `"}}`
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
	lowerLiveBudget(t)
	lines := append([]string{`{"type":"session_meta","payload":{"id":"acme"}}`}, turnLines("turn-1")...)
	s := newSession(t, "resume", append(lines, fillerLines(3)...)...)
	require.Greater(t, fileSize(t, s.path), int64(liveBudget), "the rollout must pass the live budget")

	s.appendLines(manualCompactionLines("turn-2", "resp_resume", "2026-11-04T08:05:00Z")...)
	s.appendLines(turnLines("turn-3")...)
	s.turn("turn-3")
	turns3, compactions3 := s.take()

	s.appendLines(turnLines("turn-4")...)
	s.turn("turn-4")
	turns4, compactions4 := s.take()

	require.Len(t, turns3, 1)
	require.Len(t, turns4, 1)
	compactions := append(compactions3, compactions4...)
	require.Len(t, compactions, 1, "the compaction is exported once")
	c := compactions[0]
	assert.Equal(t, []string{mapper.GenerationID("acme", "turn-1")}, c.Parents)
	assert.Equal(t, []string{c.ID}, turns3[0].Parents, "the first turn after the compaction continues from it")
	assert.Len(t, compactions3, 1, "the Stop of the compaction's next turn exports it")
	assert.Empty(t, turns4[0].Parents)
	assert.Equal(t, fileSize(t, s.path), s.scanOffset())
}

// One Stop reads at most compactionScanMaxBytes of the rollout. A scan past
// the cap stops there and saves its position; the turn is still exported, and
// each later Stop carries on from the saved position rather than starting
// over, until the compaction is found and exported once.
func TestStopBoundsTheCompactionScanAndSavesItsPosition(t *testing.T) {
	saved := compactionScanMaxBytes
	compactionScanMaxBytes = 64 * 1024
	t.Cleanup(func() { compactionScanMaxBytes = saved })

	lines := append([]string{`{"type":"session_meta","payload":{"id":"acme"}}`}, turnLines("turn-1")...)
	lines = append(lines, fillerLines(4)...)
	s := newSession(t, "startup", append(lines, compactionLines("resp_capped", "turn-1", "2026-11-02T09:10:00Z")...)...)

	s.turn("turn-1")
	turns, compactions := s.take()
	require.Len(t, turns, 1, "the turn is exported even though the scan stopped at the cap")
	assert.Empty(t, compactions)
	first := s.scanOffset()
	assert.GreaterOrEqual(t, first, compactionScanMaxBytes)
	assert.Less(t, first, fileSize(t, s.path), "the scan stops at the cap")

	s.appendLines(turnLines("turn-2")...)
	s.turn("turn-2")
	turns, compactions = s.take()
	require.Len(t, turns, 1)
	assert.Empty(t, compactions)
	second := s.scanOffset()
	assert.GreaterOrEqual(t, second-first, compactionScanMaxBytes, "the next Stop carries on from the saved position")
	assert.Less(t, second, fileSize(t, s.path))

	s.appendLines(turnLines("turn-3")...)
	s.turn("turn-3")
	turns, compactions = s.take()
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1, "the compaction is exported once the scan reaches it")
	assert.Equal(t, []string{mapper.GenerationID("acme", "turn-1")}, compactions[0].Parents)
	assert.Equal(t, fileSize(t, s.path), s.scanOffset())

	s.appendLines(turnLines("turn-4")...)
	s.turn("turn-4")
	_, compactions = s.take()
	assert.Empty(t, compactions, "an exported compaction is not sent again")
}

// When the session state is gone, the next Stop rescans the rollout from the
// start and must not send the compactions of the state's first life again;
// ones written after the new state still go out. The state is removed by the
// stale cleanup after a day idle, or unreadable, and recreated by a resume's
// SessionStart or by whatever hook comes next: an idle thread's next prompt
// fires no SessionStart.
func TestStopAfterLostStateDoesNotResendOldCompactions(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(s *testSession)
	}{
		{"resume", func(s *testSession) { s.loseState(); s.start("resume", "2026-11-04T08:00:00Z") }},
		{"removed", func(s *testSession) { s.loseState() }},
		{"corrupt", func(s *testSession) {
			require.NoError(s.t, os.WriteFile(fragment.SessionFilePath("acme"), []byte("{not json"), 0o600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(t, "startup", append(turnLines("turn-1"), compactionLines("resp_a", "turn-1", "2026-11-02T09:10:00Z")...)...)
			s.turn("turn-1")
			_, compactions := s.take()
			require.Len(t, compactions, 1)

			tc.lose(s)
			s.appendLines(turnLines("turn-2")...)
			s.turn("turn-2")
			turns, compactions := s.take()
			require.Len(t, turns, 1)
			assert.Empty(t, compactions, "a compaction from before the lost state is not sent again")
			assert.Empty(t, s.state().ReadyCompactions, "skipped compactions do not pile up")

			later := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
			s.appendLines(append(turnLines("turn-3"), compactionLines("resp_c", "turn-3", later)...)...)
			s.turn("turn-3")
			_, compactions = s.take()
			assert.Len(t, compactions, 1, "a compaction after the new state is sent")
		})
	}
}

// The exported keys only guard a rescan from the start, so they are capped,
// keeping the newest.
func TestStopCapsExportedCompactionKeys(t *testing.T) {
	s := newSession(t, "startup", append(turnLines("turn-1"), compactionLines("resp_new", "turn-1", "2026-11-02T09:10:00Z")...)...)
	require.NoError(t, fragment.UpdateSession("acme", s.logger, func(s *fragment.Session) bool {
		for i := range fragment.MaxExportedCompactions {
			s.ExportedCompactions = append(s.ExportedCompactions, "compaction:resp_old_"+strconv.Itoa(i))
		}
		return true
	}))
	s.turn("turn-1")
	_, compactions := s.take()
	require.Len(t, compactions, 1)

	sess := s.state()
	require.Len(t, sess.ExportedCompactions, fragment.MaxExportedCompactions)
	assert.Equal(t, "compaction:resp_new", sess.ExportedCompactions[len(sess.ExportedCompactions)-1])
	assert.Equal(t, "compaction:resp_old_1", sess.ExportedCompactions[0], "the oldest key is dropped")
}

// When the lost state is recreated by the PostCompact hook of a /compact, the
// compaction's record is a moment older than the new state. The hook saw it
// live, so it is still sent.
func TestStopSendsCompactionWhosePostCompactRecreatedTheState(t *testing.T) {
	s := newSession(t, "startup", turnLines("turn-1")...)
	s.turn("turn-1")
	require.Len(t, s.sink.take(), 1)

	s.loseState()
	just := time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano)
	s.appendLines(manualCompactionLines("turn-2", "resp_manual", just)[:4]...)
	s.postCompact("turn-2", "manual")
	s.appendLines(turnLines("turn-3")...)
	s.turn("turn-3")
	turns, compactions := s.take()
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

// withSummary gives the compacted record in lines the summary a local
// compaction writes.
func withSummary(lines []string, summary string) []string {
	for i, l := range lines {
		lines[i] = strings.Replace(l, `"message":""`, `"message":"`+summary+`"`, 1)
	}
	return lines
}

// Two compactions with no model activity between them, such as /compact run
// twice, form a chain: the turn before, the first compaction, the second, and
// the next turn. Neither compaction is left as a dead end.
func TestStopChainsConsecutiveCompactions(t *testing.T) {
	s := newSession(t, "startup", turnLines("turn-1")...)
	s.turn("turn-1")
	all := s.sink.take()

	s.appendLines(manualCompactionLines("turn-2", "resp_first", "2026-11-02T10:00:00Z")...)
	s.appendLines(manualCompactionLines("turn-3", "resp_second", "2026-11-02T10:01:00Z")...)
	s.appendLines(turnLines("turn-4")...)
	s.turn("turn-4")
	gens := s.sink.take()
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
	for _, secondCompact := range []bool{false, true} {
		t.Run("second compaction="+strconv.FormatBool(secondCompact), func(t *testing.T) {
			s := newSession(t, "startup", turnLines("turn-1")...)
			s.turn("turn-1")
			all := s.sink.take()
			s.appendLines(manualCompactionLines("turn-2", "resp_before_exit", "2026-11-02T10:00:00Z")...)

			s.loseState()
			s.start("resume", "2026-11-04T08:00:00Z")
			if secondCompact {
				s.appendLines(manualCompactionLines("turn-3", "resp_after_resume", "2026-11-04T08:05:00Z")...)
			}
			s.appendLines(turnLines("turn-4")...)
			s.turn("turn-4")
			gens := s.sink.take()
			all = append(all, gens...)

			turns, compactions := byKind(t, gens)
			require.Len(t, turns, 1)
			if secondCompact {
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
// the hook reported. When the rollout moved in between, the next Stop rescans
// it from the start and finds the first compaction again. Skipped as already
// exported, it must not keep the entry either, or the entries pile up.
func TestStopKeepsHookEntryForAPendingCompactionOfTheSameTurn(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run("moved="+strconv.FormatBool(moved), func(t *testing.T) {
			lines := append(turnLines("turn-1"), compactionLines("resp_one", "turn-1", "2026-11-02T09:10:00Z")...)
			s := newSession(t, "startup", append(lines, compactionLines("resp_two", "turn-1", "2026-11-02T09:20:00Z")[:2]...)...)
			s.postCompact("turn-1", "auto")
			s.turn("turn-1")
			_, compactions := s.take()
			require.Len(t, compactions, 1)
			assert.Equal(t, "hook", compactions[0].Metadata["codex.compaction.reason_source"])

			if moved {
				s.moveRollout(".moved")
			}
			s.appendLines(turnLines("turn-2")...)
			s.turn("turn-2")
			_, compactions = s.take()
			require.Len(t, compactions, 1)
			assert.Equal(t, "hook", compactions[0].Metadata["codex.compaction.reason_source"], "the second compaction keeps the hook's trigger")

			sess := s.state()
			assert.Empty(t, sess.Compactions, "the entry goes once no compaction of the turn is left")
			assert.Empty(t, sess.ReadyCompactions)
		})
	}
}

// A /compact right before exit has no later turn to settle it and no Stop to
// send it. Codex runs SessionEnd when the thread shuts down, with the rollout
// flushed, and that sends it. A resumed session does not send it again.
func TestSessionEndExportsTheLastCompaction(t *testing.T) {
	s := newSession(t, "startup", turnLines("turn-1")...)
	s.turn("turn-1")
	all := s.sink.take()

	s.appendLines(manualCompactionLines("turn-2", "resp_exit", "2026-11-02T10:00:00Z")...)
	s.postCompact("turn-2", "manual")
	s.end()
	gens := s.sink.take()
	all = append(all, gens...)
	turns, compactions := byKind(t, gens)
	assert.Empty(t, turns)
	require.Len(t, compactions, 1)
	c := compactions[0]
	assert.Equal(t, []string{mapper.GenerationID("acme", "turn-1")}, c.Parents)
	assert.Equal(t, "manual", c.Metadata["codex.compaction.reason"])
	assert.Equal(t, "hook", c.Metadata["codex.compaction.reason_source"])
	assert.EqualValues(t, 50800, jsonInt64(t, c.Usage["total_tokens"]))

	sess := s.state()
	assert.Equal(t, []string{"compaction:resp_exit"}, sess.ExportedCompactions)
	assert.Empty(t, sess.ReadyCompactions)
	require.NotNil(t, sess.CompactionScan)
	assert.Empty(t, sess.CompactionScan.Pending)
	assert.Empty(t, sess.Compactions)

	s.start("resume", "2026-11-03T09:00:00Z")
	s.appendLines(turnLines("turn-3")...)
	s.turn("turn-3")
	gens = s.sink.take()
	all = append(all, gens...)
	turns, compactions = byKind(t, gens)
	require.Len(t, turns, 1)
	assert.Empty(t, compactions, "a compaction sent at session end is not sent again")
	assertLinkGraph(t, all)
}

// A session that ends with nothing waiting sends nothing.
func TestSessionEndWithoutPendingCompactionSendsNothing(t *testing.T) {
	s := newSession(t, "startup", append(turnLines("turn-1"), compactionLines("resp_a", "turn-1", "2026-11-02T09:10:00Z")...)...)
	s.turn("turn-1")
	_, compactions := s.take()
	require.Len(t, compactions, 1)

	s.end()
	assert.Empty(t, s.sink.take())
	SessionEnd(Payload{HookEventName: "SessionEnd", SessionID: "lumen"}, s.cfg, s.logger)
	assert.Empty(t, s.sink.take())
}

func TestSessionEndRetryMetrics(t *testing.T) {
	for _, failure := range []string{"none", "turn", "compaction"} {
		t.Run(failure, func(t *testing.T) {
			c := newRetryCollector(t, "")
			lines := withSummary(manualCompactionLines("compact", "exit", "2026-11-02T10:00:00Z"), "saved summary")
			s := &testSession{t: t, logger: log.New(io.Discard, "", 0), cfg: config.Config{ContentCapture: agento11y.ContentCaptureModeFull}, path: writeHookTranscript(t, lines...)}
			s.start("startup", "2026-11-02T09:00:00Z")
			s.postCompact("compact", "manual")
			s.end()
			state := s.state()
			require.Len(t, state.ReadyCompactions, 1)
			key := state.ReadyCompactions[0].Key()
			require.True(t, state.DeliveredCompactions[key])
			id := mapper.CompactionKeyID("acme", key)
			// HTTP lets the quiet compaction and normal turn flush independently.
			t.Setenv("AGENTO11Y_PROTOCOL", "http")
			c.Lock()
			c.rejectGen = false
			switch failure {
			case "turn":
				c.rejectID = mapper.GenerationID("acme", "next")
			case "compaction":
				c.rejectID = id
			}
			c.Unlock()
			s.start("resume", "2026-11-03T09:00:00Z")
			s.appendLines(turnLines("next")...)
			s.turn("next")
			state = s.state()
			pending := fragment.LoadTolerant("acme", "next", s.logger)
			if failure == "compaction" {
				require.Len(t, state.ReadyCompactions, 1)
				require.True(t, state.DeliveredCompactions[key])
			} else {
				require.Empty(t, state.ReadyCompactions)
				require.Empty(t, state.DeliveredCompactions)
			}
			if failure == "turn" {
				require.NotNil(t, pending)
				require.Equal(t, id, pending.RetryParentID)
			} else {
				require.Nil(t, pending)
			}
			c.Lock()
			c.rejectID = ""
			c.Unlock()
			switch failure {
			case "turn":
				s.stop("next")
			case "compaction":
				s.end()
			}
			require.Nil(t, fragment.LoadTolerant("acme", "next", s.logger))
			require.Empty(t, s.state().ReadyCompactions)
			require.Empty(t, s.state().DeliveredCompactions)
			c.Lock()
			defer c.Unlock()
			turns, compactions := byKind(t, c.generations)
			require.Len(t, turns, 1)
			require.Len(t, compactions, 1)
			require.Equal(t, id, compactions[0].ID)
			require.Contains(t, string(compactions[0].Raw), "saved summary")
			require.Equal(t, []string{id}, turns[0].Parents)
			require.Equal(t, 50800.0, total(c.tokens))
		})
	}
}

// A compaction sent at session end has no next turn yet. When the session is
// resumed, the first turn continues from it, and a /compact before that turn
// chains from it, without it being sent again.
func TestSessionEndCompactionLinksTheSessionAfterResume(t *testing.T) {
	for _, secondCompact := range []bool{false, true} {
		t.Run("second compaction="+strconv.FormatBool(secondCompact), func(t *testing.T) {
			s := newSession(t, "startup", turnLines("turn-1")...)
			s.turn("turn-1")
			s.appendLines(manualCompactionLines("turn-2", "resp_exit", "2026-11-02T10:00:00Z")...)
			s.end()
			all := s.sink.take()
			_, ended := byKind(t, all)
			require.Len(t, ended, 1)
			first := ended[0]

			s.start("resume", "2026-11-03T09:00:00Z")
			if secondCompact {
				s.appendLines(manualCompactionLines("turn-3", "resp_resume", "2026-11-03T09:05:00Z")...)
			}
			s.appendLines(turnLines("turn-4")...)
			s.turn("turn-4")
			gens := s.sink.take()
			all = append(all, gens...)
			turns, compactions := byKind(t, gens)
			require.Len(t, turns, 1)
			if secondCompact {
				require.Len(t, compactions, 1, "only the new compaction is sent")
				assert.Equal(t, []string{first.ID}, compactions[0].Parents, "the new compaction chains from the one sent at session end")
				assert.Equal(t, []string{compactions[0].ID}, turns[0].Parents)
			} else {
				assert.Empty(t, compactions, "the compaction sent at session end is not sent again")
				assert.Equal(t, []string{first.ID}, turns[0].Parents, "the first turn after the resume continues from it")
			}
			assertLinkGraph(t, all)

			s.appendLines(turnLines("turn-5")...)
			s.turn("turn-5")
			turns, _ = s.take()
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
	s := newSession(t, "startup", turnLines("turn-1")...)
	s.turn("turn-1")
	require.Len(t, s.sink.take(), 1)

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

	s.appendLines(manualCompactionLines("turn-2", "resp_exit", "2026-11-02T10:00:00Z")...)
	start := time.Now()
	s.end()
	elapsed := time.Since(start)

	// Without the hook's deadline the stalled flush runs into the OTel
	// fallbacks, 3 s for a shutdown and 5 s for a flush. The bound sits below
	// both and leaves 2 s for a slow runner or -race.
	assert.Less(t, elapsed, 2500*time.Millisecond, "the stalled OTel flush is cut off at the hook's deadline")
	_, compactions := s.take()
	assert.Len(t, compactions, 1)
	assert.Equal(t, []string{"compaction:resp_exit"}, s.state().ExportedCompactions)
}

// Codex runs no Stop for an interrupted turn, so it is never exported. A
// /compact after it must not take it as its parent; with no exported turn in
// between, the compaction has none.
func TestStopDoesNotParentACompactionToAnInterruptedTurn(t *testing.T) {
	s := newSession(t, "startup", turnLines("turn-1")...)
	s.turn("turn-1")
	all := s.sink.take()

	s.appendLines(
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-2","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"exec","call_id":"c-nordwind"}}`,
		`{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-2","reason":"interrupted"}}`,
	)
	s.prompt("turn-2")
	s.appendLines(manualCompactionLines("turn-3", "resp_after_interrupt", "2026-11-02T10:00:00Z")...)
	s.appendLines(turnLines("turn-4")...)
	s.turn("turn-4")
	gens := s.sink.take()
	all = append(all, gens...)

	turns, compactions := byKind(t, gens)
	require.Len(t, turns, 1)
	require.Len(t, compactions, 1)
	assert.NotContains(t, compactions[0].Parents, mapper.GenerationID("acme", "turn-2"))
	assert.Equal(t, []string{compactions[0].ID}, turns[0].Parents)
	assertLinkGraph(t, all)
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
	appendLines(t, path, withSummary(manualCompactionLines("lumen", "resp_lumen", ""), "Birke notes")...)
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
	s := newSession(t, "", turnLines("birke")...)
	s.cfg.ContentCapture = agento11y.ContentCaptureModeFull
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		require.NoError(t, provider.Shutdown(context.Background()))
	})

	p := Payload{SessionID: "acme", TurnID: "birke", TranscriptPath: s.path, Prompt: "Check Nordwind"}
	UserPromptSubmit(t.Context(), io.Discard, p, s.cfg, s.logger)
	initial := "Checking Nordwind"
	p.LastAssistantMessage = &initial
	Stop(p, s.cfg, s.logger)
	first := s.sink.take()
	require.Len(t, first, 1)
	assert.Equal(t, mapper.GenerationID("acme", "birke"), first[0].ID)
	assert.Contains(t, string(first[0].Raw), initial)
	assert.Equal(t, "false", first[0].Tags["codex.stop_hook_active"])

	spans.Reset()
	PostToolUse(Payload{SessionID: "acme", TurnID: "birke", ToolName: "lumen", ToolUseID: "lumen-1"}, s.cfg, s.logger)
	s.appendLines(`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":17,"output_tokens":5,"total_tokens":22}}}}`)
	final := "Nordwind checks passed"
	p.LastAssistantMessage, p.StopHookActive = &final, true
	Stop(p, s.cfg, s.logger)
	second := s.sink.take()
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
	s := newSession(t, "clear", turnLines("birke")...)
	s.cfg.ContentCapture = agento11y.ContentCaptureModeFull
	s.appendLines(manualCompactionLines("lumen", "resp_lumen", "")...)
	s.appendLines(turnLines("nordwind")...)
	s.turn("nordwind")
	first, compact := s.take()
	require.Len(t, compact, 1)
	require.Len(t, first, 1)
	assert.Equal(t, []string{compact[0].ID}, first[0].Parents)
	s.appendLines(compactionLines("resp_again", "nordwind", "")...)
	continued := "Nordwind continued"
	Stop(Payload{SessionID: "acme", TurnID: "nordwind", StopHookActive: true, LastAssistantMessage: &continued}, s.cfg, s.logger)
	again, later := s.take()
	require.Len(t, again, 1)
	assert.Equal(t, first[0].ID, again[0].ID)
	assert.Equal(t, first[0].Parents, again[0].Parents)
	assert.Contains(t, string(again[0].Raw), continued)
	require.Len(t, later, 1)
	assert.NotEqual(t, compact[0].ID, later[0].ID)
	assert.Equal(t, []string{first[0].ID}, later[0].Parents)
	assert.Nil(t, fragment.LoadTolerant("acme", "nordwind", s.logger))
	s.turn("birke-next")
	next, repeated := s.take()
	require.Len(t, next, 1)
	assert.Empty(t, next[0].Parents)
	assert.Empty(t, repeated)
}

// A Stop hook continuation whose export fails is sent again by the next
// turn's Stop. The retry keeps the compaction parent the turn was first
// exported with, as the continuation itself would have.
func TestRetriedContinuationKeepsCompactionParent(t *testing.T) {
	s := newSession(t, "", turnLines("birke")...)
	s.appendLines(manualCompactionLines("lumen", "resp_lumen", "")...)
	s.appendLines(turnLines("nordwind")...)
	s.turn("nordwind")
	first, compact := s.take()
	require.Len(t, compact, 1)
	require.Len(t, first, 1)
	require.Equal(t, []string{compact[0].ID}, first[0].Parents)

	s.sink.failing.Store(true)
	s.continueTurn("nordwind")
	s.sink.failing.Store(false)
	pending := fragment.LoadTolerant("acme", "nordwind", s.logger)
	require.NotNil(t, pending, "a failed continuation keeps its fragment")
	require.True(t, pending.PendingRetry)
	s.sink.take()

	s.turn("birke-next")
	var retried *exportedGeneration
	for _, g := range s.sink.take() {
		if g.ID == first[0].ID {
			retried = &g
		}
	}
	require.NotNil(t, retried, "the next Stop sends the failed continuation again")
	assert.Equal(t, first[0].Parents, retried.Parents)
	assert.Nil(t, fragment.LoadTolerant("acme", "nordwind", s.logger))
}

func TestResumeDoesNotParentToUninstrumentedTurn(t *testing.T) {
	s := newSession(t, "resume",
		`{"type":"turn_context","payload":{"turn_id":"birke"}}`,
		`{"timestamp":"2026-11-01T08:00:00Z","type":"response_item","payload":{"type":"reasoning"}}`)
	s.appendLines(manualCompactionLines("lumen", "resp_lumen", "2026-11-02T09:01:00Z")...)
	s.appendLines(turnLines("nordwind")...)
	s.turn("nordwind")
	gens := s.sink.take()
	turns, compact := byKind(t, gens)
	require.Len(t, compact, 1)
	require.Len(t, turns, 1)
	assert.Equal(t, []string{compact[0].ID}, turns[0].Parents)
	assertLinkGraph(t, gens)
}

// Turn and response ids come from the rollout. A replayed one, or a turn id
// in the namespace of compaction keys, must not form a cycle or a self-parent.
func TestAdversarialIDsFormNoCycle(t *testing.T) {
	for _, tc := range []struct{ name, first, replay string }{
		{"replayed response id", "birke", "resp_lumen"},
		{"replayed turn id", "birke", "resp_birke"},
		{"turn id in the compaction key namespace", "compaction:resp_lumen", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(t, "", turnLines(tc.first)...)
			s.appendLines(manualCompactionLines("lumen", "resp_lumen", "")...)
			s.appendLines(turnLines("acme")...)
			s.turn("acme")
			if tc.replay != "" {
				s.appendLines(manualCompactionLines("nordwind", tc.replay, "")...)
				s.appendLines(turnLines(tc.first)...)
				s.turn(tc.first)
			}
			gens := s.sink.take()
			if tc.replay == "" {
				require.Len(t, gens, 2)
			}
			assertLinkGraph(t, gens)
		})
	}
}

func TestSessionEndFindsCompactionBeyondLiveBudget(t *testing.T) {
	lowerLiveBudget(t)
	lines := append([]string{`{"type":"session_meta","payload":{"id":"acme"}}`}, turnLines("birke")...)
	s := newSession(t, "resume", append(lines, fillerLines(3)...)...)
	require.Greater(t, fileSize(t, s.path), int64(liveBudget), "the rollout must pass the live budget")
	s.appendLines(manualCompactionLines("lumen", "resp_lumen", "2026-11-02T09:01:00Z")...)
	s.end()
	_, compactions := s.take()
	assert.Len(t, compactions, 1)
	assert.Equal(t, fileSize(t, s.path), s.scanOffset())
}

func TestSessionEndOutOfTimeLeavesScanResumable(t *testing.T) {
	s := newSession(t, "", turnLines("birke")...)
	s.turn("birke")
	offset := s.scanOffset()
	s.appendLines(fillerLines(2)...)
	saved := sessionEndTimeout
	// Already out of time when SessionEnd starts. A 1 ns timeout is not
	// enough: on Windows the timer can fire only after the scan is done.
	sessionEndTimeout = -time.Second
	t.Cleanup(func() { sessionEndTimeout = saved })
	s.end()
	assert.Equal(t, offset, s.scanOffset())
}

func TestStopSettlesCompactionBeforeFinalResponseIsVisible(t *testing.T) {
	s := newSession(t, "", turnLines("birke")...)
	s.turn("birke")
	all := s.sink.take()
	s.appendLines(manualCompactionLines("lumen", "resp_lumen", "")...)
	s.appendLines(turnLines("nordwind")[:2]...)
	// The final response has started but its line is still incomplete.
	appendPartial(t, s.path, `{"type":"response_item",`)
	s.turn("nordwind")
	gens := s.sink.take()
	turns, compact := byKind(t, gens)
	require.Len(t, compact, 1)
	require.Len(t, turns, 1)
	assert.Equal(t, []string{compact[0].ID}, turns[0].Parents)
	assertLinkGraph(t, append(all, gens...))
	s.appendLines(`"payload":{"type":"reasoning"}}`)
	s.appendLines(turnLines("acme")...)
	s.turn("acme")
	next := s.sink.take()
	require.Len(t, next, 1)
	assert.Empty(t, next[0].Parents)
}

func TestStopRescanAfterRolloutMoveDoesNotReplayEvictedKeys(t *testing.T) {
	s := newSession(t, "", turnLines("birke")...)
	for i := range fragment.MaxExportedCompactions + 1 {
		s.appendLines(compactionLines("resp_"+strconv.Itoa(i), "birke", "")...)
	}
	s.turn("birke")
	_, compactions := s.take()
	require.Len(t, compactions, fragment.MaxExportedCompactions+1)
	s.moveRollout(".lumen")
	s.start("resume", "")
	s.appendLines(manualCompactionLines("lumen", "resp_lumen", "")...)
	s.appendLines(turnLines("nordwind")...)
	s.turn("nordwind")
	turns, compact := s.take()
	require.Len(t, compact, 1)
	require.Len(t, turns, 1)
	assert.Equal(t, []string{compact[0].ID}, turns[0].Parents)
}

func TestCompactionSurvivesInterruptedFollowingTurn(t *testing.T) {
	for _, exit := range []bool{false, true} {
		t.Run("exit="+strconv.FormatBool(exit), func(t *testing.T) {
			s := newSession(t, "", turnLines("birke")...)
			s.turn("birke")
			s.appendLines(manualCompactionLines("lumen", "resp_lumen", "")...)
			s.appendLines(turnLines("acme")...)
			UserPromptSubmit(t.Context(), io.Discard, Payload{SessionID: "acme", TurnID: "acme"}, s.cfg, s.logger)
			s.appendLines(`{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"acme","reason":"interrupted"}}`)
			if exit {
				s.end()
				s.start("resume", "")
			}
			s.appendLines(turnLines("nordwind")...)
			s.turn("nordwind")
			gens := s.sink.take()
			turns, compact := byKind(t, gens)
			require.Len(t, turns, 2)
			require.Len(t, compact, 1)
			assert.Equal(t, []string{compact[0].ID}, turns[1].Parents)
			assertLinkGraph(t, gens)
		})
	}
}

func TestMetadataOnlyPostCompactCannotExportSummaryAfterModeChange(t *testing.T) {
	s := newSession(t, "", turnLines("birke")...)
	s.turn("birke")
	s.appendLines(withSummary(manualCompactionLines("lumen", "resp_lumen", ""), "Nordwind notes")...)
	s.postCompact("lumen", "manual")
	s.cfg.ContentCapture = agento11y.ContentCaptureModeFull
	s.end()
	_, compact := s.take()
	require.Len(t, compact, 1)
	assert.NotContains(t, string(compact[0].Raw), "Nordwind notes")
	raw, err := os.ReadFile(fragment.SessionFilePath("acme"))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "Nordwind notes")
}

func TestSessionEndUsesLatestRolloutPath(t *testing.T) {
	for _, source := range []string{"Stop", "PostCompact"} {
		t.Run(source, func(t *testing.T) {
			s := newSession(t, "", turnLines("birke")...)
			if source == "Stop" {
				s.moveRollout(".nordwind")
				s.turn("birke")
			} else {
				s.turn("birke")
				s.moveRollout(".nordwind")
			}
			s.appendLines(manualCompactionLines("lumen", "resp_lumen", "")...)
			if source == "PostCompact" {
				s.postCompact("lumen", "manual")
			}
			SessionEnd(Payload{SessionID: "acme"}, s.cfg, s.logger)
			_, compactions := s.take()
			assert.Len(t, compactions, 1)
		})
	}
}
