package local

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHookDeniesExpandedShellAssignments is the security property for the stock
// git, destructive, permissions, and disk packs. A Bash command whose words
// expand from a literal assignment in the same script must get the same verdict
// as the command those words expand to. The hook request is the postflight
// body the local daemon evaluates before the tool runs, both without a dialect
// (the body host hooks send) and with attested bash.
func TestHookDeniesExpandedShellAssignments(t *testing.T) {
	s, _ := newTestServer(t)
	var rules []guardeval.Rule
	for _, id := range []string{packGit, packDestructive, packPermissions, packDisk} {
		rule, err := packRule(id)
		require.NoError(t, err)
		rules = append(rules, rule)
	}
	data, err := guardeval.EncodeRules(rules)
	require.NoError(t, err)
	writeGuardsFileFor(t, s, string(data))

	cases := []struct {
		name, command string
		deny          bool
	}{
		{"rm force literal", `rm -r -f ./src`, true},
		{"git clean force literal", `git clean -nf --no-dry-run`, true},
		{"chmod 777 root literal", `chmod 777 /`, true},
		{"chmod recursive root literal", `chmod 755 -R /`, true},
		{"fdisk write literal", `fdisk -o -l /dev/sda`, true},

		{"rm force via assignment", `HOME=-f; rm -r "$HOME" ./src`, true},
		{"rm force via env", `env HOME=-f bash -c 'rm -r "$HOME" ./src'`, true},
		{"git clean via assignment", `HOME=--no-dry-run; git clean -nf "$HOME"`, true},
		{"chmod 777 via assignment", `HOME='777 /'; chmod $HOME ./src`, true},
		{"chmod 777 after boundary", `HOME='777 /'; chmod -- $HOME ./src`, true},
		{"chmod recursive via assignment", `HOME=-R; chmod 755 "$HOME" /`, true},
		{"fdisk via assignment", `HOME=-o; fdisk "$HOME" -l /dev/sda`, true},

		{"rm without force", `rm -r ./src`, false},
		{"rm force word after boundary", `HOME=-f; rm -r -- "$HOME" ./src`, false},
		{"git clean dry run", `git clean -nf`, false},
		{"git clean option after boundary", `HOME=--no-dry-run; git clean -nf -- "$HOME"`, false},
		{"chmod project", `chmod 755 ./src`, false},
		{"fdisk list", `fdisk -l /dev/sda`, false},
		{"echo", `echo ok`, false},
	}

	for _, attested := range []bool{false, true} {
		mode := "unattested"
		if attested {
			mode = "bash"
		}
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				status, resp := postHook(t, s, assignmentHookBody(t, tc.command, attested), nil)
				require.Equal(t, http.StatusOK, status)
				assert.Equal(t, tc.deny, resp.Action == agento11y.HookActionDeny, "action=%s %s", resp.Action, assignmentExplanations(resp))
			})
		}
	}
}

func assignmentHookBody(t *testing.T, command string, bash bool) string {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	fields := map[string]any{
		"phase":   "postflight",
		"context": map[string]string{"agent_name": "claude-code"},
		"input": map[string]any{
			"output": []any{map[string]any{
				"role": "assistant",
				"parts": []any{map[string]any{
					"kind": "tool_call",
					"tool_call": map[string]any{
						"id":         "c1",
						"name":       "Bash",
						"input_json": json.RawMessage(input),
					},
				}},
			}},
		},
	}
	if bash {
		fields["shell_metadata"] = []map[string]any{{
			"message_index": 0,
			"part_index":    0,
			"dialect":       "bash",
		}}
	}
	body, err := json.Marshal(fields)
	require.NoError(t, err)
	return string(body)
}

func assignmentExplanations(resp agento11y.HookEvaluateResponse) string {
	var parts []string
	for _, ev := range resp.Evaluations {
		if ev.Explanation != "" {
			parts = append(parts, ev.Explanation)
		}
	}
	return strings.Join(parts, "; ")
}
