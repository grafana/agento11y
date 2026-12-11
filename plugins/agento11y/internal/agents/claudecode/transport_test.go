package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func TestHookRecordFailureTransport(t *testing.T) {
	for _, tc := range []struct {
		name, protocol                       string
		savedPrefix, completedTool, terminal bool
	}{
		{name: "HTTP from zero", protocol: "http"},
		{name: "HTTP saved offset", protocol: "http", savedPrefix: true},
		{name: "implicit OTel from zero"},
		{name: "blank OTel saved offset", protocol: " \t ", savedPrefix: true},
		{name: "OTel from zero", protocol: "otel"},
		{name: "OTel saved offset", protocol: "otel", savedPrefix: true},
		{name: "OTel completed tool before failure", protocol: "otel", completedTool: true},
		{name: "OTel terminal completed tool before failure", protocol: "otel", completedTool: true, terminal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			const sessionID = "record-failure-session"
			prefix := ""
			if tc.savedPrefix {
				prefix = buildHookAssistantJSONL(sessionID, "saved", "end_turn", "already exported", 5) + "\n"
			}
			prior := state.Session{Offset: int64(len(prefix)), Title: "prior title", Model: "prior model"}
			if err := state.Save(sessionID, prior); err != nil {
				t.Fatal(err)
			}
			validBefore := buildHookAssistantJSONL(sessionID, "A", "end_turn", "valid before", 5)
			if tc.completedTool {
				validBefore = buildHookAssistantLineAt(sessionID, "A", "tool_use", rawCallAt, []any{
					map[string]any{"type": "tool_use", "id": "skill-call", "name": "Skill", "input": map[string]any{"skill": "review"}},
				}, 5) + "\n" + buildHookToolResultJSONLAt(sessionID, "skill-call", "loaded", rawResultAt)
			}
			text := prefix + strings.Join([]string{
				validBefore,
				strings.ReplaceAll(buildHookAssistantJSONL(sessionID, "B", "end_turn", "invalid middle", 5), `"model":"claude-opus-4"`, `"model":""`),
				buildHookAssistantJSONL(sessionID, "C", "end_turn", "valid after", 5),
			}, "\n") + "\n"
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			lines, safeOffset, _, titles := readTranscriptSettled(t.Context(), path, prior.Offset, true, log.New(io.Discard, "", 0))
			mappedState := prior
			gens, _ := mapper.Process(lines, &mappedState, mapper.Options{SessionID: sessionID, Titles: titles}, nil)
			if len(gens) != 3 || safeOffset != int64(len(text)) {
				t.Fatalf("generations=%d safe offset=%d, want 3/%d", len(gens), safeOffset, len(text))
			}
			for i, gen := range gens {
				err := agento11y.ValidateGeneration(gen)
				if i == 1 {
					if err == nil || err.Error() != "generation.model.name is required" {
						t.Fatalf("middle generation validation: %v", err)
					}
				} else if err != nil {
					t.Fatalf("valid generation %d: %v", i, err)
				}
			}

			var mu sync.Mutex
			var httpIDs, otelIDs []string
			var otelTools int
			// Cumulative histograms repeat their running total on every export,
			// so keep the latest point per series. Each hook process starts new
			// series.
			toolSeries := map[string]*metricpb.HistogramDataPoint{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case "/healthz":
					_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
				case "/api/v1/generations:export":
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					var req struct {
						Generations []struct{ ID string } `json:"generations"`
					}
					if err := json.Unmarshal(body, &req); err != nil {
						t.Error(err)
					}
					for _, gen := range req.Generations {
						httpIDs = append(httpIDs, gen.ID)
					}
					r.Body = io.NopCloser(bytes.NewReader(body))
					acceptGenerationExport(w, r)
				case "/v1/traces":
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					var req coltracepb.ExportTraceServiceRequest
					if err := proto.Unmarshal(body, &req); err != nil {
						t.Error(err)
					}
					for _, rs := range req.ResourceSpans {
						for _, ss := range rs.ScopeSpans {
							for _, span := range ss.Spans {
								var marked bool
								var id, operation string
								for _, attr := range span.Attributes {
									switch attr.Key {
									case "agento11y.record":
										marked = attr.Value.GetStringValue() == "true"
									case "agento11y.generation.id":
										id = attr.Value.GetStringValue()
									case "gen_ai.operation.name":
										operation = attr.Value.GetStringValue()
									}
								}
								if marked {
									otelIDs = append(otelIDs, id)
								}
								if operation == "execute_tool" {
									otelTools++
								}
							}
						}
					}
					w.Header().Set("Content-Type", "application/x-protobuf")
				case "/v1/metrics":
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					var req colmetricpb.ExportMetricsServiceRequest
					if err := proto.Unmarshal(body, &req); err != nil {
						t.Error(err)
					}
					for _, resource := range req.ResourceMetrics {
						for _, scope := range resource.ScopeMetrics {
							for _, metric := range scope.Metrics {
								if metric.Name != "gen_ai.client.operation.duration" {
									continue
								}
								for _, point := range metric.GetHistogram().GetDataPoints() {
									for _, attr := range point.Attributes {
										if attr.Key == "gen_ai.operation.name" && attr.Value.GetStringValue() == "execute_tool" {
											toolSeries[fmt.Sprint(point.GetStartTimeUnixNano(), point.Attributes)] = point
										}
									}
								}
							}
						}
					}
					w.Header().Set("Content-Type", "application/x-protobuf")
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			}))
			defer server.Close()
			setHookExportEnv(t, server.URL)
			t.Setenv("SIGIL_PROTOCOL", "")
			t.Setenv("AGENTO11Y_PROTOCOL", tc.protocol)
			t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", "false")
			if tc.protocol != "http" {
				t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
			}
			event := "Stop"
			if tc.terminal {
				event = "SessionEnd"
			}
			for stop := 1; stop <= 2; stop++ {
				logs := runHookForTest(t, hookInput{HookEventName: event, SessionID: sessionID, TranscriptPath: path})
				wantState := prior
				var wantHTTP, wantOTel []string
				if tc.protocol != "http" {
					wantOTel = []string{gens[0].ID}
					if stop == 2 {
						wantOTel = append(wantOTel, gens[0].ID)
					}
				} else {
					wantState.Offset = safeOffset
					wantState.Tools = state.ToolState{Version: toolStateVersion, Offsets: map[string]int64{toolPath(path): int64(len(text))}}
					// The saved state also remembers the newest turn, as the mapper left it.
					wantState.LastGenerationID = mappedState.LastGenerationID
					wantState.LastModel = mappedState.LastModel
					wantState.LastAgentName = mappedState.LastAgentName
					wantHTTP = []string{gens[0].ID, gens[2].ID}
				}
				if got := withoutRecordedMetrics(state.Load(sessionID)); !reflect.DeepEqual(got, wantState) {
					t.Fatalf("Stop%d state=%+v, want %+v; logs: %s", stop, got, wantState, logs)
				}
				if stop == 1 || tc.protocol != "http" {
					if !strings.Contains(logs, "enqueue: recorder:") || !strings.Contains(logs, "generation.model.name is required") {
						t.Fatalf("Stop%d missing recorder failure: %s", stop, logs)
					}
				} else if strings.Contains(logs, "enqueue:") {
					t.Fatalf("repeated Stop replayed invalid generation: %s", logs)
				}
				mu.Lock()
				gotHTTP, gotOTel := slices.Clone(httpIDs), slices.Clone(otelIDs)
				gotTools := otelTools
				var gotObservations uint64
				var gotSeconds float64
				for _, point := range toolSeries {
					gotObservations += point.GetCount()
					gotSeconds += point.GetSum()
				}
				mu.Unlock()
				// Every failed Stop sends the tool span again, but its duration
				// is counted once.
				wantTools, wantObservations := 0, 0
				if tc.completedTool {
					wantTools, wantObservations = stop, 1
				}
				if gotTools != wantTools || gotObservations != uint64(wantObservations) || gotSeconds != float64(3*wantObservations) {
					t.Fatalf("%s%d tools=%d observations=%d seconds=%v, want %d/%d/%d; logs: %s", event, stop, gotTools, gotObservations, gotSeconds, wantTools, wantObservations, 3*wantObservations, logs)
				}
				if !slices.Equal(gotHTTP, wantHTTP) || !slices.Equal(gotOTel, wantOTel) {
					t.Fatalf("Stop%d HTTP=%v OTel=%v, want HTTP=%v OTel=%v; logs: %s", stop, gotHTTP, gotOTel, wantHTTP, wantOTel, logs)
				}
			}
		})
	}
}

func TestHookGenerationTransport(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, gate                                                                              string
		httpConfig, missingEndpoint, canceled, oldDaemon, reject, partial, cancelExport, telemetryFailure bool
		wantFailure, recordFailure                                                                        bool
	}{
		{name: "implicit OTel", httpConfig: true},
		{name: "blank OTel", protocol: " \t ", httpConfig: true},
		{name: "implicit OTel rejected delivery", httpConfig: true, reject: true, wantFailure: true},
		{name: "implicit OTel missing exporter", httpConfig: true, missingEndpoint: true, wantFailure: true},
		{name: "implicit OTel canceled setup", httpConfig: true, canceled: true, wantFailure: true},
		{name: "implicit OTel old daemon", httpConfig: true, oldDaemon: true, wantFailure: true},
		{name: "implicit OTel partial rejection", httpConfig: true, partial: true, wantFailure: true},
		{name: "implicit OTel canceled delivery", httpConfig: true, cancelExport: true, wantFailure: true},
		{name: "explicit HTTP", protocol: "http", httpConfig: true},
		{name: "SDK grpc falls back to HTTP", protocol: "grpc", httpConfig: true},
		{name: "SDK none falls back to HTTP", protocol: "none", httpConfig: true},
		{name: "OTel without HTTP credentials", protocol: "otel", gate: "true"},
		{name: "OTel with HTTP configured", protocol: "otel", gate: "true", httpConfig: true},
		{name: "OTel telemetry failure is independent", protocol: "otel", gate: "true", telemetryFailure: true},
		{name: "explicit OTel without opt-in", protocol: "otel", httpConfig: true},
		{name: "missing exporter", protocol: "otel", gate: "true", httpConfig: true, missingEndpoint: true, wantFailure: true},
		{name: "invalid protocol", protocol: "unsupported", gate: "true", httpConfig: true, wantFailure: true},
		{name: "setup canceled", protocol: "otel", gate: "true", httpConfig: true, canceled: true, wantFailure: true},
		{name: "old daemon", protocol: "otel", gate: "true", httpConfig: true, oldDaemon: true, wantFailure: true},
		{name: "recorder failure keeps offset", protocol: "otel", gate: "true", httpConfig: true, recordFailure: true, wantFailure: true},
		{name: "failed confirmation retries transcript", protocol: "otel", gate: "true", httpConfig: true, reject: true, wantFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
			t.Setenv("AGENTO11Y_PROTOCOL", tc.protocol)
			t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", tc.gate)
			t.Setenv("AGENTO11Y_CONTENT_CAPTURE_MODE", "full_with_metadata_spans")
			t.Setenv("XDG_STATE_HOME", t.TempDir())

			var mu sync.Mutex
			var httpRequests int
			var ids []string
			var output, mode, operation string
			reject := tc.reject || tc.partial || tc.cancelExport
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case "/healthz":
					if tc.oldDaemon {
						_, _ = w.Write([]byte(`{"status":"ok"}`))
					} else {
						_, _ = w.Write([]byte(`{"capabilities":["otel_generation_ingest_v1"]}`))
					}
				case "/api/v1/generations:export":
					httpRequests++
					acceptGenerationExport(w, r)
				case "/v1/traces", "/otlp/v1/traces":
					if r.Header.Get("Content-Type") != "application/x-protobuf" {
						t.Error("expected binary OTLP")
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					var req coltracepb.ExportTraceServiceRequest
					if err := proto.Unmarshal(body, &req); err != nil {
						t.Error(err)
					}
					marked := false
					for _, rs := range req.ResourceSpans {
						for _, ss := range rs.ScopeSpans {
							for _, span := range ss.Spans {
								attrs := map[string]string{}
								for _, a := range span.Attributes {
									attrs[a.Key] = a.Value.GetStringValue()
								}
								if attrs["agento11y.record"] != "true" {
									continue
								}
								marked = true
								ids = append(ids, attrs["agento11y.generation.id"])
								operation = attrs["gen_ai.operation.name"]
								output = attrs["gen_ai.output.messages"]
								var metadata map[string]any
								if err := json.Unmarshal([]byte(attrs["agento11y.generation.metadata"]), &metadata); err != nil {
									t.Error(err)
								}
								mode, _ = metadata["agento11y.sdk.content_capture_mode"].(string)
							}
						}
					}
					if marked && reject && tc.cancelExport {
						cancel()
					}
					if marked && reject && tc.partial {
						body, _ := proto.Marshal(&coltracepb.ExportTraceServiceResponse{PartialSuccess: &coltracepb.ExportTracePartialSuccess{RejectedSpans: 1, ErrorMessage: "rejected"}})
						w.Header().Set("Content-Type", "application/x-protobuf")
						_, _ = w.Write(body)
						return
					}
					if (marked && reject) || (!marked && tc.telemetryFailure) {
						http.Error(w, "rejected", http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "application/x-protobuf")
				case "/v1/metrics", "/otlp/v1/metrics":
					if tc.telemetryFailure {
						http.Error(w, "rejected", http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "application/x-protobuf")
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			}))
			defer server.Close()
			if tc.httpConfig {
				t.Setenv("AGENTO11Y_ENDPOINT", server.URL)
				t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "tenant")
				t.Setenv("AGENTO11Y_AUTH_TOKEN", "token")
			}
			if !tc.missingEndpoint && tc.protocol != "http" {
				endpoint := server.URL
				if tc.oldDaemon {
					endpoint += "/otlp"
				}
				t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
			}
			const sessionID = "transport-session"
			prior := state.Session{Title: "prior title", Model: "prior model"}
			if err := state.Save(sessionID, prior); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			text := buildHookUserJSONL(sessionID, "prompt") + "\n" + buildHookAssistantJSONL(sessionID, "request-1", "end_turn", "retained reply", 5) + "\n"
			if tc.recordFailure {
				text = strings.ReplaceAll(text, `"model":"claude-opus-4"`, `"model":""`)
			}
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(hookInput{HookEventName: "Stop", SessionID: sessionID, TranscriptPath: path})
			if err != nil {
				t.Fatal(err)
			}
			if tc.canceled {
				cancel()
			}
			var logs bytes.Buffer
			logger := log.New(&logs, "", 0)
			if err := Hook(ctx, bytes.NewReader(payload), io.Discard, logger); err != nil {
				t.Fatal(err)
			}
			if tc.wantFailure {
				if got := withoutRecordedMetrics(state.Load(sessionID)); !reflect.DeepEqual(got, prior) {
					t.Fatalf("failure changed state: %+v; logs: %s", got, logs.String())
				}
				if tc.recordFailure && !strings.Contains(logs.String(), "enqueue: recorder:") {
					t.Fatalf("did not reach recorder failure: %s", logs.String())
				}
				if tc.oldDaemon && !strings.Contains(logs.String(), "restart") {
					t.Fatalf("missing restart instruction: %s", logs.String())
				}
				if tc.reject || tc.partial || tc.cancelExport {
					mu.Lock()
					reject = false
					mu.Unlock()
					if err := Hook(context.Background(), bytes.NewReader(payload), io.Discard, logger); err != nil {
						t.Fatal(err)
					}
				} else {
					mu.Lock()
					defer mu.Unlock()
					if httpRequests != 0 || len(ids) != 0 {
						t.Fatalf("exported after setup failure: HTTP=%d spans=%v", httpRequests, ids)
					}
					return
				}
			}
			if got := state.Load(sessionID); got.Offset != int64(len(text)) {
				t.Fatalf("offset=%d, want %d; logs: %s", got.Offset, len(text), logs.String())
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.protocol == "http" || tc.protocol == "grpc" || tc.protocol == "none" {
				if httpRequests != 1 || len(ids) != 0 {
					t.Fatalf("HTTP=%d spans=%v", httpRequests, ids)
				}
				return
			}
			wantSpans := 1
			if tc.reject || tc.partial || tc.cancelExport {
				wantSpans = 2
			}
			if httpRequests != 0 || len(ids) != wantSpans || ids[0] == "" {
				t.Fatalf("HTTP=%d spans=%v", httpRequests, ids)
			}
			if (tc.reject || tc.partial || tc.cancelExport) && ids[0] != ids[1] {
				t.Fatalf("retry changed generation ID: %v", ids)
			}
			if !strings.Contains(output, "retained reply") || mode != "full" || operation != "chat" {
				t.Fatalf("output=%q capture=%q operation=%q", output, mode, operation)
			}
		})
	}
}
