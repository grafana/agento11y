package pi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLaunch_MissingPiBinary(t *testing.T) {
	withLookPath(t, func(string) (string, error) { return "", exec.ErrNotFound })

	err := Launch(context.Background(), nil, nil, strings.NewReader(""), io.Discard, io.Discard, nopLogger(), "dev")
	if err == nil || !strings.Contains(err.Error(), "pi CLI not found") {
		t.Fatalf("err = %v, want contains \"pi CLI not found\"", err)
	}
}

func TestLaunch_SkipsInstallWhenPackagePresent(t *testing.T) {
	dir := t.TempDir()
	writeSettings(t, dir, `{"packages":["npm:@grafana/agento11y-pi"]}`)
	t.Setenv("PI_CODING_AGENT_DIR", dir)

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/pi", nil })
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		t.Fatal("runInstall must not be called when package is already present")
		return nil
	})

	var execArgv []string
	withExecFn(t, func(_ string, argv []string, _ []string) error {
		execArgv = append([]string{}, argv...)
		return nil
	})

	var stderr bytes.Buffer
	if err := Launch(context.Background(), []string{"--print", "hi"}, nil, strings.NewReader(""), io.Discard, &stderr, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	if !reflect.DeepEqual(execArgv, []string{"/usr/local/bin/pi", "--print", "hi"}) {
		t.Fatalf("exec argv = %v", execArgv)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr non-empty: %q", stderr.String())
	}
}

// A settings file that still references the pre-rename @grafana/sigil-pi
// package is migrated to the renamed package before Bootstrap runs: the old
// package is frozen on npm, so a legacy entry never sees updates again. The
// runPi stub does not rewrite the settings file, so the Bootstrap probe still
// sees the legacy entry as installed afterwards — runInstall must never fire.
func TestLaunch_MigratesLegacyInstall(t *testing.T) {
	const (
		binPath        = "/usr/local/bin/pi"
		removeGlobal   = "remove npm:@grafana/sigil-pi"
		installGlobal  = "install npm:@grafana/agento11y-pi"
		removeProject  = removeGlobal + " -l"
		installProject = installGlobal + " -l"
	)

	cases := []struct {
		name      string
		global    string // global settings.json contents ("" = don't create)
		project   string // <cwd>/.pi/settings.json contents ("" = don't create)
		localPkg  string // package.json written to <globalDir>/local-plugin
		piErrs    map[string]error
		missingPi bool

		wantPiCalls  []string
		wantStderr   []string
		wantNoStderr []string
		wantErr      string
	}{
		{
			name:        "bare legacy entry in global settings",
			global:      `{"packages":["npm:@grafana/sigil-pi"]}`,
			wantPiCalls: []string{removeGlobal, installGlobal},
			wantStderr:  []string{"migrating npm:@grafana/sigil-pi to npm:@grafana/agento11y-pi"},
		},
		{
			name:        "pinned legacy entry",
			global:      `{"packages":["npm:@grafana/sigil-pi@0.17.0"]}`,
			wantPiCalls: []string{removeGlobal, installGlobal},
		},
		{
			name:        "object-shaped legacy entry",
			global:      `{"packages":[{"source":"npm:@grafana/sigil-pi@0.17.0"}]}`,
			wantPiCalls: []string{removeGlobal, installGlobal},
		},
		{
			name:        "project-scope legacy entry uses -l",
			global:      `{"packages":[]}`,
			project:     `{"packages":["npm:@grafana/sigil-pi@0.17.0"]}`,
			wantPiCalls: []string{removeProject, installProject},
		},
		{
			name:        "legacy entries in both scopes migrate both",
			global:      `{"packages":["npm:@grafana/sigil-pi"]}`,
			project:     `{"packages":["npm:@grafana/sigil-pi"]}`,
			wantPiCalls: []string{removeGlobal, installGlobal, removeProject, installProject},
		},
		{
			name:        "both names present removes only the legacy entry",
			global:      `{"packages":["npm:@grafana/sigil-pi","npm:@grafana/agento11y-pi"]}`,
			wantPiCalls: []string{removeGlobal},
		},
		{
			name:         "local-path legacy checkout is left alone",
			global:       `{"packages":["./local-plugin"]}`,
			localPkg:     `{"name":"@grafana/sigil-pi"}`,
			wantNoStderr: []string{"migrating"},
		},
		{
			name:        "remove failure skips install and continues",
			global:      `{"packages":["npm:@grafana/sigil-pi"]}`,
			piErrs:      map[string]error{removeGlobal: errors.New("remove boom")},
			wantPiCalls: []string{removeGlobal},
			wantStderr: []string{
				"migration of npm:@grafana/sigil-pi failed",
				"remove boom",
				"pi remove npm:@grafana/sigil-pi",
				"pi install npm:@grafana/agento11y-pi",
			},
		},
		{
			name:        "remove failure in project scope hints -l",
			global:      `{"packages":[]}`,
			project:     `{"packages":["npm:@grafana/sigil-pi"]}`,
			piErrs:      map[string]error{removeProject: errors.New("remove boom")},
			wantPiCalls: []string{removeProject},
			wantStderr: []string{
				"pi remove npm:@grafana/sigil-pi -l",
				"pi install npm:@grafana/agento11y-pi -l",
			},
		},
		{
			name:        "install failure continues",
			global:      `{"packages":["npm:@grafana/sigil-pi"]}`,
			piErrs:      map[string]error{installGlobal: errors.New("install boom")},
			wantPiCalls: []string{removeGlobal, installGlobal},
			wantStderr: []string{
				"install boom",
				"pi install npm:@grafana/agento11y-pi",
			},
		},
		{
			name:         "missing pi binary skips migration silently",
			global:       `{"packages":["npm:@grafana/sigil-pi"]}`,
			missingPi:    true,
			wantNoStderr: []string{"migrating"},
			wantErr:      "pi CLI not found",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			globalDir := t.TempDir()
			projectRoot := t.TempDir()
			if tc.global != "" {
				writeSettings(t, globalDir, tc.global)
			}
			if tc.project != "" {
				projectPiDir := filepath.Join(projectRoot, ".pi")
				if err := os.MkdirAll(projectPiDir, 0o755); err != nil {
					t.Fatalf("mkdir project .pi: %v", err)
				}
				writeSettings(t, projectPiDir, tc.project)
			}
			if tc.localPkg != "" {
				pkgDir := filepath.Join(globalDir, "local-plugin")
				if err := os.MkdirAll(pkgDir, 0o755); err != nil {
					t.Fatalf("mkdir local plugin: %v", err)
				}
				if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(tc.localPkg), 0o600); err != nil {
					t.Fatalf("write local package.json: %v", err)
				}
			}
			t.Setenv("PI_CODING_AGENT_DIR", globalDir)
			t.Chdir(projectRoot)

			if tc.missingPi {
				withLookPath(t, func(string) (string, error) { return "", exec.ErrNotFound })
			} else {
				withLookPath(t, func(string) (string, error) { return binPath, nil })
			}
			withRunInstall(t, func(context.Context, string, io.Writer) error {
				t.Error("runInstall must not be called: the probe still sees a registered entry")
				return nil
			})

			var piCalls []string
			withRunPi(t, func(_ context.Context, bin string, _ io.Writer, args ...string) error {
				if bin != binPath {
					t.Errorf("runPi bin = %q, want %q", bin, binPath)
				}
				call := strings.Join(args, " ")
				piCalls = append(piCalls, call)
				return tc.piErrs[call]
			})

			execCalled := false
			withExecFn(t, func(string, []string, []string) error {
				execCalled = true
				return nil
			})

			var stderr bytes.Buffer
			err := Launch(context.Background(), nil, nil, strings.NewReader(""), io.Discard, &stderr, nopLogger(), "dev")

			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want contains %q", err, tc.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("Launch returned err: %v", err)
				}
				if !execCalled {
					t.Error("execFn was not called: migration must never block the launch")
				}
			}
			if !reflect.DeepEqual(piCalls, tc.wantPiCalls) {
				t.Errorf("pi calls = %v, want %v", piCalls, tc.wantPiCalls)
			}
			for _, want := range tc.wantStderr {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr missing %q: %q", want, stderr.String())
				}
			}
			for _, notWant := range tc.wantNoStderr {
				if strings.Contains(stderr.String(), notWant) {
					t.Errorf("stderr must not contain %q: %q", notWant, stderr.String())
				}
			}
		})
	}
}

func TestLaunch_RunsInstallWhenPackageMissing(t *testing.T) {
	dir := t.TempDir()
	writeSettings(t, dir, `{"packages":[]}`)
	t.Setenv("PI_CODING_AGENT_DIR", dir)

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/pi", nil })

	installCalls := 0
	withRunInstall(t, func(_ context.Context, bin string, _ io.Writer) error {
		installCalls++
		if bin != "/usr/local/bin/pi" {
			t.Errorf("install bin = %q, want /usr/local/bin/pi", bin)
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
	if !strings.Contains(stderr.String(), "installing "+PluginSource) {
		t.Fatalf("stderr missing install message: %q", stderr.String())
	}
}

func TestInstall(t *testing.T) {
	t.Run("already installed does not need host", func(t *testing.T) {
		dir := t.TempDir()
		writeSettings(t, dir, `{"packages":["npm:@grafana/agento11y-pi"]}`)
		t.Setenv("PI_CODING_AGENT_DIR", dir)
		withLookPath(t, func(string) (string, error) { return "", exec.ErrNotFound })
		withRunInstall(t, func(context.Context, string, io.Writer) error {
			t.Fatal("install must not run when the extension is registered")
			return nil
		})

		changed, err := Install(context.Background(), io.Discard, nopLogger())
		require.NoError(t, err)
		assert.False(t, changed)
	})

	t.Run("missing host is reported", func(t *testing.T) {
		dir := t.TempDir()
		writeSettings(t, dir, `{"packages":[]}`)
		t.Setenv("PI_CODING_AGENT_DIR", dir)
		withLookPath(t, func(string) (string, error) { return "", exec.ErrNotFound })

		changed, err := Install(context.Background(), io.Discard, nopLogger())
		assert.False(t, changed)
		assert.ErrorIs(t, err, ErrCLINotFound)
	})

	t.Run("legacy package with missing host defers migration", func(t *testing.T) {
		dir := t.TempDir()
		writeSettings(t, dir, `{"packages":["npm:@grafana/sigil-pi@0.17.0"]}`)
		t.Setenv("PI_CODING_AGENT_DIR", dir)
		withLookPath(t, func(string) (string, error) { return "", exec.ErrNotFound })
		withRunPi(t, func(context.Context, string, io.Writer, ...string) error {
			t.Fatal("migration must not run while pi is absent")
			return nil
		})

		changed, err := Install(context.Background(), io.Discard, nopLogger())
		assert.False(t, changed)
		assert.ErrorIs(t, err, ErrCLINotFound)
	})

	t.Run("legacy package that remains after migration reports a retryable error", func(t *testing.T) {
		dir := t.TempDir()
		writeSettings(t, dir, `{"packages":["npm:@grafana/sigil-pi@0.17.0"]}`)
		t.Setenv("PI_CODING_AGENT_DIR", dir)
		withLookPath(t, func(string) (string, error) { return "/usr/local/bin/pi", nil })
		withRunPi(t, func(context.Context, string, io.Writer, ...string) error {
			return errors.New("registry unavailable")
		})

		changed, err := Install(context.Background(), io.Discard, nopLogger())
		assert.False(t, changed)
		assert.ErrorContains(t, err, "legacy pi extension npm:@grafana/sigil-pi is still registered after migration")
	})

	t.Run("installs without launching host", func(t *testing.T) {
		dir := t.TempDir()
		writeSettings(t, dir, `{"packages":[]}`)
		t.Setenv("PI_CODING_AGENT_DIR", dir)
		withLookPath(t, func(string) (string, error) { return "/usr/local/bin/pi", nil })
		calls := 0
		withRunInstall(t, func(_ context.Context, bin string, _ io.Writer) error {
			calls++
			if bin != "/usr/local/bin/pi" {
				t.Fatalf("bin = %q", bin)
			}
			return nil
		})

		changed, err := Install(context.Background(), io.Discard, nopLogger())
		require.NoError(t, err)
		assert.True(t, changed)
		assert.Equal(t, 1, calls)
	})
}

// A failed `pi install` should not block the user's session. The launcher
// must print the failure and a manual-retry hint on stderr, then still exec
// pi so the workflow keeps moving (just without agento11y capture).
func TestLaunch_InstallFailureContinuesToExec(t *testing.T) {
	dir := t.TempDir()
	writeSettings(t, dir, `{"packages":[]}`)
	t.Setenv("PI_CODING_AGENT_DIR", dir)

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/pi", nil })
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
	if !strings.Contains(got, "install of "+PluginSource+" failed") {
		t.Fatalf("stderr missing failure message: %q", got)
	}
	if !strings.Contains(got, "network down") {
		t.Fatalf("stderr missing underlying error: %q", got)
	}
	if !strings.Contains(got, "pi install "+PluginSource) {
		t.Fatalf("stderr missing manual install hint: %q", got)
	}
}

func TestLaunch_LocalInjectsEnvAndForwardsArgs(t *testing.T) {
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/memories:status", r.URL.RequestURI())
		_, _ = io.WriteString(w, `{"enabled":true,"notes":true,"pi":true}`)
	}))
	defer receiver.Close()
	t.Setenv("AGENTO11Y_MEMORY_RECEIVER", "stale")
	t.Setenv("_AGENTO11Y_PI_MEMORY_RECEIVER", "stale")
	dir := t.TempDir()
	writeSettings(t, dir, `{"packages":["npm:@grafana/agento11y-pi"]}`)
	t.Setenv("PI_CODING_AGENT_DIR", dir)

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/pi", nil })
	withRunInstall(t, func(context.Context, string, io.Writer) error {
		t.Fatal("runInstall must not be called when plugin is already present")
		return nil
	})
	// Clear cloud creds inherited from the host shell so the placeholder
	// branch fires. User-set values are preserved by design — that's
	// covered in TestLaunch_NormalModeDoesNotInjectLocalEnv.
	t.Setenv("SIGIL_AUTH_TENANT_ID", "")
	t.Setenv("SIGIL_AUTH_TOKEN", "")
	// Local forces full content on this machine regardless of the configured
	// Cloud capture mode, so a preset value here must be overridden to full.
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "no_tool_content")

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
	if err := Launch(context.Background(), []string{"--print", "hi"}, localEnv, strings.NewReader(""), io.Discard, io.Discard, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	if !reflect.DeepEqual(execArgv, []string{"/usr/local/bin/pi", "--print", "hi"}) {
		t.Fatalf("exec argv = %v", execArgv)
	}
	got := envToMap(execEnv)
	assert.NotContains(t, got, "AGENTO11Y_MEMORY_RECEIVER")
	assert.Equal(t, receiver.URL, got["_AGENTO11Y_PI_MEMORY_RECEIVER"])
	if got["SIGIL_ENDPOINT"] != receiver.URL {
		t.Errorf("SIGIL_ENDPOINT = %q", got["SIGIL_ENDPOINT"])
	}
	if got["SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT"] != receiver.URL+"/otlp" {
		t.Errorf("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT = %q", got["SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT"])
	}
	if got["SIGIL_AUTH_TENANT_ID"] != "local" || got["SIGIL_AUTH_TOKEN"] != "local" {
		t.Errorf("placeholder auth missing: tenant=%q token=%q", got["SIGIL_AUTH_TENANT_ID"], got["SIGIL_AUTH_TOKEN"])
	}
	// Local always captures full content; the configured Cloud capture mode is
	// overridden for the local session.
	if got["SIGIL_CONTENT_CAPTURE_MODE"] != "full" {
		t.Errorf("SIGIL_CONTENT_CAPTURE_MODE = %q, want full (local forces full content)", got["SIGIL_CONTENT_CAPTURE_MODE"])
	}
}

func TestLaunch_LocalDefaultsFullContentWhenUnset(t *testing.T) {
	dir := t.TempDir()
	writeSettings(t, dir, `{"packages":["npm:@grafana/agento11y-pi"]}`)
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "")

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/pi", nil })

	var execEnv []string
	withExecFn(t, func(_ string, _ []string, env []string) error {
		execEnv = append([]string{}, env...)
		return nil
	})

	receiver := httptest.NewServer(http.NotFoundHandler())
	defer receiver.Close()
	localEnv := &local.LaunchEnv{
		Endpoint:     receiver.URL,
		OTLPEndpoint: receiver.URL + "/otlp",
	}
	if err := Launch(context.Background(), nil, localEnv, strings.NewReader(""), io.Discard, io.Discard, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	got := envToMap(execEnv)
	if got["SIGIL_CONTENT_CAPTURE_MODE"] != "full" {
		t.Errorf("SIGIL_CONTENT_CAPTURE_MODE = %q, want full (default in local mode)", got["SIGIL_CONTENT_CAPTURE_MODE"])
	}
}

func TestLaunch_NormalModeDoesNotInjectLocalEnv(t *testing.T) {
	dir := t.TempDir()
	writeSettings(t, dir, `{"packages":["npm:@grafana/agento11y-pi"]}`)
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	t.Setenv("AGENTO11Y_MEMORY_RECEIVER", "stale")
	t.Setenv("_AGENTO11Y_PI_MEMORY_RECEIVER", "stale")
	t.Setenv("SIGIL_ENDPOINT", "https://cloud.example.com")
	t.Setenv("SIGIL_AUTH_TENANT_ID", "real-tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "real-token")

	withLookPath(t, func(string) (string, error) { return "/usr/local/bin/pi", nil })

	var execEnv []string
	withExecFn(t, func(_ string, _ []string, env []string) error {
		execEnv = append([]string{}, env...)
		return nil
	})

	if err := Launch(context.Background(), nil, nil, strings.NewReader(""), io.Discard, io.Discard, nopLogger(), "dev"); err != nil {
		t.Fatalf("Launch returned err: %v", err)
	}
	got := envToMap(execEnv)
	assert.NotContains(t, got, "AGENTO11Y_MEMORY_RECEIVER")
	assert.NotContains(t, got, "_AGENTO11Y_PI_MEMORY_RECEIVER")
	if got["SIGIL_ENDPOINT"] != "https://cloud.example.com" {
		t.Errorf("SIGIL_ENDPOINT changed in normal mode: %q", got["SIGIL_ENDPOINT"])
	}
	if got["SIGIL_AUTH_TENANT_ID"] != "real-tenant" {
		t.Errorf("auth changed in normal mode: %q", got["SIGIL_AUTH_TENANT_ID"])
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

func TestPluginInstalled_RecognisesBothShapes(t *testing.T) {
	// localPluginDir is a sibling directory referenced by relative-path test
	// cases. It is materialised below before each subtest runs.
	const localPluginDir = "local-plugin"

	cases := []struct {
		name     string
		write    bool
		contents string
		// localPkg, when non-empty, is written to <tmpdir>/local-plugin/package.json
		// so relative/absolute path entries in `contents` resolve to a real package.
		localPkg string
		want     bool
		wantErr  bool
	}{
		{
			name:     "string entry matches",
			write:    true,
			contents: `{"packages":["npm:@grafana/agento11y-pi"]}`,
			want:     true,
		},
		{
			name:     "object entry matches",
			write:    true,
			contents: `{"packages":[{"source":"npm:@grafana/agento11y-pi","alias":"sigil"}]}`,
			want:     true,
		},
		{
			name:     "versioned npm string matches",
			write:    true,
			contents: `{"packages":["npm:@grafana/agento11y-pi@0.1.1"]}`,
			want:     true,
		},
		{
			name:     "versioned npm object matches",
			write:    true,
			contents: `{"packages":[{"source":"npm:@grafana/agento11y-pi@1.0.0-rc.3"}]}`,
			want:     true,
		},
		{
			name:     "npm dist-tag matches",
			write:    true,
			contents: `{"packages":["npm:@grafana/agento11y-pi@next"]}`,
			want:     true,
		},
		{
			name:     "legacy string entry matches",
			write:    true,
			contents: `{"packages":["npm:@grafana/sigil-pi"]}`,
			want:     true,
		},
		{
			name:     "legacy versioned npm string matches",
			write:    true,
			contents: `{"packages":["npm:@grafana/sigil-pi@0.17.0"]}`,
			want:     true,
		},
		{
			name:     "legacy local path matches",
			write:    true,
			contents: `{"packages":["./local-plugin"]}`,
			localPkg: `{"name":"@grafana/sigil-pi"}`,
			want:     true,
		},
		{
			name:     "similar npm name does not match",
			write:    true,
			contents: `{"packages":["npm:@grafana/agento11y-pi-extra","npm:@grafana/agento11y-pi-extra@1.0.0"]}`,
			want:     false,
		},
		{
			name:     "relative local path matches",
			write:    true,
			contents: `{"packages":["./local-plugin"]}`,
			localPkg: `{"name":"@grafana/agento11y-pi"}`,
			want:     true,
		},
		{
			name:     "relative local path with wrong name does not match",
			write:    true,
			contents: `{"packages":["./local-plugin"]}`,
			localPkg: `{"name":"@grafana/other"}`,
			want:     false,
		},
		{
			name:     "missing local path does not match and does not error",
			write:    true,
			contents: `{"packages":["/does/not/exist","./also-missing"]}`,
			want:     false,
		},
		{
			name:     "git source does not match",
			write:    true,
			contents: `{"packages":["git:github.com/grafana/agento11y"]}`,
			want:     false,
		},
		{
			name:     "unrelated entries do not match",
			write:    true,
			contents: `{"packages":["npm:other-pkg",{"source":"npm:another"}]}`,
			want:     false,
		},
		{
			name:     "empty packages list",
			write:    true,
			contents: `{"packages":[]}`,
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
			contents: `{"packages":[`,
			wantErr:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.write {
				writeSettings(t, dir, tc.contents)
			}
			if tc.localPkg != "" {
				pkgDir := filepath.Join(dir, localPluginDir)
				if err := os.MkdirAll(pkgDir, 0o755); err != nil {
					t.Fatalf("mkdir local plugin: %v", err)
				}
				if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(tc.localPkg), 0o600); err != nil {
					t.Fatalf("write local package.json: %v", err)
				}
			}
			t.Setenv("PI_CODING_AGENT_DIR", dir)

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

func TestPluginInstalled_ProjectScope(t *testing.T) {
	// Project-scoped installs (`pi install -l`) land in <cwd>/.pi/settings.json
	// rather than the global file. The launcher must consider those installed
	// too — otherwise it re-runs `pi install` on every invocation, writing
	// to the global file the user explicitly chose to avoid.
	cases := []struct {
		name    string
		global  string // contents of global settings.json ("" = don't create)
		project string // contents of <cwd>/.pi/settings.json ("" = don't create)
		want    bool
		wantErr bool
	}{
		{
			name:    "project-only install matches",
			global:  `{"packages":[]}`,
			project: `{"packages":["npm:@grafana/agento11y-pi"]}`,
			want:    true,
		},
		{
			name:    "project-only versioned install matches",
			global:  `{"packages":[]}`,
			project: `{"packages":["npm:@grafana/agento11y-pi@0.1.1"]}`,
			want:    true,
		},
		{
			name:    "global wins without consulting project",
			global:  `{"packages":["npm:@grafana/agento11y-pi"]}`,
			project: `{"packages":[]}`,
			want:    true,
		},
		{
			name:    "both scopes have it",
			global:  `{"packages":["npm:@grafana/agento11y-pi"]}`,
			project: `{"packages":["npm:@grafana/agento11y-pi@0.2.0"]}`,
			want:    true,
		},
		{
			name:    "neither scope has it",
			global:  `{"packages":["npm:other"]}`,
			project: `{"packages":["npm:another"]}`,
			want:    false,
		},
		{
			name:    "project file absent falls back to global only",
			global:  `{"packages":["npm:@grafana/agento11y-pi"]}`,
			project: "",
			want:    true,
		},
		{
			name:    "project file absent and global lacks plugin",
			global:  `{"packages":[]}`,
			project: "",
			want:    false,
		},
		{
			name:    "malformed project settings surfaces error",
			global:  `{"packages":[]}`,
			project: `{"packages":[`,
			wantErr: true,
		},
		{
			name:    "global file absent, project has plugin",
			global:  "",
			project: `{"packages":["npm:@grafana/agento11y-pi"]}`,
			want:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			globalDir := t.TempDir()
			projectRoot := t.TempDir()
			if tc.global != "" {
				writeSettings(t, globalDir, tc.global)
			}
			if tc.project != "" {
				projectPiDir := filepath.Join(projectRoot, ".pi")
				if err := os.MkdirAll(projectPiDir, 0o755); err != nil {
					t.Fatalf("mkdir project .pi: %v", err)
				}
				writeSettings(t, projectPiDir, tc.project)
			}
			t.Setenv("PI_CODING_AGENT_DIR", globalDir)
			t.Chdir(projectRoot)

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

func TestPluginInstalled_ProjectScopeLocalPath(t *testing.T) {
	// Relative paths in project settings resolve against the project .pi dir,
	// not the global one. Make sure that resolution works end to end.
	globalDir := t.TempDir()
	projectRoot := t.TempDir()

	projectPiDir := filepath.Join(projectRoot, ".pi")
	if err := os.MkdirAll(projectPiDir, 0o755); err != nil {
		t.Fatalf("mkdir project .pi: %v", err)
	}
	// Local plugin sits at <projectRoot>/.pi/local-plugin/, referenced as
	// "./local-plugin" from <projectRoot>/.pi/settings.json.
	pkgDir := filepath.Join(projectPiDir, "local-plugin")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir local plugin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"name":"@grafana/agento11y-pi"}`), 0o600); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
	writeSettings(t, projectPiDir, `{"packages":["./local-plugin"]}`)

	t.Setenv("PI_CODING_AGENT_DIR", globalDir)
	t.Chdir(projectRoot)

	got, err := pluginInstalled()
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !got {
		t.Fatal("relative local path in project settings should match")
	}
}

func TestPluginInstalled_AbsoluteLocalPath(t *testing.T) {
	// Absolute paths are resolved as-is, independent of settingsDir.
	dir := t.TempDir()
	pkgDir := filepath.Join(t.TempDir(), "agento11y-pi-checkout")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"name":"@grafana/agento11y-pi"}`), 0o600); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
	// Marshalled rather than concatenated: a Windows path carries backslashes
	// that have to be escaped to keep the settings file valid JSON.
	contents, err := json.Marshal(map[string][]string{"packages": {pkgDir}})
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	writeSettings(t, dir, string(contents))
	t.Setenv("PI_CODING_AGENT_DIR", dir)

	got, err := pluginInstalled()
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !got {
		t.Fatal("absolute local path should match")
	}
}

func TestStripNpmVersion(t *testing.T) {
	cases := map[string]string{
		"@grafana/agento11y-pi":       "@grafana/agento11y-pi",
		"@grafana/agento11y-pi@0.1.1": "@grafana/agento11y-pi",
		"@grafana/agento11y-pi@next":  "@grafana/agento11y-pi",
		"pkg":                         "pkg",
		"pkg@1.0.0":                   "pkg",
		"@grafana/agento11y-pi-extra": "@grafana/agento11y-pi-extra",
	}
	for in, want := range cases {
		t.Run(in, func(t *testing.T) {
			if got := stripNpmVersion(in); got != want {
				t.Fatalf("stripNpmVersion(%q) = %q, want %q", in, got, want)
			}
		})
	}
}

// writeFiles writes each entry under root, creating parent directories. Keys
// are slash-separated paths relative to root.
func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, contents := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
}

func writeSettings(t *testing.T, dir, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(contents), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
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

func withRunPi(t *testing.T, fn func(context.Context, string, io.Writer, ...string) error) {
	t.Helper()
	prev := runPi
	t.Cleanup(func() { runPi = prev })
	runPi = fn
}

func withExecFn(t *testing.T, fn func(string, []string, []string) error) {
	t.Helper()
	prev := execFn
	t.Cleanup(func() { execFn = prev })
	execFn = fn
}

func nopLogger() *log.Logger {
	return log.New(io.Discard, "", 0)
}

func TestVersionFromPiSource(t *testing.T) {
	cases := []struct {
		source string
		want   string
	}{
		{source: "npm:@grafana/agento11y-pi", want: ""},
		{source: "npm:@grafana/agento11y-pi@0.1.1", want: "0.1.1"},
		{source: "npm:@grafana/agento11y-pi@1.0.0-rc.3", want: "1.0.0-rc.3"},
		{source: "npm:@grafana/agento11y-pi@next", want: "next"},
		{source: "./local-plugin", want: ""},
		{source: "/abs/path", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.source, func(t *testing.T) {
			if got := versionFromPiSource(tc.source); got != tc.want {
				t.Fatalf("versionFromPiSource(%q) = %q, want %q", tc.source, got, tc.want)
			}
		})
	}
}

func TestStatus(t *testing.T) {
	// Files are written relative to a temporary cwd. `agent/` is the global
	// agent directory (PI_CODING_AGENT_DIR) and `.pi/` is the project scope, so
	// one table covers both, and the real developer's pi state cannot leak in.
	tests := []struct {
		name          string
		files         map[string]string
		wantInstalled bool
		wantVersion   string
	}{
		{
			name:          "installed reports pinned spec version",
			files:         map[string]string{"agent/settings.json": `{"packages":["npm:@grafana/agento11y-pi@0.1.1"]}`},
			wantInstalled: true,
			wantVersion:   "0.1.1",
		},
		{
			name:          "legacy name installed reports pinned spec version",
			files:         map[string]string{"agent/settings.json": `{"packages":["npm:@grafana/sigil-pi@0.17.0"]}`},
			wantInstalled: true,
			wantVersion:   "0.17.0",
		},
		{name: "not installed", files: map[string]string{"agent/settings.json": `{"packages":[]}`}, wantInstalled: false},
		// The common real install: a bare spec, which pins nothing. Only the tree
		// npm installed says which version is running.
		{
			name: "bare spec resolves from the installed tree",
			files: map[string]string{
				"agent/settings.json": `{"packages":["npm:@grafana/agento11y-pi"]}`,
				"agent/npm/node_modules/@grafana/agento11y-pi/package.json": `{"name":"@grafana/agento11y-pi","version":"0.19.0"}`,
			},
			wantInstalled: true,
			wantVersion:   "0.19.0",
		},
		// A pinned spec records what was asked for; the tree records what is there.
		{
			name: "installed tree wins over a disagreeing pinned spec",
			files: map[string]string{
				"agent/settings.json": `{"packages":["npm:@grafana/agento11y-pi@0.1.1"]}`,
				"agent/npm/node_modules/@grafana/agento11y-pi/package.json": `{"name":"@grafana/agento11y-pi","version":"0.19.0"}`,
			},
			wantInstalled: true,
			wantVersion:   "0.19.0",
		},
		{
			name: "dist tag resolves from the installed tree",
			files: map[string]string{
				"agent/settings.json": `{"packages":["npm:@grafana/agento11y-pi@next"]}`,
				"agent/npm/node_modules/@grafana/agento11y-pi/package.json": `{"name":"@grafana/agento11y-pi","version":"0.20.0-rc.1"}`,
			},
			wantInstalled: true,
			wantVersion:   "0.20.0-rc.1",
		},
		{
			name: "legacy name resolves from the installed tree",
			files: map[string]string{
				"agent/settings.json": `{"packages":["npm:@grafana/sigil-pi"]}`,
				"agent/npm/node_modules/@grafana/sigil-pi/package.json": `{"name":"@grafana/sigil-pi","version":"0.17.0"}`,
			},
			wantInstalled: true,
			wantVersion:   "0.17.0",
		},
		// The tree of another package must not answer for ours.
		{
			name: "unrelated installed tree is ignored",
			files: map[string]string{
				"agent/settings.json":                                `{"packages":["npm:@grafana/agento11y-pi"]}`,
				"agent/npm/node_modules/@grafana/other/package.json": `{"name":"@grafana/other","version":"9.9.9"}`,
			},
			wantInstalled: true,
		},
		// Reads of another tool's files are best-effort: no tree, or an unreadable
		// one, means the version is unknown, never an error.
		{
			name:          "bare spec with no installed tree",
			files:         map[string]string{"agent/settings.json": `{"packages":["npm:@grafana/agento11y-pi"]}`},
			wantInstalled: true,
		},
		{
			name: "malformed installed package.json",
			files: map[string]string{
				"agent/settings.json": `{"packages":["npm:@grafana/agento11y-pi"]}`,
				"agent/npm/node_modules/@grafana/agento11y-pi/package.json": `{"name":`,
			},
			wantInstalled: true,
		},
		{
			name: "installed package.json without a version",
			files: map[string]string{
				"agent/settings.json": `{"packages":["npm:@grafana/agento11y-pi"]}`,
				"agent/npm/node_modules/@grafana/agento11y-pi/package.json": `{"name":"@grafana/agento11y-pi"}`,
			},
			wantInstalled: true,
		},
		// A local checkout reports the version its own package.json declares.
		{
			name: "local path source reports its package version",
			files: map[string]string{
				"agent/settings.json":             `{"packages":["./local-plugin"]}`,
				"agent/local-plugin/package.json": `{"name":"@grafana/agento11y-pi","version":"0.21.0-dev"}`,
			},
			wantInstalled: true,
			wantVersion:   "0.21.0-dev",
		},
		{
			name: "local path source without a version",
			files: map[string]string{
				"agent/settings.json":             `{"packages":["./local-plugin"]}`,
				"agent/local-plugin/package.json": `{"name":"@grafana/agento11y-pi"}`,
			},
			wantInstalled: true,
		},
		// A leftover npm tree is not what pi loads for a local-path entry, so the
		// checkout's own version answers.
		{
			name: "local path source ignores a leftover npm tree",
			files: map[string]string{
				"agent/settings.json":                                       `{"packages":["./local-plugin"]}`,
				"agent/local-plugin/package.json":                           `{"name":"@grafana/agento11y-pi","version":"0.21.0-dev"}`,
				"agent/npm/node_modules/@grafana/agento11y-pi/package.json": `{"name":"@grafana/agento11y-pi","version":"0.19.0"}`,
			},
			wantInstalled: true,
			wantVersion:   "0.21.0-dev",
		},
		// Project scope: `pi install -l` writes <cwd>/.pi/settings.json and npm
		// installs under <cwd>/.pi/npm.
		{
			name: "project scope resolves from the project npm tree",
			files: map[string]string{
				".pi/settings.json": `{"packages":["npm:@grafana/agento11y-pi"]}`,
				".pi/npm/node_modules/@grafana/agento11y-pi/package.json": `{"name":"@grafana/agento11y-pi","version":"0.18.0"}`,
			},
			wantInstalled: true,
			wantVersion:   "0.18.0",
		},
		// The global scope is checked first, so its tree answers even when the
		// project scope also registers the plugin.
		{
			name: "global scope wins over project scope",
			files: map[string]string{
				"agent/settings.json": `{"packages":["npm:@grafana/agento11y-pi"]}`,
				"agent/npm/node_modules/@grafana/agento11y-pi/package.json": `{"name":"@grafana/agento11y-pi","version":"0.19.0"}`,
				".pi/settings.json": `{"packages":["npm:@grafana/agento11y-pi"]}`,
				".pi/npm/node_modules/@grafana/agento11y-pi/package.json": `{"name":"@grafana/agento11y-pi","version":"0.18.0"}`,
			},
			wantInstalled: true,
			wantVersion:   "0.19.0",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Status also reads <cwd>/.pi/settings.json, so the cwd is pinned to a
			// temporary directory even for global-scope cases.
			root := t.TempDir()
			t.Chdir(root)
			t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(root, "agent"))
			writeFiles(t, root, tc.files)

			installed, version, err := Status(context.Background())
			if err != nil {
				t.Fatalf("Status err: %v", err)
			}
			if installed != tc.wantInstalled {
				t.Fatalf("installed = %v, want %v", installed, tc.wantInstalled)
			}
			if version != tc.wantVersion {
				t.Fatalf("version = %q, want %q", version, tc.wantVersion)
			}
		})
	}
}
