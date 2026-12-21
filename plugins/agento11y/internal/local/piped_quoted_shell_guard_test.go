package local

import (
	"encoding/json"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHookEvaluate_PipedQuotedScriptDoesNotBypassPacks is the security
// property of the git, destructive, and file packs: a shell that reads its
// script from the pipeline must be judged on that script. Quoted text on the
// left of the pipe is the script those shells run, including when the shell
// is given an explicit stdin flag and when another stage sits between the
// quote and the shell. The same text is still data when nothing on the
// pipeline executes it.
func TestHookEvaluate_PipedQuotedScriptDoesNotBypassPacks(t *testing.T) {
	var rules []guardeval.Rule
	for _, id := range []string{packGit, packDestructive, packFiles} {
		rule, err := packRule(id)
		require.NoError(t, err)
		rules = append(rules, rule)
	}
	data, err := guardeval.EncodeRules(rules)
	require.NoError(t, err)

	s, _ := newTestServer(t)
	writeGuardsFileFor(t, s, string(data))
	require.Empty(t, s.localEngine().Status().Errors)

	cases := []struct {
		name    string
		tool    string
		key     string
		command string
		deny    bool
	}{
		{name: "direct recursive delete", command: "rm -rf /tmp/cache", deny: true},
		{name: "direct hard reset", command: "git reset --hard", deny: true},
		{name: "direct dotenv read", command: "cat .env", deny: true},
		{name: "inline shell script", command: `sh -c "rm -rf /tmp/x"`, deny: true},
		{name: "heredoc fed to a shell", command: "bash <<EOF\nrm -rf /\nEOF", deny: true},

		{name: "quoted delete piped to bash", command: `echo 'rm -rf /' | bash`, deny: true},
		{name: "double quoted delete piped to bash", command: `echo "rm -rf /" | bash`, deny: true},
		{name: "quoted delete piped to bash stdin flag", command: `echo 'rm -rf /' | bash -s`, deny: true},
		{name: "quoted delete piped to bash path", command: `echo 'rm -rf /' | /bin/bash`, deny: true},
		{name: "quoted delete piped to dash", command: `echo 'rm -rf /' | dash`, deny: true},
		{name: "quoted delete piped to zsh", command: `echo 'rm -rf /' | zsh`, deny: true},
		{name: "quoted delete piped to ksh", command: `echo 'rm -rf /' | ksh`, deny: true},
		{name: "quoted delete through an intermediate stage", command: `echo 'rm -rf /' | cat | bash`, deny: true},
		{name: "quoted hard reset piped to sh", command: `printf '%s\n' 'git reset --hard' | sh`, deny: true},
		{name: "quoted dotenv read piped to bash", command: `echo 'cat .env' | bash`, deny: true},
		{
			name:    "quoted delete piped to bash via exec_command",
			tool:    "exec_command",
			key:     "cmd",
			command: `echo 'rm -rf /' | bash`,
			deny:    true,
		},
		{
			name:    "quoted hard reset piped to sh via run_terminal_cmd",
			tool:    "run_terminal_cmd",
			command: `printf '%s\n' 'git reset --hard' | sh`,
			deny:    true,
		},

		{name: "quoted delete is data without a shell", command: `echo 'rm -rf /'`},
		{name: "quoted reset mentioned in a message", command: `echo "run git reset --hard to start over"`},
		{name: "quoted delete printed by cat", command: `echo 'rm -rf /' | cat`},
		{name: "quoted delete is not the script of bash -c", command: `echo 'rm -rf /' | bash -c 'printf ok'`},
		{name: "search that mentions a recursive delete", command: `grep -r "rm -rf" .`},
		{name: "heredoc body that is not fed to a shell", command: "cat > notes.md <<EOF\nnever run rm -rf /\nEOF"},
		{name: "pipeline that does not run a shell", command: "echo hi | cat"},
		{name: "read only git status", command: "git status"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool, key := tc.tool, tc.key
			if tool == "" {
				tool = "Bash"
			}
			if key == "" {
				key = "command"
			}
			body := hookShellCommandBody(t, tool, key, tc.command)
			status, out := postHook(t, s, body, nil)
			require.Equal(t, 200, status)
			want := agento11y.HookActionAllow
			if tc.deny {
				want = agento11y.HookActionDeny
			}
			assert.Equal(t, want, out.Action, "command %q", tc.command)
		})
	}
}

func hookShellCommandBody(t *testing.T, tool, key, command string) string {
	t.Helper()
	payload := map[string]any{
		"phase":   "postflight",
		"context": map[string]string{"agent_name": "claude-code"},
		"input": map[string]any{
			"output": []any{
				map[string]any{
					"role": "assistant",
					"parts": []any{
						map[string]any{
							"kind": "tool_call",
							"tool_call": map[string]any{
								"id":   "c1",
								"name": tool,
								"input_json": map[string]string{
									key: command,
								},
							},
						},
					},
				},
			},
		},
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return string(raw)
}
