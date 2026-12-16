package claudecode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
	"github.com/stretchr/testify/require"
)

func TestLaunch_MissingClaudeBinary(t *testing.T) {
	withLookPath(t, func(string) (string, error) { return "", exec.ErrNotFound })

	err := Launch(context.Background(), nil, nil, strings.NewReader(""), io.Discard, io.Discard, nopLogger(), "dev")
	if err == nil || !strings.Contains(err.Error(), "claude CLI not found") {
		t.Fatalf("err = %v, want contains \"claude CLI not found\"", err)
	}
}

func TestInstall_RegistersWithoutLaunching(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })

	installs := 0
	withRunInstall(t, func(_ context.Context, bin string, _ io.Writer) error {
		installs++
		if bin != "/usr/local/bin/claude" {
			t.Errorf("install bin = %q, want /usr/local/bin/claude", bin)
		}
		return nil
	})

	changed, err := Install(context.Background(), io.Discard)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 1, installs)
}

func TestInstall_SkipsExistingPlugin(t *testing.T) {
	dir := t.TempDir()
	writeInstalled(t, dir, `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user"}]}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		t.Fatal("runInstall must not be called for an existing plugin")
		return nil
	})

	changed, err := Install(context.Background(), io.Discard)
	require.NoError(t, err)
	require.False(t, changed)
}

func TestInstall_SkipsExistingPluginWithoutClaudeOnPATH(t *testing.T) {
	dir := t.TempDir()
	writeInstalled(t, dir, `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user"}]}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	withLookPath(t, func(string) (string, error) { return "", exec.ErrNotFound })
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		t.Fatal("runInstall must not be called for an existing plugin")
		return nil
	})

	changed, err := Install(context.Background(), io.Discard)
	require.NoError(t, err)
	require.False(t, changed)
}

func TestInstall_RepairsUnreadablePluginStore(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "plugins"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "plugins", "installed_plugins.json"), []byte("not json"), 0o600))
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })
	installs := 0
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		installs++
		return nil
	})

	changed, err := Install(context.Background(), io.Discard)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 1, installs)
}

func TestInstall_MissingClaudeIsClassifiable(t *testing.T) {
	withLookPath(t, func(string) (string, error) { return "", exec.ErrNotFound })

	_, err := Install(context.Background(), io.Discard)
	require.ErrorIs(t, err, ErrCLINotFound)
}

func TestLaunch_SkipsInstallWhenPluginPresent(t *testing.T) {
	t.Setenv("SIGIL_AUTO_UPDATE", "false")

	dir := t.TempDir()
	writeInstalled(t, dir, `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user"}]}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		t.Fatal("runInstall must not be called when plugin is already present")
		return nil
	})

	var execArgv []string
	withExecFn(t, func(_ string, argv []string, _ []string) error {
		execArgv = append([]string{}, argv...)
		return nil
	})

	var stderr bytes.Buffer
	if err := Launch(context.Background(), []string{"--resume", "abc"}, nil, strings.NewReader(""), io.Discard, &stderr, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	if !reflect.DeepEqual(execArgv, []string{"/usr/local/bin/claude", "--resume", "abc"}) {
		t.Fatalf("exec argv = %v", execArgv)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr non-empty: %q", stderr.String())
	}
}

// Regression: a per-directory install for another project must not
// suppress bootstrap in the current directory. Claude Code's plugin
// store keeps the entry under `sigil-cc@*`, but `scope: project` with
// a non-matching `projectPath` means the plugin is NOT active here.
func TestLaunch_RunsInstallWhenOnlyForeignProjectScopeEntry(t *testing.T) {
	dir := t.TempDir()
	writeInstalled(t, dir, `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"project","projectPath":"/work/some-other-project"}]}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	withGetwd(t, func() (string, error) { return "/work/current-project", nil })

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })

	installCalls := 0
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		installCalls++
		return nil
	})
	withExecFn(t, func(string, []string, []string) error { return nil })

	if err := Launch(context.Background(), nil, nil, strings.NewReader(""), io.Discard, io.Discard, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	if installCalls != 1 {
		t.Fatalf("runInstall calls = %d, want 1 (foreign project-scope entry must not suppress bootstrap)", installCalls)
	}
}

func TestLaunch_RunsInstallWhenMissing(t *testing.T) {
	dir := t.TempDir()
	writeInstalled(t, dir, `{"version":2,"plugins":{"some-other@marketplace":[{"scope":"user"}]}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })

	installCalls := 0
	withRunInstall(t, func(_ context.Context, bin string, _ io.Writer) error {
		installCalls++
		if bin != "/usr/local/bin/claude" {
			t.Errorf("install bin = %q, want /usr/local/bin/claude", bin)
		}
		return nil
	})

	execCalled := false
	withExecFn(t, func(_ string, _ []string, _ []string) error {
		execCalled = true
		return nil
	})

	var stderr bytes.Buffer
	if err := Launch(context.Background(), nil, nil, strings.NewReader(""), io.Discard, &stderr, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	if installCalls != 1 {
		t.Fatalf("runInstall calls = %d, want 1", installCalls)
	}
	if !execCalled {
		t.Fatal("execFn was not called after install")
	}
	if !strings.Contains(stderr.String(), "registering "+PluginName+" with claude") {
		t.Fatalf("stderr missing register message: %q", stderr.String())
	}
}

func TestLaunch_RunsInstallWhenFileAbsent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })

	installCalls := 0
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		installCalls++
		return nil
	})
	withExecFn(t, func(string, []string, []string) error { return nil })

	if err := Launch(context.Background(), nil, nil, strings.NewReader(""), io.Discard, io.Discard, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	if installCalls != 1 {
		t.Fatalf("runInstall calls = %d, want 1", installCalls)
	}
}

func TestLaunch_RunsInstallWhenJSONMalformed(t *testing.T) {
	dir := t.TempDir()
	writeInstalled(t, dir, `{"plugins":{`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })

	installCalls := 0
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		installCalls++
		return nil
	})
	withExecFn(t, func(string, []string, []string) error { return nil })

	if err := Launch(context.Background(), nil, nil, strings.NewReader(""), io.Discard, io.Discard, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	if installCalls != 1 {
		t.Fatalf("runInstall calls = %d, want 1 (malformed JSON should fall through to install)", installCalls)
	}
}

// A failed `claude plugin install` must not block the user's claude session.
// The launcher should print the failure plus a manual-retry hint on stderr,
// then still exec claude so the workflow keeps moving (just without the
// sigil-cc plugin installed).
func TestLaunch_InstallFailureContinuesToExec(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		return errors.New("network down")
	})

	execCalled := false
	withExecFn(t, func(_ string, _ []string, _ []string) error {
		execCalled = true
		return nil
	})

	var stderr bytes.Buffer
	if err := Launch(context.Background(), nil, nil, strings.NewReader(""), io.Discard, &stderr, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	if !execCalled {
		t.Fatal("execFn was not called after install failure")
	}
	got := stderr.String()
	if !strings.Contains(got, "install of "+PluginName+" failed") {
		t.Fatalf("stderr missing failure message: %q", got)
	}
	if !strings.Contains(got, "network down") {
		t.Fatalf("stderr missing underlying error: %q", got)
	}
	if !strings.Contains(got, "claude plugin install "+PluginName+"@"+marketplaceAlias) {
		t.Fatalf("stderr missing manual install hint: %q", got)
	}
	// Pre-rename marketplaces keep the sticky legacy alias; the hint must
	// include a command that works there too.
	if !strings.Contains(got, "claude plugin install "+PluginName+"@"+legacyMarketplaceAlias) {
		t.Fatalf("stderr missing legacy-alias install hint: %q", got)
	}
}

func TestLaunch_UpdateFailureHintUsesInstalledKey(t *testing.T) {
	cases := []struct {
		name        string
		installed   string
		wantLines   []string
		absentLines []string
	}{
		{
			name:      "current key",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user"}]}}`,
			wantLines: []string{
				"claude plugin marketplace update agento11y\n",
				"claude plugin update agento11y-claude-code@agento11y\n",
			},
			absentLines: []string{"grafana-sigil"},
		},
		{
			name:      "migrated key keeps the sticky legacy alias",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"user"}]}}`,
			wantLines: []string{
				"claude plugin marketplace update grafana-sigil\n",
				"claude plugin update agento11y-claude-code@grafana-sigil\n",
				"claude plugin marketplace add grafana/agento11y &&\n" +
					"           claude plugin install agento11y-claude-code@agento11y &&\n" +
					"           claude plugin uninstall agento11y-claude-code@grafana-sigil\n",
			},
		},
		{
			name:      "legacy key adds the install fallback",
			installed: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user"}]}}`,
			wantLines: []string{
				"claude plugin marketplace update grafana-sigil\n",
				"claude plugin update sigil-cc@grafana-sigil\n",
				"claude plugin install agento11y-claude-code@grafana-sigil",
				"claude plugin marketplace add grafana/agento11y &&\n" +
					"           claude plugin install agento11y-claude-code@agento11y &&\n" +
					"           claude plugin uninstall sigil-cc@grafana-sigil\n",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			dir := t.TempDir()
			writeInstalled(t, dir, tc.installed)
			t.Setenv("CLAUDE_CONFIG_DIR", dir)

			withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })
			withRunUpdate(t, func(context.Context, string, io.Writer) error {
				return errors.New("network down")
			})
			withExecFn(t, func(string, []string, []string) error { return nil })

			var stderr bytes.Buffer
			launchOK(t, nil, io.Discard, &stderr)
			got := stderr.String()
			require.Contains(t, got, "update of "+PluginName+" failed")
			for _, line := range tc.wantLines {
				require.Contains(t, got, line)
			}
			for _, line := range tc.absentLines {
				require.NotContains(t, got, line)
			}
		})
	}
}

func TestLaunch_MemoryTools(t *testing.T) {
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"enabled":true,"notes":true}`)
	}))
	defer receiver.Close()
	t.Setenv("AGENTO11Y_AUTO_UPDATE", "false")
	t.Setenv(memorytools.ReceiverEnv, "stale")
	dir := t.TempDir()
	writeInstalled(t, dir, `{"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user"}]}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	withLookPath(t, func(string) (string, error) { return "claude", nil })
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		t.Fatal("unexpected plugin install")
		return nil
	})
	var argv, env []string
	withExecFn(t, func(_ string, a, e []string) error {
		argv, env = a, e
		return nil
	})

	config := filepath.Join(dir, "mine.json")
	require.NoError(t, os.WriteFile(config, []byte(`{"mcpServers":{"mine":{"command":"mine"}}}`), 0o600))
	args := []string{"-p", "check this", "--resume", "abc", "--mcp-config", config, "--allowedTools", "Bash", "Read"}
	localEnv := &local.LaunchEnv{Endpoint: receiver.URL, OTLPEndpoint: receiver.URL + "/otlp"}
	require.NoError(t, Launch(t.Context(), args, localEnv, nil, io.Discard, io.Discard, nopLogger(), "dev"))
	binary, err := os.Executable()
	require.NoError(t, err)
	require.Equal(t, slices.Concat([]string{"claude"}, args, memorytools.Args("claude-code", binary, receiver.URL)), argv)
	require.Equal(t, receiver.URL, envToMap(env)[memorytools.ReceiverEnv])
	require.Equal(t, "stale", os.Getenv(memorytools.ReceiverEnv))

	writeInstalled(t, dir, `{"plugins":{}}`)
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "remote-settings.json"), []byte(`{"disableSideloadFlags":true}`), 0o600))
		return nil
	})
	args = []string{"-p", "check this"}
	require.NoError(t, Launch(t.Context(), args, localEnv, nil, io.Discard, io.Discard, nopLogger(), "dev"))
	require.Equal(t, slices.Concat([]string{"claude"}, args), argv)
	require.NotContains(t, envToMap(env), memorytools.ReceiverEnv)
	require.Equal(t, receiver.URL, envToMap(env)["AGENTO11Y_ENDPOINT"])
}

func TestLaunch_LocalInjectsEnvAndForwardsArgs(t *testing.T) {
	receiver := httptest.NewServer(http.NotFoundHandler()) // Older local receiver.
	defer receiver.Close()
	t.Setenv("AGENTO11Y_AUTO_UPDATE", "false")
	t.Setenv(memorytools.ReceiverEnv, "stale")
	dir := t.TempDir()
	writeInstalled(t, dir, `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user"}]}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "")
	t.Setenv("SIGIL_AUTH_TOKEN", "")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "")

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		t.Fatal("runInstall must not be called when plugin is already present")
		return nil
	})

	var execEnv []string
	var execArgv []string
	withExecFn(t, func(_ string, argv []string, env []string) error {
		execArgv = append([]string{}, argv...)
		execEnv = append([]string{}, env...)
		return nil
	})

	localEnv := &local.LaunchEnv{
		Endpoint:     receiver.URL,
		OTLPEndpoint: receiver.URL + "/otlp",
	}
	if err := Launch(context.Background(), []string{"--resume", "abc"}, localEnv, strings.NewReader(""), io.Discard, io.Discard, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	if !reflect.DeepEqual(execArgv, []string{"/usr/local/bin/claude", "--resume", "abc"}) {
		t.Fatalf("exec argv = %v", execArgv)
	}
	got := envToMap(execEnv)
	_, inherited := got[memorytools.ReceiverEnv]
	require.False(t, inherited)
	if got["SIGIL_ENDPOINT"] != receiver.URL {
		t.Errorf("SIGIL_ENDPOINT = %q", got["SIGIL_ENDPOINT"])
	}
	if got["SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT"] != receiver.URL+"/otlp" {
		t.Errorf("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT = %q", got["SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT"])
	}
	if got["SIGIL_AUTH_TENANT_ID"] != "local" || got["SIGIL_AUTH_TOKEN"] != "local" {
		t.Errorf("placeholder auth missing: tenant=%q token=%q", got["SIGIL_AUTH_TENANT_ID"], got["SIGIL_AUTH_TOKEN"])
	}
	if got["SIGIL_CONTENT_CAPTURE_MODE"] != "full" {
		t.Errorf("SIGIL_CONTENT_CAPTURE_MODE = %q, want full", got["SIGIL_CONTENT_CAPTURE_MODE"])
	}
}

func TestLaunch_NormalModeDoesNotInjectLocalEnv(t *testing.T) {
	t.Setenv("AGENTO11Y_AUTO_UPDATE", "false")
	t.Setenv(memorytools.ReceiverEnv, "stale")
	dir := t.TempDir()
	writeInstalled(t, dir, `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user"}]}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.com")
	t.Setenv("SIGIL_AUTH_TENANT_ID", "real-tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "real-token")

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })

	var execEnv []string
	withExecFn(t, func(_ string, _ []string, env []string) error {
		execEnv = append([]string{}, env...)
		return nil
	})

	if err := Launch(context.Background(), nil, nil, strings.NewReader(""), io.Discard, io.Discard, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	got := envToMap(execEnv)
	_, inherited := got[memorytools.ReceiverEnv]
	require.False(t, inherited)
	if got["SIGIL_ENDPOINT"] != "https://cloud.example.com" {
		t.Errorf("SIGIL_ENDPOINT changed: %q", got["SIGIL_ENDPOINT"])
	}
	if got["SIGIL_AUTH_TENANT_ID"] != "real-tenant" {
		t.Errorf("SIGIL_AUTH_TENANT_ID changed: %q", got["SIGIL_AUTH_TENANT_ID"])
	}
}

func envToMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		m[key] = value
	}
	return m
}

func TestPluginInstalled_KeyShapes(t *testing.T) {
	const cwd = "/work/current-project"
	const otherDir = "/work/other-project"

	cases := []struct {
		name     string
		write    bool
		contents string
		want     bool
		wantErr  bool
	}{
		{
			name:     "current name user scope matches anywhere",
			write:    true,
			contents: `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user"}]}}`,
			want:     true,
		},
		{
			name:     "current name at sticky legacy alias matches",
			write:    true,
			contents: `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"user"}]}}`,
			want:     true,
		},
		{
			name:     "legacy name user scope matches anywhere",
			write:    true,
			contents: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user"}]}}`,
			want:     true,
		},
		{
			name:     "foreign marketplace still matches plugin name",
			write:    true,
			contents: `{"version":2,"plugins":{"sigil-cc@other-marketplace":[{"scope":"user"}]}}`,
			want:     true,
		},
		{
			name:     "project scope matching cwd counts",
			write:    true,
			contents: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"project","projectPath":"` + cwd + `"}]}}`,
			want:     true,
		},
		{
			name:     "project scope matching cwd via uncleaned path",
			write:    true,
			contents: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"project","projectPath":"/work/current-project/./"}]}}`,
			want:     true,
		},
		{
			name:     "project scope for another directory does not count",
			write:    true,
			contents: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"project","projectPath":"` + otherDir + `"}]}}`,
			want:     false,
		},
		{
			name:     "local scope matching cwd counts",
			write:    true,
			contents: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"local","projectPath":"` + cwd + `"}]}}`,
			want:     true,
		},
		{
			name:     "local scope for another directory does not count",
			write:    true,
			contents: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"local","projectPath":"` + otherDir + `"}]}}`,
			want:     false,
		},
		{
			name:     "mixed entries: user scope wins over foreign projectPath",
			write:    true,
			contents: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"project","projectPath":"` + otherDir + `"},{"scope":"user"}]}}`,
			want:     true,
		},
		{
			name:     "only foreign per-directory installs do not count",
			write:    true,
			contents: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"project","projectPath":"` + otherDir + `"},{"scope":"local","projectPath":"/work/yet-another"}]}}`,
			want:     false,
		},
		{
			name:     "empty top-level object",
			write:    true,
			contents: `{}`,
			want:     false,
		},
		{
			name:     "empty plugins map",
			write:    true,
			contents: `{"version":2,"plugins":{}}`,
			want:     false,
		},
		{
			name:     "empty entry array",
			write:    true,
			contents: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[]}}`,
			want:     false,
		},
		{
			name:     "unrelated plugins only",
			write:    true,
			contents: `{"version":2,"plugins":{"other-plugin@grafana-sigil":[{"scope":"user"}]}}`,
			want:     false,
		},
		{
			name:     "sigil-cc entry with unexpected shape is skipped, not fatal",
			write:    true,
			contents: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":"oops"}}`,
			want:     false,
		},
		{
			name:  "missing file treated as not installed",
			write: false,
			want:  false,
		},
		{
			name:     "malformed json surfaces error",
			write:    true,
			contents: `{"plugins":{`,
			wantErr:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.write {
				writeInstalled(t, dir, tc.contents)
			}
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			withGetwd(t, func() (string, error) { return cwd, nil })

			got, err := pluginInstalled()
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("got = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestInstalledPluginKey_PrefersCurrentName(t *testing.T) {
	dir := t.TempDir()
	writeInstalled(t, dir, `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user"}],"agento11y-claude-code@grafana-sigil":[{"scope":"user"}]}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)

	key, err := installedPluginKey()
	require.NoError(t, err)
	require.Equal(t, "agento11y-claude-code@grafana-sigil", key)
}

func TestPluginInstalled_GetwdFailureSurfaces(t *testing.T) {
	dir := t.TempDir()
	writeInstalled(t, dir, `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"project","projectPath":"/whatever"}]}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	withGetwd(t, func() (string, error) { return "", errors.New("no cwd") })

	if _, err := pluginInstalled(); err == nil || !strings.Contains(err.Error(), "resolve cwd") {
		t.Fatalf("err = %v, want contains \"resolve cwd\"", err)
	}
}

func writeInstalled(t *testing.T, dir, contents string) {
	t.Helper()
	pluginsDir := filepath.Join(dir, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginsDir, "installed_plugins.json"), []byte(contents), 0o600); err != nil {
		t.Fatalf("write installed_plugins.json: %v", err)
	}
}

func withLookPath(t *testing.T, fn func(string) (string, error)) {
	t.Helper()
	prev := lookPath
	t.Cleanup(func() { lookPath = prev })
	lookPath = fn
}

func withRunInstall(t *testing.T, fn func(context.Context, string, io.Writer) error) {
	t.Helper()
	prev := runInstall
	t.Cleanup(func() { runInstall = prev })
	runInstall = fn
}

func withExecFn(t *testing.T, fn func(string, []string, []string) error) {
	t.Helper()
	prev := execFn
	t.Cleanup(func() { execFn = prev })
	execFn = fn
}

func withGetwd(t *testing.T, fn func() (string, error)) {
	t.Helper()
	prev := getwd
	t.Cleanup(func() { getwd = prev })
	getwd = fn
}

func withRunUpdate(t *testing.T, fn func(context.Context, string, io.Writer) error) {
	t.Helper()
	prev := runUpdate
	t.Cleanup(func() { runUpdate = prev })
	runUpdate = fn
}

func withRunSteps(t *testing.T, fn func(context.Context, string, io.Writer, [][]string) error) {
	t.Helper()
	prev := runSteps
	t.Cleanup(func() { runSteps = prev })
	runSteps = fn
}

func withRunFirst(t *testing.T, fn func(context.Context, string, io.Writer, [][]string) (int, error)) {
	t.Helper()
	prev := runFirst
	t.Cleanup(func() { runFirst = prev })
	runFirst = fn
}

// recordCommands stubs the runSteps/runFirst seams so the install/update
// tests can assert the exact claude commands.
func recordCommands(t *testing.T) (steps, candidates *[][]string) {
	t.Helper()
	steps, candidates = &[][]string{}, &[][]string{}
	withRunSteps(t, func(_ context.Context, _ string, _ io.Writer, s [][]string) error {
		*steps = append(*steps, s...)
		return nil
	})
	withRunFirst(t, func(_ context.Context, _ string, _ io.Writer, c [][]string) (int, error) {
		*candidates = append(*candidates, c...)
		return 0, nil
	})
	return steps, candidates
}

func TestDefaultRunInstall_TriesCurrentNamesFirst(t *testing.T) {
	steps, candidates := recordCommands(t)

	require.NoError(t, defaultRunInstall(context.Background(), "/usr/local/bin/claude", io.Discard))
	require.Equal(t, [][]string{{"plugin", "marketplace", "add", "grafana/agento11y"}}, *steps)
	require.Equal(t, [][]string{
		{"plugin", "install", "agento11y-claude-code@agento11y"},
		{"plugin", "install", "agento11y-claude-code@grafana-sigil"},
		{"plugin", "install", "sigil-cc@grafana-sigil"},
	}, *candidates)
}

func TestDefaultRunUpdate_CommandSequences(t *testing.T) {
	const cwd = "/work/current-project"
	cases := []struct {
		name           string
		installed      string // installed_plugins.json content; empty means not written
		fail           []string
		wantErr        bool
		wantMoved      bool
		wantSteps      [][]string
		wantCandidates [][]string // empty means runFirst not called
	}{
		{
			name:      "current key updates in place",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user"}]}}`,
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "agento11y"},
				{"plugin", "update", "agento11y-claude-code@agento11y"},
			},
		},
		{
			name:      "migrated key keeps the sticky legacy alias",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"user"}]}}`,
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "grafana-sigil"},
				{"plugin", "update", "agento11y-claude-code@grafana-sigil"},
			},
		},
		{
			name:      "legacy key falls back to installing the renamed plugin",
			installed: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user"}]}}`,
			wantSteps: [][]string{{"plugin", "marketplace", "update", "grafana-sigil"}},
			wantCandidates: [][]string{
				{"plugin", "update", "sigil-cc@grafana-sigil"},
				{"plugin", "install", "agento11y-claude-code@grafana-sigil"},
			},
		},
		{
			name: "missing store falls back to current names",
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "agento11y"},
				{"plugin", "update", "agento11y-claude-code@agento11y"},
			},
		},
		{
			name:      "failed legacy marketplace update moves the renamed plugin",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"user"}]}}`,
			fail:      []string{"plugin marketplace update grafana-sigil"},
			wantMoved: true,
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "grafana-sigil"},
				{"plugin", "marketplace", "add", "grafana/agento11y"},
				{"plugin", "install", "agento11y-claude-code@agento11y"},
				{"plugin", "uninstall", "agento11y-claude-code@grafana-sigil"},
			},
		},
		{
			name:      "failed legacy marketplace update moves the legacy plugin",
			installed: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user"}]}}`,
			fail:      []string{"plugin marketplace update grafana-sigil"},
			wantMoved: true,
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "grafana-sigil"},
				{"plugin", "marketplace", "add", "grafana/agento11y"},
				{"plugin", "install", "agento11y-claude-code@agento11y"},
				{"plugin", "uninstall", "sigil-cc@grafana-sigil"},
			},
		},
		{
			name:      "failed legacy marketplace update moves user scope after matching project scope",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"project","projectPath":"` + cwd + `"},{"scope":"user"}]}}`,
			fail:      []string{"plugin marketplace update grafana-sigil"},
			wantMoved: true,
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "grafana-sigil"},
				{"plugin", "marketplace", "add", "grafana/agento11y"},
				{"plugin", "install", "agento11y-claude-code@agento11y"},
				{"plugin", "uninstall", "agento11y-claude-code@grafana-sigil"},
			},
		},
		{
			name:      "failed legacy marketplace update moves user scope after matching local scope",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"local","projectPath":"` + cwd + `"},{"scope":"user"}]}}`,
			fail:      []string{"plugin marketplace update grafana-sigil"},
			wantMoved: true,
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "grafana-sigil"},
				{"plugin", "marketplace", "add", "grafana/agento11y"},
				{"plugin", "install", "agento11y-claude-code@agento11y"},
				{"plugin", "uninstall", "agento11y-claude-code@grafana-sigil"},
			},
		},
		{
			name:      "failed legacy marketplace update moves legacy user scope after matching project scope",
			installed: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"project","projectPath":"` + cwd + `"},{"scope":"user"}]}}`,
			fail:      []string{"plugin marketplace update grafana-sigil"},
			wantMoved: true,
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "grafana-sigil"},
				{"plugin", "marketplace", "add", "grafana/agento11y"},
				{"plugin", "install", "agento11y-claude-code@agento11y"},
				{"plugin", "uninstall", "sigil-cc@grafana-sigil"},
			},
		},
		{
			name:      "failed legacy marketplace update moves legacy user scope after matching local scope",
			installed: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"local","projectPath":"` + cwd + `"},{"scope":"user"}]}}`,
			fail:      []string{"plugin marketplace update grafana-sigil"},
			wantMoved: true,
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "grafana-sigil"},
				{"plugin", "marketplace", "add", "grafana/agento11y"},
				{"plugin", "install", "agento11y-claude-code@agento11y"},
				{"plugin", "uninstall", "sigil-cc@grafana-sigil"},
			},
		},
		{
			name:      "failed current marketplace update does not move",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user"}]}}`,
			fail:      []string{"plugin marketplace update agento11y"},
			wantErr:   true,
			wantSteps: [][]string{{"plugin", "marketplace", "update", "agento11y"}},
		},
		{
			name:      "failed legacy marketplace update does not move project scope",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"project","projectPath":"` + cwd + `"}]}}`,
			fail:      []string{"plugin marketplace update grafana-sigil"},
			wantErr:   true,
			wantSteps: [][]string{{"plugin", "marketplace", "update", "grafana-sigil"}},
		},
		{
			name:      "failed legacy marketplace update does not move local scope",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"local","projectPath":"` + cwd + `"}]}}`,
			fail:      []string{"plugin marketplace update grafana-sigil"},
			wantErr:   true,
			wantSteps: [][]string{{"plugin", "marketplace", "update", "grafana-sigil"}},
		},
		{
			name:      "failed marketplace add keeps the legacy install",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"user"}]}}`,
			fail:      []string{"plugin marketplace update grafana-sigil", "plugin marketplace add grafana/agento11y"},
			wantErr:   true,
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "grafana-sigil"},
				{"plugin", "marketplace", "add", "grafana/agento11y"},
			},
		},
		{
			name:      "failed current install keeps the legacy install",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"user"}]}}`,
			fail:      []string{"plugin marketplace update grafana-sigil", "plugin install agento11y-claude-code@agento11y"},
			wantErr:   true,
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "grafana-sigil"},
				{"plugin", "marketplace", "add", "grafana/agento11y"},
				{"plugin", "install", "agento11y-claude-code@agento11y"},
			},
		},
		{
			name:      "failed legacy uninstall is best effort",
			installed: `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"user"}]}}`,
			fail:      []string{"plugin marketplace update grafana-sigil", "plugin uninstall agento11y-claude-code@grafana-sigil"},
			wantMoved: true,
			wantSteps: [][]string{
				{"plugin", "marketplace", "update", "grafana-sigil"},
				{"plugin", "marketplace", "add", "grafana/agento11y"},
				{"plugin", "install", "agento11y-claude-code@agento11y"},
				{"plugin", "uninstall", "agento11y-claude-code@grafana-sigil"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.installed != "" {
				writeInstalled(t, dir, tc.installed)
			}
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			withGetwd(t, func() (string, error) { return cwd, nil })
			var steps, candidates [][]string
			withRunSteps(t, func(_ context.Context, _ string, _ io.Writer, commands [][]string) error {
				for _, command := range commands {
					steps = append(steps, command)
					if joined := strings.Join(command, " "); slices.Contains(tc.fail, joined) {
						return errors.New(joined + " failed")
					}
				}
				return nil
			})
			withRunFirst(t, func(_ context.Context, _ string, _ io.Writer, commands [][]string) (int, error) {
				candidates = append(candidates, commands...)
				return 0, nil
			})

			var output bytes.Buffer
			err := defaultRunUpdate(context.Background(), "/usr/local/bin/claude", &output)
			if tc.wantErr {
				require.Error(t, err)
				for _, command := range tc.fail {
					require.Contains(t, err.Error(), command)
				}
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantSteps, steps)
			require.Equal(t, tc.wantCandidates, candidates)
			if tc.wantMoved {
				key := tc.wantSteps[len(tc.wantSteps)-1][2]
				require.Contains(t, output.String(), "agento11y: moved "+key+" to agento11y-claude-code@agento11y\n")
			} else {
				require.NotContains(t, output.String(), "agento11y: moved")
			}
		})
	}
}

func launch(t *testing.T, args []string, stdout, stderr io.Writer) error {
	t.Helper()
	return Launch(context.Background(), args, nil, strings.NewReader(""), stdout, stderr, nopLogger(), "dev")
}

func launchOK(t *testing.T, args []string, stdout, stderr io.Writer) {
	t.Helper()
	require.NoError(t, launch(t, args, stdout, stderr))
}

func nopLogger() *log.Logger {
	return log.New(io.Discard, "", 0)
}

func TestLaunch_RefreshesInstalledPlugin(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)

	dir := t.TempDir()
	writeInstalled(t, dir, `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user"}]}}`)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/claude", nil })
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		t.Fatal("runInstall must not be called when plugin is already present")
		return nil
	})

	updateCalls := 0
	withRunUpdate(t, func(_ context.Context, bin string, _ io.Writer) error {
		updateCalls++
		if bin != "/usr/local/bin/claude" {
			t.Errorf("update bin = %q", bin)
		}
		return nil
	})
	withExecFn(t, func(string, []string, []string) error { return nil })

	var stderr bytes.Buffer
	launchOK(t, nil, io.Discard, &stderr)
	if updateCalls != 1 {
		t.Fatalf("runUpdate calls = %d, want 1", updateCalls)
	}
	if !strings.Contains(stderr.String(), "refreshing "+PluginName+" in claude") {
		t.Fatalf("stderr missing refresh message: %q", stderr.String())
	}
	stamp := filepath.Join(state, "agento11y", "update-checks", PluginName+".stamp")
	if _, err := os.Stat(stamp); err != nil {
		t.Fatalf("expected update stamp: %v", err)
	}
}

func TestStatus(t *testing.T) {
	const sha = "d9db82cfb562487b174006aabbd435d155e59278"
	tests := []struct {
		name          string
		installed     string // installed_plugins.json content; empty means not written
		cwd           string // getwd stub; empty leaves the real cwd
		wantInstalled bool
		wantVersion   string
	}{
		{name: "installed", installed: `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user"}]}}`, wantInstalled: true},
		{name: "not installed", wantInstalled: false},
		{
			name:          "commit-shaped version",
			installed:     `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"user","version":"d9db82cfb562","gitCommitSha":"` + sha + `"}]}}`,
			wantInstalled: true,
			wantVersion:   "d9db82cfb562",
		},
		// A manifest version, once one exists, is reported as-is.
		{
			name:          "semver version wins over the sha",
			installed:     `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user","version":"1.2.3","gitCommitSha":"` + sha + `"}]}}`,
			wantInstalled: true,
			wantVersion:   "1.2.3",
		},
		{
			name:          "sha only",
			installed:     `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user","gitCommitSha":"` + sha + `"}]}}`,
			wantInstalled: true,
			wantVersion:   sha,
		},
		// Claude Code writes the literal "unknown" when a manifest declares no
		// version, which is not a build, so the sha next to it answers.
		{
			name:          "unknown version falls back to the sha",
			installed:     `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user","version":"unknown","gitCommitSha":"` + sha + `"}]}}`,
			wantInstalled: true,
			wantVersion:   sha,
		},
		{
			name:          "unknown version with no sha",
			installed:     `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user","version":"unknown"}]}}`,
			wantInstalled: true,
		},
		// Neither build field present: installed with an unknown version, not an
		// error.
		{
			name:          "no build fields",
			installed:     `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"user"}]}}`,
			wantInstalled: true,
		},
		{
			name:          "legacy key carries a version",
			installed:     `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user","version":"0.9.0"}]}}`,
			wantInstalled: true,
			wantVersion:   "0.9.0",
		},
		// The current name wins over the legacy one, so its version is reported.
		{
			name:          "current name wins over legacy",
			installed:     `{"version":2,"plugins":{"sigil-cc@grafana-sigil":[{"scope":"user","version":"0.9.0"}],"agento11y-claude-code@agento11y":[{"scope":"user","version":"1.2.3"}]}}`,
			wantInstalled: true,
			wantVersion:   "1.2.3",
		},
		// Two marketplace aliases can register the same plugin. Keys are scanned in
		// sorted order, so the reported build is the same on every run.
		{
			name:          "two aliases report the first key in sorted order",
			installed:     `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"user","version":"4.5.6"}],"agento11y-claude-code@agento11y":[{"scope":"user","version":"1.2.3"}]}}`,
			wantInstalled: true,
			wantVersion:   "1.2.3",
		},
		// A project-scope entry bound to another directory is not installed here,
		// so its version must not leak into the report.
		{
			name:          "project scope for another directory",
			installed:     `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"project","projectPath":"/elsewhere","version":"1.2.3"}]}}`,
			cwd:           "/here",
			wantInstalled: false,
		},
		{
			name:          "project scope for this directory",
			installed:     `{"version":2,"plugins":{"agento11y-claude-code@agento11y":[{"scope":"project","projectPath":"/here","version":"1.2.3"}]}}`,
			cwd:           "/here",
			wantInstalled: true,
			wantVersion:   "1.2.3",
		},
		{
			name:          "matching project scope before user scope keeps its version",
			installed:     `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"project","projectPath":"/here","version":"1.2.3"},{"scope":"user","version":"4.5.6"}]}}`,
			cwd:           "/here",
			wantInstalled: true,
			wantVersion:   "1.2.3",
		},
		{
			name:          "matching local scope before user scope keeps its version",
			installed:     `{"version":2,"plugins":{"agento11y-claude-code@grafana-sigil":[{"scope":"local","projectPath":"/here","version":"1.2.3"},{"scope":"user","version":"4.5.6"}]}}`,
			cwd:           "/here",
			wantInstalled: true,
			wantVersion:   "1.2.3",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.installed != "" {
				writeInstalled(t, dir, tc.installed)
			}
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			if tc.cwd != "" {
				withGetwd(t, func() (string, error) { return tc.cwd, nil })
			}

			installed, version, err := Status(context.Background())
			require.NoError(t, err)
			require.Equal(t, tc.wantInstalled, installed)
			require.Equal(t, tc.wantVersion, version)
		})
	}
}
