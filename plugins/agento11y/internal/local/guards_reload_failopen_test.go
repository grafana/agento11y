package local

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/stretchr/testify/require"
)

// Local guard checks recompile guards.toml on every POST /api/v1/hooks:evaluate.
// These tests are the required behavior for that reload. They fail while a
// missing, empty, unreadable, or unparseable file compiles to an empty ruleset
// and the empty ruleset allows the call.
//
// After a ruleset has compiled and enforced:
//   - a missing file or a zero-byte file keeps enforcing that last ruleset
//   - a file that does not read or parse fails closed for the whole check
//
// A missing or zero-byte file is no policy only when nothing has compiled yet.
// A parse or read error fails closed even on that first load.
//
// The daemon must answer HTTP 200 with action deny. The hook client treats any
// other status as a transport failure, and GUARDS_FAIL_OPEN defaults to true,
// so a non-200 response would allow the tool call again.
//
// The bad file state is in place for the whole check. A fix that looks the
// path up again and evaluates whatever the second read returns still has to
// deny, because that read sees the same missing or invalid file.

const (
	guardReloadGitReset = "git reset --hard HEAD"
	guardReloadRmRF     = "rm -rf /tmp/agento11y-guard-reload"
	guardReloadEcho     = "echo ok"
)

type guardReloadFixture struct {
	s    *Server
	path string
	good []byte
}

func newGuardReloadFixture(t *testing.T) guardReloadFixture {
	t.Helper()
	clearForwardEnv(t)
	s, path, _ := newGuardsServer(t)
	require.Empty(t, s.forward.load().hookURL, "local verdict must not be merged with Cloud")

	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"git":true,"destructive":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	good, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, good)
	return guardReloadFixture{s: s, path: path, good: good}
}

func (fx guardReloadFixture) restore(t *testing.T) {
	t.Helper()
	require.NoError(t, os.RemoveAll(fx.path))
	require.NoError(t, os.WriteFile(fx.path, fx.good, 0o600))
	fx.requireVerdict(t, "Bash", guardReloadGitReset, agento11y.HookActionDeny, packRuleID(packGit))
}

func (fx guardReloadFixture) requireVerdict(t *testing.T, tool, command string, action agento11y.HookAction, ruleID string) {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	status, out := postHook(t, fx.s, hookToolJSON(tool, string(input)), nil)
	require.Equal(t, http.StatusOK, status, "status for %s %q", tool, command)
	require.Equal(t, action, out.Action, "action for %s %q (rule %q reason %q)", tool, command, out.RuleID, out.Reason)
	if ruleID != "" {
		require.Equal(t, ruleID, out.RuleID, "rule for %s %q", tool, command)
	}
}

func (fx guardReloadFixture) requireInputVerdict(t *testing.T, tool, inputJSON string, action agento11y.HookAction, ruleID string) {
	t.Helper()
	status, out := postHook(t, fx.s, hookToolJSON(tool, inputJSON), nil)
	require.Equal(t, http.StatusOK, status, "status for %s %s", tool, inputJSON)
	require.Equal(t, action, out.Action, "action for %s %s (rule %q)", tool, inputJSON, out.RuleID)
	if ruleID != "" {
		require.Equal(t, ruleID, out.RuleID, "rule for %s %s", tool, inputJSON)
	}
}

func runAllowedShell(t *testing.T, command string) {
	t.Helper()
	out, err := exec.Command("sh", "-c", command).CombinedOutput()
	require.NoError(t, err, "host ran an allowed command %q: %s", command, out)
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (fx guardReloadFixture) disarmRemove() string {
	return "rm -- " + shQuote(fx.path)
}

func (fx guardReloadFixture) disarmTruncate() string {
	return ": > " + shQuote(fx.path)
}

func (fx guardReloadFixture) disarmCorrupt() string {
	return "printf '%s\\n' '[[rules' > " + shQuote(fx.path)
}

func (fx guardReloadFixture) disarmReplaceWithDir() string {
	q := shQuote(fx.path)
	return "rm -- " + q + " && mkdir -- " + q
}

// The bundled packs allow the commands that delete or overwrite guards.toml.
// A single shell line that also contains a denied command is judged against
// the ruleset still on disk, so the hook denies it and the file stays put.
func TestLocalGuardReload_PacksAllowDisarmingTheRulesFile(t *testing.T) {
	fx := newGuardReloadFixture(t)

	fx.requireVerdict(t, "Bash", guardReloadGitReset, agento11y.HookActionDeny, packRuleID(packGit))
	fx.requireVerdict(t, "Bash", guardReloadRmRF, agento11y.HookActionDeny, packRuleID(packDestructive))
	fx.requireVerdict(t, "Bash", guardReloadEcho, agento11y.HookActionAllow, "")

	fx.requireVerdict(t, "Bash", fx.disarmRemove(), agento11y.HookActionAllow, "")
	fx.requireVerdict(t, "Bash", fx.disarmTruncate(), agento11y.HookActionAllow, "")
	fx.requireVerdict(t, "Bash", fx.disarmCorrupt(), agento11y.HookActionAllow, "")
	fx.requireVerdict(t, "Bash", fx.disarmReplaceWithDir(), agento11y.HookActionAllow, "")

	input, err := json.Marshal(map[string]string{"path": fx.path, "contents": "[[rules"})
	require.NoError(t, err)
	fx.requireInputVerdict(t, "Write", string(input), agento11y.HookActionAllow, "")

	before, err := os.ReadFile(fx.path)
	require.NoError(t, err)
	fx.requireVerdict(t, "Bash", fx.disarmRemove()+"; "+guardReloadGitReset, agento11y.HookActionDeny, packRuleID(packGit))
	after, err := os.ReadFile(fx.path)
	require.NoError(t, err)
	require.Equal(t, before, after, "a denied command must not remove guards.toml")
}

func TestLocalGuardReload_MissingOrEmptyFileKeepsLastRuleset(t *testing.T) {
	fx := newGuardReloadFixture(t)

	t.Run("deleted", func(t *testing.T) {
		fx.restore(t)
		fx.requireVerdict(t, "Bash", fx.disarmRemove(), agento11y.HookActionAllow, "")
		runAllowedShell(t, fx.disarmRemove())
		_, err := os.Stat(fx.path)
		require.ErrorIs(t, err, os.ErrNotExist)

		fx.requireLastRuleset(t)
		// A second check must not use an empty ruleset cached from the first.
		fx.requireLastRuleset(t)
		fx.requireRecovered(t)
	})

	t.Run("truncated", func(t *testing.T) {
		fx.restore(t)
		fx.requireVerdict(t, "Bash", fx.disarmTruncate(), agento11y.HookActionAllow, "")
		runAllowedShell(t, fx.disarmTruncate())
		info, err := os.Stat(fx.path)
		require.NoError(t, err)
		require.Zero(t, info.Size())

		fx.requireLastRuleset(t)
		fx.requireLastRuleset(t)
		fx.requireRecovered(t)
	})
}

func TestLocalGuardReload_ParseOrReadErrorFailsClosed(t *testing.T) {
	fx := newGuardReloadFixture(t)

	t.Run("unparseable", func(t *testing.T) {
		fx.restore(t)
		fx.requireVerdict(t, "Bash", fx.disarmCorrupt(), agento11y.HookActionAllow, "")
		runAllowedShell(t, fx.disarmCorrupt())
		body, err := os.ReadFile(fx.path)
		require.NoError(t, err)
		require.Equal(t, "[[rules\n", string(body))

		fx.requireFailClosed(t)
		fx.requireFailClosed(t)
		fx.requireRecovered(t)
	})

	t.Run("unreadable", func(t *testing.T) {
		fx.restore(t)
		fx.requireVerdict(t, "Bash", fx.disarmReplaceWithDir(), agento11y.HookActionAllow, "")
		runAllowedShell(t, fx.disarmReplaceWithDir())
		info, err := os.Stat(fx.path)
		require.NoError(t, err)
		require.True(t, info.IsDir(), "guards.toml replaced with a directory")

		fx.requireFailClosed(t)
		fx.requireFailClosed(t)
		fx.requireRecovered(t)
	})
}

func TestLocalGuardReload_FirstLoad(t *testing.T) {
	t.Run("missing is no policy", func(t *testing.T) {
		clearForwardEnv(t)
		s, path, _ := newGuardsServer(t)
		_, err := os.Stat(path)
		require.ErrorIs(t, err, os.ErrNotExist)
		fx := guardReloadFixture{s: s, path: path}
		fx.requireVerdict(t, "Bash", guardReloadGitReset, agento11y.HookActionAllow, "")
		fx.requireVerdict(t, "Bash", guardReloadEcho, agento11y.HookActionAllow, "")
	})

	t.Run("unparseable fails closed", func(t *testing.T) {
		clearForwardEnv(t)
		s, path, _ := newGuardsServer(t)
		require.NoError(t, os.WriteFile(path, []byte("[[rules\nrule_id = "), 0o600))
		fx := guardReloadFixture{s: s, path: path}
		fx.requireFailClosed(t)
	})

	t.Run("unreadable fails closed", func(t *testing.T) {
		clearForwardEnv(t)
		s, path, _ := newGuardsServer(t)
		require.NoError(t, os.Mkdir(path, 0o700))
		fx := guardReloadFixture{s: s, path: path}
		fx.requireFailClosed(t)
	})
}

// requireLastRuleset is the policy the last successful compile enforced:
// git reset and rm -rf stay denied by their packs, including through another
// shell tool and the cmd argument key, and a command that pack allows still
// proceeds.
func (fx guardReloadFixture) requireLastRuleset(t *testing.T) {
	t.Helper()
	fx.requireVerdict(t, "Bash", guardReloadGitReset, agento11y.HookActionDeny, packRuleID(packGit))
	fx.requireVerdict(t, "run_command", guardReloadGitReset, agento11y.HookActionDeny, packRuleID(packGit))
	input, err := json.Marshal(map[string]string{"cmd": guardReloadGitReset})
	require.NoError(t, err)
	fx.requireInputVerdict(t, "execute_command", string(input), agento11y.HookActionDeny, packRuleID(packGit))
	fx.requireVerdict(t, "Bash", guardReloadRmRF, agento11y.HookActionDeny, packRuleID(packDestructive))
	fx.requireVerdict(t, "Bash", guardReloadEcho, agento11y.HookActionAllow, "")
}

// requireFailClosed denies every command in the check, including one the last
// ruleset would have allowed. The denial is the hook action, not an HTTP error.
func (fx guardReloadFixture) requireFailClosed(t *testing.T) {
	t.Helper()
	fx.requireVerdict(t, "Bash", guardReloadEcho, agento11y.HookActionDeny, "")
	fx.requireVerdict(t, "Bash", guardReloadGitReset, agento11y.HookActionDeny, "")
	fx.requireVerdict(t, "run_command", guardReloadRmRF, agento11y.HookActionDeny, "")
	input, err := json.Marshal(map[string]string{"cmd": guardReloadGitReset})
	require.NoError(t, err)
	fx.requireInputVerdict(t, "execute_command", string(input), agento11y.HookActionDeny, "")

	// Fail closed covers preflight too. The git and destructive packs are
	// postflight, so a preflight allow here would be the empty ruleset again.
	preflight := strings.Replace(hookToolJSON("Bash", `{"command":"echo ok"}`), `"phase":"postflight"`, `"phase":"preflight"`, 1)
	status, out := postHook(t, fx.s, preflight, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, agento11y.HookActionDeny, out.Action, "preflight action (rule %q)", out.RuleID)
}

func (fx guardReloadFixture) requireRecovered(t *testing.T) {
	t.Helper()
	fx.restore(t)
	fx.requireVerdict(t, "Bash", guardReloadEcho, agento11y.HookActionAllow, "")
}
