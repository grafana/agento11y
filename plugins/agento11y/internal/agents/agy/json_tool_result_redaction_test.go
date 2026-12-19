package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestJSONToolResultSecretsDoNotReachExport(t *testing.T) {
	const id = "json-tool-secret"
	srv := captureEnv(t, nil)
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = provider.Shutdown(t.Context())
	})

	object := map[string]any{
		"status":        "visible-tool-status",
		"authorization": "Basic placeholder-auth-value",
		"headers": map[string]any{
			"cookie":              "session=placeholder-cookie-value",
			"proxy-authorization": "Basic placeholder-proxy-value",
			"set-cookie":          "sid=placeholder-set-cookie-value",
		},
		"note": "export PASSWORD=placeholder-env-value",
	}
	encoded, err := json.Marshal(object)
	require.NoError(t, err)
	args := map[string]any{"authorization": "argument-only-placeholder", "path": "report.json"}
	transcript := strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-01-01T00:00:00Z","content":"<USER_REQUEST>\ncheck the response\n</USER_REQUEST>"}`,
		mustJSON(t, map[string]any{
			"type": "PLANNER_RESPONSE", "step_index": 1, "model": "gemini-test",
			"created_at": "2026-01-01T00:00:01Z", "input_tokens": 3, "output_tokens": 2,
			"tool_calls": []any{map[string]any{"name": "read_url", "args": args}},
		}),
		mustJSON(t, map[string]any{
			"type": "GENERIC", "step_index": 2, "created_at": "2026-01-01T00:00:02Z",
			"content": string(encoded),
		}),
		`{"type":"PLANNER_RESPONSE","step_index":3,"model":"gemini-test","created_at":"2026-01-01T00:00:03Z","input_tokens":4,"output_tokens":2,"content":"done"}`,
	}, "\n") + "\n"
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(transcript), 0o600))

	fireHook(t, map[string]any{
		"hookEventName": "PostToolUse", "conversationId": id, "stepIdx": 2,
		"toolCall": map[string]any{"id": "native-call", "name": "read_url", "args": args},
	})
	fireHook(t, map[string]any{
		"hookEventName": "Stop", "conversationId": id, "transcriptPath": path,
		"terminationReason": "NO_TOOL_CALL", "lastUserInput": "check the response",
	})

	generations := srv.generations()
	require.NotEmpty(t, generations)
	var exported strings.Builder
	for _, gen := range generations {
		exported.WriteString(encodedGeneration(t, gen))
	}
	for _, span := range recorder.Ended() {
		exported.WriteString(span.Name())
		for _, attr := range span.Attributes() {
			exported.WriteString(attr.Value.Emit())
		}
	}
	body := exported.String()
	for _, secret := range []string{
		"Basic placeholder-auth-value",
		"session=placeholder-cookie-value",
		"Basic placeholder-proxy-value",
		"sid=placeholder-set-cookie-value",
		"argument-only-placeholder",
		"placeholder-env-value",
	} {
		require.NotContains(t, body, secret)
	}
	require.Contains(t, body, "visible-tool-status")
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}

func encodedGeneration(t *testing.T, gen map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(gen)
	require.NoError(t, err)
	return string(raw)
}
