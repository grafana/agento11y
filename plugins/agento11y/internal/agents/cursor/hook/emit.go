package hook

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/otel"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/useragent"
)

// otelInstrumentationName is the OTel instrumentation scope name attached
// to every span and metric this agent emits. It was "sigil-cursor" before
// the agent plugins consolidated into one binary, then "agento11y.cursor"
// until Cursor was renamed Grok Build. Dashboards that filter on the scope
// need to update to "agento11y.grok-build".
const otelInstrumentationName = "agento11y.grok-build"

// setupOTelIfConfigured builds OTel providers when an OTLP endpoint is set
// (SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT or OTEL_EXPORTER_OTLP_ENDPOINT). The OTel
// SDK reads transport env vars (endpoint, headers, insecure, protocol)
// natively; the plugin only provides convenience auth-header injection from
// SIGIL_AUTH_*.
func setupOTelIfConfigured(ctx context.Context, instanceID string, logger *log.Logger) *otel.Providers {
	return emit.SetupOTel(ctx, instanceID, logger)
}

// Cursor leaves the SDK logger unset to keep hook output silent.
//
// The auto-tag inputs are the first workspace root and the configured user ID
// or, if unset, the signed-in user's email.
// The resolved identity also supplies the client's default user ID.
// Cursor sends workspace roots and email on sessionStart, and the stop and sessionEnd payloads
// that emit telemetry carry neither, so the session
// sessionStart saved is the primary source and the live payload is the
// fallback for a conversation whose session file was never written. A payload
// with no email, as headless sessions send, falls back to the app's signed-in
// account.
func buildClient(p Payload, session *fragment.Session, cfg config.Config, providers *otel.Providers, logger *log.Logger) (*agento11y.Client, error) {
	return emit.NewClient(clientOptions(p, session, cfg, providers, logger))
}

// buildClientWithoutMetrics builds the client sessionEnd sends a generation
// through when an earlier hook already delivered its metrics.
func buildClientWithoutMetrics(p Payload, session *fragment.Session, cfg config.Config, providers *otel.Providers, logger *log.Logger) (*agento11y.Client, error) {
	opts := clientOptions(p, session, cfg, providers, logger)
	opts.WithoutMetrics = true
	return emit.NewClient(opts)
}

func clientOptions(p Payload, session *fragment.Session, cfg config.Config, providers *otel.Providers, logger *log.Logger) emit.ClientOptions {
	userID := strings.TrimSpace(cfg.UserIDOverride)
	if userID == "" {
		userID = autoTagUserEmail(p, session)
	}
	return emit.ClientOptions{
		InstrumentationName: otelInstrumentationName,
		ContentCapture:      cfg.ContentCapture,
		Providers:           providers,
		UserAgent:           useragent.For(mapper.AgentName),
		UserID:              userID,
		Tags: autotag.FromEnv(autotag.Inputs{
			Cwd:    autoTagWorkspaceRoot(p, session),
			UserID: userID,
		}, logger),
	}
}

// recordedFragment is a fragment this hook recorded, and when its recorder
// ended, which is when its metrics were recorded.
type recordedFragment struct {
	frag *fragment.Fragment
	at   time.Time
}

// rememberDeliveredMetrics notes on fragments kept for a retry that their
// metrics were delivered, so sessionEnd does not count those turns again. A
// fragment counts as delivered when an export collected after its record
// reached the collector, even if a later export failed. Otherwise nothing is
// noted and the retry records its metrics.
func rememberDeliveredMetrics(providers *otel.Providers, recorded []recordedFragment, logger *log.Logger) {
	// Without OTel providers no metrics were recorded.
	if len(recorded) == 0 || providers == nil {
		return
	}
	_ = providers.FlushMetrics()
	deliveredAt := providers.MetricsDeliveredAt()
	for _, r := range recorded {
		if r.frag.MetricsRecorded || r.at.After(deliveredAt) {
			continue
		}
		r.frag.MetricsRecorded = true
		if err := fragment.Save(r.frag); err != nil {
			logger.Printf("save recorded metrics gen=%s: %v", r.frag.GenerationID, err)
		}
	}
}

func autoTagWorkspaceRoot(p Payload, session *fragment.Session) string {
	if session != nil {
		if root := firstWorkspaceRoot(session.WorkspaceRoots); root != "" {
			return root
		}
	}
	return firstWorkspaceRoot(p.WorkspaceRoots)
}

func autoTagUserEmail(p Payload, session *fragment.Session) string {
	if session != nil {
		if email := strings.TrimSpace(session.UserEmail); email != "" {
			return email
		}
	}
	return payloadUserEmail(p)
}

func firstWorkspaceRoot(roots []string) string {
	for _, root := range roots {
		if root != "" {
			return root
		}
	}
	return ""
}

// emitGeneration pushes one mapped Generation through the SDK: starts the
// generation span, sets the result, sets a call error if the stop status was
// "error", emits per-tool execute_tool spans, then ends the recorder.
//
// Flushing/shutdown is the caller's responsibility — sessionEnd batches
// multiple generations through one client.
func emitGeneration(ctx context.Context, client *agento11y.Client, frag *fragment.Fragment, mapped mapper.Mapped, logger *log.Logger) error {
	return emit.Record(ctx, client, mapped.Start, mapped.Generation, mapped.CallError, func(genCtx context.Context) {
		emitToolSpans(genCtx, client, frag, mapped.Generation, logger)
	})
}

// emitToolSpans creates one execute_tool span per tool invocation in the
// fragment. Each span is anchored at the tool's own postToolUse timestamp so
// spans interleave on the generation timeline in wall-clock order (CALL→TOOL
// →CALL→TOOL) rather than collapsing onto the generation's completed_at.
//
// Tool argument/result content goes through the shared redactor before it
// reaches the span, mirroring codex. This is a second boundary: the mapper
// redacts the generation export, and the span carries its own copy of the
// same bytes. t.ErrorMessage needs no pass here — postToolUse already
// redacted it, the same split codex uses. Capture-mode clamping happens at
// the fragment-write boundary (postToolUse drops bytes for any mode other
// than `full`), so by the time we emit, t.ToolInput/Output and t.ErrorMessage
// are already empty in metadata_only / no_tool_content. The SDK additionally
// honors Generation.ContentCapture when serializing the span.
func emitToolSpans(ctx context.Context, client *agento11y.Client, frag *fragment.Fragment, gen agento11y.Generation, logger *log.Logger) {
	red := redact.New()
	for i := range frag.Tools {
		t := &frag.Tools[i]
		if t.ToolName == "" {
			continue
		}
		startedAt, completedAt := emit.ToolSpanWindow(t.CompletedAt, t.DurationMs, gen.CompletedAt)
		_, toolRec := client.StartToolExecution(ctx, agento11y.ToolExecutionStart{
			ToolName:        t.ToolName,
			ToolCallID:      t.ToolUseID,
			ToolType:        "function",
			ConversationID:  gen.ConversationID,
			AgentName:       gen.AgentName,
			AgentVersion:    gen.AgentVersion,
			RequestModel:    gen.Model.Name,
			RequestProvider: gen.Model.Provider,
			StartedAt:       startedAt,
		})

		end := agento11y.ToolExecutionEnd{CompletedAt: completedAt}
		end.Arguments = red.ToolPayloadText(t.ToolInput)
		end.Result = red.ToolPayloadText(t.ToolOutput)
		if t.Status == "error" {
			toolRec.SetExecError(emit.ToolError(t.ErrorMessage))
		}
		toolRec.SetResult(end)
		toolRec.End()
		if err := toolRec.Err(); err != nil {
			logger.Printf("tool span enqueue: %v", err)
		}
	}
}
