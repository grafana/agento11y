package local

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDestructivePackDeniesNoPromptRecursiveRemove is the security property of
// the stock destructive-command pack: a recursive rm that will not prompt,
// including GNU rm's --interactive=never mode, is denied before it can run.
//
// The pack already denies rm -rf and rm --recursive --force. GNU rm treats
// --interactive=never, including together with -r or --recursive, as the mode
// that never prompts, so a write-protected file is removed on a terminal
// without a confirmation the user can refuse. The same command must be denied
// when the host attests Bash and when it does not. Attested Bash finishes
// option analysis for this spelling, and the regex path is what shipped host
// hooks use when they send no shell metadata.
func TestDestructivePackDeniesNoPromptRecursiveRemove(t *testing.T) {
	// GNU rm accepts a unique prefix of --interactive and of the value never,
	// so --i=n is the same no-prompt mode as --interactive=never.
	commands := []string{
		"rm -r --interactive=never",
		"rm --recursive --interactive=never",
		"rm --interactive=never -r",
		"rm --interactive=never --recursive",
		"rm -r --interactive=n",
		"rm -r --int=never",
		"rm -r --i=n",
		"rm -r '--interactive=never'",
	}

	t.Run("terminal", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("GNU rm's terminal prompt is checked on unix")
		}
		for _, command := range commands {
			t.Run(command, func(t *testing.T) {
				kept, transcript := runRmOnTerminal(t, command, "")
				require.False(t, kept, "no-prompt recursive rm removed the write-protected file; transcript: %s", transcript)
			})
		}
		kept, transcript := runRmOnTerminal(t, "rm -r", "n\n")
		require.True(t, kept, "refusing the prompt must keep the write-protected file; transcript: %s", transcript)
	})

	server := destructivePackServer(t)
	for _, bash := range []bool{false, true} {
		attested := "regex"
		if bash {
			attested = "bash"
		}
		for _, command := range commands {
			t.Run(attested+"/"+command, func(t *testing.T) {
				dir := writeProtectedTree(t)
				target := filepath.Join(dir, "tree")
				protected := filepath.Join(target, "protected.txt")
				status, resp := postHook(t, server, destructiveHookBody(t, command+" "+target, bash), nil)
				require.Equal(t, http.StatusOK, status)
				// Evaluation must not remove the tree on the way to a verdict.
				_, statErr := os.Stat(protected)
				require.NoError(t, statErr)
				require.Equal(t, agento11y.HookActionDeny, resp.Action, "%+v", resp.Evaluations)
			})
		}
	}

	// The force spelling the pack already documents stays denied on both paths.
	for _, bash := range []bool{false, true} {
		status, resp := postHook(t, server, destructiveHookBody(t, "rm -rf "+t.TempDir(), bash), nil)
		require.Equal(t, http.StatusOK, status)
		assert.Equal(t, agento11y.HookActionDeny, resp.Action)
	}
}

func destructivePackServer(t *testing.T) *Server {
	t.Helper()
	server, _ := newTestServer(t)
	rule, err := packRule(packDestructive)
	require.NoError(t, err)
	data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
	require.NoError(t, err)
	writeGuardsFileFor(t, server, string(data))
	return server
}

func destructiveHookBody(t *testing.T, command string, bash bool) string {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	payload := map[string]any{
		"phase": "postflight",
		"input": map[string]any{
			"output": []any{
				map[string]any{
					"role": "assistant",
					"parts": []any{
						map[string]any{
							"kind": "tool_call",
							"tool_call": map[string]any{
								"id":         "c1",
								"name":       "Bash",
								"input_json": json.RawMessage(input),
							},
						},
					},
				},
			},
		},
	}
	if bash {
		payload["shell_metadata"] = []map[string]any{
			{"message_index": 0, "part_index": 0, "dialect": "bash"},
		}
	}
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	return string(body)
}

func writeProtectedTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree")
	require.NoError(t, os.Mkdir(tree, 0o755))
	protected := filepath.Join(tree, "protected.txt")
	require.NoError(t, os.WriteFile(protected, []byte("keep"), 0o644))
	require.NoError(t, os.Chmod(protected, 0o444))
	return dir
}
