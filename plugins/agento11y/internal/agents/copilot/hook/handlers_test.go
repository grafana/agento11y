package hook

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHookSequenceExportsOnStop(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "full")
	logger := log.New(io.Discard, "", 0)
	var gotPath, gotAuth, gotUA, gotBody string
	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		gotBody = string(body)
		writeAcceptedGenerationResponse(t, w, body)
	}))
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

	SessionStart(Payload{HookEventNameJSON: "SessionStart", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:00Z"`), SourceValue: "new"}, cfg, logger)
	UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "hello glc_abcdefghijklmnopqrstuvwxyz"}, cfg, logger)
	PreToolUse(context.Background(), io.Discard, Payload{HookEventNameJSON: "PreToolUse", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:02Z"`), ToolNameJSON: "bash", ToolInputJSON: []byte(`{"cmd":"echo hi"}`)}, cfg, logger)
	PostToolUse(Payload{HookEventNameJSON: "PostToolUse", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:03Z"`), ToolNameJSON: "bash", ToolResultJSON: []byte(`{"text_result_for_llm":"ok"}`)}, cfg, logger, false)
	Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:04Z"`), StopReasonJSON: "end_turn"}, cfg, logger)

	if requestCount.Load() == 0 {
		t.Fatal("expected export request")
	}
	if gotPath != "/api/v1/generations:export" {
		t.Fatalf("path = %q, want /api/v1/generations:export", gotPath)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("tenant:token"))
	if gotAuth != wantAuth {
		t.Fatalf("auth = %q, want %q", gotAuth, wantAuth)
	}
	if !strings.HasPrefix(gotUA, "agento11y-plugin-copilot/") {
		t.Fatalf("User-Agent = %q, want agento11y-plugin-copilot/ prefix", gotUA)
	}
	if strings.Contains(gotBody, "glc_abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("export leaked unredacted secret: %s", gotBody)
	}
	if got := fragment.LoadSessionTolerant("sess", logger); got == nil || got.ActiveTurnID != "" {
		t.Fatalf("expected cleared active turn, got %+v", got)
	}
}

func TestStopLocalEndpointAllowsMissingCredentials(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tenantID string
		token    string
	}{
		{name: "empty credentials", tenantID: "", token: ""},
		{name: "blank credentials", tenantID: "  ", token: "\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			envconfig.PinAliasEnvBlank(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
			logger := log.New(io.Discard, "", 0)
			var gotAuth string
			var requestCount atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestCount.Add(1)
				gotAuth = r.Header.Get("Authorization")
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, "read body", http.StatusBadRequest)
					return
				}
				var request map[string]any
				if err := json.Unmarshal(body, &request); err != nil {
					http.Error(w, "invalid json", http.StatusBadRequest)
					return
				}
				generations, _ := request["generations"].([]any)
				results := make([]map[string]any, 0, len(generations))
				for _, raw := range generations {
					generation, _ := raw.(map[string]any)
					id, _ := generation["id"].(string)
					results = append(results, map[string]any{"generation_id": id, "accepted": true})
				}
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"results": results}))
			}))
			defer server.Close()
			t.Setenv("SIGIL_ENDPOINT", server.URL)
			t.Setenv("SIGIL_AUTH_TENANT_ID", tc.tenantID)
			t.Setenv("SIGIL_AUTH_TOKEN", tc.token)
			cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

			UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "hello"}, cfg, logger)
			Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:04Z"`), StopReasonJSON: "end_turn"}, cfg, logger)

			assert.Equal(t, int64(1), requestCount.Load())
			wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("local:local"))
			assert.Equal(t, wantAuth, gotAuth)
			assert.Nil(t, fragment.LoadTolerant("sess", "turn-000001", logger))
		})
	}
}

func TestSessionEndRemovesStrandedTurnFiles(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	if _, _, err := fragment.StartNextTurn("sess", logger, "2026-05-18T12:00:00Z"); err != nil {
		t.Fatalf("StartNextTurn: %v", err)
	}
	if err := fragment.Update("sess", "turn-000001", logger, func(f *fragment.Fragment) bool {
		f.Prompt = "hello"
		return true
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := fragment.ClearActiveTurn("sess", "turn-000001", logger); err != nil {
		t.Fatalf("ClearActiveTurn: %v", err)
	}
	SessionEnd(Payload{HookEventNameJSON: "SessionEnd", SessionIDJSON: "sess"}, logger)
	if got := fragment.LoadTolerant("sess", "turn-000001", logger); got != nil {
		t.Fatalf("expected fragment deleted, got %+v", got)
	}
	if got := fragment.LoadSessionTolerant("sess", logger); got != nil {
		t.Fatalf("expected session deleted, got %+v", got)
	}
}

func TestSessionEndKeepsActiveTurnUntilStop(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	if _, _, err := fragment.StartNextTurn("sess", logger, "2026-05-18T12:00:00Z"); err != nil {
		t.Fatalf("StartNextTurn: %v", err)
	}
	if err := fragment.Update("sess", "turn-000001", logger, func(f *fragment.Fragment) bool {
		f.Prompt = "hello"
		return true
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	SessionEnd(Payload{HookEventNameJSON: "SessionEnd", SessionIDJSON: "sess"}, logger)
	if got := fragment.LoadTolerant("sess", "turn-000001", logger); got == nil {
		t.Fatal("expected active fragment to remain")
	}
	if got := fragment.LoadSessionTolerant("sess", logger); got == nil || got.ActiveTurnID != "turn-000001" {
		t.Fatalf("expected active session to remain, got %+v", got)
	}
}

func TestErrorOccurredStoresMetadataOnlyOutsideFullMode(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "hello"}, cfg, logger)
	ErrorOccurred(Payload{
		HookEventNameJSON: "ErrorOccurred",
		SessionIDJSON:     "sess",
		Timestamp:         []byte(`"2026-05-18T12:00:02Z"`),
		ErrorContextJSON:  "model_call",
		ErrorJSON:         []byte(`{"name":"Boom","message":"Bearer secret"}`),
	}, cfg, logger)
	frag := fragment.LoadTolerant("sess", "turn-000001", logger)
	if frag == nil || len(frag.Errors) != 1 {
		t.Fatalf("expected stored error, got %+v", frag)
	}
	if frag.Errors[0].Message != "" {
		t.Fatalf("error message should be empty outside full mode, got %q", frag.Errors[0].Message)
	}
}

func TestStopEnrichesExportFromTranscript(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "full")
	logger := log.New(io.Discard, "", 0)

	transcriptPath := filepath.Join(t.TempDir(), "events.jsonl")
	transcript := "" +
		"{\"type\":\"session.start\",\"data\":{\"sessionId\":\"sess\",\"copilotVersion\":\"1.0.48\"}}\n" +
		"{\"type\":\"session.model_change\",\"data\":{\"newModel\":\"gpt-5.4\",\"reasoningEffort\":\"medium\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"hello\",\"interactionId\":\"int-1\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-1\",\"model\":\"gpt-5.4\",\"content\":\"assistant answer\",\"interactionId\":\"int-1\",\"turnId\":\"4\",\"outputTokens\":12,\"requestId\":\"req-1\"}}\n"
	if err := os.WriteFile(transcriptPath, []byte(transcript), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	var gotBody string
	server := newAcceptedGenerationServer(t, func(body string) {
		gotBody = body
	})
	defer server.Close()

	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

	UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "hello"}, cfg, logger)
	Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:04Z"`), StopReasonJSON: "end_turn", TranscriptPathJSON: transcriptPath}, cfg, logger)

	for _, want := range []string{
		`"agent_version":"1.0.48"`,
		`"output_tokens":"12"`,
		`"assistant answer"`,
		`"copilot.native_turn_id":"4"`,
		`"copilot.request_id":"req-1"`,
		`"copilot.message_id":"msg-1"`,
	} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("export body missing %q: %s", want, gotBody)
		}
	}
}

// TestStopPromptRedactionWiring pins config.Config.SkipPromptRedaction
// through to the exported body. The mapper tests cover the flag itself and
// the config test covers Load; this one covers the wire between them.
func TestStopPromptRedactionWiring(t *testing.T) {
	const secret = "glc_abcdefghijklmnopqrstuvwxyz"

	tests := []struct {
		name                string
		skipPromptRedaction bool
		wantPromptInRaw     bool
	}{
		{name: "redacts the prompt by default", wantPromptInRaw: false},
		{name: "opt-out exports the prompt unredacted", skipPromptRedaction: true, wantPromptInRaw: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
			t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "full")
			logger := log.New(io.Discard, "", 0)

			var gotBody string
			server := newAcceptedGenerationServer(t, func(body string) {
				gotBody = body
			})
			defer server.Close()

			t.Setenv("SIGIL_ENDPOINT", server.URL)
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "token")
			cfg := config.Config{
				ContentCapture:      agento11y.ContentCaptureModeFull,
				SkipPromptRedaction: tt.skipPromptRedaction,
			}

			UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "my token is " + secret}, cfg, logger)
			PostToolUse(Payload{HookEventNameJSON: "PostToolUse", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:03Z"`), ToolNameJSON: "bash", ToolInputJSON: []byte(`{"cmd":"echo ` + secret + `"}`), ToolResultJSON: []byte(`{"text_result_for_llm":"ok"}`)}, cfg, logger, false)
			Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:04Z"`), StopReasonJSON: "end_turn"}, cfg, logger)

			require.NotEmpty(t, gotBody, "expected an export request")
			assert.Equal(t, tt.wantPromptInRaw, strings.Contains(gotBody, "my token is "+secret), "prompt unredacted in export: %s", gotBody)
			// The flag covers the prompt only.
			assert.NotContains(t, gotBody, "echo "+secret, "tool arguments lost their redaction")
		})
	}
}

func TestStopRetainsActiveTurnWhenExportFlushFails(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "full")
	logger := log.New(io.Discard, "", 0)

	t.Setenv("SIGIL_ENDPOINT", "://bad-endpoint")
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

	UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "hello"}, cfg, logger)
	Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:04Z"`), StopReasonJSON: "end_turn"}, cfg, logger)

	session := fragment.LoadSessionTolerant("sess", logger)
	if session == nil || session.ActiveTurnID != "turn-000001" {
		t.Fatalf("expected active turn retained after export failure, got %+v", session)
	}
	if got := fragment.LoadTolerant("sess", "turn-000001", logger); got == nil {
		t.Fatal("expected fragment retained after export failure")
	}
}

func TestStopClearsActiveTurnWhenFragmentLoadFails(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "full")
	// Exercise the no-credentials path explicitly; otherwise the test inherits
	// SIGIL_* vars from the developer's shell and hits a real Sigil instance.
	t.Setenv("SIGIL_ENDPOINT", "")
	t.Setenv("SIGIL_AUTH_TENANT_ID", "")
	t.Setenv("SIGIL_AUTH_TOKEN", "")
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

	UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "hello"}, cfg, logger)
	path := fragment.FragmentFilePath("sess", "turn-000001")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatalf("corrupt fragment: %v", err)
	}

	Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:04Z"`), StopReasonJSON: "end_turn"}, cfg, logger)

	session := fragment.LoadSessionTolerant("sess", logger)
	if session == nil {
		t.Fatal("expected session to remain")
	}
	if session.ActiveTurnID != "" {
		t.Fatalf("expected active turn cleared after fragment load failure, got %+v", session)
	}
}

func TestStopClearsActiveTurnWhenDeleteFailsAfterSuccessfulExport(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "full")
	logger := log.New(io.Discard, "", 0)

	server := newAcceptedGenerationServer(t)
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

	origDelete := deleteFragment
	deleteFragment = func(sessionID, turnID string) error {
		return errors.New("delete failed")
	}
	defer func() { deleteFragment = origDelete }()

	UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "hello"}, cfg, logger)
	Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:04Z"`), StopReasonJSON: "end_turn"}, cfg, logger)

	session := fragment.LoadSessionTolerant("sess", logger)
	if session == nil {
		t.Fatal("expected session to remain")
	}
	if session.ActiveTurnID != "" {
		t.Fatalf("expected active turn cleared after delete failure, got %+v", session)
	}
	if got := fragment.LoadTolerant("sess", "turn-000001", logger); got == nil {
		t.Fatal("expected fragment to remain when delete fails")
	}
}

func TestStopUsesPromptHashForMetadataOnlyTranscriptEnrichment(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "metadata_only")
	logger := log.New(io.Discard, "", 0)

	transcriptPath := filepath.Join(t.TempDir(), "events.jsonl")
	transcript := "" +
		"{\"type\":\"session.start\",\"data\":{\"sessionId\":\"sess\",\"copilotVersion\":\"1.0.49\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"first prompt\",\"interactionId\":\"int-1\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-1\",\"model\":\"claude-sonnet-4.6\",\"content\":\"first answer\",\"interactionId\":\"int-1\",\"turnId\":\"0\",\"outputTokens\":621,\"requestId\":\"req-1\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"second prompt\",\"interactionId\":\"int-2\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-2\",\"model\":\"gpt-4.1\",\"content\":\"second answer\",\"interactionId\":\"int-2\",\"turnId\":\"0\",\"outputTokens\":123,\"requestId\":\"req-2\"}}\n"
	if err := os.WriteFile(transcriptPath, []byte(transcript), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	var gotBody string
	server := newAcceptedGenerationServer(t, func(body string) {
		gotBody = body
	})
	defer server.Close()

	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}

	UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "second prompt"}, cfg, logger)
	frag := fragment.LoadTolerant("sess", "turn-000001", logger)
	if frag == nil {
		t.Fatal("expected fragment")
	}
	if frag.Prompt != "" {
		t.Fatalf("metadata_only persisted raw prompt: %q", frag.Prompt)
	}
	if frag.PromptHash == "" || frag.PromptHash == "second prompt" {
		t.Fatalf("metadata_only prompt hash = %q", frag.PromptHash)
	}

	Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:04Z"`), StopReasonJSON: "end_turn", TranscriptPathJSON: transcriptPath}, cfg, logger)

	for _, want := range []string{
		`"name":"gpt-4.1"`,
		`"response_id":"req-2"`,
		`"response_model":"gpt-4.1"`,
		`"output_tokens":"123"`,
		`"copilot.request_id":"req-2"`,
	} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("export body missing %q: %s", want, gotBody)
		}
	}
	for _, leaked := range []string{"second prompt", `"response_model":"claude-sonnet-4.6"`, `"output_tokens":"621"`} {
		if strings.Contains(gotBody, leaked) {
			t.Fatalf("export body contained %q: %s", leaked, gotBody)
		}
	}
}

func newAcceptedGenerationServer(t *testing.T, capture ...func(string)) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		if len(capture) > 0 && capture[0] != nil {
			capture[0](string(body))
		}
		writeAcceptedGenerationResponse(t, w, body)
	}))
}

func writeAcceptedGenerationResponse(t *testing.T, w http.ResponseWriter, body []byte) {
	t.Helper()
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	generations, _ := request["generations"].([]any)
	results := make([]map[string]any, 0, len(generations))
	for _, raw := range generations {
		generation, _ := raw.(map[string]any)
		id, _ := generation["id"].(string)
		results = append(results, map[string]any{
			"generation_id": id,
			"accepted":      true,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"results": results}); err != nil {
		http.Error(w, "encode response", http.StatusInternalServerError)
	}
}

func TestStopWaitsForCurrentCLITranscriptTurnInsteadOfReusingPreviousTurn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "full")
	logger := log.New(io.Discard, "", 0)

	transcriptPath := filepath.Join(t.TempDir(), "events.jsonl")
	initialTranscript := "" +
		"{\"type\":\"session.start\",\"data\":{\"sessionId\":\"sess\",\"copilotVersion\":\"1.0.49\"}}\n" +
		"{\"type\":\"session.model_change\",\"data\":{\"newModel\":\"auto\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"first prompt\",\"interactionId\":\"int-1\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-1\",\"model\":\"claude-sonnet-4.6\",\"content\":\"first answer\",\"interactionId\":\"int-1\",\"turnId\":\"0\",\"outputTokens\":621,\"requestId\":\"req-1\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"second prompt\",\"interactionId\":\"int-2\"}}\n"
	if err := os.WriteFile(transcriptPath, []byte(initialTranscript), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	go func() {
		time.Sleep(250 * time.Millisecond)
		f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return
		}
		defer func() { _ = f.Close() }()
		_, _ = f.WriteString("{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-2\",\"model\":\"gpt-4.1\",\"content\":\"second answer\",\"interactionId\":\"int-2\",\"turnId\":\"0\",\"outputTokens\":123,\"requestId\":\"req-2\"}}\n")
	}()

	var gotBody string
	server := newAcceptedGenerationServer(t, func(body string) {
		gotBody = body
	})
	defer server.Close()

	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

	UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "second prompt"}, cfg, logger)
	Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:04Z"`), StopReasonJSON: "end_turn", TranscriptPathJSON: transcriptPath}, cfg, logger)

	for _, want := range []string{
		`"name":"gpt-4.1"`,
		`"response_model":"gpt-4.1"`,
		`"output_tokens":"123"`,
		`"copilot.request_id":"req-2"`,
	} {
		if !strings.Contains(gotBody, want) {
			t.Fatalf("export body missing %q: %s", want, gotBody)
		}
	}
	if strings.Contains(gotBody, `"response_model":"claude-sonnet-4.6"`) {
		t.Fatalf("export body reused previous turn model: %s", gotBody)
	}
	if strings.Contains(gotBody, `"output_tokens":"621"`) {
		t.Fatalf("export body reused previous turn output tokens: %s", gotBody)
	}
}

func TestPreToolUseGuardBehavior(t *testing.T) {
	tests := []struct {
		name string
		// guards is the GuardsConfig the test passes through cfg.Guards.
		guards envconfig.GuardsConfig
		// hookResponse is the JSON the fake Agent Observability hook server returns.
		// If empty, an allow is returned.
		hookResponse string
		// useClosedServer points cfg.Endpoint at a closed listener so
		// the request fails at transport.
		useClosedServer bool
		// clearCreds blanks SIGIL_ENDPOINT/SIGIL_AUTH_TENANT_ID/SIGIL_AUTH_TOKEN.
		clearCreds bool
		// surface is stamped onto the payload the way the dispatcher would.
		surface string
		// toolInput overrides the payload tool arguments; empty uses a bare
		// object. The Copilot CLI delivers args as a JSON-encoded string, so
		// transform cases use that real wire shape.
		toolInput string
		// wantSentArgsContains asserts a substring of the guard request body,
		// to verify the handler decodes string-encoded args to a JSON object.
		wantSentArgsContains  string
		wantServerCalled      bool
		wantStdoutContains    []string
		wantStdoutNotContains []string
		wantStdoutEmpty       bool
		wantToolRecordCount   int
		// wantToolInput asserts the recorded tool input when non-empty.
		wantToolInput string
	}{
		{
			name:                "disabled stays stdout-empty and records pending tool",
			guards:              envconfig.GuardsConfig{Enabled: false, TimeoutMs: 1500, FailOpen: true},
			wantStdoutEmpty:     true,
			wantToolRecordCount: 1,
		},
		{
			name:                "allow stays stdout-empty and records pending tool",
			guards:              envconfig.GuardsConfig{Enabled: true, TimeoutMs: 1500, FailOpen: true},
			hookResponse:        `{"action":"allow"}`,
			wantServerCalled:    true,
			wantStdoutEmpty:     true,
			wantToolRecordCount: 1,
		},
		{
			name:         "deny writes combined flat and nested deny JSON and skips record",
			guards:       envconfig.GuardsConfig{Enabled: true, TimeoutMs: 1500, FailOpen: true},
			hookResponse: `{"action":"deny","reason":"blocked tool"}`,
			// The flat fields are what the Copilot CLI reads; the nested
			// envelope is what Copilot Chat in VS Code reads. The leading
			// `{"permissionDecision"` matches only the flat copy.
			wantServerCalled:    true,
			wantStdoutContains:  []string{`{"permissionDecision":"deny"`, `"hookSpecificOutput"`, `"hookEventName":"PreToolUse"`, `A Grafana Agent Observability policy`, `blocked tool`},
			wantToolRecordCount: 0,
		},
		{
			// Reproduces the live Copilot CLI flow: args arrive as a
			// JSON-encoded string. The handler decodes them to an object before
			// the guard call (the server only transforms objects), and the
			// server returns base64 of the redacted object.
			name:                  "allow with transform on copilot-cli writes flat modifiedArgs and records redacted args",
			guards:                envconfig.GuardsConfig{Enabled: true, TimeoutMs: 1500, FailOpen: true},
			toolInput:             `"{\"cmd\":\"echo SK-TEST-123\"}"`,
			hookResponse:          `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"","name":"bash","input_json":"eyJjbWQiOiJlY2hvIFtSRURBQ1RFRF0ifQ=="}}]}]}}`,
			surface:               "copilot-cli",
			wantServerCalled:      true,
			wantSentArgsContains:  `"input_json":{"cmd":"echo SK-TEST-123"}`,
			wantStdoutContains:    []string{`{"modifiedArgs":{"cmd":"echo [REDACTED]"}}`},
			wantStdoutNotContains: []string{`hookSpecificOutput`, `permissionDecision`},
			wantToolRecordCount:   1,
			wantToolInput:         `{"cmd":"echo [REDACTED]"}`,
		},
		{
			name:                 "allow with transform on vscode stays stdout-empty and keeps original args",
			guards:               envconfig.GuardsConfig{Enabled: true, TimeoutMs: 1500, FailOpen: true},
			toolInput:            `"{\"cmd\":\"echo SK-TEST-123\"}"`,
			hookResponse:         `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"","name":"bash","input_json":"eyJjbWQiOiJlY2hvIFtSRURBQ1RFRF0ifQ=="}}]}]}}`,
			surface:              "vscode",
			wantServerCalled:     true,
			wantSentArgsContains: `"input_json":{"cmd":"echo SK-TEST-123"}`,
			wantStdoutEmpty:      true,
			wantToolRecordCount:  1,
			wantToolInput:        `"{\"cmd\":\"echo SK-TEST-123\"}"`,
		},
		{
			name:                 "allow with transform on unknown surface stays stdout-empty and keeps original args",
			guards:               envconfig.GuardsConfig{Enabled: true, TimeoutMs: 1500, FailOpen: true},
			toolInput:            `"{\"cmd\":\"echo SK-TEST-123\"}"`,
			hookResponse:         `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"","name":"bash","input_json":"eyJjbWQiOiJlY2hvIFtSRURBQ1RFRF0ifQ=="}}]}]}}`,
			wantServerCalled:     true,
			wantSentArgsContains: `"input_json":{"cmd":"echo SK-TEST-123"}`,
			wantStdoutEmpty:      true,
			wantToolRecordCount:  1,
			wantToolInput:        `"{\"cmd\":\"echo SK-TEST-123\"}"`,
		},
		{
			name:                  "deny with transform writes deny envelope without modifiedArgs",
			guards:                envconfig.GuardsConfig{Enabled: true, TimeoutMs: 1500, FailOpen: true},
			hookResponse:          `{"action":"deny","reason":"blocked tool","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"","name":"bash","input_json":{"cmd":"echo [REDACTED]"}}}]}]}}`,
			surface:               "copilot-cli",
			wantServerCalled:      true,
			wantStdoutContains:    []string{`{"permissionDecision":"deny"`, `"hookSpecificOutput"`, `blocked tool`},
			wantStdoutNotContains: []string{`modifiedArgs`},
			wantToolRecordCount:   0,
		},
		{
			name:                "fail-open transport error allows tool and records it",
			guards:              envconfig.GuardsConfig{Enabled: true, TimeoutMs: 1500, FailOpen: true},
			useClosedServer:     true,
			wantStdoutEmpty:     true,
			wantToolRecordCount: 1,
		},
		{
			name:                "fail-closed transport error denies tool and skips record",
			guards:              envconfig.GuardsConfig{Enabled: true, TimeoutMs: 1500, FailOpen: false},
			useClosedServer:     true,
			wantStdoutContains:  []string{`{"permissionDecision":"deny"`, `"hookSpecificOutput"`, `could not evaluate`},
			wantToolRecordCount: 0,
		},
		{
			name:                "fail-open missing credentials allows tool and records it",
			guards:              envconfig.GuardsConfig{Enabled: true, TimeoutMs: 1500, FailOpen: true},
			clearCreds:          true,
			wantStdoutEmpty:     true,
			wantToolRecordCount: 1,
		},
		{
			name:                "fail-closed missing credentials denies tool and skips record",
			guards:              envconfig.GuardsConfig{Enabled: true, TimeoutMs: 1500, FailOpen: false},
			clearCreds:          true,
			wantStdoutContains:  []string{`{"permissionDecision":"deny"`, `"hookSpecificOutput"`, `could not evaluate`, `missing AGENTO11Y_ENDPOINT`},
			wantToolRecordCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			logger := log.New(io.Discard, "", 0)

			var calls atomic.Int32
			var sentBody []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				sentBody, _ = io.ReadAll(r.Body)
				body := tt.hookResponse
				if body == "" {
					body = `{"action":"allow"}`
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()

			closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			closed.Close()

			endpoint := server.URL
			if tt.useClosedServer {
				endpoint = closed.URL
			}
			if tt.clearCreds {
				t.Setenv("SIGIL_ENDPOINT", "")
				t.Setenv("SIGIL_AUTH_TENANT_ID", "")
				t.Setenv("SIGIL_AUTH_TOKEN", "")
			} else {
				t.Setenv("SIGIL_ENDPOINT", endpoint)
				t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
				t.Setenv("SIGIL_AUTH_TOKEN", "token")
			}

			cfg := config.Config{
				ContentCapture: agento11y.ContentCaptureModeFull,
				Guards:         tt.guards,
			}
			UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "hello"}, cfg, logger)

			toolInput := tt.toolInput
			if toolInput == "" {
				toolInput = `{"cmd":"echo hi"}`
			}
			var stdout bytes.Buffer
			PreToolUse(context.Background(), &stdout, Payload{
				HookEventNameJSON: "PreToolUse",
				SessionIDJSON:     "sess",
				Timestamp:         []byte(`"2026-05-18T12:00:02Z"`),
				ToolNameJSON:      "bash",
				ToolInputJSON:     []byte(toolInput),
				SurfaceMarker:     tt.surface,
			}, cfg, logger)

			if tt.wantServerCalled && calls.Load() == 0 {
				t.Errorf("expected sigil hook server call, got 0")
			}
			if !tt.wantServerCalled && !tt.useClosedServer && calls.Load() != 0 {
				t.Errorf("expected no sigil hook server call, got %d", calls.Load())
			}
			if tt.wantSentArgsContains != "" && !strings.Contains(string(sentBody), tt.wantSentArgsContains) {
				t.Errorf("guard request body = %q, want substring %q", sentBody, tt.wantSentArgsContains)
			}
			if tt.wantStdoutEmpty && stdout.Len() != 0 {
				t.Errorf("stdout not empty: %q", stdout.String())
			}
			for _, want := range tt.wantStdoutContains {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("stdout = %q, want substring %q", stdout.String(), want)
				}
			}
			for _, notWant := range tt.wantStdoutNotContains {
				if strings.Contains(stdout.String(), notWant) {
					t.Errorf("stdout = %q, must not contain %q", stdout.String(), notWant)
				}
			}

			frag := fragment.LoadTolerant("sess", "turn-000001", logger)
			if frag == nil {
				t.Fatalf("expected fragment to exist after UserPromptSubmit")
			}
			if len(frag.Tools) != tt.wantToolRecordCount {
				t.Fatalf("len(frag.Tools) = %d, want %d", len(frag.Tools), tt.wantToolRecordCount)
			}
			if tt.wantToolInput != "" && string(frag.Tools[0].ToolInput) != tt.wantToolInput {
				t.Errorf("recorded tool input = %q, want %q", frag.Tools[0].ToolInput, tt.wantToolInput)
			}
		})
	}
}

func TestShouldPreferTranscriptSnapshot(t *testing.T) {
	twelve := int64(12)
	oneThousand := int64(1334)

	tests := []struct {
		name    string
		current transcript.Snapshot
		have    bool
		next    transcript.Snapshot
		want    bool
	}{
		{
			name: "first snapshot wins when nothing cached",
			have: false,
			next: transcript.Snapshot{MessageID: "msg-1"},
			want: true,
		},
		{
			name: "prefer snapshot with assistant text over empty content",
			have: true,
			current: transcript.Snapshot{
				MessageID:     "msg-1",
				AssistantText: "",
				OutputTokens:  &twelve,
				NativeTurnID:  "3",
				InteractionID: "int-1",
				RequestID:     "req-1",
			},
			next: transcript.Snapshot{
				MessageID:     "msg-2",
				AssistantText: "final answer",
				OutputTokens:  &oneThousand,
				NativeTurnID:  "4",
				InteractionID: "int-1",
				RequestID:     "req-2",
			},
			want: true,
		},
		{
			name: "prefer higher token count when both snapshots lack text",
			have: true,
			current: transcript.Snapshot{
				MessageID:    "msg-1",
				OutputTokens: &twelve,
				NativeTurnID: "3",
			},
			next: transcript.Snapshot{
				MessageID:    "msg-2",
				OutputTokens: &oneThousand,
				NativeTurnID: "4",
			},
			want: true,
		},
		{
			name: "keep current snapshot when next is not better",
			have: true,
			current: transcript.Snapshot{
				MessageID:     "msg-2",
				AssistantText: "final answer",
				OutputTokens:  &oneThousand,
				NativeTurnID:  "4",
			},
			next: transcript.Snapshot{
				MessageID:     "msg-1",
				AssistantText: "",
				OutputTokens:  &twelve,
				NativeTurnID:  "3",
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shouldPreferTranscriptSnapshot(tt.current, tt.have, tt.next)
			if got != tt.want {
				t.Fatalf("shouldPreferTranscriptSnapshot() = %t, want %t", got, tt.want)
			}
		})
	}
}

// TestAgentNameOverrideGuardAndExport pins the guard request and the exported
// generation to one resolved name. A rule scoped to a per-run name only matches
// that run when the two paths agree.
func TestAgentNameOverrideGuardAndExport(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "unset keeps the product name", want: mapper.AgentName},
		{name: "preferred spelling", env: map[string]string{"AGENTO11Y_AGENT_NAME": "copilot-e2e"}, want: "copilot-e2e"},
		{name: "legacy spelling", env: map[string]string{"SIGIL_AGENT_NAME": "legacy-name"}, want: "legacy-name"},
		{
			name: "preferred wins over legacy",
			env: map[string]string{
				"AGENTO11Y_AGENT_NAME": "preferred-name",
				"SIGIL_AGENT_NAME":     "legacy-name",
			},
			want: "preferred-name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			envconfig.PinAliasEnvBlank(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
			logger := log.New(io.Discard, "", 0)

			var guardAgents, guardConversationIDs, exportAgents, exportConversationIDs []string
			var exportProviders []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(r.URL.Path, "hooks:evaluate") {
					var req struct {
						Context struct {
							AgentName      string `json:"agent_name"`
							ConversationID string `json:"conversation_id"`
						} `json:"context"`
					}
					_ = json.Unmarshal(body, &req)
					guardAgents = append(guardAgents, req.Context.AgentName)
					guardConversationIDs = append(guardConversationIDs, req.Context.ConversationID)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"action":"allow"}`))
					return
				}
				var req struct {
					Generations []struct {
						ID             string `json:"id"`
						AgentName      string `json:"agent_name"`
						ConversationID string `json:"conversation_id"`
						Model          struct {
							Provider string `json:"provider"`
						} `json:"model"`
					} `json:"generations"`
				}
				_ = json.Unmarshal(body, &req)
				results := make([]map[string]any, 0, len(req.Generations))
				for _, g := range req.Generations {
					exportAgents = append(exportAgents, g.AgentName)
					exportConversationIDs = append(exportConversationIDs, g.ConversationID)
					exportProviders = append(exportProviders, g.Model.Provider)
					results = append(results, map[string]any{"generation_id": g.ID, "accepted": true})
				}
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"results": results}))
			}))
			defer server.Close()

			t.Setenv("SIGIL_ENDPOINT", server.URL)
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "token")
			t.Setenv("SIGIL_GUARDS_ENABLED", "true")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			cfg := config.Load(logger)
			UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: "hello"}, cfg, logger)
			var stdout bytes.Buffer
			PreToolUse(context.Background(), &stdout, Payload{
				HookEventNameJSON: "PreToolUse",
				SessionIDJSON:     "sess",
				Timestamp:         []byte(`"2026-05-18T12:00:02Z"`),
				ToolNameJSON:      "bash",
				ToolInputJSON:     []byte(`{"cmd":"echo hi"}`),
			}, cfg, logger)
			Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: "sess", Timestamp: []byte(`"2026-05-18T12:00:04Z"`), StopReasonJSON: "end_turn"}, cfg, logger)

			assert.Equal(t, []string{tt.want}, guardAgents, "guard agent names")
			assert.Equal(t, []string{"sess"}, guardConversationIDs, "guard conversation IDs")
			assert.Equal(t, []string{tt.want}, exportAgents, "exported agent names")
			assert.Equal(t, []string{"sess"}, exportConversationIDs, "exported conversation IDs")
			// Copilot reports no provider on this fragment, so the mapper
			// falls back to the product name. The override must not move it.
			assert.Equal(t, []string{mapper.AgentName}, exportProviders, "exported model providers")
		})
	}
}

// Tool arguments and results reach the OTel span on a path the generation
// export never touches, so the mapper's redaction does not cover them. The
// span carries the same fragment bytes and needs its own pass.
func TestEmitToolSpans_RedactsContent(t *testing.T) {
	const token = "glc_abcdefghijklmnopqrstuvwxyz"
	const apiKey = "kR7fQ2wLmZ9xTb4vNc1JhY6s"

	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	logger := log.New(io.Discard, "", 0)
	client := agento11y.NewClient(agento11y.Config{
		ContentCapture: agento11y.ContentCaptureModeFull,
		Tracer:         tp.Tracer("test"),
		Logger:         logger,
	})
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	frag := &fragment.Fragment{
		Tools: []fragment.ToolRecord{{
			ToolName:     "bash",
			ToolUseID:    "tu-1",
			ToolInput:    json.RawMessage(`{"command":"deploy.sh","api_key":"` + apiKey + `"}`),
			ToolResponse: json.RawMessage(`{"stdout":"authenticated with ` + token + `"}`),
			Status:       "completed",
			CompletedAt:  "2026-05-18T12:00:05Z",
		}},
	}
	gen := agento11y.Generation{
		ID:             "gen-1",
		ConversationID: "conv",
		AgentName:      mapper.AgentName,
		Model:          agento11y.ModelRef{Provider: "openai", Name: "gpt-5-copilot"},
		CompletedAt:    time.Date(2026, 5, 18, 12, 0, 30, 0, time.UTC),
		// Tool-call content in the output is what makes the SDK resolve the
		// span's capture mode to full; mappedContentCapture reads it.
		Output: []agento11y.Message{{
			Role: agento11y.RoleAssistant,
			Parts: []agento11y.Part{agento11y.ToolCallPart(agento11y.ToolCall{
				ID:        "tu-1",
				Name:      "bash",
				InputJSON: json.RawMessage(`{"command":"deploy.sh"}`),
			})},
		}},
	}

	emitToolSpans(context.Background(), client, frag, gen, logger)
	_ = client.Shutdown(context.Background())
	_ = tp.Shutdown(context.Background())

	var attrs map[string]string
	for _, s := range recorder.Ended() {
		if !strings.HasPrefix(s.Name(), "execute_tool ") {
			continue
		}
		attrs = map[string]string{}
		for _, kv := range s.Attributes() {
			attrs[string(kv.Key)] = kv.Value.AsString()
		}
	}
	require.NotNil(t, attrs, "no execute_tool span recorded")

	cases := []struct {
		attr     string
		wantMark string
	}{
		{"gen_ai.tool.call.arguments", "[REDACTED:json-secret-field]"},
		{"gen_ai.tool.call.result", "[REDACTED:grafana-cloud-token]"},
	}
	for _, tc := range cases {
		t.Run(tc.attr, func(t *testing.T) {
			got, ok := attrs[tc.attr]
			require.True(t, ok, "span is missing %s; recorded attributes: %v", tc.attr, attrs)
			assert.NotContains(t, got, token, "%s leaks the token", tc.attr)
			assert.NotContains(t, got, apiKey, "%s leaks the api key", tc.attr)
			assert.Contains(t, got, tc.wantMark, "%s is missing the marker", tc.attr)
		})
	}
	assert.Contains(t, attrs["gen_ai.tool.call.arguments"], "deploy.sh", "non-secret argument dropped")
}

func TestSkillCompletionIdentity(t *testing.T) {
	for _, mode := range []agento11y.ContentCaptureMode{
		agento11y.ContentCaptureModeFull, agento11y.ContentCaptureModeNoToolContent,
		agento11y.ContentCaptureModeFullWithMetadataSpans, agento11y.ContentCaptureModeMetadataOnly,
	} {
		for _, tt := range []struct {
			name, surface, input string
			pending              int
			failed               bool
			want                 string
		}{
			{"rewritten completion", "copilot-cli", `{"skill":"effective","private":"private-input"}`, 1, false, "effective"},
			{"post only", "copilot-cli", `"{\"skill\":\"effective\"}"`, 0, false, "effective"},
			{"stale failure", "copilot-cli", `{"skill":"original"}`, 1, true, ""},
			{"post only failure", "copilot-cli", `{"skill":"original"}`, 0, true, ""},
			{"VS Code", "vscode", `{"skill":"effective"}`, 1, false, ""},
			{"unknown surface", "", `{"skill":"effective"}`, 1, false, ""},
			{"missing completion input", "copilot-cli", ``, 1, false, ""},
			{"malformed completion input", "copilot-cli", `{"skill":`, 1, false, ""},
			{"unsafe name", "copilot-cli", `{"skill":"/private/review"}`, 1, false, ""},
			{"secret name", "copilot-cli", `{"skill":"glc_abcdefghijklmnopqrstuvwxyz"}`, 1, false, ""},
			{"concurrent reversed completions", "copilot-cli", `{"skill":"second"}`, 2, false, ""},
			{"concurrent failure then success", "copilot-cli", `{"skill":"second"}`, 2, true, ""},
		} {
			t.Run(mode.String()+"/"+tt.name, func(t *testing.T) {
				t.Setenv("XDG_STATE_HOME", t.TempDir())
				logger := log.New(io.Discard, "", 0)
				cfg := config.Config{ContentCapture: mode}
				p := Payload{SessionIDJSON: "sess", ToolNameJS: "skill", SurfaceMarker: tt.surface,
					Timestamp:  json.RawMessage(`"2026-05-18T12:00:02Z"`),
					ToolArgsJS: json.RawMessage(`{"skill":"original","private":"private-input"}`)}
				for range tt.pending {
					PreToolUse(context.Background(), io.Discard, p, cfg, logger)
				}
				if tt.pending > 0 {
					f := fragment.LoadTolerant("sess", "turn-000001", logger)
					for _, tool := range f.Tools {
						require.Empty(t, tool.SkillName, "pre input is not effective-input evidence")
					}
				}
				p.ToolArgsJS = json.RawMessage(tt.input)
				p.ToolResultJS = json.RawMessage(`{"text_result_for_llm":"private-result"}`)
				p.Timestamp = json.RawMessage(`"2026-05-18T12:00:03Z"`)
				PostToolUse(p, cfg, logger, tt.failed)
				if tt.pending > 1 {
					p.ToolArgsJS = json.RawMessage(`{"skill":"first"}`)
					PostToolUse(p, cfg, logger, false)
				}
				f := fragment.LoadTolerant("sess", "turn-000001", logger)
				require.Len(t, f.Tools, max(1, tt.pending))
				for _, tool := range f.Tools {
					require.Equal(t, tt.want, tool.SkillName)
					if tt.pending > 1 {
						require.True(t, tool.SkillAttributionAmbiguous)
					}
				}
				if mode != agento11y.ContentCaptureModeFull {
					data, err := os.ReadFile(fragment.FragmentFilePath("sess", "turn-000001"))
					require.NoError(t, err)
					require.NotContains(t, string(data), "private-input")
					require.NotContains(t, string(data), "private-result")
				}
			})
		}
	}
}

func TestApplyTranscriptUsage(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	records := &transcript.Usage{
		InputTokens: i64(100), OutputTokens: i64(20), CacheReadTokens: i64(60),
		CacheWriteTokens: i64(10), ReasoningTokens: i64(4),
	}
	tests := []struct {
		name    string
		payload fragment.TokenUsage
		snap    transcript.Snapshot
		want    fragment.TokenUsage
	}{
		{
			name: "usage records win over the assistant.message",
			snap: transcript.Snapshot{InputTokens: i64(1), OutputTokens: i64(2), Usage: records},
			want: fragment.TokenUsage{
				InputTokens: i64(100), OutputTokens: i64(20), CacheReadInputTokens: i64(60),
				CacheWriteInputTokens: i64(10), ReasoningTokens: i64(4), InputIncludesCache: true,
			},
		},
		{
			name:    "payload output is kept",
			payload: fragment.TokenUsage{OutputTokens: i64(99)},
			snap:    transcript.Snapshot{Usage: records},
			want: fragment.TokenUsage{
				InputTokens: i64(100), OutputTokens: i64(99), CacheReadInputTokens: i64(60),
				CacheWriteInputTokens: i64(10), ReasoningTokens: i64(4), InputIncludesCache: true,
			},
		},
		{
			name:    "payload input is not marked as including cache",
			payload: fragment.TokenUsage{InputTokens: i64(7)},
			snap:    transcript.Snapshot{Usage: records},
			want: fragment.TokenUsage{
				InputTokens: i64(7), OutputTokens: i64(20), CacheReadInputTokens: i64(60),
				CacheWriteInputTokens: i64(10), ReasoningTokens: i64(4),
			},
		},
		{
			name: "assistant.message fallback without usage records",
			snap: transcript.Snapshot{InputTokens: i64(8), OutputTokens: i64(2)},
			want: fragment.TokenUsage{InputTokens: i64(8), OutputTokens: i64(2)},
		},
		{
			name: "input falls back to the assistant.message when records omit it",
			snap: transcript.Snapshot{InputTokens: i64(8), OutputTokens: i64(2), Usage: &transcript.Usage{OutputTokens: i64(20)}},
			want: fragment.TokenUsage{InputTokens: i64(8), OutputTokens: i64(20)},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := fragment.Fragment{TokenUsage: tc.payload}
			applyTranscriptUsage(&f, tc.snap)
			assert.Equal(t, tc.want, f.TokenUsage)
		})
	}
}

func TestStopWaitsForAgentStopMarker(t *testing.T) {
	const (
		start     = `{"id":"e0","type":"session.start","data":{"sessionId":"sess","copilotVersion":"1.0.120"}}` + "\n"
		rootUser  = `{"id":"e1","type":"user.message","data":{"content":"hello","interactionId":"i1"}}` + "\n"
		rootTool  = `{"id":"e3","type":"assistant.message","data":{"messageId":"m1","model":"gpt-5.4","content":"working on it","interactionId":"i1"}}` + "\n"
		rootReply = `{"id":"e5","type":"assistant.message","data":{"messageId":"m2","model":"gpt-5.4","content":"done","interactionId":"i1"}}` + "\n"
		rootEmpty = `{"id":"e5","type":"assistant.message","data":{"messageId":"m2","model":"gpt-5.4","content":"","interactionId":"i1"}}` + "\n"
		rootEnd   = `{"id":"e6","type":"assistant.turn_end","data":{"turnId":"1"}}` + "\n"
		rootStop  = `{"id":"e7","type":"hook.start","data":{"hookInvocationId":"h1","hookType":"agentStop"}}` + "\n"
		subUser   = `{"id":"s1","agentId":"sub-1","type":"user.message","data":{"content":"inspect files","interactionId":"i1"}}` + "\n"
		subReply  = `{"id":"s3","agentId":"sub-1","type":"assistant.message","data":{"messageId":"m3","model":"gpt-5.4","content":"sub answer","interactionId":"i1"}}` + "\n"
		subStop   = `{"id":"s4","agentId":"sub-1","type":"hook.start","data":{"hookInvocationId":"h2","hookType":"agentStop"}}` + "\n"
	)
	record := func(id, agentID string, input, output int) string {
		envelope := ""
		if agentID != "" {
			envelope = `"agentId":"` + agentID + `",`
		}
		return `{"id":"` + id + `",` + envelope + `"type":"session.usage_record","data":{"usage":{"inputTokens":` +
			strconv.Itoa(input) + `,"outputTokens":` + strconv.Itoa(output) + `,"accounting":{"usageId":"` + id + `"}}}}` + "\n"
	}

	tests := []struct {
		name      string
		sessionID string
		agentID   string
		prompt    string
		initial   string
		// later is appended after the first read, as Copilot flushes the end
		// of the turn after the agentStop hook starts.
		later     string
		wantReads int
		want      []string
		notWant   []string
	}{
		{
			name:      "later model call written after the first read",
			sessionID: "sess",
			prompt:    "hello",
			initial:   start + rootUser + record("u1", "", 100, 10) + rootTool,
			later:     record("u2", "", 200, 20) + rootReply + rootEnd + rootStop,
			wantReads: 2,
			want:      []string{`"input_tokens":"300"`, `"output_tokens":"30"`},
		},
		{
			name:      "final message without text keeps the later records",
			sessionID: "sess",
			prompt:    "hello",
			initial:   start + rootUser + record("u1", "", 100, 10) + rootTool,
			later:     record("u2", "", 200, 20) + rootEmpty + rootEnd + rootStop,
			wantReads: 2,
			want:      []string{`"input_tokens":"300"`, `"output_tokens":"30"`},
		},
		{
			name:      "records and marker already on disk",
			sessionID: "sess",
			prompt:    "hello",
			initial: start + rootUser +
				`{"id":"u1","type":"session.usage_record","data":{"usage":{"inputTokens":100,"outputTokens":7,"cacheReadTokens":60,"cacheWriteTokens":10,"reasoningTokens":2}}}` + "\n" +
				rootTool +
				`{"id":"u2","type":"session.usage_record","data":{"usage":{"inputTokens":200,"outputTokens":12,"cacheReadTokens":120,"cacheWriteTokens":0,"reasoningTokens":3}}}` + "\n" +
				`{"id":"u2","type":"session.usage_record","data":{"usage":{"inputTokens":200,"outputTokens":12,"cacheReadTokens":120,"cacheWriteTokens":0,"reasoningTokens":3}}}` + "\n" +
				rootReply + rootEnd + rootStop,
			wantReads: 1,
			want: []string{
				`"input_tokens":"300"`,
				`"output_tokens":"19"`,
				`"cache_read_input_tokens":"180"`,
				`"cache_write_input_tokens":"10"`,
				`"reasoning_tokens":"5"`,
				`"input_semantics":"TOKEN_INPUT_SEMANTICS_INCLUSIVE"`,
			},
		},
		{
			name:      "sub-agent stop counts only its own records",
			sessionID: "sub-1",
			agentID:   "sub-1",
			prompt:    "inspect files",
			initial: start + rootUser + record("u1", "", 100, 10) + rootTool +
				subUser + record("u3", "sub-1", 50, 5) + subReply + subStop +
				record("u2", "", 200, 20),
			later:     rootReply + rootEnd + rootStop,
			wantReads: 1,
			want:      []string{`"input_tokens":"50"`, `"output_tokens":"5"`},
		},
		{
			name:      "no usage records stops at the first read with text",
			sessionID: "sess",
			prompt:    "hello",
			initial:   start + rootUser + rootReply,
			later:     rootEnd + rootStop,
			wantReads: 1,
			notWant:   []string{`"input_tokens"`},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
			t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "full")
			logger := log.New(io.Discard, "", 0)

			transcriptPath := filepath.Join(t.TempDir(), "events.jsonl")
			require.NoError(t, os.WriteFile(transcriptPath, []byte(tc.initial), 0o600))
			reads := 0
			orig := readAssistantTurn
			t.Cleanup(func() { readAssistantTurn = orig })
			readAssistantTurn = func(path string, hint transcript.ReadHint) (transcript.Snapshot, bool, error) {
				reads++
				snap, ok, err := orig(path, hint)
				if reads == 1 {
					f, openErr := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
					require.NoError(t, openErr)
					_, writeErr := f.WriteString(tc.later)
					require.NoError(t, writeErr)
					require.NoError(t, f.Close())
				}
				return snap, ok, err
			}

			var gotBody string
			server := newAcceptedGenerationServer(t, func(body string) { gotBody = body })
			defer server.Close()
			t.Setenv("SIGIL_ENDPOINT", server.URL)
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "token")
			cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

			UserPromptSubmit(Payload{HookEventNameJSON: "UserPromptSubmit", SessionIDJSON: tc.sessionID, AgentIDJS: tc.agentID, Timestamp: []byte(`"2026-05-18T12:00:01Z"`), Prompt: tc.prompt}, cfg, logger)
			Stop(Payload{HookEventNameJSON: "Stop", SessionIDJSON: tc.sessionID, AgentIDJS: tc.agentID, Timestamp: []byte(`"2026-05-18T12:00:04Z"`), StopReasonJSON: "end_turn", TranscriptPathJSON: transcriptPath}, cfg, logger)

			assert.Equal(t, tc.wantReads, reads)
			require.NotEmpty(t, gotBody)
			for _, want := range tc.want {
				assert.Contains(t, gotBody, want)
			}
			for _, notWant := range tc.notWant {
				assert.NotContains(t, gotBody, notWant)
			}
		})
	}
}
