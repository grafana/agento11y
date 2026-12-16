package entry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agentinstall"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/opencode"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/pi"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/launcher"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
	"github.com/grafana/agento11y/plugins/agento11y/internal/login"
	"github.com/grafana/agento11y/plugins/agento11y/internal/usagestats"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain stubs the interactive login flow for the whole test package so
// launcher dispatch tests don't accidentally drive the real huh form when
// run from a TTY. Individual tests that exercise the login path can
// override the stub via withStubLoginRun.
//
// It also points HOME/XDG_* at a throwaway dir for the whole package: run()
// applies the dotenv config via os.Setenv, which t.Setenv cannot undo, so a
// single hook or launcher dispatch test reading the developer's real
// ~/.config/agento11y/config.env would leak SIGIL_* values (e.g. guard flags)
// into every later test in the package.
//
// It clears both spellings of every alias family for the same reason, and
// isolateDotenvHome pins them per test on top of that. A developer shell that
// exports AGENTO11Y_LOCAL=true would otherwise route every launcher test into
// local mode, and the daemon those tests would start is this test binary.
func TestMain(m *testing.M) {
	loginRun = func(context.Context, login.RunOpts) (login.Result, error) {
		return login.Result{}, login.ErrNotInteractive
	}
	for _, suffix := range envconfig.AliasSuffixes {
		_ = os.Unsetenv(envconfig.PreferredKey(suffix))
		_ = os.Unsetenv(envconfig.LegacyKey(suffix))
	}
	// The alias scrub above covers AGENTO11Y_ANONYMOUS_USAGE_STATS, but
	// DO_NOT_TRACK is unbranded and the CI variables decide is_ci. Without
	// these the suite would behave differently under Actions — and a leaked
	// enabled mode would file real events from a developer laptop.
	_ = os.Unsetenv(usagestats.EnvDoNotTrack)
	for _, key := range usagestats.CIEnvVars() {
		_ = os.Unsetenv(key)
	}
	_ = os.Setenv(usagestats.EnvEndpoint, "http://127.0.0.1:0/must-not-be-reached")

	tmp, err := os.MkdirTemp("", "sigil-entry-test-home-*")
	if err != nil {
		panic(err)
	}
	// os.UserHomeDir reads USERPROFILE on Windows.
	_ = os.Setenv("HOME", tmp)
	_ = os.Setenv("USERPROFILE", tmp)
	_ = os.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	_ = os.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

// TestAliasEnvIsScrubbedForThePackage pins the TestMain guard. Launcher tests
// that do not call isolateDotenvHome run against the process environment, and a
// shell AGENTO11Y_LOCAL=true would send them into local mode, where the daemon
// they start is this test binary running the whole suite again.
func TestAliasEnvIsScrubbedForThePackage(t *testing.T) {
	for _, suffix := range envconfig.AliasSuffixes {
		for _, key := range []string{envconfig.PreferredKey(suffix), envconfig.LegacyKey(suffix)} {
			if v := strings.TrimSpace(os.Getenv(key)); v != "" {
				t.Errorf("%s = %q at test start; TestMain must clear every alias family", key, v)
			}
		}
	}
}

func TestRun_VersionFlag(t *testing.T) {
	prev := version
	version = "v0.0.1-test"
	t.Cleanup(func() { version = prev })

	for _, flag := range []string{"--version", "-version"} {
		t.Run(flag, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			withExit(t, func() {
				run([]string{flag}, strings.NewReader(""), &stdout, &stderr)
			})
			if got := strings.TrimSpace(stdout.String()); got != "v0.0.1-test" {
				t.Fatalf("stdout = %q, want %q", got, "v0.0.1-test")
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr non-empty: %q", stderr.String())
			}
		})
	}
}

func TestRun_HelpOnZeroArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run(nil, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil || stderr.Len() != 0 || !strings.Contains(stdout.String(), "Usage:") {
		t.Fatalf("exit = %v, stdout=%q stderr=%q", gotExit, stdout.String(), stderr.String())
	}
}

func TestRun_UnknownAgentExits2(t *testing.T) {
	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"bogus-agent", "hook"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit == nil || *gotExit != 2 {
		t.Fatalf("exit = %v, want 2", gotExit)
	}
	if !strings.Contains(stderr.String(), `unknown agent "bogus-agent"`) {
		t.Fatalf("stderr missing unknown-agent message: %q", stderr.String())
	}
}

func TestRun_UnknownVerbExits2(t *testing.T) {
	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"claude-code", "launch"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit == nil || *gotExit != 2 {
		t.Fatalf("exit = %v, want 2", gotExit)
	}
	if !strings.Contains(stderr.String(), `unknown verb "launch"`) {
		t.Fatalf("stderr missing unknown-verb message: %q", stderr.String())
	}
}

func TestRun_DispatchesToMatchingAgentHook(t *testing.T) {
	// Swap in a mock hook so we don't depend on real adapter behaviour.
	called := map[string]int{}
	wantAgents := []string{"claude-code", "codex", "copilot", "grok-build"}

	prev := agents
	t.Cleanup(func() { agents = prev })
	agents = map[string]agentHook{}
	for _, a := range wantAgents {
		name := a
		agents[name] = func(_ context.Context, _ io.Reader, _ io.Writer, _ *log.Logger) error {
			called[name]++
			return nil
		}
	}

	for _, a := range wantAgents {
		var stdout, stderr bytes.Buffer
		withExit(t, func() {
			run([]string{a, "hook"}, strings.NewReader(`{}`), &stdout, &stderr)
		})
		if called[a] != 1 {
			t.Errorf("agent %q called %d times, want 1", a, called[a])
		}
		if stderr.Len() != 0 {
			t.Errorf("stderr non-empty for %q: %q", a, stderr.String())
		}
	}

	// cursor is the name every hooks.json entry agento11y wrote still calls.
	var stdout, stderr bytes.Buffer
	withExit(t, func() {
		run([]string{"cursor", "hook"}, strings.NewReader(`{}`), &stdout, &stderr)
	})
	if called["grok-build"] != 2 {
		t.Errorf("cursor alias: grok-build called %d times, want 2", called["grok-build"])
	}
}

// TestRun_DotenvSIGILDebugEnablesLogging guards the ordering invariant in
// run(): dotenv.ApplyEnv must run before cli.InitLogger so SIGIL_DEBUG=true
// set only in the dotenv config still routes the logger to the per-app log
// file. Cursor and Codex headless launch hooks under a stripped environment
// where the dotenv is the only source of SIGIL_DEBUG. Runs against both the
// preferred agento11y config dir and the legacy sigil fallback.
func TestRun_DotenvSIGILDebugEnablesLogging(t *testing.T) {
	for _, app := range []string{"agento11y", "sigil"} {
		t.Run(app, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
			// ApplyEnv materializes the winner under both spellings via
			// os.Setenv, so pin both blank to keep the subtests hermetic.
			t.Setenv("SIGIL_DEBUG", "")
			t.Setenv("AGENTO11Y_DEBUG", "")

			cfgDir := filepath.Join(dir, "config", app)
			if err := os.MkdirAll(cfgDir, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(cfgDir, "config.env"), []byte("SIGIL_DEBUG=true\n"), 0o600); err != nil {
				t.Fatalf("write dotenv: %v", err)
			}

			prev := agents
			t.Cleanup(func() { agents = prev })
			agents = map[string]agentHook{
				"claude-code": func(_ context.Context, _ io.Reader, _ io.Writer, logger *log.Logger) error {
					logger.Print("hook ran")
					return nil
				},
			}

			var stdout, stderr bytes.Buffer
			withExit(t, func() {
				run([]string{"claude-code", "hook"}, strings.NewReader(`{}`), &stdout, &stderr)
			})

			logPath := filepath.Join(dir, "state", "agento11y", "logs", "agento11y.log")
			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatalf("debug log not created at %s: %v", logPath, err)
			}
			if !strings.Contains(string(data), "hook ran") {
				t.Fatalf("debug log missing expected line; got %q", data)
			}
		})
	}
}

func TestRun_HookLocalRewritesEndpoint(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(t *testing.T)
		startErr    error
		wantStart   bool
		wantRewrite bool
	}{
		{
			name: "shell LOCAL rewrites cloud endpoint",
			setup: func(t *testing.T) {
				t.Setenv("AGENTO11Y_LOCAL", "true")
			},
			wantStart:   true,
			wantRewrite: true,
		},
		{
			name: "config.env LOCAL rewrites cloud endpoint",
			setup: func(t *testing.T) {
				cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agento11y")
				if err := os.MkdirAll(cfgDir, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(filepath.Join(cfgDir, "config.env"), []byte("AGENTO11Y_LOCAL=true\n"), 0o600); err != nil {
					t.Fatalf("write dotenv: %v", err)
				}
			},
			wantStart:   true,
			wantRewrite: true,
		},
		{
			name: "LOCAL off leaves cloud endpoint",
			setup: func(t *testing.T) {
				t.Setenv("AGENTO11Y_LOCAL", "false")
			},
		},
		{
			name: "daemon start failure still points at loopback",
			setup: func(t *testing.T) {
				t.Setenv("AGENTO11Y_LOCAL", "true")
			},
			startErr:    errors.New("bind failed"),
			wantStart:   true,
			wantRewrite: true,
		},
		{
			name:        "LOCAL unset rewrites cloud endpoint, local mode being on by default",
			setup:       func(*testing.T) {},
			wantStart:   true,
			wantRewrite: true,
		},
		{
			// Nobody asked to keep these turns off Cloud, so a receiver that
			// cannot start must not lose them.
			name:      "LOCAL unset and a daemon start failure keeps the cloud endpoint",
			setup:     func(*testing.T) {},
			startErr:  errors.New("bind failed"),
			wantStart: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resetLocalHookStartFailureForTest()
			isolateDotenvHome(t)
			t.Setenv("AGENTO11Y_ENDPOINT", "https://cloud.example.test")
			t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.test")
			t.Setenv("AGENTO11Y_CONTENT_CAPTURE_MODE", "metadata_only")
			t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "metadata_only")
			tc.setup(t)

			startCalls := 0
			restore := local.SetStartDaemonForTesting(func(_ context.Context, _ string, _ *log.Logger) (*local.Status, error) {
				startCalls++
				if tc.startErr != nil {
					return nil, tc.startErr
				}
				return &local.Status{PID: os.Getpid(), Port: 8765, Endpoint: "http://127.0.0.1:8765", StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}, nil
			})
			t.Cleanup(restore)

			var gotEndpoint, gotCapture string
			prev := agents
			t.Cleanup(func() { agents = prev })
			agents = map[string]agentHook{
				"grok-build": func(_ context.Context, _ io.Reader, _ io.Writer, _ *log.Logger) error {
					gotEndpoint = os.Getenv("AGENTO11Y_ENDPOINT")
					gotCapture = os.Getenv("AGENTO11Y_CONTENT_CAPTURE_MODE")
					return nil
				},
			}

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run([]string{"cursor", "hook"}, strings.NewReader(`{}`), &stdout, &stderr)
			})
			if gotExit != nil {
				t.Fatalf("exit code = %d, want no exit", *gotExit)
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want empty (no local-mode banner on hooks)", stderr.String())
			}
			if (startCalls > 0) != tc.wantStart {
				t.Fatalf("daemon starts = %d, wantStart %v", startCalls, tc.wantStart)
			}
			if tc.wantRewrite {
				if gotEndpoint != "http://127.0.0.1:8765" {
					t.Fatalf("ENDPOINT = %q, want local receiver", gotEndpoint)
				}
				if gotCapture != "full" {
					t.Fatalf("CONTENT_CAPTURE_MODE = %q, want full", gotCapture)
				}
				return
			}
			if gotEndpoint != "https://cloud.example.test" {
				t.Fatalf("ENDPOINT = %q, want cloud", gotEndpoint)
			}
			if gotCapture != "metadata_only" {
				t.Fatalf("CONTENT_CAPTURE_MODE = %q, want metadata_only", gotCapture)
			}
		})
	}
}

func TestRun_HookLocalSkipsStartAfterFailure(t *testing.T) {
	resetLocalHookStartFailureForTest()
	isolateDotenvHome(t)
	t.Setenv("AGENTO11Y_LOCAL", "true")
	t.Setenv("AGENTO11Y_ENDPOINT", "https://cloud.example.test")
	t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.test")

	startCalls := 0
	restore := local.SetStartDaemonForTesting(func(_ context.Context, _ string, _ *log.Logger) (*local.Status, error) {
		startCalls++
		return nil, errors.New("bind failed")
	})
	t.Cleanup(restore)

	prev := agents
	t.Cleanup(func() { agents = prev })
	agents = map[string]agentHook{
		"grok-build": func(_ context.Context, _ io.Reader, _ io.Writer, _ *log.Logger) error { return nil },
	}

	runHook := func() {
		var stdout, stderr bytes.Buffer
		gotExit := withExit(t, func() {
			run([]string{"cursor", "hook"}, strings.NewReader(`{}`), &stdout, &stderr)
		})
		if gotExit != nil {
			t.Fatalf("exit code = %d, want no exit", *gotExit)
		}
	}

	runHook()
	if startCalls != 1 {
		t.Fatalf("first hook start calls = %d, want 1", startCalls)
	}
	runHook()
	if startCalls != 1 {
		t.Fatalf("second hook start calls = %d, want 1 (in-process short-circuit)", startCalls)
	}

	// A later hook process only has the stamp file, not the in-memory flag.
	resetLocalHookStartFailureForTest()
	runHook()
	if startCalls != 1 {
		t.Fatalf("third hook start calls = %d, want 1 (stamp-file short-circuit)", startCalls)
	}
	if os.Getenv("AGENTO11Y_ENDPOINT") != "http://127.0.0.1:8765" {
		t.Fatalf("ENDPOINT = %q, want loopback fallback", os.Getenv("AGENTO11Y_ENDPOINT"))
	}
}

func TestRun_HookLocalUnsupportedKeepsCloudEndpoint(t *testing.T) {
	resetLocalHookStartFailureForTest()
	isolateDotenvHome(t)
	t.Setenv("AGENTO11Y_LOCAL", "true")
	t.Setenv("AGENTO11Y_ENDPOINT", "https://cloud.example.test")
	t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.test")
	t.Setenv("AGENTO11Y_CONTENT_CAPTURE_MODE", "metadata_only")

	prevSupported := hookLocalReceiverSupported
	hookLocalReceiverSupported = func() bool { return false }
	t.Cleanup(func() { hookLocalReceiverSupported = prevSupported })

	startCalls := 0
	restore := local.SetStartDaemonForTesting(func(_ context.Context, _ string, _ *log.Logger) (*local.Status, error) {
		startCalls++
		return nil, errors.New("should not start")
	})
	t.Cleanup(restore)

	prev := agents
	t.Cleanup(func() { agents = prev })
	agents = map[string]agentHook{
		"grok-build": func(_ context.Context, _ io.Reader, _ io.Writer, _ *log.Logger) error { return nil },
	}

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"cursor", "hook"}, strings.NewReader(`{}`), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("exit code = %d, want no exit", *gotExit)
	}
	if startCalls != 0 {
		t.Fatalf("start calls = %d, want 0", startCalls)
	}
	if os.Getenv("AGENTO11Y_ENDPOINT") != "https://cloud.example.test" {
		t.Fatalf("ENDPOINT = %q, want cloud", os.Getenv("AGENTO11Y_ENDPOINT"))
	}
	if os.Getenv("AGENTO11Y_CONTENT_CAPTURE_MODE") != "metadata_only" {
		t.Fatalf("CONTENT_CAPTURE_MODE = %q, want metadata_only", os.Getenv("AGENTO11Y_CONTENT_CAPTURE_MODE"))
	}
}

func TestRun_HookErrorIsSwallowedAfterDispatch(t *testing.T) {
	prev := agents
	t.Cleanup(func() { agents = prev })
	agents = map[string]agentHook{
		"claude-code": func(_ context.Context, _ io.Reader, _ io.Writer, _ *log.Logger) error {
			return errors.New("synthetic failure")
		},
	}

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"claude-code", "hook"}, strings.NewReader(`{}`), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("exit code = %d, want no exit", *gotExit)
	}
}

// TestRun_LauncherDispatch covers argv parsing for both agent launchers.
// pi and claude share the same flag-parsing path, so each row pins both
// agents to the same behaviour (separator handling, exit codes, stderr
// hints). When launcherErr is non-nil the stub returns it after being
// called, which exercises the "sigil: ..." error-formatting path.
func TestRun_LauncherDispatch(t *testing.T) {
	boom := errors.New("boom")
	exitPtr := func(c int) *int { return &c }
	stringPtr := func(s string) *string { return &s }

	cases := []struct {
		name               string
		agent              string
		argv               []string // appended after the agent name
		launcherErr        error
		wantCalled         int
		wantArgs           []string // ignored when wantCalled == 0
		wantExit           *int     // nil → run must not call exit
		wantStderrContains string
		wantStderrPrefix   string
		wantStderr         *string

		// Every row installs an opencode preflight that records its calls and
		// returns preflightErr, or else a launch marked preflightDirect. Rows
		// for other launchers pin that it never runs for them.
		preflightErr    error
		preflightDirect bool
		env             map[string]string
		wantPreflight   []string // forwarded args the preflight saw; nil = not asserted
		// wantEvents is the order of "preflight", "login", "receiver", and
		// "launch"; nil = not asserted.
		wantEvents       []string
		wantLocalEnv     bool // the launcher received a local environment
		wantStderrAbsent string
	}{
		{name: "pi bare", agent: "pi", wantCalled: 1},
		{name: "pi wrapper help", agent: "pi", argv: []string{"--help"}},
		{name: "pi forwards host help", agent: "pi", argv: []string{"--", "--help", "-h", "--tag", "literal"}, wantCalled: 1, wantArgs: []string{"--help", "-h", "--tag", "literal"}},
		{name: "pi separator only", agent: "pi", argv: []string{"--"}, wantCalled: 1},
		{name: "pi forwards args after separator", agent: "pi", argv: []string{"--", "--print", "hi"}, wantCalled: 1, wantArgs: []string{"--print", "hi"}},
		{name: "pi missing separator exits 2", agent: "pi", argv: []string{"--print", "hi"}, wantExit: exitPtr(2), wantStderrContains: "use `agento11y pi -- <args>`"},
		{name: "pi unknown options before separator exits 2", agent: "pi", argv: []string{"--debug", "--", "x"}, wantExit: exitPtr(2), wantStderrContains: "unknown options before `--`: [--debug]"},
		{name: "pi launcher error exits 1", agent: "pi", argv: []string{"--"}, launcherErr: boom, wantCalled: 1, wantExit: exitPtr(1), wantStderrPrefix: "agento11y:"},

		{name: "claude bare", agent: "claude", wantCalled: 1},
		{name: "claude separator only", agent: "claude", argv: []string{"--"}, wantCalled: 1},
		{name: "claude forwards args after separator", agent: "claude", argv: []string{"--", "--resume", "abc"}, wantCalled: 1, wantArgs: []string{"--resume", "abc"}},
		{name: "claude missing separator exits 2", agent: "claude", argv: []string{"foo"}, wantExit: exitPtr(2), wantStderrContains: "use `agento11y claude -- <args>`"},
		{name: "claude unknown options before separator exits 2", agent: "claude", argv: []string{"--foo", "--", "args"}, wantExit: exitPtr(2), wantStderrContains: "unknown options before `--`: [--foo]"},
		{name: "claude launcher error exits 1", agent: "claude", argv: []string{"--"}, launcherErr: boom, wantCalled: 1, wantExit: exitPtr(1), wantStderrPrefix: "agento11y:"},
		{name: "claude child exit is propagated", agent: "claude", argv: []string{"--"}, launcherErr: &launcher.ExitError{Code: 42}, wantCalled: 1, wantExit: exitPtr(42), wantStderr: stringPtr("")},
		// A child's exit 2 is the agent's own status, not a wrapper usage error.
		{name: "claude wrapped child exit 2 prints nothing", agent: "claude", argv: []string{"--"}, launcherErr: fmt.Errorf("exec claude: %w", &launcher.ExitError{Code: 2}), wantCalled: 1, wantExit: exitPtr(2), wantStderr: stringPtr("")},

		{name: "opencode bare", agent: "opencode", wantCalled: 1},
		{name: "opencode separator only", agent: "opencode", argv: []string{"--"}, wantCalled: 1},
		{name: "opencode forwards args after separator", agent: "opencode", argv: []string{"--", "run", "say hi"}, wantCalled: 1, wantArgs: []string{"run", "say hi"}},
		{name: "opencode missing separator exits 2", agent: "opencode", argv: []string{"run", "hi"}, wantExit: exitPtr(2), wantStderrContains: "use `agento11y opencode -- <args>`"},
		{name: "opencode unknown options before separator exits 2", agent: "opencode", argv: []string{"--debug", "--", "x"}, wantExit: exitPtr(2), wantStderrContains: "unknown options before `--`: [--debug]"},
		{name: "opencode launcher error exits 1", agent: "opencode", argv: []string{"--"}, launcherErr: boom, wantCalled: 1, wantExit: exitPtr(1), wantStderrPrefix: "agento11y:"},
		{name: "opencode child exit is propagated", agent: "opencode", argv: []string{"--"}, launcherErr: &launcher.ExitError{Code: 3}, wantCalled: 1, wantExit: exitPtr(3), wantStderr: stringPtr("")},

		// The opencode preflight runs before any launcher-side setup.
		{
			name:          "opencode preflight runs before login",
			agent:         "opencode",
			argv:          []string{"--tag", "team=obs", "--", "run", "hi"},
			wantCalled:    1,
			wantArgs:      []string{"run", "hi"},
			wantPreflight: []string{"run", "hi"},
			wantEvents:    []string{"preflight", "login", "launch"},
		},
		{
			name:          "opencode preflight runs before the local receiver",
			agent:         "opencode",
			argv:          []string{"--local"},
			wantExit:      exitPtr(1),
			wantPreflight: []string{},
			wantEvents:    []string{"preflight", "receiver"},
		},
		{
			name:               "opencode unsupported host exits 1 before login",
			agent:              "opencode",
			argv:               []string{"--tag", "team=obs", "--", "run"},
			preflightErr:       errors.New("OpenCode 2.0.10 is older than 2.0.22"),
			wantExit:           exitPtr(1),
			wantEvents:         []string{"preflight"},
			wantStderrPrefix:   "agento11y: OpenCode 2.0.10 is older than 2.0.22",
			wantStderrAbsent:   "Usage",
			wantStderrContains: "2.0.22",
		},
		{
			name:         "opencode unsupported host exits 1 before the flag-driven receiver",
			agent:        "opencode",
			argv:         []string{"--local"},
			preflightErr: errors.New("cannot tell which OpenCode release is installed"),
			wantExit:     exitPtr(1),
			wantEvents:   []string{"preflight"},
		},
		{
			name:         "opencode unsupported host exits 1 before the env-driven receiver",
			agent:        "opencode",
			env:          map[string]string{"AGENTO11Y_LOCAL": "true"},
			preflightErr: errors.New("cannot tell which OpenCode release is installed"),
			wantExit:     exitPtr(1),
			wantEvents:   []string{"preflight"},
		},
		{
			name:               "opencode refused args are a usage error",
			agent:              "opencode",
			argv:               []string{"--local", "--", "run", "--server", "http://x"},
			preflightErr:       &opencode.ArgumentError{Reason: "--server would attach the session to another server"},
			wantExit:           exitPtr(2),
			wantPreflight:      []string{"run", "--server", "http://x"},
			wantEvents:         []string{"preflight"},
			wantStderrContains: "--server would attach the session to another server",
		},
		{
			name:               "opencode wrapper misuse is reported before the preflight",
			agent:              "opencode",
			argv:               []string{"--local", "run"},
			wantExit:           exitPtr(2),
			wantEvents:         []string{},
			wantStderrContains: "use `agento11y opencode -- <args>`",
		},
		{
			name:            "opencode maintenance skips login",
			agent:           "opencode",
			argv:            []string{"--", "plugin", "list"},
			preflightDirect: true,
			wantCalled:      1,
			wantArgs:        []string{"plugin", "list"},
			wantEvents:      []string{"preflight", "launch"},
			wantStderr:      stringPtr(""),
		},
		{
			name:               "opencode maintenance skips the flag-driven receiver",
			agent:              "opencode",
			argv:               []string{"--local", "--tag", "a=b", "--", "--version"},
			preflightDirect:    true,
			wantCalled:         1,
			wantArgs:           []string{"--version"},
			wantEvents:         []string{"preflight", "launch"},
			wantStderrContains: "--local and --tag only apply to opencode sessions",
		},
		{
			name:            "opencode maintenance skips the env-driven receiver",
			agent:           "opencode",
			env:             map[string]string{"AGENTO11Y_LOCAL": "true"},
			argv:            []string{"--", "serve"},
			preflightDirect: true,
			wantCalled:      1,
			wantArgs:        []string{"serve"},
			wantEvents:      []string{"preflight", "launch"},
			wantStderr:      stringPtr(""),
		},
		{
			name:            "opencode maintenance child exit is propagated",
			agent:           "opencode",
			argv:            []string{"--", "plugin", "update"},
			preflightDirect: true,
			launcherErr:     &launcher.ExitError{Code: 4},
			wantCalled:      1,
			wantArgs:        []string{"plugin", "update"},
			wantExit:        exitPtr(4),
			wantStderr:      stringPtr(""),
		},

		// The other launchers keep their order: setup, then the launcher, with
		// no preflight.
		{name: "claude has no preflight", agent: "claude", argv: []string{"--", "--version"}, wantCalled: 1, wantArgs: []string{"--version"}, wantEvents: []string{"login", "launch"}},
		{name: "pi has no preflight", agent: "pi", argv: []string{"--", "--help"}, wantCalled: 1, wantArgs: []string{"--help"}, wantEvents: []string{"login", "launch"}},
		{name: "codex has no preflight", agent: "codex", argv: []string{"--"}, wantCalled: 1, wantEvents: []string{"login", "launch"}},
		{name: "copilot starts the receiver without a preflight", agent: "copilot", argv: []string{"--local"}, wantExit: exitPtr(1), wantEvents: []string{"receiver"}},
		{name: "vibe error exits 1 without a preflight", agent: "vibe", argv: []string{"--"}, launcherErr: boom, wantCalled: 1, wantExit: exitPtr(1), wantEvents: []string{"login", "launch"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			// Dispatch is the subject here, so the baseline is a Cloud launch.
			// Local mode on by default is covered by
			// TestRun_LauncherDefaultLocalAsksFirst.
			t.Setenv("AGENTO11Y_LOCAL", "false")
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			events := []string{}
			withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
				events = append(events, "login")
				return login.Result{}, login.ErrNotInteractive
			})
			t.Cleanup(local.SetStartDaemonForTesting(func(context.Context, string, *log.Logger) (*local.Status, error) {
				events = append(events, "receiver")
				return nil, errors.New("receiver stub")
			}))

			var gotArgs []string
			var gotEnv *local.LaunchEnv
			called := 0
			launch := func(_ context.Context, args []string, env *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
				called++
				events = append(events, "launch")
				gotArgs = append([]string{}, args...)
				gotEnv = env
				return tc.launcherErr
			}
			withStubLauncher(t, tc.agent, launch)
			var preflightArgs []string
			preflightCalls := 0
			withStubPreflights(t, map[string]launcherPreflight{
				"opencode": func(_ context.Context, forwarded []string) (preparedLaunch, error) {
					preflightCalls++
					events = append(events, "preflight")
					preflightArgs = append([]string{}, forwarded...)
					if tc.preflightErr != nil {
						return preparedLaunch{}, tc.preflightErr
					}
					return preparedLaunch{launch: launch, direct: tc.preflightDirect}, nil
				},
			})

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(append([]string{tc.agent}, tc.argv...), strings.NewReader(""), &stdout, &stderr)
			})
			if tc.agent != "opencode" {
				assert.Zero(t, preflightCalls, "the opencode preflight must not run for %s", tc.agent)
			}
			if tc.wantPreflight != nil {
				assert.Equal(t, tc.wantPreflight, append([]string{}, preflightArgs...))
			}
			if tc.wantEvents != nil {
				assert.Equal(t, tc.wantEvents, events)
			}
			if tc.wantCalled > 0 {
				assert.Equal(t, tc.wantLocalEnv, gotEnv != nil, "local environment")
			}
			if tc.wantStderrAbsent != "" {
				assert.NotContains(t, stderr.String(), tc.wantStderrAbsent)
			}

			switch {
			case tc.wantExit == nil && gotExit != nil:
				t.Fatalf("exit = %d, want no exit (stderr=%q)", *gotExit, stderr.String())
			case tc.wantExit != nil && (gotExit == nil || *gotExit != *tc.wantExit):
				t.Fatalf("exit = %v, want %d (stderr=%q)", gotExit, *tc.wantExit, stderr.String())
			}
			if called != tc.wantCalled {
				t.Fatalf("launcher called %d times, want %d", called, tc.wantCalled)
			}
			if tc.wantCalled > 0 {
				if tc.wantArgs == nil {
					if len(gotArgs) != 0 {
						t.Fatalf("launcher args = %v, want empty", gotArgs)
					}
				} else if !reflect.DeepEqual(gotArgs, tc.wantArgs) {
					t.Fatalf("launcher args = %v, want %v", gotArgs, tc.wantArgs)
				}
			}
			if tc.wantStderrContains != "" && !strings.Contains(stderr.String(), tc.wantStderrContains) {
				t.Fatalf("stderr missing %q: %q", tc.wantStderrContains, stderr.String())
			}
			if tc.wantStderrPrefix != "" && !strings.HasPrefix(stderr.String(), tc.wantStderrPrefix) {
				t.Fatalf("stderr does not start with %q: %q", tc.wantStderrPrefix, stderr.String())
			}
			if tc.wantStderr != nil && stderr.String() != *tc.wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr.String(), *tc.wantStderr)
			}
		})
	}
}

// `codex` is registered in both `agents` and `launchers`. The dispatcher
// must prefer the hook branch when the second arg is the literal verb
// `hook` so plugins/codex/hooks/hooks.json (which invokes `<binary> codex hook`)
// keeps working after the launcher was added.
func TestRun_CodexHookDispatchesEvenWithLauncher(t *testing.T) {
	hookCalls := 0
	prevAgents := agents
	t.Cleanup(func() { agents = prevAgents })
	agents = map[string]agentHook{
		"codex": func(_ context.Context, _ io.Reader, _ io.Writer, _ *log.Logger) error {
			hookCalls++
			return nil
		},
	}
	withStubLauncher(t, "codex", func(_ context.Context, _ []string, _ *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
		t.Fatal("launcher must not be called for `sigil codex hook`")
		return nil
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"codex", "hook"}, strings.NewReader(`{}`), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("exit = %v, want no exit", gotExit)
	}
	if hookCalls != 1 {
		t.Fatalf("hook called %d times, want 1", hookCalls)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr non-empty: %q", stderr.String())
	}
}

func TestRun_CodexLauncherBare(t *testing.T) {
	var got []string
	called := 0
	withStubLauncher(t, "codex", func(_ context.Context, args []string, _ *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
		called++
		got = append([]string{}, args...)
		return nil
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"codex"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("exit code = %d, want no exit", *gotExit)
	}
	if called != 1 {
		t.Fatalf("launcher called %d times, want 1", called)
	}
	if len(got) != 0 {
		t.Fatalf("launcher args = %v, want empty", got)
	}
}

func TestRun_CodexLauncherForwardsArgs(t *testing.T) {
	var got []string
	withStubLauncher(t, "codex", func(_ context.Context, args []string, _ *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
		got = append([]string{}, args...)
		return nil
	})

	var stdout, stderr bytes.Buffer
	withExit(t, func() {
		run([]string{"codex", "--", "exec", "prompt"}, strings.NewReader(""), &stdout, &stderr)
	})
	if !reflect.DeepEqual(got, []string{"exec", "prompt"}) {
		t.Fatalf("launcher args = %v, want [exec prompt]", got)
	}
}

func TestRun_CodexLauncherMissingSeparatorExits2(t *testing.T) {
	withStubLauncher(t, "codex", func(_ context.Context, _ []string, _ *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
		t.Fatal("launcher must not be called when separator is missing")
		return nil
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"codex", "foo"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit == nil || *gotExit != 2 {
		t.Fatalf("exit = %v, want 2", gotExit)
	}
	if !strings.Contains(stderr.String(), "use `agento11y codex -- <args>`") {
		t.Fatalf("stderr missing forward-args hint: %q", stderr.String())
	}
}

func TestRun_CodexLauncherErrorExits1(t *testing.T) {
	withStubLauncher(t, "codex", func(_ context.Context, _ []string, _ *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
		return errors.New("boom")
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"codex", "--"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit == nil || *gotExit != 1 {
		t.Fatalf("exit = %v, want 1", gotExit)
	}
	if !strings.HasPrefix(stderr.String(), "agento11y:") {
		t.Fatalf("stderr does not start with agento11y: %q", stderr.String())
	}
}

// `sigil cursor install`/`uninstall`, and the same verbs under the
// grok-build alias, must dispatch to the installer before
// the generic non-`hook` verb rejection, while `sigil cursor hook` still
// reaches the hook handler and an unknown cursor verb still exits 2. Each
// row stubs all three seams with counters so the want* fields pin both the
// branch that fired and the ones that must stay untouched.
func TestRun_CursorInstallDispatch(t *testing.T) {
	exitPtr := func(c int) *int { return &c }

	cases := []struct {
		name               string
		verb               string
		installErr         error
		wantInstall        int
		wantUninstall      int
		wantHook           int
		wantExit           *int // nil → run must not call exit
		wantStderrContains string
	}{
		{name: "install dispatches to seam", verb: "install", wantInstall: 1},
		{name: "uninstall dispatches to seam", verb: "uninstall", wantUninstall: 1},
		{name: "hook verb still dispatches to handler", verb: "hook", wantHook: 1},
		{name: "unknown verb exits 2", verb: "bogus", wantExit: exitPtr(2), wantStderrContains: `unknown {cmd} verb "bogus"`},
		{name: "install error exits 1", verb: "install", installErr: errors.New("boom"), wantInstall: 1, wantExit: exitPtr(1), wantStderrContains: "agento11y: boom"},
	}

	for _, command := range []string{"cursor", "grok-build"} {
		for _, tc := range cases {
			t.Run(command+"/"+tc.name, func(t *testing.T) {
				isolateDotenvHome(t)
				// Credentials present so install does not chain the login prompt.
				t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.com")
				t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
				t.Setenv("SIGIL_AUTH_TOKEN", "token")

				install, uninstall, hook := 0, 0, 0
				withStubCursorInstall(t, func(_, _ io.Writer, _ *log.Logger) error {
					install++
					return tc.installErr
				})
				withStubCursorUninstall(t, func(io.Writer, io.Writer, *log.Logger) error {
					uninstall++
					return nil
				})
				prev := agents
				t.Cleanup(func() { agents = prev })
				agents = map[string]agentHook{
					"grok-build": func(context.Context, io.Reader, io.Writer, *log.Logger) error {
						hook++
						return nil
					},
				}

				var stdout, stderr bytes.Buffer
				gotExit := withExit(t, func() {
					run([]string{command, tc.verb}, strings.NewReader(`{}`), &stdout, &stderr)
				})

				switch {
				case tc.wantExit == nil && gotExit != nil:
					t.Fatalf("exit = %d, want no exit (stderr=%q)", *gotExit, stderr.String())
				case tc.wantExit != nil && (gotExit == nil || *gotExit != *tc.wantExit):
					t.Fatalf("exit = %v, want %d (stderr=%q)", gotExit, *tc.wantExit, stderr.String())
				}
				assert.Equal(t, tc.wantInstall, install, "install calls")
				assert.Equal(t, tc.wantUninstall, uninstall, "uninstall calls")
				assert.Equal(t, tc.wantHook, hook, "hook calls")
				if tc.wantStderrContains != "" {
					assert.Contains(t, stderr.String(), strings.ReplaceAll(tc.wantStderrContains, "{cmd}", command))
				}
			})
		}
	}
}

// Installation readiness follows the effective transport, not API credentials.
func TestRun_CursorInstallLoginChain(t *testing.T) {
	cases := []struct {
		name                 string
		protocol             string
		collector            string
		rawCollector         string
		creds                bool
		local                bool
		invalidLocal         bool
		result               login.Result
		loginErr             error
		wantLoginCalls       int
		wantOfferLocal       bool
		wantOfferLocalDaemon bool
		wantStderr           string
	}{
		{
			name:                 "chains login when credentials missing",
			loginErr:             login.ErrNotInteractive,
			wantLoginCalls:       1,
			wantOfferLocal:       true,
			wantOfferLocalDaemon: true,
		},
		{name: "API-only config offers default OTel setup", creds: true, loginErr: login.ErrNotInteractive, wantLoginCalls: 1, wantOfferLocal: true, wantOfferLocalDaemon: true},
		{name: "explicit HTTP credentials ready", protocol: "http", creds: true},
		{name: "legacy grpc compatibility ready", protocol: "grpc", creds: true},
		{name: "none compatibility ready", protocol: "none", creds: true},
		{name: "OTLP-only default ready", collector: "http://127.0.0.1:4318"},
		{name: "explicit OTel ready", protocol: "otel", collector: "http://127.0.0.1:4318"},
		{name: "shell OTEL_EXPORTER_OTLP_ENDPOINT still offers setup", rawCollector: "http://127.0.0.1:4318", loginErr: login.ErrNotInteractive, wantLoginCalls: 1, wantOfferLocal: true, wantOfferLocalDaemon: true},
		{name: "cancelled OTel setup preserves install", creds: true, loginErr: login.ErrAborted, wantLoginCalls: 1, wantOfferLocal: true, wantOfferLocalDaemon: true, wantStderr: "setup aborted"},
		{name: "skips login when local mode is persisted", local: true},
		{
			name:                 "invalid local value still offers destination",
			invalidLocal:         true,
			loginErr:             login.ErrNotInteractive,
			wantLoginCalls:       1,
			wantOfferLocal:       true,
			wantOfferLocalDaemon: true,
		},
		{
			name:                 "local-only result enables local hook capture",
			result:               login.Result{LocalMode: true, UsesLocalDaemon: true},
			wantLoginCalls:       1,
			wantOfferLocal:       true,
			wantOfferLocalDaemon: true,
			wantStderr:           "Grok Build hook now captures sessions locally",
		},
		{
			name:                 "local daemon result names Cloud forwarding",
			result:               login.Result{UsesLocalDaemon: true},
			wantLoginCalls:       1,
			wantOfferLocal:       true,
			wantOfferLocalDaemon: true,
			wantStderr:           "captures sessions locally and forwards them to Grafana Cloud",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tc.rawCollector)
			t.Setenv("AGENTO11Y_PROTOCOL", tc.protocol)
			t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", tc.collector)
			if tc.local {
				t.Setenv("AGENTO11Y_LOCAL", "true")
			}
			if tc.invalidLocal {
				t.Setenv("AGENTO11Y_LOCAL", "maybe")
			}
			if tc.creds {
				t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.com")
				t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
				t.Setenv("SIGIL_AUTH_TOKEN", "token")
			} else {
				t.Setenv("SIGIL_ENDPOINT", "")
				t.Setenv("SIGIL_AUTH_TENANT_ID", "")
				t.Setenv("SIGIL_AUTH_TOKEN", "")
			}

			withStubCursorInstall(t, func(io.Writer, io.Writer, *log.Logger) error { return nil })
			loginCalls := 0
			offerLocal := false
			offerLocalDaemon := false
			withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
				loginCalls++
				offerLocal = opts.OfferLocal
				offerLocalDaemon = opts.OfferLocalDaemon
				return tc.result, tc.loginErr
			})

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run([]string{"cursor", "install"}, strings.NewReader(""), &stdout, &stderr)
			})
			require.Nil(t, gotExit, "stderr=%q", stderr.String())
			assert.Equal(t, tc.wantLoginCalls, loginCalls)
			assert.Equal(t, tc.wantOfferLocal, offerLocal)
			assert.Equal(t, tc.wantOfferLocalDaemon, offerLocalDaemon)
			if tc.wantStderr != "" {
				assert.Contains(t, stderr.String(), tc.wantStderr)
			}
		})
	}
}

// withStubCursorInstall / withStubCursorUninstall replace the cursor install
// seams so dispatch can be asserted without touching ~/.cursor/hooks.json.
func withStubCursorInstall(t *testing.T, fn func(io.Writer, io.Writer, *log.Logger) error) {
	t.Helper()
	prev := cursorInstall
	t.Cleanup(func() { cursorInstall = prev })
	cursorInstall = fn
}

func withStubCursorUninstall(t *testing.T, fn func(io.Writer, io.Writer, *log.Logger) error) {
	t.Helper()
	prev := cursorUninstall
	t.Cleanup(func() { cursorUninstall = prev })
	cursorUninstall = fn
}

func withStubClaudeInstall(t *testing.T, fn func(context.Context, io.Writer) (bool, error)) {
	t.Helper()
	prev := claudeInstall
	t.Cleanup(func() { claudeInstall = prev })
	claudeInstall = fn
}

func withStubRegisteredInstallers(t *testing.T, specs []agentinstall.Spec) {
	t.Helper()
	prev := registeredInstallers
	t.Cleanup(func() { registeredInstallers = prev })
	registeredInstallers = func() []agentinstall.Spec { return specs }
}

func TestRegisteredInstallersIncludeExistingManagedInstallers(t *testing.T) {
	names := make([]string, 0)
	for _, spec := range registeredInstallers() {
		names = append(names, spec.Name)
	}
	assert.Contains(t, names, "claude")
	assert.Contains(t, names, "copilot")
	assert.Contains(t, names, "grok-build")
	assert.Contains(t, names, "opencode")
	assert.Contains(t, names, "pi")
}

func withStubCopilotInstall(t *testing.T, fn func() (bool, error)) {
	t.Helper()
	prev := copilotInstall
	t.Cleanup(func() { copilotInstall = prev })
	copilotInstall = fn
}

func withStubOpenCodeInstall(t *testing.T, fn func(context.Context, io.Writer, *log.Logger) (bool, error)) {
	t.Helper()
	prev := opencodeInstall
	t.Cleanup(func() { opencodeInstall = prev })
	opencodeInstall = fn
}

func withStubPiInstall(t *testing.T, fn func(context.Context, io.Writer, *log.Logger) (bool, error)) {
	t.Helper()
	prev := piInstall
	t.Cleanup(func() { piInstall = prev })
	piInstall = fn
}

func TestRun_ClaudeInstallJSON(t *testing.T) {
	withStubClaudeInstall(t, func(context.Context, io.Writer) (bool, error) { return true, nil })

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"claude", "install", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	require.Nil(t, gotExit, "stderr=%q", stderr.String())
	require.Empty(t, stderr.String())

	var result agentInstallResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result), "stdout=%q", stdout.String())
	assert.Equal(t, agentInstallResult{Agent: "claude", Status: "installed"}, result)
}

func TestRun_ClaudeInstallReportsMissingHost(t *testing.T) {
	withStubClaudeInstall(t, func(context.Context, io.Writer) (bool, error) {
		return false, claudecode.ErrCLINotFound
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"claude", "install", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	require.Nil(t, gotExit, "stderr=%q", stderr.String())

	var result agentInstallResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result), "stdout=%q", stdout.String())
	assert.Equal(t, agentInstallResult{Agent: "claude", Status: "missing_host"}, result)
}

func TestRun_AgentInstallsOutput(t *testing.T) {
	exitPtr := func(code int) *int { return &code }
	type testCase struct {
		agent      string
		stub       func(t *testing.T)
		want       agentInstallResult
		hostOutput string
		wantExit   *int
	}
	cases := []testCase{
		{
			agent: "copilot",
			stub: func(t *testing.T) {
				withStubCopilotInstall(t, func() (bool, error) { return true, nil })
			},
			want: agentInstallResult{Agent: "copilot", Status: "installed"},
		},
		{
			agent: "opencode",
			stub: func(t *testing.T) {
				withStubOpenCodeInstall(t, func(_ context.Context, w io.Writer, _ *log.Logger) (bool, error) {
					_, _ = io.WriteString(w, "host installation complete\n")
					return false, nil
				})
			},
			want:       agentInstallResult{Agent: "opencode", Status: "already_installed"},
			hostOutput: "host installation complete\n",
		},
		{
			agent: "pi",
			stub: func(t *testing.T) {
				withStubPiInstall(t, func(context.Context, io.Writer, *log.Logger) (bool, error) { return false, pi.ErrCLINotFound })
			},
			want: agentInstallResult{Agent: "pi", Status: "missing_host"},
		},
	}
	for _, agent := range []string{"claude", "opencode", "pi"} {
		cases = append(cases, testCase{
			agent: agent,
			stub: func(t *testing.T) {
				install := func(_ context.Context, w io.Writer) (bool, error) {
					_, _ = io.WriteString(w, "access denied: authenticate with host login\n")
					return false, errors.New("exit status 7")
				}
				switch agent {
				case "claude":
					withStubClaudeInstall(t, install)
				case "opencode":
					withStubOpenCodeInstall(t, func(ctx context.Context, w io.Writer, _ *log.Logger) (bool, error) { return install(ctx, w) })
				case "pi":
					withStubPiInstall(t, func(ctx context.Context, w io.Writer, _ *log.Logger) (bool, error) { return install(ctx, w) })
				}
			},
			want:       agentInstallResult{Agent: agent, Status: "error", Error: "exit status 7"},
			hostOutput: "access denied: authenticate with host login\n",
			wantExit:   exitPtr(1),
		})
	}
	for _, tc := range cases {
		t.Run(tc.agent+"/"+tc.want.Status, func(t *testing.T) {
			tc.stub(t)
			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run([]string{tc.agent, "install", "--json"}, strings.NewReader(""), &stdout, &stderr)
			})
			require.Equal(t, tc.wantExit, gotExit, "stderr=%q", stderr.String())
			require.Empty(t, stderr.String())

			var result agentInstallResult
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &result), "stdout=%q", stdout.String())
			assert.Equal(t, tc.want, result)

			stdout.Reset()
			gotExit = withExit(t, func() {
				run([]string{tc.agent, "install"}, strings.NewReader(""), &stdout, &stderr)
			})
			require.Equal(t, tc.wantExit, gotExit)
			require.Empty(t, stderr.String())
			assert.Contains(t, stdout.String(), tc.agent)
			if tc.want.Error != "" {
				assert.Contains(t, stdout.String(), tc.want.Error)
			} else {
				assert.Contains(t, stdout.String(), strings.ReplaceAll(tc.want.Status, "_", " "))
			}
			if tc.hostOutput != "" {
				assert.Equal(t, 1, strings.Count(stdout.String(), tc.hostOutput), "stdout=%q", stdout.String())
			}
			assert.NotContains(t, stdout.String(), "\x1b")
		})
	}
}

func TestRun_AgentsReconcileJSON(t *testing.T) {
	prevVersion := version
	version = "v0.0.1-test"
	t.Cleanup(func() { version = prevVersion })

	called := make([]string, 0, 2)
	withStubRegisteredInstallers(t, []agentinstall.Spec{
		{Name: "claude", Install: func(context.Context, io.Writer, *log.Logger) (bool, error) {
			called = append(called, "claude")
			return true, nil
		}},
		{Name: "grok-build", Install: func(context.Context, io.Writer, *log.Logger) (bool, error) {
			called = append(called, "grok-build")
			return false, nil
		}},
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"agents", "reconcile", "--agents", "grok-build,claude", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	require.Nil(t, gotExit, "stderr=%q", stderr.String())
	require.Empty(t, stderr.String())
	assert.Equal(t, []string{"grok-build", "claude"}, called)

	var result agentReconcileReport
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result), "stdout=%q", stdout.String())
	assert.Equal(t, agentReconcileReport{
		SchemaVersion: agentReconcileSchemaVersion,
		Status:        "converged",
		Agento11y:     reconcileBinary{Version: "v0.0.1-test"},
		Agents: []agentInstallResult{
			{Agent: "grok-build", Status: "already_installed"},
			{Agent: "claude", Status: "installed"},
		},
	}, result)
}

// cursor names the grok-build installer, and naming it twice under both names
// is a repeat.
func TestRun_AgentsReconcileCursorAlias(t *testing.T) {
	called := make([]string, 0, 1)
	withStubRegisteredInstallers(t, []agentinstall.Spec{
		{Name: "grok-build", Install: func(context.Context, io.Writer, *log.Logger) (bool, error) {
			called = append(called, "grok-build")
			return true, nil
		}},
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"agents", "reconcile", "--agents", "cursor", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	require.Nil(t, gotExit, "stderr=%q", stderr.String())
	assert.Equal(t, []string{"grok-build"}, called)
	assert.Contains(t, stdout.String(), `"agent":"grok-build"`)

	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"agents", "reconcile", "--agents", "grok-build,cursor", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	require.NotNil(t, gotExit)
	assert.Equal(t, 2, *gotExit)
	assert.Contains(t, stderr.String(), `--agents repeats "grok-build"`)
}

func TestRun_AgentsReconcileAllIncludesNewlyRegisteredInstallers(t *testing.T) {
	called := make([]string, 0, 3)
	withStubRegisteredInstallers(t, []agentinstall.Spec{
		{Name: "claude", Install: func(context.Context, io.Writer, *log.Logger) (bool, error) {
			called = append(called, "claude")
			return false, nil
		}},
		{Name: "cursor", Install: func(context.Context, io.Writer, *log.Logger) (bool, error) {
			called = append(called, "cursor")
			return false, nil
		}},
		{Name: "opencode", Install: func(context.Context, io.Writer, *log.Logger) (bool, error) {
			called = append(called, "opencode")
			return true, nil
		}},
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"agents", "reconcile", "--agents", "all", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	require.Nil(t, gotExit, "stderr=%q", stderr.String())
	assert.Equal(t, []string{"claude", "cursor", "opencode"}, called)
	assert.Contains(t, stdout.String(), `"agent":"opencode","status":"installed"`)
}

func TestRun_AgentsReconcileReportsMissingHostAndInstallerErrors(t *testing.T) {
	withStubRegisteredInstallers(t, []agentinstall.Spec{
		{Name: "claude", Install: func(context.Context, io.Writer, *log.Logger) (bool, error) { return false, claudecode.ErrCLINotFound }, IsMissingHost: func(err error) bool { return errors.Is(err, claudecode.ErrCLINotFound) }},
		{Name: "opencode", Install: func(context.Context, io.Writer, *log.Logger) (bool, error) {
			return false, errors.New("could not write plugin file: permission denied")
		}},
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"agents", "reconcile", "--agents", "claude,opencode", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	require.NotNil(t, gotExit)
	assert.Equal(t, 1, *gotExit)
	require.Empty(t, stderr.String())

	var result agentReconcileReport
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result), "stdout=%q", stdout.String())
	assert.Equal(t, "error", result.Status)
	assert.Equal(t, []agentInstallResult{
		{Agent: "claude", Status: "missing_host"},
		{Agent: "opencode", Status: "error", Error: "opencode install failed: could not write plugin file: permission denied"},
	}, result.Agents)
}

func TestRun_AgentsReconcileUsageErrorsNameTheProblem(t *testing.T) {
	withStubRegisteredInstallers(t, []agentinstall.Spec{
		{Name: "claude", Install: func(context.Context, io.Writer, *log.Logger) (bool, error) { return false, nil }},
		{Name: "cursor", Install: func(context.Context, io.Writer, *log.Logger) (bool, error) { return false, nil }},
	})

	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing agents", args: []string{"agents", "reconcile", "--json"}, want: "--agents is required; available installers: claude, cursor"},
		{name: "missing json", args: []string{"agents", "reconcile", "--agents", "claude"}, want: "--json is required so management tooling can parse the reconciliation receipt"},
		{name: "unknown installer", args: []string{"agents", "reconcile", "--agents", "opencode", "--json"}, want: `"opencode" has no noninteractive installer in this binary (available: claude, cursor)`},
		{name: "all mixed with name", args: []string{"agents", "reconcile", "--agents", "all,claude", "--json"}, want: "--agents=all must be used by itself"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() { run(tc.args, strings.NewReader(""), &stdout, &stderr) })
			require.NotNil(t, gotExit)
			assert.Equal(t, 2, *gotExit)
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), tc.want)
		})
	}
}

// withStubLauncher replaces the launchers map with a single entry for the
// duration of the test.
func withStubLauncher(t *testing.T, name string, fn agentLauncher) {
	t.Helper()
	withStubLaunchers(t, map[string]agentLauncher{name: fn})
}

// withStubLaunchers also removes every launcher preflight, so a stub runs in
// place of the real launcher and no preflight reaches a real host binary.
// Tests of the preflight order install one with withStubPreflights.
func withStubLaunchers(t *testing.T, stubs map[string]agentLauncher) {
	t.Helper()
	prev, prevPreflights := launchers, launcherPreflights
	t.Cleanup(func() { launchers, launcherPreflights = prev, prevPreflights })
	launchers = stubs
	launcherPreflights = map[string]launcherPreflight{}
}

func withStubPreflights(t *testing.T, stubs map[string]launcherPreflight) {
	t.Helper()
	prev := launcherPreflights
	t.Cleanup(func() { launcherPreflights = prev })
	launcherPreflights = stubs
}

// withStubLoginRun replaces the package's loginRun seam for the duration of
// a single test so per-test login behaviour can be asserted without driving
// huh's TUI.
func withStubLoginRun(t *testing.T, fn func(context.Context, login.RunOpts) (login.Result, error)) {
	t.Helper()
	prev := loginRun
	t.Cleanup(func() { loginRun = prev })
	loginRun = fn
}

// isolateDotenvHome points $HOME/$XDG_CONFIG_HOME at a fresh tempdir so
// dotenv reads/writes do not touch the user's real config during a test.
func isolateDotenvHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	// Pin both spellings of every alias family blank: the developer's shell
	// and materialization from earlier tests (which writes os.Setenv without
	// cleanup) must not leak into launcher dispatch.
	envconfig.PinAliasEnvBlank(t)
	return dir
}

// withExit replaces the package's exit function with a recorder, runs f, and
// returns the recorded code (nil if exit was never called).
func withExit(t *testing.T, f func()) (code *int) {
	t.Helper()
	prev := exit
	t.Cleanup(func() { exit = prev })
	exit = func(c int) {
		v := c
		code = &v
		panic(exitSentinel{})
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(exitSentinel); !ok {
				panic(r)
			}
		}
	}()
	f()
	return
}

type exitSentinel struct{}

func TestRun_LoginSubcommand_NotInteractiveExits1(t *testing.T) {
	isolateDotenvHome(t)
	withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
		return login.Result{}, login.ErrNotInteractive
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"login"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit == nil || *gotExit != 1 {
		t.Fatalf("exit = %v, want 1", gotExit)
	}
	got := stderr.String()
	if !strings.Contains(got, "stdin is not a terminal") {
		t.Errorf("stderr missing non-interactive hint: %q", got)
	}
	// The hint must name the canonical AGENTO11Y_* variables so non-interactive
	// callers set the right spellings, and note the legacy SIGIL_* names still work.
	for _, want := range []string{"AGENTO11Y_ENDPOINT", "AGENTO11Y_AUTH_TENANT_ID", "AGENTO11Y_AUTH_TOKEN"} {
		if !strings.Contains(got, want) {
			t.Errorf("stderr missing canonical var %q: %q", want, got)
		}
	}
	if !strings.Contains(got, "SIGIL_*") {
		t.Errorf("stderr missing legacy SIGIL_* fallback note: %q", got)
	}
}

func TestRun_LoginSubcommand_AbortedExits0(t *testing.T) {
	isolateDotenvHome(t)
	withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
		return login.Result{}, login.ErrAborted
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"login"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("exit = %v, want no exit (aborted login is not an error)", *gotExit)
	}
	if !strings.Contains(stderr.String(), "Aborted.") {
		t.Errorf("stderr missing Aborted: %q", stderr.String())
	}
}

func TestRun_LauncherAutoPromptsWhenCredsMissing(t *testing.T) {
	isolateDotenvHome(t)
	t.Setenv("SIGIL_ENDPOINT", "")
	t.Setenv("SIGIL_AUTH_TENANT_ID", "")
	t.Setenv("SIGIL_AUTH_TOKEN", "")

	loginCalled := 0
	withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
		loginCalled++
		if !opts.OfferLocal {
			t.Error("login did not offer the destination question")
		}
		if !opts.OfferLocalDaemon {
			t.Error("login did not offer the local daemon Cloud preference")
		}
		// Simulate the prompt populating the credential env vars.
		_ = os.Setenv("SIGIL_ENDPOINT", "https://sigil.example.com")
		_ = os.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
		_ = os.Setenv("SIGIL_AUTH_TOKEN", "secret")
		return login.Result{}, nil
	})

	launcherCalled := 0
	withStubLauncher(t, "pi", func(context.Context, []string, *local.LaunchEnv, io.Reader, io.Writer, io.Writer, *log.Logger, string) error {
		launcherCalled++
		if os.Getenv("SIGIL_ENDPOINT") != "https://sigil.example.com" {
			t.Errorf("launcher saw SIGIL_ENDPOINT = %q, want set by login", os.Getenv("SIGIL_ENDPOINT"))
		}
		return nil
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"pi", "--"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("exit = %v, want no exit", *gotExit)
	}
	if loginCalled != 1 {
		t.Errorf("loginRun called %d times, want 1", loginCalled)
	}
	if launcherCalled != 1 {
		t.Errorf("launcher called %d times, want 1", launcherCalled)
	}
}

func TestRun_LauncherNoLocalKeepsSavedLocalSettingDuringSetup(t *testing.T) {
	for _, tt := range []struct {
		name     string
		localEnv string
	}{
		{name: "saved local mode", localEnv: "true"},
		{name: "no saved destination"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			isolateDotenvHome(t)
			t.Setenv(envconfig.PreferredKey("LOCAL"), tt.localEnv)

			withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
				if opts.OfferLocal {
					t.Error("--no-local must skip the destination question")
				}
				if !opts.OfferLocalDaemon {
					t.Error("launcher auto-login must enable the caller gate")
				}
				if !opts.KeepLocalSetting {
					t.Error("--no-local setup must keep the saved local setting")
				}
				return login.Result{}, nil
			})
			withStubLauncher(t, "pi", func(_ context.Context, _ []string, env *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
				if env != nil {
					t.Error("--no-local launcher received a local environment")
				}
				return nil
			})

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run([]string{"pi", "--no-local", "--"}, strings.NewReader(""), &stdout, &stderr)
			})
			if gotExit != nil {
				t.Fatalf("exit = %d, want no exit (stderr=%q)", *gotExit, stderr.String())
			}
		})
	}
}

func TestRun_LauncherLocalDaemonAnswerStartsReceiver(t *testing.T) {
	isolateDotenvHome(t)
	_, daemonURL := inProcessDaemon(t)

	withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
		if !opts.OfferLocal {
			t.Error("login did not offer the destination question")
		}
		if !opts.OfferLocalDaemon {
			t.Error("login did not offer the local daemon Cloud preference")
		}
		return login.Result{UsesLocalDaemon: true}, nil
	})

	var gotEnv *local.LaunchEnv
	withStubLauncher(t, "pi", func(_ context.Context, _ []string, env *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
		gotEnv = env
		return nil
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"pi", "--"}, strings.NewReader(""), &stdout, &stderr)
	})
	require.Nil(t, gotExit, "stderr=%q", stderr.String())
	require.NotNil(t, gotEnv)
	assert.Equal(t, daemonURL, gotEnv.Endpoint)
	assert.Equal(t, daemonURL+"/otlp", gotEnv.OTLPEndpoint)
}

func TestRun_LauncherLocalAnswerLogsReceiverFailure(t *testing.T) {
	dir := isolateDotenvHome(t)
	t.Setenv("AGENTO11Y_DEBUG", "true")
	withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
		return login.Result{UsesLocalDaemon: true}, nil
	})
	restore := local.SetStartDaemonForTesting(func(context.Context, string, *log.Logger) (*local.Status, error) {
		return nil, errors.New("port 8765 is taken")
	})
	t.Cleanup(restore)
	withStubLauncher(t, "pi", func(_ context.Context, _ []string, env *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
		assert.Nil(t, env)
		return nil
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"pi", "--"}, strings.NewReader(""), &stdout, &stderr)
	})
	require.Nil(t, gotExit, "stderr=%q", stderr.String())
	assert.Contains(t, stderr.String(), "failed to start local receiver")

	logPath := filepath.Join(dir, "state", "agento11y", "logs", "agento11y.log")
	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), "auto-login: start local receiver: port 8765 is taken")
}

func TestRun_LauncherSkipsAutoPromptWhenCredsPresent(t *testing.T) {
	isolateDotenvHome(t)
	t.Setenv("SIGIL_ENDPOINT", "https://sigil.example.com")
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "secret")

	withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
		t.Fatal("loginRun must not be called when credentials are present")
		return login.Result{}, nil
	})

	launcherCalled := 0
	withStubLauncher(t, "pi", func(context.Context, []string, *local.LaunchEnv, io.Reader, io.Writer, io.Writer, *log.Logger, string) error {
		launcherCalled++
		return nil
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"pi", "--"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("exit = %v, want no exit", *gotExit)
	}
	if launcherCalled != 1 {
		t.Errorf("launcher called %d times, want 1", launcherCalled)
	}
}

func TestRun_CodexTenantOnlyCredentialsSkipAutoPrompt(t *testing.T) {
	for _, tc := range []struct {
		name           string
		agent          string
		authMode       string
		wantLoginCalls int
	}{
		{name: "Codex automatic tenant auth", agent: "codex"},
		{name: "Codex explicit basic without token", agent: "codex", authMode: "basic", wantLoginCalls: 1},
		{name: "Codex explicit tenant auth", agent: "codex", authMode: "tenant"},
		{name: "Pi requires a token", agent: "pi", wantLoginCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			t.Setenv("SIGIL_ENDPOINT", "https://sigil.example.com")
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "")
			t.Setenv("SIGIL_AUTH_MODE", tc.authMode)
			t.Setenv("AGENTO11Y_PROTOCOL", "http")

			loginCalls := 0
			withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
				loginCalls++
				return login.Result{}, login.ErrNotInteractive
			})
			launcherCalls := 0
			withStubLauncher(t, tc.agent, func(context.Context, []string, *local.LaunchEnv, io.Reader, io.Writer, io.Writer, *log.Logger, string) error {
				launcherCalls++
				return nil
			})

			var stdout, stderr bytes.Buffer
			exitCode := withExit(t, func() {
				run([]string{tc.agent, "--"}, strings.NewReader(""), &stdout, &stderr)
			})
			require.Nil(t, exitCode, "stderr=%q", stderr.String())
			assert.Equal(t, tc.wantLoginCalls, loginCalls)
			assert.Equal(t, 1, launcherCalls)
		})
	}
}

func TestRun_LauncherContinuesWhenLoginAborted(t *testing.T) {
	isolateDotenvHome(t)
	t.Setenv("SIGIL_ENDPOINT", "")
	t.Setenv("SIGIL_AUTH_TENANT_ID", "")
	t.Setenv("SIGIL_AUTH_TOKEN", "")

	withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
		return login.Result{}, login.ErrAborted
	})

	launcherCalled := 0
	withStubLauncher(t, "pi", func(context.Context, []string, *local.LaunchEnv, io.Reader, io.Writer, io.Writer, *log.Logger, string) error {
		launcherCalled++
		return nil
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"pi", "--"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("exit = %v, want no exit", *gotExit)
	}
	if launcherCalled != 1 {
		t.Errorf("launcher called %d times, want 1 (aborted login must not block launch)", launcherCalled)
	}
	if !strings.Contains(stderr.String(), "setup aborted") {
		t.Errorf("stderr missing aborted notice: %q", stderr.String())
	}
}

// TestRun_LocalSubcommand covers local help, friendly responses when no daemon
// is running, and misuse errors.
func TestRun_LocalSubcommand(t *testing.T) {
	localHelpRows := []string{
		"\n  start ",
		"\n  open ",
		"\n  status ",
		"\n  stop ",
		"\n  restart ",
	}
	cases := []struct {
		name            string
		argv            []string
		wantExit        *int // nil = no exit
		wantStdoutHas   []string
		wantStdoutLacks string
		wantStderrHas   string
		wantStderrEmpty bool
		checkNoDotenv   bool
	}{
		{name: "status with no daemon prints friendly message", argv: []string{"local", "status"}, wantStdoutHas: []string{"not running"}},
		{name: "json status with no daemon reports running false", argv: []string{"local", "status", "--json"}, wantStdoutHas: []string{`{"running":false}`}},
		{name: "status rejects an unknown flag", argv: []string{"local", "status", "--nope"}, wantExit: new(2), wantStderrHas: "usage: agento11y local status [--json]"},
		{name: "status rejects a positional argument", argv: []string{"local", "status", "json"}, wantExit: new(2), wantStderrHas: "usage: agento11y local status [--json]"},
		{name: "stop with no daemon prints friendly message", argv: []string{"local", "stop"}, wantStdoutHas: []string{"not running"}},
		{name: "help", argv: []string{"local", "help"}, wantStdoutHas: localHelpRows, wantStdoutLacks: "serve", wantStderrEmpty: true, checkNoDotenv: true},
		{name: "long help flag", argv: []string{"local", "--help"}, wantStdoutHas: localHelpRows, wantStdoutLacks: "serve", wantStderrEmpty: true, checkNoDotenv: true},
		{name: "short help flag", argv: []string{"local", "-h"}, wantStdoutHas: localHelpRows, wantStdoutLacks: "serve", wantStderrEmpty: true, checkNoDotenv: true},
		{name: "unknown verb exits 2", argv: []string{"local", "bogus"}, wantExit: new(2), wantStderrHas: `unknown local verb "bogus"`},
		{name: "no verb shows help", argv: []string{"local"}, wantStdoutHas: localHelpRows, wantStderrEmpty: true, checkNoDotenv: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := isolateDotenvHome(t)
			const sentinel = "AGENTO11Y_LOCAL_HELP_SENTINEL"
			if tc.checkNoDotenv {
				cfgDir := filepath.Join(home, "config", "agento11y")
				require.NoError(t, os.MkdirAll(cfgDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config.env"), []byte(sentinel+"=loaded\n"), 0o600))
				t.Setenv(sentinel, "")
			}

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(tc.argv, strings.NewReader(""), &stdout, &stderr)
			})
			switch {
			case tc.wantExit == nil && gotExit != nil:
				t.Fatalf("exit = %d, want no exit (stderr=%q)", *gotExit, stderr.String())
			case tc.wantExit != nil && (gotExit == nil || *gotExit != *tc.wantExit):
				t.Fatalf("exit = %v, want %d", gotExit, *tc.wantExit)
			}
			for _, want := range tc.wantStdoutHas {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("stdout missing %q: %q", want, stdout.String())
				}
			}
			if tc.wantStdoutLacks != "" && strings.Contains(stdout.String(), tc.wantStdoutLacks) {
				t.Errorf("stdout contains %q: %q", tc.wantStdoutLacks, stdout.String())
			}
			if tc.wantStderrHas != "" && !strings.Contains(stderr.String(), tc.wantStderrHas) {
				t.Errorf("stderr missing %q: %q", tc.wantStderrHas, stderr.String())
			}
			if tc.wantStderrEmpty && stderr.Len() != 0 {
				t.Errorf("stderr non-empty: %q", stderr.String())
			}
			if tc.checkNoDotenv && os.Getenv(sentinel) != "" {
				t.Errorf("%s = %q, help loaded config.env", sentinel, os.Getenv(sentinel))
			}
		})
	}
}

func TestRun_LocalOpen(t *testing.T) {
	openErr := errors.New("browser command unavailable")
	for _, tc := range []struct {
		name       string
		startErr   error
		openErr    error
		wantExit   *int
		wantStderr string
		wantOpen   bool
	}{
		{name: "starts stopped receiver and opens returned endpoint", wantOpen: true},
		{name: "browser failure is best effort", openErr: openErr, wantStderr: openErr.Error(), wantOpen: true},
		{name: "receiver startup failure", startErr: errors.New("receiver failed to start"), wantExit: new(1), wantStderr: "receiver failed to start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			var endpoint string
			starts := new(int)
			if tc.startErr != nil {
				restore := local.SetStartDaemonForTesting(func(context.Context, string, *log.Logger) (*local.Status, error) {
					*starts++
					return nil, tc.startErr
				})
				t.Cleanup(restore)
			} else {
				_, endpoint, starts = inProcessDaemonWithStartCount(t)
			}

			var opened []string
			previousOpenURL := openURL
			openURL = func(target string) error {
				opened = append(opened, target)
				return tc.openErr
			}
			t.Cleanup(func() { openURL = previousOpenURL })

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run([]string{"local", "open"}, strings.NewReader(""), &stdout, &stderr)
			})
			switch {
			case tc.wantExit == nil && gotExit != nil:
				t.Fatalf("exit = %d, want no exit (stderr=%q)", *gotExit, stderr.String())
			case tc.wantExit != nil && (gotExit == nil || *gotExit != *tc.wantExit):
				t.Fatalf("exit = %v, want %d", gotExit, *tc.wantExit)
			}
			assert.Equal(t, 1, *starts, "daemon starts")
			if tc.wantOpen {
				assert.Contains(t, stdout.String(), endpoint)
				assert.Equal(t, []string{endpoint}, opened)
			} else {
				assert.Empty(t, opened)
			}
			if tc.wantStderr == "" {
				assert.Empty(t, stderr.String())
			} else {
				assert.Contains(t, stderr.String(), tc.wantStderr)
			}
		})
	}
}

// TestRun_LocalStatusRunning covers the two shapes `local status` prints for a
// healthy receiver. The JSON one is the contract the in-process pi and
// OpenCode plugins parse to attach to it, and the human one is what an older
// binary prints when a newer plugin passes --json, so both are pinned.
func TestRun_LocalStatusRunning(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		json bool
	}{
		{name: "human output", argv: []string{"local", "status"}},
		{name: "json output", argv: []string{"local", "status", "--json"}, json: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			storage, err := local.NewStorage(t.TempDir())
			require.NoError(t, err)
			ts := httptest.NewServer(local.NewServer(storage, nil, filepath.Join(t.TempDir(), "config.env")))
			t.Cleanup(ts.Close)
			dir := local.StateDir()
			require.NoError(t, os.MkdirAll(dir, 0o700))
			require.NoError(t, local.SaveStatus(dir, local.Status{
				PID:       os.Getpid(),
				Port:      8765,
				Endpoint:  ts.URL,
				StartedAt: "2024-05-05T10:00:00Z",
			}))

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(tc.argv, strings.NewReader(""), &stdout, &stderr)
			})
			require.Nil(t, gotExit, "stderr=%q", stderr.String())

			if !tc.json {
				assert.Contains(t, stdout.String(), "agento11y local receiver: running at "+ts.URL)
				assert.Contains(t, stdout.String(), "started 2024-05-05T10:00:00Z")
				return
			}
			var got localStatusPayload
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
			assert.Equal(t, localStatusPayload{
				Running:   true,
				PID:       os.Getpid(),
				Port:      8765,
				Endpoint:  ts.URL,
				StartedAt: "2024-05-05T10:00:00Z",
			}, got)
		})
	}
}

func TestRun_DoctorSubcommand(t *testing.T) {
	cases := []struct {
		name          string
		argv          []string
		env           map[string]string
		wantExit      *int // nil = no exit
		wantStdoutHas string
	}{
		{name: "default OTel unconfigured exits 0", argv: []string{"doctor"}, wantStdoutHas: "agento11y login"},
		{name: "explicit HTTP unconfigured exits 0", argv: []string{"doctor"}, env: map[string]string{"AGENTO11Y_PROTOCOL": "http"}, wantStdoutHas: "agento11y doctor"},
		{name: "require Cloud fails when unconfigured", argv: []string{"doctor", "--require-cloud"}, wantExit: new(1), wantStdoutHas: "Cloud requirement failed"},
		{name: "json mode emits sections", argv: []string{"doctor", "--json"}, wantStdoutHas: `"conversations"`},
		{
			name:     "conversations set but no OTLP exits 1",
			argv:     []string{"doctor"},
			env:      map[string]string{"SIGIL_ENDPOINT": "https://x", "SIGIL_AUTH_TENANT_ID": "1", "SIGIL_AUTH_TOKEN": "glc_t"},
			wantExit: new(1),
		},
		{name: "bad flag exits 2", argv: []string{"doctor", "--nope"}, wantExit: new(2)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			// Empty PATH so no host-agent binaries are found: the agent sweep
			// then never shells out, keeping the test hermetic and fast.
			t.Setenv("PATH", t.TempDir())
			for _, k := range []string{
				"SIGIL_ENDPOINT", "SIGIL_AUTH_TENANT_ID", "SIGIL_AUTH_TOKEN",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT",
			} {
				t.Setenv(k, "")
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(tc.argv, strings.NewReader(""), &stdout, &stderr)
			})
			switch {
			case tc.wantExit == nil && gotExit != nil:
				t.Fatalf("exit = %d, want no exit (stderr=%q)", *gotExit, stderr.String())
			case tc.wantExit != nil && (gotExit == nil || *gotExit != *tc.wantExit):
				t.Fatalf("exit = %v, want %d", gotExit, *tc.wantExit)
			}
			if tc.wantStdoutHas != "" && !strings.Contains(stdout.String(), tc.wantStdoutHas) {
				t.Fatalf("stdout missing %q: %q", tc.wantStdoutHas, stdout.String())
			}
		})
	}
}

// inProcessDaemon swaps the local daemon for an httptest.Server so the
// launcher tests can exercise the --local code path without forking a
// real child process. The server runs the same handlers production
// uses, so URL routing and JSONL writes are real.
func inProcessDaemon(t *testing.T) (dir string, baseURL string) {
	t.Helper()
	dir, baseURL, _ = inProcessDaemonWithStartCount(t)
	return dir, baseURL
}

// inProcessDaemonWithStartCount is inProcessDaemon plus a counter of daemon
// starts, so a test can prove that a suppressed local mode starts nothing.
func inProcessDaemonWithStartCount(t *testing.T) (dir string, baseURL string, starts *int) {
	t.Helper()
	starts = new(int)
	dir = filepath.Join(t.TempDir(), "local")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	storage, err := local.NewStorage(dir)
	if err != nil {
		t.Fatalf("storage: %v", err)
	}
	ts := httptest.NewServer(local.NewServer(storage, nil, filepath.Join(dir, "config.env")))
	t.Cleanup(ts.Close)

	// Pin the daemon launcher to return the running test server's
	// address. The same stub stays installed for each invocation in the
	// test, so each launch sees the same daemon.
	var once sync.Once
	host := strings.TrimPrefix(ts.URL, "http://")
	colon := strings.LastIndex(host, ":")
	port, _ := strconv.Atoi(host[colon+1:])
	restore := local.SetStartDaemonForTesting(func(_ context.Context, _ string, _ *log.Logger) (*local.Status, error) {
		*starts++
		s := local.Status{
			PID:       os.Getpid(),
			Port:      port,
			Endpoint:  ts.URL,
			StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
		once.Do(func() { _ = local.SaveStatus(dir, s) })
		return &s, nil
	})
	t.Cleanup(restore)
	return dir, ts.URL, starts
}

// TestRenderLocalBanner_PrivacyClaimTracksPosture covers the one sentence in
// the launcher banner that can be false: with forwarding on, and especially
// with guard evaluation chained to Cloud, "stays on this machine" is wrong.
func TestRenderLocalBanner_PrivacyClaimTracksPosture(t *testing.T) {
	cases := []struct {
		name       string
		posture    local.ForwardPosture
		postureErr error
		// guardsEnabled is the launcher's own GUARDS_ENABLED resolution, which
		// is what the agent child inherits.
		guardsEnabled bool
		want          []string
		wantNone      []string
	}{
		{
			name:     "forwarding_off",
			want:     []string{"stays on this machine"},
			wantNone: []string{"Grafana Cloud"},
		},
		{
			name:     "forwarding_on",
			posture:  local.ForwardPosture{Enabled: true, Mode: "metadata_only"},
			want:     []string{"configured for forwarding to 1 destination", "metadata_only", "Delivery is best-effort, not guaranteed"},
			wantNone: []string{"stays on this machine", "Guard checks"},
		},
		{
			name:          "guards_chained",
			posture:       local.ForwardPosture{Enabled: true, Mode: "metadata_only", Hooks: true},
			guardsEnabled: true,
			// Naming only tool calls would be too narrow: pi checks the
			// outgoing conversation before it is sent to the model, and that
			// request is relayed too.
			want:     []string{"configured for forwarding to 1 destination", "Guard checks send tool calls", "before model submission", "only to the primary destination"},
			wantNone: []string{"stays on this machine"},
		},
		{
			name:     "daemon_hooks_with_guards_off",
			posture:  local.ForwardPosture{Enabled: true, Mode: "metadata_only", Hooks: true, LocalRules: 2},
			want:     []string{"configured for forwarding to 1 destination", "2 local guard rules are not evaluated"},
			wantNone: []string{"Guard checks send", "before model submission"},
		},
		{
			// Rules are evaluated on the machine with nothing forwarded, so the
			// banner does not claim anything reached Cloud.
			name:          "local_rules_only",
			posture:       local.ForwardPosture{LocalRules: 2},
			guardsEnabled: true,
			want:          []string{"stays on this machine", "2 local guard rules are evaluated"},
			wantNone:      []string{"Grafana Cloud"},
		},
		{
			name:          "one_local_rule",
			posture:       local.ForwardPosture{LocalRules: 1},
			guardsEnabled: true,
			want:          []string{"1 local guard rule is evaluated"},
			wantNone:      []string{"Grafana Cloud"},
		},
		{
			// GUARDS_ENABLED is off by default, and with it off the host agent
			// sends no hook request, so a rule count must say that evaluation is off.
			name:     "local_rules_with_guards_off",
			posture:  local.ForwardPosture{LocalRules: 2},
			want:     []string{"2 local guard rules are not evaluated: AGENTO11Y_GUARDS_ENABLED is off"},
			wantNone: []string{"Grafana Cloud"},
		},
		{
			name:          "extra_only",
			posture:       local.ForwardPosture{Enabled: true, Mode: "full", DestinationCount: 2},
			guardsEnabled: true,
			want:          []string{"configured for forwarding to 2 destinations (full)", "best-effort, not guaranteed"},
			wantNone:      []string{"Grafana Cloud", "stays on this machine", "Guard checks", "is also forwarded"},
		},
		{
			name: "primary_and_extras_with_failures",
			posture: local.ForwardPosture{Enabled: true, Mode: "metadata_only", DestinationCount: 4, Hooks: true,
				Failures: []local.ForwardDeliveryFailure{{Destination: "archive", Detail: "timeout"}}},
			guardsEnabled: true,
			want:          []string{"4 destinations", "best-effort", "recent forwarding failures", "only to the primary destination"},
			wantNone:      []string{"stays on this machine", "is also forwarded"},
		},
		{
			name:     "off_with_retained_recipients_and_invalid_file",
			posture:  local.ForwardPosture{DestinationCount: 2, ForwardingError: "invalid"},
			want:     []string{"stays on this machine", "Extra forwarding configuration could not be loaded", "Check forwarding.toml"},
			wantNone: []string{"configured for forwarding", "Guard checks"},
		},
		{
			// The daemon did not answer, so no posture may be claimed either
			// way.
			name:       "posture_unknown",
			posture:    local.ForwardPosture{Enabled: true, Hooks: true},
			postureErr: errors.New("connection refused"),
			want:       []string{"recorded on this machine"},
			wantNone:   []string{"stays on this machine", "Grafana Cloud"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", "xterm-256color")
			t.Setenv("FORCE_COLOR", "1")
			got := renderLocalBanner(io.Discard, "http://127.0.0.1:8765", tc.posture, tc.postureErr, "", tc.guardsEnabled)
			assert.NotContains(t, got, "\x1b")
			for _, want := range tc.want {
				assert.Contains(t, got, want)
			}
			for _, none := range tc.wantNone {
				assert.NotContains(t, got, none)
			}
		})
	}
}

// TestRun_LauncherLocalFlagInjectsOpts checks that --local before --
// boots the receiver and surfaces a populated local env to every launcher.
// The full launcher path (env injection, exec) is covered by each agent's
// launch_test.go.
func TestRun_LauncherLocalFlagInjectsOpts(t *testing.T) {
	for _, tc := range []struct {
		name string
	}{
		{name: "claude"},
		{name: "codex"},
		{name: "copilot"},
		{name: "opencode"},
		{name: "pi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.com")
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "token")
			_, daemonURL := inProcessDaemon(t)

			var gotEnv *local.LaunchEnv
			withStubLauncher(t, tc.name, func(_ context.Context, _ []string, env *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
				gotEnv = env
				return nil
			})

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run([]string{tc.name, "--local"}, strings.NewReader(""), &stdout, &stderr)
			})
			require.Nil(t, gotExit, "stderr=%q", stderr.String())
			require.NotNil(t, gotEnv)
			assert.Equal(t, daemonURL, gotEnv.Endpoint)
			assert.Equal(t, daemonURL+"/otlp", gotEnv.OTLPEndpoint)
			assert.Contains(t, stderr.String(), "agento11y local mode")
		})
	}
}

// TestRun_LauncherLocalFromEnv covers the LOCAL alias family as a persistent
// stand-in for --local, plus the two ways to force one Cloud session while it
// is on: a shell override and --no-local.
func TestRun_LauncherLocalFromEnv(t *testing.T) {
	for _, tc := range []struct {
		name           string
		shellEnv       map[string]string
		configEnv      string   // config.env contents; written when non-empty
		argv           []string // launcher-side args, before any `--`
		wantLocal      bool
		wantOfferLocal bool
		wantKeepLocal  bool
		wantSource     string // variable the banner names, or "" for no source line
		// wantAsked is a local session that asked where sessions go first:
		// local mode on only by default, with no destination saved.
		wantAsked bool
	}{
		{
			// Local mode is on by default, but a first launch still asks where
			// sessions go. Unanswered, the session is local.
			name:           "no destination",
			wantLocal:      true,
			wantAsked:      true,
			wantOfferLocal: true,
		},
		{
			name:           "local mode off and no destination",
			shellEnv:       map[string]string{"AGENTO11Y_LOCAL": "false"},
			wantOfferLocal: false,
			wantKeepLocal:  true,
		},
		{
			name:          "no-local names Cloud as the destination",
			argv:          []string{"--no-local"},
			wantKeepLocal: true,
		},
		{
			name:       "shell preferred spelling",
			shellEnv:   map[string]string{"AGENTO11Y_LOCAL": "true"},
			wantLocal:  true,
			wantSource: "AGENTO11Y_LOCAL",
		},
		{
			name:       "config.env",
			configEnv:  "AGENTO11Y_LOCAL=true\n",
			wantLocal:  true,
			wantSource: "AGENTO11Y_LOCAL",
		},
		{
			// The banner names the spelling the user set, so a legacy setter
			// greps for a variable that is in their config.
			name:       "shell legacy spelling",
			shellEnv:   map[string]string{"SIGIL_LOCAL": "on"},
			wantLocal:  true,
			wantSource: "SIGIL_LOCAL",
		},
		{
			name:       "config.env legacy spelling",
			configEnv:  "SIGIL_LOCAL=true\n",
			wantLocal:  true,
			wantSource: "SIGIL_LOCAL",
		},
		{
			name:      "config.env false",
			configEnv: "AGENTO11Y_LOCAL=false\n",
		},
		{
			// A shell value beats a config.env one, so this is the one-off
			// Cloud session for a user who set the file value.
			name:          "shell false beats config.env true",
			shellEnv:      map[string]string{"AGENTO11Y_LOCAL": "false"},
			configEnv:     "AGENTO11Y_LOCAL=true\n",
			wantKeepLocal: true,
		},
		{
			name:           "unsupported boolean still offers destination",
			shellEnv:       map[string]string{"AGENTO11Y_LOCAL": "enabled"},
			wantOfferLocal: true,
		},
		{
			name:          "no-local beats env",
			shellEnv:      map[string]string{"AGENTO11Y_LOCAL": "true"},
			argv:          []string{"--no-local"},
			wantKeepLocal: true,
		},
		{
			name:          "no-local after local",
			shellEnv:      map[string]string{"AGENTO11Y_LOCAL": "true"},
			argv:          []string{"--local", "--no-local"},
			wantKeepLocal: true,
		},
		{
			name:          "local after no-local",
			shellEnv:      map[string]string{"AGENTO11Y_LOCAL": "true"},
			argv:          []string{"--no-local", "--local"},
			wantKeepLocal: true,
		},
		{
			// Nothing in the environment asked for local mode, so the banner
			// must not blame one.
			name:      "flag only",
			argv:      []string{"--local"},
			wantLocal: true,
		},
		{
			// The user asked for local mode in this command, so the setting is
			// not what they need to know about.
			name:      "flag with env on",
			shellEnv:  map[string]string{"AGENTO11Y_LOCAL": "true"},
			argv:      []string{"--local"},
			wantLocal: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := isolateDotenvHome(t)
			if tc.configEnv != "" {
				cfgDir := filepath.Join(dir, "config", "agento11y")
				require.NoError(t, os.MkdirAll(cfgDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config.env"), []byte(tc.configEnv), 0o600))
			}
			for k, v := range tc.shellEnv {
				t.Setenv(k, v)
			}
			_, daemonURL, starts := inProcessDaemonWithStartCount(t)

			// No credentials are configured, so a Cloud session prompts for
			// login and a local one does not.
			loginCalls := 0
			offerLocal := false
			offerLocalDaemon := false
			keepLocalSetting := false
			withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
				loginCalls++
				offerLocal = opts.OfferLocal
				offerLocalDaemon = opts.OfferLocalDaemon
				keepLocalSetting = opts.KeepLocalSetting
				return login.Result{}, login.ErrNotInteractive
			})

			var gotEnv *local.LaunchEnv
			called := false
			withStubLauncher(t, "claude", func(_ context.Context, _ []string, env *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
				called = true
				gotEnv = env
				return nil
			})

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(append([]string{"claude"}, tc.argv...), strings.NewReader(""), &stdout, &stderr)
			})
			require.Nil(t, gotExit, "stderr=%q", stderr.String())
			require.True(t, called, "launcher was not called")

			if !tc.wantLocal {
				assert.Nil(t, gotEnv)
				assert.Equal(t, 0, *starts, "daemon must not start")
				assert.NotContains(t, stderr.String(), "agento11y local mode")
				assert.Equal(t, 1, loginCalls, "a Cloud session with no credentials prompts for login")
				assert.Equal(t, tc.wantOfferLocal, offerLocal, "OfferLocal")
				assert.True(t, offerLocalDaemon, "OfferLocalDaemon")
				assert.Equal(t, tc.wantKeepLocal, keepLocalSetting, "KeepLocalSetting")
				if slices.Contains(tc.argv, "--no-local") {
					// The agent and anything it starts inherit this environment,
					// where dotenv materialized the family under both spellings.
					assert.Equal(t, "false", envconfig.Getenv("LOCAL"))
				}
				return
			}

			require.NotNil(t, gotEnv)
			assert.Equal(t, daemonURL, gotEnv.Endpoint)
			assert.Equal(t, daemonURL+"/otlp", gotEnv.OTLPEndpoint)
			assert.Contains(t, stderr.String(), "agento11y local mode")
			if tc.wantAsked {
				assert.Equal(t, 1, loginCalls, "a first launch asks where sessions go")
				assert.Equal(t, tc.wantOfferLocal, offerLocal, "OfferLocal")
				return
			}
			assert.Equal(t, 0, loginCalls, "local mode injects placeholder credentials instead of prompting")
			if tc.wantSource != "" {
				assert.Contains(t, stderr.String(), "(enabled by "+tc.wantSource+")")
			} else {
				assert.NotContains(t, stderr.String(), "(enabled by")
			}
		})
	}
}

// TestRun_LauncherLocalDaemonFailure covers the failure a user did not ask for:
// with the setting on, a daemon that will not start blocks every launch, and
// the error has to name the setting and the way past it.
func TestRun_LauncherLocalDaemonFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		shellEnv map[string]string
		argv     []string
		wantHint bool
	}{
		{
			name:     "env driven",
			shellEnv: map[string]string{"AGENTO11Y_LOCAL": "true"},
			wantHint: true,
		},
		{
			// The user asked for local mode in this command, so a bare failure
			// is the whole answer.
			name: "flag only",
			argv: []string{"--local"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			for k, v := range tc.shellEnv {
				t.Setenv(k, v)
			}
			restore := local.SetStartDaemonForTesting(func(context.Context, string, *log.Logger) (*local.Status, error) {
				return nil, errors.New("port 8765 is taken")
			})
			t.Cleanup(restore)
			withStubLauncher(t, "claude", func(_ context.Context, _ []string, _ *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
				t.Fatal("launcher must not be called when the receiver did not start")
				return nil
			})

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(append([]string{"claude"}, tc.argv...), strings.NewReader(""), &stdout, &stderr)
			})
			require.NotNil(t, gotExit)
			assert.Equal(t, 1, *gotExit)
			assert.Contains(t, stderr.String(), "failed to start local receiver")
			if tc.wantHint {
				assert.Contains(t, stderr.String(), "local mode is on because AGENTO11Y_LOCAL is set")
				assert.Contains(t, stderr.String(), "--no-local")
			} else {
				assert.NotContains(t, stderr.String(), "--no-local")
			}
		})
	}
}

func TestRun_LauncherLocalFlagInvalidArgsDoNotStartDaemon(t *testing.T) {
	for _, tc := range []struct {
		name              string
		agent             string
		argv              []string
		wantStderrContain string
	}{
		{name: "missing separator", agent: "pi", argv: []string{"--local", "--bogus"}, wantStderrContain: "use `agento11y pi -- <args>`"},
		{name: "unknown before separator", agent: "claude", argv: []string{"--local", "--bogus", "--", "x"}, wantStderrContain: "unknown options before `--`: [--bogus]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			startCalls := 0
			restore := local.SetStartDaemonForTesting(func(_ context.Context, _ string, _ *log.Logger) (*local.Status, error) {
				startCalls++
				return &local.Status{PID: os.Getpid(), Port: 8765, Endpoint: "http://127.0.0.1:8765", StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}, nil
			})
			t.Cleanup(restore)
			withStubLauncher(t, tc.agent, func(_ context.Context, _ []string, _ *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
				t.Fatal("launcher must not be called for invalid sigil-side args")
				return nil
			})

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(append([]string{tc.agent}, tc.argv...), strings.NewReader(""), &stdout, &stderr)
			})
			require.NotNil(t, gotExit)
			assert.Equal(t, 2, *gotExit)
			assert.Equal(t, 0, startCalls)
			assert.Contains(t, stderr.String(), tc.wantStderrContain)
			assert.NotContains(t, stderr.String(), "agento11y local mode")
		})
	}
}

func TestRun_LauncherLocalFlagWithForwardedArgs(t *testing.T) {
	isolateDotenvHome(t)
	t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.com")
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	inProcessDaemon(t)

	var gotArgs []string
	withStubLauncher(t, "claude", func(_ context.Context, args []string, _ *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
		gotArgs = append([]string{}, args...)
		return nil
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"claude", "--local", "--", "--version"}, strings.NewReader(""), &stdout, &stderr)
	})
	require.Nil(t, gotExit, "stderr=%q", stderr.String())
	assert.Equal(t, []string{"--version"}, gotArgs)
}

// TestRun_LocalLaunchersShareReceiver verifies that running local launchers
// back-to-back reuses the same daemon endpoint.
func TestRun_LocalLaunchersShareReceiver(t *testing.T) {
	isolateDotenvHome(t)
	t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.com")
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	inProcessDaemon(t)

	envs := map[string]*local.LaunchEnv{}
	stubs := map[string]agentLauncher{}
	for _, name := range []string{"claude", "codex", "copilot", "opencode", "pi"} {
		stubs[name] = func(_ context.Context, _ []string, env *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
			envs[name] = env
			return nil
		}
	}
	withStubLaunchers(t, stubs)

	var stdout, stderr bytes.Buffer
	for _, name := range []string{"pi", "claude", "codex", "copilot", "opencode"} {
		stdout.Reset()
		stderr.Reset()
		gotExit := withExit(t, func() {
			run([]string{name, "--local"}, strings.NewReader(""), &stdout, &stderr)
		})
		require.Nil(t, gotExit, "launcher=%s stderr=%q", name, stderr.String())
	}

	require.Len(t, envs, 5)
	endpoint := envs["pi"].Endpoint
	for _, name := range []string{"claude", "codex", "copilot", "opencode", "pi"} {
		require.NotNil(t, envs[name], name)
		assert.Equal(t, endpoint, envs[name].Endpoint, name)
	}
}

func TestNormalizeTag(t *testing.T) {
	for _, tc := range []struct {
		in     string
		want   string
		wantOK bool
	}{
		{in: "project=hackathon", want: "project=hackathon", wantOK: true},
		{in: "  project = hackathon  ", want: "project=hackathon", wantOK: true},
		{in: "empty=", want: "empty=", wantOK: true},
		{in: "value=has=equals", want: "value=has=equals", wantOK: true},
		{in: "noequals", wantOK: false},
		{in: "=novalue", wantOK: false},
		{in: "  =trimmed", wantOK: false},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, ok := normalizeTag(tc.in)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, tc.want, got)
			}
		})
	}
}

func TestMergeTags(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing string
		flags    []string
		want     string
	}{
		{name: "no existing", existing: "", flags: []string{"project=hackathon"}, want: "project=hackathon"},
		{name: "append to existing", existing: "env=prod", flags: []string{"project=hackathon"}, want: "env=prod,project=hackathon"},
		{name: "flag overrides existing in place", existing: "project=old,env=prod", flags: []string{"project=new"}, want: "project=new,env=prod"},
		{name: "multiple flags", existing: "", flags: []string{"project=hackathon", "team=ai"}, want: "project=hackathon,team=ai"},
		{name: "drops malformed existing entries", existing: "bogus, =bad ,env=prod", flags: []string{"project=x"}, want: "env=prod,project=x"},
		{name: "last flag wins for duplicate key", existing: "", flags: []string{"k=1", "k=2"}, want: "k=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, mergeTags(tc.existing, tc.flags))
		})
	}
}

// TestRun_LauncherTagFlagSetsSigilTags checks that --tag tokens before `--`
// merge into SIGIL_TAGS for the exec'd child while args after `--` are
// forwarded untouched.
func TestRun_LauncherTagFlagSetsSigilTags(t *testing.T) {
	for _, tc := range []struct {
		name        string
		existingTag string
		argv        []string
		wantTags    string
		wantArgs    []string
	}{
		{name: "single tag no separator", argv: []string{"--tag", "project=hackathon"}, wantTags: "project=hackathon", wantArgs: nil},
		{name: "equals form", argv: []string{"--tag=project=hackathon"}, wantTags: "project=hackathon", wantArgs: nil},
		{name: "repeated with forwarded args", argv: []string{"--tag", "project=hackathon", "--tag", "team=ai", "--", "--resume"}, wantTags: "project=hackathon,team=ai", wantArgs: []string{"--resume"}},
		{name: "merges onto existing env", existingTag: "env=prod", argv: []string{"--tag", "project=hackathon"}, wantTags: "env=prod,project=hackathon", wantArgs: nil},
		{name: "overrides existing key", existingTag: "project=old", argv: []string{"--tag", "project=new"}, wantTags: "project=new", wantArgs: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.com")
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "token")
			// Register SIGIL_TAGS for cleanup so os.Setenv inside run does
			// not leak into other tests.
			t.Setenv("SIGIL_TAGS", tc.existingTag)

			var gotTags, gotPreferredTags string
			var gotArgs []string
			withStubLauncher(t, "claude", func(_ context.Context, args []string, _ *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
				gotTags = os.Getenv("SIGIL_TAGS")
				gotPreferredTags = os.Getenv("AGENTO11Y_TAGS")
				gotArgs = args
				return nil
			})

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(append([]string{"claude"}, tc.argv...), strings.NewReader(""), &stdout, &stderr)
			})
			require.Nil(t, gotExit, "stderr=%q", stderr.String())
			assert.Equal(t, tc.wantTags, gotTags)
			assert.Equal(t, tc.wantTags, gotPreferredTags, "--tag must write both spellings")
			assert.Equal(t, tc.wantArgs, gotArgs)
		})
	}
}

func TestRun_LauncherTagFlagInvalid(t *testing.T) {
	for _, tc := range []struct {
		name              string
		argv              []string
		wantStderrContain string
	}{
		{name: "missing argument", argv: []string{"--tag"}, wantStderrContain: "--tag requires a key=value argument"},
		{name: "missing argument before separator", argv: []string{"--tag", "--", "x"}, wantStderrContain: "--tag requires a key=value argument"},
		{name: "greedily consumes next token", argv: []string{"--tag", "--local"}, wantStderrContain: "invalid --tag \"--local\""},
		{name: "no equals", argv: []string{"--tag", "bogus"}, wantStderrContain: "invalid --tag \"bogus\""},
		{name: "empty key", argv: []string{"--tag", "=novalue"}, wantStderrContain: "invalid --tag \"=novalue\""},
		{name: "equals form no value separator", argv: []string{"--tag=bogus"}, wantStderrContain: "invalid --tag \"bogus\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.com")
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "token")
			withStubLauncher(t, "claude", func(_ context.Context, _ []string, _ *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
				t.Fatal("launcher must not be called for invalid --tag")
				return nil
			})

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(append([]string{"claude"}, tc.argv...), strings.NewReader(""), &stdout, &stderr)
			})
			require.NotNil(t, gotExit)
			assert.Equal(t, 2, *gotExit)
			assert.Contains(t, stderr.String(), tc.wantStderrContain)
		})
	}
}

// TestRun_LoginSubcommandFlags covers the flag surface of `agento11y login`:
// which values reach RunOpts, and which combinations the command refuses
// before it ever prompts.
func TestRun_LoginSubcommandFlags(t *testing.T) {
	cases := []struct {
		name  string
		args  []string
		stdin string
		env   map[string]string
		// stubErr is what the stubbed login.Run returns, for the cases that
		// check how the command reports an outcome rather than how it parses
		// its flags.
		stubResult login.Result
		stubErr    error
		wantExit   *int
		wantOpts   *login.RunOpts
		wantStderr []string
		denyStderr []string
	}{
		{
			name: "every value as a flag",
			args: []string{
				"login",
				"--endpoint", "https://example.invalid",
				"--tenant", "123",
				"--token", "secret-token",
				"--otlp-endpoint", "https://otlp.example",
				"--no-verify",
				"--yes",
			},
			wantOpts: &login.RunOpts{
				Endpoint:         "https://example.invalid",
				TenantID:         "123",
				Token:            "secret-token",
				OTLPEndpoint:     "https://otlp.example",
				SkipVerify:       true,
				AssumeYes:        true,
				ShowNextStep:     true,
				OfferLocal:       true,
				OfferLocalDaemon: true,
			},
		},
		{
			name:  "token from stdin loses the surrounding whitespace",
			args:  []string{"login", "--endpoint", "https://example.invalid", "--tenant", "123", "--token-stdin", "--no-verify"},
			stdin: "  secret-token  \n",
			wantOpts: &login.RunOpts{
				Endpoint:         "https://example.invalid",
				TenantID:         "123",
				Token:            "secret-token",
				SkipVerify:       true,
				ShowNextStep:     true,
				OfferLocal:       true,
				OfferLocalDaemon: true,
			},
		},
		{
			// The config file stores one value per line, so a token that
			// spans two lines would split the line it is written on.
			name:       "token from stdin spanning two lines",
			args:       []string{"login", "--endpoint", "https://example.invalid", "--tenant", "123", "--token-stdin"},
			stdin:      "first-line\nsecond-line\n",
			wantExit:   new(2),
			wantStderr: []string{"more than one line"},
		},
		{
			name:       "token from stdin without the other required flags",
			args:       []string{"login", "--token-stdin"},
			stdin:      "secret-token\n",
			wantExit:   new(2),
			wantStderr: []string{"--token-stdin", "--endpoint", "--tenant"},
		},
		{
			name:       "token from stdin without a tenant",
			args:       []string{"login", "--endpoint", "https://example.invalid", "--token-stdin"},
			stdin:      "secret-token\n",
			wantExit:   new(2),
			wantStderr: []string{"--tenant"},
		},
		{
			name:       "two token sources",
			args:       []string{"login", "--endpoint", "https://example.invalid", "--tenant", "123", "--token", "secret", "--token-stdin"},
			stdin:      "other\n",
			wantExit:   new(2),
			wantStderr: []string{"mutually exclusive"},
		},
		{
			name:       "empty stdin",
			args:       []string{"login", "--endpoint", "https://example.invalid", "--tenant", "123", "--token-stdin"},
			stdin:      "\n",
			wantExit:   new(2),
			wantStderr: []string{"no token"},
		},
		{
			name: "protocol http",
			args: []string{"login", "--protocol", "http", "--endpoint", "http://127.0.0.1:1", "--tenant", "1", "--token", "x", "--no-verify"},
			wantOpts: &login.RunOpts{
				Endpoint: "http://127.0.0.1:1", TenantID: "1", Token: "x", SkipVerify: true,
				SaveProtocol: agento11y.GenerationExportProtocolHTTP,
				ShowNextStep: true, OfferLocal: true, OfferLocalDaemon: true,
			},
		},
		{
			name: "protocol in upper case",
			args: []string{"login", "--protocol", "OTEL", "--endpoint", "http://127.0.0.1:1", "--tenant", "1", "--token", "x", "--no-verify"},
			wantOpts: &login.RunOpts{
				Endpoint: "http://127.0.0.1:1", TenantID: "1", Token: "x", SkipVerify: true,
				SaveProtocol: agento11y.GenerationExportProtocolOTel,
				ShowNextStep: true, OfferLocal: true, OfferLocalDaemon: true,
			},
		},
		{
			// grpc and none are SDK compatibility values, not choices to save.
			name:       "protocol grpc",
			args:       []string{"login", "--protocol", "grpc"},
			wantExit:   new(2),
			wantStderr: []string{"--protocol must be http or otel"},
		},
		{
			name:       "positional argument",
			args:       []string{"login", "unexpected"},
			wantExit:   new(2),
			wantStderr: []string{"unexpected arguments", "usage: agento11y login"},
		},
		{
			name:     "unknown flag",
			args:     []string{"login", "--no-such-flag"},
			wantExit: new(2),
		},
		{
			// The endpoint refused the credentials and the user did not
			// override the save, so nothing was written and the command says
			// how to save them anyway.
			name:       "credentials the endpoint refused",
			args:       []string{"login"},
			stubErr:    login.ErrNotVerified,
			wantExit:   new(1),
			wantOpts:   &login.RunOpts{ShowNextStep: true, OfferLocal: true, OfferLocalDaemon: true},
			wantStderr: []string{"nothing was saved", "--yes"},
		},
		{
			name:       "local-only result prints the next launcher step",
			args:       []string{"login"},
			stubResult: login.Result{LocalMode: true, UsesLocalDaemon: true},
			wantOpts:   &login.RunOpts{ShowNextStep: true, OfferLocal: true, OfferLocalDaemon: true},
			wantStderr: []string{"agento11y claude", "capture sessions locally"},
		},
		{
			name:       "local daemon with Cloud does not print the local-only step",
			args:       []string{"login"},
			stubResult: login.Result{UsesLocalDaemon: true},
			wantOpts:   &login.RunOpts{ShowNextStep: true, OfferLocal: true, OfferLocalDaemon: true},
			denyStderr: []string{"capture sessions locally"},
		},
		{
			name:     "invalid local value still offers destination",
			args:     []string{"login"},
			env:      map[string]string{"AGENTO11Y_LOCAL": "maybe"},
			wantOpts: &login.RunOpts{ShowNextStep: true, OfferLocal: true, OfferLocalDaemon: true},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isolateDotenvHome(t)
			for key, value := range c.env {
				t.Setenv(key, value)
			}
			var got *login.RunOpts
			withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
				got = &opts
				return c.stubResult, c.stubErr
			})

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(c.args, strings.NewReader(c.stdin), &stdout, &stderr)
			})
			switch {
			case c.wantExit == nil && gotExit != nil:
				t.Fatalf("exit = %d, want no exit (stderr: %s)", *gotExit, stderr.String())
			case c.wantExit != nil && (gotExit == nil || *gotExit != *c.wantExit):
				t.Fatalf("exit = %v, want %d", gotExit, *c.wantExit)
			}
			for _, want := range c.wantStderr {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr missing %q:\n%s", want, stderr.String())
				}
			}
			for _, deny := range c.denyStderr {
				if strings.Contains(stderr.String(), deny) {
					t.Errorf("stderr contains %q:\n%s", deny, stderr.String())
				}
			}
			if c.wantOpts == nil {
				if got != nil {
					t.Errorf("login ran with %+v, want no run at all", *got)
				}
				return
			}
			if got == nil {
				t.Fatalf("login did not run (stderr: %s)", stderr.String())
			}
			want := *c.wantOpts
			// Stderr, Logger, and Stdin are wiring, not user input.
			if got.Endpoint != want.Endpoint || got.TenantID != want.TenantID || got.Token != want.Token ||
				got.OTLPEndpoint != want.OTLPEndpoint || got.SkipVerify != want.SkipVerify ||
				got.AssumeYes != want.AssumeYes || got.ShowNextStep != want.ShowNextStep ||
				got.OfferLocal != want.OfferLocal || got.OfferLocalDaemon != want.OfferLocalDaemon ||
				got.SaveProtocol != want.SaveProtocol {
				t.Errorf("RunOpts =\n%+v\nwant\n%+v", *got, want)
			}
		})
	}
}

// TestRun_LauncherAutoLoginKeepsNextStepQuiet pins the automatic login the
// launchers fire: same flow, no next-step hint, and no flag-supplied values.
func TestRun_LauncherAutoLoginKeepsNextStepQuiet(t *testing.T) {
	isolateDotenvHome(t)
	t.Setenv("SIGIL_ENDPOINT", "")
	t.Setenv("SIGIL_AUTH_TENANT_ID", "")
	t.Setenv("SIGIL_AUTH_TOKEN", "")

	var got *login.RunOpts
	withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
		got = &opts
		return login.Result{}, login.ErrNotInteractive
	})
	withStubLauncher(t, "pi", func(context.Context, []string, *local.LaunchEnv, io.Reader, io.Writer, io.Writer, *log.Logger, string) error {
		return nil
	})

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"pi", "--"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("exit = %v, want no exit", *gotExit)
	}
	if got == nil {
		t.Fatal("auto-login did not run")
	}
	if got.ShowNextStep {
		t.Error("auto-login must leave ShowNextStep false")
	}
	if !got.OfferLocalDaemon {
		t.Error("auto-login must offer the local daemon Cloud preference")
	}
	if got.SkipVerify || got.AssumeYes {
		t.Errorf("auto-login must verify and must not assume yes: %+v", *got)
	}
	if got.Endpoint != "" || got.TenantID != "" || got.Token != "" || got.OTLPEndpoint != "" {
		t.Errorf("auto-login must supply no explicit values: %+v", *got)
	}
}

// TestReadBlock checks the size cap that stops `yes | agento11y login` from
// reading forever, and the hint printed while a pipe stays open and silent.
func TestReadBlock(t *testing.T) {
	var stderr bytes.Buffer
	if _, err := readBlock(strings.NewReader(strings.Repeat("y\n", maxBlockBytes)), "stdin", &stderr); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("oversized block: err = %v, want a size error", err)
	}
	if got, err := readBlock(strings.NewReader(strings.Repeat("y", maxBlockBytes)), "stdin", &stderr); err != nil || len(got) != maxBlockBytes {
		t.Errorf("block of exactly the cap: len = %d, err = %v, want it read whole", len(got), err)
	}
	if _, err := readBlock(strings.NewReader(strings.Repeat("y", maxBlockBytes+1)), "stdin", &stderr); err == nil || !strings.Contains(err.Error(), "larger than 64 KiB") {
		t.Errorf("block one byte over the cap: err = %v, want a size error", err)
	}

	old := blockWaitHint
	blockWaitHint = time.Millisecond
	t.Cleanup(func() { blockWaitHint = old })
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	hinted := &syncBuffer{}
	done := make(chan string)
	go func() {
		data, _ := readBlock(r, "team.env", hinted)
		done <- data
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(hinted.String(), "waiting for the environment block from team.env") {
		if time.Now().After(deadline) {
			t.Fatal("no hint while the pipe stayed open")
		}
		time.Sleep(time.Millisecond)
	}
	_, _ = w.WriteString("AGENTO11Y_AUTH_TOKEN=glc_x\n")
	_ = w.Close()
	if got := <-done; got != "AGENTO11Y_AUTH_TOKEN=glc_x\n" {
		t.Errorf("block = %q after the pipe closed", got)
	}
}

// TestRun_LoginEnvFile checks where login takes an environment block from,
// --env-file with a path or -, and the inputs it refuses before login runs.
// A bare `login` never reads stdin as a block: a pipe that stays open would
// hang it, where it used to fail at once.
func TestRun_LoginEnvFile(t *testing.T) {
	const block = "AGENTO11Y_AUTH_TOKEN=glc_x\n"
	file := filepath.Join(t.TempDir(), "team.env")
	if err := os.WriteFile(file, []byte(block), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name       string
		args       []string
		stdin      string
		wantBlock  string
		wantToken  string
		wantExit   *int
		wantStderr string
	}{
		{name: "file path", args: []string{"login", "--env-file", file}, wantBlock: block},
		{name: "dash reads stdin", args: []string{"login", "--env-file", "-"}, stdin: block, wantBlock: block},
		{name: "piped stdin without the flag is not read", args: []string{"login"}, stdin: block},
		{name: "file plus token on stdin", args: []string{"login", "--env-file", file, "--token-stdin"}, stdin: "glc_mine\n", wantBlock: block, wantToken: "glc_mine"},
		{name: "two stdin readers", args: []string{"login", "--env-file", "-", "--token-stdin"}, stdin: block, wantExit: new(2), wantStderr: "pass one"},
		{name: "empty stdin with dash", args: []string{"login", "--env-file", "-"}, stdin: "\n", wantExit: new(1), wantStderr: "no environment block"},
		{name: "missing file", args: []string{"login", "--env-file", file + ".missing"}, wantExit: new(1), wantStderr: "could not read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			isolateDotenvHome(t)
			var got *login.RunOpts
			withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
				got = &opts
				return login.Result{}, nil
			})
			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(c.args, strings.NewReader(c.stdin), &stdout, &stderr)
			})
			if c.wantExit != nil {
				if gotExit == nil || *gotExit != *c.wantExit || got != nil {
					t.Fatalf("exit = %v, login ran = %v; want exit %d and no run", gotExit, got != nil, *c.wantExit)
				}
				if !strings.Contains(stderr.String(), c.wantStderr) {
					t.Errorf("stderr missing %q:\n%s", c.wantStderr, stderr.String())
				}
				return
			}
			if got == nil || got.Block != c.wantBlock || got.Token != c.wantToken {
				t.Fatalf("login opts = %+v, want Block %q and Token %q", got, c.wantBlock, c.wantToken)
			}
		})
	}
}

// syncBuffer is a bytes.Buffer safe for the hint timer's goroutine to write
// while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestRun_LauncherDefaultLocalAsksFirst covers local mode on by default. A
// first launch with no destination still asks where sessions go and is local
// only when the question goes unanswered. A launch that has a Cloud
// destination is local without asking, and the daemon forwards to Cloud. A
// receiver that will not start falls back to that destination instead of
// stopping the launch, because nobody asked for the session to stay local.
func TestRun_LauncherDefaultLocalAsksFirst(t *testing.T) {
	for _, tc := range []struct {
		name         string
		credentials  bool
		loginResult  login.Result
		loginErr     error
		startErr     error
		wantLogins   int
		wantLocal    bool
		wantFallback bool
	}{
		{name: "unanswered setup goes local", loginErr: login.ErrNotInteractive, wantLogins: 1, wantLocal: true},
		{name: "aborted setup goes local", loginErr: login.ErrAborted, wantLogins: 1, wantLocal: true},
		{name: "setup that picks Cloud stays Cloud", wantLogins: 1},
		{name: "Cloud destination goes local without asking", credentials: true, wantLocal: true},
		{name: "receiver failure falls back to the Cloud destination", credentials: true, startErr: errors.New("bind failed"), wantFallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDotenvHome(t)
			withStubPreflights(t, nil)
			if tc.credentials {
				t.Setenv("AGENTO11Y_PROTOCOL", "http")
				t.Setenv("AGENTO11Y_ENDPOINT", "https://cloud.example.test")
				t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "tenant")
				t.Setenv("AGENTO11Y_AUTH_TOKEN", "token")
			}
			_, daemonURL, starts := inProcessDaemonWithStartCount(t)
			if tc.startErr != nil {
				t.Cleanup(local.SetStartDaemonForTesting(func(context.Context, string, *log.Logger) (*local.Status, error) {
					*starts++
					return nil, tc.startErr
				}))
			}
			logins := 0
			withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
				logins++
				assert.True(t, opts.OfferLocal, "the first launch offers local mode")
				return tc.loginResult, tc.loginErr
			})
			var gotEnv *local.LaunchEnv
			called := false
			withStubLauncher(t, "claude", func(_ context.Context, _ []string, env *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
				called = true
				gotEnv = env
				return nil
			})

			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run([]string{"claude"}, strings.NewReader(""), &stdout, &stderr)
			})
			require.Nil(t, gotExit, "stderr=%q", stderr.String())
			require.True(t, called, "launcher was not called")
			assert.Equal(t, tc.wantLogins, logins, "setup prompts")
			if tc.wantLocal {
				require.NotNil(t, gotEnv, "stderr=%q", stderr.String())
				assert.Equal(t, daemonURL, gotEnv.Endpoint)
				return
			}
			assert.Nil(t, gotEnv)
			if tc.wantFallback {
				assert.Equal(t, 1, *starts)
				assert.Contains(t, stderr.String(), "running this session against the configured endpoint instead")
			} else {
				assert.Zero(t, *starts, "a Cloud session must not start the receiver")
			}
		})
	}
}

// Local mode on only by default does not replace the configured collector in
// validation: the daemon forwards to it, so a malformed one is still refused
// before Grok Build's hooks are installed.
func TestRun_CursorDefaultLocalStillChecksTheCollector(t *testing.T) {
	isolateDotenvHome(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", "https://example.com#")
	withStubCursorInstall(t, func(io.Writer, io.Writer, *log.Logger) error {
		t.Fatal("malformed collector must not install hooks")
		return nil
	})
	withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
		t.Fatal("malformed collector must not prompt")
		return login.Result{}, nil
	})
	var stdout, stderr bytes.Buffer
	code := withExit(t, func() { run([]string{"cursor", "install"}, strings.NewReader(""), &stdout, &stderr) })
	require.NotNil(t, code, "stderr=%q", stderr.String())
	assert.Equal(t, 1, *code)
}
