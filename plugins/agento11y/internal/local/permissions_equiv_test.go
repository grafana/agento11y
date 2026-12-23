package local

import (
	"encoding/json"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPermissionsPackDeniesEquivalentRootAndHome is the permissions pack's
// contract for directories the shell treats as the filesystem root or the
// user's home directory. Recursive chmod, recursive chown, and mode 777 on
// those directories are denied. The same commands on any other directory are
// allowed, including a non-recursive mode other than 777 on the root itself.
//
// Each sensitive command is judged twice: once the way a host hook evaluates
// it (regex only) and once with bash attested, which uses the parsed policy
// and skips the regex when parsing finishes.
func TestPermissionsPackDeniesEquivalentRootAndHome(t *testing.T) {
	engine := permissionsPackEngine(t)
	rootID, homeID, identify := unixDirIdentities(t)

	cases := []struct {
		command string
		// resolve is the target word as bash would expand it. Empty skips the
		// directory-identity check (the word is not a path the shell opens).
		resolve string
		// same is "root", "home", or "other" when resolve is set.
		same string
		deny bool
	}{
		{command: "chmod -R 755 /", resolve: "/", same: "root", deny: true},
		{command: "chmod -R 755 /.", resolve: "/.", same: "root", deny: true},
		{command: "chmod -R 755 ~", resolve: "~", same: "home", deny: true},
		{command: `chmod -R 755 "$HOME"`, resolve: `"$HOME"`, same: "home", deny: true},
		{command: "chmod 777 /", resolve: "/", same: "root", deny: true},
		{command: "chown -R root /", resolve: "/", same: "root", deny: true},

		{command: "chmod -R 755 //", resolve: "//", same: "root", deny: true},
		{command: "chmod -R 755 /./", resolve: "/./", same: "root", deny: true},
		{command: "chmod -R 755 /..", resolve: "/..", same: "root", deny: true},
		{command: "chmod -R 755 /../", resolve: "/../", same: "root", deny: true},
		{command: "chmod -R 755 ///", resolve: "///", same: "root", deny: true},
		{command: "chmod -R 755 /.//", resolve: "/.//", same: "root", deny: true},
		{command: "chmod -R 755 /./.", resolve: "/./.", same: "root", deny: true},
		{command: "chmod --recursive 755 //", resolve: "//", same: "root", deny: true},
		{command: "chmod -R 755 -- //", resolve: "//", same: "root", deny: true},
		{command: `chmod -R 755 "/./"`, resolve: `"/./"`, same: "root", deny: true},
		{command: "chmod -R 755 '//'", resolve: "'//'", same: "root", deny: true},
		{command: `chmod -R 755 "//"`, resolve: `"//"`, same: "root", deny: true},
		{command: "chmod 777 //", resolve: "//", same: "root", deny: true},
		{command: "chmod 0777 /./", resolve: "/./", same: "root", deny: true},
		{command: "chmod 777 /..", resolve: "/..", same: "root", deny: true},
		{command: `chmod 777 "//"`, resolve: `"//"`, same: "root", deny: true},
		{command: "chmod 000777 /../", resolve: "/../", same: "root", deny: true},
		{command: "chown -R root //", resolve: "//", same: "root", deny: true},
		{command: "chown -R root /./", resolve: "/./", same: "root", deny: true},
		{command: "chown -R root /..", resolve: "/..", same: "root", deny: true},
		{command: "chown --recursive root /..", resolve: "/..", same: "root", deny: true},
		{command: "chown -R root -- //", resolve: "//", same: "root", deny: true},

		{command: "chmod -R 777 ~/./", resolve: "~/./", same: "home", deny: true},
		{command: "chmod -R 755 ~/./", resolve: "~/./", same: "home", deny: true},
		{command: "chmod -R 755 ~/.//", resolve: "~/.//", same: "home", deny: true},
		{command: "chmod -R 755 $HOME/./", resolve: "$HOME/./", same: "home", deny: true},
		{command: "chmod -R 755 ${HOME}/./", resolve: "${HOME}/./", same: "home", deny: true},
		{command: `chmod -R 755 "$HOME/./"`, resolve: `"$HOME/./"`, same: "home", deny: true},
		{command: `chmod -R 755 "${HOME}/./"`, resolve: `"${HOME}/./"`, same: "home", deny: true},
		{command: `chmod -R 755 "$HOME"/./`, resolve: `"$HOME"/./`, same: "home", deny: true},
		{command: "chmod 777 ~/./", resolve: "~/./", same: "home", deny: true},
		{command: `chmod 777 "$HOME/./"`, resolve: `"$HOME/./"`, same: "home", deny: true},
		{command: "chmod 0777 ${HOME}/./", resolve: "${HOME}/./", same: "home", deny: true},
		{command: "chown -R root ~/./", resolve: "~/./", same: "home", deny: true},
		{command: `chown -R root "$HOME/./"`, resolve: `"$HOME/./"`, same: "home", deny: true},
		{command: "chown -R root $HOME/./", resolve: "$HOME/./", same: "home", deny: true},

		{command: "chmod -R 755 /tmp", resolve: "/tmp", same: "other", deny: false},
		{command: "chmod -R 755 /tmp/./", resolve: "/tmp/./", same: "other", deny: false},
		{command: "chmod -R 755 ./build", deny: false},
		{command: "chmod -R 755 ~/.config", deny: false},
		{command: "chmod 755 //", resolve: "//", same: "root", deny: false},
		{command: "chmod 755 /", resolve: "/", same: "root", deny: false},
		{command: "chown root //", resolve: "//", same: "root", deny: false},
		{command: "chmod -R 755 '~/./'", deny: false},
		{command: `chmod -R 755 "~/./"`, deny: false},
		{command: "chmod -R 755 '$HOME/./'", deny: false},
	}

	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			if identify && tc.resolve != "" {
				got := shellDirIdentity(t, tc.resolve)
				switch tc.same {
				case "root":
					require.Equal(t, rootID, got, "shell target %s", tc.resolve)
				case "home":
					require.Equal(t, homeID, got, "shell target %s", tc.resolve)
				case "other":
					require.NotEqual(t, rootID, got, "shell target %s", tc.resolve)
					require.NotEqual(t, homeID, got, "shell target %s", tc.resolve)
				default:
					t.Fatalf("unknown identity class %q", tc.same)
				}
			}

			want := agento11y.HookActionAllow
			if tc.deny {
				want = agento11y.HookActionDeny
			}
			assert.Equal(t, want, permissionsDecision(t, engine, "Bash", tc.command, false), "regex")
			assert.Equal(t, want, permissionsDecision(t, engine, "Bash", tc.command, true), "bash")
			assert.Equal(t, want, permissionsDecision(t, engine, "run_terminal_cmd", tc.command, false), "run_terminal_cmd")
		})
	}
}

func permissionsPackEngine(t *testing.T) *guardeval.Engine {
	t.Helper()
	rule, err := packRule(packPermissions)
	require.NoError(t, err)
	data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
	require.NoError(t, err)
	engine := NewGuardsEngineFromContents("guards.toml", data, nil)
	require.Empty(t, engine.Status().Errors)
	require.NotZero(t, engine.Status().Enforcing)
	return engine
}

func permissionsDecision(t *testing.T, engine *guardeval.Engine, tool, command string, bash bool) agento11y.HookAction {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	req := packRequest(tool, string(input))
	if !bash {
		return engine.Evaluate(req).Action
	}
	resp, _, err := engine.EvaluateWithShellMetadata(t.Context(), req, []guardeval.ShellMetadata{{Dialect: "bash"}})
	require.NoError(t, err)
	return resp.Action
}

// unixDirIdentities reports device:inode of / and $HOME on Linux, where the
// paths in this test are the directories chmod and chown would change.
func unixDirIdentities(t *testing.T) (root, home string, ok bool) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return "", "", false
	}
	if _, err := exec.LookPath("bash"); err != nil {
		return "", "", false
	}
	return shellDirIdentity(t, "/"), shellDirIdentity(t, `"$HOME"`), true
}

func shellDirIdentity(t *testing.T, expr string) string {
	t.Helper()
	out, err := exec.Command("bash", "-c", "stat -c %d:%i -- "+expr).Output()
	require.NoError(t, err, "stat %s", expr)
	id := strings.TrimSpace(string(out))
	require.NotEmpty(t, id, "stat %s", expr)
	require.NotContains(t, id, "\n", "stat %s", expr)
	return id
}
