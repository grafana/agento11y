package agento11y

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

type agentRunCases struct {
	Version             int      `json:"version"`
	ForbiddenAttributes []string `json:"forbidden_attributes"`
	Cases               []struct {
		ID    string `json:"id"`
		Start struct {
			AgentName      string `json:"agent_name"`
			AgentVersion   string `json:"agent_version"`
			ConversationID string `json:"conversation_id"`
		} `json:"start"`
		Error             string            `json:"error"`
		PausedSeconds     float64           `json:"paused_seconds"`
		SpanName          string            `json:"span_name"`
		Status            string            `json:"status"`
		StatusDescription string            `json:"status_description"`
		Attributes        map[string]string `json:"attributes"`
	} `json:"cases"`
}

func loadAgentRunCases(t *testing.T) agentRunCases {
	t.Helper()
	data, err := os.ReadFile("../../conformance/agent-runs/cases.json")
	if err != nil {
		t.Fatalf("read agent run cases: %v", err)
	}
	var fixture agentRunCases
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("decode agent run cases: %v", err)
	}
	if fixture.Version != 1 || len(fixture.Cases) == 0 {
		t.Fatalf("unexpected agent run fixture: version %d, %d cases", fixture.Version, len(fixture.Cases))
	}
	return fixture
}

func TestConformanceAgentRuns(t *testing.T) {
	fixture := loadAgentRunCases(t)
	for _, tc := range fixture.Cases {
		t.Run(tc.ID, func(t *testing.T) {
			client, recorder, _ := newTestClient(t, Config{})
			_, run := client.StartAgentRun(context.Background(), AgentRunStart{
				AgentName:      tc.Start.AgentName,
				AgentVersion:   tc.Start.AgentVersion,
				ConversationID: tc.Start.ConversationID,
			})
			if tc.Error != "" {
				run.SetCallError(errors.New(tc.Error))
			}
			if tc.PausedSeconds != 0 {
				run.SetPausedDuration(time.Duration(tc.PausedSeconds * float64(time.Second)))
			}
			run.End()

			spans := recorder.Ended()
			if len(spans) != 1 {
				t.Fatalf("ended spans = %d, want 1", len(spans))
			}
			span := spans[0]
			if span.Name() != tc.SpanName {
				t.Errorf("span name = %q, want %q", span.Name(), tc.SpanName)
			}
			if span.SpanKind() != trace.SpanKindInternal {
				t.Errorf("span kind = %v, want internal", span.SpanKind())
			}

			wantStatus := codes.Ok
			if tc.Status == "ERROR" {
				wantStatus = codes.Error
			}
			if span.Status().Code != wantStatus || span.Status().Description != tc.StatusDescription {
				t.Errorf("status = %v %q, want %v %q", span.Status().Code, span.Status().Description, wantStatus, tc.StatusDescription)
			}

			attrs := spanAttributeMap(span)
			if got := attrs[sdkMetadataKeyName].AsString(); got != sdkName {
				t.Errorf("%s = %q, want %q", sdkMetadataKeyName, got, sdkName)
			}
			delete(attrs, sdkMetadataKeyName)
			got := map[string]string{}
			for key, value := range attrs {
				got[key] = value.Emit()
			}
			if len(got) != len(tc.Attributes) {
				t.Errorf("attributes = %v, want %v", got, tc.Attributes)
			}
			for key, want := range tc.Attributes {
				if got[key] != want {
					t.Errorf("attribute %s = %q, want %q", key, got[key], want)
				}
			}
			for _, key := range fixture.ForbiddenAttributes {
				if _, ok := got[key]; ok {
					t.Errorf("forbidden attribute %s is set", key)
				}
			}
			if tc.Error != "" {
				if len(span.Events()) != 0 {
					t.Errorf("events = %v, want none: the error message is content", span.Events())
				}
				for key, value := range got {
					if strings.Contains(value, tc.Error) {
						t.Errorf("attribute %s carries the error message", key)
					}
				}
			}
		})
	}
}

func TestAgentRunIsTheParentOfItsGenerationsAndTools(t *testing.T) {
	client, recorder, _ := newTestClient(t, Config{})
	runCtx, run := client.StartAgentRun(context.Background(), AgentRunStart{
		AgentName:      "GDPAgent",
		AgentVersion:   "1.2.0",
		ConversationID: "conv-1",
	})

	_, generation := client.StartGeneration(runCtx, GenerationStart{Model: ModelRef{Provider: "openai", Name: "gpt-5"}})
	generation.End()
	_, tool := client.StartToolExecution(runCtx, ToolExecutionStart{ToolName: "search"})
	tool.End()
	run.End()

	byOperation := map[string]sdktrace.ReadOnlySpan{}
	for _, span := range recorder.Ended() {
		byOperation[spanAttributeMap(span)[spanAttrOperationName].AsString()] = span
	}
	runSpan := byOperation[agentRunOperation]
	if runSpan == nil {
		t.Fatalf("no agent run span among %d spans", len(recorder.Ended()))
	}
	for _, operation := range []string{"generateText", "execute_tool"} {
		child := byOperation[operation]
		if child == nil {
			t.Fatalf("no %s span", operation)
		}
		if child.Parent().SpanID() != runSpan.SpanContext().SpanID() {
			t.Errorf("%s parent = %s, want the run span %s", operation, child.Parent().SpanID(), runSpan.SpanContext().SpanID())
		}
		attrs := spanAttributeMap(child)
		for key, want := range map[string]string{
			spanAttrAgentName:      "GDPAgent",
			spanAttrAgentVersion:   "1.2.0",
			spanAttrConversationID: "conv-1",
		} {
			if got := attrs[key].AsString(); got != want {
				t.Errorf("%s %s = %q, want %q", operation, key, got, want)
			}
		}
	}
}

func TestAgentRunReadsIdentityFromContextThenClient(t *testing.T) {
	client, recorder, _ := newTestClient(t, Config{AgentName: "client-agent", AgentVersion: "client-version"})

	ctx := WithConversationID(WithAgentName(context.Background(), "context-agent"), "conv-ctx")
	_, run := client.StartAgentRun(ctx, AgentRunStart{})
	run.End()
	_, fromClient := client.StartAgentRun(context.Background(), AgentRunStart{})
	fromClient.End()

	spans := recorder.Ended()
	if len(spans) != 2 {
		t.Fatalf("ended spans = %d, want 2", len(spans))
	}
	first, second := spanAttributeMap(spans[0]), spanAttributeMap(spans[1])
	if got := first[spanAttrAgentName].AsString(); got != "context-agent" {
		t.Errorf("agent name = %q, want the context's", got)
	}
	if got := first[spanAttrAgentVersion].AsString(); got != "client-version" {
		t.Errorf("agent version = %q, want the client's", got)
	}
	if got := first[spanAttrConversationID].AsString(); got != "conv-ctx" {
		t.Errorf("conversation ID = %q, want the context's", got)
	}
	if got := second[spanAttrAgentName].AsString(); got != "client-agent" {
		t.Errorf("agent name = %q, want the client's", got)
	}
	if _, ok := second[spanAttrConversationID]; ok {
		t.Error("conversation ID is set without one in the start, context, or client")
	}
}

func TestAgentRunEndIsIdempotentAndCarriesTags(t *testing.T) {
	client, recorder, _ := newTestClient(t, Config{Tags: map[string]string{"team": "obs"}})
	_, run := client.StartAgentRun(WithTag(context.Background(), "origin", "slack"), AgentRunStart{AgentName: "planner"})
	run.End()
	run.End()

	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(spans))
	}
	attrs := spanAttributeMap(spans[0])
	if attrs[spanAttrTagPrefix+"team"].AsString() != "obs" || attrs[spanAttrTagPrefix+"origin"].AsString() != "slack" {
		t.Errorf("tag attributes = %v, want the client and context tags", attrs)
	}
}

// A run that finishes later, such as a chat turn that ends on another worker,
// starts at its real start time, and its pause is recorded beside the span's
// real duration.
func TestAgentRunPausedDuration(t *testing.T) {
	startedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name   string
		paused []time.Duration
		want   float64
	}{
		{name: "not paused", want: 0},
		{name: "zero is not recorded", paused: []time.Duration{0}, want: 0},
		{name: "negative is not recorded", paused: []time.Duration{-time.Second}, want: 0},
		{name: "later call replaces earlier", paused: []time.Duration{time.Minute, 90 * time.Second}, want: 90},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, recorder, _ := newTestClient(t, Config{})
			_, run := client.StartAgentRun(context.Background(), AgentRunStart{AgentName: "planner", StartedAt: startedAt})
			for _, paused := range tt.paused {
				run.SetPausedDuration(paused)
			}
			run.End()

			span := recorder.Ended()[0]
			if !span.StartTime().Equal(startedAt) {
				t.Errorf("start = %v, want %v", span.StartTime(), startedAt)
			}
			value, ok := spanAttributeMap(span)[spanAttrAgentRunPausedDuration]
			if tt.want == 0 {
				if ok {
					t.Errorf("%s = %v, want unset", spanAttrAgentRunPausedDuration, value.Emit())
				}
				return
			}
			if got := value.AsFloat64(); got != tt.want {
				t.Errorf("%s = %v, want %v", spanAttrAgentRunPausedDuration, got, tt.want)
			}
		})
	}
}

// In otel export mode the generation spans are the export to Agent
// Observability, so the run must take the same provider to reach the same tenant.
func TestAgentRunUsesTheGenerationProviderInOTelMode(t *testing.T) {
	companion := tracetest.NewSpanRecorder()
	companionProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(companion))
	t.Cleanup(func() { _ = companionProvider.Shutdown(context.Background()) })
	client, generations, _ := newOTelTestClient(t, func(cfg *Config) {
		cfg.Tracer = companionProvider.Tracer("companion")
	})

	runCtx, run := client.StartAgentRun(context.Background(), AgentRunStart{AgentName: "GDPAgent"})
	_, generation := client.StartGeneration(runCtx, GenerationStart{Model: ModelRef{Provider: "openai", Name: "gpt-5"}})
	generation.End()
	run.End()

	if len(companion.Ended()) != 0 {
		t.Fatalf("companion spans = %d, want 0", len(companion.Ended()))
	}
	var runSpan, generationSpan sdktrace.ReadOnlySpan
	for _, span := range generations.Ended() {
		if spanAttributeMap(span)[spanAttrOperationName].AsString() == agentRunOperation {
			runSpan = span
		} else {
			generationSpan = span
		}
	}
	if runSpan == nil || generationSpan == nil {
		t.Fatalf("generation provider spans = %d, want the run and its generation", len(generations.Ended()))
	}
	if generationSpan.Parent().SpanID() != runSpan.SpanContext().SpanID() {
		t.Error("the generation is not a child of the run")
	}
}

func TestAgentRunOnNilClient(t *testing.T) {
	var client *Client
	ctx := context.Background()
	runCtx, run := client.StartAgentRun(ctx, AgentRunStart{AgentName: "planner"})
	if runCtx != ctx {
		t.Error("a nil client must return the context unchanged")
	}
	run.SetCallError(errors.New("boom"))
	run.End()
	var nilRecorder *AgentRunRecorder
	nilRecorder.SetCallError(errors.New("boom"))
	nilRecorder.SetPausedDuration(time.Second)
	nilRecorder.End()
}
