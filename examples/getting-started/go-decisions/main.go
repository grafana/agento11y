// Decision spans example (experimental): records simulated decision calls and
// an outcome as OpenTelemetry spans and metrics, exported over OTLP.
//
// The decision model is simulated, so the example needs no provider account.
// It emits:
//   - a follow-up gate decision without a conversation: a primary choice, a shadow
//     predicate, and an optional predicate that was skipped;
//   - a score decision inside a conversation;
//   - a fallback decision whose fallback model call is a child generation;
//   - a run that starts later in a new trace and links to the follow-up gate;
//   - an outcome span for the follow-up gate, linked to its decision span.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"go.opentelemetry.io/contrib/exporters/autoexport"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	provider      = "example-decider"
	model         = "decider-1"
	fallbackModel = "chat-small-1"
	agentName     = "example-agent"
)

func main() {
	ctx := context.Background()
	// Console mode prints spans and metrics, so it needs no endpoint.
	console := os.Getenv("OTEL_TRACES_EXPORTER") == "console" && os.Getenv("OTEL_METRICS_EXPORTER") == "console"
	if !console && os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		log.Fatal("set OTEL_EXPORTER_OTLP_ENDPOINT, for example http://localhost:4318, " +
			"or set OTEL_TRACES_EXPORTER=console and OTEL_METRICS_EXPORTER=console")
	}

	// The application owns the OpenTelemetry providers. autoexport reads the
	// standard OTEL_EXPORTER_OTLP_* variables (default protocol http/protobuf).
	res, err := resource.New(ctx, resource.WithAttributes(semconv.ServiceName("decisions-example-go")))
	if err != nil {
		log.Fatalf("resource: %v", err)
	}
	spanExporter, err := autoexport.NewSpanExporter(ctx)
	if err != nil {
		log.Fatalf("span exporter: %v", err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(spanExporter), sdktrace.WithResource(res))
	otel.SetTracerProvider(tp)
	metricReader, err := autoexport.NewMetricReader(ctx)
	if err != nil {
		log.Fatalf("metric reader: %v", err)
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader), sdkmetric.WithResource(res))
	otel.SetMeterProvider(mp)

	client := agento11y.NewClient(agento11y.Config{
		// Decisions are experimental and need the opt-in. The otel protocol
		// sends the fallback generation as an OTLP span too, so this example
		// needs only an OTLP endpoint.
		EnableExperimentalFeatures: new(true),
		GenerationExport:           agento11y.GenerationExportConfig{Protocol: agento11y.GenerationExportProtocolOTel},
		TracerProvider:             tp,
		MeterProvider:              mp,
		Flusher:                    tp,
		AgentName:                  agentName,
		AgentVersion:               "1.0.0",
	})

	workID := fmt.Sprintf("work-%d", time.Now().Unix())
	gate := followupGate(ctx, client, workID)
	qualityCheck(ctx, client, "example-conversation-1")
	fallbackDecision(ctx, client, "example-conversation-1")
	followupRun(ctx, client, gate, workID)

	// Shut down the client first, then flush and stop the providers.
	shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.Shutdown(shutdownCtx); err != nil {
		log.Printf("client shutdown: %v", err)
	}
	if err := tp.Shutdown(shutdownCtx); err != nil {
		log.Printf("tracer provider shutdown: %v", err)
	}
	if err := mp.Shutdown(shutdownCtx); err != nil {
		log.Printf("meter provider shutdown: %v", err)
	}
	fmt.Println("Done. Sent 3 decision spans, 1 linked run span, and 1 outcome span.")
}

// decisionRef is what the application keeps to link later work to a decision.
type decisionRef struct {
	id   string
	span trace.SpanContext
}

func followupGate(ctx context.Context, client *agento11y.Client, workID string) decisionRef {
	_, rec := client.StartDecision(ctx, agento11y.DecisionStart{
		ID:            "gate-" + workID,
		Name:          "agent.followup_gate",
		Version:       "v3",
		CorrelationID: workID,
		Provider:      provider,
		Model:         model,
		Input:         "New events: a deploy finished and one alert resolved.",
		Questions: []agento11y.DecisionQuestion{
			{Key: "verdict", Type: agento11y.DecisionChoice, Options: []string{"now", "later", "never"},
				Prompt: "Given the new events, when should the agent act?"},
			{Key: "act", Type: agento11y.DecisionPredicate, Role: agento11y.DecisionRoleShadow, Threshold: new(0.5),
				Prompt: "Should the agent act now?"},
			{Key: "basis", Type: agento11y.DecisionPredicate, Role: agento11y.DecisionRoleAuxiliary, Optional: true,
				Condition: "context_present", Prompt: "Does the context justify acting?"},
		},
	})
	defer rec.End()

	time.Sleep(40 * time.Millisecond) // The simulated decision model call.
	rec.SetResult(agento11y.DecisionEnd{
		Results: []agento11y.DecisionResult{
			{Key: "verdict", Choice: "now", Probability: new(0.71),
				Distribution: map[string]float64{"now": 0.71, "later": 0.18, "never": 0.11}},
			{Key: "act", Bool: new(true), Probability: new(0.76)},
			{Key: "basis", Skipped: true, SkipReason: "condition_false"},
		},
		Outcome:       "acted",
		ResponseModel: model,
		Usage:         agento11y.TokenUsage{InputTokens: 210, OutputTokens: 3},
	})
	return decisionRef{id: rec.ID(), span: rec.SpanContext()}
}

func qualityCheck(ctx context.Context, client *agento11y.Client, conversationID string) {
	_, rec := client.StartDecision(ctx, agento11y.DecisionStart{
		Name:           "answer.quality_check",
		ConversationID: conversationID,
		Provider:       provider,
		Model:          model,
		Questions: []agento11y.DecisionQuestion{
			{Key: "quality", Type: agento11y.DecisionScore, Levels: []string{"1", "2", "3", "4", "5"},
				Prompt: "Rate the answer from 1 to 5."},
		},
	})
	defer rec.End()

	time.Sleep(25 * time.Millisecond)
	rec.SetResult(agento11y.DecisionEnd{
		Results: []agento11y.DecisionResult{{
			Key: "quality", Level: new(3), Score: new(2.6), Probability: new(0.48),
			Distribution: map[string]float64{"1": 0.02, "2": 0.08, "3": 0.3, "4": 0.48, "5": 0.12},
		}},
	})
}

func fallbackDecision(ctx context.Context, client *agento11y.Client, conversationID string) {
	decisionCtx, rec := client.StartDecision(ctx, agento11y.DecisionStart{
		Name:           "agent.followup_gate",
		Version:        "v3",
		ConversationID: conversationID,
		Provider:       provider,
		Model:          model,
		Questions: []agento11y.DecisionQuestion{
			{Key: "verdict", Type: agento11y.DecisionChoice, Options: []string{"now", "later", "never"}},
		},
	})
	defer rec.End()

	// The simulated decision model times out, so a chat model answers. The
	// fallback call uses the decision context and becomes a child span.
	time.Sleep(60 * time.Millisecond)
	_, gen := client.StartGeneration(decisionCtx, agento11y.GenerationStart{
		ConversationID: conversationID,
		Model:          agento11y.ModelRef{Provider: "example", Name: fallbackModel},
	})
	time.Sleep(30 * time.Millisecond)
	gen.SetResult(agento11y.Generation{
		Input:  []agento11y.Message{agento11y.UserTextMessage("Answer now, later, or never: should the agent act?")},
		Output: []agento11y.Message{agento11y.AssistantTextMessage("later")},
		Usage:  agento11y.TokenUsage{InputTokens: 24, OutputTokens: 1},
	}, nil)
	gen.End()

	rec.SetResult(agento11y.DecisionEnd{
		Results:       []agento11y.DecisionResult{{Key: "verdict", Choice: "later"}},
		AnsweredBy:    agento11y.DecisionAnsweredByFallback,
		Outcome:       "later",
		ReasonCode:    "timeout_fallback",
		ResponseModel: fallbackModel,
	})
}

func followupRun(ctx context.Context, client *agento11y.Client, gate decisionRef, workID string) {
	// The follow-up run starts later in a new trace and links to the decision.
	tracer := otel.Tracer("decisions-example-go")
	runCtx, span := tracer.Start(ctx, "agent.run",
		trace.WithNewRoot(),
		trace.WithLinks(agento11y.DecisionLink(gate.id, gate.span)),
	)
	// End the run after the outcome, so the outcome span lies inside its parent.
	defer span.End()
	time.Sleep(20 * time.Millisecond)

	if err := client.RecordDecisionOutcome(runCtx, agento11y.DecisionOutcome{
		DecisionID:    gate.id,
		Name:          "agent.followup_gate",
		Outcome:       "acted",
		ReasonCode:    "replied",
		CorrelationID: workID,
		DecisionSpan:  gate.span,
	}); err != nil {
		log.Printf("record outcome: %v", err)
	}
}
