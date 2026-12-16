package memorytools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/require"
)

func TestArgs(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "path with spaces", "agento11y")
	const endpoint = "http://[::1]:4321"
	for _, host := range []string{"claude-code", "codex"} {
		require.Empty(t, Args(host, "agento11y", endpoint))
		for _, invalid := range []string{"", "http://example.org:4321", "https://127.0.0.1:4321", endpoint + "/path", endpoint + "?query", "http://user@127.0.0.1:4321"} {
			require.Empty(t, Args(host, binary, invalid))
		}
	}
	require.Empty(t, Args("other", binary, endpoint))
	require.Empty(t, Args("pi", binary, endpoint))

	// The only settings we supply are those needed to start the stdio
	// server. In particular there are no tool approvals or hook trust flags.
	claude := Args("claude-code", binary, endpoint)
	require.Len(t, claude, 2)
	require.Equal(t, "--mcp-config", claude[0])
	var cfg map[string]any
	require.NoError(t, json.Unmarshal([]byte(claude[1]), &cfg))
	command := map[string]any{"command": binary, "args": []any{"local", "memory-mcp", endpoint}, "type": "stdio"}
	require.Equal(t, map[string]any{"mcpServers": map[string]any{"agento11y": command}}, cfg)

	codex := Args("codex", binary, endpoint)
	require.Len(t, codex, 2)
	require.Equal(t, "-c", codex[0])
	cfg = nil
	require.NoError(t, toml.Unmarshal([]byte(codex[1]), &cfg))
	delete(command, "type")
	require.Equal(t, map[string]any{"mcp_servers": map[string]any{"agento11y": command}}, cfg)
}

func TestPrepareLaunchSessions(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("mine.json", []byte(`{"mcpServers":{"mine":{"command":"mine"}}}`), 0o600))
	require.NoError(t, os.WriteFile("second.json", []byte(`{"mcpServers":{"other":{"command":"other"}}}`), 0o600))
	var probes atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || r.URL.RequestURI() != "/api/v1/memories:status" ||
			r.Header.Get("Content-Type") != "application/json" || string(body) != "{}" {
			t.Errorf("unexpected status probe: %s %s %q (%v)", r.Method, r.URL, body, err)
		}
		_, _ = io.WriteString(w, `{"enabled":true,"notes":true}`)
	}))
	defer receiver.Close()
	binary, err := os.Executable()
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(binary))
	for _, tc := range []struct {
		host string
		args []string
		at   int
	}{
		{"claude-code", nil, 0},
		{"claude-code", []string{"check this"}, 1},
		{"claude-code", []string{"-p", "check this", "--output-format", "json"}, 4},
		{"claude-code", []string{"-p", "check fixtures", "--allowedTools", "Bash", "Read"}, 5},
		{"claude-code", []string{"--allowed-tools", "Bash(git *)", "Read", "--disallowedTools", "Edit", "Write", "-p", "hi"}, 8},
		{"claude-code", []string{"--resume", "abc", "--tools", "Read", "Bash", "--disallowed-tools", "Edit", "Write", "--", "--no-session-persistence"}, 8},
		{"claude-code", []string{"--resume"}, 1},
		{"claude-code", []string{"-r", "abc", "--model=sonnet", "--print", "next"}, 5},
		{"claude-code", []string{"--continue", "--", "--remote"}, 1},
		{"claude-code", []string{"--mcp-config", "mine.json", "second.json", "--strict-mcp-config", "-p", "hi"}, 6},
		{"claude-code", []string{`--mcp-config={"mcpServers":{"mine":{"command":"mine"}}}`, "--resume=abc"}, 2},
		{"claude-code", []string{"--mcp-config=mine.json", "--resume=abc"}, 2},
		{"codex", nil, 0},
		{"codex", []string{"--model", "test", "check this"}, 0},
		{"codex", []string{"resume", "--last"}, 0},
		{"codex", []string{"--no-daemon", "resume", "--last"}, 0},
		{"codex", []string{"--no-daemon", "exec", "--json", "hi"}, 2},
		{"codex", []string{"exec", "--json", "-"}, 1},
		{"codex", []string{"exec", "--skip-git-repo-check", "-s", "read-only", "--model=test", "hi"}, 1},
		{"codex", []string{"e", "--", "--remote"}, 1},
		{"codex", []string{"-C", "project", "-c", `mcp_servers.mine.command="mine"`, "exec", "--json", "resume", "abc", "next"}, 5},
		{"codex", []string{"--config=model=\"test\"", "exec", "--config", "foo=true", "resume", "--last", "go"}, 2},
	} {
		t.Run(tc.host+"/"+strings.Join(tc.args, " "), func(t *testing.T) {
			before := probes.Load()
			original := slices.Clone(tc.args)
			env := []string{ReceiverEnv + "=stale", "OTHER=a=b", ReceiverEnv + "_OTHER=keep", ReceiverEnv + "=stale2", piReceiverEnv + "=stale"}
			argv, child := PrepareLaunch(t.Context(), tc.host, receiver.URL, tc.args, env)
			require.Equal(t, before+1, probes.Load())
			require.Equal(t, original, tc.args)
			require.Equal(t, slices.Concat(original[:tc.at], Args(tc.host, binary, receiver.URL), original[tc.at:]), argv)
			require.Equal(t, []string{"OTHER=a=b", ReceiverEnv + "_OTHER=keep", ReceiverEnv + "=" + receiver.URL}, child)
		})
	}
}

func TestPrepareLaunchSkipsWithoutProbe(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("mine.json", []byte(`{"mcpServers":{}}`), 0o600))
	require.NoError(t, os.WriteFile("other config.json", []byte(`{"mcpServers":{"agento11y":{"command":"mine"}}}`), 0o600))
	require.NoError(t, os.WriteFile("invalid.json", []byte(`{"mcpServers":`), 0o600))
	require.NoError(t, os.WriteFile("large.json", []byte(`{"mcpServers":{}}`+strings.Repeat(" ", 2<<20)), 0o600))
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("ineligible launch probed the receiver")
		_, _ = io.WriteString(w, `{"enabled":true,"notes":true}`)
	}))
	defer receiver.Close()
	check := func(host, endpoint string, args ...string) {
		t.Helper()
		original := slices.Clone(args)
		argv, env := PrepareLaunch(t.Context(), host, endpoint, args, []string{"KEEP=yes", ReceiverEnv + "=" + receiver.URL, piReceiverEnv + "=" + receiver.URL})
		require.Equal(t, original, argv)
		require.Equal(t, []string{"KEEP=yes"}, env)
	}
	check("other", receiver.URL)
	check("pi", "")
	check("pi", receiver.URL+"/unexpected")
	for _, host := range []string{"claude-code", "codex"} {
		check(host, "")
		check(host, receiver.URL+"/unexpected")
		check(host, "https"+strings.TrimPrefix(receiver.URL, "http"))
		for _, args := range [][]string{
			{"--help"}, {"-v"}, {"--version"}, {"plugin", "list"}, {"mcp", "list"},
			{"--model", "test", "login"}, {"--model"}, {"--model", "--remote"},
			{"--unknown", "exec"}, {"future-command"}, {"unknown", "subcommand"}, {"--remote=ws://example.org"},
		} {
			check(host, receiver.URL, args...)
		}
	}
	for _, args := range [][]string{
		{"doctor"}, {"auth", "status"}, {"update"}, {"remote-control"}, {"--teleport", "abc"},
		{"--resume", "abc", "--remote"}, {"--mcp-config"}, {"--mcp-config", "mine.json", `{"mcpServers":{"agento11y":{}}}`},
		{"--mcp-config={"}, {"--mcp-config", "mine.json", "plugin", "list"},
		{"-p", "check fixtures", "--mcp-config", "other config.json"},
		{"--mcp-config=other config.json"}, {"--mcp-config", "mine.json", "other config.json"},
		{"--mcp-config", "mine.json", "--mcp-config", "other config.json"},
		{"--mcp-config", "missing.json"}, {"--mcp-config", "invalid.json"}, {"--mcp-config", "large.json"}, {"--mcp-config", "."},
		{"-p", "check fixtures", "--no-session-persistence"}, {"--no-session-persistence", "--print", "hi"},
		{"--managed-settings", `{"disableSideloadFlags":true}`, "--print", "hi"},
		{"-p", "check fixtures", "--allowedTools", "Bash", "Read", "--no-session-persistence"},
		{"--allowed-tools", "Read", "Bash", "--remote"}, {"--tools"}, {"--allowedTools", "--resume"},
		{"--remote-control"}, {"--sdk-url", "ws://example.org"},
	} {
		check("claude-code", receiver.URL, args...)
	}
	for _, args := range [][]string{
		{"-c", "model='test'", "plugin", "list"}, {"app-server"}, {"cloud", "exec"}, {"exec", "review"},
		{"exec", "--help"}, {"resume", "--remote", "ws://example.org"}, {"-c"}, {"-c", "exec"},
		{"--no-daemon", "plugin", "list"}, {"--no-daemon", "resume", "--remote", "ws://example.org"},
		{"--config=mcp_servers={}"}, {"exec", "-c", `mcp_servers.agento11y.command="mine"`, "hello"},
		{"-c", `mcp_servers."agento11y".enabled=false`, "resume"}, {"exec", "--remote=ws://example.org"},
	} {
		check("codex", receiver.URL, args...)
	}
}

func TestClaudeManagedDirAllowsMCP(t *testing.T) {
	for _, tc := range []struct {
		file string
		data string
		want bool
	}{
		{"managed-settings.json", `{"disableSideloadFlags":false}`, true},
		{"managed-settings.json", `{"disableSideloadFlags":true}`, false},
		{"managed-settings.json", `{"disableSideloadFlags":true,"settings":{"disableSideloadFlags":false}}`, false},
		{"managed-settings.json", `{"disableSideloadFlags":"false"}`, false},
		{"managed-settings.json", `{`, false},
		{"managed-settings.json", `{"policyHelpers":{"default":{}}}`, false},
		{"managed-settings.d/10-tools.json", `{"disableSideloadFlags":true}`, false},
		{"managed-settings.d/10-tools.json", `{"other":true}`, true},
		{"managed-settings.d/.hidden.json", `{"disableSideloadFlags":true}`, true},
		{"managed-settings.d/10-tools.json.bak", `{"disableSideloadFlags":true}`, true},
		{"managed-mcp.json", `{"mcpServers":{}}`, false},
	} {
		t.Run(tc.file, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, tc.file)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "managed-settings.json"), []byte(`{"disableSideloadFlags":false}`), 0o600))
			require.NoError(t, os.WriteFile(path, []byte(tc.data), 0o600))
			require.Equal(t, tc.want, claudeManagedDirAllowsMCP(dir))
		})
	}
}

func TestPrepareLaunchClaudeManagedSettings(t *testing.T) {
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"enabled":true,"notes":true}`)
	}))
	defer receiver.Close()
	for _, tc := range []struct {
		file string
		data string
		env  []string
	}{
		{"remote-settings.json", `{"disableSideloadFlags":true}`, nil},
		{"remote-settings.json", `{"disableSideloadFlags":`, nil},
		{"state/hybrid-settings.json", `{"settings":{"disableSideloadFlags":true}}`, nil},
		{"state/hybrid-settings-custom-oauth.json", `{"settings":{"disableSideloadFlags":true}}`, []string{"CLAUDE_CODE_CUSTOM_OAUTH_URL=https://example.invalid"}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, tc.file)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(tc.data), 0o600))
			args := []string{"-p", "check fixtures"}
			env := append(tc.env, "CLAUDE_CONFIG_DIR="+dir)
			argv, child := PrepareLaunch(t.Context(), "claude-code", receiver.URL, args, append(env, ReceiverEnv+"=stale"))
			require.Equal(t, args, argv)
			require.Equal(t, env, child)
		})
	}
}

func TestPrepareLaunchPiRequiresReceiverSupport(t *testing.T) {
	for _, body := range []string{
		`{"enabled":true,"notes":true}`,
		`{"enabled":true,"notes":true,"pi":false}`,
		`{"enabled":true,"notes":true,"pi":"true"}`,
		`{"enabled":true,"notes":true,"Pi":true}`,
	} {
		t.Run(body, func(t *testing.T) {
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, body)
			}))
			defer receiver.Close()
			env := []string{ReceiverEnv + "=old", piReceiverEnv + "=old", "KEEP=yes", strings.ToLower(piReceiverEnv) + "=old"}
			argv, child := PrepareLaunch(t.Context(), "pi", receiver.URL, []string{"--print", "hi"}, env)
			require.Equal(t, []string{"--print", "hi"}, argv)
			require.Equal(t, []string{"KEEP=yes"}, child)
		})
	}
}

func TestPrepareLaunchReceiverUnavailableOrOff(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"old", 404, `{"enabled":true,"notes":true,"pi":true}`},
		{"error", 500, `{"enabled":true,"notes":true,"pi":true}`},
		{"redirect", 307, `{"enabled":true,"notes":true,"pi":true}`},
		{"off", 200, `{"enabled":false,"notes":true,"pi":true}`},
		{"missing", 200, `{"notes":true,"pi":true}`},
		{"invalid", 200, `{"enabled":true,"notes":true,"pi":true`},
		{"wrong key", 200, `{"Enabled":true,"notes":true,"pi":true}`},
		{"wrong type", 200, `{"enabled":"true","notes":true,"pi":true}`},
		{"legacy", 200, `{"enabled":true,"pi":true}`},
		{"notes off", 200, `{"enabled":true,"notes":false,"pi":true}`},
		{"wrong notes key", 200, `{"enabled":true,"Notes":true,"pi":true}`},
		{"wrong notes type", 200, `{"enabled":true,"notes":"true","pi":true}`},
		{"unexpected shape", 200, `[{"enabled":true,"notes":true,"pi":true}]`},
		{"canceled", 200, `{"enabled":true,"notes":true,"pi":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/memories:status" {
					t.Error("followed a redirect")
				}
				w.Header().Set("Location", "/other")
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer receiver.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.name == "canceled" {
				cancel()
			}
			for _, host := range []string{"claude-code", "codex", "pi"} {
				argv, env := PrepareLaunch(ctx, host, receiver.URL, []string{"check this"}, []string{ReceiverEnv + "=stale", piReceiverEnv + "=stale"})
				require.Equal(t, []string{"check this"}, argv, host)
				require.Empty(t, env, host)
			}
		})
	}
}
