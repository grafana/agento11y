package claudeevals

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/grafana/agento11y/go/agento11y/experiments"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestExportLifecycleDelayedGeneration(t *testing.T) {
	for _, tc := range []struct {
		name      string
		protocol  string
		rejection string
		expires   bool
		wantCalls int32
		wantErr   bool
	}{
		{name: "implicit OTel delayed visibility", rejection: missingGenerationMessage, wantCalls: 2},
		{name: "implicit OTel other rejection", rejection: "trial was not found", wantCalls: 1, wantErr: true},
		{name: "implicit OTel caller deadline leaves run open", rejection: missingGenerationMessage, expires: true, wantCalls: 1, wantErr: true},
		{name: "OTel delayed visibility", protocol: "otel", rejection: missingGenerationMessage, wantCalls: 2},
		{name: "OTel other rejection", protocol: "otel", rejection: "trial was not found", wantCalls: 1, wantErr: true},
		{name: "HTTP remains immediate", protocol: "http", rejection: missingGenerationMessage, wantCalls: 1, wantErr: true},
		{name: "caller deadline leaves run open", protocol: "otel", rejection: missingGenerationMessage, expires: true, wantCalls: 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			for _, key := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"} {
				t.Setenv(key, "")
			}
			p, err := Parse(bytes.NewReader(fixture(t)), Options{})
			require.NoError(t, err)
			p.IncludeTrajectory = true
			p.Runs = p.Runs[:1]
			p.Runs[0].Trials = p.Runs[0].Trials[:1]
			trial := &p.Runs[0].Trials[0]
			trial.Trajectory = fixtureTrajectory(t)
			require.GreaterOrEqual(t, len(trial.Scores), 2)
			trial.Scores = trial.Scores[:2]
			for i := range trial.Scores {
				trial.Scores[i].GenerationID = trial.Trajectory.Generation.ID
			}
			var generations, httpGenerations, scores, updates, finalized, runs, trials atomic.Int32
			var firstPending map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/healthz" {
					_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
					return
				}
				// Nothing here checks metrics, and a metrics body can be cut short.
				if strings.HasSuffix(r.URL.Path, "/metrics") {
					return
				}
				reader := io.Reader(r.Body)
				if r.Header.Get("Content-Encoding") == "gzip" {
					gz, err := gzip.NewReader(reader)
					if !assert.NoError(t, err) {
						return
					}
					defer gz.Close()
					reader = gz
				}
				body, err := io.ReadAll(reader)
				if !assert.NoError(t, err) {
					return
				}
				if strings.HasSuffix(r.URL.Path, "/traces") {
					var request coltracepb.ExportTraceServiceRequest
					if !assert.NoError(t, proto.Unmarshal(body, &request)) {
						return
					}
					for _, resource := range request.ResourceSpans {
						for _, scope := range resource.ScopeSpans {
							for _, span := range scope.Spans {
								for _, attr := range span.Attributes {
									if attr.Key == "agento11y.record" && attr.Value.GetStringValue() == "true" {
										generations.Add(1)
									}
								}
							}
						}
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				var req map[string]any
				if !assert.NoError(t, json.Unmarshal(body, &req)) {
					return
				}
				switch {
				case strings.HasSuffix(r.URL.Path, ":upsert"):
					runs.Add(1)
					assert.Equal(t, http.MethodPost, r.Method)
					fmt.Fprintf(w, `{"run":{"experiment_id":%q,"status":"running"}}`, p.Runs[0].Create.RunID)
				case strings.HasSuffix(r.URL.Path, "/generations:export"):
					httpGenerations.Add(1)
					generations.Add(1)
					fmt.Fprintf(w, `{"results":[{"generation_id":%q,"accepted":true}]}`, trial.Trajectory.Generation.ID)
				case strings.HasSuffix(r.URL.Path, "/scores:export"):
					assert.Equal(t, http.MethodPost, r.Method)
					assert.Equal(t, int32(1), runs.Load(), "experiment must exist before scores")
					assert.Equal(t, int32(1), trials.Load(), "trial must exist before scores")
					assert.Zero(t, updates.Load(), "trial must remain open until scores are accepted")
					assert.Zero(t, finalized.Load(), "run must remain open until scores are accepted")
					assert.Equal(t, int32(1), generations.Load(), "trajectory must be confirmed first and never replayed for scores")
					batch := req["scores"].([]any)
					if scores.Add(1) == 1 {
						assert.Len(t, batch, 2)
						firstPending = batch[1].(map[string]any)
						fmt.Fprintf(w, `{"results":[{"score_id":%q,"accepted":true,"status":"accepted"},{"score_id":%q,"accepted":false,"status":"rejected","error":%q}],"accepted":1,"rejected":1}`, trial.Scores[0].ScoreID, trial.Scores[1].ScoreID, tc.rejection)
					} else {
						assert.Len(t, batch, 1)
						assert.Equal(t, firstPending, batch[0])
						fmt.Fprintf(w, `{"results":[{"score_id":%q,"accepted":true,"status":"accepted"}],"accepted":1}`, trial.Scores[1].ScoreID)
					}
				case strings.HasSuffix(r.URL.Path, ":finalize"):
					assert.Equal(t, http.MethodPost, r.Method)
					assert.Equal(t, tc.wantCalls, scores.Load())
					assert.Equal(t, int32(1), updates.Load())
					finalized.Add(1)
					fmt.Fprint(w, `{}`)
				case r.Method == http.MethodPatch:
					assert.Equal(t, tc.wantCalls, scores.Load())
					updates.Add(1)
					fmt.Fprint(w, `{}`)
				case strings.HasSuffix(r.URL.Path, "/trials"):
					trials.Add(1)
					assert.Equal(t, http.MethodPost, r.Method)
					fmt.Fprint(w, `{}`)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			}))
			defer server.Close()
			if tc.wantCalls == 2 {
				// This case outlasts the 1s metrics interval, and Shutdown cancels
				// an in-flight periodic export, which can leave the server a
				// truncated body. Send one so every run sees it.
				conn, err := net.Dial("tcp", server.Listener.Addr().String())
				require.NoError(t, err)
				defer conn.Close()
				_, err = io.WriteString(conn, "POST /v1/metrics HTTP/1.1\r\nHost: test\r\nContent-Length: 10\r\n\r\ncut")
				require.NoError(t, err)
				require.NoError(t, conn.(*net.TCPConn).CloseWrite())
				response, err := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
			}
			t.Setenv("AGENTO11Y_PROTOCOL", tc.protocol)
			t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", "")
			t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
			t.Setenv("AGENTO11Y_ENDPOINT", server.URL)
			t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "test")
			t.Setenv("AGENTO11Y_AUTH_TOKEN", "test-only")
			telemetry, err := NewTelemetry(t.Context())
			require.NoError(t, err)
			defer func() { _ = telemetry.Shutdown(context.Background()) }()
			client, err := experiments.NewClient(experiments.ClientOptions{Endpoint: server.URL, IngestToken: "test-only", TenantID: "test"})
			require.NoError(t, err)
			defer func() { _ = client.Shutdown(context.Background()) }()
			ctx := t.Context()
			if tc.expires {
				var cancel context.CancelFunc
				// The deadline must pass after the first score export and before the visibility
				// retry. A slow runner can take a few hundred milliseconds to reach that export.
				ctx, cancel = context.WithTimeout(ctx, scoreVisibilityInterval*9/10)
				defer cancel()
			}
			err = p.Export(ctx, client, telemetry, io.Discard)
			if tc.wantErr {
				require.Error(t, err)
				assert.Zero(t, finalized.Load())
				assert.Zero(t, updates.Load())
				if tc.expires {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, int32(1), finalized.Load())
				assert.Equal(t, int32(1), updates.Load())
			}
			assert.Equal(t, tc.wantCalls, scores.Load())
			assert.Equal(t, int32(1), generations.Load())
			assert.Equal(t, int32(1), runs.Load(), "experiments must still use HTTP")
			assert.Equal(t, int32(1), trials.Load(), "trials must still use HTTP")
			if tc.protocol == "http" {
				assert.Equal(t, int32(1), httpGenerations.Load())
			} else {
				assert.Zero(t, httpGenerations.Load(), "OTel trajectories must not also export HTTP generations")
			}
		})
	}
}
