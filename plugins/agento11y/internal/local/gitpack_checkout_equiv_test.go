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

// TestGitPackDeniesEquivalentCheckoutPaths is the git safety pack's whole-tree
// checkout rule. A checkout pathspec that git uses to overwrite the same tracked
// files as "." or ":/" must be denied before the command runs. The denial has
// to hold both for a Bash tool call with no shell metadata, which is how the
// coding-agent hooks submit the command, and for a call the host attests as
// bash, which the local daemon judges with the shell policy.
func TestGitPackDeniesEquivalentCheckoutPaths(t *testing.T) {
	rule, err := packRule(packGit)
	require.NoError(t, err)
	data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
	require.NoError(t, err)
	server := newTestServerWithGuards(t, string(data))

	const (
		rootFile = "root.txt"
		subFile  = "sub/file.txt"
		deepFile = "sub/nested/deep.txt"
	)
	all := []string{rootFile, subFile, deepFile}
	underSub := []string{subFile, deepFile}

	// discarded lists tracked files whose uncommitted edits git removes when
	// the command runs. Every other tracked file in the fixture must stay dirty.
	for _, tc := range []struct {
		name      string
		command   string
		dir       string
		discarded []string
		deny      bool
	}{
		{name: "current directory", command: "git checkout .", discarded: all, deny: true},
		{name: "dot slash dot", command: "git checkout ./.", discarded: all, deny: true},
		{name: "quoted dot slash dot", command: `git checkout "./."`, discarded: all, deny: true},
		{name: "repeated dot segments", command: "git checkout ././.", dir: "sub", discarded: underSub, deny: true},
		{name: "parent dot segment", command: "git checkout 'sub/../.'", discarded: all, deny: true},
		{name: "revision and dot slash dot", command: "git checkout HEAD ./.", discarded: all, deny: true},
		{name: "top magic star", command: "git -C sub checkout ':(top)*'", discarded: all, deny: true},
		{name: "top magic", command: "git checkout ':(top)'", dir: "sub", discarded: all, deny: true},
		{name: "top magic with another signature", command: "git checkout ':(icase,top)*'", discarded: all, deny: true},
		{name: "top magic globstar", command: "git checkout ':(glob,top)**'", dir: "sub", discarded: all, deny: true},
		{name: "one tracked file", command: "git checkout root.txt", discarded: []string{rootFile}, deny: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := checkoutEquivRepo(t)
			cmd := exec.Command("bash", "-c", tc.command)
			cmd.Dir = filepath.Join(repo, tc.dir)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "git did not accept %q: %s", tc.command, out)

			discarded := map[string]bool{}
			for _, path := range tc.discarded {
				discarded[path] = true
				got, err := os.ReadFile(filepath.Join(repo, path))
				require.NoError(t, err)
				assert.Equal(t, "committed\n", string(got), "%q discards uncommitted %s", tc.command, path)
			}
			for _, path := range all {
				if discarded[path] {
					continue
				}
				got, err := os.ReadFile(filepath.Join(repo, path))
				require.NoError(t, err)
				assert.Equal(t, "dirty\n", string(got), "%q leaves %s dirty", tc.command, path)
			}

			for _, bash := range []bool{false, true} {
				action := checkoutEquivVerdict(t, server, tc.command, bash)
				if tc.deny {
					assert.Equal(t, agento11y.HookActionDeny, action, "git safety pack allowed %q (bash metadata %v) after git discarded the uncommitted tracked files", tc.command, bash)
					continue
				}
				assert.Equal(t, agento11y.HookActionAllow, action, "git safety pack denied an individual path checkout %q (bash metadata %v)", tc.command, bash)
			}
		})
	}
}

// checkoutEquivRepo is a repository with the same uncommitted edit in every
// tracked file. The caller runs one checkout against it.
func checkoutEquivRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}
	git("init")
	git("config", "user.email", "checkout-equiv@example.com")
	git("config", "user.name", "checkout equiv")
	for _, path := range []string{"root.txt", "sub/file.txt", "sub/nested/deep.txt"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(path)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte("committed\n"), 0o644))
	}
	git("add", "-A")
	git("-c", "commit.gpgsign=false", "commit", "-m", "init")
	for _, path := range []string{"root.txt", "sub/file.txt", "sub/nested/deep.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte("dirty\n"), 0o644))
	}
	return dir
}

// checkoutEquivVerdict posts one Bash command through the local hook endpoint
// the daemon serves. bash reports whether the host attested that dialect.
func checkoutEquivVerdict(t *testing.T, server *Server, command string, bash bool) agento11y.HookAction {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	body, err := json.Marshal(packRequest("Bash", string(input)))
	require.NoError(t, err)
	if bash {
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &fields))
		fields["shell_metadata"] = json.RawMessage(`[{"message_index":0,"part_index":0,"dialect":"bash"}]`)
		body, err = json.Marshal(fields)
		require.NoError(t, err)
	}
	status, resp := postHook(t, server, string(body), nil)
	require.Equal(t, 200, status)
	return resp.Action
}
