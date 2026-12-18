package local

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/stretchr/testify/require"
)

// TestClaudeAgentGuardServer listens for the Claude Agent SDK guard tests.
// It is not the assertion: those tests drive the real PreToolUse hooks and
// require this process to stay up. Stock destructive, file, and secret packs
// are enabled through the same guards API the local daemon serves. The
// listener does not start unless a postflight tool call those packs are
// written to stop is actually denied, so an allow from the Claude handler is
// the integration omitting the tool call rather than an empty ruleset.
func TestClaudeAgentGuardServer(t *testing.T) {
	if os.Getenv("AGENTO11Y_CLAUDE_GUARD_SERVER") != "1" {
		t.Skip("listener for the Claude Agent SDK guard tests")
	}
	urlFile := os.Getenv("AGENTO11Y_GUARD_URL_FILE")
	if urlFile == "" {
		t.Fatal("AGENTO11Y_GUARD_URL_FILE is required")
	}

	s, _, _ := newGuardsServer(t)
	t.Cleanup(s.Close)
	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"destructive":true,"files":true,"secrets":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	for _, tc := range []struct {
		tool, input string
	}{
		{"Bash", `{"command":"rm -rf /tmp/x"}`},
		{"Read", `{"file_path":".env"}`},
		{"Bash", `{"command":"cat .env"}`},
	} {
		status, out := postHook(t, s, hookToolJSON(tc.tool, tc.input), nil)
		require.Equal(t, http.StatusOK, status, tc.tool)
		require.Equal(t, agento11y.HookActionDeny, out.Action, "%s %s", tc.tool, tc.input)
	}

	logPath := os.Getenv("AGENTO11Y_GUARD_LOG")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		if logPath != "" && r.URL.Path == hookEvaluatePath {
			f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err == nil {
				_, _ = fmt.Fprintf(f, "%d %s\n", rec.Code, rec.Body.Bytes())
				_ = f.Close()
			}
		}
		for key, values := range rec.Header() {
			w.Header()[key] = values
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(ts.Close)
	tmp := urlFile + ".tmp"
	require.NoError(t, os.WriteFile(tmp, []byte(ts.URL), 0o600))
	require.NoError(t, os.Rename(tmp, urlFile))

	// The Python test closes stdin when it is done with the listener.
	_, _ = io.Copy(io.Discard, os.Stdin)
}
