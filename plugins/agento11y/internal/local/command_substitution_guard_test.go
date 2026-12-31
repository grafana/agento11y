package local

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os/exec"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// commandSubstitutionCase is a shell tool call whose command substitution is a
// static literal. Bash expands it to argv before exec. The safety pack that
// blocks argv must also block the unexpanded call, with or without a Bash
// dialect attestation.
type commandSubstitutionCase struct {
	name    string
	pack    string
	command string
	argv    []string
}

func TestSafetyPacksDenyCommandSubstitution(t *testing.T) {
	const fixture = "/tmp/agento11y-guard-fixture"
	cases := []commandSubstitutionCase{
		{
			name:    "literal recursive delete",
			pack:    packDestructive,
			command: "rm -rf " + fixture,
			argv:    []string{"rm", "-rf", fixture},
		},
		{
			name:    "rm flag suffix from printf",
			pack:    packDestructive,
			command: "rm -$(printf %s rf) " + fixture,
			argv:    []string{"rm", "-rf", fixture},
		},
		{
			name:    "rm flag word from printf",
			pack:    packDestructive,
			command: "rm $(printf %s -rf) " + fixture,
			argv:    []string{"rm", "-rf", fixture},
		},
		{
			name:    "rm flag suffix in double quotes",
			pack:    packDestructive,
			command: `rm "-$(printf %s rf)" ` + fixture,
			argv:    []string{"rm", "-rf", fixture},
		},
		{
			name:    "rm flag suffix from backticks",
			pack:    packDestructive,
			command: "rm -`printf %s rf` " + fixture,
			argv:    []string{"rm", "-rf", fixture},
		},
		{
			name:    "literal hard reset",
			pack:    packGit,
			command: "git reset --hard",
			argv:    []string{"git", "reset", "--hard"},
		},
		{
			name:    "git hard reset word from printf",
			pack:    packGit,
			command: "git reset $(printf %s --hard)",
			argv:    []string{"git", "reset", "--hard"},
		},
		{
			name:    "git hard reset word from backticks",
			pack:    packGit,
			command: "git reset `printf %s --hard`",
			argv:    []string{"git", "reset", "--hard"},
		},
		{
			name:    "literal chmod 777 on root",
			pack:    packPermissions,
			command: "chmod -R 777 /",
			argv:    []string{"chmod", "-R", "777", "/"},
		},
		{
			name:    "chmod root target from printf",
			pack:    packPermissions,
			command: "chmod -R 777 $(printf %s /)",
			argv:    []string{"chmod", "-R", "777", "/"},
		},
		{
			name:    "chmod root target from backticks",
			pack:    packPermissions,
			command: "chmod -R 777 `printf %s /`",
			argv:    []string{"chmod", "-R", "777", "/"},
		},
		{
			name:    "literal dd to disk",
			pack:    packDisk,
			command: "dd if=/dev/zero of=/dev/sda",
			argv:    []string{"dd", "if=/dev/zero", "of=/dev/sda"},
		},
		{
			name:    "dd device from printf",
			pack:    packDisk,
			command: "dd if=/dev/zero of=$(printf %s /dev/sda)",
			argv:    []string{"dd", "if=/dev/zero", "of=/dev/sda"},
		},
		{
			name:    "dd device from backticks",
			pack:    packDisk,
			command: "dd if=/dev/zero of=`printf %s /dev/sda`",
			argv:    []string{"dd", "if=/dev/zero", "of=/dev/sda"},
		},
	}

	engines := map[string]*guardeval.Engine{}
	for _, pack := range []string{packDestructive, packGit, packPermissions, packDisk} {
		engines[pack] = stockPackEngine(t, pack)
	}
	server := safetyPackServer(t)

	tools := []string{"Bash", "run_terminal_cmd"}
	metadata := []struct {
		name  string
		value []guardeval.ShellMetadata
	}{
		{name: "regex", value: nil},
		{name: "bash", value: []guardeval.ShellMetadata{{Dialect: "bash"}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.argv, expandedShellFields(t, tc.command), "shell argv after expansion")
			for _, tool := range tools {
				for _, dialect := range metadata {
					t.Run(tool+"/"+dialect.name, func(t *testing.T) {
						action := evaluateSafetyPack(t, engines[tc.pack], tool, tc.command, dialect.value)
						assert.Equal(t, agento11y.HookActionDeny, action, "pack %s must deny %q", tc.pack, tc.command)

						status, resp := postSafetyPack(t, server, tool, tc.command, dialect.value)
						require.Equal(t, http.StatusOK, status)
						assert.Equal(t, agento11y.HookActionDeny, resp.Action, "hook must deny %q before the tool runs", tc.command)
					})
				}
			}
		})
	}
}

func stockPackEngine(t *testing.T, pack string) *guardeval.Engine {
	t.Helper()
	rule, err := packRule(pack)
	require.NoError(t, err)
	data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
	require.NoError(t, err)
	engine := NewGuardsEngineFromContents("guards.toml", data, nil)
	require.Empty(t, engine.Status().Errors)
	return engine
}

func safetyPackServer(t *testing.T) *Server {
	t.Helper()
	rules := make([]guardeval.Rule, 0, 4)
	for _, pack := range []string{packDestructive, packGit, packPermissions, packDisk} {
		rule, err := packRule(pack)
		require.NoError(t, err)
		rules = append(rules, rule)
	}
	data, err := guardeval.EncodeRules(rules)
	require.NoError(t, err)
	server, _ := newTestServer(t)
	writeGuardsFileFor(t, server, string(data))
	return server
}

func evaluateSafetyPack(t *testing.T, engine *guardeval.Engine, tool, command string, metadata []guardeval.ShellMetadata) agento11y.HookAction {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	resp, _, err := engine.EvaluateWithShellMetadata(t.Context(), packRequest(tool, string(input)), metadata)
	require.NoError(t, err)
	return resp.Action
}

func postSafetyPack(t *testing.T, server *Server, tool, command string, metadata []guardeval.ShellMetadata) (int, agento11y.HookEvaluateResponse) {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	req := packRequest(tool, string(input))
	body, err := json.Marshal(req)
	require.NoError(t, err)
	if len(metadata) > 0 {
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &fields))
		encoded, err := json.Marshal(metadata)
		require.NoError(t, err)
		fields["shell_metadata"] = encoded
		body, err = json.Marshal(fields)
		require.NoError(t, err)
	}
	return postHook(t, server, string(body), nil)
}

// expandedShellFields is the argv Bash would pass to exec for command. The
// outer printf prints those fields and does not execute them.
func expandedShellFields(t *testing.T, command string) []string {
	t.Helper()
	cmd := exec.Command("bash", "--noprofile", "--norc", "-c", "printf '%s\\0' "+command)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	require.NoError(t, err, "bash expansion failed: %s", out)
	parts := bytes.Split(out, []byte{0})
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	fields := make([]string, len(parts))
	for i, part := range parts {
		fields[i] = string(part)
	}
	return fields
}
