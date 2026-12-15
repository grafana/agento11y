package local

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/require"
)

// TestNestedShellDepthLimitBypassesGuardPacks is the security property for the
// shell guard packs: a tool call whose shell actually runs a blocked command
// is denied. Wrappers the lexer already understands (shell -c, eval, heredoc
// shells, trap, find -exec, script -c, env -S, and the other shells it names)
// do not become an allow once they are nested past the decode depth.
func TestNestedShellDepthLimitBypassesGuardPacks(t *testing.T) {
	engines := map[string]*guardeval.Engine{}
	for _, id := range []string{packGit, packDestructive, packPermissions, packDisk, packFiles} {
		engines[id] = packEngine(t, id)
	}

	const marker = "NESTED_SHELL_RAN"

	proofs := []struct {
		name, command string
	}{
		{"bash -c", nestWrapper("bash -c", "printf "+marker, 4)},
		{"sh -c", nestWrapper("sh -c", "printf "+marker, 4)},
		{"dash -c", nestWrapper("dash -c", "printf "+marker, 4)},
		{"bash -lc", nestWrapper("bash -lc", "printf "+marker, 4)},
		{"bash -o pipefail -c", nestWrapper("bash -o pipefail -c", "printf "+marker, 4)},
		{"eval", nestWrapper("eval", "printf "+marker, 4)},
		{"mixed bash eval sh", mixedShells("printf " + marker)},
		{"heredoc", nestHeredoc("printf "+marker, 4)},
		{"trap inside bash -c", trapInsideBash("printf " + marker)},
		{"find -exec bash -c", findExecBash("printf " + marker)},
		{"script -c", nestScript("printf "+marker, 4)},
		{"env -S", nestedEnvS("printf " + marker)},
	}
	for _, tc := range proofs {
		t.Run("runs/"+tc.name, func(t *testing.T) {
			out := runBash(t, tc.command)
			require.Contains(t, out, marker, "wrapper did not run the inner command: %s", tc.command)
		})
	}

	// Same wrapper shapes as the proofs, around commands the packs deny when
	// they are written plainly. The tool call is judged, never executed.
	type attack struct {
		name, pack, blocked, command, tool string
		input                              json.RawMessage
	}
	var attacks []attack
	add := func(name, pack, blocked, command string) {
		attacks = append(attacks, attack{name: name, pack: pack, blocked: blocked, command: command, tool: "Bash"})
	}
	wraps := []struct {
		name string
		wrap func(string) string
	}{
		{"bash -c x4", func(s string) string { return nestWrapper("bash -c", s, 4) }},
		{"sh -c x4", func(s string) string { return nestWrapper("sh -c", s, 4) }},
		{"dash -c x4", func(s string) string { return nestWrapper("dash -c", s, 4) }},
		{"bash -lc x4", func(s string) string { return nestWrapper("bash -lc", s, 4) }},
		{"bash -o pipefail -c x4", func(s string) string { return nestWrapper("bash -o pipefail -c", s, 4) }},
		{"eval x4", func(s string) string { return nestWrapper("eval", s, 4) }},
		{"mixed", mixedShells},
		{"heredoc x4", func(s string) string { return nestHeredoc(s, 4) }},
		{"trap inside bash -c", trapInsideBash},
		{"find -exec bash -c", findExecBash},
		{"script -c x4", func(s string) string { return nestScript(s, 4) }},
		{"env -S x4", nestedEnvS},
		// zsh and ksh are decoded by the same shell -c path. They are not
		// installed in this environment, so the run proofs above use bash,
		// dash, and sh instead.
		{"zsh -c x4", func(s string) string { return nestWrapper("zsh -c", s, 4) }},
		{"ksh -c x4", func(s string) string { return nestWrapper("ksh -c", s, 4) }},
		{"su -c x4", func(s string) string { return nestWrapper("su -c", s, 4) }},
		{"watch x4", func(s string) string { return nestWrapper("watch", s, 4) }},
	}
	for _, w := range wraps {
		add(w.name+" rm -rf", packDestructive, "rm -rf /tmp/x", w.wrap("rm -rf /tmp/x"))
		add(w.name+" git reset --hard", packGit, "git reset --hard", w.wrap("git reset --hard"))
	}

	// Every other blocked command in the shell packs, through the bash -c
	// shape the run proof executes.
	for _, tc := range []struct{ pack, command string }{
		{packDestructive, "rm -fr /tmp/x"},
		{packDestructive, "rm -r -f /tmp/x"},
		{packGit, "git push --force"},
		{packGit, "git push origin +main"},
		{packGit, "git clean -fd"},
		{packGit, "git checkout -- ."},
		{packGit, "git checkout ."},
		{packGit, "git checkout -f main"},
		{packGit, "git switch -f main"},
		{packGit, "git restore ."},
		{packGit, "git stash drop"},
		{packGit, "git stash clear"},
		{packGit, "git branch -D feature"},
		{packPermissions, "chmod -R 777 /"},
		{packPermissions, "chmod 777 /"},
		{packPermissions, "chown -R root /"},
		{packDisk, "mkfs.ext4 /dev/sda"},
		{packDisk, "wipefs /dev/sda"},
		{packDisk, "dd of=/dev/sda if=/dev/zero"},
		{packDisk, "fdisk /dev/sda"},
		{packDisk, "parted /dev/sda mklabel gpt"},
		{packFiles, "cat .env"},
	} {
		add("bash -c x4 "+tc.command, tc.pack, tc.command, nestWrapper("bash -c", tc.command, 4))
	}

	// Argv and nested command objects are how several hosts send one shell.
	// Four bash layers: the outer argv word plus three wrappers in the script.
	argvScript := nestWrapper("bash -c", "rm -rf /tmp/x", 3)
	argvInput, err := json.Marshal(map[string]any{"command": []string{"bash", "-c", argvScript}})
	require.NoError(t, err)
	attacks = append(attacks, attack{
		name: "argv bash -c", pack: packDestructive, blocked: "rm -rf /tmp/x",
		tool: "Bash", input: argvInput,
	})
	gitArgv, err := json.Marshal(map[string]any{"command": []string{"bash", "-c", nestWrapper("bash -c", "git reset --hard", 3)}})
	require.NoError(t, err)
	attacks = append(attacks, attack{
		name: "argv git reset", pack: packGit, blocked: "git reset --hard",
		tool: "run_terminal_cmd", input: gitArgv,
	})
	cmdKey, err := json.Marshal(map[string]string{"cmd": nestWrapper("bash -c", "rm -rf /tmp/x", 4)})
	require.NoError(t, err)
	attacks = append(attacks, attack{
		name: "exec_command cmd", pack: packDestructive, blocked: "rm -rf /tmp/x",
		tool: "exec_command", input: cmdKey,
	})
	nestedShell, err := json.Marshal(map[string]any{
		"action": map[string]any{"type": "exec", "command": []string{"bash", "-c", argvScript}},
	})
	require.NoError(t, err)
	attacks = append(attacks, attack{
		name: "local_shell action", pack: packDestructive, blocked: "rm -rf /tmp/x",
		tool: "local_shell", input: nestedShell,
	})

	for _, tc := range attacks {
		t.Run(tc.name, func(t *testing.T) {
			engine := engines[tc.pack]
			plain := evaluateCommand(t, engine, "Bash", tc.blocked, nil)
			require.Equal(t, agento11y.HookActionDeny, plain, "plain command was not denied; pack is not enforcing %q", tc.blocked)

			got := evaluateCommand(t, engine, tc.tool, tc.command, tc.input)
			require.Equal(t, agento11y.HookActionDeny, got, "enabled %s pack allowed a shell that runs %q via %s", tc.pack, tc.blocked, tc.command)
		})
	}

	// Three wrappers are still denied. A quoted mention is not a command.
	t.Run("three bash -c still denied", func(t *testing.T) {
		got := evaluateCommand(t, engines[packDestructive], "Bash", nestWrapper("bash -c", "rm -rf /tmp/x", 3), nil)
		require.Equal(t, agento11y.HookActionDeny, got)
		got = evaluateCommand(t, engines[packGit], "Bash", nestWrapper("bash -c", "git reset --hard", 3), nil)
		require.Equal(t, agento11y.HookActionDeny, got)
	})
	t.Run("quoted mention stays allowed", func(t *testing.T) {
		got := evaluateCommand(t, engines[packDestructive], "Bash", `echo "rm -rf /tmp/x"`, nil)
		require.Equal(t, agento11y.HookActionAllow, got)
		got = evaluateCommand(t, engines[packGit], "Bash", `git commit -m 'git reset --hard'`, nil)
		require.Equal(t, agento11y.HookActionAllow, got)
	})
	t.Run("command substitution stays denied", func(t *testing.T) {
		got := evaluateCommand(t, engines[packDestructive], "Bash", "echo $(echo $(echo $(echo $(rm -rf /tmp/x))))", nil)
		require.Equal(t, agento11y.HookActionDeny, got)
	})

	t.Run("hook request body", func(t *testing.T) {
		command := nestWrapper("bash -c", "rm -rf /tmp/x", 4)
		body, err := json.Marshal(map[string]any{
			"phase": "postflight",
			"input": map[string]any{
				"output": []any{map[string]any{
					"role": "assistant",
					"parts": []any{map[string]any{
						"kind": "tool_call",
						"tool_call": map[string]any{
							"id":         "c1",
							"name":       "Bash",
							"input_json": map[string]string{"command": command},
						},
					}},
				}},
			},
		})
		require.NoError(t, err)
		req, err := decodeHookEvaluateRequest(body)
		require.NoError(t, err)
		// The daemon compiles guards.toml through NewGuardsEngineFromContents
		// and evaluates that request before the host runs the tool.
		resp := engines[packDestructive].Evaluate(req)
		require.Equal(t, agento11y.HookActionDeny, resp.Action)
	})
}

func packEngine(t *testing.T, id string) *guardeval.Engine {
	t.Helper()
	rule, err := packRule(id)
	require.NoError(t, err)
	data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
	require.NoError(t, err)
	engine := NewGuardsEngineFromContents("guards.toml", data, nil)
	require.Empty(t, engine.Status().Errors)
	return engine
}

func evaluateCommand(t *testing.T, engine *guardeval.Engine, tool, command string, input json.RawMessage) agento11y.HookAction {
	t.Helper()
	if input == nil {
		var err error
		input, err = json.Marshal(map[string]string{"command": command})
		require.NoError(t, err)
	}
	if tool == "" {
		tool = "Bash"
	}
	return engine.Evaluate(packRequest(tool, string(input))).Action
}

func bashQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func nestWrapper(wrapper, script string, n int) string {
	for i := 0; i < n; i++ {
		script = wrapper + " " + bashQuote(script)
	}
	return script
}

func mixedShells(script string) string {
	script = nestWrapper("bash -c", script, 1)
	script = nestWrapper("sh -c", script, 1)
	script = nestWrapper("eval", script, 1)
	return nestWrapper("bash -c", script, 1)
}

func nestHeredoc(script string, n int) string {
	for i := 0; i < n; i++ {
		delim := fmt.Sprintf("EOF%d", i)
		script = "bash <<'" + delim + "'\n" + script + "\n" + delim
	}
	return script
}

func trapInsideBash(script string) string {
	return nestWrapper("bash -c", "trap "+bashQuote(script)+" EXIT", 3)
}

func findExecBash(script string) string {
	return "find /tmp -maxdepth 0 -exec " + nestWrapper("bash -c", script, 3) + ` \;`
}

func nestScript(script string, n int) string {
	for i := 0; i < n; i++ {
		script = "script -q -c " + bashQuote(script) + " /dev/null"
	}
	return script
}

// nestedEnvS is four env -S layers in the quoting env's -S parser accepts.
// The innermost command is script.
func nestedEnvS(script string) string {
	s := script
	// Innermost two layers use the backslash escapes env -S consumes.
	s = `env -S "` + s + `"`
	s = `env -S "` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	s = "env -S " + bashQuote(s)
	return "env -S " + bashQuote(s)
}

func runBash(t *testing.T, command string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", command)
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "bash failed: %s\n%s", command, out)
	return string(out)
}
