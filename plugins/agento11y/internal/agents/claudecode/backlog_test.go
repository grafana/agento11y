package claudecode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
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

// oneChunkPerHook makes every hook stop after one chunk, as a hook short of
// time does, so a test can check what a later hook picks up.
func oneChunkPerHook(t *testing.T) {
	t.Helper()
	old := nextChunkAllowed
	nextChunkAllowed = func(context.Context) bool { return false }
	t.Cleanup(func() { nextChunkAllowed = old })
}

func setMaxTurnsPerHook(t *testing.T, n int) {
	t.Helper()
	old := maxTurnsPerHook
	maxTurnsPerHook = n
	t.Cleanup(func() { maxTurnsPerHook = old })
}

// A chunked export maps the transcript into the same generations as one read
// of the whole backlog, each sent once, whether the chunks share one hook or
// each get their own.
func TestHook_ChunkedBacklogMatchesSingleRead(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	url, exports := startGenerationExportServer(t)
	setHookExportEnv(t, url)

	const sessionID = "backlog-session"
	path := filepath.Join(t.TempDir(), sessionID+".jsonl")
	writeBacklogTranscript(t, path, sessionID, 9)
	input := hookInput{HookEventName: "Stop", SessionID: sessionID, TranscriptPath: path}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if runs := drainHooks(t, input, exports); runs != 1 {
		t.Fatalf("unchunked export took %d hooks, want 1", runs)
	}
	want := exportedIDs(*exports)
	// 9 answers plus 5 tool calls.
	if len(slices.Compact(slices.Clone(want))) != 14 {
		t.Fatalf("single read exported %d generations, want 14: %v", len(want), want)
	}

	setMaxTurnsPerHook(t, 2)
	for _, tc := range []struct {
		name     string
		oneChunk bool
		hooks    int
	}{
		{name: "chunks in one hook", hooks: 1},
		{name: "one chunk per hook", oneChunk: true, hooks: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.oneChunk {
				oneChunkPerHook(t)
			}
			*exports = nil
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			if runs := drainHooks(t, input, exports); runs != tc.hooks {
				t.Fatalf("chunked export took %d hooks, want %d", runs, tc.hooks)
			}
			if len(*exports) < 7 {
				t.Fatalf("sent %d export requests, want one per chunk of 2", len(*exports))
			}
			// Equal sorted lists also rule out a chunk sending a generation twice.
			if got := exportedIDs(*exports); !slices.Equal(got, want) {
				t.Fatalf("chunked export = %v, want the single read's %v", got, want)
			}
			if got := state.Load(sessionID).Offset; got != info.Size() {
				t.Fatalf("offset = %d after the backlog drained, want the transcript size %d", got, info.Size())
			}
		})
	}
}

// SessionEnd is the last hook a session gets, so it exports every chunk the
// budget allows rather than leaving turns for a hook that never comes.
func TestHook_SessionEndExportsWholeBacklog(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	url, exports := startGenerationExportServer(t)
	setHookExportEnv(t, url)
	setMaxTurnsPerHook(t, 2)

	const sessionID = "backlog-end-session"
	path := filepath.Join(t.TempDir(), sessionID+".jsonl")
	writeBacklogTranscript(t, path, sessionID, 5)
	runHookForTest(t, hookInput{HookEventName: "SessionEnd", SessionID: sessionID, TranscriptPath: path})

	// 5 answers plus 3 tool calls.
	if got := exportedIDs(*exports); len(got) != 8 {
		t.Fatalf("SessionEnd exported %d of 8 generations: %v", len(got), got)
	}
}

// A subagent spawned by a turn in a later chunk waits for that chunk. Mapped
// earlier, its first generation would be exported without the parent link and
// never sent again. A subagent turn that reuses the request ID of a parent turn
// in a later chunk takes a suffixed ID, as it does when one read maps both;
// taking the plain ID first would make Sigil drop the parent turn as a repeat.
func TestHook_ChunkedBacklogKeepsSubagentParent(t *testing.T) {
	for _, tc := range []struct {
		name            string
		subagentRequest string
	}{
		{name: "own request ID", subagentRequest: "req-side"},
		{name: "request ID of a later parent turn", subagentRequest: "req-done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			url, exports := startGenerationExportServer(t)
			setHookExportEnv(t, url)
			t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "metadata_only")

			const sessionID = "084e2f13-b8e9-4971-801e-4b2d6334ceec"
			const agentID = "a18f9a9d9f1f3d28e"
			dir := t.TempDir()
			transcriptPath := filepath.Join(dir, sessionID+".jsonl")
			subDir := filepath.Join(dir, sessionID, "subagents")
			if err := os.MkdirAll(subDir, 0o755); err != nil {
				t.Fatal(err)
			}
			parent := strings.Join([]string{
				buildHookUserJSONL(sessionID, "first"),
				buildHookAssistantJSONL(sessionID, "req-a", "end_turn", "a", 5),
				buildHookUserJSONL(sessionID, "second"),
				buildHookAssistantJSONL(sessionID, "req-b", "end_turn", "b", 5),
				buildHookUserJSONL(sessionID, "investigate"),
				buildHookAssistantLineAt(sessionID, "req-parent", "tool_use", hookFixtureTimestamp, []any{map[string]any{
					"type": "tool_use", "id": "agent_1", "name": "Agent",
					"input": map[string]any{"subagent_type": "general-purpose", "description": "look around"},
				}}, 7),
				buildHookToolResultJSONL(sessionID, "agent_1", "agentId: "+agentID+"\nTranscript dir: "+subDir+"\nfound it"),
				buildHookAssistantJSONL(sessionID, "req-done", "end_turn", "done", 5),
			}, "\n") + "\n"
			if err := os.WriteFile(transcriptPath, []byte(parent), 0o644); err != nil {
				t.Fatal(err)
			}
			sub := strings.Join([]string{
				buildHookUserJSONL(sessionID, "look around"),
				buildHookSidechainAssistantJSONL(sessionID, tc.subagentRequest, agentID, "general-purpose", "found it", 40),
			}, "\n") + "\n"
			if err := os.WriteFile(filepath.Join(subDir, "agent-"+agentID+".jsonl"), []byte(sub), 0o644); err != nil {
				t.Fatal(err)
			}
			input := hookInput{HookEventName: "Stop", SessionID: sessionID, TranscriptPath: transcriptPath}

			subagentParents := func() map[string][]string {
				out := map[string][]string{}
				for _, batch := range *exports {
					for _, gen := range subagentExports(batch) {
						out[gen.ID] = append(out[gen.ID], strings.Join(gen.ParentGenerationIDs, ","))
					}
				}
				return out
			}

			t.Setenv("XDG_STATE_HOME", t.TempDir())
			drainHooks(t, input, exports)
			want := subagentParents()
			wantIDs := exportedIDs(*exports)
			if len(want) != 1 {
				t.Fatalf("single read exported subagent generations %v, want one", want)
			}
			for id, parents := range want {
				if len(parents) != 1 || parents[0] == "" {
					t.Fatalf("single read exported subagent %s with parents %v, want one link", id, parents)
				}
			}
			if len(slices.Compact(slices.Clone(wantIDs))) != len(wantIDs) {
				t.Fatalf("single read exported a generation ID twice: %v", wantIDs)
			}

			setMaxTurnsPerHook(t, 1)
			oneChunkPerHook(t)
			*exports = nil
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			drainHooks(t, input, exports)
			if got := subagentParents(); !maps.EqualFunc(got, want, slices.Equal) {
				t.Fatalf("chunked export sent subagent generations %v, want %v", got, want)
			}
			// Equal sorted lists also rule out an ID sent twice.
			if got := exportedIDs(*exports); !slices.Equal(got, wantIDs) {
				t.Fatalf("chunked export sent generation IDs %v, want the single read's %v", got, wantIDs)
			}
		})
	}
}

// tokenCollector stands in for Sigil and the OTLP collector. It stores
// generations, and keeps the latest sum of each gen_ai.client.token.usage
// series: each hook process starts new cumulative series, so their sum is
// what Prometheus increase() reports.
type tokenCollector struct {
	mu     sync.Mutex
	stored map[string]int
	series map[string]float64
	// failing answers every generation export with 503, as a hook that cannot
	// finish its export sees. Metrics are still accepted.
	failing bool
	// perGeneration is how long accepting each generation takes.
	perGeneration time.Duration
}

func startTokenCollector(t *testing.T) *tokenCollector {
	t.Helper()
	c := &tokenCollector{stored: map[string]int{}, series: map[string]float64{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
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
			c.mu.Lock()
			failing, delay := c.failing, time.Duration(len(request.Generations))*c.perGeneration
			c.mu.Unlock()
			if failing {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
			c.mu.Lock()
			for _, generation := range request.Generations {
				c.stored[generation.ID]++
			}
			c.mu.Unlock()
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			acceptGenerationExport(w, r)
		case "/v1/metrics":
			var request colmetricpb.ExportMetricsServiceRequest
			if err := proto.Unmarshal(body, &request); err != nil {
				t.Error(err)
			}
			c.mu.Lock()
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
							c.series[key] = point.GetSum()
						}
					}
				}
			}
			c.mu.Unlock()
			w.Header().Set("Content-Type", "application/x-protobuf")
		default:
			w.Header().Set("Content-Type", "application/x-protobuf")
		}
	}))
	t.Cleanup(server.Close)
	setHookExportEnv(t, server.URL)
	t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", "false")
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	return c
}

func (c *tokenCollector) setFailing(failing bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failing = failing
}

// expectOnce checks that every generation was stored once and that the token
// metric counted want tokens in all.
func (c *tokenCollector) expectOnce(t *testing.T, generations int, want float64) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.stored) != generations {
		t.Fatalf("stored %d generations, want %d: %v", len(c.stored), generations, c.stored)
	}
	for id, count := range c.stored {
		if count != 1 {
			t.Fatalf("generation %s exported %d times, want once: %v", id, count, c.stored)
		}
	}
	var tokens float64
	for _, sum := range c.series {
		tokens += sum
	}
	if tokens != want {
		t.Fatalf("gen_ai.client.token.usage counted %v tokens, want %v", tokens, want)
	}
}

// writeBacklogTranscript's 8-turn backlog: 8 answers plus 4 tool calls, each
// with 3 input tokens; answers have 10 output tokens and tool calls 7.
const (
	backlogGenerations = 12
	backlogTokens      = 12*3 + 8*10 + 4*7
)

// A backlog larger than one hook drains over several Stops, and each turn's
// tokens reach gen_ai.client.token.usage once. Before chunking, a backlog too
// big for one hook never saved its offset, so every Stop re-counted all of it.
func TestHook_BacklogDrainCountsTokensOnce(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	collector := startTokenCollector(t)
	// Exporting the whole backlog in one hook takes longer than the hook's
	// budget, as it does for a session thousands of turns behind. Each chunk
	// fits.
	collector.perGeneration = 100 * time.Millisecond
	setMaxTurnsPerHook(t, 3)
	oldTimeout := hookExportTimeout
	hookExportTimeout = time.Second
	t.Cleanup(func() { hookExportTimeout = oldTimeout })

	const sessionID = "backlog-metric-session"
	path := filepath.Join(t.TempDir(), sessionID+".jsonl")
	writeBacklogTranscript(t, path, sessionID, 8)
	input := hookInput{HookEventName: "Stop", SessionID: sessionID, TranscriptPath: path}

	logs := runHookForTest(t, input)
	if !strings.Contains(logs, "backlog: exported through") {
		t.Fatalf("first hook did not report a partial backlog:\n%s", logs)
	}
	// 12 generations 3 at a time; the first hook already ran out of time.
	for range 4 {
		runHookForTest(t, input)
	}
	collector.expectOnce(t, backlogGenerations, backlogTokens)
}

// A hook from before chunking failed with the whole backlog mapped, after its
// metrics were delivered, and remembered every turn's key. The backlog then
// drains over several hooks, and none of them counts those turns again: a
// chunk drops only the keys it sent.
func TestHook_BacklogDrainKeepsEarlierMetricKeys(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	collector := startTokenCollector(t)

	const sessionID = "backlog-retry-session"
	path := filepath.Join(t.TempDir(), sessionID+".jsonl")
	writeBacklogTranscript(t, path, sessionID, 8)
	input := hookInput{HookEventName: "Stop", SessionID: sessionID, TranscriptPath: path}

	collector.setFailing(true)
	if logs := runHookForTest(t, input); !strings.Contains(logs, "flush:") {
		t.Fatalf("the first hook's export did not fail:\n%s", logs)
	}
	failed := state.Load(sessionID)
	var generationKeys int
	for _, key := range failed.MetricsRecorded {
		if strings.HasPrefix(key, "generation:") {
			generationKeys++
		}
	}
	if failed.Offset != 0 || generationKeys != backlogGenerations {
		t.Fatalf("failed hook state: offset %d, %d generation keys, want 0 and %d", failed.Offset, generationKeys, backlogGenerations)
	}

	collector.setFailing(false)
	setMaxTurnsPerHook(t, 3)
	oneChunkPerHook(t)
	for range 5 {
		runHookForTest(t, input)
	}
	collector.expectOnce(t, backlogGenerations, backlogTokens)
	if remembered := state.Load(sessionID).MetricsRecorded; len(remembered) != 0 {
		t.Fatalf("metrics_recorded = %v after the backlog drained, want it cleared", remembered)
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
