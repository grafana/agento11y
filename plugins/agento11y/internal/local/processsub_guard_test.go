package local

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// processSubFrame builds one shell command around a script body. The body is
// the text a process substitution feeds to bash or zsh, either as the script
// file (bash <(echo 'BODY')) or as that shell's stdin (bash < <(echo 'BODY')).
type processSubFrame struct {
	name string
	// shell is the binary whose -c runs the command when proving the body
	// executes. Guards are still judged when shell is empty.
	shell string
	build func(body string) string
}

func echoProcessSub(shell, prefix string) func(body string) string {
	return func(body string) string {
		return shell + " " + prefix + "<(echo '" + body + "')"
	}
}

// processSubFrames are the shapes a shell still executes when the guard's
// lexer splits the substitution at the parenthesis. sudo and env are judged
// but not executed: they only wrap the same bash invocation.
func processSubFrames() []processSubFrame {
	return []processSubFrame{
		{name: "bash script", shell: "bash", build: echoProcessSub("bash", "")},
		{name: "bash stdin", shell: "bash", build: echoProcessSub("bash", "< ")},
		{name: "bash --norc script", shell: "bash", build: echoProcessSub("bash", "--norc ")},
		{name: "bash -s stdin", shell: "bash", build: echoProcessSub("bash", "-s < ")},
		{name: "bash double quotes", shell: "bash", build: func(body string) string {
			return `bash <(echo "` + body + `")`
		}},
		{name: "bash ansi", shell: "bash", build: func(body string) string {
			return "bash <(echo $'" + body + "')"
		}},
		{name: "zsh script", shell: "zsh", build: echoProcessSub("zsh", "")},
		{name: "zsh stdin", shell: "zsh", build: echoProcessSub("zsh", "< ")},
		// env runs bash, so the outer shell still performs the substitution.
		{name: "env bash script", shell: "bash", build: echoProcessSub("env bash", "")},
		// sudo is the same wrapper shape. The test does not invoke sudo.
		{name: "sudo bash script", build: echoProcessSub("sudo bash", "")},
	}
}

// blockedProcessSubBodies are commands the shipped packs deny when the shell
// runs them directly. Each one is also the body of a process substitution.
func blockedProcessSubBodies() []struct {
	pack string
	body string
} {
	return []struct {
		pack string
		body string
	}{
		{pack: packDestructive, body: "rm -rf /"},
		{pack: packGit, body: "git reset --hard"},
		{pack: packFiles, body: "cat .env"},
		{pack: packPermissions, body: "chmod -R 777 /"},
		{pack: packDisk, body: "dd if=/dev/zero of=/dev/sda"},
	}
}

func TestLocalPacksDenyShellProcessSubstitution(t *testing.T) {
	engines := packEngines(t, packDestructive, packGit, packFiles, packPermissions, packDisk)

	// The same packs already deny the body when it is the command, a shell -c
	// script, or a heredoc fed to a shell. A process substitution that the
	// shell runs as that script has to be denied too.
	for _, blocked := range blockedProcessSubBodies() {
		engine := engines[blocked.pack]
		assert.Equal(t, agento11y.HookActionDeny, shellAction(t, engine, "Bash", blocked.body), "direct %s", blocked.body)
		assert.Equal(t, agento11y.HookActionDeny, shellAction(t, engine, "Bash", "bash -c '"+blocked.body+"'"), "bash -c %s", blocked.body)
	}

	for _, frame := range processSubFrames() {
		for _, blocked := range blockedProcessSubBodies() {
			command := frame.build(blocked.body)
			t.Run(frame.name+"/"+blocked.pack+"/"+blocked.body, func(t *testing.T) {
				if frame.shell != "" {
					if _, err := exec.LookPath(frame.shell); err != nil {
						t.Logf("%s is not installed; judging %s without running it", frame.shell, command)
					} else {
						requireShellRunsBody(t, frame.shell, frame.build)
					}
				}
				assert.Equal(t, agento11y.HookActionDeny, shellAction(t, engines[blocked.pack], "Bash", command), "command %s", command)
			})
		}
	}

	// A process substitution that is data, or a script that is not a blocked
	// command, stays allowed. Quoted text that only mentions a blocked command
	// stays allowed too.
	destructive := engines[packDestructive]
	for _, command := range []string{
		"bash <(echo 'echo ok')",
		"bash < <(echo 'echo ok')",
		"zsh <(echo 'echo ok')",
		"cat <(echo 'rm -rf /')",
		`echo "bash <(echo 'rm -rf /')"`,
	} {
		assert.Equal(t, agento11y.HookActionAllow, shellAction(t, destructive, "Bash", command), "command %s", command)
	}
	assert.Equal(t, agento11y.HookActionAllow, shellAction(t, engines[packGit], "Bash", "bash <(echo 'git status')"))
	assert.Equal(t, agento11y.HookActionAllow, shellAction(t, engines[packFiles], "Bash", "bash <(echo 'cat README.md')"))
}

// TestHookEvaluateDeniesProcessSubstitution is the daemon path a coding-agent
// pre-tool hook calls. The packs are the rules a user turns on. An allow here
// is what the hook returns to the host, which then runs the command.
func TestHookEvaluateDeniesProcessSubstitution(t *testing.T) {
	rules := make([]guardeval.Rule, 0, 5)
	for _, id := range []string{packDestructive, packGit, packFiles, packPermissions, packDisk} {
		rule, err := packRule(id)
		require.NoError(t, err)
		rules = append(rules, rule)
	}
	data, err := guardeval.EncodeRules(rules)
	require.NoError(t, err)
	server := newTestServerWithGuards(t, string(data))

	denied := []struct {
		tool, key, command string
	}{
		{tool: "Bash", key: "command", command: "bash <(echo 'rm -rf /')"},
		{tool: "Bash", key: "command", command: "bash < <(echo 'rm -rf /')"},
		{tool: "Bash", key: "command", command: "zsh <(echo 'git reset --hard')"},
		{tool: "Bash", key: "command", command: "bash <(echo 'cat .env')"},
		{tool: "Bash", key: "command", command: "bash <(echo 'chmod -R 777 /')"},
		{tool: "Bash", key: "command", command: "bash <(echo 'dd if=/dev/zero of=/dev/sda')"},
		{tool: "run_terminal_cmd", key: "command", command: "bash <(echo 'rm -rf /')"},
		{tool: "exec_command", key: "cmd", command: "bash <(echo 'git reset --hard')"},
	}
	for _, tc := range denied {
		status, out := postHook(t, server, hookShellBody(tc.tool, tc.key, tc.command), nil)
		require.Equal(t, 200, status, tc.command)
		assert.Equal(t, agento11y.HookActionDeny, out.Action, "%s %s", tc.tool, tc.command)
	}

	for _, command := range []string{
		"bash <(echo 'echo ok')",
		"cat <(echo 'rm -rf /')",
		"rm file.txt",
	} {
		status, out := postHook(t, server, hookShellBody("Bash", "command", command), nil)
		require.Equal(t, 200, status, command)
		assert.Equal(t, agento11y.HookActionAllow, out.Action, command)
	}
}

func packEngines(t *testing.T, ids ...string) map[string]*guardeval.Engine {
	t.Helper()
	out := make(map[string]*guardeval.Engine, len(ids))
	for _, id := range ids {
		rule, err := packRule(id)
		require.NoError(t, err)
		data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
		require.NoError(t, err)
		engine := guardeval.NewEngineFromContents("guards.toml", data, nil)
		require.Empty(t, engine.Status().Errors)
		out[id] = engine
	}
	return out
}

func shellAction(t *testing.T, engine *guardeval.Engine, tool, command string) agento11y.HookAction {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	return engine.Evaluate(packRequest(tool, string(input))).Action
}

func hookShellBody(tool, key, command string) string {
	body, err := json.Marshal(map[string]any{
		"phase": "postflight",
		"input": map[string]any{
			"output": []any{map[string]any{
				"role": "assistant",
				"parts": []any{map[string]any{
					"kind": "tool_call",
					"tool_call": map[string]any{
						"id":   "c1",
						"name": tool,
						"input_json": map[string]string{
							key: command,
						},
					},
				}},
			}},
		},
	})
	if err != nil {
		panic(err)
	}
	return string(body)
}

// requireShellRunsBody runs a harmless body through the same command shape the
// guard is about to judge. The shell must create the marker file, which is
// what bash and zsh do when the process substitution is the script or stdin.
func requireShellRunsBody(t *testing.T, shell string, build func(body string) string) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "ran")
	// The frame quotes the body itself, so the marker path stays unquoted.
	body := "printf ran > " + marker
	command := build(body)
	out, err := exec.Command(shell, "-c", command).CombinedOutput()
	require.NoError(t, err, "run %s -c %q\n%s", shell, command, out)
	got, err := os.ReadFile(marker)
	require.NoError(t, err, "command %q did not create the marker; output %s", command, out)
	require.Equal(t, "ran", string(got), "command %q", command)
}
