package local

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEnsureHosted_ImportReadsConfigEnv starts a hosted receiver whose import
// transport is set only in config.env. The viewer's history import must take
// it from there and export over OTLP.
func TestEnsureHosted_ImportReadsConfigEnv(t *testing.T) {
	isolateHistoryState(t)
	clearForwardEnv(t)
	configPath := writeConfigEnvFile(t, map[string]string{
		"AGENTO11Y_PROTOCOL":                     "otel",
		"AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES": "true",
	})
	dir := t.TempDir()
	status, hosted, err := EnsureHosted(context.Background(), dir, HostOptions{ConfigPath: configPath})
	require.NoError(t, err)
	require.NotNil(t, hosted)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, hosted.Close(ctx))
	})

	// The import exports to its own receiver, so a proxy in front of the
	// receiver sees which paths it uses.
	var traces, generationHTTP atomic.Int64
	upstream, err := url.Parse(status.Endpoint)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case otlpTracesPath:
			traces.Add(1)
		case "/api/v1/generations:export":
			generationHTTP.Add(1)
		}
		r.Host = upstream.Host
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	runImport := hosted.rs.srv.runImportFn
	hosted.rs.srv.runImportFn = func(ctx context.Context, cancel context.CancelFunc, runID string, agents []history.AgentID, filter history.Filter, paths []string, force bool, target history.Target) {
		target.Endpoint = front.URL
		target.OTLPEndpoint = front.URL + "/otlp"
		runImport(ctx, cancel, runID, agents, filter, paths, force, target)
	}
	writeHistoryTranscript(t, "sess-hosted", 2, time.Now().Add(-2*time.Hour))

	resp, err := http.Post(status.Endpoint+"/api/v1/history:import", "application/json", strings.NewReader(`{"agent":"claude-code"}`))
	require.NoError(t, err)
	var started struct {
		RunID string `json:"run_id"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&started))
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusAccepted, resp.StatusCode)

	run := waitForTerminalRun(t, hosted.rs.srv, started.RunID)
	require.Equal(t, importStatusCompleted, run.Status, run.Error)
	require.Equal(t, 2, run.Imported)
	assert.Positive(t, traces.Load(), "the import must export to <endpoint>/otlp")
	assert.Zero(t, generationHTTP.Load(), "the import must not export to <endpoint>/api/v1/generations:export")
}
