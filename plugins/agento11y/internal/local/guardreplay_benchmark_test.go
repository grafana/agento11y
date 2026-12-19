package local

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/require"
)

const (
	benchmarkGenerations        = 10
	benchmarkCallsPerGeneration = 10
	benchmarkCallsPerSession    = benchmarkGenerations * benchmarkCallsPerGeneration
)

func seedReplayHistory(b *testing.B, storage *Storage, before time.Time) {
	b.Helper()
	const sessions = maxReplayCalls / benchmarkCallsPerSession
	const spacing = 90 * 24 * time.Hour / sessions
	const word = "context "
	input := []agento11y.Message{agento11y.UserTextMessage(strings.Repeat(word, 100*1024/len(word)))}
	// Three changed calls per session keep the result below 32 MiB at the call limit.
	commands := []string{"git status", "go test ./...", "git diff", "pwd", "ls -la", "git log -1"}
	changes := []string{"git push --force origin main", "rm -rf build", "echo " + replayTestSecret}
	for i := range sessions {
		id := fmt.Sprintf("session-%03d", i)
		start := before.Add(-time.Duration(i)*spacing - spacing/2)
		records := make([]generationRecord, benchmarkGenerations)
		for j := range records {
			at := start.Add(time.Duration(j) * time.Second)
			parts := make([]agento11y.Part, benchmarkCallsPerGeneration)
			for k := range parts {
				command := commands[k%len(commands)]
				if j == 0 && k < len(changes) {
					command = changes[k]
				}
				args := fmt.Sprintf(`{"command":%q}`, command)
				parts[k] = agento11y.ToolCallPart(agento11y.ToolCall{
					ID: fmt.Sprintf("call-%d", k), Name: "Bash", InputJSON: json.RawMessage(args),
				})
			}
			gen := agento11y.Generation{
				ID: fmt.Sprintf("gen-%03d-%02d", i, j), ConversationID: id, ConversationTitle: "Test a change",
				AgentName: "claude-code", StartedAt: at, Input: input,
				Output: []agento11y.Message{{Role: "assistant", Parts: parts}},
			}
			raw, err := json.Marshal(gen)
			require.NoError(b, err)
			records[j] = generationRecord{ReceivedAt: at.Format(time.RFC3339), ConversationID: id, GenerationID: gen.ID, Generation: raw}
		}
		_, err := storage.AppendGenerations(id, records)
		require.NoError(b, err)
	}
}

// Run with -run '^$' -bench '^BenchmarkGuardReplay$' -benchtime=1x.
// The viewer loads scope first. Keep summary decoding and hook allocations out of the scan measurements.
func BenchmarkGuardReplay(b *testing.B) {
	envconfig.PinAliasEnvBlank(b)
	dir := b.TempDir()
	storage, err := NewStorage(filepath.Join(dir, "local"))
	require.NoError(b, err)
	require.NoError(b, storage.openSQL(nil))
	b.Cleanup(func() { _ = storage.Close() })
	s := NewServer(storage, nil, filepath.Join(dir, "config.env"))
	b.Cleanup(s.Close)
	require.NoError(b, os.WriteFile(s.configPath, []byte("AGENTO11Y_GUARDS_ENABLED=true\nAGENTO11Y_LOCAL_FORWARD=false\n"), 0o600))
	git, err := packRule(packGit)
	require.NoError(b, err)
	require.NoError(b, guardeval.WriteRules(s.guards.RulesPath, []guardeval.Rule{git}))
	snap, err := s.guardSnapshot()
	require.NoError(b, err)
	proposal, err := snap.buildProposal(guardDraft{Enabled: true, Edits: map[string]guardEdit{
		packGit:         {Enabled: true, Excluded: []string{"force-push"}},
		packDestructive: {Enabled: true},
		packSecrets:     {Enabled: true},
	}})
	require.NoError(b, err)
	before := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	seedReplayHistory(b, storage, before)
	var rawBytes, recordBytes int64
	require.NoError(b, storage.sql.db.QueryRow(`SELECT (SELECT sum(raw_bytes) FROM generation),
		sum(record_bytes) FROM replay_record`).Scan(&rawBytes, &recordBytes))
	require.Greater(b, rawBytes, int64(maxReplayReadBytes))
	require.Less(b, recordBytes, int64(maxReplayReadBytes))
	coverage, err := storage.replayScope(b.Context(), replayScope{Days: 90, Before: before})
	require.NoError(b, err)
	require.Equal(b, maxReplayCalls, coverage.Calls)

	b.Run("idle", func(b *testing.B) {
		benchmarkReplayHooks(b, s, func() error {
			time.Sleep(time.Second)
			return nil
		})
		b.ReportMetric(0, "ns/op")
	})
	for _, tc := range []struct{ days, calls int }{{30, 83_300}, {90, maxReplayCalls}} {
		scope := replayScope{Days: tc.days, Before: before}
		b.Run(fmt.Sprintf("%dd/scan", tc.days), func(b *testing.B) {
			b.ReportAllocs()
			baseline := replayLiveHeap()
			var result *replayComparison
			var err error
			for b.Loop() {
				result, err = storage.compareReplay(b.Context(), scope, snap, proposal)
				if err != nil {
					b.Fatal(err)
				}
			}
			calls := result.Coverage.Calls
			require.Equal(b, tc.calls, calls)
			require.Equal(b, 3*calls/benchmarkCallsPerSession, result.Stats.Changed.Calls)
			var cache replayRuns
			defer cache.clear()
			run := &replayRun{replayComparison: result, RunID: "benchmark", Scope: scope, Revision: snap.revision, Review: proposal.review}
			require.NoError(b, cache.put(run, time.Now()))
			b.ReportMetric(float64(calls), "calls/op")
			b.ReportMetric(float64(len(result.rows)), "rows/op")
			b.ReportMetric(float64(result.rowBytes), "row-B/op")
			b.ReportMetric(float64(cache.bytes), "cache-B/op")
			b.ReportMetric(replayLiveHeap()-baseline, "retained-heap-B")
		})
		b.Run(fmt.Sprintf("%dd/hooks", tc.days), func(b *testing.B) {
			benchmarkReplayHooks(b, s, func() error {
				_, err := storage.compareReplay(b.Context(), scope, snap, proposal)
				return err
			})
		})
	}
}

func replayLiveHeap() float64 {
	// A second collection releases the previous cycle's sync.Pool entries.
	runtime.GC()
	runtime.GC()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	return float64(mem.HeapAlloc)
}

// The daemon flushes the verdict before it appends the guard log. A client does not wait for that write.
type replayHookRecorder struct {
	*httptest.ResponseRecorder
	flushed time.Time
}

func (r *replayHookRecorder) Flush() {
	r.ResponseRecorder.Flush()
	r.flushed = time.Now()
}

func benchmarkReplayHooks(b *testing.B, s *Server, scan func() error) {
	body := hookToolJSON("Bash", `{"command":"git push --force origin main"}`)
	probe := func() time.Duration {
		req := newLocalRequest(http.MethodPost, hookEvaluatePath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rr := &replayHookRecorder{ResponseRecorder: httptest.NewRecorder()}
		start := time.Now()
		s.ServeHTTP(rr, req)
		resp, err := decodeHookEvaluateResponse(rr.Body.Bytes())
		if err != nil || rr.Code != http.StatusOK || rr.flushed.IsZero() || resp.Action != agento11y.HookActionDeny || resp.RuleID != packRuleID(packGit) {
			b.Fatalf("unexpected live hook response: %s", rr.Body)
		}
		return rr.flushed.Sub(start)
	}
	probe()
	runtime.GC()
	heap := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	var peak uint64
	var samples []time.Duration
	for b.Loop() {
		done := make(chan error, 1)
		go func() { done <- scan() }()
		ticker := time.NewTicker(5 * time.Millisecond)
	sampling:
		for {
			select {
			case err := <-done:
				ticker.Stop()
				require.NoError(b, err)
				break sampling
			case <-ticker.C:
				metrics.Read(heap)
				peak = max(peak, heap[0].Value.Uint64())
				samples = append(samples, probe())
			}
		}
	}
	require.NotEmpty(b, samples)
	slices.Sort(samples)
	b.ReportMetric(float64(peak), "peak-heap-B")
	b.ReportMetric(float64(len(samples)), "hooks")
	b.ReportMetric(float64(samples[(len(samples)-1)/2]), "p50-ns/hook")
	b.ReportMetric(float64(samples[(95*len(samples)-1)/100]), "p95-ns/hook")
}
