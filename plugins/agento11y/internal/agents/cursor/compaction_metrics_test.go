package cursor

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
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
			h := newLinkHarness(t, "conv-birke")
			t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", "false")
			t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", h.url)

			// All guarded by h.mu.
			var (
				failing           = true
				rejectMetrics     = metrics != "delivered"
				failedMetricPosts int
				// Cumulative histograms repeat their running count on every
				// export, so keep the latest count per series. Each hook
				// process starts new series.
				operations = map[string]uint64{}
			)
			h.setReject(func(map[string]any) bool { return failing })
			h.onMetrics(func(w http.ResponseWriter, body []byte) {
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
			})

			h.compact("gen-1", "2026-11-05T14:00:00Z", 90000)
			if !strings.Contains(h.logs.String(), "(preserving compaction for sessionEnd retry)") {
				t.Fatalf("preCompact's export did not fail:\n%s", h.logs.String())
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
			h.mu.Lock()
			if failedMetricPosts == 0 {
				t.Error("failed preCompact did not attempt a metric export")
			}
			if metrics == "sweep failed after delivery" {
				// The first sweep's metrics arrive, its export does not.
				rejectMetrics = false
				h.mu.Unlock()
				h.sessionEnd("2026-11-05T14:05:00Z")
				paths := fragment.CompactionFilePaths("conv-birke")
				if len(paths) != 1 {
					t.Fatalf("failed sweep left %v, want the compaction kept\nhook log:\n%s", paths, h.logs.String())
				}
				raw, err := readFile(paths[0])
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(raw, `"metricsRecorded":true`) {
					t.Fatalf("failed sweep did not mark the delivered metrics: %s", raw)
				}
				h.mu.Lock()
			}
			failing = false
			h.mu.Unlock()

			h.sessionEnd("2026-11-05T14:10:00Z")

			if order, _, count := h.exported(); len(order) != 1 || count[order[0]] != 1 {
				t.Fatalf("stored generations = %v, want the compaction once\nhook log:\n%s", count, h.logs.String())
			}
			if left := fragment.CompactionFilePaths("conv-birke"); len(left) != 0 {
				t.Fatalf("confirmed retry left %v", left)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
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
