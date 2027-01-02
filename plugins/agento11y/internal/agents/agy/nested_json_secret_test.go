package agy

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/go/agento11y/contentcapture"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const (
	agyNestedSessionValue = "nested-session-placeholder"
	agyNestedBenignOp     = "list-files"
)

// TestEmitExecutionsRemovesNestedJSONSecrets checks Antigravity tool
// arguments. Full capture puts the redacted argument JSON on the tool span.
func TestEmitExecutionsRemovesNestedJSONSecrets(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	client := agento11y.NewClient(agento11y.Config{
		Tracer:           tp.Tracer("test"),
		GenerationExport: agento11y.GenerationExportConfig{Protocol: agento11y.GenerationExportProtocolNone},
	})
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	end := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	calls := []toolCall{{
		Name: "shell",
		Args: agyNestedToolJSON(t),
		execution: &execution{
			ID:    "call-1",
			Start: end,
			End:   end,
		},
	}}
	start := agento11y.GenerationStart{
		ConversationID: "conv-1",
		Model:          agento11y.ModelRef{Provider: "google", Name: "gemini-test"},
	}
	emitExecutions(context.Background(), client, start, calls, agento11y.ContentCaptureModeFull)

	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(spans))
	}
	var args string
	for _, attr := range spans[0].Attributes() {
		if string(attr.Key) == contentcapture.ToolCallArgumentsAttributeKey {
			args = attr.Value.AsString()
		}
	}
	if args == "" {
		t.Fatal("full capture did not export tool arguments")
	}
	if strings.Contains(args, agyNestedSessionValue) {
		t.Fatalf("nested session value remained in tool arguments: %s", args)
	}
	if !strings.Contains(args, agyNestedBenignOp) {
		t.Fatalf("tool arguments lost non-secret content: %s", args)
	}
}

func agyNestedToolJSON(t *testing.T) json.RawMessage {
	t.Helper()
	inner, err := json.Marshal(map[string]string{
		"cookie":        agyNestedSessionValue,
		"authorization": agyNestedSessionValue,
		"session_token": agyNestedSessionValue,
		"op":            agyNestedBenignOp,
	})
	if err != nil {
		t.Fatal(err)
	}
	outer, err := json.Marshal(map[string]string{"stdout": string(inner)})
	if err != nil {
		t.Fatal(err)
	}
	return outer
}
