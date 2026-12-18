package localreceiver

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	// A host importing its own SQLite driver must not panic during init.
	_ "modernc.org/sqlite"
)

// isolate blanks every variable the receiver reads and points the user
// directories at a temp dir, so a developer's exported credentials or
// forwarding settings cannot send test traffic anywhere.
func isolate(t *testing.T) (stateDir, configPath string) {
	t.Helper()
	envconfig.PinAliasEnvBlank(t)
	for _, k := range []string{
		envconfig.PreferredKey("LOCAL_WEB_DIR"), envconfig.LegacyKey("LOCAL_WEB_DIR"),
		"AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES",
		"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_INSECURE",
	} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	return filepath.Join(dir, "receiver"), filepath.Join(dir, "config.env")
}

func writeConfig(t *testing.T, path string, lines ...string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
}

// ensure starts a receiver on any free port and closes it at cleanup.
func ensure(t *testing.T, ctx context.Context, stateDir, configPath string) (string, *Receiver) {
	t.Helper()
	endpoint, r, err := Ensure(ctx, Options{StateDir: stateDir, ConfigPath: configPath})
	require.NoError(t, err)
	require.NotNil(t, r, "Ensure on an empty state dir must host the receiver")
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(t, r.Close(closeCtx))
	})
	return endpoint, r
}

func get(t *testing.T, url, host string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

func TestEnsure(t *testing.T) {
	stateDir, configPath := isolate(t)
	endpoint, r := ensure(t, context.Background(), stateDir, configPath)

	assert.Equal(t, endpoint, r.Endpoint())
	status, err := local.LoadStatus(stateDir)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, os.Getpid(), status.PID)
	assert.Equal(t, endpoint, status.Endpoint)
	assert.Equal(t, http.StatusOK, get(t, endpoint+"/healthz", ""))

	running, err := Running(stateDir)
	require.NoError(t, err)
	require.NotNil(t, running)
	assert.Equal(t, endpoint, running.Endpoint)

	t.Run("receiver already recorded", func(t *testing.T) {
		again, second, err := Ensure(context.Background(), Options{StateDir: stateDir, ConfigPath: configPath})
		require.NoError(t, err)
		assert.Nil(t, second)
		assert.Equal(t, endpoint, again)
	})
}

func TestEnsureReopensStore(t *testing.T) {
	stateDir, configPath := isolate(t)
	for range 10 {
		_, r := ensure(t, t.Context(), stateDir, configPath)
		require.NoError(t, r.Close(t.Context()))
	}
	// Windows refuses to rename the directory while a database handle is open.
	require.NoError(t, os.Rename(stateDir, stateDir+"-closed"))
}

func TestEnsureOutlivesItsContext(t *testing.T) {
	stateDir, configPath := isolate(t)
	ctx, cancel := context.WithCancel(context.Background())
	endpoint, r, err := Ensure(ctx, Options{StateDir: stateDir, ConfigPath: configPath})
	require.NoError(t, err)
	require.NotNil(t, r)
	cancel()

	assert.Equal(t, http.StatusOK, get(t, endpoint+"/healthz", ""))
	select {
	case <-r.Stopping():
		t.Fatal("Stopping closed when Ensure's context ended")
	default:
	}

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer closeCancel()
	require.NoError(t, r.Close(closeCtx))
	expired, expire := context.WithCancel(context.Background())
	expire()
	for range 20 {
		require.NoError(t, r.Close(expired), "Close after teardown must report the teardown, not the expired ctx")
	}
	_, err = os.Stat(filepath.Join(stateDir, local.StatusFile))
	assert.ErrorIs(t, err, os.ErrNotExist)
	running, err := Running(stateDir)
	require.NoError(t, err)
	assert.Nil(t, running)
}

func TestStoppingAfterShutdownRequest(t *testing.T) {
	stateDir, configPath := isolate(t)
	endpoint, r := ensure(t, context.Background(), stateDir, configPath)

	resp, err := http.Post(endpoint+"/api/v1/shutdown", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusAccepted, resp.StatusCode)

	select {
	case <-r.Stopping():
	case <-time.After(time.Second):
		t.Fatal("Stopping was not closed within 1s of the shutdown request")
	}
}

func TestEnsureDoesNotChangeTheEnvironment(t *testing.T) {
	stateDir, configPath := isolate(t)
	for _, k := range []string{"AGENTO11Y_AUTH_TOKEN", "SIGIL_AUTH_TOKEN", "AGENTO11Y_LOCAL_ALLOWED_HOSTS", "SIGIL_LOCAL_ALLOWED_HOSTS"} {
		require.NoError(t, os.Unsetenv(k))
	}
	writeConfig(t, configPath, "AGENTO11Y_AUTH_TOKEN=test-token", "AGENTO11Y_LOCAL_ALLOWED_HOSTS=viewer.test")
	before := os.Environ()

	endpoint, _ := ensure(t, context.Background(), stateDir, configPath)

	assert.Empty(t, os.Getenv("AGENTO11Y_AUTH_TOKEN"))
	assert.ElementsMatch(t, before, os.Environ())
	assert.Equal(t, http.StatusOK, get(t, endpoint+"/healthz", "viewer.test"))
	assert.Equal(t, http.StatusForbidden, get(t, endpoint+"/healthz", "other.test"), "a host config.env does not allow must still be refused")
}

func TestLocalMode(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		file []string
		want bool
	}{
		{name: "nothing set", want: false},
		{name: "yes in config.env", file: []string{"AGENTO11Y_LOCAL=yes"}, want: true},
		{name: "legacy spelling in config.env", file: []string{"SIGIL_LOCAL=on"}, want: true},
		{name: "process env wins", env: map[string]string{"AGENTO11Y_LOCAL": "false"}, file: []string{"AGENTO11Y_LOCAL=true"}, want: false},
		{name: "process env legacy spelling wins", env: map[string]string{"SIGIL_LOCAL": "1"}, file: []string{"AGENTO11Y_LOCAL=false"}, want: true},
		{name: "typo is off", file: []string{"AGENTO11Y_LOCAL=ture"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, configPath := isolate(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if tc.file != nil {
				writeConfig(t, configPath, tc.file...)
			}
			assert.Equal(t, tc.want, LocalMode(configPath), fmt.Sprintf("env=%v file=%v", tc.env, tc.file))
		})
	}
}

func TestLocalModeEmptyPathReadsDefaultConfig(t *testing.T) {
	isolate(t)
	_, configPath := Paths()
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	writeConfig(t, configPath, "AGENTO11Y_LOCAL=true")
	assert.True(t, LocalMode(""))
}

func TestPaths(t *testing.T) {
	isolate(t)
	stateDir, configPath := Paths()
	assert.Equal(t, local.StateDir(), stateDir)
	assert.Equal(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agento11y", "config.env"), configPath)
}
