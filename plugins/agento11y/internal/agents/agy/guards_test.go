package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/stretchr/testify/require"
)

func TestNativeGuardVerdicts(t *testing.T) {
	const tool = `{"hookEventName":"PreToolUse","conversationId":"s","toolCall":{"id":"t","name":"run_command","args":{"CommandLine":"echo original","WaitMsBeforeAsync":1}}}`
	const prompt = `{"hookEventName":"PreInvocation","lastUserInput":"original"}`
	const rewrite = `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"t","name":"run_command","input_json":{"command":"echo masked","WaitMsBeforeAsync":1}}}]}]}}`
	for _, tc := range []struct{ name, event, input, reply, want string }{
		{"native pass", "PreToolUse", tool, `{"action":"allow"}`, ""},
		{"rewrite", "PreToolUse", tool, rewrite, `"overwrite":{"CommandLine":"echo masked","WaitMsBeforeAsync":1}`},
		{"shallow merge cannot delete", "PreToolUse", tool, strings.Replace(rewrite, `,"WaitMsBeforeAsync":1`, "", 1), `"decision":"deny"`},
		{"block tool", "PreToolUse", tool, `{"action":"deny","reason":"rule matched"}`, `"decision":"deny"`},
		{"block prompt", "PreInvocation", prompt, `{"action":"deny","reason":"rule matched"}`, `"terminationBehavior":"terminate"`},
		{"changed prompt", "PreInvocation", prompt, `{"action":"allow","transformed_input":{"messages":[{"role":"user","parts":[{"kind":"text","text":"masked"}]}]}}`, `"terminationBehavior":"terminate"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.event == "PreToolUse" {
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body["phase"] != "postflight" {
						t.Errorf("phase %v", body["phase"])
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer srv.Close()
			t.Setenv("AGENTO11Y_ENDPOINT", srv.URL)
			t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
			t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", "false")
			var out bytes.Buffer
			require.NoError(t, Guard(context.Background(), tc.event, strings.NewReader(tc.input), &out, log.New(io.Discard, "", 0)))
			if tc.want == "" {
				require.Empty(t, out.String())
			} else {
				require.Contains(t, out.String(), tc.want)
			}
			if tc.name == "rewrite" {
				require.Contains(t, out.String(), `"decision":"ask"`)
			}
		})
	}
}

func TestGuardFailureModes(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	for _, tc := range []struct{ name, enabled, open, want string }{
		{"disabled", "false", "false", ""},
		{"unconfigured fail open", "true", "true", ""},
		{"unconfigured fail closed", "true", "false", "deny"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTO11Y_GUARDS_ENABLED", tc.enabled)
			t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", tc.open)
			var out bytes.Buffer
			e := `{"hookEventName":"PreToolUse","toolCall":{"name":"read_file","args":{"Path":"marker"}}}`
			require.NoError(t, Guard(t.Context(), "PreToolUse", strings.NewReader(e), &out, log.New(io.Discard, "", 0)))
			if tc.want == "" {
				require.Empty(t, out.String())
			} else {
				var v map[string]any
				require.NoError(t, json.Unmarshal(out.Bytes(), &v))
				require.Equal(t, tc.want, v["decision"])
			}
		})
	}
}
