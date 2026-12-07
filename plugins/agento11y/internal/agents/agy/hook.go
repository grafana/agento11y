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
	"path/filepath"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/agy/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/tags"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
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

// The Stop transcript contains the whole conversation. Only emit model calls
// following the last user message, including when the user resumes a session.
func latestCalls(r io.Reader, observed map[int]execution) ([]step, string, error) {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	var calls []step
	var prompt string
	active := false
	for scan.Scan() {
		if len(bytes.TrimSpace(scan.Bytes())) == 0 {
			continue
		}
		var item step
		if err := json.Unmarshal(scan.Bytes(), &item); err != nil {
			return nil, "", err
		}
		switch item.Type {
		case "USER_INPUT":
			active = true
			calls = nil
			prompt = transcript.UserRequest(item.Content)
		case "PLANNER_RESPONSE":
			if active && strings.TrimSpace(item.Model) != "" && !item.Created.IsZero() {
				calls = append(calls, item)
			}
		default:
			if rec, ok := observed[item.Index]; ok && len(calls) > 0 {
				attachExecution(calls[len(calls)-1].Calls, rec, item)
			}
		}
	}
	return calls, prompt, scan.Err()
}

func Hook(ctx context.Context, stdin io.Reader, stdout io.Writer, logger *log.Logger) error {
	return hook(ctx, stdin, stdout, logger, cliSurface)
}

func DesktopHook(ctx context.Context, stdin io.Reader, stdout io.Writer, logger *log.Logger) error {
	return hook(ctx, stdin, stdout, logger, desktopSurface)
}

func hook(ctx context.Context, stdin io.Reader, stdout io.Writer, logger *log.Logger, client surface) error {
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
	detected := eventSurface(event.Transcript, event.Artifacts)
	if detected != client && !(client == cliSurface && detected == "") {
		return nil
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
	if strings.HasPrefix(event.Transcript, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		event.Transcript = filepath.Join(home, event.Transcript[2:])
	}
	// Serialize Stop exports without blocking PostToolUse from recording results.
	if err := fragmentstore.WithFileLock(event.statePath()+".capture", func() error {
		ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
		defer cancel()
		return capture(ctx, event, logger)
	}); err != nil {
		logger.Printf("agy: capture: %v", err)
	}
	return nil
}

func capture(ctx context.Context, e hookEvent, logger *log.Logger) error {
	f, err := os.Open(e.Transcript)
	if err != nil {
		return err
	}
	defer f.Close()
	// The lock is held only to read a snapshot and to record each confirmed
	// step. Exporting under it would block PostToolUse in other processes,
	// which wait 2s, and a killed export would leave the lock behind.
	var snap session
	if err := updateSession(e.statePath(), func(state *session, _ string) error {
		snap = *state
		return nil
	}); err != nil {
		return err
	}
	calls, prompt, err := latestCalls(f, snap.Tools)
	if err != nil || len(calls) == 0 {
		return err
	}
	if calls[len(calls)-1].Index <= snap.Last {
		return nil
	}
	if e.Prompt == "" {
		e.Prompt = prompt
	}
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
	for i, s := range calls {
		if s.Index <= snap.Last {
			continue
		}
		end := time.Now().UTC()
		reason := e.Reason
		if i+1 < len(calls) {
			end = calls[i+1].Created
			reason = ""
		}
		start, gen := mapStep(e, s, i == 0, end, reason, mode, envconfig.ResolveRedactInput(logger))
		if i > 0 {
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
