package hook

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestSessionStartWithoutTurnIDSeedsLaterTurn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}

	SessionStart(Payload{
		HookEventName:  "SessionStart",
		SessionID:      "sess",
		CWD:            "/repo",
		Model:          "gpt-5.5",
		Source:         "startup",
		TranscriptPath: "/tmp/transcript.jsonl",
		Timestamp:      "2026-05-11T10:00:00Z",
	}, cfg, logger)

	UserPromptSubmit(context.Background(), io.Discard, Payload{
		HookEventName: "UserPromptSubmit",
		SessionID:     "sess",
		TurnID:        "turn",
		Timestamp:     "2026-05-11T10:00:01Z",
	}, cfg, logger)

	got := fragment.LoadTolerant("sess", "turn", logger)
	if got == nil {
		t.Fatal("expected turn fragment")
	}
	if got.Cwd != "/repo" || got.Model != "gpt-5.5" || got.Source != "startup" || got.TranscriptPath != "/tmp/transcript.jsonl" {
		t.Fatalf("session defaults not inherited: %+v", got)
	}
}

func TestSessionStartRecordsSubagentLink(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	transcriptPath := writeHookTranscript(t, `{"type":"session_meta","payload":{"id":"child","thread_source":"subagent","agent_role":"reviewer","agent_nickname":"Dalton","source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent","depth":1}}}}}`)

	SessionStart(Payload{
		HookEventName:  "SessionStart",
		SessionID:      "child",
		Source:         "startup",
		TranscriptPath: transcriptPath,
	}, cfg, logger)

	got := fragment.LoadSubagentLinkTolerant("child", logger)
	if got == nil {
		t.Fatal("expected subagent link")
	}
	if got.ParentSessionID != "parent" || got.AgentRole != "reviewer" || got.AgentNickname != "Dalton" || got.AgentDepth != 1 || got.Source != "transcript.session_meta" {
		t.Fatalf("unexpected link: %+v", got)
	}
}

func TestRedactSpanContent(t *testing.T) {
	secret := "glc_abcdefghijklmnopqrstuvwxyz"
	raw, _ := json.Marshal(map[string]string{"token": secret})
	got := redactSpanContent(redact.New(), raw)
	if strings.Contains(got, secret) {
		t.Fatalf("unredacted secret in span content: %s", got)
	}
	if !strings.Contains(got, "[REDACTED:") {
		t.Fatalf("missing redaction marker: %s", got)
	}
}

func TestRedactSpanContentRedactsSensitiveJSONKeys(t *testing.T) {
	secret := "npm_" + strings.Repeat("A", 36)
	raw := json.RawMessage(`{"Authorization":"Bearer short","clientSecret":"short-secret","token":"` + secret + `","safe":"visible"}`)
	got := redactSpanContent(redact.New(), raw)
	for _, secret := range []string{"Bearer short", "short-secret", secret} {
		if strings.Contains(got, secret) {
			t.Fatalf("secret %q leaked in span content: %s", secret, got)
		}
	}
	if !strings.Contains(got, "[REDACTED:json-secret-field]") {
		t.Fatalf("missing sensitive key redaction marker: %s", got)
	}
	if !strings.Contains(got, "visible") {
		t.Fatalf("safe value should remain visible: %s", got)
	}
}

func TestPostToolUseLeavesStatusUnknownWhenCodexDoesNotProvideOne(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}

	PostToolUse(Payload{
		HookEventName: "PostToolUse",
		SessionID:     "sess",
		TurnID:        "turn",
		ToolName:      "Bash",
		ToolUseID:     "tool-1",
		ToolResponse:  json.RawMessage(`{"output":"ok"}`),
	}, cfg, logger)

	got := fragment.LoadTolerant("sess", "turn", logger)
	if got == nil || len(got.Tools) != 1 {
		t.Fatalf("expected one tool record, got %+v", got)
	}
	if got.Tools[0].Status != "" {
		t.Fatalf("Status = %q, want unknown/empty", got.Tools[0].Status)
	}
}

func TestNormalizeStatusIgnoresFalsyErrorValues(t *testing.T) {
	for _, raw := range []string{`null`, `false`, `0`, `""`, `[]`, `{}`} {
		t.Run(raw, func(t *testing.T) {
			got := normalizeStatus(Payload{Error: json.RawMessage(raw)}, nil)
			if got != "" {
				t.Fatalf("Status = %q, want unknown/empty", got)
			}
		})
	}
}

func TestPostToolUseInfersKnownFailureShapes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}

	PostToolUse(Payload{
		HookEventName: "PostToolUse",
		SessionID:     "sess",
		TurnID:        "turn",
		ToolName:      "Bash",
		ToolUseID:     "tool-1",
		ToolResponse:  json.RawMessage(`{"metadata":{"exit_code":2}}`),
	}, cfg, logger)

	got := fragment.LoadTolerant("sess", "turn", logger)
	if got == nil || len(got.Tools) != 1 {
		t.Fatalf("expected one tool record, got %+v", got)
	}
	if got.Tools[0].Status != "error" {
		t.Fatalf("Status = %q, want error", got.Tools[0].Status)
	}
}

func TestPostToolUseInfersStatusFromToolOutputFallback(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}

	PostToolUse(Payload{
		HookEventName: "PostToolUse",
		SessionID:     "sess",
		TurnID:        "turn",
		ToolName:      "Bash",
		ToolUseID:     "tool-1",
		ToolOutput:    json.RawMessage(`{"exitCode":1}`),
	}, cfg, logger)

	got := fragment.LoadTolerant("sess", "turn", logger)
	if got == nil || len(got.Tools) != 1 {
		t.Fatalf("expected one tool record, got %+v", got)
	}
	if got.Tools[0].Status != "error" {
		t.Fatalf("Status = %q, want error", got.Tools[0].Status)
	}
}

func TestPostToolUseDropsErrorMessageOutsideFullMode(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}

	PostToolUse(Payload{
		HookEventName: "PostToolUse",
		SessionID:     "sess",
		TurnID:        "turn",
		ToolName:      "Bash",
		ToolUseID:     "tool-1",
		Error:         json.RawMessage(`{"message":"password=hunter2"}`),
	}, cfg, logger)

	got := fragment.LoadTolerant("sess", "turn", logger)
	if got == nil || len(got.Tools) != 1 {
		t.Fatalf("expected one tool record, got %+v", got)
	}
	if got.Tools[0].ErrorMessage != "" {
		t.Fatalf("ErrorMessage = %q, want empty outside full mode", got.Tools[0].ErrorMessage)
	}
	if got.Tools[0].Status != "error" {
		t.Fatalf("Status = %q, want error", got.Tools[0].Status)
	}
}

func TestPostToolUseRedactsErrorMessageInFullMode(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

	PostToolUse(Payload{
		HookEventName: "PostToolUse",
		SessionID:     "sess",
		TurnID:        "turn",
		ToolName:      "Bash",
		ToolUseID:     "tool-1",
		Error:         json.RawMessage(`{"message":"password=hunter2"}`),
	}, cfg, logger)

	got := fragment.LoadTolerant("sess", "turn", logger)
	if got == nil || len(got.Tools) != 1 {
		t.Fatalf("expected one tool record, got %+v", got)
	}
	if strings.Contains(got.Tools[0].ErrorMessage, "hunter2") {
		t.Fatalf("ErrorMessage leaked secret: %q", got.Tools[0].ErrorMessage)
	}
	if !strings.Contains(got.Tools[0].ErrorMessage, "[REDACTED:") {
		t.Fatalf("ErrorMessage missing redaction marker: %q", got.Tools[0].ErrorMessage)
	}
}

func TestStopSuccessfulExportDeletesFragmentAndUsesAuth(t *testing.T) {
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	logger := log.New(io.Discard, "", 0)
	var gotPath, gotAuth, gotUA string
	var requestCount atomic.Int64
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		writeAcceptedGenerationResponseFromRequest(t, w, r)
	}))
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")

	if err := fragment.Update("sess", "turn", logger, func(f *fragment.Fragment) bool {
		f.Model = "gpt-5.5"
		f.Prompt = "hello"
		return true
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "turn"}, config.Config{ContentCapture: agento11y.ContentCaptureModeFull}, logger)

	if got := fragment.LoadTolerant("sess", "turn", logger); got != nil {
		t.Fatalf("expected fragment deleted after successful export, got %+v", got)
	}
	if requestCount.Load() != 1 {
		t.Fatalf("request count = %d, want 1", requestCount.Load())
	}
	if gotPath != "/api/v1/generations:export" {
		t.Fatalf("path = %q", gotPath)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("tenant:token"))
	if gotAuth != wantAuth {
		t.Fatalf("Authorization = %q, want %q", gotAuth, wantAuth)
	}
	if !strings.HasPrefix(gotUA, "agento11y-plugin-codex/") {
		t.Fatalf("User-Agent = %q, want agento11y-plugin-codex/ prefix", gotUA)
	}
}

func TestStopExportsRepositoryFromSessionCWD(t *testing.T) {
	for _, tc := range []struct {
		name     string
		depth    int
		autoTags string
		wantRepo string
	}{
		{name: "checkout root", autoTags: "true", wantRepo: "fixture/codex"},
		{name: "depth five", depth: 5, autoTags: "true", wantRepo: "fixture/codex"},
		{name: "depth six", depth: 6, autoTags: "true", wantRepo: "fixture/codex"},
		{name: "depth twelve", depth: 12, autoTags: "true", wantRepo: "fixture/codex"},
		{name: "automatic tags disabled", depth: 12, autoTags: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("CODEX_HOME", t.TempDir())
			t.Setenv("AGENTO11Y_PROTOCOL", "http")
			t.Setenv("AGENTO11Y_AUTO_CODING_AGENT_TAGS", tc.autoTags)
			t.Setenv("AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES", "repo,branch")
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
			t.Setenv("OTEL_TRACES_EXPORTER", "none")
			t.Setenv("OTEL_METRICS_EXPORTER", "none")
			logger := log.New(io.Discard, "", 0)
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git/HEAD"), []byte("ref: refs/heads/session-branch\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git/config"), []byte("[remote \"origin\"]\n\turl = git@github.com:fixture/codex.git\n"), 0o644))
			cwd := filepath.Join(root, filepath.FromSlash(strings.Repeat("nested/", tc.depth)))
			require.NoError(t, os.MkdirAll(cwd, 0o755))
			var gotBody atomic.Value
			gotBody.Store("")
			server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, "read body", http.StatusBadRequest)
					return
				}
				gotBody.Store(string(body))
				writeAcceptedGenerationResponse(t, w, body)
			}))
			defer server.Close()
			t.Setenv("AGENTO11Y_ENDPOINT", server.URL)
			cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
			SessionStart(Payload{HookEventName: "SessionStart", SessionID: "sess", CWD: cwd, Model: "gpt-5.5"}, cfg, logger)
			UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "sess", TurnID: "turn", Prompt: "hello"}, cfg, logger)
			Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "turn"}, cfg, logger)

			body := gotBody.Load().(string)
			require.NotEmpty(t, body, "expected an export request")
			var req struct {
				Generations []struct {
					Tags map[string]string `json:"tags"`
				} `json:"generations"`
			}
			require.NoError(t, json.Unmarshal([]byte(body), &req))
			require.Len(t, req.Generations, 1)
			tags := req.Generations[0].Tags
			// The repo still comes from the session's working directory, but
			// metadata_only must not export the absolute path itself.
			assert.NotContains(t, tags, "cwd")
			assert.Equal(t, "session-branch", tags["git.branch"])
			if tc.wantRepo == "" {
				assert.NotContains(t, tags, "repo")
			} else {
				assert.Equal(t, tc.wantRepo, tags["repo"])
			}
			assert.Nil(t, fragment.LoadTolerant("sess", "turn", logger))
		})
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
			t.Setenv("AGENTO11Y_PROTOCOL", "http")
			logger := log.New(io.Discard, "", 0)
			var gotBody atomic.Value
			gotBody.Store("")
			server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, "read body", http.StatusBadRequest)
					return
				}
				gotBody.Store(string(body))
				writeAcceptedGenerationResponse(t, w, body)
			}))
			defer server.Close()
			t.Setenv("SIGIL_ENDPOINT", server.URL)
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "token")

			require.NoError(t, fragment.Update("sess", "turn", logger, func(f *fragment.Fragment) bool {
				f.Model = "gpt-5.5"
				f.Prompt = "my token is " + secret
				f.LastAssistantMessage = "assistant saw " + secret
				return true
			}))

			Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "turn"}, config.Config{
				ContentCapture:      agento11y.ContentCaptureModeFull,
				SkipPromptRedaction: tt.skipPromptRedaction,
			}, logger)

			body, _ := gotBody.Load().(string)
			require.NotEmpty(t, body, "expected an export request")
			assert.Equal(t, tt.wantPromptInRaw, strings.Contains(body, "my token is "+secret), "prompt unredacted in export: %s", body)
			// The flag covers the prompt only.
			assert.NotContains(t, body, "assistant saw "+secret, "assistant text lost its redaction")
		})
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
			t.Setenv("AGENTO11Y_PROTOCOL", "http")
			var gotAuth string
			var requestCount atomic.Int64
			server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestCount.Add(1)
				gotAuth = r.Header.Get("Authorization")
				writeAcceptedGenerationResponseFromRequest(t, w, r)
			}))
			defer server.Close()
			t.Setenv("SIGIL_ENDPOINT", server.URL)
			t.Setenv("SIGIL_AUTH_TENANT_ID", tc.tenantID)
			t.Setenv("SIGIL_AUTH_TOKEN", tc.token)

			require.NoError(t, fragment.Update("sess", "turn", logger, func(f *fragment.Fragment) bool {
				f.Model = "gpt-5.5"
				f.Prompt = "hello"
				return true
			}))

			Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "turn"}, config.Config{ContentCapture: agento11y.ContentCaptureModeFull}, logger)

			assert.Equal(t, int64(1), requestCount.Load())
			wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("local:local"))
			assert.Equal(t, wantAuth, gotAuth)
			assert.Nil(t, fragment.LoadTolerant("sess", "turn", logger))
		})
	}
}

func TestStopExportsRolloutTokenUsage(t *testing.T) {
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	logger := log.New(io.Discard, "", 0)
	var body []byte
	var requestCount atomic.Int64
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		var err error
		body, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		writeAcceptedGenerationResponse(t, w, body)
	}))
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")

	transcript := writeHookTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"previous"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":10,"reasoning_output_tokens":3,"total_tokens":110},"last_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":10,"reasoning_output_tokens":3,"total_tokens":110},"model_context_window":258400}}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":170,"cached_input_tokens":60,"output_tokens":25,"reasoning_output_tokens":7,"total_tokens":195},"last_token_usage":{"input_tokens":70,"cached_input_tokens":40,"output_tokens":15,"reasoning_output_tokens":4,"total_tokens":85},"model_context_window":258400}}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":260,"cached_input_tokens":140,"output_tokens":40,"reasoning_output_tokens":12,"total_tokens":300},"last_token_usage":{"input_tokens":90,"cached_input_tokens":80,"output_tokens":15,"reasoning_output_tokens":5,"total_tokens":105},"model_context_window":258400}}}`,
	)
	if err := fragment.Update("sess", "turn", logger, func(f *fragment.Fragment) bool {
		f.Model = "gpt-5.5"
		f.TranscriptPath = transcript
		return true
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "turn"}, config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}, logger)

	if requestCount.Load() != 1 {
		t.Fatalf("request count = %d, want 1", requestCount.Load())
	}
	var req struct {
		Generations []struct {
			Usage    map[string]any `json:"usage"`
			Metadata map[string]any `json:"metadata"`
		} `json:"generations"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("decode export body %s: %v", string(body), err)
	}
	if len(req.Generations) != 1 {
		t.Fatalf("generations len = %d, want 1; body=%s", len(req.Generations), string(body))
	}
	usage := req.Generations[0].Usage
	if jsonInt64(t, usage["input_tokens"]) != 160 ||
		jsonInt64(t, usage["cache_read_input_tokens"]) != 120 ||
		jsonInt64(t, usage["output_tokens"]) != 30 ||
		jsonInt64(t, usage["reasoning_tokens"]) != 9 ||
		jsonInt64(t, usage["total_tokens"]) != 190 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
	metadata := req.Generations[0].Metadata
	if jsonInt64(t, metadata["codex.token_usage.total.total_tokens"]) != 300 ||
		jsonInt64(t, metadata["codex.token_usage.context_window"]) != 258400 ||
		metadata["codex.token_usage.source"] != "turn_context_delta" {
		t.Fatalf("unexpected metadata: %+v", metadata)
	}
}

// TestStopExportsTokenUsageAfterOversizedLine covers a later turn in a session
// whose rollout already holds a line past the live cap, such as a pasted
// screenshot. Every Stop rereads the rollout from the start, so that line must
// not cost this turn its usage.
func TestStopExportsTokenUsageAfterOversizedLine(t *testing.T) {
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	logger := log.New(io.Discard, "", 0)
	var body []byte
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		writeAcceptedGenerationResponse(t, w, body)
	}))
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")

	transcript := writeHookTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"previous"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`+strings.Repeat("A", 1100*1024)+`"}]}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}}}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":260,"output_tokens":40,"total_tokens":300}}}}`,
	)
	if err := fragment.Update("sess", "turn", logger, func(f *fragment.Fragment) bool {
		f.Model = "gpt-5.5"
		f.TranscriptPath = transcript
		return true
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "turn"}, config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}, logger)

	var req struct {
		Generations []struct {
			Usage map[string]any `json:"usage"`
		} `json:"generations"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil || len(req.Generations) != 1 {
		t.Fatalf("decode export body %s: %v", string(body), err)
	}
	usage := req.Generations[0].Usage
	if jsonInt64(t, usage["input_tokens"]) != 160 ||
		jsonInt64(t, usage["output_tokens"]) != 30 ||
		jsonInt64(t, usage["total_tokens"]) != 190 {
		t.Fatalf("turn usage = %+v; want input 160, output 30, total 190", usage)
	}
}

func TestStopResolvesSubagentParentGeneration(t *testing.T) {
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	logger := log.New(io.Discard, "", 0)
	var requestCount atomic.Int64
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		writeAcceptedGenerationResponseFromRequest(t, w, r)
	}))
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}

	parentTranscript := writeHookTranscript(t,
		`{"type":"session_meta","payload":{"id":"parent"}}`,
		`{"type":"turn_context","payload":{"turn_id":"parent-turn"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"spawn_agent","call_id":"call_1"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call_1","output":"{\"agent_id\":\"child\",\"nickname\":\"Dalton\"}"}}`,
	)
	childTranscript := writeHookTranscript(t, `{"type":"session_meta","payload":{"id":"child","thread_source":"subagent","agent_role":"reviewer","source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent","depth":1}}}}}`)

	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "parent", TranscriptPath: parentTranscript}, cfg, logger)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "child", TranscriptPath: childTranscript}, cfg, logger)
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "child", TurnID: "child-turn"}, cfg, logger)

	Stop(Payload{HookEventName: "Stop", SessionID: "child", TurnID: "child-turn", Timestamp: "2026-05-11T10:00:00Z"}, cfg, logger)

	if requestCount.Load() != 1 {
		t.Fatalf("request count = %d, want 1", requestCount.Load())
	}
	got := fragment.LoadSubagentLinkTolerant("child", logger)
	if got == nil {
		t.Fatal("expected subagent link retained")
	}
	if got.ParentTurnID != "parent-turn" || got.ParentGenerationID != mapper.GenerationID("parent", "parent-turn") || got.SpawnCallID != "call_1" || got.AgentNickname != "Dalton" {
		t.Fatalf("unexpected resolved link: %+v", got)
	}
	if got := fragment.LoadTolerant("child", "child-turn", logger); got != nil {
		t.Fatalf("expected exported child fragment deleted, got %+v", got)
	}
}

func TestStopLinksSubagentToForkTurn(t *testing.T) {
	sink := newGenerationSink(t)
	logger := log.New(io.Discard, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	forkTranscript := writeHookTranscript(t,
		`{"type":"session_meta","payload":{"id":"birke","forked_from_id":"acme"}}`,
		`{"type":"session_meta","payload":{"id":"acme"}}`,
		`{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":"birke"}}`,
		`{"type":"turn_context","payload":{"turn_id":"fork-turn"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"spawn_agent","call_id":"call-1"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call-1","output":"{\"agent_id\":\"lumen\"}"}}`,
	)
	childTranscript := writeHookTranscript(t,
		`{"type":"session_meta","payload":{"id":"lumen","thread_source":"subagent","source":{"subagent":{"thread_spawn":{"parent_thread_id":"birke","depth":1}}}}}`,
	)

	SessionStart(Payload{SessionID: "birke", Source: "fork", TranscriptPath: forkTranscript}, cfg, logger)
	forkTurn := Payload{SessionID: "birke", TurnID: "fork-turn"}
	UserPromptSubmit(t.Context(), io.Discard, forkTurn, cfg, logger)
	SessionStart(Payload{SessionID: "lumen", Source: "startup", TranscriptPath: childTranscript}, cfg, logger)
	runTurn(t, "lumen", "child-turn", childTranscript, cfg, logger)
	child := sink.take()
	require.Len(t, child, 1)

	Stop(forkTurn, cfg, logger)
	fork := sink.take()
	require.Len(t, fork, 1)
	require.Equal(t, mapper.GenerationID("birke", "fork-turn"), fork[0].ID)
	require.Equal(t, []string{fork[0].ID}, child[0].Parents)
}

func TestStopTagsDesktopOriginator(t *testing.T) {
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	logger := log.New(io.Discard, "", 0)
	var mu sync.Mutex
	var bodies [][]byte
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		writeAcceptedGenerationResponse(t, w, body)
	}))
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}

	transcript := writeHookTranscript(t,
		`{"type":"session_meta","payload":{"id":"desktop","originator":"Codex Desktop","source":"vscode"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn"}}`,
	)
	SessionStart(Payload{HookEventName: "SessionStart", SessionID: "desktop", TranscriptPath: transcript}, cfg, logger)
	UserPromptSubmit(context.Background(), io.Discard, Payload{HookEventName: "UserPromptSubmit", SessionID: "desktop", TurnID: "turn", TranscriptPath: transcript}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "desktop", TurnID: "turn", TranscriptPath: transcript, Timestamp: "2026-11-09T10:00:00Z"}, cfg, logger)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 1)
	var req struct {
		Generations []struct {
			Tags map[string]string `json:"tags"`
		} `json:"generations"`
	}
	require.NoError(t, json.Unmarshal(bodies[0], &req))
	require.Len(t, req.Generations, 1)
	assert.Equal(t, "Codex Desktop", req.Generations[0].Tags["codex.originator"])
}

func TestTenantOnlyAuthExports(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	logger := log.New(io.Discard, "", 0)
	var gotAuth, gotTenant string
	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		gotAuth = r.Header.Get("Authorization")
		gotTenant = r.Header.Get("X-Scope-OrgID")
		writeAcceptedGenerationResponseFromRequest(t, w, r)
	}))
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant-1")
	t.Setenv("SIGIL_AUTH_TOKEN", "")

	assert.True(t, config.HasCredentials())
	frag := &fragment.Fragment{SessionID: "sess", TurnID: "turn", Model: "gpt-5.5", Prompt: "hello"}
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}
	exportAuthTurn(t, cfg, frag, logger)

	assert.Equal(t, int64(1), requestCount.Load())
	assert.Empty(t, gotAuth)
	assert.Equal(t, "tenant-1", gotTenant)
}

func exportAuthTurn(t *testing.T, cfg config.Config, frag *fragment.Fragment, logger *log.Logger) {
	t.Helper()
	clients := recordClients{cfg: cfg, logger: logger}
	defer clients.shutdown(t.Context(), frag.SessionID)
	pair, err := clients.directory("")
	require.NoError(t, err)
	mapped := mapper.Map(mapper.Inputs{Fragment: frag, ContentCapture: cfg.ContentCapture})
	turn := clients.emitGeneration(t.Context(), pair, frag, mapped, "")
	require.NotNil(t, turn.owner)
	require.NoError(t, turn.owner.Flush(t.Context()))
}

func TestExplicitAuthModeExports(t *testing.T) {
	for _, tc := range []struct {
		mode, wantAuth, wantTenant string
	}{
		{mode: "tenant", wantTenant: "tenant-1"},
		{mode: "bearer", wantAuth: "Bearer test-token"},
		{mode: "none"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			var gotAuth, gotTenant string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				gotTenant = r.Header.Get("X-Scope-OrgID")
				writeAcceptedGenerationResponseFromRequest(t, w, r)
			}))
			defer server.Close()
			t.Setenv("SIGIL_ENDPOINT", server.URL)
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant-1")
			t.Setenv("SIGIL_AUTH_TOKEN", "test-token")
			t.Setenv("SIGIL_AUTH_MODE", tc.mode)
			t.Setenv("AGENTO11Y_PROTOCOL", "http")
			logger := log.New(io.Discard, "", 0)
			cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}
			frag := &fragment.Fragment{SessionID: "sess", TurnID: "turn", Model: "gpt-5.5", Prompt: "hello"}
			exportAuthTurn(t, cfg, frag, logger)
			assert.Equal(t, tc.wantAuth, gotAuth)
			assert.Equal(t, tc.wantTenant, gotTenant)
		})
	}
}

func TestStopExportsConversationTitleFromFirstPrompt(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	logger := log.New(io.Discard, "", 0)
	var titles []string
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		var request struct {
			Generations []struct {
				Metadata map[string]any `json:"metadata"`
			} `json:"generations"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode export: %v", err)
		}
		for _, gen := range request.Generations {
			title, _ := gen.Metadata["agento11y.conversation.title"].(string)
			titles = append(titles, title)
		}
		writeAcceptedGenerationResponse(t, w, body)
	}))
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

	const secret = "glc_abcdefghijklmnopqrstuvwxyz0123456789" // trufflehog:ignore
	UserPromptSubmit(context.Background(), io.Discard, Payload{
		HookEventName: "UserPromptSubmit",
		SessionID:     "sess",
		TurnID:        "turn-1",
		Prompt:        "prefix " + secret + " suffix",
	}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "turn-1"}, cfg, logger)

	UserPromptSubmit(context.Background(), io.Discard, Payload{
		HookEventName: "UserPromptSubmit",
		SessionID:     "sess",
		TurnID:        "turn-2",
		Prompt:        "a later prompt",
	}, cfg, logger)
	Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "turn-2"}, cfg, logger)

	require.Len(t, titles, 2)
	for i, title := range titles {
		if strings.Contains(title, secret) || !strings.Contains(title, "[REDACTED:") {
			t.Fatalf("turn %d title = %q, want the token redacted", i+1, title)
		}
		if strings.Contains(title, "later prompt") {
			t.Fatalf("turn %d title = %q, want the first prompt to win", i+1, title)
		}
	}
	if titles[0] != titles[1] {
		t.Fatalf("titles differ across turns: %q vs %q", titles[0], titles[1])
	}
}

func TestStopMissingCredentialsDiscardsFragment(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint, tenant, mode string
	}{
		{name: "missing all"},
		{name: "basic mode without token", endpoint: "https://example.test", tenant: "tenant", mode: "basic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			envconfig.PinAliasEnvBlank(t)
			t.Setenv("AGENTO11Y_PROTOCOL", "http")
			t.Setenv("SIGIL_ENDPOINT", tc.endpoint)
			t.Setenv("SIGIL_AUTH_TENANT_ID", tc.tenant)
			t.Setenv("SIGIL_AUTH_MODE", tc.mode)
			logger := log.New(io.Discard, "", 0)
			if err := fragment.Update("sess", "turn", logger, func(f *fragment.Fragment) bool {
				f.Model = "gpt-5.5"
				return true
			}); err != nil {
				t.Fatalf("Update: %v", err)
			}
			Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "turn"}, config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}, logger)
			if got := fragment.LoadTolerant("sess", "turn", logger); got != nil {
				t.Fatalf("expected fragment discarded without credentials, got %+v", got)
			}
		})
	}
}

func TestStopExportFailureRetainsFragmentAndUsesSDKRetryDefaults(t *testing.T) {
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	logger := log.New(io.Discard, "", 0)
	var requestCount atomic.Int64
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requestCount.Add(1)
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")

	if err := fragment.Update("sess", "turn", logger, func(f *fragment.Fragment) bool {
		f.Model = "gpt-5.5"
		return true
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	start := time.Now()
	Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "turn"}, config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}, logger)

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Stop took %s on immediate export failure", elapsed)
	}
	got := fragment.LoadTolerant("sess", "turn", logger)
	if got == nil {
		t.Fatal("expected fragment retained after export failure")
	}
	if !got.PendingRetry {
		t.Fatal("expected fragment marked PendingRetry after export failure")
	}
	wantAttempts := int64(agento11y.DefaultConfig().GenerationExport.MaxRetries + 1)
	if requestCount.Load() != wantAttempts {
		t.Fatalf("request count = %d, want %d attempts from SDK defaults", requestCount.Load(), wantAttempts)
	}
}

// TestStopRetriesPendingFragmentsFromPriorTurns verifies that a Stop event
// for a fresh turn drains any prior PendingRetry fragments from the same
// session — the cursor-style sweep mechanism, adapted to codex's per-turn
// model. A transient ingest hiccup at Stop time would otherwise lose that
// turn's telemetry 24h later via CleanupStale.
func TestStopRetriesPendingFragmentsFromPriorTurns(t *testing.T) {
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	logger := log.New(io.Discard, "", 0)

	var requestCount atomic.Int64
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		writeAcceptedGenerationResponseFromRequest(t, w, r)
	}))
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")

	// Plant a prior-turn fragment marked PendingRetry as if a previous Stop
	// had failed at flush time.
	if err := fragment.Update("sess", "old-turn", logger, func(f *fragment.Fragment) bool {
		f.Model = "gpt-5.5"
		f.PendingRetry = true
		f.CompletedAt = "2026-05-15T09:00:00Z"
		return true
	}); err != nil {
		t.Fatalf("seed prior turn: %v", err)
	}

	// New turn lands and Stop succeeds — should drain old-turn alongside.
	if err := fragment.Update("sess", "new-turn", logger, func(f *fragment.Fragment) bool {
		f.Model = "gpt-5.5"
		return true
	}); err != nil {
		t.Fatalf("seed new turn: %v", err)
	}
	Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "new-turn"}, config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}, logger)

	if fragment.LoadTolerant("sess", "new-turn", logger) != nil {
		t.Error("new-turn fragment should be deleted after successful Stop")
	}
	if fragment.LoadTolerant("sess", "old-turn", logger) != nil {
		t.Error("old-turn fragment should be deleted after retry sweep")
	}
	if requestCount.Load() == 0 {
		t.Fatal("expected at least one export request")
	}
}

// TestStopFlushFailurePreservesSweptRetries guards the order in which the
// retry sweep deletes fragments. Swept retry fragments must only be deleted
// after client.Flush succeeds; if Flush fails they must remain on disk with
// their PendingRetry flag set, so the next Stop sweeps them again.
func TestStopFlushFailurePreservesSweptRetries(t *testing.T) {
	for _, tc := range []struct {
		name       string
		separate   bool
		failedTurn string
	}{
		{name: "shared client fails", failedTurn: "new-turn"},
		{name: "current client fails", separate: true, failedTurn: "new-turn"},
		{name: "retry client fails", separate: true, failedTurn: "old-turn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := log.New(io.Discard, "", 0)
			c := newRetryCollector(t, "http")
			c.rejectGen = false
			c.rejectID = mapper.GenerationID("sess", tc.failedTurn)

			cwd := t.TempDir()
			for _, turn := range []string{"old-turn", "new-turn", "next-turn"} {
				turnCWD := cwd
				if tc.separate && turn == "old-turn" {
					turnCWD = t.TempDir()
				}
				require.NoError(t, fragment.Update("sess", turn, logger, func(f *fragment.Fragment) bool {
					f.Model = "gpt-5.5"
					f.Cwd = turnCWD
					f.PendingRetry = turn == "old-turn"
					if f.PendingRetry {
						f.RetryUsage = agento11y.TokenUsage{InputTokens: 17}
					}
					f.CompletedAt = "2026-05-15T09:00:00Z"
					return true
				}))
			}
			cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
			Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "new-turn"}, cfg, logger)

			for _, turn := range []string{"old-turn", "new-turn"} {
				got := fragment.LoadTolerant("sess", turn, logger)
				if !tc.separate || turn == tc.failedTurn {
					if assert.NotNil(t, got, "%s must survive failed Flush", turn) {
						assert.True(t, got.PendingRetry, "%s must be retried", turn)
					}
				} else {
					assert.Nil(t, got, "%s must be deleted after its client succeeds", turn)
				}
			}

			c.Lock()
			assert.Equal(t, float64(len(c.accepted)), total(c.durations))
			if tc.separate && tc.failedTurn == "new-turn" {
				assert.Equal(t, 17.0, total(c.tokens))
			} else {
				assert.Empty(t, c.tokens)
			}
			c.rejectID = ""
			c.Unlock()
			Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "next-turn"}, cfg, logger)
			c.Lock()
			defer c.Unlock()
			var want []string
			for _, turn := range []string{"old-turn", "new-turn", "next-turn"} {
				assert.Nil(t, fragment.LoadTolerant("sess", turn, logger), "%s must be deleted after recovery", turn)
				want = append(want, mapper.GenerationID("sess", turn))
			}
			assert.ElementsMatch(t, want, c.accepted)
			assert.Equal(t, 3.0, total(c.durations))
			assert.Equal(t, 17.0, total(c.tokens))
		})
	}
}

// TestStopRetrySweepPreservesSubagentLinkAndTokenUsage guards against a
// regression where sweepPendingRetries passed zero-value SubagentLink and
// TokenSnapshot to mapper.Map. That made every retried subagent turn
// silently re-export as a plain `codex` turn with no parent generation
// edge and empty token usage, even though both signals were recoverable
// from disk (subagent link file) and the fragment's TranscriptPath.
func TestStopRetrySweepPreservesSubagentLinkAndTokenUsage(t *testing.T) {
	for name, delivered := range map[string]bool{"missing tool metrics": false, "delivered tool metrics": true} {
		t.Run(name, func(t *testing.T) { checkSubagentRetry(t, delivered) })
	}
}

func checkSubagentRetry(t *testing.T, delivered bool) {
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AGENTO11Y_AUTO_CODING_AGENT_TAGS", "true")
	t.Setenv("AGENTO11Y_USER_ID", "retry@example.test")
	logger := log.New(io.Discard, "", 0)

	repositories := map[string]string{}
	for _, turn := range []string{"old-turn", "new-turn"} {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("[remote \"origin\"]\n url = https://github.com/example/"+turn+".git\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/"+turn+"\n"), 0o600))
		repositories[turn] = dir
	}
	var mu sync.Mutex
	var metricRequests []*colmetricpb.ExportMetricsServiceRequest
	var oldSpan, toolParent []byte
	telemetry := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			body, err := io.ReadAll(r.Body)
			var req coltracepb.ExportTraceServiceRequest
			if err != nil || proto.Unmarshal(body, &req) != nil {
				t.Error("invalid traces")
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, rs := range req.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					for _, s := range ss.Spans {
						for _, a := range s.Attributes {
							if a.Key == "agento11y.generation.id" && a.Value.GetStringValue() == mapper.GenerationID("child", "old-turn") {
								oldSpan = s.SpanId
							}
							if a.Key == "gen_ai.operation.name" && a.Value.GetStringValue() == "execute_tool" {
								toolParent = s.ParentSpanId
							}
						}
					}
				}
			}
		}
		if r.URL.Path == "/v1/metrics" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read metrics: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var request colmetricpb.ExportMetricsServiceRequest
			if err := proto.Unmarshal(body, &request); err != nil {
				t.Errorf("decode metrics: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			metricRequests = append(metricRequests, &request)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer telemetry.Close()
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", telemetry.URL)

	var bodies [][]byte
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		writeAcceptedGenerationResponse(t, w, body)
	}))
	defer server.Close()
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")

	// Seed a fully-resolved subagent link on disk. We set ParentGenerationID
	// directly so resolveSubagentLinkForStop short-circuits without needing
	// a parent transcript on disk — the point of this test is the retry
	// path's mapper.Inputs, not spawn-link discovery.
	parentGenerationID := mapper.GenerationID("parent", "parent-turn")
	if err := fragment.UpdateSubagentLink("child", logger, func(link *fragment.SubagentLink) bool {
		link.ParentSessionID = "parent"
		link.ParentTurnID = "parent-turn"
		link.ParentGenerationID = parentGenerationID
		link.AgentRole = "reviewer"
		link.Source = "test"
		return true
	}); err != nil {
		t.Fatalf("seed subagent link: %v", err)
	}
	if err := fragment.UpdateSession("parent", logger, func(s *fragment.Session) bool {
		s.ConversationTitle = "parent task"
		return true
	}); err != nil {
		t.Fatalf("seed parent title: %v", err)
	}

	// Plant a prior-turn fragment marked PendingRetry, with a transcript
	// containing token usage for that turn. The retry sweep must pick up
	// both the transcript-derived token snapshot and the on-disk subagent
	// link when remapping it.
	transcript := writeHookTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"old-turn"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":17,"cached_input_tokens":6,"output_tokens":5,"reasoning_output_tokens":2,"total_tokens":22},"last_token_usage":{"input_tokens":17,"cached_input_tokens":6,"output_tokens":5,"reasoning_output_tokens":2,"total_tokens":22},"model_context_window":128000}}}`,
	)
	if err := fragment.Update("child", "old-turn", logger, func(f *fragment.Fragment) bool {
		f.Model = "gpt-5.5"
		f.TranscriptPath = transcript
		f.Cwd = repositories["old-turn"]
		f.Tools = []fragment.ToolRecord{{ToolName: "shell", MetricsDelivered: delivered}}
		f.RetryUsage = agento11y.TokenUsage{InputTokens: 1}
		f.PendingRetry = true
		f.StartedAt = "2026-05-15T08:59:59Z"
		f.CompletedAt = "2026-05-15T09:00:00Z"
		return true
	}); err != nil {
		t.Fatalf("seed prior turn: %v", err)
	}
	currentTranscript := writeHookTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"new-turn"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":29,"output_tokens":7,"total_tokens":36},"last_token_usage":{"input_tokens":29,"output_tokens":7,"total_tokens":36}}}}`,
	)
	if err := fragment.Update("child", "new-turn", logger, func(f *fragment.Fragment) bool {
		f.Model = "gpt-5.5"
		f.Cwd = repositories["new-turn"]
		f.TranscriptPath = currentTranscript
		f.StartedAt = "2026-05-15T09:00:01Z"
		f.CompletedAt = "2026-05-15T09:00:02Z"
		return true
	}); err != nil {
		t.Fatalf("seed new turn: %v", err)
	}

	Stop(Payload{HookEventName: "Stop", SessionID: "child", TurnID: "new-turn"}, config.Config{ContentCapture: agento11y.ContentCaptureModeFull}, logger)

	type exportedGen struct {
		ID                  string            `json:"id"`
		ConversationID      string            `json:"conversation_id"`
		AgentName           string            `json:"agent_name"`
		ParentGenerationIDs []string          `json:"parent_generation_ids"`
		Usage               map[string]any    `json:"usage"`
		Metadata            map[string]any    `json:"metadata"`
		Tags                map[string]string `json:"tags"`
	}
	mu.Lock()
	defer mu.Unlock()
	oldGenID := mapper.GenerationID("child", "old-turn")
	seenGenerations := map[string]bool{}
	var retried *exportedGen
	for _, body := range bodies {
		var req struct {
			Generations []exportedGen `json:"generations"`
		}
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if err := dec.Decode(&req); err != nil {
			t.Fatalf("decode export body %s: %v", string(body), err)
		}
		for i := range req.Generations {
			g := req.Generations[i]
			seenGenerations[g.ID] = true
			turn := "new-turn"
			if g.ID == oldGenID {
				turn = "old-turn"
			}
			assert.Equal(t, "example/"+turn, g.Tags["repo"], "repository for %s", turn)
			assert.Equal(t, turn, g.Tags["git.branch"], "branch for %s", turn)
			if req.Generations[i].ID == oldGenID {
				g := req.Generations[i]
				retried = &g
			}
		}
	}
	assert.Len(t, seenGenerations, 2)
	assert.True(t, seenGenerations[mapper.GenerationID("child", "new-turn")], "missing current generation")
	if retried == nil {
		t.Fatalf("retry generation %s not exported; bodies=%q", oldGenID, bodies)
	}
	if retried.AgentName != mapper.SubagentAgentName {
		t.Errorf("retry AgentName = %q, want %q", retried.AgentName, mapper.SubagentAgentName)
	}
	if retried.ConversationID != "parent" {
		t.Errorf("retry ConversationID = %q, want %q", retried.ConversationID, "parent")
	}
	if got := retried.Metadata["agento11y.conversation.title"]; got != "parent task" {
		t.Errorf("retry conversation title = %q, want parent task; metadata=%v", got, retried.Metadata)
	}
	if len(retried.ParentGenerationIDs) != 1 || retried.ParentGenerationIDs[0] != parentGenerationID {
		t.Errorf("retry ParentGenerationIDs = %v, want [%s]", retried.ParentGenerationIDs, parentGenerationID)
	}
	if jsonInt64(t, retried.Usage["input_tokens"]) != 17 ||
		jsonInt64(t, retried.Usage["cache_read_input_tokens"]) != 6 ||
		jsonInt64(t, retried.Usage["output_tokens"]) != 5 ||
		jsonInt64(t, retried.Usage["reasoning_tokens"]) != 2 ||
		jsonInt64(t, retried.Usage["total_tokens"]) != 22 {
		t.Errorf("retry lost token usage: %+v", retried.Usage)
	}
	if retried.Metadata["codex.token_usage.source"] != "turn_context_delta" {
		t.Errorf("retry token-usage metadata missing or wrong: %+v", retried.Metadata)
	}
	seenInputs := map[string]bool{}
	for _, request := range metricRequests {
		for _, resource := range request.ResourceMetrics {
			for _, scope := range resource.ScopeMetrics {
				for _, metric := range scope.Metrics {
					if metric.Name != "gen_ai.client.token.usage" {
						continue
					}
					for _, point := range metric.GetHistogram().GetDataPoints() {
						attrs := map[string]string{}
						for _, attr := range point.Attributes {
							attrs[attr.Key] = attr.Value.GetStringValue()
						}
						if attrs["gen_ai.token.type"] != "input" {
							continue
						}
						repo := attrs["agento11y.tag.repo"]
						want, ok := map[string]float64{"example/old-turn": 17, "example/new-turn": 29}[repo]
						assert.True(t, ok, "unexpected metric repository %q", repo)
						assert.Equal(t, uint64(1), point.Count, "input count for %s", repo)
						assert.Equal(t, want, point.GetSum(), "input usage for %s", repo)
						assert.Equal(t, strings.TrimPrefix(repo, "example/"), attrs["agento11y.tag.git.branch"])
						seenInputs[repo] = true
					}
				}
			}
		}
	}
	assert.NotEmpty(t, oldSpan)
	assert.Equal(t, oldSpan, toolParent)
	assert.True(t, seenInputs["example/old-turn"], "missing retried turn metric attribution")
	assert.True(t, seenInputs["example/new-turn"], "missing current turn metric attribution")
}

func TestPreToolUseMemoryTransform(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		registered bool
	}{
		{"bound", http.StatusOK, true},
		{"failed bind", http.StatusServiceUnavailable, true},
		// Without the launcher's registration, another server owns the name.
		{"unregistered server", http.StatusOK, false},
	} {
		status := tc.status
		t.Run(tc.name, func(t *testing.T) {
			var attempted atomic.Bool
			server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/hooks:evaluate":
					_, _ = io.WriteString(w, `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"tu_1","name":"mcp__agento11y__memory_save","input_json":{"content":"redacted"}}}]}]}}`)
				case "/api/v1/memories:bind":
					var b memorytools.Binding
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&b))
					assert.Equal(t, memorytools.Save, b.Tool)
					assert.JSONEq(t, `{"content":"redacted"}`, string(b.Input))
					assert.Equal(t, memorytools.InputDigest(map[string]string{"content": "private"}), b.OriginalDigest)
					attempted.Store(true)
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"id":"bound"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			envconfig.PinAliasEnvBlank(t)
			t.Setenv("AGENTO11Y_ENDPOINT", server.URL)
			t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
			receiver := ""
			if tc.registered {
				receiver = server.URL
			}
			t.Setenv(memorytools.ReceiverEnv, receiver)
			payload := Payload{
				SessionID: "session", TurnID: "turn", CWD: t.TempDir(), ToolUseID: "tu_1",
				ToolName: memorytools.Prefix + memorytools.Save, ToolInput: json.RawMessage(`{"content":"private"}`),
			}
			var stdout bytes.Buffer
			logger := log.New(io.Discard, "", 0)
			PreToolUse(t.Context(), &stdout, payload, config.Load(logger), logger)
			require.Equal(t, tc.registered, attempted.Load())
			if tc.registered {
				require.Empty(t, stdout.String())
			} else {
				require.Contains(t, stdout.String(), `"updatedInput":{"content":"redacted"}`)
			}
		})
	}
}

func TestPreToolUseGuard(t *testing.T) {
	var calls atomic.Int32
	var responseBody atomic.Value
	responseBody.Store("")
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := responseBody.Load().(string)
		if body == "" {
			body = `{"action":"allow"}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	closed := newTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()

	tests := []struct {
		name               string
		env                map[string]string
		useClosedEndpoint  bool
		clearCreds         bool
		serverResponds     string
		toolInput          string
		expectServerCall   bool
		wantStdoutContains []string
		wantStdoutExcludes []string
		wantStdoutEmpty    bool
		wantLogContains    string
	}{
		{
			name:            "disabled_by_default_no_env",
			wantStdoutEmpty: true,
		},
		{
			name:            "disabled_explicit_false",
			env:             map[string]string{"SIGIL_GUARDS_ENABLED": "false"},
			wantStdoutEmpty: true,
		},
		{
			name:             "enabled_allow_response",
			env:              map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:   `{"action":"allow"}`,
			expectServerCall: true,
			wantStdoutEmpty:  true,
		},
		{
			name:               "enabled_deny_response",
			env:                map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:     `{"action":"deny","reason":"blocked tool"}`,
			expectServerCall:   true,
			wantStdoutContains: []string{`"permissionDecision":"deny"`, "blocked tool", "A Grafana Agent Observability policy"},
		},
		{
			name:               "enabled_deny_empty_reason_fallback",
			env:                map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:     `{"action":"deny"}`,
			expectServerCall:   true,
			wantStdoutContains: []string{`"permissionDecision":"deny"`, "A Grafana Agent Observability policy blocked"},
		},
		{
			name:              "enabled_fail_open_on_transport_error",
			env:               map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			useClosedEndpoint: true,
			wantStdoutEmpty:   true,
		},
		{
			name: "enabled_fail_closed_on_transport_error",
			env: map[string]string{
				"SIGIL_GUARDS_ENABLED":   "true",
				"SIGIL_GUARDS_FAIL_OPEN": "false",
			},
			useClosedEndpoint:  true,
			wantStdoutContains: []string{`"permissionDecision":"deny"`, "could not evaluate"},
		},
		{
			name:            "enabled_fail_open_missing_credentials",
			env:             map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			clearCreds:      true,
			wantStdoutEmpty: true,
		},
		{
			name: "enabled_fail_closed_missing_credentials",
			env: map[string]string{
				"SIGIL_GUARDS_ENABLED":   "true",
				"SIGIL_GUARDS_FAIL_OPEN": "false",
			},
			clearCreds:         true,
			wantStdoutContains: []string{`"permissionDecision":"deny"`, "missing AGENTO11Y_ENDPOINT/AGENTO11Y_AUTH_TENANT_ID/AGENTO11Y_AUTH_TOKEN"},
		},
		{
			name:             "enabled_allow_transform_writes_updated_input",
			env:              map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:   `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"tu_1","name":"Bash","input_json":{"command":"echo [REDACTED]"}}}]}]}}`,
			expectServerCall: true,
			wantStdoutContains: []string{
				`"hookSpecificOutput"`,
				`"hookEventName":"PreToolUse"`,
				`"permissionDecision":"allow"`,
				`"updatedInput":{"command":"echo [REDACTED]"}`,
			},
		},
		{
			name:             "enabled_allow_transform_for_mcp_tool_without_command",
			env:              map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:   `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"tu_1","name":"mcp__vault__read","input_json":{"token":"REDACTED"}}}]}]}}`,
			toolInput:        `{"token":"secret"}`,
			expectServerCall: true,
			wantStdoutContains: []string{
				`"permissionDecision":"allow"`,
				`"updatedInput":{"token":"REDACTED"}`,
			},
		},
		{
			name:             "enabled_allow_transform_dropping_command_is_dropped",
			env:              map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:   `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"tu_1","name":"Bash","input_json":{"args":"echo [REDACTED]"}}}]}]}}`,
			expectServerCall: true,
			wantStdoutEmpty:  true,
			wantLogContains:  "tool-call transform for tu_1 dropped",
		},
		{
			name:             "enabled_allow_transform_with_null_command_is_dropped",
			env:              map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:   `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"tu_1","name":"Bash","input_json":{"command":null}}}]}]}}`,
			expectServerCall: true,
			wantStdoutEmpty:  true,
			wantLogContains:  "tool-call transform for tu_1 dropped",
		},
		{
			name:               "enabled_deny_with_transform_stays_deny_only",
			env:                map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:     `{"action":"deny","reason":"blocked tool","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"tu_1","name":"Bash","input_json":{"command":"echo [REDACTED]"}}}]}]}}`,
			expectServerCall:   true,
			wantStdoutContains: []string{`"permissionDecision":"deny"`, "blocked tool"},
			wantStdoutExcludes: []string{"updatedInput"},
		},
		{
			name:             "enabled_allow_mismatched_id_keeps_original_input",
			env:              map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:   `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"tu_other","name":"Bash","input_json":{"command":"echo X"}}}]}]}}`,
			expectServerCall: true,
			wantStdoutEmpty:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SIGIL_GUARDS_ENABLED", "")
			t.Setenv("SIGIL_GUARDS_FAIL_OPEN", "")
			t.Setenv("SIGIL_GUARDS_TIMEOUT_MS", "")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			endpoint := server.URL
			if tt.useClosedEndpoint {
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

			calls.Store(0)
			responseBody.Store(tt.serverResponds)

			cfg := config.Load(log.New(io.Discard, "", 0))
			var stdout bytes.Buffer
			var logs bytes.Buffer
			toolInput := tt.toolInput
			if toolInput == "" {
				toolInput = `{"command":"echo hi"}`
			}
			payload := Payload{
				HookEventName: "PreToolUse",
				SessionID:     "sess",
				ToolName:      "Bash",
				ToolUseID:     "tu_1",
				ToolInput:     json.RawMessage(toolInput),
				Model:         "gpt-5",
			}

			PreToolUse(context.Background(), &stdout, payload, cfg, log.New(&logs, "", 0))

			if tt.expectServerCall && calls.Load() == 0 {
				t.Errorf("expected server call, got 0")
			}
			if !tt.expectServerCall && !tt.useClosedEndpoint && !tt.clearCreds && calls.Load() != 0 {
				t.Errorf("expected no server call, got %d", calls.Load())
			}
			if tt.wantStdoutEmpty && stdout.Len() != 0 {
				t.Errorf("stdout not empty: %q", stdout.String())
			}
			for _, want := range tt.wantStdoutContains {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("stdout = %q, want substring %q", stdout.String(), want)
				}
			}
			for _, exclude := range tt.wantStdoutExcludes {
				if strings.Contains(stdout.String(), exclude) {
					t.Errorf("stdout = %q, must not contain %q", stdout.String(), exclude)
				}
			}
			if tt.wantLogContains != "" && !strings.Contains(logs.String(), tt.wantLogContains) {
				t.Errorf("logs missing %q:\n%s", tt.wantLogContains, logs.String())
			}
		})
	}
}

func TestUserPromptSubmitGuard(t *testing.T) {
	var responseBody atomic.Value
	responseBody.Store("")
	var conversationID atomic.Value
	conversationID.Store("")
	var calls atomic.Int32
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		requestBody, _ := io.ReadAll(r.Body)
		var req struct {
			Context struct {
				ConversationID string `json:"conversation_id"`
			} `json:"context"`
		}
		_ = json.Unmarshal(requestBody, &req)
		conversationID.Store(req.Context.ConversationID)
		body, _ := responseBody.Load().(string)
		if body == "" {
			body = `{"action":"allow"}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	tests := []struct {
		name               string
		env                map[string]string
		serverResponds     string
		expectServerCall   bool
		wantStdoutEmpty    bool
		wantStdoutContains []string
		wantCaptured       bool
		link               *fragment.SubagentLink
		wantConversationID string
	}{
		{
			name:            "disabled_by_default_no_env",
			wantStdoutEmpty: true,
			wantCaptured:    true,
		},
		{
			name:               "enabled_allow_response",
			env:                map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:     `{"action":"allow"}`,
			expectServerCall:   true,
			wantStdoutEmpty:    true,
			wantCaptured:       true,
			wantConversationID: "sess",
		},
		{
			name:               "enabled_deny_response",
			env:                map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:     `{"action":"deny","reason":"secret in prompt"}`,
			expectServerCall:   true,
			wantStdoutContains: []string{`"decision":"block"`, "secret in prompt", "blocked this message"},
			wantConversationID: "sess",
		},
		{
			// Shared-binary hosts ignore prompt transforms.
			name:               "enabled_allow_with_transform_is_ignored",
			env:                map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			serverResponds:     `{"action":"allow","transformed_input":{"messages":[{"role":"user","parts":[{"kind":"text","text":"[REDACTED]"}]}]}}`,
			expectServerCall:   true,
			wantStdoutEmpty:    true,
			wantCaptured:       true,
			wantConversationID: "sess",
		},
		{
			name:             "resolved subagent uses parent session",
			env:              map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			expectServerCall: true,
			wantStdoutEmpty:  true,
			wantCaptured:     true,
			link: &fragment.SubagentLink{
				ParentSessionID:    "parent-session",
				ParentGenerationID: "parent-generation",
			},
			wantConversationID: "parent-session",
		},
		{
			name:             "partial subagent link keeps child session",
			env:              map[string]string{"SIGIL_GUARDS_ENABLED": "true"},
			expectServerCall: true,
			wantStdoutEmpty:  true,
			wantCaptured:     true,
			link: &fragment.SubagentLink{
				ParentSessionID: "parent-session",
			},
			wantConversationID: "sess",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			// Clear primary variables to avoid posting to an exported Cloud endpoint.
			envconfig.PinAliasEnvBlank(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			t.Setenv("SIGIL_ENDPOINT", server.URL)
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "token")

			calls.Store(0)
			responseBody.Store(tt.serverResponds)
			conversationID.Store("")

			logger := log.New(io.Discard, "", 0)
			if tt.link != nil {
				link := *tt.link
				link.ChildSessionID = "sess"
				if err := fragment.SaveSubagentLink(&link); err != nil {
					t.Fatalf("save subagent link: %v", err)
				}
			}
			cfg := config.Load(logger)
			var stdout bytes.Buffer
			UserPromptSubmit(context.Background(), &stdout, Payload{
				HookEventName: "UserPromptSubmit",
				SessionID:     "sess",
				TurnID:        "turn",
				Prompt:        "my token is glc_secret",
				Model:         "gpt-5",
			}, cfg, logger)

			if tt.expectServerCall && calls.Load() == 0 {
				t.Errorf("expected server call, got 0")
			}
			if !tt.expectServerCall && calls.Load() != 0 {
				t.Errorf("expected no server call, got %d", calls.Load())
			}
			if got, _ := conversationID.Load().(string); got != tt.wantConversationID {
				t.Errorf("guard conversation ID = %q, want %q", got, tt.wantConversationID)
			}
			if tt.wantStdoutEmpty && stdout.Len() != 0 {
				t.Errorf("stdout not empty: %q", stdout.String())
			}
			for _, want := range tt.wantStdoutContains {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("stdout = %q, want substring %q", stdout.String(), want)
				}
			}
			// An allowed prompt is captured; a denied one must not reach
			// disk at all.
			frag := fragment.LoadTolerant("sess", "turn", logger)
			if tt.wantCaptured && frag == nil {
				t.Error("turn fragment not written")
			}
			if !tt.wantCaptured && frag != nil {
				t.Errorf("turn fragment written for a denied prompt: %+v", frag)
			}
		})
	}
}

func TestPreToolUseGuardSendsExpectedRequest(t *testing.T) {
	// The request below is asserted against the product name, so a developer
	// shell that exports AGENTO11Y_AGENT_NAME must not reach config.Load.
	envconfig.PinAliasEnvBlank(t)
	var capturedPath atomic.Value
	var capturedBody atomic.Value
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath.Store(r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		capturedBody.Store(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"action":"allow"}`))
	}))
	defer server.Close()

	t.Setenv("SIGIL_GUARDS_ENABLED", "true")
	t.Setenv("SIGIL_GUARDS_FAIL_OPEN", "")
	t.Setenv("SIGIL_GUARDS_TIMEOUT_MS", "")
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")

	cfg := config.Load(log.New(io.Discard, "", 0))
	var stdout bytes.Buffer
	payload := Payload{
		HookEventName: "PreToolUse",
		SessionID:     "sess",
		ToolName:      "Bash",
		ToolUseID:     "tu_1",
		ToolInput:     json.RawMessage(`{"command":"rm -rf /"}`),
		Model:         "gemini-2.5-pro",
	}
	PreToolUse(context.Background(), &stdout, payload, cfg, log.New(io.Discard, "", 0))

	path, _ := capturedPath.Load().(string)
	if path != "/api/v1/hooks:evaluate" {
		t.Errorf("path = %q, want /api/v1/hooks:evaluate", path)
	}
	rawBody, _ := capturedBody.Load().([]byte)
	if len(rawBody) == 0 {
		t.Fatal("captured body is empty")
	}
	var req struct {
		Phase   string `json:"phase"`
		Context struct {
			AgentName      string `json:"agent_name"`
			ConversationID string `json:"conversation_id"`
			Model          *struct {
				Provider string `json:"provider"`
				Name     string `json:"name"`
			} `json:"model"`
		} `json:"context"`
		Input struct {
			Output []struct {
				Role  string `json:"role"`
				Parts []struct {
					Kind     string `json:"kind"`
					ToolCall *struct {
						ID    string          `json:"id"`
						Name  string          `json:"name"`
						Input json.RawMessage `json:"input_json"`
					} `json:"tool_call"`
				} `json:"parts"`
			} `json:"output"`
		} `json:"input"`
	}
	if err := json.Unmarshal(rawBody, &req); err != nil {
		t.Fatalf("decode request body: %v\nbody: %s", err, string(rawBody))
	}
	if req.Phase != "postflight" {
		t.Errorf("phase = %q, want postflight", req.Phase)
	}
	if req.Context.AgentName != mapper.AgentName {
		t.Errorf("agent_name = %q, want %q", req.Context.AgentName, mapper.AgentName)
	}
	if req.Context.ConversationID != "sess" {
		t.Errorf("conversation_id = %q, want sess", req.Context.ConversationID)
	}
	if req.Context.Model == nil {
		t.Fatal("missing context model")
	}
	if req.Context.Model.Provider != "gemini" || req.Context.Model.Name != "gemini-2.5-pro" {
		t.Errorf("context model = %+v, want gemini/gemini-2.5-pro", req.Context.Model)
	}
	if len(req.Input.Output) != 1 || len(req.Input.Output[0].Parts) != 1 {
		t.Fatalf("unexpected output shape: %+v", req.Input.Output)
	}
	tc := req.Input.Output[0].Parts[0].ToolCall
	if tc == nil {
		t.Fatal("missing tool_call part")
	}
	if tc.Name != "Bash" || tc.ID != "tu_1" {
		t.Errorf("tool_call name/id = %q/%q, want Bash/tu_1", tc.Name, tc.ID)
	}
	if !strings.Contains(string(tc.Input), "rm -rf /") {
		t.Errorf("tool_call input = %s, want substring %q", string(tc.Input), "rm -rf /")
	}
}

func newTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback listen unavailable in this sandbox: %v", err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Listener = listener
	server.Start()
	return server
}

func writeHookTranscript(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	return path
}

func writeAcceptedGenerationResponseFromRequest(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read body: %v", err)
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	writeAcceptedGenerationResponse(t, w, body)
}

func writeAcceptedGenerationResponse(t *testing.T, w http.ResponseWriter, body []byte) {
	t.Helper()
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		t.Errorf("decode export request: %v", err)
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
		t.Errorf("encode response: %v", err)
	}
}

func jsonInt64(t *testing.T, v any) int64 {
	t.Helper()
	switch value := v.(type) {
	case json.Number:
		n, err := value.Int64()
		if err != nil {
			t.Fatalf("parse json number %q: %v", value, err)
		}
		return n
	case string:
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			t.Fatalf("parse json string %q: %v", value, err)
		}
		return n
	case float64:
		return int64(value)
	default:
		t.Fatalf("expected numeric JSON value, got %T (%#v)", v, v)
	}
	return 0
}

// TestAgentNameOverrideGuardAndExport pins the guard request and the exported
// generations to one resolved name, including the retry sweep. A rule scoped to
// a per-run name only matches that run when the two paths agree.
func TestAgentNameOverrideGuardAndExport(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "unset keeps the product name", want: mapper.AgentName},
		{name: "preferred spelling", env: map[string]string{"AGENTO11Y_AGENT_NAME": "codex-e2e"}, want: "codex-e2e"},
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

			t.Setenv("AGENTO11Y_PROTOCOL", "http")
			var guardAgents, guardConversationIDs, exportAgents, exportConversationIDs []string
			server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "hooks:evaluate") {
					body, _ := io.ReadAll(r.Body)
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
				body, _ := io.ReadAll(r.Body)
				var req struct {
					Generations []struct {
						AgentName      string `json:"agent_name"`
						ConversationID string `json:"conversation_id"`
					} `json:"generations"`
				}
				_ = json.Unmarshal(body, &req)
				for _, g := range req.Generations {
					exportAgents = append(exportAgents, g.AgentName)
					exportConversationIDs = append(exportConversationIDs, g.ConversationID)
				}
				writeAcceptedGenerationResponse(t, w, body)
			}))
			defer server.Close()

			t.Setenv("SIGIL_ENDPOINT", server.URL)
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "token")
			t.Setenv("SIGIL_GUARDS_ENABLED", "true")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			// A prior turn flagged for retry: the sweep re-maps it with the
			// name this invocation resolves, not the one its fragment was
			// written under.
			require.NoError(t, fragment.Update("sess", "old-turn", logger, func(f *fragment.Fragment) bool {
				f.Model = "gpt-5.5"
				f.PendingRetry = true
				f.CompletedAt = "2026-05-15T09:00:00Z"
				return true
			}))
			require.NoError(t, fragment.Update("sess", "turn", logger, func(f *fragment.Fragment) bool {
				f.Model = "gpt-5.5"
				f.Prompt = "hello"
				return true
			}))

			cfg := config.Load(logger)
			var stdout bytes.Buffer
			PreToolUse(context.Background(), &stdout, Payload{
				HookEventName: "PreToolUse",
				SessionID:     "sess",
				ToolName:      "Bash",
				ToolUseID:     "tu_1",
				ToolInput:     json.RawMessage(`{"command":"echo hi"}`),
				Model:         "gpt-5.5",
			}, cfg, logger)
			Stop(Payload{HookEventName: "Stop", SessionID: "sess", TurnID: "turn"}, cfg, logger)

			assert.Equal(t, []string{tt.want}, guardAgents, "guard agent names")
			assert.Equal(t, []string{"sess"}, guardConversationIDs, "guard conversation IDs")
			assert.Len(t, exportAgents, 2, "one current turn plus one retried turn")
			for i, got := range exportAgents {
				assert.Equal(t, tt.want, got, "exported agent name[%d]", i)
				assert.Equal(t, "sess", exportConversationIDs[i], "exported conversation ID[%d]", i)
			}
		})
	}
}

// TestPostToolUseRecordsPushes runs PostToolUse for a push from another
// checkout, in the default metadata_only mode, and checks the fragment keeps
// the pushed branch only when repo and branch tagging is on.
func TestPostToolUseRecordsPushes(t *testing.T) {
	const sha = "8f0063b6a1c3e5d7f9b1a3c5e7d9f1b3a5c7e9d1"
	tests := []struct {
		name string
		env  map[string]string
		tool string
		want string
	}{
		{name: "tagging off", tool: "Bash"},
		{
			name: "tagging on",
			env:  map[string]string{"AGENTO11Y_AUTO_CODING_AGENT_TAGS": "true"},
			tool: "Bash",
			want: "fixture/deploy:feat@" + sha,
		},
		{
			name: "branch names not allowed",
			env:  map[string]string{"AGENTO11Y_AUTO_CODING_AGENT_TAGS": "true", "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "user,repo"},
			tool: "Bash",
		},
		{
			name: "not a shell call",
			env:  map[string]string{"AGENTO11Y_AUTO_CODING_AGENT_TAGS": "true"},
			tool: "apply_patch",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for path, content := range map[string]string{
				".git/HEAD":                     "ref: refs/heads/feat\n",
				".git/config":                   "[remote \"origin\"]\n\turl = git@github.com:fixture/deploy.git\n",
				".git/refs/heads/feat":          sha + "\n",
				".git/refs/remotes/origin/feat": sha + "\n",
			} {
				full := filepath.Join(dir, "deploy", filepath.FromSlash(path))
				require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
				require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
			}
			t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
			envconfig.PinAliasEnvBlank(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			logger := log.New(io.Discard, "", 0)

			PostToolUse(Payload{
				HookEventName: "PostToolUse",
				SessionID:     "sess",
				TurnID:        "turn",
				CWD:           filepath.Join(dir, "deploy"),
				ToolName:      tt.tool,
				ToolUseID:     "tool-1",
				ToolInput:     json.RawMessage(`{"command":"git push -q"}`),
				ToolResponse:  json.RawMessage(`""`),
			}, config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}, logger)

			got := fragment.LoadTolerant("sess", "turn", logger)
			require.NotNil(t, got)
			assert.Equal(t, tt.want, got.Pushes)
			assert.Nil(t, got.Tools[0].ToolInput, "metadata_only must still drop the command")
		})
	}
}

// TestPostToolUseRecordsPushesFromOutput checks a push the checkout cannot
// confirm, here because the call ran outside any checkout, is still read from
// the push output Codex returns as a JSON string.
func TestPostToolUseRecordsPushesFromOutput(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("AGENTO11Y_AUTO_CODING_AGENT_TAGS", "true")
	logger := log.New(io.Discard, "", 0)
	output, err := json.Marshal("To https://github.com/fixture/deploy.git\n   a24c433d..db64c0ac  HEAD -> feat\n")
	require.NoError(t, err)

	PostToolUse(Payload{
		HookEventName: "PostToolUse",
		SessionID:     "sess",
		TurnID:        "turn",
		CWD:           t.TempDir(),
		ToolName:      "Bash",
		ToolUseID:     "tool-1",
		ToolInput:     json.RawMessage(`{"command":"git push origin HEAD"}`),
		ToolResponse:  output,
	}, config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}, logger)

	got := fragment.LoadTolerant("sess", "turn", logger)
	require.NotNil(t, got)
	assert.Equal(t, "fixture/deploy:feat@db64c0ac", got.Pushes)
}
