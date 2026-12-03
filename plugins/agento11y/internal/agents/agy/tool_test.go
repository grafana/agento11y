package agy

import (
	"context"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestDigestTreatsMissingArgsAsAnEmptyObject(t *testing.T) {
	want := digest([]byte(`{}`))
	for _, args := range []string{"", "null", " ", "{ }"} {
		require.Equal(t, want, digest([]byte(args)), "args %q", args)
	}
	require.Equal(t, want, digest(nil))
	require.NotEqual(t, want, digest([]byte(`{"Path":"a"}`)))
}

// A tool result step without created_at must not give a span that ends
// before it starts.
func TestToolSpanNeverEndsBeforeStart(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	client := agento11y.NewClient(agento11y.Config{
		Tracer:           tp.Tracer("test"),
		GenerationExport: agento11y.GenerationExportConfig{Protocol: agento11y.GenerationExportProtocolNone},
	})
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })
	end := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	calls := []toolCall{
		{Name: "missing_start", execution: &execution{ID: "a", End: end}},
		{Name: "late_start", execution: &execution{ID: "b", Start: end.Add(time.Minute), End: end}},
	}
	start := agento11y.GenerationStart{ConversationID: "c", Model: agento11y.ModelRef{Provider: "google", Name: "gemini-test"}}
	emitExecutions(context.Background(), client, start, calls, agento11y.ContentCaptureModeMetadataOnly)
	spans := recorder.Ended()
	require.Len(t, spans, 2)
	for _, s := range spans {
		require.False(t, s.EndTime().Before(s.StartTime()), "span %s ends before it starts", s.Name())
	}
}
