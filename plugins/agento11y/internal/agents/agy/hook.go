package agy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"

	"strconv"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/tags"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/useragent"
)

type hookEvent struct {
	StepIndex    int      `json:"stepIdx"`
	Tool         toolCall `json:"toolCall"`
	Error        string   `json:"error"`
	Event        string   `json:"hookEventName"`
	Conversation string   `json:"conversationId"`
	Transcript   string   `json:"transcriptPath"`
	Prompt       string   `json:"lastUserInput"`
	CWD          string   `json:"cwd"`
	Reason       string   `json:"terminationReason"`
}

type step struct {
	Index   int        `json:"step_index"`
	Type    string     `json:"type"`
	Model   string     `json:"model"`
	Created time.Time  `json:"created_at"`
	Content string     `json:"content"`
	Fresh   int64      `json:"input_tokens"`
	Cached  int64      `json:"cache_read_tokens"`
	Output  int64      `json:"output_tokens"`
	Calls   []toolCall `json:"tool_calls"`
}
type toolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Args      json.RawMessage `json:"args"`
	execution *execution
}

// The Stop transcript contains the whole conversation. Only emit model calls
// following the last user message, including when the user resumes a session.
func latestCalls(r io.Reader, observed map[int]execution) ([]step, error) {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	var calls []step
	active := false
	for scan.Scan() {
		var item step
		if err := json.Unmarshal(scan.Bytes(), &item); err != nil {
			return nil, err
		}
		switch item.Type {
		case "USER_INPUT":
			active = true
			calls = nil
		case "PLANNER_RESPONSE":
			if active && item.Model != "" && !item.Created.IsZero() {
				calls = append(calls, item)
			}
		default:
			if rec, ok := observed[item.Index]; ok && len(calls) > 0 {
				attachExecution(calls[len(calls)-1].Calls, rec, item)
			}
		}
	}
	return calls, scan.Err()
}

func Hook(ctx context.Context, stdin io.Reader, stdout io.Writer, logger *log.Logger) error {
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
	if event.Event == "PostToolUse" {
		if err := rememberTool(event); err != nil {
			logger.Printf("agy: capture tool: %v", err)
		}
		return nil
	}
	if event.Event != "Stop" || event.Transcript == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	if err := capture(ctx, event, logger); err != nil {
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
	return updateSession(e.Conversation, func(state *session, path string) error {
		calls, err := latestCalls(f, state.Tools)
		if err != nil || len(calls) == 0 {
			return err
		}
		if calls[len(calls)-1].Index <= state.Last {
			return nil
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
			defer func() { _ = providers.Shutdown(ctx) }()
		}
		client, err := emit.NewClient(emit.ClientOptions{
			InstrumentationName: "agento11y.agy", ContentCapture: mode, Providers: providers,
			Logger: logger, UserAgent: useragent.For("agy"), Tags: autotag.FromEnv(autotag.Inputs{Cwd: e.CWD}, logger),
		})
		if err != nil {
			return err
		}
		defer func() { _ = client.Shutdown(ctx) }()
		for i, s := range calls {
			if s.Index <= state.Last {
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
			state.Last = s.Index
			for idx := range state.Tools {
				if i+1 == len(calls) || idx < calls[i+1].Index {
					delete(state.Tools, idx)
				}
			}
			if err := fragmentstore.WriteJSON(path, state); err != nil {
				return err
			}
		}
		return nil
	})
}

func mapStep(e hookEvent, s step, first bool, end time.Time, reason string, mode agento11y.ContentCaptureMode, redactPrompt bool) (agento11y.GenerationStart, agento11y.Generation) {
	provider := mapperutil.InferProvider(s.Model)
	if provider == "" {
		provider = "unknown"
	}
	version := envconfig.ResolveAgentVersion("")
	start := agento11y.GenerationStart{
		ID:             mapperutil.DeterministicID("agy", e.Conversation, strconv.Itoa(s.Index)),
		ConversationID: e.Conversation, AgentName: envconfig.ResolveAgentName("agy"), AgentVersion: version, EffectiveVersion: version,
		Model: agento11y.ModelRef{Provider: provider, Name: s.Model}, Mode: agento11y.GenerationModeSync,
		OperationName: "generateText", StartedAt: s.Created, ContentCapture: mode,
		Tags: tags.Build(tags.BuiltinInputs{Entrypoint: "agy", Cwd: e.CWD}),
	}
	gen := agento11y.Generation{CompletedAt: end, StopReason: reason, Usage: agento11y.TokenUsage{
		InputTokens: s.Fresh + s.Cached, CacheReadInputTokens: s.Cached, OutputTokens: s.Output,
		InputSemantics: agento11y.TokenInputSemanticsInclusive,
	}}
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
