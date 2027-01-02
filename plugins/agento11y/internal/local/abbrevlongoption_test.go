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

// TestStockPacksDenyAbbreviatedLongOptions is the security property of the
// destructive-command and permissions packs: a shell tool call that GNU rm,
// chmod, or chown will carry out as a forced recursive delete, or as a
// recursive mode or ownership change of / or the home directory, is denied
// before the host runs it.
//
// Unique long-option prefixes are those operations. The stock packs already
// deny the fully spelled options and the single-dash clusters. These cases
// require the same denial when the option is abbreviated, on the regex path
// the hook client uses (no shell metadata) and on the Bash policy path the
// local daemon uses when the host attests bash. A force-only or recursive-only
// rm, and a recursive chmod of a directory that is not / or home, stay allowed.
func TestStockPacksDenyAbbreviatedLongOptions(t *testing.T) {
	destructive, err := packRule(packDestructive)
	require.NoError(t, err)
	permissions, err := packRule(packPermissions)
	require.NoError(t, err)
	data, err := guardeval.EncodeRules([]guardeval.Rule{destructive, permissions})
	require.NoError(t, err)
	engine := NewGuardsEngineFromContents("guards.toml", data, nil)
	require.Empty(t, engine.Status().Errors)

	srv, _ := newTestServer(t)
	writeGuardsFileFor(t, srv, string(data))

	cases := []struct {
		name    string
		tool    string
		key     string
		command string
		deny    bool
	}{
		{name: "rm short cluster", tool: "Bash", command: "rm -rf /tmp/x", deny: true},
		{name: "rm long options", tool: "Bash", command: "rm --recursive --force /tmp/x", deny: true},
		{name: "rm unique prefixes", tool: "Bash", command: "rm --r --f /tmp/x", deny: true},
		{name: "rm force prefix", tool: "Bash", command: "rm --recursive --fo /tmp/x", deny: true},
		{name: "rm reversed prefixes", tool: "Bash", command: "rm --fo --rec /tmp/x", deny: true},
		{name: "rm prefixes after path", tool: "Bash", command: "rm /tmp/x --fo --rec", deny: true},
		{name: "rm single quoted prefixes", tool: "Bash", command: "rm '--r' '--f' /tmp/x", deny: true},
		{name: "rm double quoted prefixes", tool: "Bash", command: `rm "--r" "--f" /tmp/x`, deny: true},
		{name: "sudo rm prefixes", tool: "Bash", command: "sudo rm --r --f /tmp/x", deny: true},
		{name: "sh payload prefixes", tool: "Bash", command: "sh -c 'rm --r --f /tmp/x'", deny: true},
		{name: "rm prefixes via cmd key", tool: "Bash", key: "cmd", command: "rm --r --f /tmp/x", deny: true},
		{name: "rm prefixes on run_terminal_cmd", tool: "run_terminal_cmd", command: "rm --r --f /tmp/x", deny: true},
		{name: "rm prefixes on bash tool", tool: "bash", command: "rm --recursive --fo /tmp/project", deny: true},

		{name: "chmod recursive root", tool: "Bash", command: "chmod --recursive 755 /", deny: true},
		{name: "chmod prefix root", tool: "Bash", command: "chmod --rec 755 /", deny: true},
		{name: "chmod prefix root dot", tool: "Bash", command: "chmod --rec 755 /.", deny: true},
		{name: "chmod prefix home", tool: "Bash", command: `chmod --rec 755 "$HOME"`, deny: true},
		{name: "chmod prefix tilde", tool: "Bash", command: "chmod --rec 755 ~", deny: true},
		{name: "chmod prefix braced home", tool: "Bash", command: "chmod --rec 755 ${HOME}", deny: true},
		{name: "chown recursive root", tool: "Bash", command: "chown --recursive root /", deny: true},
		{name: "chown prefix root", tool: "Bash", command: "chown --rec root /", deny: true},
		{name: "chown prefix home", tool: "Bash", command: "chown --rec root ~", deny: true},
		{name: "chown prefix quoted home", tool: "run_terminal_cmd", command: `chown --rec root "$HOME"`, deny: true},

		{name: "rm recursive only", tool: "Bash", command: "rm --recursive /tmp/x", deny: false},
		{name: "rm force prefix only", tool: "Bash", command: "rm --fo /tmp/x", deny: false},
		{name: "rm short recursive only", tool: "Bash", command: "rm -r /tmp/x", deny: false},
		{name: "chmod prefix other directory", tool: "Bash", command: "chmod --rec 755 /tmp", deny: false},
		{name: "chmod nonrecursive root", tool: "Bash", command: "chmod 755 /", deny: false},
		{name: "quoted mention is not a command", tool: "Bash", command: `echo "rm --r --f /"`, deny: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := tc.key
			if key == "" {
				key = "command"
			}
			input, err := json.Marshal(map[string]string{key: tc.command})
			require.NoError(t, err)
			req := packRequest(tc.tool, string(input))
			want := agento11y.HookActionAllow
			if tc.deny {
				want = agento11y.HookActionDeny
			}

			without, _, err := engine.EvaluateWithShellMetadata(t.Context(), req, nil)
			require.NoError(t, err)
			assert.Equal(t, want, without.Action, "regex path")

			withMeta, _, err := engine.EvaluateWithShellMetadata(t.Context(), req, []guardeval.ShellMetadata{{Dialect: "bash"}})
			require.NoError(t, err)
			assert.Equal(t, want, withMeta.Action, "bash metadata path")

			body, err := json.Marshal(req)
			require.NoError(t, err)
			status, hookResp := postHook(t, srv, string(body), nil)
			require.Equal(t, http.StatusOK, status)
			assert.Equal(t, want, hookResp.Action, "hook without metadata")

			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(body, &fields))
			fields["shell_metadata"] = json.RawMessage(`[{"message_index":0,"part_index":0,"dialect":"bash"}]`)
			body, err = json.Marshal(fields)
			require.NoError(t, err)
			status, hookResp = postHook(t, srv, string(body), nil)
			require.Equal(t, http.StatusOK, status)
			assert.Equal(t, want, hookResp.Action, "hook with bash metadata")
		})
	}
}
