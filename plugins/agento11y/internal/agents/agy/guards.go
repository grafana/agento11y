package agy

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"strings"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/guard"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
)

// maxGuardTimeout leaves the process time to answer within the 30 second
// Antigravity hook timeout.
const maxGuardTimeout = 28 * time.Second

// guardTimeout gives the guard request its configured timeout plus time to
// connect, as the other hook-based hosts do.
func guardTimeout(cfg envconfig.GuardsConfig) time.Duration {
	return min(time.Duration(cfg.TimeoutMs)*time.Millisecond+500*time.Millisecond, maxGuardTimeout)
}

// WorkspaceGuard handles guard events from the legacy workspace group.
func WorkspaceGuard(ctx context.Context, event string, stdin io.Reader, out io.Writer, logger *log.Logger) error {
	return guardHook(ctx, workspaceGuard, event, stdin, out, logger)
}

// Guard handles guard events from the global group.
func Guard(ctx context.Context, event string, stdin io.Reader, out io.Writer, logger *log.Logger) error {
	return guardHook(ctx, globalGuard, event, stdin, out, logger)
}

func guardHook(ctx context.Context, source guardSource, event string, stdin io.Reader, out io.Writer, logger *log.Logger) error {
	cfg := envconfig.ResolveGuards(logger)
	if !cfg.Enabled {
		return nil
	}
	var e hookEvent
	raw, err := io.ReadAll(io.LimitReader(stdin, (8<<20)+1))
	if err != nil || len(raw) > 8<<20 || json.Unmarshal(raw, &e) != nil || e.Event != event {
		if cfg.FailOpen {
			return nil
		}
		return deny(out, event, "agento11y could not read the Antigravity guard event")
	}
	// Guards apply to every Antigravity client that runs the hook group,
	// whatever its data paths say.
	if event == "PreInvocation" && e.Invocation != 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, maxGuardTimeout)
	defer cancel()
	timeout := guardTimeout(cfg)
	evaluate := func() error {
		guardCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return evaluateGuard(guardCtx, e, cfg, out, logger)
	}
	if !e.identifiedGuardEvent() {
		return evaluate()
	}
	// Give the first hook time to evaluate and record its verdict. A
	// coordination failure still runs the guard with its own request timeout
	// inside the overall hook deadline.
	waitCtx, stopWaiting := context.WithTimeout(ctx, timeout+2*guardReceiptLockTimeout)
	defer stopWaiting()
	return guardOnce(waitCtx, source, raw, logger, evaluate)
}

func evaluateGuard(ctx context.Context, e hookEvent, cfg envconfig.GuardsConfig, out io.Writer, logger *log.Logger) error {
	event := e.Event
	name, version := envconfig.ResolveAgentName("agy"), envconfig.ResolveAgentVersion("")
	provider := mapperutil.InferProvider(e.Model)
	if event == "PreInvocation" {
		r := guard.EvaluatePrompt(ctx, cfg, guard.PromptInput{
			AgentName: name, AgentVersion: version, ModelProvider: provider, ModelName: e.Model,
			ConversationID: e.Conversation, Prompt: e.Prompt,
		}, logger)
		if r.Changed {
			return deny(out, event, "Antigravity cannot replace a submitted prompt with the guard's redacted text")
		}
		if r.Blocked() {
			return deny(out, event, r.Reason)
		}
		return nil
	}
	if strings.TrimSpace(e.Tool.Name) == "" && !cfg.FailOpen {
		return deny(out, event, "agento11y received a tool call without a name")
	}
	// The shared shell guard packs evaluate the command field. Antigravity
	// calls that field CommandLine; restore its native spelling on rewrite.
	args := e.Tool.Args
	var original map[string]json.RawMessage
	shell := false
	if e.Tool.Name == "run_command" && json.Unmarshal(args, &original) == nil && original["CommandLine"] != nil {
		if _, exists := original["command"]; exists {
			return deny(out, event, "Ambiguous Antigravity command arguments")
		}
		original["command"] = original["CommandLine"]
		delete(original, "CommandLine")
		normalized, err := json.Marshal(original)
		if err != nil {
			return err
		}
		args = normalized
		shell = true
	}
	r := guard.EvaluateToolCall(ctx, cfg, guard.ToolCallInput{
		AgentName: name, AgentVersion: version, ModelProvider: provider, ModelName: e.Model,
		ConversationID: e.Conversation, ToolName: e.Tool.Name, ToolCallID: e.Tool.ID, ToolInputJSON: args,
	}, logger)
	if r.Blocked() {
		return deny(out, event, r.Reason)
	}
	if len(r.UpdatedInputJSON) == 0 {
		return nil
	}
	// Antigravity shallow-merges overwrite. A removed key would silently
	// retain its original value, so that transform cannot safely execute.
	var before, after map[string]json.RawMessage
	if json.Unmarshal(args, &before) != nil || json.Unmarshal(r.UpdatedInputJSON, &after) != nil || after == nil {
		return deny(out, event, "Antigravity cannot apply this tool argument transform")
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			return deny(out, event, "Antigravity cannot remove a tool argument required by this guard transform")
		}
	}
	if shell {
		after["CommandLine"] = after["command"]
		delete(after, "command")
	}
	return json.NewEncoder(out).Encode(map[string]any{"decision": "ask", "overwrite": after})
}
func deny(out io.Writer, event, reason string) error {
	if event == "PreInvocation" {
		return json.NewEncoder(out).Encode(map[string]any{"terminationBehavior": "terminate", "injectSteps": []any{map[string]any{"errorMessage": map[string]string{"userMessage": reason}}}})
	}
	return json.NewEncoder(out).Encode(map[string]string{"decision": "deny", "reason": reason})
}
