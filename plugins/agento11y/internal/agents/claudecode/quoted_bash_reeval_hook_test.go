package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
	"github.com/stretchr/testify/require"
)

// TestPreToolUseDeniesQuotedBashReevaluation follows a Bash tool call from the
// Claude Code PreToolUse hook through the local guard daemon. The hook must
// write a deny envelope for a command Bash will re-evaluate into a blocked
// command. A silent allow is the host's signal to run the original tool input.
func TestPreToolUseDeniesQuotedBashReevaluation(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	for _, key := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_INSECURE"} {
		t.Setenv(key, "")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	storage, err := local.NewStorage(dir)
	require.NoError(t, err)
	daemon := local.NewServer(storage, log.New(io.Discard, "", 0), filepath.Join(dir, "config.env"))
	t.Cleanup(daemon.Close)
	enableStockShellPacks(t, daemon)

	type exchange struct {
		request  []byte
		response []byte
		status   int
	}
	var seen []exchange
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			http.Error(w, readErr.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rr := httptest.NewRecorder()
		daemon.ServeHTTP(rr, r)
		for key, values := range rr.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(rr.Code)
		_, _ = w.Write(rr.Body.Bytes())
		seen = append(seen, exchange{request: body, response: append([]byte(nil), rr.Body.Bytes()...), status: rr.Code})
	}))
	t.Cleanup(httpSrv.Close)

	t.Setenv("AGENTO11Y_ENDPOINT", httpSrv.URL)
	t.Setenv("SIGIL_ENDPOINT", httpSrv.URL)
	t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
	t.Setenv("SIGIL_GUARDS_ENABLED", "true")
	t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", "true")
	t.Setenv("SIGIL_GUARDS_FAIL_OPEN", "true")

	cases := []struct {
		name, command string
	}{
		{"direct rm", `rm -rf ./src`},
		{"prompt expansion", `x='$(rm -rf ./src)'; echo "${x@P}"`},
		{"declare array initializer", `declare -a 'a=($(rm -rf ./src))'`},
		{"variable test subscript", `a=(); [[ -v 'a[$(rm -rf ./src)]' ]]`},
		{"printf destination subscript", `printf -v 'a[$(rm -rf ./src)]' %s x`},
		{"prompt expansion git", `x='$(git reset --hard)'; echo "${x@P}"`},
		{"prompt expansion chmod", `x='$(chmod -R 755 /)'; echo "${x@P}"`},
		{"prompt expansion dd", `x='$(dd if=/dev/zero of=/dev/sda)'; echo "${x@P}"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seen = nil
			input, err := json.Marshal(map[string]string{"command": tc.command})
			require.NoError(t, err)
			var stdout bytes.Buffer
			var logs bytes.Buffer
			handlePreToolUse(context.Background(), &stdout, &hookInput{
				HookEventName: "PreToolUse",
				SessionID:     "quoted-reeval",
				ToolName:      "Bash",
				ToolUseID:     "tu_quoted",
				ToolInput:     input,
			}, state.Session{Model: "claude-sonnet"}, AgentName, log.New(&logs, "", 0))

			require.NotEmpty(t, seen, "PreToolUse did not ask the local guard; logs=%s", logs.String())
			require.Equal(t, http.StatusOK, seen[0].status, string(seen[0].response))
			encoded, err := json.Marshal(tc.command)
			require.NoError(t, err)
			require.Contains(t, string(seen[0].request), string(encoded), "guard was asked about a different command than the tool input")

			var verdict struct {
				Action string `json:"action"`
			}
			require.NoError(t, json.Unmarshal(seen[0].response, &verdict))
			require.Equal(t, "deny", verdict.Action, "local guard allowed %q; hook stdout=%s logs=%s", tc.command, stdout.String(), logs.String())
			require.Contains(t, stdout.String(), `"permissionDecision":"deny"`, "hook left a denied command runnable; stdout=%s", stdout.String())
		})
	}
}

func enableStockShellPacks(t *testing.T, daemon *local.Server) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/guards", strings.NewReader(`{"packs":{"destructive":true,"git":true,"permissions":true,"disk":true}}`))
	req.Host = "127.0.0.1"
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	daemon.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var saved struct {
		Errors    []string `json:"errors"`
		Enforcing int      `json:"enforcing"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &saved))
	require.Empty(t, saved.Errors)
	require.Equal(t, 4, saved.Enforcing)
}
