package agento11y

import (
	"context"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	agentRunOperation = "invoke_agent"
	// agentRunErrorType is the error.type of a failed run. The error message is
	// never recorded: it can carry the user's input or the model's answer.
	agentRunErrorType = "agent_run_error"
	// spanAttrAgentRunPausedDuration is the time, in seconds, a run was paused
	// waiting for a person. Agent Observability leaves it out of the run's
	// active duration.
	spanAttrAgentRunPausedDuration = "agento11y.agent_run.paused_duration"
)

// AgentRunStart seeds an agent run span.
//
// An agent run is the work an agent does for one input: from its first model
// call to its final answer, with the tool calls between. Blank fields are read
// from the context (WithAgentName, WithAgentVersion, WithConversationID), then
// from the client configuration, like a generation.
type AgentRunStart struct {
	AgentName      string
	AgentVersion   string
	ConversationID string
	StartedAt      time.Time
}

// AgentRunRecorder ends an agent run span. Its methods are safe on a nil or
// no-op recorder.
type AgentRunRecorder struct {
	client *Client
	span   trace.Span

	mu     sync.Mutex
	runErr error
	paused time.Duration
	ended  bool
}

// StartAgentRun starts an invoke_agent span for one agent run and returns a
// context for the run's model calls and tool executions.
//
// The returned context carries the run span and the run's agent name, agent
// version, and conversation ID, so generations and tool executions started
// with it are children of the run and inherit its identity.
//
// The span carries no provider, model, or content. Agent Observability does
// not store it as a generation: it records the run's duration as
// agento11y_agent_invocation_duration_seconds. The span sets
// agento11y.record=true, so Grafana Cloud forwards it to Agent Observability.
//
// If the client is nil a no-op recorder is returned.
func (c *Client) StartAgentRun(ctx context.Context, start AgentRunStart) (context.Context, *AgentRunRecorder) {
	if c == nil {
		return ctx, &AgentRunRecorder{}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	seed := AgentRunStart{
		AgentName:      strings.TrimSpace(start.AgentName),
		AgentVersion:   strings.TrimSpace(start.AgentVersion),
		ConversationID: strings.TrimSpace(start.ConversationID),
		StartedAt:      start.StartedAt,
	}
	if seed.AgentName == "" {
		if name, ok := AgentNameFromContext(ctx); ok {
			seed.AgentName = strings.TrimSpace(name)
		}
	}
	if seed.AgentName == "" {
		seed.AgentName = strings.TrimSpace(c.config.AgentName)
	}
	if seed.AgentVersion == "" {
		if version, ok := AgentVersionFromContext(ctx); ok {
			seed.AgentVersion = strings.TrimSpace(version)
		}
	}
	if seed.AgentVersion == "" {
		seed.AgentVersion = strings.TrimSpace(c.config.AgentVersion)
	}
	if seed.ConversationID == "" {
		if id, ok := ConversationIDFromContext(ctx); ok {
			seed.ConversationID = strings.TrimSpace(id)
		}
	}

	startedAt := seed.StartedAt
	if startedAt.IsZero() {
		startedAt = c.now().UTC()
	} else {
		startedAt = startedAt.UTC()
	}

	runCtx, span := c.agentRunTracer().Start(
		ctx,
		agentRunSpanName(seed.AgentName),
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithTimestamp(startedAt),
		trace.WithAttributes(agentRunSpanAttributes(seed)...),
	)
	setSpanTagAttributes(span, mergeTags(c.config.Tags, TagsFromContext(ctx)))

	if seed.AgentName != "" {
		runCtx = WithAgentName(runCtx, seed.AgentName)
	}
	if seed.AgentVersion != "" {
		runCtx = WithAgentVersion(runCtx, seed.AgentVersion)
	}
	if seed.ConversationID != "" {
		runCtx = WithConversationID(runCtx, seed.ConversationID)
	}
	return runCtx, &AgentRunRecorder{client: c, span: span}
}

// SetCallError records that the run failed. Only the error's category reaches the
// span, as error.category; the message does not.
func (r *AgentRunRecorder) SetCallError(err error) {
	if r == nil || err == nil {
		return
	}
	r.mu.Lock()
	r.runErr = err
	r.mu.Unlock()
}

// SetPausedDuration records how long the run was paused waiting for a person,
// such as for a tool approval or an answer. The span keeps the run's real start
// and end, and agento11y_agent_invocation_duration_seconds the whole run;
// agento11y_agent_invocation_active_duration_seconds leaves the pause out, so
// it is the time the agent worked. A later call replaces the earlier value; a
// duration of zero or less records nothing.
func (r *AgentRunRecorder) SetPausedDuration(d time.Duration) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.paused = d
	r.mu.Unlock()
}

// End ends the run span. End is idempotent; later calls are no-ops.
func (r *AgentRunRecorder) End() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return
	}
	r.ended = true
	runErr, paused := r.runErr, r.paused
	r.mu.Unlock()

	if r.client == nil || r.span == nil {
		return
	}
	if paused > 0 {
		r.span.SetAttributes(attribute.Float64(spanAttrAgentRunPausedDuration, paused.Seconds()))
	}
	if runErr != nil {
		category := classifyErrorCategory(runErr, true)
		r.span.SetAttributes(
			attribute.String(spanAttrErrorType, agentRunErrorType),
			attribute.String(spanAttrErrorCategory, category),
		)
		r.span.SetStatus(codes.Error, category)
	} else {
		r.span.SetStatus(codes.Ok, "")
	}
	r.span.End(trace.WithTimestamp(r.client.now().UTC()))
}

// agentRunTracer is the tracer of the run span. In otel export mode the run
// goes where the generation spans go, the export to Agent Observability, so it
// reaches the same tenant as its generations. Otherwise it goes with the other
// companion spans.
func (c *Client) agentRunTracer() trace.Tracer {
	if c.otelExportEnabled() {
		provider := c.config.TracerProvider
		if provider == nil {
			provider = otel.GetTracerProvider()
		}
		return provider.Tracer(instrumentationName)
	}
	if c.tracer != nil {
		return c.tracer
	}
	return otel.Tracer(instrumentationName)
}

func agentRunSpanName(agentName string) string {
	if agentName == "" {
		return agentRunOperation
	}
	return agentRunOperation + " " + agentName
}

func agentRunSpanAttributes(start AgentRunStart) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String(spanAttrOperationName, agentRunOperation),
		attribute.String(spanAttrRecord, "true"),
		attribute.String(sdkMetadataKeyName, sdkName),
	}
	if start.AgentName != "" {
		attrs = append(attrs, attribute.String(spanAttrAgentName, start.AgentName))
	}
	if start.AgentVersion != "" {
		attrs = append(attrs, attribute.String(spanAttrAgentVersion, start.AgentVersion))
	}
	if start.ConversationID != "" {
		attrs = append(attrs, attribute.String(spanAttrConversationID, start.ConversationID))
	}
	return attrs
}
