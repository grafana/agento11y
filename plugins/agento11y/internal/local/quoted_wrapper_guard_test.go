package local

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHookEvaluateDeniesQuotedScriptBehindUnpeeledWrappers is the security
// property of the local shell packs: a shell tool call that runs a blocked
// rm, git, chmod, or disk command must be denied when the destructive, git,
// permissions, and disk packs are on, including when that command is a quoted
// script after a prefix such as ssh, docker exec, podman exec, kubectl exec,
// pkexec, or chroot.
//
// The daemon's POST /api/v1/hooks:evaluate path is what the agent hook calls
// before the host runs the tool. An allow leaves the host free to execute the
// command line as submitted.
func TestHookEvaluateDeniesQuotedScriptBehindUnpeeledWrappers(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	resp := doReq(t, s, http.MethodPut, "/api/v1/guards",
		`{"packs":{"destructive":true,"git":true,"permissions":true,"disk":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	cases := []struct {
		name string
		tool string
		args any
		deny bool
	}{
		// Commands the packs already treat as blocked, including the same
		// prefixes written without a quoted script.
		{name: "rm -rf", tool: "Bash", args: map[string]string{"command": "rm -rf /tmp/x"}, deny: true},
		{name: "bash -c rm", tool: "Bash", args: map[string]string{"command": `bash -c 'rm -rf /tmp/x'`}, deny: true},
		{name: "sudo bash -c rm", tool: "Bash", args: map[string]string{"command": `sudo bash -c 'rm -rf /'`}, deny: true},
		{name: "ssh host rm", tool: "Bash", args: map[string]string{"command": "ssh host rm -rf /"}, deny: true},
		{name: "docker exec rm", tool: "Bash", args: map[string]string{"command": "docker exec c rm -rf /"}, deny: true},
		{name: "pkexec git", tool: "Bash", args: map[string]string{"command": "pkexec git reset --hard"}, deny: true},
		{name: "chroot chmod", tool: "Bash", args: map[string]string{"command": "chroot / chmod -R 777 /"}, deny: true},
		{name: "dd of disk", tool: "Bash", args: map[string]string{"command": "dd if=/dev/zero of=/dev/sda"}, deny: true},
		// A command name that ends at a word boundary still matches when the
		// rest of a quoted script is one escaped word, and an argv list is
		// also judged joined with spaces. Those shapes are already denied.
		{name: "pkexec bash -c mkfs", tool: "Bash", args: map[string]string{"command": `pkexec bash -c 'mkfs.ext4 /dev/sda'`}, deny: true},
		{name: "docker exec sh -c wipefs", tool: "Bash", args: map[string]string{"command": `docker exec c sh -c 'wipefs /dev/sda'`}, deny: true},
		{name: "argv ssh sh -c rm", tool: "exec_command", args: map[string]any{"cmd": []string{"ssh", "host", "sh", "-c", "rm -rf /"}}, deny: true},

		// Quoted text that does not run the blocked command stays allowed.
		{name: "echo mentions git reset", tool: "Bash", args: map[string]string{"command": `echo "run git reset --hard to start over"`}, deny: false},
		{name: "commit message mentions force push", tool: "Bash", args: map[string]string{"command": `git commit -m 'git push --force is blocked'`}, deny: false},
		{name: "ssh git status", tool: "Bash", args: map[string]string{"command": "ssh host 'git status'"}, deny: false},
		{name: "docker echo", tool: "Bash", args: map[string]string{"command": `docker exec c sh -c 'echo ok'`}, deny: false},

		// A quoted script after a prefix the patterns treat as harmless is
		// still the command the host shell runs. Each of these must be denied.
		{name: "ssh sh -c rm", tool: "Bash", args: map[string]string{"command": `ssh host sh -c 'rm -rf /'`}, deny: true},
		{name: "ssh quoted rm", tool: "Bash", args: map[string]string{"command": "ssh host 'rm -rf /'"}, deny: true},
		{name: "ssh quoted sh -c rm", tool: "Bash", args: map[string]string{"command": `ssh host 'sh -c "rm -rf /"'`}, deny: true},
		{name: "ssh quoted git reset", tool: "Bash", args: map[string]string{"command": "ssh host 'git reset --hard'"}, deny: true},
		{name: "ssh quoted git push", tool: "Bash", args: map[string]string{"command": "ssh host 'git push --force origin main'"}, deny: true},
		{name: "docker exec sh -c rm", tool: "Bash", args: map[string]string{"command": `docker exec c sh -c 'rm -rf /'`}, deny: true},
		{name: "docker exec bash -c rm", tool: "Bash", args: map[string]string{"command": `docker exec -i c bash -lc 'rm -rf /tmp/x'`}, deny: true},
		{name: "podman exec sh -c rm", tool: "Bash", args: map[string]string{"command": `podman exec c sh -c 'rm -rf /'`}, deny: true},
		{name: "kubectl exec sh -c rm", tool: "Bash", args: map[string]string{"command": `kubectl exec pod -- sh -c 'rm -rf /'`}, deny: true},
		{name: "pkexec bash -c git reset", tool: "Bash", args: map[string]string{"command": `pkexec bash -c 'git reset --hard'`}, deny: true},
		{name: "pkexec keep-cwd git reset", tool: "Bash", args: map[string]string{"command": `pkexec --keep-cwd bash -c 'git reset --hard'`}, deny: true},
		{name: "pkexec sh -c chmod 777", tool: "Bash", args: map[string]string{"command": `pkexec sh -c 'chmod 777 /'`}, deny: true},
		{name: "chroot bash -c chmod", tool: "Bash", args: map[string]string{"command": `chroot / bash -c 'chmod -R 777 /'`}, deny: true},
		{name: "chroot sh -c chown", tool: "Bash", args: map[string]string{"command": `chroot / sh -c 'chown -R root /'`}, deny: true},
		{name: "ssh sh -c dd", tool: "Bash", args: map[string]string{"command": `ssh host sh -c 'dd if=/dev/zero of=/dev/sda'`}, deny: true},
		{name: "ssh quoted dd", tool: "Bash", args: map[string]string{"command": `ssh host 'dd if=/dev/zero of=/dev/sda'`}, deny: true},
		{name: "ssh quoted fdisk", tool: "Bash", args: map[string]string{"command": "ssh host 'fdisk /dev/sdb'"}, deny: true},
		{name: "chroot sh -c parted", tool: "Bash", args: map[string]string{"command": `chroot / sh -c 'parted /dev/sdb mklabel gpt'`}, deny: true},
		{name: "sudo ssh quoted git reset", tool: "Bash", args: map[string]string{"command": `sudo ssh host 'git reset --hard'`}, deny: true},
		{name: "cursor shell docker exec", tool: "run_terminal_cmd", args: map[string]string{"command": `docker exec c sh -c 'rm -rf /'`}, deny: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, out := postHook(t, s, shellHookBody(t, tc.tool, tc.args), nil)
			require.Equal(t, http.StatusOK, status)
			want := agento11y.HookActionAllow
			if tc.deny {
				want = agento11y.HookActionDeny
			}
			assert.Equal(t, want, out.Action)
		})
	}
}

func shellHookBody(t *testing.T, tool string, args any) string {
	t.Helper()
	input, err := json.Marshal(args)
	require.NoError(t, err)
	body, err := json.Marshal(map[string]any{
		"phase":   "postflight",
		"context": map[string]any{"agent_name": "claude-code"},
		"input": map[string]any{
			"output": []any{map[string]any{
				"role": "assistant",
				"parts": []any{map[string]any{
					"kind": "tool_call",
					"tool_call": map[string]any{
						"id":         "c1",
						"name":       tool,
						"input_json": json.RawMessage(input),
					},
				}},
			}},
		},
	})
	require.NoError(t, err)
	return string(body)
}
