package claudecode

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

// writeBacklogTranscript writes turns prompts to path. Even turns call a
// tool before answering, which maps to two generations; odd turns answer
// directly.
func writeBacklogTranscript(t *testing.T, path, sessionID string, turns int) {
	t.Helper()
	var lines []string
	for i := range turns {
		ts := fmt.Sprintf("2025-06-01T12:%02d:00Z", i)
		request := fmt.Sprintf("req-%d", i)
		lines = append(lines, buildHookUserJSONLAt(sessionID, fmt.Sprintf("prompt %d", i), ts))
		if i%2 == 0 {
			tool := fmt.Sprintf("tool-%d", i)
			lines = append(lines,
				buildHookAssistantToolUseJSONLAt(sessionID, request+"-tool", tool, "Bash", ts),
				buildHookToolResultJSONLAt(sessionID, tool, "ok", ts),
			)
		}
		lines = append(lines, buildHookAssistantLineAt(sessionID, request, "end_turn", ts, []any{
			map[string]any{"type": "text", "text": fmt.Sprintf("answer %d", i)},
		}, 10))
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// drainHooks runs Stop hooks until one exports nothing, and returns the
// number of hooks that exported something.
func drainHooks(t *testing.T, input hookInput, exports *[][]exportedGeneration) int {
	t.Helper()
	for runs := range 50 {
		before := len(*exports)
		runHookForTest(t, input)
		if len(*exports) == before {
			return runs
		}
	}
	t.Fatal("the backlog did not drain in 50 hooks")
	return 0
}

func exportedIDs(exports [][]exportedGeneration) []string {
	var ids []string
	for _, batch := range exports {
		for _, gen := range batch {
			ids = append(ids, gen.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

// A chunked export maps the transcript into the same generations as one read
// of the whole backlog, each sent once.
func TestHook_ChunkedBacklogMatchesSingleRead(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	url, exports := startGenerationExportServer(t)
	setHookExportEnv(t, url)

	const sessionID = "backlog-session"
	path := filepath.Join(t.TempDir(), sessionID+".jsonl")
	writeBacklogTranscript(t, path, sessionID, 9)
	input := hookInput{HookEventName: "Stop", SessionID: sessionID, TranscriptPath: path}

	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if runs := drainHooks(t, input, exports); runs != 1 {
		t.Fatalf("unchunked export took %d hooks, want 1", runs)
	}
	want := exportedIDs(*exports)
	// 9 answers plus 5 tool calls.
	if len(slices.Compact(slices.Clone(want))) != 14 {
		t.Fatalf("single read exported %d generations, want 14: %v", len(want), want)
	}

	old := maxTurnsPerHook
	maxTurnsPerHook = 2
	t.Cleanup(func() { maxTurnsPerHook = old })
	*exports = nil
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if runs := drainHooks(t, input, exports); runs != 7 {
		t.Fatalf("chunked export took %d hooks, want 7 for 14 generations 2 at a time", runs)
	}
	if got := exportedIDs(*exports); !slices.Equal(got, want) {
		// Equal sorted lists also rule out a chunk sending a generation twice.
		t.Fatalf("chunked export = %v, want the single read's %v", got, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := state.Load(sessionID).Offset; got != info.Size() {
		t.Fatalf("offset = %d after the backlog drained, want the transcript size %d", got, info.Size())
	}
}

// A backlog larger than one hook drains over several Stops, and each turn's
// tokens reach gen_ai.client.token.usage once. Before chunking, a backlog too
// big for one hook never saved its offset, so every Stop re-counted all of it.
func TestHook_BacklogDrainCountsTokensOnce(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	var (
		mu     sync.Mutex
		stored = map[string]int{}
		// Each hook process starts new cumulative series, so keep the
		// latest sum per series and add the series up.
		tokenSeries = map[string]float64{}
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/generations:export":
			var request struct {
				Generations []struct {
					ID string `json:"id"`
				} `json:"generations"`
			}
			if err := json.Unmarshal(body, &request); err != nil {
				t.Error(err)
			}
			mu.Unlock()
			select {
			case <-time.After(time.Duration(len(request.Generations)) * 100 * time.Millisecond):
			case <-r.Context().Done():
				mu.Lock()
				return
			}
			mu.Lock()
			for _, generation := range request.Generations {
				stored[generation.ID]++
			}
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			acceptGenerationExport(w, r)
		case "/v1/metrics":
			var request colmetricpb.ExportMetricsServiceRequest
			if err := proto.Unmarshal(body, &request); err != nil {
				t.Error(err)
			}
			for _, resource := range request.ResourceMetrics {
				for _, scope := range resource.ScopeMetrics {
					for _, metric := range scope.Metrics {
						if metric.Name != "gen_ai.client.token.usage" {
							continue
						}
						for _, point := range metric.GetHistogram().GetDataPoints() {
							key := fmt.Sprint(point.GetStartTimeUnixNano())
							for _, attribute := range point.Attributes {
								key += "," + attribute.Key + "=" + attribute.Value.GetStringValue()
							}
							tokenSeries[key] = point.GetSum()
						}
					}
				}
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
		default:
			w.Header().Set("Content-Type", "application/x-protobuf")
		}
	}))
	defer server.Close()
	setHookExportEnv(t, server.URL)
	t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", "false")
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)

	// Exporting the whole backlog in one hook takes longer than the hook's
	// budget, as it does for a session thousands of turns behind. Each chunk
	// fits.
	oldTurns, oldTimeout := maxTurnsPerHook, hookExportTimeout
	maxTurnsPerHook, hookExportTimeout = 3, time.Second
	t.Cleanup(func() { maxTurnsPerHook, hookExportTimeout = oldTurns, oldTimeout })

	const sessionID = "backlog-metric-session"
	path := filepath.Join(t.TempDir(), sessionID+".jsonl")
	writeBacklogTranscript(t, path, sessionID, 8)
	input := hookInput{HookEventName: "Stop", SessionID: sessionID, TranscriptPath: path}

	logs := runHookForTest(t, input)
	if !strings.Contains(logs, "backlog: exporting through") {
		t.Fatalf("first hook did not report a partial backlog:\n%s", logs)
	}
	// 12 generations 3 at a time, then one Stop with nothing left.
	for range 4 {
		runHookForTest(t, input)
	}

	mu.Lock()
	defer mu.Unlock()
	// 8 answers plus 4 tool calls.
	if len(stored) != 12 {
		t.Fatalf("stored %d generations, want 12: %v", len(stored), stored)
	}
	for id, count := range stored {
		if count != 1 {
			t.Fatalf("generation %s exported %d times, want once: %v", id, count, stored)
		}
	}
	var tokens float64
	for _, sum := range tokenSeries {
		tokens += sum
	}
	// Every generation has 3 input tokens. Answers have 10 output tokens and
	// tool calls 7.
	const want = 12*3 + 8*10 + 4*7
	if tokens != want {
		t.Fatalf("gen_ai.client.token.usage counted %v tokens, want %d", tokens, want)
	}
}

func TestTurnChunkEnd(t *testing.T) {
	assistant := func(request string) transcript.Line { return transcript.Line{Type: "assistant", RequestID: request} }
	user := transcript.Line{Type: "user"}
	raw := []transcript.Line{user, assistant("a"), user, assistant("a"), user, assistant("b"), assistant(""), assistant(""), user}
	for _, tc := range []struct {
		max, want int
	}{
		// Lines sharing request a are one turn; empty request IDs are a turn each.
		{max: 1, want: 5},
		{max: 2, want: 6},
		{max: 3, want: 7},
		{max: 4, want: len(raw)},
	} {
		if got := turnChunkEnd(raw, tc.max); got != tc.want {
			t.Errorf("turnChunkEnd(max=%d) = %d, want %d", tc.max, got, tc.want)
		}
	}
}
