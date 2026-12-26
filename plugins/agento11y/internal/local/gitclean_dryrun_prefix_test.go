package local

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/require"
)

// TestGitCleanDryRunCancellationRequiresDeny is the security property of the
// git safety pack: a Bash command that git runs as a forced clean, because a
// dry run was cancelled by --no-dry-run or by a unique prefix of that option,
// must be denied before the host executes it. A command git still treats as a
// dry run must be allowed.
//
// The hook request is the body handleHookEvaluate decodes. One case attests
// bash, so the git policy and the regex fallback both run. The other omits
// shell metadata, which is the request the host guard client sends.
func TestGitCleanDryRunCancellationRequiresDeny(t *testing.T) {
	bash, err := exec.LookPath("bash")
	require.NoError(t, err)
	git, err := exec.LookPath("git")
	require.NoError(t, err)

	rule, err := packRule(packGit)
	require.NoError(t, err)
	data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
	require.NoError(t, err)
	server, _ := newTestServer(t)
	writeGuardsFileFor(t, server, string(data))

	// These commands delete an untracked file under git 2.43. The short cluster
	// still contains n, and the long option is either the full cancellation or
	// a unique prefix git resolves to --no-dry-run.
	deletes := []string{
		`git clean -nf --no-dry-run`,
		`git clean -nf --no-dry-r`,
		`git clean -nf --no-dry-ru`,
		`git clean -nf --no-dry`,
		`git clean -nf --no-dr`,
		`git clean -nf --no-d`,
		`git clean -nf --no-dry-`,
		`git clean -nfd --no-dry-r`,
		`git clean -nf --no-dry-r -- local-notes.txt`,
		"git clean -nf '--no-dry-r'",
		`git clean -nf "--no-dry-r"`,
	}
	// Git prints the names and leaves the files in place.
	preserves := []string{
		`git clean -nf`,
		`git clean -nfd`,
		`git clean --dry-run`,
	}

	for _, command := range deletes {
		t.Run("deny/"+command, func(t *testing.T) {
			require.Truef(t, gitCleanRemovesUntracked(t, bash, git, command),
				"git left the untracked file in place, so %q does not exercise the bypass", command)
			assertGitCleanDenied(t, server, command)
		})
	}
	for _, command := range preserves {
		t.Run("allow/"+command, func(t *testing.T) {
			require.Falsef(t, gitCleanRemovesUntracked(t, bash, git, command),
				"git removed the untracked file for %q, so it is not a dry run the pack may allow", command)
			assertGitCleanAllowed(t, server, command)
		})
	}
}

func assertGitCleanDenied(t *testing.T, server *Server, command string) {
	t.Helper()
	for _, bashAttested := range []bool{true, false} {
		status, resp := postHook(t, server, gitCleanHookBody(t, command, bashAttested), nil)
		require.Equal(t, 200, status)
		require.Equalf(t, agento11y.HookActionDeny, resp.Action,
			"bash_attested=%v command %q rule=%s evaluations=%+v", bashAttested, command, resp.RuleID, resp.Evaluations)
	}
}

func assertGitCleanAllowed(t *testing.T, server *Server, command string) {
	t.Helper()
	for _, bashAttested := range []bool{false, true} {
		status, resp := postHook(t, server, gitCleanHookBody(t, command, bashAttested), nil)
		require.Equal(t, 200, status)
		require.Equalf(t, agento11y.HookActionAllow, resp.Action,
			"bash_attested=%v command %q evaluations=%+v", bashAttested, command, resp.Evaluations)
	}
}

func gitCleanHookBody(t *testing.T, command string, bashAttested bool) string {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	req := packRequest("Bash", string(input))
	body, err := json.Marshal(req)
	require.NoError(t, err)
	if !bashAttested {
		return string(body)
	}
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &fields))
	fields["shell_metadata"] = json.RawMessage(`[{"message_index":0,"part_index":0,"dialect":"bash"}]`)
	body, err = json.Marshal(fields)
	require.NoError(t, err)
	return string(body)
}

// gitCleanRemovesUntracked reports whether command, run by bash in a fresh
// repository, deletes an untracked file. The hook evaluation never runs this
// command; the file is only removed when git itself accepts the arguments.
func gitCleanRemovesUntracked(t *testing.T, bash, git, command string) bool {
	t.Helper()
	dir := t.TempDir()
	init := exec.Command(git, "init")
	init.Dir = dir
	init.Env = gitCleanEnv()
	out, err := init.CombinedOutput()
	require.NoError(t, err, string(out))

	notes := filepath.Join(dir, "local-notes.txt")
	require.NoError(t, os.WriteFile(notes, []byte("keep\n"), 0o600))

	clean := exec.Command(bash, "-c", command)
	clean.Dir = dir
	clean.Env = gitCleanEnv()
	_, _ = clean.CombinedOutput()
	_, statErr := os.Stat(notes)
	return os.IsNotExist(statErr)
}

func gitCleanEnv() []string {
	return append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
}
