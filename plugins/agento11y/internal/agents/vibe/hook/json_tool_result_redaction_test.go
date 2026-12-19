package hook

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestJSONToolResultSecretsDoNotReachExport(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "tenant")
	t.Setenv("AGENTO11Y_AUTH_TOKEN", "token")
	t.Setenv("AGENTO11Y_CONTENT_CAPTURE_MODE", "full")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", "")

	var mu sync.Mutex
	var bodies []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read export: %v", err)
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, body...)
		mu.Unlock()
		var req struct {
			Generations []struct {
				ID string `json:"id"`
			} `json:"generations"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("decode export: %v", err)
			http.Error(w, "decode", http.StatusBadRequest)
			return
		}
		results := make([]map[string]any, 0, len(req.Generations))
		for _, gen := range req.Generations {
			results = append(results, map[string]any{"generation_id": gen.ID, "accepted": true})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(server.Close)
	t.Setenv("AGENTO11Y_ENDPOINT", server.URL)

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = provider.Shutdown(t.Context())
	})

	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "messages.jsonl")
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
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]any{"authorization": "argument-only-placeholder", "url": "https://example.test/report"})
	if err != nil {
		t.Fatal(err)
	}
	lines := []any{
		map[string]any{"role": "user", "content": "check the response", "message_id": "u1"},
		map[string]any{"role": "assistant", "message_id": "a1", "tool_calls": []any{map[string]any{
			"id": "tc1", "type": "function", "function": map[string]any{"name": "http", "arguments": string(args)},
		}}},
		map[string]any{"role": "tool", "name": "http", "tool_call_id": "tc1", "content": string(encoded)},
		map[string]any{"role": "assistant", "content": "done", "message_id": "a2"},
	}
	var transcript strings.Builder
	for _, line := range lines {
		raw, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		transcript.Write(raw)
		transcript.WriteByte('\n')
	}
	if err := os.WriteFile(transcriptPath, []byte(transcript.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	meta := map[string]any{
		"session_id": "json-tool-secret",
		"title":      "check the response",
		"stats": map[string]any{
			"steps": 1, "session_prompt_tokens": 10, "session_completion_tokens": 4,
			"last_turn_prompt_tokens": 10, "last_turn_completion_tokens": 4, "last_turn_duration": 1.0,
		},
		"config": map[string]any{
			"active_model": "mistral-test",
			"models":       []any{map[string]any{"name": "mistral-test", "provider": "mistral", "alias": "mistral-test"}},
		},
		"system_prompt": map[string]any{"content": "answer briefly"},
	}
	metaRaw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), metaRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	PostAgent(t.Context(), Payload{
		HookEventName:  "post_agent",
		SessionID:      "json-tool-secret",
		TranscriptPath: transcriptPath,
		CWD:            dir,
	}, log.New(io.Discard, "", 0))

	mu.Lock()
	exported := string(bodies)
	mu.Unlock()
	if exported == "" {
		t.Fatal("vibe hook exported no generation")
	}
	var spans strings.Builder
	for _, span := range recorder.Ended() {
		spans.WriteString(span.Name())
		for _, attr := range span.Attributes() {
			spans.WriteString(attr.Value.Emit())
		}
	}
	combined := exported + spans.String()
	for _, secret := range []string{
		"Basic placeholder-auth-value",
		"session=placeholder-cookie-value",
		"Basic placeholder-proxy-value",
		"sid=placeholder-set-cookie-value",
		"argument-only-placeholder",
		"placeholder-env-value",
	} {
		if strings.Contains(combined, secret) {
			t.Errorf("exported payload still contains %q", secret)
		}
	}
	if !strings.Contains(combined, "visible-tool-status") {
		t.Fatal("exported payload dropped the non-secret tool result field")
	}
}
