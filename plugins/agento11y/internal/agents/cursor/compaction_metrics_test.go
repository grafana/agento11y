package cursor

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
	"strings"
	"sync"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

// A preCompact whose export fails is sent again by the sessionEnd sweep. The
// backend stores the compaction once, so its operation metric must count it
// once too: not again when preCompact's metrics arrived, still once when they
// did not, and not again when a first sweep delivered them but failed itself.
func TestHookRetriedCompactionCountsMetricsOnce(t *testing.T) {
	for _, metrics := range []string{"delivered", "rejected", "sweep failed after delivery"} {
		t.Run(metrics, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(state, "config"))
			t.Setenv("HOME", state)

			var (
				mu                sync.Mutex
				failing           = true
				rejectMetrics     = metrics != "delivered"
				failedMetricPosts int
				stored            = map[string]int{}
				// Cumulative histograms repeat their running count on every
				// export, so keep the latest count per series. Each hook
				// process starts new series.
				operations = map[string]uint64{}
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case "/api/v1/generations:export":
					if failing {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					var request struct {
						Generations []map[string]any `json:"generations"`
					}
					if err := json.Unmarshal(body, &request); err != nil {
						t.Error(err)
					}
					results := make([]map[string]any, 0, len(request.Generations))
					for _, g := range request.Generations {
						id, _ := g["id"].(string)
						stored[id]++
						results = append(results, map[string]any{"generation_id": id, "accepted": true})
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
				case "/v1/metrics":
					if failing {
						failedMetricPosts++
						if rejectMetrics {
							// A permanent rejection, so the exporter doesn't back off.
							w.WriteHeader(http.StatusBadRequest)
							return
						}
					}
					var request colmetricpb.ExportMetricsServiceRequest
					if err := proto.Unmarshal(body, &request); err != nil {
						t.Error(err)
					}
					for _, resource := range request.ResourceMetrics {
						for _, scope := range resource.ScopeMetrics {
							for _, metric := range scope.Metrics {
								if metric.Name != "gen_ai.client.operation.duration" {
									continue
								}
								for _, point := range metric.GetHistogram().GetDataPoints() {
									key := fmt.Sprint(point.GetStartTimeUnixNano())
									for _, attribute := range point.Attributes {
										key += "," + attribute.Key + "=" + attribute.Value.GetStringValue()
									}
									operations[key] = point.GetCount()
								}
							}
						}
					}
					w.Header().Set("Content-Type", "application/x-protobuf")
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			envconfig.PinAliasEnvBlank(t)
			t.Setenv("SIGIL_ENDPOINT", server.URL)
			t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
			t.Setenv("SIGIL_AUTH_TOKEN", "token")
			t.Setenv("AGENTO11Y_PROTOCOL", "http")
			t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", "false")
			t.Setenv("SIGIL_USER_ID", "")
			t.Setenv("SIGIL_TAGS", "")
			t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "full")
			t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
			t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
			t.Setenv("AGENTO11Y_AUTO_CODING_AGENT_TAGS", "false")

			var logs bytes.Buffer
			send := func(event map[string]any) {
				t.Helper()
				event["conversation_id"] = "conv-birke"
				raw, err := json.Marshal(event)
				if err != nil {
					t.Fatal(err)
				}
				if err := Hook(context.Background(), bytes.NewReader(raw), io.Discard, log.New(&logs, "", 0)); err != nil {
					t.Fatalf("Hook(%s): %v", event["hook_event_name"], err)
				}
			}

			send(map[string]any{"hook_event_name": "preCompact", "generation_id": "gen-1", "model": "gpt-5", "trigger": "auto", "context_tokens": 90000, "timestamp": "2026-11-05T14:00:00Z"})
			if !strings.Contains(logs.String(), "(preserving compaction for sessionEnd retry)") {
				t.Fatalf("preCompact's export did not fail:\n%s", logs.String())
			}
			paths := fragment.CompactionFilePaths("conv-birke")
			if len(paths) != 1 {
				t.Fatalf("saved compactions = %v, want one", paths)
			}
			raw, err := readFile(paths[0])
			if err != nil {
				t.Fatal(err)
			}
			if got, want := strings.Contains(raw, `"metricsRecorded":true`), metrics == "delivered"; got != want {
				t.Fatalf("saved compaction metricsRecorded=%v, want %v: %s", got, want, raw)
			}
			mu.Lock()
			if failedMetricPosts == 0 {
				t.Error("failed preCompact did not attempt a metric export")
			}
			if metrics == "sweep failed after delivery" {
				// The first sweep's metrics arrive, its export does not.
				rejectMetrics = false
				mu.Unlock()
				send(map[string]any{"hook_event_name": "sessionEnd", "reason": "window_close", "timestamp": "2026-11-05T14:05:00Z"})
				paths := fragment.CompactionFilePaths("conv-birke")
				if len(paths) != 1 {
					t.Fatalf("failed sweep left %v, want the compaction kept\nhook log:\n%s", paths, logs.String())
				}
				raw, err := readFile(paths[0])
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(raw, `"metricsRecorded":true`) {
					t.Fatalf("failed sweep did not mark the delivered metrics: %s", raw)
				}
				mu.Lock()
			}
			failing = false
			mu.Unlock()

			send(map[string]any{"hook_event_name": "sessionEnd", "reason": "window_close", "timestamp": "2026-11-05T14:10:00Z"})

			mu.Lock()
			defer mu.Unlock()
			if len(stored) != 1 {
				t.Fatalf("stored generations = %v, want the compaction once\nhook log:\n%s", stored, logs.String())
			}
			for id, count := range stored {
				if count != 1 {
					t.Fatalf("compaction %s stored %d times", id, count)
				}
			}
			if left := fragment.CompactionFilePaths("conv-birke"); len(left) != 0 {
				t.Fatalf("confirmed retry left %v", left)
			}
			var total uint64
			for _, count := range operations {
				total += count
			}
			if total != 1 {
				t.Fatalf("gen_ai.client.operation.duration counted %d operations for one stored compaction (%v)", total, operations)
			}
		})
	}
}

func readFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	return string(data), err
}

// A saved compaction another hook still holds, as preCompact does while it
// exports, is left alone by the sweep: not exported, not removed.
func TestHookSweepLeavesCompactionHeldByAnotherHook(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(state, "config"))
	t.Setenv("HOME", state)

	var (
		mu       sync.Mutex
		exported int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/v1/generations:export" {
			exported++
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", "")

	var logs bytes.Buffer
	send := func(event map[string]any) {
		t.Helper()
		event["conversation_id"] = "conv-birke"
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if err := Hook(context.Background(), bytes.NewReader(raw), io.Discard, log.New(&logs, "", 0)); err != nil {
			t.Fatal(err)
		}
	}
	send(map[string]any{"hook_event_name": "preCompact", "generation_id": "gen-1", "model": "gpt-5", "trigger": "auto", "timestamp": "2026-11-05T15:00:00Z"})
	paths := fragment.CompactionFilePaths("conv-birke")
	if len(paths) != 1 {
		t.Fatalf("saved compactions = %v", paths)
	}
	// Another process holds the record's lock.
	if err := os.WriteFile(paths[0]+".lock", []byte("pid=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	before := exported
	mu.Unlock()

	send(map[string]any{"hook_event_name": "sessionEnd", "reason": "window_close", "timestamp": "2026-11-05T15:05:00Z"})

	mu.Lock()
	defer mu.Unlock()
	if exported != before {
		t.Errorf("sweep exported a compaction another hook holds")
	}
	if left := fragment.CompactionFilePaths("conv-birke"); len(left) != 1 {
		t.Errorf("sweep removed a held compaction: %v", left)
	}
	if !strings.Contains(logs.String(), "is held by another hook, leaving it") {
		t.Errorf("hook log:\n%s", logs.String())
	}
}
