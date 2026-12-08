package agy

import (
	"context"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/execpath"
	"github.com/stretchr/testify/require"
)

// antigravityHome gives the test a home directory where the Antigravity CLI
// has run, and hides any agy on the test machine's PATH.
func antigravityHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o700))
	old := lookPath
	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	t.Cleanup(func() { lookPath = old })
	return home
}

func globalPath(home string) string { return filepath.Join(home, ".gemini", "config", "hooks.json") }

func TestGlobalHooks(t *testing.T) {
	home := antigravityHome(t)
	t.Chdir(t.TempDir())
	path := globalPath(home)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(`{"audit":{"Stop":[{"type":"command","command":"audit"}]}}`), 0o600))
	changed, err := Install()
	require.NoError(t, err)
	require.True(t, changed)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(raw), "antigravity hook PreToolUse", "the global group carries the guards")
	require.Contains(t, string(raw), "antigravity hook PreInvocation")
	require.Contains(t, string(raw), "audit")
	changed, err = Install()
	require.NoError(t, err)
	require.False(t, changed)
	installed, _, err := Status(t.Context())
	require.NoError(t, err)
	require.True(t, installed)
	_, err = os.Stat(".agents")
	require.ErrorIs(t, err, os.ErrNotExist, "install must not create workspace hooks")
	require.NoError(t, Uninstall())
	raw, err = os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, `{"audit":{"Stop":[{"type":"command","command":"audit"}]}}`, string(raw))
}

func TestAgySetupOnlyManagesGlobalHooks(t *testing.T) {
	home := antigravityHome(t)
	t.Chdir(t.TempDir())
	useExecutable(t, "/opt/homebrew/bin/agento11y")
	workspace := filepath.Join(".agents", "hooks.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(workspace), 0o700))
	original := []byte(`{
		"audit": {"Stop": [{"type": "command", "command": "audit"}]},
		"agento11y": {
			"Stop": [{"type": "command", "command": "agento11y agy hook", "timeout": 30}],
			"PostToolUse": [{"matcher": ".*", "hooks": [{"type": "command", "command": "agento11y agy hook", "timeout": 30}]}],
			"PreInvocation": [{"type": "command", "command": "agento11y agy hook PreInvocation", "timeout": 30}],
			"PreToolUse": [{"matcher": ".*", "hooks": [{"type": "command", "command": "agento11y agy hook PreToolUse", "timeout": 30}]}]
		}
	}`)
	require.NoError(t, os.WriteFile(workspace, original, 0o600))

	changed, err := Install()
	require.NoError(t, err)
	require.True(t, changed)
	raw, err := os.ReadFile(workspace)
	require.NoError(t, err)
	require.Equal(t, original, raw)

	require.NoError(t, Uninstall())
	raw, err = os.ReadFile(workspace)
	require.NoError(t, err)
	require.Equal(t, original, raw)
	raw, err = os.ReadFile(globalPath(home))
	require.NoError(t, err)
	require.JSONEq(t, "{}", string(raw))
}

func TestInstallReportsAMissingHost(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	old := lookPath
	t.Cleanup(func() { lookPath = old })
	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	_, err := Install()
	require.ErrorIs(t, err, ErrHostNotFound)
	_, err = os.Stat(globalPath(home))
	require.ErrorIs(t, err, os.ErrNotExist, "a missing host must not get a config file")

	// The desktop app alone is enough.
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".gemini", "antigravity"), 0o700))
	_, err = Install()
	require.NoError(t, err)
	require.NoError(t, Uninstall())

	// So is the CLI on PATH before its first run.
	require.NoError(t, os.RemoveAll(filepath.Join(home, ".gemini")))
	lookPath = func(string) (string, error) { return "/bin/agy", nil }
	_, err = Install()
	require.NoError(t, err)
}

// A broken global hook file must not stop the CLI from starting, as the
// shared launcher continues when a plugin install fails.
func TestLaunchContinuesWhenInstallFails(t *testing.T) {
	home := antigravityHome(t)
	t.Chdir(t.TempDir())
	path := globalPath(home)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(`{"agento11y":{"Stop":[{"type":"command","command":"custom"}]}}`), 0o600))
	oldExec := execFn
	t.Cleanup(func() { execFn = oldExec })
	lookPath = func(string) (string, error) { return "/bin/agy", nil }
	launched := false
	execFn = func(string, []string, []string) error { launched = true; return nil }
	var stderr strings.Builder
	require.NoError(t, Launch(context.Background(), nil, nil, nil, io.Discard, &stderr, log.New(io.Discard, "", 0), "dev"))
	require.True(t, launched)
	require.Contains(t, stderr.String(), "continuing without agento11y capture")
}

func TestResumeCaptureModesAndUsage(t *testing.T) {
	rows := `{"type":"USER_INPUT","step_index":0}
{"type":"PLANNER_RESPONSE","model":"old","created_at":"2026-01-01T00:00:00Z"}
{"type":"USER_INPUT","step_index":8}
{"type":"PLANNER_RESPONSE","step_index":9,"model":"gemini-test","created_at":"2026-01-01T01:00:00Z","content":"answer","input_tokens":5,"cache_read_tokens":8,"output_tokens":3,"tool_calls":[{"name":"read_file","args":{"authorization":"secret-argument"}}]}
{"type":"GENERIC","step_index":10,"content":"file contents"}`
	records := map[int]execution{10: {ID: "native-call", Name: "read_file", Arguments: digest([]byte(`{"authorization":"secret-argument"}`))}}
	all, err := transcriptCalls(strings.NewReader(rows), records)
	require.NoError(t, err)
	// Without a checkpoint, a resumed session exports only the latest turn.
	calls := all[pendingFrom(all, -1):]
	require.Len(t, calls, 1)
	for _, mode := range []agento11y.ContentCaptureMode{agento11y.ContentCaptureModeMetadataOnly, agento11y.ContentCaptureModeNoToolContent, agento11y.ContentCaptureModeFullWithMetadataSpans} {
		start, gen := mapStep(hookEvent{Conversation: "session", Prompt: "prompt"}, calls[0].step, true, time.Now(), "NO_TOOL_CALL", mode, true)
		require.Equal(t, mode, start.ContentCapture)
		require.EqualValues(t, 13, gen.Usage.InputTokens)
		require.EqualValues(t, 8, gen.Usage.CacheReadInputTokens)
		require.Equal(t, agento11y.TokenInputSemanticsInclusive, gen.Usage.InputSemantics)
		require.Len(t, gen.Output, 1)
		parts := gen.Output[0].Parts
		call := parts[len(parts)-1].ToolCall
		require.NotNil(t, call)
		require.Equal(t, "read_file", call.Name)
		require.Equal(t, "native-call", call.ID)
		results := toolResults(calls[0].Calls, mode)
		if mode == agento11y.ContentCaptureModeMetadataOnly {
			require.Empty(t, results)
		} else {
			require.Len(t, results, 1)
			result := results[0].Parts[0].ToolResult
			require.Equal(t, call.ID, result.ToolCallID)
			if mode == agento11y.ContentCaptureModeFullWithMetadataSpans {
				require.Equal(t, "file contents", result.Content)
			} else {
				require.Empty(t, result.Content)
			}
		}
		if mode == agento11y.ContentCaptureModeFullWithMetadataSpans {
			require.NotEmpty(t, call.InputJSON)
			require.NotContains(t, string(call.InputJSON), "secret-argument")
		} else {
			require.Empty(t, call.InputJSON)
		}
		if mode == agento11y.ContentCaptureModeMetadataOnly {
			require.Empty(t, gen.Input)
			require.Len(t, parts, 1)
		} else {
			require.Len(t, gen.Input, 1)
			require.Equal(t, "answer", parts[0].Text)
		}
	}
}

func TestCustomHookIsPreserved(t *testing.T) {
	home := antigravityHome(t)
	t.Chdir(t.TempDir())
	_, err := Install()
	require.NoError(t, err)
	path := globalPath(home)
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	cfg := strings.Replace(string(original), `"command":"`, `"command":"echo custom && `, 1)
	require.NoError(t, os.WriteFile(path, []byte(cfg), 0o600))
	_, err = Install()
	require.Error(t, err)
	require.Error(t, Uninstall())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, cfg, string(raw))
}

func useExecutable(t *testing.T, path string) {
	t.Helper()
	old := execpath.Executable
	execpath.Executable = func() (string, error) { return path, nil }
	t.Cleanup(func() { execpath.Executable = old })
}

// Moving the binary, or switching from sigil to agento11y, must not strand the
// hook group: install points it at the current binary and uninstall removes it.
func TestInstallFollowsAMovedBinary(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"renamed", "/opt/homebrew/bin/sigil", "/opt/homebrew/bin/agento11y"},
		{"moved", "/usr/local/bin/agento11y", "/home/me/bin/agento11y"},
		{"quoted path", "/Users/me/My Tools/agento11y", "/opt/homebrew/bin/agento11y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := antigravityHome(t)
			t.Chdir(t.TempDir())
			useExecutable(t, tc.from)
			from, err := execpath.HookCommand(HookAgent + " hook")
			require.NoError(t, err)
			_, err = Install()
			require.NoError(t, err)
			useExecutable(t, tc.to)
			to, err := execpath.HookCommand(HookAgent + " hook")
			require.NoError(t, err)
			changed, err := Install()
			require.NoError(t, err)
			// Windows hooks name the binary without its directory, so there
			// only a rename changes the group.
			require.Equal(t, from != to, changed)
			installed, _, err := Status(t.Context())
			require.NoError(t, err)
			require.True(t, installed)
			useExecutable(t, tc.from)
			require.NoError(t, Uninstall())
			raw, err := os.ReadFile(globalPath(home))
			require.NoError(t, err)
			require.JSONEq(t, "{}", string(raw))
		})
	}
}

func TestUninstallLeavesACleanHomeAndWorkspaceAlone(t *testing.T) {
	home := antigravityHome(t)
	t.Chdir(t.TempDir())
	require.NoError(t, Uninstall())
	_, err := os.Stat(".agents")
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(globalPath(home))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestNoTokensReportNoUsage(t *testing.T) {
	require.Equal(t, agento11y.TokenUsage{}, step{}.Usage())
	require.Equal(t, agento11y.TokenInputSemanticsInclusive, step{Output: 1}.Usage().InputSemantics)
}
