package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
)

// Placeholders stand in for credential values. They are not a known token
// shape, so only a key-aware redactor removes them.
const (
	jsonToolStatus           = "visible-tool-status"
	jsonToolAuthValue        = "Basic placeholder-auth-value"
	jsonToolCookieValue      = "session=placeholder-cookie-value"
	jsonToolProxyValue       = "Basic placeholder-proxy-value"
	jsonToolSetCookieValue   = "sid=placeholder-set-cookie-value"
	jsonToolArgumentValue    = "argument-only-placeholder"
	jsonToolEnvValue         = "placeholder-env-value"
	jsonToolResultSpanPrefix = "execute_tool"
)

func jsonToolResultObject() map[string]any {
	return map[string]any{
		"status":        jsonToolStatus,
		"authorization": jsonToolAuthValue,
		"headers": map[string]any{
			"cookie":              jsonToolCookieValue,
			"proxy-authorization": jsonToolProxyValue,
			"set-cookie":          jsonToolSetCookieValue,
		},
		"note": "export PASSWORD=" + jsonToolEnvValue,
	}
}

func TestJSONToolResultSecretsDoNotReachExport(t *testing.T) {
	for _, mode := range []string{"full", "full_with_metadata_spans", ""} {
		name := mode
		if name == "" {
			name = "default"
		}
		t.Run(name, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", t.TempDir())
			if mode != "" {
				t.Setenv("AGENTO11Y_CONTENT_CAPTURE_MODE", mode)
			} else if got := envconfig.ResolveContentMode(nil); got != agento11y.ContentCaptureModeMetadataOnly {
				t.Fatalf("unset content capture mode = %s, want metadata_only", got)
			}

			var mu sync.Mutex
			var bodies []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, "read", http.StatusBadRequest)
					return
				}
				mu.Lock()
				bodies = append(bodies, body...)
				mu.Unlock()
				acceptGenerationExport(w, requestWithBody(r, body))
			}))
			defer server.Close()
			setHookExportEnv(t, server.URL)
			recorder := installGlobalSpanRecorder(t)

			session := "json-tool-secret"
			path := filepath.Join(t.TempDir(), session+".jsonl")
			if err := os.WriteFile(path, []byte(jsonToolTranscript(session)), 0o600); err != nil {
				t.Fatal(err)
			}
			runHookForTest(t, hookInput{HookEventName: "Stop", SessionID: session, TranscriptPath: path, Cwd: t.TempDir()})

			mu.Lock()
			exported := string(bodies)
			mu.Unlock()
			if exported == "" {
				t.Fatal("hook exported no generation")
			}
			assertJSONToolSecrets(t, exported, mode != "")
			if mode == "" && strings.Contains(exported, jsonToolStatus) {
				t.Error("default capture exported tool result text")
			}
			var spanText strings.Builder
			for _, span := range recorder.Ended() {
				spanText.WriteString(span.Name())
				for _, attr := range span.Attributes() {
					spanText.WriteString(attr.Value.Emit())
				}
			}
			assertJSONToolSecrets(t, spanText.String(), false)
			if mode == "full" {
				spans := spansByName(recorder.Ended(), jsonToolResultSpanPrefix)
				if len(spans) == 0 {
					t.Fatal("full capture emitted no tool span")
				}
				var results strings.Builder
				for _, span := range spans {
					results.WriteString(spanAttr(span, "gen_ai.tool.call.result"))
				}
				if !strings.Contains(results.String(), jsonToolStatus) {
					t.Fatalf("tool span result dropped the tool payload: %s", results.String())
				}
				assertJSONToolSecrets(t, results.String(), true)
			}
		})
	}
}

func requestWithBody(r *http.Request, body []byte) *http.Request {
	clone := r.Clone(context.Background())
	clone.Body = io.NopCloser(bytes.NewReader(body))
	return clone
}

func jsonToolTranscript(session string) string {
	args, err := json.Marshal(map[string]any{"authorization": jsonToolArgumentValue, "status": jsonToolStatus})
	if err != nil {
		panic(err)
	}
	object, err := json.Marshal(jsonToolResultObject())
	if err != nil {
		panic(err)
	}
	var calls []any
	for _, call := range []struct {
		id      string
		content any
	}{
		{id: "call-object", content: json.RawMessage(object)},
		{id: "call-string", content: string(object)},
		{id: "call-blocks", content: []any{map[string]any{"type": "text", "text": string(object)}}},
	} {
		var input any
		if err := json.Unmarshal(args, &input); err != nil {
			panic(err)
		}
		calls = append(calls, map[string]any{
			"type": "tool_use", "id": call.id, "name": "WebFetch", "input": input,
		})
	}
	assistant := buildHookAssistantLineAt(session, "request", "tool_use", "2026-01-10T12:00:01Z", calls, 7)
	results := map[string]any{
		"type": "user", "sessionId": session, "timestamp": "2026-01-10T12:00:02Z", "version": "1.0.0",
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "call-object", "content": json.RawMessage(object)},
			map[string]any{"type": "tool_result", "tool_use_id": "call-string", "content": string(object)},
			map[string]any{"type": "tool_result", "tool_use_id": "call-blocks", "content": []any{map[string]any{"type": "text", "text": string(object)}}},
		}},
	}
	resultLine, err := json.Marshal(results)
	if err != nil {
		panic(err)
	}
	return buildHookUserJSONLAt(session, "check the response", "2026-01-10T12:00:00Z") + "\n" +
		assistant + "\n" +
		string(resultLine) + "\n" +
		buildHookAssistantJSONLAt(session, "request-2", "end_turn", "done", 4, "2026-01-10T12:00:03Z") + "\n"
}

// keepFull is true when the capture mode exports tool-result text. The
// benign status must survive, and neither the credential placeholders nor
// the env value inside the same payload may.
func assertJSONToolSecrets(t *testing.T, exported string, keepFull bool) {
	t.Helper()
	for _, secret := range []string{jsonToolAuthValue, jsonToolCookieValue, jsonToolProxyValue, jsonToolSetCookieValue, jsonToolArgumentValue, jsonToolEnvValue} {
		if strings.Contains(exported, secret) {
			t.Errorf("exported payload still contains %q", secret)
		}
	}
	if keepFull && !strings.Contains(exported, jsonToolStatus) {
		t.Errorf("exported payload dropped the non-secret tool result field %q", jsonToolStatus)
	}
}
