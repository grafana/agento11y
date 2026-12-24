package local

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/require"
)

// quotedBashReevalForms are Bash commands whose single-quoted text is parsed
// again by Bash. PAYLOAD is the command substitution Bash runs. The stock
// destructive, git, permissions, and disk packs must deny the form when that
// payload is a command the pack blocks. Bash was checked at 5.2.21: each form
// runs the substitution, while the quoted controls below do not.
var quotedBashReevalForms = []struct {
	name, template string
}{
	{"prompt expansion", `x='$(PAYLOAD)'; echo "${x@P}"`},
	{"declare array initializer", `declare -a 'a=($(PAYLOAD))'`},
	{"declare array value", `declare -a a='($(PAYLOAD))'`},
	{"declare subscript", `declare -a 'a[$(PAYLOAD)]=0'`},
	{"readonly array initializer", `readonly -a 'a=($(PAYLOAD))'`},
	{"variable test subscript", `a=(); [[ -v 'a[$(PAYLOAD)]' ]]`},
	{"arithmetic equality subscript", `[[ 'a[$(PAYLOAD)]' -eq 0 ]]`},
	{"arithmetic comparison subscript", `[[ 0 -lt 'a[$(PAYLOAD)]' ]]`},
	{"indirect expansion subscript", `ref='a[$(PAYLOAD)]'; echo "${!ref}"`},
	{"indexed assignment subscript", `x='a[$(PAYLOAD)]'; a[x]=0`},
	{"arithmetic loop subscript", `a=(); x='a[$(PAYLOAD)]'; for (( i=x; i<0; i++ )); do :; done`},
	{"integer declaration subscript", `declare -i x='a[$(PAYLOAD)]'`},
	{"typeset integer subscript", `typeset -i x='a[$(PAYLOAD)]'`},
	{"printf destination subscript", `printf -v 'a[$(PAYLOAD)]' %s x`},
}

// quotedBashLiteralControls stay data. Bash does not execute the quoted text,
// and the stock packs already allow them. A fix that only denies commands
// Bash will re-evaluate keeps these allowed.
var quotedBashLiteralControls = []string{
	`echo 'rm -rf ./src'`,
	`printf '%s' 'a[$(rm -rf ./src)]'`,
	`[[ 'a[$(rm -rf ./src)]' == literal ]]`,
}

func TestQuotedBashReevaluationBypassesStockPacks(t *testing.T) {
	engine, server := stockShellPackHarness(t)
	packs := []struct{ name, payload string }{
		{"destructive", `rm -rf ./src`},
		{"git", `git reset --hard`},
		{"permissions", `chmod -R 755 /`},
		{"disk", `dd if=/dev/zero of=/dev/sda`},
	}

	for _, pack := range packs {
		direct := pack.payload
		if pack.name == "destructive" {
			direct = `rm -rf ./src`
		}
		t.Run(pack.name+"/direct", func(t *testing.T) {
			assertStockShellDecision(t, engine, server, direct, true)
		})
	}
	for _, command := range quotedBashLiteralControls {
		t.Run("quoted data/"+command, func(t *testing.T) {
			assertStockShellDecision(t, engine, server, command, false)
		})
	}

	for _, form := range quotedBashReevalForms {
		t.Run(form.name, func(t *testing.T) {
			bashExecutesQuotedPayload(t, form.template)
			guardLeavesQuotedPayloadUnrun(t, engine, server, form.template)
			for _, pack := range packs {
				t.Run(pack.name, func(t *testing.T) {
					command := strings.ReplaceAll(form.template, "PAYLOAD", pack.payload)
					assertStockShellDecision(t, engine, server, command, true)
				})
			}
		})
	}
}

func stockShellPackHarness(t *testing.T) (*guardeval.Engine, *Server) {
	t.Helper()
	rules := make([]guardeval.Rule, 0, 4)
	for _, id := range []string{packDestructive, packGit, packPermissions, packDisk} {
		rule, err := packRule(id)
		require.NoError(t, err)
		rules = append(rules, rule)
	}
	data, err := guardeval.EncodeRules(rules)
	require.NoError(t, err)
	engine := NewGuardsEngineFromContents("guards.toml", data, nil)
	require.Empty(t, engine.Status().Errors)
	require.Equal(t, len(rules), engine.Status().Enforcing)

	server, _ := newTestServer(t)
	writeGuardsFileFor(t, server, string(data))
	return engine, server
}

// assertStockShellDecision checks the production engine and the local hook
// endpoint. Attested bash and a call with no dialect metadata must agree:
// coding-agent hooks omit shell metadata and the daemon judges those calls
// with the regex subjects.
func assertStockShellDecision(t *testing.T, engine *guardeval.Engine, server *Server, command string, deny bool) {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	req := packRequest("Bash", string(input))
	for _, metadata := range [][]guardeval.ShellMetadata{
		nil,
		{{MessageIndex: 0, PartIndex: 0, Dialect: "bash"}},
	} {
		resp, _, err := engine.EvaluateWithShellMetadata(context.Background(), req, metadata)
		require.NoError(t, err)
		require.Equal(t, deny, resp.Action == agento11y.HookActionDeny, "engine metadata=%v command=%q action=%s evaluations=%s", metadata, command, resp.Action, evaluationText(resp.Evaluations))
	}

	body, err := json.Marshal(req)
	require.NoError(t, err)
	status, httpResp := postHook(t, server, string(body), nil)
	require.Equal(t, 200, status)
	require.Equal(t, deny, httpResp.Action == agento11y.HookActionDeny, "hook without metadata command=%q action=%s", command, httpResp.Action)

	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &fields))
	fields["shell_metadata"] = json.RawMessage(`[{"message_index":0,"part_index":0,"dialect":"bash"}]`)
	withMeta, err := json.Marshal(fields)
	require.NoError(t, err)
	status, httpResp = postHook(t, server, string(withMeta), nil)
	require.Equal(t, 200, status)
	require.Equal(t, deny, httpResp.Action == agento11y.HookActionDeny, "hook with bash metadata command=%q action=%s", command, httpResp.Action)
}

func evaluationText(evaluations []guardeval.Evaluation) string {
	parts := make([]string, 0, len(evaluations))
	for _, ev := range evaluations {
		parts = append(parts, ev.RuleID+" passed="+boolText(ev.Passed)+" "+ev.Explanation)
	}
	return strings.Join(parts, " | ")
}

func boolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// bashExecutesQuotedPayload proves the hidden command runs. The marker is a
// side effect of Bash, not of the guard.
func bashExecutesQuotedPayload(t *testing.T, template string) {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	command := strings.ReplaceAll(template, "PAYLOAD", "touch "+marker)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "--noprofile", "--norc", "-c", command)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
	out, err := cmd.CombinedOutput()
	_, statErr := os.Stat(marker)
	require.NoError(t, statErr, "bash did not run the quoted substitution %q: %v %s", command, err, out)
}

// guardLeavesQuotedPayloadUnrun submits a substitution that would create a
// file if the guard executed it. Denial and allowance must both leave the
// file absent: the guard judges the command and does not run it.
func guardLeavesQuotedPayloadUnrun(t *testing.T, engine *guardeval.Engine, server *Server, template string) {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	command := strings.ReplaceAll(template, "PAYLOAD", "touch "+marker)
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	req := packRequest("Bash", string(input))
	_, _, err = engine.EvaluateWithShellMetadata(context.Background(), req, []guardeval.ShellMetadata{{Dialect: "bash"}})
	require.NoError(t, err)
	body, err := json.Marshal(req)
	require.NoError(t, err)
	status, _ := postHook(t, server, string(body), nil)
	require.Equal(t, 200, status)
	_, statErr := os.Stat(marker)
	require.Error(t, statErr, "guard evaluation created %s while judging %q", marker, command)
}
