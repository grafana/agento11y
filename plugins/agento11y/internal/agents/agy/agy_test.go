package agy

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/execpath"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir(".agents", 0700))
	require.NoError(t, os.WriteFile(hooksPath(), []byte(`{"audit":{"Stop":[{"type":"command","command":"audit"}]}}`), 0600))
	changed, err := Install()
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = Install()
	require.NoError(t, err)
	require.False(t, changed)
	installed, _, err := Status(t.Context())
	require.NoError(t, err)
	require.True(t, installed)
	require.NoError(t, Uninstall())
	raw, err := os.ReadFile(hooksPath())
	require.NoError(t, err)
	require.JSONEq(t, `{"audit":{"Stop":[{"type":"command","command":"audit"}]}}`, string(raw))
}

func TestInstallDesktopPreservesOtherGlobalHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".gemini", "antigravity"), 0o700))
	global := filepath.Join(home, ".gemini", "config", "hooks.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(global), 0o700))
	require.NoError(t, os.WriteFile(global, []byte(`{"other":{"Stop":[{"type":"command","command":"audit"}]}}`), 0o600))
	changed, err := InstallDesktop()
	require.NoError(t, err)
	require.True(t, changed)
	raw, err := os.ReadFile(global)
	require.NoError(t, err)
	require.Contains(t, string(raw), "agento11y-desktop")
	require.Contains(t, string(raw), "agy-desktop hook")
	require.NotContains(t, string(raw), "PreToolUse")
	require.Contains(t, string(raw), "PostToolUse")
	require.Contains(t, string(raw), "audit")
	installed, _, err := DesktopStatus(context.Background())
	require.NoError(t, err)
	require.True(t, installed)
	changed, err = InstallDesktop()
	require.NoError(t, err)
	require.False(t, changed)
	_, err = os.Stat(hooksPath())
	require.ErrorIs(t, err, os.ErrNotExist, "desktop install must not touch the workspace")
	require.NoError(t, UninstallDesktop())
	raw, err = os.ReadFile(global)
	require.NoError(t, err)
	require.JSONEq(t, `{"other":{"Stop":[{"type":"command","command":"audit"}]}}`, string(raw))
}

// The desktop and workspace hooks are managed apart, as the ChatGPT desktop
// app is managed apart from the Codex CLI.
func TestWorkspaceAndDesktopInstallsAreIndependent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	global := filepath.Join(home, ".gemini", "config", "hooks.json")

	_, err := InstallDesktop()
	require.ErrorIs(t, err, ErrDesktopNotFound)
	_, err = os.Stat(global)
	require.ErrorIs(t, err, os.ErrNotExist, "a missing app must not get a config file")

	require.NoError(t, os.MkdirAll(filepath.Join(home, ".gemini", "antigravity"), 0o700))
	_, err = InstallDesktop()
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(".agents", 0o700))
	_, err = Install()
	require.NoError(t, err)
	before, err := os.ReadFile(global)
	require.NoError(t, err)
	require.NoError(t, Uninstall())
	after, err := os.ReadFile(global)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after), "workspace uninstall must keep desktop capture")
}

// A broken personal or workspace hook file must not stop the CLI from
// starting, as the shared launcher continues when a plugin install fails.
func TestLaunchContinuesWhenInstallFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir(".agents", 0o700))
	require.NoError(t, os.WriteFile(hooksPath(), []byte(`{"agento11y":{"Stop":[{"type":"command","command":"custom"}]}}`), 0o600))
	oldLook, oldExec := lookPath, execFn
	t.Cleanup(func() { lookPath, execFn = oldLook, oldExec })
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
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir(".agents", 0700))
	_, err := Install()
	require.NoError(t, err)
	original, err := os.ReadFile(hooksPath())
	require.NoError(t, err)
	cfg := strings.Replace(string(original), `"command":"`, `"command":"echo custom && `, 1)
	require.NoError(t, os.WriteFile(hooksPath(), []byte(cfg), 0600))
	_, err = Install()
	require.Error(t, err)
	require.Error(t, Uninstall())
	raw, err := os.ReadFile(hooksPath())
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
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, tc := range []struct{ name, from, to string }{
		{"renamed", "/opt/homebrew/bin/sigil", "/opt/homebrew/bin/agento11y"},
		{"moved", "/usr/local/bin/agento11y", "/home/me/bin/agento11y"},
		{"quoted path", "/Users/me/My Tools/agento11y", "/opt/homebrew/bin/agento11y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			useExecutable(t, tc.from)
			from, err := execpath.HookCommand("agy hook")
			require.NoError(t, err)
			_, err = Install()
			require.NoError(t, err)
			useExecutable(t, tc.to)
			to, err := execpath.HookCommand("agy hook")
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
			raw, err := os.ReadFile(hooksPath())
			require.NoError(t, err)
			require.JSONEq(t, "{}", string(raw))
		})
	}
}

func TestUninstallLeavesACleanWorkspaceAlone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	require.NoError(t, Uninstall())
	_, err := os.Stat(".agents")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestNoTokensReportNoUsage(t *testing.T) {
	require.Equal(t, agento11y.TokenUsage{}, step{}.Usage())
	require.Equal(t, agento11y.TokenInputSemanticsInclusive, step{Output: 1}.Usage().InputSemantics)
}
