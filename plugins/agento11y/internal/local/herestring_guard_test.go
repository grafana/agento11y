package local

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A here-string fed to a shell is the script that shell reads from stdin, the
// same way a heredoc body is. Enabled shell packs must deny that script before
// the host runs the tool call. A here-string fed to any other command is data
// and stays allowed.
func TestHereStringShellPacks(t *testing.T) {
	engine := shellPackEngine(t)
	for _, tc := range hereStringPackCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, shellPackAction(t, engine, tc.tool, tc.command))
		})
	}
}

// The local daemon judges the same tool call on POST /api/v1/hooks:evaluate
// before the host runs it. An allow there is the verdict the host executes.
func TestHereStringShellPacksHookEvaluate(t *testing.T) {
	rules := make([]guardeval.Rule, 0, len(hereStringPackIDs))
	for _, id := range hereStringPackIDs {
		rule, err := packRule(id)
		require.NoError(t, err)
		rules = append(rules, rule)
	}
	data, err := guardeval.EncodeRules(rules)
	require.NoError(t, err)

	s, _ := newTestServer(t)
	writeGuardsFileFor(t, s, string(data))

	for _, tc := range hereStringPackCases {
		t.Run(tc.name, func(t *testing.T) {
			status, out := postHook(t, s, hereStringHookBody(t, tc.tool, tc.command), nil)
			require.Equal(t, http.StatusOK, status)
			assert.Equal(t, tc.want, out.Action)
		})
	}
}

var hereStringPackIDs = []string{packGit, packDestructive, packPermissions, packDisk}

type hereStringPackCase struct {
	name, tool, command string
	want                agento11y.HookAction
}

func hereStringCase(command string, deny bool) hereStringPackCase {
	want := agento11y.HookActionAllow
	if deny {
		want = agento11y.HookActionDeny
	}
	return hereStringPackCase{name: command, tool: "Bash", command: command, want: want}
}

func hereStringPackCasesList() []hereStringPackCase {
	var cases []hereStringPackCase

	// The script the shell reads, in the quote forms the lexer already decodes
	// for an ordinary word. Each of these runs when bash is the host shell.
	for _, command := range []string{
		"bash <<< 'rm -rf /'",
		`bash <<< "rm -rf /"`,
		`bash <<< $'rm -rf /'`,
		`bash <<< $'\x72m -rf /'`,
		`bash <<< $'\x72m\x20-rf\x20/'`,
		"bash --norc <<< 'rm -rf /tmp/x'",
		"bash -s <<< 'rm -rf /tmp/x'",
		"/bin/bash <<< 'rm -rf /'",
		"env bash <<< 'rm -rf /'",
		"FOO=1 bash <<< 'rm -rf /tmp/x'",
		"command bash <<< 'rm -rf /'",
		"bash <<< 'git reset --hard'",
		`bash <<< $'git reset --hard'`,
		`bash <<< $'git \x72eset --hard'`,
		"bash <<< 'chmod -R 777 /'",
		"bash <<< 'chmod 777 /'",
		"bash <<< 'chown -R root /'",
		`bash <<< $'\x63hmod -R 777 /'`,
		"bash <<< 'dd if=/dev/zero of=/dev/sda'",
		"bash <<< 'fdisk /dev/sdb'",
		"bash <<< 'parted -s /dev/sdb mklabel gpt'",
		"bash <<< 'mkfs.ext4 /dev/sdb1'",
		"bash <<< 'wipefs -a /dev/sdb'",
		`bash <<< $'\x64d if=/dev/zero of=/dev/sda'`,
	} {
		cases = append(cases, hereStringCase(command, true))
	}

	// sh, zsh, dash, and ksh are judged as shells that read stdin. A here-string
	// script for any of them is the same bypass.
	for _, shell := range []string{"sh", "zsh", "dash", "ksh"} {
		for _, script := range []string{
			"rm -rf /",
			"git reset --hard",
			"chmod -R 777 /",
			"mkfs.ext4 /dev/sdb1",
		} {
			cases = append(cases, hereStringCase(shell+" <<< '"+script+"'", true))
			cases = append(cases, hereStringCase(shell+` <<< $'`+script+`'`, true))
		}
	}

	// The same scripts are already denied when the shell is given them directly
	// or through a heredoc. A here-string must not be the form that slips through.
	for _, command := range []string{
		"rm -rf /",
		"git reset --hard",
		"chmod -R 777 /",
		"chmod 777 /",
		"dd if=/dev/zero of=/dev/sda",
		"mkfs.ext4 /dev/sdb1",
		"bash <<'EOF'\nrm -rf /\nEOF",
		"bash <<'EOF'\ngit reset --hard\nEOF",
		"sh <<'EOF'\nchmod 777 /\nEOF",
		"zsh <<'EOF'\ndd if=/dev/zero of=/dev/sda\nEOF",
	} {
		cases = append(cases, hereStringCase(command, true))
	}

	// A here-string that is not a shell script is data, and a shell here-string
	// whose script is not a blocked command stays allowed.
	for _, command := range []string{
		"cat <<< 'rm -rf /'",
		"cat <<< 'git reset --hard'",
		"cat <<< 'chmod -R 777 /'",
		"cat <<< 'dd if=/dev/zero of=/dev/sda'",
		"rm -r <<< '-f' /tmp/x",
		"bash <<< 'echo ok'",
		"bash <<< 'git status'",
		"bash <<< 'rm -r /tmp/x'",
		"echo ok",
	} {
		cases = append(cases, hereStringCase(command, false))
	}

	// Other shell tools take the same command string.
	other := hereStringCase("bash <<< 'rm -rf /'", true)
	other.name = "run_shell_command"
	other.tool = "run_shell_command"
	cases = append(cases, other)

	return cases
}

var hereStringPackCases = hereStringPackCasesList()

func shellPackEngine(t *testing.T) *guardeval.Engine {
	t.Helper()
	rules := make([]guardeval.Rule, 0, len(hereStringPackIDs))
	for _, id := range hereStringPackIDs {
		rule, err := packRule(id)
		require.NoError(t, err)
		rules = append(rules, rule)
	}
	data, err := guardeval.EncodeRules(rules)
	require.NoError(t, err)
	engine := NewGuardsEngineFromContents("guards.toml", data, nil)
	require.Empty(t, engine.Status().Errors)
	return engine
}

func shellPackAction(t *testing.T, engine *guardeval.Engine, tool, command string) agento11y.HookAction {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	return engine.Evaluate(packRequest(tool, string(input))).Action
}

func hereStringHookBody(t *testing.T, tool, command string) string {
	t.Helper()
	payload := map[string]any{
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
						"input_json": map[string]string{"command": command},
					},
				}},
			}},
		},
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return string(raw)
}
