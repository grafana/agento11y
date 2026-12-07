package agy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/agy/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/tags"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/filelock"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/useragent"
)

type hookEvent struct {
	Model        string   `json:"modelName"`
	Invocation   int      `json:"invocationNum"`
	StepIndex    int      `json:"stepIdx"`
	Tool         toolCall `json:"toolCall"`
	Error        string   `json:"error"`
	Event        string   `json:"hookEventName"`
	Conversation string   `json:"conversationId"`
	Transcript   string   `json:"transcriptPath"`
	Artifacts    string   `json:"artifactDirectoryPath"`
	FullyIdle    *bool    `json:"fullyIdle"`
	surface      surface
	Prompt       string `json:"lastUserInput"`
	CWD          string `json:"cwd"`
	Reason       string `json:"terminationReason"`
}

type step = transcript.Step[toolCall]
type toolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Args      json.RawMessage `json:"args"`
	execution *execution
}

// invocation is one model call with the turn context its export needs.
type invocation struct {
	step
	turn   int       // user messages up to and including this call's turn
	first  bool      // first call after the user message
	prompt string    // the turn's user request, set on the first call
	ended  time.Time // latest step timestamp before the next call or user message
}

// transcriptCalls reads every model call that follows a user message. The
// Stop transcript contains the whole conversation, so capture picks the
// calls to export from its checkpoint.
func transcriptCalls(r io.Reader, observed map[int]execution) ([]invocation, error) {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	var calls []invocation
	var prompt string
	turn := 0
	// current is the latest call, which may not be exported, so a tool step
	// never attaches to an earlier call.
	var current *invocation
	for scan.Scan() {
		if len(bytes.TrimSpace(scan.Bytes())) == 0 {
			continue
		}
		var item step
		if err := json.Unmarshal(scan.Bytes(), &item); err != nil {
			return nil, err
		}
		switch item.Type {
		case "USER_INPUT":
			turn++
			prompt = transcript.UserRequest(item.Content)
			current = nil
		case "PLANNER_RESPONSE":
			// A call that cannot be exported keeps the previous one as the
			// owner of later tool steps, as before.
			if turn == 0 || strings.TrimSpace(item.Model) == "" || item.Created.IsZero() {
				continue
			}
			first := len(calls) == 0 || calls[len(calls)-1].turn != turn
			call := invocation{step: item, turn: turn, first: first, ended: item.Created}
			if first {
				call.prompt = prompt
			}
			calls = append(calls, call)
			current = &calls[len(calls)-1]
		default:
			if current == nil {
				continue
			}
			if item.Created.After(current.ended) {
				current.ended = item.Created
			}
			if rec, ok := observed[item.Index]; ok {
				attachExecution(current.Calls, rec, item)
			}
		}
	}
	return calls, scan.Err()
}

// pendingFrom returns the index of the first call capture may export. With
// a checkpoint, that is the oldest call, and capture skips the ones the
// checkpoint covers. A Stop that failed or was skipped is then sent by the
// next one, as the Claude Code hook resends from its saved offset. Without a
// checkpoint, for example for a resumed session whose state was cleaned up,
// only the latest turn is sent, not the whole history.
func pendingFrom(calls []invocation, last int) int {
	if last >= 0 || len(calls) == 0 {
		return 0
	}
	latest := calls[len(calls)-1].turn
	for i, call := range calls {
		if call.turn == latest {
			return i
		}
	}
	return 0
}

// Hook handles capture events from the personal hook group, for both the
// CLI and the desktop app.
func Hook(ctx context.Context, stdin io.Reader, stdout io.Writer, logger *log.Logger) error {
	return hook(ctx, stdin, stdout, logger)
}

// WorkspaceHook handles capture events from a workspace group that an
// earlier release installed. While the personal group is installed, the
// host runs it for the same events, so this one does nothing.
func WorkspaceHook(ctx context.Context, stdin io.Reader, stdout io.Writer, logger *log.Logger) error {
	if personalInstalled() {
		_, _ = io.WriteString(stdout, "{}\n")
		return nil
	}
	return hook(ctx, stdin, stdout, logger)
}

func hook(ctx context.Context, stdin io.Reader, stdout io.Writer, logger *log.Logger) error {
	// An empty JSON object leaves the host's stop decision alone.
	defer func() { _, _ = io.WriteString(stdout, "{}\n") }()
	var event hookEvent
	if err := json.NewDecoder(io.LimitReader(stdin, 8<<20)).Decode(&event); err != nil {
		logger.Print("agy: invalid hook JSON")
		return nil
	}
	if event.Conversation == "" {
		return nil
	}
	// The data paths name the client. The CLI sends them under
	// antigravity-cli; an event without them is treated as the CLI's, as
	// before desktop capture existed. IDE sessions are not captured.
	client := eventSurface(event.Transcript, event.Artifacts)
	switch client {
	case ideSurface:
		return nil
	case "":
		client = cliSurface
	case cliSurface, desktopSurface:
	}
	event.surface = client
	if event.Event == "PostToolUse" {
		if err := rememberTool(event); err != nil {
			logger.Printf("agy: capture tool: %v", err)
		}
		return nil
	}
	if event.Event != "Stop" || event.Transcript == "" {
		return nil
	}
	if client == desktopSurface && (eventSurface(event.Transcript) != desktopSurface || (event.FullyIdle != nil && !*event.FullyIdle)) {
		return nil
	}
	// Without a home directory the path stays as sent, and opening it fails
	// in capture, which logs the error like every other capture failure.
	if home, err := os.UserHomeDir(); err == nil {
		event.Transcript = expandHome(event.Transcript, home)
	}
	// The 22 seconds cover waiting for a concurrent Stop and this export.
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	if err := captureExclusive(ctx, event, logger); err != nil {
		logger.Printf("agy: capture: %v", err)
	}
	return nil
}

// captureExclusive serialises Stop exports for one conversation, so two Stop
// hooks do not send the same calls. The lock is separate from the session
// lock, so PostToolUse can still record results during an export. The
// kernel releases it if the host kills this process. A Stop that gives up
// waiting loses nothing: the next one exports from the checkpoint.
func captureExclusive(ctx context.Context, e hookEvent, logger *log.Logger) error {
	lock, err := filelock.AcquireContext(ctx, e.statePath()+".capture.lock")
	if err != nil {
		return fmt.Errorf("wait for concurrent export: %w", err)
	}
	defer lock.Release()
	return capture(ctx, e, logger)
}

func capture(ctx context.Context, e hookEvent, logger *log.Logger) error {
	f, err := os.Open(e.Transcript)
	if err != nil {
		return err
	}
	defer f.Close()
	// The session lock is held only to read a snapshot and to record each
	// confirmed step. Exporting under it would block PostToolUse in other
	// processes, which wait 2s, and a killed export would leave the lock
	// behind. captureExclusive holds a kernel lock for the export instead.
	var snap session
	if err := updateSession(e.statePath(), func(state *session, _ string) error {
		snap = *state
		return nil
	}); err != nil {
		return err
	}
	calls, err := transcriptCalls(f, snap.Tools)
	if err != nil || len(calls) == 0 {
		return err
	}
	if calls[len(calls)-1].Index <= snap.Last {
		return nil
	}
	from := pendingFrom(calls, snap.Last)
	latestTurn := calls[len(calls)-1].turn
	mode := envconfig.ResolveContentMode(logger)
	protocol, err := envconfig.ResolveGenerationTransport()
	if err != nil {
		return err
	}
	if protocol == agento11y.GenerationExportProtocolHTTP {
		envconfig.ApplyLocalAuthPlaceholders()
		if !dotenv.HasCredentials() {
			return errors.New("capture not configured; run agento11y login")
		}
	}
	providers := emit.SetupOTel(ctx, e.Conversation, logger)
	if providers != nil {
		defer shutdown(providers.Shutdown)
	}
	client, err := emit.NewClient(emit.ClientOptions{
		InstrumentationName: "agento11y.agy", ContentCapture: mode, Providers: providers,
		Logger: logger, UserAgent: useragent.For("agy"), Tags: autotag.FromEnv(autotag.Inputs{Cwd: e.CWD}, logger),
	})
	if err != nil {
		return err
	}
	defer shutdown(client.Shutdown)
	dest := history.AgyLiveDestination()
	for i := from; i < len(calls); i++ {
		call := calls[i]
		s := call.step
		if s.Index <= snap.Last {
			continue
		}
		end, reason := time.Now().UTC(), e.Reason
		switch {
		case i+1 < len(calls) && calls[i+1].turn == call.turn:
			end, reason = calls[i+1].Created, ""
		case i+1 < len(calls):
			// The next user message says nothing about when this call
			// ended, which can be hours earlier.
			end, reason = call.ended, ""
		}
		turnEvent := e
		if call.turn != latestTurn || turnEvent.Prompt == "" {
			turnEvent.Prompt = call.prompt
		}
		start, gen := mapStep(turnEvent, s, call.first, end, reason, mode, envconfig.ResolveRedactInput(logger))
		if !call.first && i > 0 {
			gen.Input = toolResults(calls[i-1].Calls, mode)
		}
		var callErr error
		if reason == "ERROR" {
			callErr = errors.New("Antigravity turn failed")
		}
		if err := emit.Record(ctx, client, start, gen, callErr, func(parent context.Context) { emitExecutions(parent, client, start, s.Calls, mode) }); err != nil {
			return err
		}
		if err := client.Flush(ctx); err != nil {
			return err
		}
		last := i+1 == len(calls)
		if err := updateSession(e.statePath(), func(state *session, path string) error {
			state.Last = max(state.Last, s.Index)
			if state.Exported == nil {
				state.Exported = map[string]map[int]bool{}
			}
			if state.Exported[dest] == nil {
				state.Exported[dest] = map[int]bool{}
			}
			state.Exported[dest][s.Index] = true
			// Keep this step's tool results until the next step, whose input
			// they are, is confirmed. Records written since the snapshot
			// belong to a later turn and stay.
			for idx := range snap.Tools {
				if last || idx < s.Index {
					delete(state.Tools, idx)
				}
			}
			return fragmentstore.WriteJSON(path, state)
		}); err != nil {
			return err
		}
	}
	return nil
}

// shutdown gets its own deadline, so an export that used up the hook's
// deadline still flushes the spans and metrics of confirmed steps. 22s of
// export plus two 3s shutdowns stays inside the 30 second hook timeout.
func shutdown(fn func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = fn(ctx)
}

func mapStep(e hookEvent, s step, first bool, end time.Time, reason string, mode agento11y.ContentCaptureMode, redactPrompt bool) (agento11y.GenerationStart, agento11y.Generation) {
	version := envconfig.ResolveAgentVersion("")
	builtInTags := tags.Build(tags.BuiltinInputs{Entrypoint: "agy", Cwd: e.CWD, ContentCapture: mode})
	if e.surface != "" {
		builtInTags["agy.surface"] = string(e.surface)
	}
	start := agento11y.GenerationStart{
		ID:             e.generationID(s.Index),
		ConversationID: e.Conversation, AgentName: envconfig.ResolveAgentName("agy"), AgentVersion: version, EffectiveVersion: version,
		Model: s.ModelRef(), Mode: agento11y.GenerationModeSync,
		OperationName: "generateText", StartedAt: s.Created, ContentCapture: mode,
		Tags: builtInTags,
	}
	if end.Before(s.Created) {
		end = s.Created
	}
	gen := agento11y.Generation{ResponseModel: strings.TrimSpace(s.Model), CompletedAt: end, StopReason: reason, Usage: s.Usage()}
	payload := mapperutil.NormalizePayloadContentMode(mode)
	r := redact.New()
	if first && payload != agento11y.ContentCaptureModeMetadataOnly && e.Prompt != "" {
		prompt := e.Prompt
		if redactPrompt {
			prompt = r.Prompt(prompt)
		}
		gen.Input = []agento11y.Message{agento11y.UserTextMessage(prompt)}
	}
	var parts []agento11y.Part
	if payload != agento11y.ContentCaptureModeMetadataOnly && s.Content != "" {
		parts = append(parts, agento11y.TextPart(r.AssistantText(s.Content)))
	}
	for i, call := range s.Calls {
		// A nameless call fails validation and would drop the whole turn.
		if strings.TrimSpace(call.Name) == "" {
			continue
		}
		tc := agento11y.ToolCall{ID: fmt.Sprintf("%s-tool-%d", start.ID, i+1), Name: call.Name}
		if call.execution != nil {
			tc.ID = call.execution.ID
		}
		if payload == agento11y.ContentCaptureModeFull {
			tc.InputJSON = mapperutil.BoundJSON(r.ToolPayloadJSON(call.Args), mapperutil.MaxToolInputBytes)
		}
		parts = append(parts, agento11y.ToolCallPart(tc))
	}
	if len(parts) > 0 {
		gen.Output = []agento11y.Message{{Role: agento11y.RoleAssistant, Parts: parts}}
	}
	return start, gen
}
