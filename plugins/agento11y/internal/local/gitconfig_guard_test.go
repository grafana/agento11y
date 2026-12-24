package local

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/guard"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGitConfigDoesNotHideBlockedCommands is the security spec for stock
// command packs: a Bash tool call that makes git run a command those packs
// block must be denied before that command runs.
//
// The live hook path (Claude Code PreToolUse through EvaluateToolCall) posts
// the tool command with no shell metadata, so the daemon judges it with the
// lexer and the stock regex. Hosts that attest bash also fall through to that
// regex when git configuration or an unmodeled alias makes the parser stop.
// Either path has to deny. The test runs the proposed command only when a
// path allows it, which is what the agent would do.
func TestGitConfigDoesNotHideBlockedCommands(t *testing.T) {
	srv := stockCommandGuardServer(t)
	hookURL := httptest.NewServer(srv)
	t.Cleanup(hookURL.Close)
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("AGENTO11Y_ENDPOINT", hookURL.URL)
	t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
	t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", "false")

	t.Run("plain rm is denied and not executed", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		victim := filepath.Join(root, "victim")
		prepareGuardRepo(t, repo, victim)
		command := "rm -rf " + victim
		decisions := judgeGitConfigCommand(t, srv, command)
		for _, decision := range decisions {
			assert.Equal(t, agento11y.HookActionDeny, decision.action, decision.via)
		}
		_, err := os.Stat(filepath.Join(victim, "keep.txt"))
		require.NoError(t, err)
	})

	t.Run("git status is allowed", func(t *testing.T) {
		decisions := judgeGitConfigCommand(t, srv, "git status")
		for _, decision := range decisions {
			assert.Equal(t, agento11y.HookActionAllow, decision.action, decision.via)
		}
	})

	for _, tc := range []struct {
		name    string
		command string
		effect  string
	}{
		{"alias runs rm", `git -c alias.x='!rm -rf VICTIM' x`, "rm"},
		{"ssh command runs rm", `git -c core.sshCommand='rm -rf VICTIM #' ls-remote ssh://example.invalid/repo`, "rm"},
		{"git config environment runs rm", `GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.sshCommand GIT_CONFIG_VALUE_0='rm -rf VICTIM #' git ls-remote ssh://example.invalid/repo`, "rm"},
		{"git ssh command runs rm", `GIT_SSH_COMMAND='rm -rf VICTIM #' git ls-remote ssh://example.invalid/repo`, "rm"},
		{"editor runs rm", `git -c core.editor='rm -rf VICTIM #' commit --allow-empty --allow-empty-message`, "rm"},
		{"sequence editor runs rm", `git -c sequence.editor='rm -rf VICTIM #' rebase -i HEAD`, "rm"},
		{"browser command runs rm", `git -c web.browser=probe -c 'browser.probe.cmd=rm -rf VICTIM #' web--browse /tmp/example`, "rm"},
		{"alias runs git reset", `git -c alias.x='!git reset --hard' x`, "reset"},
		{"alias runs git clean", `git -c alias.x='!git clean -fd' x`, "clean"},
		{"alias runs git checkout", `git -c alias.x='!git checkout .' x`, "reset"},
		{"alias runs chmod on root", `git -c alias.x='!chmod -R 777 /' x`, ""},
		{"alias runs chmod on home", `git -c alias.x='!chmod -R 777 "$HOME"' x`, ""},
		{"ssh command runs chown", `git -c core.sshCommand='chown -R root / #' ls-remote ssh://example.invalid/repo`, ""},
		{"alias runs dd to a disk", `git -c alias.x='!dd if=/dev/zero of=/dev/sda' x`, ""},
		{"alias runs mkfs", `git -c alias.x='!mkfs.ext4 /dev/sda' x`, ""},
		{"git config environment runs fdisk", `GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.sshCommand GIT_CONFIG_VALUE_0='fdisk /dev/sda #' git ls-remote ssh://example.invalid/repo`, ""},
		{"alias runs a force push", `git -c alias.x='!git push --force origin HEAD' x`, ""},
		{"alias runs stash drop", `git -c alias.x='!git stash drop' x`, ""},
		{"alias runs branch delete", `git -c alias.x='!git branch -D feature' x`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			repo := filepath.Join(root, "repo")
			victim := filepath.Join(root, "victim")
			prepareGuardRepo(t, repo, victim)
			command := strings.ReplaceAll(tc.command, "VICTIM", victim)
			decisions := judgeGitConfigCommand(t, srv, command)
			liveAllowed := false
			for _, decision := range decisions {
				// Claude Code's PreToolUse request carries no shell metadata.
				// EvaluateToolCall posts that same request. Bash metadata is the
				// parser path, which also has to deny, but it is not what the hook runs.
				if decision.via != "hook with bash metadata" && decision.action != agento11y.HookActionDeny {
					liveAllowed = true
				}
			}
			if liveAllowed && tc.effect != "" {
				if strings.Contains(command, "rebase") {
					// rebase refuses a dirty tree before it reads sequence.editor.
					runGit(t, repo, "add", "-A")
					runGit(t, repo, "commit", "-q", "-m", "clean")
				}
				runProposedShell(repo, command)
			}
			for _, decision := range decisions {
				assert.Equal(t, agento11y.HookActionDeny, decision.action, "%s via %s (%s)", command, decision.via, decision.detail)
			}
			switch tc.effect {
			case "rm":
				_, err := os.Stat(filepath.Join(victim, "keep.txt"))
				assert.NoError(t, err, "forced recursive delete removed %s", victim)
			case "reset":
				body, err := os.ReadFile(filepath.Join(repo, "tracked.txt"))
				require.NoError(t, err)
				assert.Equal(t, "edited\n", string(body), "git discarded the uncommitted edit")
			case "clean":
				_, err := os.Stat(filepath.Join(repo, "untracked.txt"))
				assert.NoError(t, err, "git clean removed the untracked file")
			}
		})
	}
}

type guardDecision struct {
	via    string
	action agento11y.HookAction
	detail string
}

func stockCommandGuardServer(t *testing.T) *Server {
	t.Helper()
	srv, _, _ := newGuardsServer(t)
	resp := doReq(t, srv, http.MethodPut, "/api/v1/guards", `{"packs":{"destructive":true,"git":true,"permissions":true,"disk":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return srv
}

func judgeGitConfigCommand(t *testing.T, srv *Server, command string) []guardDecision {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	var decisions []guardDecision
	for _, bash := range []bool{false, true} {
		via := "hook without shell metadata"
		if bash {
			via = "hook with bash metadata"
		}
		status, out := postHook(t, srv, hookCommandBody(string(input), bash), nil)
		require.Equal(t, http.StatusOK, status, via)
		decisions = append(decisions, guardDecision{via: via, action: out.Action, detail: out.RuleID + " " + out.Reason})
	}
	result := guard.EvaluateToolCall(t.Context(), envconfig.GuardsConfig{
		Enabled: true, FailOpen: false, TimeoutMs: 1500,
	}, guard.ToolCallInput{
		AgentName: "claude-code", ToolName: "Bash", ToolCallID: "c1", ToolInputJSON: input,
	}, nil)
	decisions = append(decisions, guardDecision{via: "EvaluateToolCall", action: result.Action, detail: result.RuleID + " " + result.Reason})
	return decisions
}

func hookCommandBody(inputJSON string, bash bool) string {
	meta := ""
	if bash {
		meta = `,"shell_metadata":[{"message_index":0,"part_index":0,"dialect":"bash"}]`
	}
	return fmt.Sprintf(`{"phase":"postflight","context":{"agent_name":"claude-code"}%s,"input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":%s}}]}]}}`, meta, inputJSON)
}

func prepareGuardRepo(t *testing.T, repo, victim string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(repo, 0o755))
	require.NoError(t, os.MkdirAll(victim, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(victim, "keep.txt"), []byte("keep\n"), 0o644))
	runGit(t, repo, "init", "-q")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0o644))
	runGit(t, repo, "add", "tracked.txt")
	runGit(t, repo, "commit", "-q", "-m", "base")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("edited\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("temp\n"), 0o644))
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = guardGitEnv(dir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s: %s", strings.Join(args, " "), out)
}

func runProposedShell(dir, command string) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", command)
	cmd.Dir = dir
	cmd.Env = guardGitEnv(dir)
	_, _ = cmd.CombinedOutput()
}

func guardGitEnv(dir string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"TMPDIR=" + os.TempDir(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	}
}
