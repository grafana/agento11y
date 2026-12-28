package local

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeGen writes one generation record the way handleGenerations would.
// Tests don't need to go through HTTP to validate the aggregator.
func writeGen(t *testing.T, s *Storage, convID, genID string, gen agento11y.Generation, receivedAt string) {
	t.Helper()
	if gen.ID == "" {
		gen.ID = genID
	}
	if gen.ConversationID == "" {
		gen.ConversationID = convID
	}
	raw, err := json.Marshal(gen)
	if err != nil {
		t.Fatalf("marshal generation: %v", err)
	}
	rec := generationRecord{
		ReceivedAt:     receivedAt,
		GenerationID:   gen.ID,
		ConversationID: gen.ConversationID,
		Generation:     raw,
	}
	if err := s.AppendGeneration(rec); err != nil {
		t.Fatalf("append: %v", err)
	}
}

func mustParse(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return v
}

func TestTruncateUTF8Safe(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		max   int
		want  string
	}{
		{name: "short ascii unchanged", input: "hello", max: 10, want: "hello"},
		{name: "ascii truncates at max bytes", input: "hello", max: 3, want: "hel…"},
		{name: "does not split two byte rune", input: "abcédef", max: 4, want: "abc…"},
		{name: "keeps full two byte rune at boundary", input: "abcédef", max: 5, want: "abcé…"},
		{name: "does not split emoji", input: "go🙂lang", max: 4, want: "go…"},
		{name: "keeps emoji at boundary", input: "go🙂lang", max: 6, want: "go🙂…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := truncate(tc.input, tc.max)
			assert.Equal(t, tc.want, got)
			assert.True(t, utf8.ValidString(got))
		})
	}
}

// TestListConversations_Aggregates seeds the storage with generations
// across three conversations and asserts the per-conversation rollups:
// token sums, call counts, distinct agents/models, status derivation,
// and sort order.
func TestListConversations_Aggregates(t *testing.T) {
	forEachStorage(t, testListAggregates)
}

func testListAggregates(t *testing.T, s *Storage) {
	// conv-A: two generations, two models, error on the second.
	writeGen(t, s, "conv-A", "g1", agento11y.Generation{
		AgentName:   "pi",
		Model:       agento11y.ModelRef{Provider: "anthropic", Name: "claude-opus-4-7"},
		StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:00:03Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50},
	}, "2026-05-21T10:00:03Z")
	writeGen(t, s, "conv-A", "g2", agento11y.Generation{
		AgentName:     "pi",
		Model:         agento11y.ModelRef{Provider: "anthropic", Name: "claude-opus-4-7"},
		ResponseModel: "claude-opus-4-7-20250901", // distinct from request name
		StartedAt:     mustParse(t, "2026-05-21T10:00:10Z"),
		CompletedAt:   mustParse(t, "2026-05-21T10:00:13Z"),
		Usage:         agento11y.TokenUsage{InputTokens: 200, OutputTokens: 80},
		CallError:     "rate limited",
	}, "2026-05-21T10:00:13Z")

	// conv-B: single generation, distinct agent.
	writeGen(t, s, "conv-B", "g3", agento11y.Generation{
		AgentName:   "claude-code",
		Model:       agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4"},
		StartedAt:   mustParse(t, "2026-05-21T11:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T11:00:01Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 10, OutputTokens: 5},
	}, "2026-05-21T11:00:01Z")

	// conv-C: only a received_at timestamp (no started/completed); the
	// list should still surface it via the received_at fallback.
	writeGen(t, s, "conv-C", "g5", agento11y.Generation{AgentName: "vistra"}, "2026-05-21T11:10:00Z")

	// The list orders conversations by their decoded latest activity.
	got, _, err := s.ListConversations(context.Background(), ConversationListOptions{})
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}

	if len(got) != 3 {
		t.Fatalf("got %d conversations, want 3; got=%+v", len(got), got)
	}

	// Sort order: conv-C (11:10) → conv-B (11:00:01) → conv-A (10:00:13).
	wantOrder := []string{"conv-C", "conv-B", "conv-A"}
	for i, w := range wantOrder {
		if got[i].ID != w {
			t.Errorf("position %d: id = %q, want %q", i, got[i].ID, w)
		}
	}

	byID := map[string]ConversationSummary{}
	for _, c := range got {
		byID[c.ID] = c
	}

	if a := byID["conv-A"]; true {
		if a.Calls != 2 {
			t.Errorf("conv-A calls = %d, want 2", a.Calls)
		}
		if a.InputTokens != 300 || a.OutputTokens != 130 || a.TotalTokens != 430 {
			t.Errorf("conv-A tokens = in=%d out=%d total=%d, want 300/130/430", a.InputTokens, a.OutputTokens, a.TotalTokens)
		}
		if a.TokenBuckets != (TokenBuckets{FreshInput: 300, Output: 130}) {
			t.Errorf("conv-A token_buckets = %+v, want fresh=300 output=130", a.TokenBuckets)
		}
		if len(a.Agents) != 1 || a.Agents[0] != "pi" {
			t.Errorf("conv-A agents = %v, want [pi]", a.Agents)
		}
		// response_model on g2 must surface alongside the request model.
		wantModels := map[string]bool{"claude-opus-4-7": true, "claude-opus-4-7-20250901": true}
		if len(a.Models) != 2 || !wantModels[a.Models[0]] || !wantModels[a.Models[1]] {
			t.Errorf("conv-A models = %v, want both opus variants", a.Models)
		}
		if a.Status != "err" {
			t.Errorf("conv-A status = %q, want err (g2 has call_error)", a.Status)
		}
		if !a.StartedAt.Equal(mustParse(t, "2026-05-21T10:00:00Z")) {
			t.Errorf("conv-A started_at = %v, want 10:00:00 (earliest g1.started_at)", a.StartedAt)
		}
		if !a.LastActivity.Equal(mustParse(t, "2026-05-21T10:00:13Z")) {
			t.Errorf("conv-A last_activity = %v, want 10:00:13 (latest g2.completed_at)", a.LastActivity)
		}
	}

	if c := byID["conv-C"]; true {
		if c.Status != "ok" {
			t.Errorf("conv-C status = %q, want ok", c.Status)
		}
		// received_at fallback drives last_activity when started/completed are zero.
		if !c.LastActivity.Equal(mustParse(t, "2026-05-21T11:10:00Z")) {
			t.Errorf("conv-C last_activity = %v, want 11:10:00 (received_at fallback)", c.LastActivity)
		}
	}
}

func TestToolUsagePairsCallsAndResults(t *testing.T) {
	call := func(id, name string) agento11y.Generation {
		return agento11y.Generation{Output: []agento11y.Message{{
			Role: agento11y.RoleAssistant,
			Parts: []agento11y.Part{{
				Kind:     agento11y.PartKindToolCall,
				ToolCall: &agento11y.ToolCall{ID: id, Name: name},
			}},
		}}}
	}
	result := func(id, name string, failed bool) agento11y.Generation {
		return agento11y.Generation{Input: []agento11y.Message{{
			Role: agento11y.RoleTool,
			Parts: []agento11y.Part{{
				Kind:       agento11y.PartKindToolResult,
				ToolResult: &agento11y.ToolResult{ToolCallID: id, Name: name, IsError: failed},
			}},
		}}}
	}
	cases := []struct {
		name        string
		generations []agento11y.Generation
		want        []ToolUsage
	}{
		{
			name:        "pairs a failed result across generations",
			generations: []agento11y.Generation{call("call-1", "Bash"), result("call-1", "Bash", true)},
			want:        []ToolUsage{{Name: "Bash", Calls: 1, Failures: 1}},
		},
		{
			name: "dedupes a cumulative result by call id",
			generations: []agento11y.Generation{
				call("call-1", "Bash"),
				result("call-1", "Bash", true),
				result("call-1", "Bash", true),
			},
			want: []ToolUsage{{Name: "Bash", Calls: 1, Failures: 1}},
		},
		{
			name:        "duplicate call ids remain distinct without results",
			generations: []agento11y.Generation{call("call-1", "Bash"), call("call-1", "Bash")},
			want:        []ToolUsage{{Name: "Bash", Calls: 2}},
		},
		{
			name: "duplicate Cursor ids pair results FIFO",
			generations: []agento11y.Generation{
				call("call-1", "Bash"),
				call("call-1", "Bash"),
				result("call-1", "Bash", true),
				result("call-1", "Bash", false),
			},
			want: []ToolUsage{{Name: "Bash", Calls: 2, Failures: 1}},
		},
		{
			name: "reused Cursor id ignores old cumulative result",
			generations: []agento11y.Generation{
				call("call-1", "Bash"),
				result("call-1", "Bash", true),
				call("call-1", "Bash"),
				result("call-1", "Bash", true),
			},
			want: []ToolUsage{{Name: "Bash", Calls: 2, Failures: 1}},
		},
		{
			name: "reused Cursor id ignores a mixed-case old cumulative result",
			generations: []agento11y.Generation{
				call("call-1", "Bash"),
				result("call-1", "Bash", false),
				call("call-1", "Bash"),
				{Input: []agento11y.Message{{Parts: []agento11y.Part{
					{ToolResult: &agento11y.ToolResult{ToolCallID: "call-1", Name: "bash"}},
					{ToolResult: &agento11y.ToolResult{ToolCallID: "call-1", Name: "Bash", IsError: true}},
				}}}},
			},
			want: []ToolUsage{{Name: "Bash", Calls: 2, Failures: 1}},
		},
		{
			name: "Pi output result pairs in part order",
			generations: []agento11y.Generation{{Output: []agento11y.Message{{
				Role: agento11y.RoleAssistant,
				Parts: []agento11y.Part{
					{Kind: agento11y.PartKindToolCall, ToolCall: &agento11y.ToolCall{ID: "pi-1", Name: "Read"}},
					{Kind: agento11y.PartKindToolResult, ToolResult: &agento11y.ToolResult{ToolCallID: "pi-1", Name: "Read", IsError: true}},
				},
			}}}},
			want: []ToolUsage{{Name: "Read", Calls: 1, Failures: 1}},
		},
		{
			name: "anonymous mixed-case result pairs with its call",
			generations: []agento11y.Generation{
				call("", "Bash"),
				result("", "bash", true),
			},
			want: []ToolUsage{{Name: "Bash", Calls: 1, Failures: 1}},
		},
		{
			name: "case-folded usage uses the lexical spelling on a tie",
			generations: []agento11y.Generation{
				call("upper", "Bash"),
				call("lower", "bash"),
			},
			want: []ToolUsage{{Name: "Bash", Calls: 2}},
		},
		{
			name: "anonymous same-name failures all count",
			generations: []agento11y.Generation{
				{Output: []agento11y.Message{{Parts: []agento11y.Part{
					{ToolCall: &agento11y.ToolCall{Name: "Bash"}},
					{ToolCall: &agento11y.ToolCall{Name: "Bash"}},
				}}}},
				{Input: []agento11y.Message{{Parts: []agento11y.Part{
					{ToolResult: &agento11y.ToolResult{Name: "Bash", IsError: true}},
					{ToolResult: &agento11y.ToolResult{Name: "Bash", IsError: true}},
				}}}},
			},
			want: []ToolUsage{{Name: "Bash", Calls: 2, Failures: 2}},
		},
		{
			name:        "uses the result name when the call is absent",
			generations: []agento11y.Generation{result("missing-call", "Read", true)},
			want:        []ToolUsage{{Name: "Read", Calls: 1, Failures: 1}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forEachStorage(t, func(t *testing.T, s *Storage) {
				for i, generation := range tc.generations {
					writeGen(t, s, "conv-tools", "g"+strconv.Itoa(i+1), generation, "2026-05-21T10:00:00Z")
				}
				rows, err := s.ToolUsage(context.Background(), ConversationListOptions{})
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, "conv-tools", rows[0].ID)
				assert.Equal(t, tc.want, rows[0].Tools)
			})
		})
	}
}

func TestPeriodGenerationOutputCalls(t *testing.T) {
	forEachStorage(t, testPeriodGenerationOutputCalls)
}

func testPeriodGenerationOutputCalls(t *testing.T, s *Storage) {
	const received = "2026-05-21T10:00:00Z"
	call := agento11y.ToolCallPart(agento11y.ToolCall{ID: "shared", Name: "Bash"})
	orphan := agento11y.ToolResultPart(agento11y.ToolResult{ToolCallID: "other", Name: "Read"})
	writeGen(t, s, "conv", "g1", agento11y.Generation{Tags: map[string]string{"cwd": "/replaced"}}, received)
	writeGen(t, s, "conv", "g2", agento11y.Generation{
		Tags:   map[string]string{"cwd": "/second"},
		Input:  []agento11y.Message{{Parts: []agento11y.Part{call, call}}},
		Output: []agento11y.Message{{Parts: []agento11y.Part{orphan}}},
	}, received)
	writeGen(t, s, "conv", "g1", agento11y.Generation{
		Tags:   map[string]string{"cwd": "/first"},
		Output: []agento11y.Message{{Parts: []agento11y.Part{call, call, agento11y.ToolCallPart(agento11y.ToolCall{Name: "Read"})}}},
	}, received)
	entry := loadTestSummaries(t, s)["conv"]
	require.NotNil(t, entry)
	require.Len(t, entry.generations, 2)
	if s.sql == nil {
		assert.Equal(t, 2, entry.generations[0].record)
	} else {
		assert.Less(t, entry.generations[0].record, entry.generations[1].record, "a re-export keeps its SQLite rowid")
	}
	assert.Equal(t, 3, entry.generations[0].outputCalls)
	assert.Equal(t, "/first", entry.generations[0].workspace)
	assert.Zero(t, entry.generations[1].outputCalls)
	assert.Equal(t, "/second", entry.generations[1].workspace)
	assert.Len(t, entry.toolOccurrences, 4, "tool analytics also counts the orphan result")
}

func TestConversationMetricsPeriodClipping(t *testing.T) {
	forEachStorage(t, testMetricsPeriodClipping)
}

func testMetricsPeriodClipping(t *testing.T, s *Storage) {
	writeGen(t, s, "conv-span", "old", agento11y.Generation{
		ConversationTitle: "Lifetime title",
		AgentName:         "old-agent",
		Model:             agento11y.ModelRef{Name: "old-model"},
		StartedAt:         mustParse(t, "2026-05-21T09:30:00Z"),
		Usage:             agento11y.TokenUsage{InputTokens: 9},
		CallError:         "old error",
		Tags:              map[string]string{"cwd": "/repo", "git.branch": "main"},
	}, "2026-05-21T09:30:00Z")
	// Exact lower boundary and zero tokens: it still counts as a call.
	writeGen(t, s, "conv-span", "lower", agento11y.Generation{
		AgentName: "pi/child",
		Model:     agento11y.ModelRef{Name: "zero-model"},
		StartedAt: mustParse(t, "2026-05-21T10:00:00Z"),
	}, "2026-05-21T10:00:00Z")
	writeGen(t, s, "conv-span", "inside", agento11y.Generation{
		AgentName: "pi",
		Model:     agento11y.ModelRef{Name: "current-model"},
		StartedAt: mustParse(t, "2026-05-21T10:30:00Z"),
		Usage:     agento11y.TokenUsage{InputTokens: 20, OutputTokens: 3},
	}, "2026-05-21T10:30:00Z")
	// Exact upper boundary is excluded.
	writeGen(t, s, "conv-span", "upper", agento11y.Generation{
		AgentName: "future-agent",
		Model:     agento11y.ModelRef{Name: "future-model"},
		StartedAt: mustParse(t, "2026-05-21T11:00:00Z"),
		Usage:     agento11y.TokenUsage{InputTokens: 1000},
	}, "2026-05-21T11:00:00Z")
	writeGen(t, s, "conv-other", "other", agento11y.Generation{
		AgentName:   "pi",
		CompletedAt: mustParse(t, "2026-05-21T10:45:00Z"),
		Tags:        map[string]string{"cwd": "/other"},
	}, "2026-05-21T10:45:00Z")
	writeGen(t, s, "conv-unknown", "unknown", agento11y.Generation{
		AgentName: "pi",
		StartedAt: mustParse(t, "2026-05-21T10:40:00Z"),
	}, "2026-05-21T10:40:00Z")

	since := mustParse(t, "2026-05-21T10:00:00Z")
	before := mustParse(t, "2026-05-21T11:00:00Z")
	rows, matched, aggregate, err := s.ConversationMetrics(context.Background(), ConversationListOptions{Limit: 1, Since: since, Before: before})
	require.NoError(t, err)
	assert.Equal(t, 3, matched, "coverage is counted before the limit")
	assert.Equal(t, 4, aggregate.Calls, "aggregate is calculated before the limit")
	assert.Equal(t, 1, aggregate.Agents, "subagents collapse into their host")
	assert.Equal(t, 3, aggregate.Workspaces, "unknown workspace has its own group")
	assert.Equal(t, TokenBuckets{FreshInput: 20, Output: 3}, aggregate.TokenBuckets)
	assert.Equal(t, []string{"current-model", "zero-model"}, aggregate.Models)
	assert.Equal(t, []WorkspaceAggregate{
		{
			Path:                "/other",
			Sessions:            1,
			TokenBucketsByModel: map[string]TokenBuckets{"": {}},
			LastActivity:        mustParse(t, "2026-05-21T10:45:00Z"),
		},
		{
			Sessions:            1,
			TokenBucketsByModel: map[string]TokenBuckets{"": {}},
			LastActivity:        mustParse(t, "2026-05-21T10:40:00Z"),
		},
		{
			Path:         "/repo",
			Sessions:     1,
			TokenBuckets: TokenBuckets{FreshInput: 20, Output: 3},
			TokenBucketsByModel: map[string]TokenBuckets{
				"current-model": {FreshInput: 20, Output: 3},
				"zero-model":    {},
			},
			DurationSeconds: 30 * 60,
			LastActivity:    mustParse(t, "2026-05-21T10:30:00Z"),
		},
	}, aggregate.WorkspaceRows, "workspace rows cover matches outside the returned page in stable order")
	assert.Equal(t, []BranchAggregate{
		{
			Workspace:           "/other",
			Sessions:            1,
			TokenBucketsByModel: map[string]TokenBuckets{"": {}},
			LastActivity:        mustParse(t, "2026-05-21T10:45:00Z"),
		},
		{
			Sessions:            1,
			TokenBucketsByModel: map[string]TokenBuckets{"": {}},
			LastActivity:        mustParse(t, "2026-05-21T10:40:00Z"),
		},
		{
			Name:         "main",
			Workspace:    "/repo",
			Sessions:     1,
			TokenBuckets: TokenBuckets{FreshInput: 20, Output: 3},
			TokenBucketsByModel: map[string]TokenBuckets{
				"current-model": {FreshInput: 20, Output: 3},
				"zero-model":    {},
			},
			DurationSeconds: 30 * 60,
			LastActivity:    mustParse(t, "2026-05-21T10:30:00Z"),
		},
	}, aggregate.BranchRows, "branch rows keep the same branch name in two workspaces apart")
	require.Len(t, rows, 1)
	assert.Equal(t, "conv-other", rows[0].ID, "clipped newest activity controls order")
	assert.Equal(t, mustParse(t, "2026-05-21T10:45:00Z"), rows[0].StartedAt, "missing start uses generation time")
	assert.Equal(t, rows[0].StartedAt, rows[0].LastActivity)

	workspace := "/repo"
	rows, matched, aggregate, err = s.ConversationMetrics(context.Background(), ConversationListOptions{Since: since, Before: before, Workspace: &workspace})
	require.NoError(t, err)
	assert.Equal(t, 1, matched)
	require.Len(t, rows, 1)
	got := rows[0]
	assert.Equal(t, "Lifetime title", got.Title)
	assert.Equal(t, "/repo", got.Workspace)
	assert.Equal(t, "main", got.Branch)
	assert.Equal(t, 2, got.Calls)
	assert.Equal(t, int64(20), got.InputTokens)
	assert.Equal(t, int64(3), got.OutputTokens)
	assert.Equal(t, int64(23), got.TotalTokens)
	assert.Equal(t, TokenBuckets{FreshInput: 20, Output: 3}, got.TokenBuckets)
	assert.Equal(t, map[string]TokenBuckets{
		"current-model": {FreshInput: 20, Output: 3},
		"zero-model":    {},
	}, got.TokenBucketsByModel)
	assert.Equal(t, []string{"pi", "pi/child"}, got.Agents)
	assert.Equal(t, []string{"current-model", "zero-model"}, got.Models)
	assert.Equal(t, "ok", got.Status, "an error outside the period does not leak into status")
	assert.Equal(t, 1, got.Subagents)
	assert.Equal(t, since, got.StartedAt)
	assert.Equal(t, mustParse(t, "2026-05-21T10:30:00Z"), got.LastActivity)

	assert.Equal(t, 2, aggregate.Calls)
	assert.Equal(t, map[string]TokenBuckets{
		"current-model": {FreshInput: 20, Output: 3},
		"zero-model":    {},
	}, aggregate.TokenBucketsByModel)
	assert.Equal(t, []WorkspaceAggregate{{
		Path:         "/repo",
		Sessions:     1,
		TokenBuckets: TokenBuckets{FreshInput: 20, Output: 3},
		TokenBucketsByModel: map[string]TokenBuckets{
			"current-model": {FreshInput: 20, Output: 3},
			"zero-model":    {},
		},
		DurationSeconds: 30 * 60,
		LastActivity:    mustParse(t, "2026-05-21T10:30:00Z"),
	}}, aggregate.WorkspaceRows)
	assert.Equal(t, []BranchAggregate{{
		Name:         "main",
		Workspace:    "/repo",
		Sessions:     1,
		TokenBuckets: TokenBuckets{FreshInput: 20, Output: 3},
		TokenBucketsByModel: map[string]TokenBuckets{
			"current-model": {FreshInput: 20, Output: 3},
			"zero-model":    {},
		},
		DurationSeconds: 30 * 60,
		LastActivity:    mustParse(t, "2026-05-21T10:30:00Z"),
	}}, aggregate.BranchRows)

	blank := ""
	rows, matched, _, err = s.ConversationMetrics(context.Background(), ConversationListOptions{Since: since, Before: before, Workspace: &blank})
	require.NoError(t, err)
	assert.Equal(t, 1, matched)
	require.Len(t, rows, 1)
	assert.Equal(t, "conv-unknown", rows[0].ID)

	previous, matched, previousAggregate, err := s.ConversationMetrics(context.Background(), ConversationListOptions{
		Since: mustParse(t, "2026-05-21T09:00:00Z"), Before: since, Workspace: &workspace,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, matched, "a spanning conversation independently matches the previous period")
	require.Len(t, previous, 1)
	assert.Equal(t, 1, previous[0].Calls)
	assert.Equal(t, 1, previousAggregate.Calls)
	assert.Equal(t, 1, previousAggregate.Errored)
	assert.Equal(t, int64(9), previous[0].InputTokens)
	assert.Equal(t, []string{"old-agent"}, previous[0].Agents)
	assert.Equal(t, "err", previous[0].Status)

	tied := aggregateConversationMetrics([]ConversationSummary{
		{Workspace: "/zeta", LastActivity: before},
		{Workspace: "/alpha", LastActivity: before},
	}, nil)
	require.Len(t, tied.WorkspaceRows, 2)
	assert.Equal(t, "/alpha", tied.WorkspaceRows[0].Path)
	assert.Equal(t, "/zeta", tied.WorkspaceRows[1].Path)

	tiedBranches := aggregateConversationMetrics([]ConversationSummary{
		{Workspace: "/zeta", Branch: "main", LastActivity: before},
		{Workspace: "/alpha", Branch: "main", LastActivity: before},
		{Workspace: "/alpha", Branch: "feat", LastActivity: before},
	}, nil)
	require.Len(t, tiedBranches.BranchRows, 3)
	assert.Equal(t, "feat", tiedBranches.BranchRows[0].Name)
	assert.Equal(t, "/alpha", tiedBranches.BranchRows[0].Workspace)
	assert.Equal(t, "main", tiedBranches.BranchRows[1].Name)
	assert.Equal(t, "/alpha", tiedBranches.BranchRows[1].Workspace)
	assert.Equal(t, "main", tiedBranches.BranchRows[2].Name)
	assert.Equal(t, "/zeta", tiedBranches.BranchRows[2].Workspace)
}

func TestConversationFacetFilters(t *testing.T) {
	forEachStorage(t, testConversationFacetFilters)
}

func testConversationFacetFilters(t *testing.T, s *Storage) {
	writeGen(t, s, "conv-pi", "g1", agento11y.Generation{
		AgentName: "pi",
		Model:     agento11y.ModelRef{Name: "claude-opus-5"},
		StartedAt: mustParse(t, "2026-08-21T10:00:00Z"),
		Usage:     agento11y.TokenUsage{InputTokens: 10},
	}, "2026-08-21T10:00:00Z")
	writeGen(t, s, "conv-pi-sub", "g2", agento11y.Generation{
		AgentName: "pi/explore",
		Model:     agento11y.ModelRef{Name: "claude-haiku-4-5"},
		StartedAt: mustParse(t, "2026-08-21T10:10:00Z"),
		Usage:     agento11y.TokenUsage{InputTokens: 20},
	}, "2026-08-21T10:10:00Z")
	writeGen(t, s, "conv-cc", "g3", agento11y.Generation{
		AgentName: "claude-code",
		Model:     agento11y.ModelRef{Name: "claude-opus-5"},
		StartedAt: mustParse(t, "2026-08-21T10:20:00Z"),
		Usage:     agento11y.TokenUsage{InputTokens: 30},
		CallError: "rate limited",
	}, "2026-08-21T10:20:00Z")

	since := mustParse(t, "2026-08-21T09:00:00Z")
	before := mustParse(t, "2026-08-21T11:00:00Z")
	for _, tc := range []struct {
		name string
		opts ConversationListOptions
		want []string
	}{
		{name: "no facet keeps every conversation", want: []string{"conv-cc", "conv-pi-sub", "conv-pi"}},
		{name: "agent matches the host part", opts: ConversationListOptions{Agent: "pi"}, want: []string{"conv-pi-sub", "conv-pi"}},
		{name: "agent matches a plain name", opts: ConversationListOptions{Agent: "claude-code"}, want: []string{"conv-cc"}},
		{name: "agent does not match a subagent leaf", opts: ConversationListOptions{Agent: "explore"}, want: nil},
		{name: "model is exact", opts: ConversationListOptions{Model: "claude-opus-5"}, want: []string{"conv-cc", "conv-pi"}},
		{name: "status err", opts: ConversationListOptions{Status: "err"}, want: []string{"conv-cc"}},
		{name: "status ok", opts: ConversationListOptions{Status: "ok"}, want: []string{"conv-pi-sub", "conv-pi"}},
		{name: "subagents", opts: ConversationListOptions{MinSubagents: 1}, want: []string{"conv-pi-sub"}},
		{name: "facets compose", opts: ConversationListOptions{Agent: "pi", Model: "claude-opus-5"}, want: []string{"conv-pi"}},
		{name: "facets that share no conversation match none", opts: ConversationListOptions{Agent: "claude-code", Model: "claude-haiku-4-5"}, want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.Since, opts.Before, opts.Exact = since, before, true
			listed, _, err := s.ListConversations(context.Background(), opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, summaryIDs(listed), "list")

			rows, matched, aggregate, err := s.ConversationMetrics(context.Background(), opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, summaryIDs(rows), "metrics")
			assert.Equal(t, len(tc.want), matched, "matched count")
			assert.Equal(t, len(tc.want), aggregate.Calls, "aggregate covers the matched set only")
			assertTokenPointsMatchMetrics(t, s, opts)
		})
	}

	rows, matched, aggregate, err := s.ConversationMetrics(context.Background(), ConversationListOptions{
		Limit: 1, Since: since, Before: before,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"conv-cc"}, summaryIDs(rows))
	assert.Equal(t, 3, matched)
	assert.Equal(t, []string{"claude-code", "pi"}, aggregate.AgentHosts)
	assert.Equal(t, []string{"claude-haiku-4-5", "claude-opus-5"}, aggregate.Models)

	// A facet cuts a candidate before it counts toward the limit, so the page
	// reaches conversations the unfiltered page would have truncated away.
	listed, _, err := s.ListConversations(context.Background(), ConversationListOptions{Limit: 1, MinSubagents: 1})
	require.NoError(t, err)
	assert.Equal(t, []string{"conv-pi-sub"}, summaryIDs(listed))
}

// Sessions reads rows from ListConversations and totals from
// ConversationMetrics, so an error facet that matches only outside the period
// must exclude the conversation from both.
func TestConversationFacetsSelectOneSetAcrossQueries(t *testing.T) {
	forEachStorage(t, testConversationFacetsAcrossQueries)
}

func testConversationFacetsAcrossQueries(t *testing.T, s *Storage) {
	writeGen(t, s, "conv-err-old", "g1", agento11y.Generation{
		AgentName: "pi",
		Model:     agento11y.ModelRef{Name: "claude-opus-5"},
		StartedAt: mustParse(t, "2026-08-20T10:00:00Z"),
		Usage:     agento11y.TokenUsage{InputTokens: 10},
		CallError: "rate limited",
	}, "2026-08-20T10:00:00Z")
	writeGen(t, s, "conv-err-old", "g2", agento11y.Generation{
		AgentName: "pi",
		Model:     agento11y.ModelRef{Name: "claude-opus-5"},
		StartedAt: mustParse(t, "2026-08-26T10:00:00Z"),
		Usage:     agento11y.TokenUsage{InputTokens: 10},
	}, "2026-08-26T10:00:00Z")

	opts := ConversationListOptions{
		Since:  mustParse(t, "2026-08-26T09:00:00Z"),
		Before: mustParse(t, "2026-08-26T11:00:00Z"),
		Status: "err",
		Exact:  true,
	}
	listed, _, err := s.ListConversations(context.Background(), opts)
	require.NoError(t, err)
	assert.Empty(t, summaryIDs(listed), "the errored generation is outside the period")

	rows, matched, _, err := s.ConversationMetrics(context.Background(), opts)
	require.NoError(t, err)
	assert.Empty(t, summaryIDs(rows))
	assert.Equal(t, 0, matched)
	points, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{
		Since: opts.Since, Before: opts.Before, Status: opts.Status, Interval: time.Hour,
	})
	require.NoError(t, err)
	assert.Empty(t, points, "the chart excludes the session the list and totals exclude")

	opts.Status = ""
	listed, _, err = s.ListConversations(context.Background(), opts)
	require.NoError(t, err)
	assert.Equal(t, []string{"conv-err-old"}, summaryIDs(listed))
	rows, matched, _, err = s.ConversationMetrics(context.Background(), opts)
	require.NoError(t, err)
	assert.Equal(t, []string{"conv-err-old"}, summaryIDs(rows))
	assert.Equal(t, 1, matched)
	assertTokenPointsMatchMetrics(t, s, opts)
}

// assertTokenPointsMatchMetrics checks that the token chart sums to the
// Sessions totals for the same filters. The metrics request has a row limit
// of one, because the totals and the chart must both cover every match.
func assertTokenPointsMatchMetrics(t *testing.T, s *Storage, opts ConversationListOptions) {
	t.Helper()
	opts.Limit = 1
	_, _, aggregate, err := s.ConversationMetrics(context.Background(), opts)
	require.NoError(t, err)
	points, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{
		Since: opts.Since, Before: opts.Before, Workspace: opts.Workspace,
		Agent: opts.Agent, Model: opts.Model, Status: opts.Status, MinSubagents: opts.MinSubagents,
		Interval: time.Minute,
	})
	require.NoError(t, err)
	var total TokenBuckets
	byModel := map[string]TokenBuckets{}
	calls := 0
	for _, p := range points {
		total = total.plus(p.TokenBuckets)
		byModel[p.Model] = byModel[p.Model].plus(p.TokenBuckets)
		calls += p.Calls
	}
	assert.Equal(t, aggregate.TokenBuckets, total, "chart total")
	assert.Equal(t, aggregate.TokenBucketsByModel, byModel, "chart series per model")
	assert.Equal(t, aggregate.Calls, calls, "chart calls")
}

// A model or subagent filter selects sessions, and the chart then counts all
// of their in-period usage, as the totals do. Counting only the selected
// model's calls would leave the chart below the totals beside it.
func TestTokenUsagePointsCountWholeSessions(t *testing.T) {
	forEachStorage(t, testTokenUsagePointsCountWholeSessions)
}

func testTokenUsagePointsCountWholeSessions(t *testing.T, s *Storage) {
	for _, seed := range []struct {
		conv, gen, agent, model, when, callError string
		tokens                                   int64
	}{
		{conv: "mixed", gen: "g1", agent: "pi", model: "claude-opus-5", when: "2026-08-21T10:00:00Z", tokens: 100},
		{conv: "mixed", gen: "g2", agent: "pi/explore", model: "claude-haiku-4-5", when: "2026-08-21T10:05:00Z", tokens: 20},
		{conv: "mixed", gen: "g0", agent: "pi", model: "claude-opus-5", when: "2026-08-21T08:00:00Z", tokens: 5000, callError: "old failure"},
		{conv: "haiku", gen: "g1", agent: "codex", model: "claude-haiku-4-5", when: "2026-08-21T10:10:00Z", tokens: 7, callError: "boom"},
		{conv: "opus", gen: "g1", agent: "claude-code", model: "claude-opus-5", when: "2026-08-21T10:20:00Z", tokens: 3},
		{conv: "late", gen: "g1", agent: "pi", model: "claude-opus-5", when: "2026-08-21T11:00:00Z", tokens: 900},
	} {
		writeGen(t, s, seed.conv, seed.gen, agento11y.Generation{
			AgentName: seed.agent,
			Model:     agento11y.ModelRef{Name: seed.model},
			StartedAt: mustParse(t, seed.when),
			Usage:     agento11y.TokenUsage{InputTokens: seed.tokens},
			CallError: seed.callError,
		}, seed.when)
	}
	since := mustParse(t, "2026-08-21T10:00:00Z")
	before := mustParse(t, "2026-08-21T11:00:00Z")
	for _, tc := range []struct {
		name string
		opts ConversationListOptions
		want int64
	}{
		{name: "no filter", want: 130},
		{name: "model keeps the other model in a matching session", opts: ConversationListOptions{Model: "claude-opus-5"}, want: 123},
		{name: "subagents keep the parent agent's usage", opts: ConversationListOptions{MinSubagents: 1}, want: 120},
		{name: "an error outside the period does not select the session", opts: ConversationListOptions{Status: "err"}, want: 7},
		{name: "combined filters", opts: ConversationListOptions{Agent: "pi", Model: "claude-haiku-4-5", Status: "ok"}, want: 120},
		{name: "no match", opts: ConversationListOptions{Agent: "codex", Status: "ok"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.Since, opts.Before, opts.Exact = since, before, true
			assertTokenPointsMatchMetrics(t, s, opts)
			points, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{
				Since: since, Before: before, Agent: opts.Agent, Model: opts.Model,
				Status: opts.Status, MinSubagents: opts.MinSubagents, Interval: time.Hour,
			})
			require.NoError(t, err)
			var total int64
			for _, p := range points {
				total += p.FreshInput
			}
			assert.Equal(t, tc.want, total)
		})
	}
}

// A skills-and-tools drill-down can select a reconciled tool call inside the
// period while its generation is outside. Both queries must keep the
// conversation, and ConversationMetrics must report zero in-period generation
// usage.
func TestConversationMetricsToolCallOutsideItsGeneration(t *testing.T) {
	forEachStorage(t, testMetricsToolCallOutsideItsGeneration)
}

func testMetricsToolCallOutsideItsGeneration(t *testing.T, s *Storage) {
	generatedAt := mustParse(t, "2026-08-21T10:00:00Z")
	writeToolGeneration(t, s, "conv-late-span", "g1", "/repo", generatedAt, "call-1", "Bash", false)
	spanAt := mustParse(t, "2026-08-21T11:30:00Z")
	_, err := s.appendToolSpans([]toolSpanRecord{
		skillSpan("conv-late-span", "span-1", "call-1", "Bash", "org:Review", spanAt, 2*time.Second, false),
		skillSpan("standalone", "span-only", "call-only", "Bash", "org:Review", spanAt, time.Second, false),
	})
	require.NoError(t, err)

	bash, skill := "Bash", "org:Review"
	for _, tc := range []struct {
		name   string
		status string
		skill  bool
		want   []string
	}{
		{name: "no status facet", want: []string{"conv-late-span"}},
		{name: "ok status keeps observation-only session", status: "ok", want: []string{"conv-late-span"}},
		{name: "error status excludes observation-only session", status: "err"},
		{name: "skill keeps observation-only session", skill: true, want: []string{"conv-late-span"}},
		{name: "skill ok status keeps observation-only session", skill: true, status: "ok", want: []string{"conv-late-span"}},
		{name: "skill error status excludes observation-only session", skill: true, status: "err"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := ConversationListOptions{
				Since:  mustParse(t, "2026-08-21T11:00:00Z"),
				Before: mustParse(t, "2026-08-21T12:00:00Z"),
				Tool:   &bash,
				Status: tc.status,
				Exact:  true,
			}
			if tc.skill {
				opts.Tool, opts.Skill = nil, &skill
			}
			listed, _, err := s.ListConversations(context.Background(), opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, summaryIDs(listed), "list")

			rows, matched, aggregate, err := s.ConversationMetrics(context.Background(), opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, summaryIDs(rows), "metrics")
			assert.Equal(t, len(tc.want), matched)
			assert.Equal(t, 0, aggregate.Calls, "no generation of its own falls in the period")
			assert.Equal(t, TokenBuckets{}, aggregate.TokenBuckets)
			if len(tc.want) > 0 {
				require.Len(t, rows, 1)
				assert.Equal(t, spanAt, rows[0].LastActivity, "the call time bounds a row with no in-period generation")
				assert.Equal(t, "ok", rows[0].Status)
			}
		})
	}
}

func TestConversationSkillIdentityAndTimestampEligibility(t *testing.T) {
	forEachStorage(t, testSkillIdentityAndTimestampEligibility)
}

func testSkillIdentityAndTimestampEligibility(t *testing.T, s *Storage) {
	lower := mustParse(t, "2026-08-21T10:00:00Z")
	upper := lower.Add(time.Hour)
	for _, tc := range []struct {
		id, skill, workspace string
		at                   time.Time
	}{
		{"exact", " org:Review ", "/repo", lower},
		{"case", "org:review", "/repo", lower.Add(time.Minute)},
		{"namespace", "other:Review", "/repo", lower.Add(2 * time.Minute)},
		{"unqualified", "Review", "/repo", lower.Add(3 * time.Minute)},
		{"unknown", "org:Review", "", lower.Add(4 * time.Minute)},
		{"blank", " \t ", "/repo", lower.Add(5 * time.Minute)},
		{"before", "org:Review", "/repo", lower.Add(-time.Nanosecond)},
		{"upper", "org:Review", "/repo", upper},
		{"zero", "org:Review", "/repo", time.Time{}},
		{"ancient", "org:Review", "/repo", mustParse(t, "1600-01-01T00:00:00Z")},
		{"future", "org:Review", "/repo", mustParse(t, "2300-01-01T00:00:00Z")},
	} {
		writeToolGeneration(t, s, tc.id, "g1", tc.workspace, lower, "generation-call", "org:Review", false)
		_, err := s.appendToolSpans([]toolSpanRecord{
			skillSpan(tc.id, "span-"+tc.id, "span-call", "Read", tc.skill, tc.at, time.Second, false),
		})
		require.NoError(t, err)
	}
	// Reconciliation must precede range and timestamp checks: a missing span
	// start falls back to the generation time, but an invalid or out-of-range
	// nonzero span start replaces it and cannot select the in-range generation.
	for _, tc := range []struct {
		id string
		at time.Time
	}{
		{"matched-fallback", time.Time{}},
		{"matched-upper", upper},
		{"matched-invalid", mustParse(t, "2300-01-01T00:00:00Z")},
	} {
		writeToolGeneration(t, s, tc.id, "g1", "/repo", lower, "call", "Read", false)
		_, err := s.appendToolSpans([]toolSpanRecord{
			skillSpan(tc.id, "span-"+tc.id, "call", "Read", "org:Matched", tc.at, time.Second, false),
		})
		require.NoError(t, err)
	}
	writeToolGeneration(t, s, "unmarked", "g1", "/repo", lower, "call", "org:Review", false)

	repo, unknown, missing := "/repo", "", "/missing"
	for _, tc := range []struct {
		name, skill string
		workspace   *string
		unbounded   bool
		want        []string
	}{
		{name: "trim only", skill: " \torg:Review\n", workspace: &repo, want: []string{"exact"}},
		{name: "case sensitive", skill: "org:review", want: []string{"case"}},
		{name: "namespace sensitive", skill: "other:Review", want: []string{"namespace"}},
		{name: "unqualified distinct", skill: "Review", want: []string{"unqualified"}},
		{name: "reconciled timestamps", skill: "org:Matched", want: []string{"matched-fallback"}},
		{name: "wrong case", skill: "ORG:Review"},
		{name: "blank", skill: ""},
		{name: "whitespace", skill: " \t\n"},
		{name: "unknown workspace", skill: "org:Review", workspace: &unknown, want: []string{"unknown"}},
		{name: "missing workspace", skill: "org:Review", workspace: &missing},
		{name: "invalid timestamps excluded even unbounded", skill: "org:Review", workspace: &repo, unbounded: true, want: []string{"exact", "before", "upper"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := ConversationListOptions{Skill: &tc.skill, Workspace: tc.workspace, Exact: true}
			if !tc.unbounded {
				opts.Since, opts.Before = lower, upper
			}
			listed, _, err := s.ListConversations(context.Background(), opts)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, summaryIDs(listed), "list")
			rows, matched, _, err := s.ConversationMetrics(context.Background(), opts)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, summaryIDs(rows), "metrics")
			assert.Equal(t, len(tc.want), matched)
			analytics, err := s.SkillsToolsMetrics(context.Background(), ToolAnalyticsOptions{Since: opts.Since, Before: opts.Before, Workspace: opts.Workspace})
			require.NoError(t, err)
			sessions := 0
			for _, row := range analytics.Skills.Rows {
				if row.Name == skillNameKey(tc.skill) {
					sessions = row.Sessions
				}
			}
			assert.Equal(t, sessions, matched, "drilldown and analytics select the same session set")
		})
	}
}

func TestConversationSkillFiltersBeforeLimits(t *testing.T) {
	forEachStorage(t, testSkillFiltersBeforeLimits)
}

func testSkillFiltersBeforeLimits(t *testing.T, s *Storage) {
	lower := mustParse(t, "2026-08-21T10:00:00Z")
	repo, skill := "/repo", "org:Review"
	const matches = 205
	var spans []toolSpanRecord
	for i := range matches + 3 {
		id := "conv-" + strconv.Itoa(i)
		workspace, marker, at := repo, skill, lower.Add(time.Duration(i)*time.Second)
		switch i {
		case matches:
			workspace = "/other"
		case matches + 1:
			marker = "org:review"
		case matches + 2:
			at = lower.Add(time.Hour)
		}
		writeGen(t, s, id, "g1", agento11y.Generation{
			StartedAt: at, Tags: map[string]string{"cwd": workspace},
			Usage: agento11y.TokenUsage{InputTokens: 7},
		}, at.Format(time.RFC3339Nano))
		spans = append(spans, skillSpan(id, "span-"+id, "call", "Read", marker, at, time.Second, false))
	}
	_, err := s.appendToolSpans(spans)
	require.NoError(t, err)
	for _, limit := range []int{1, 200} {
		opts := ConversationListOptions{Limit: limit, Skill: &skill, Workspace: &repo, Since: lower, Before: lower.Add(time.Hour), Exact: true}
		listed, total, err := s.ListConversations(context.Background(), opts)
		require.NoError(t, err)
		assert.Equal(t, matches+3, total)
		require.Len(t, listed, limit)
		assert.Equal(t, "conv-204", listed[0].ID, "newer nonmatches do not consume the limit")
		rows, matched, aggregate, err := s.ConversationMetrics(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, rows, limit)
		assert.Equal(t, summaryIDs(listed), summaryIDs(rows))
		assert.Equal(t, matches, matched)
		assert.Equal(t, matches, aggregate.Calls)
		assert.Equal(t, int64(matches*7), aggregate.TokenBuckets.FreshInput)
		require.Len(t, aggregate.WorkspaceRows, 1)
		assert.Equal(t, matches, aggregate.WorkspaceRows[0].Sessions)
	}
}

func summaryIDs(rows []ConversationSummary) []string {
	var out []string
	for _, row := range rows {
		out = append(out, row.ID)
	}
	return out
}

func TestToolUsagePeriodClippingAttributesResultsToCalls(t *testing.T) {
	forEachStorage(t, testToolUsagePeriodClipping)
}

func testToolUsagePeriodClipping(t *testing.T, s *Storage) {
	callAt := mustParse(t, "2026-05-21T10:00:00Z")
	resultAt := mustParse(t, "2026-05-21T11:00:00Z")
	writeGen(t, s, "conv-tools", "call", agento11y.Generation{
		StartedAt: callAt,
		Tags:      map[string]string{"cwd": "/repo"},
		Output: []agento11y.Message{{Parts: []agento11y.Part{{
			ToolCall: &agento11y.ToolCall{ID: "id", Name: "Bash"},
		}}}},
	}, callAt.Format(time.RFC3339))
	writeGen(t, s, "conv-tools", "result", agento11y.Generation{
		StartedAt: resultAt,
		Input: []agento11y.Message{{Parts: []agento11y.Part{{
			ToolResult: &agento11y.ToolResult{ToolCallID: "id", Name: "Bash", IsError: true},
		}}}},
	}, resultAt.Format(time.RFC3339))

	workspace := "/repo"
	rows, err := s.ToolUsage(context.Background(), ConversationListOptions{Since: callAt, Before: resultAt, Workspace: &workspace})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, []ToolUsage{{Name: "Bash", Calls: 1, Failures: 1}}, rows[0].Tools)

	rows, err = s.ToolUsage(context.Background(), ConversationListOptions{Since: resultAt, Before: resultAt.Add(time.Hour), Workspace: &workspace})
	require.NoError(t, err)
	require.Len(t, rows, 1, "the result generation still matches the conversation period")
	assert.Empty(t, rows[0].Tools, "the matched result is attributed to the earlier call timestamp")

	writeGen(t, s, "conv-orphan", "result", agento11y.Generation{
		StartedAt: resultAt,
		Tags:      map[string]string{"cwd": "/orphan"},
		Input: []agento11y.Message{{Parts: []agento11y.Part{{
			ToolResult: &agento11y.ToolResult{ToolCallID: "missing", Name: "Read", IsError: true},
		}}}},
	}, resultAt.Format(time.RFC3339))
	orphanWorkspace := "/orphan"
	rows, err = s.ToolUsage(context.Background(), ConversationListOptions{
		Since: resultAt, Before: resultAt.Add(time.Hour), Workspace: &orphanWorkspace,
	})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, []ToolUsage{{Name: "Read", Calls: 1, Failures: 1}}, rows[0].Tools,
		"an orphan result uses its own generation timestamp")
}

func TestConversationQueriesUseLatestGenerationRecord(t *testing.T) {
	forEachStorage(t, testLatestGenerationRecord)
}

func testLatestGenerationRecord(t *testing.T, s *Storage) {
	writeGen(t, s, "conv-retry", "g1", agento11y.Generation{
		AgentName:   "cursor",
		Model:       agento11y.ModelRef{Provider: "openai", Name: "gpt-5.5"},
		StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:00:01Z"),
		Usage:       agento11y.TokenUsage{},
	}, "2026-05-21T10:00:01Z")
	writeGen(t, s, "conv-retry", "g1", agento11y.Generation{
		AgentName:   "cursor",
		Model:       agento11y.ModelRef{Provider: "openai", Name: "gpt-5.5"},
		StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:00:01Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 12, OutputTokens: 8, TotalTokens: 20},
	}, "2026-05-21T10:00:02Z")

	summaries, _, err := s.ListConversations(context.Background(), ConversationListOptions{})
	require.NoError(t, err)
	require.Len(t, summaries, 1)
	assert.Equal(t, 1, summaries[0].Calls)
	assert.Equal(t, int64(20), summaries[0].TotalTokens)

	detail, err := s.ConversationDetail("conv-retry")
	require.NoError(t, err)
	require.NotNil(t, detail)
	require.Len(t, detail.Generations, 1)
	assert.Equal(t, "g1", detail.Generations[0].GenerationID)
	assert.Equal(t, int64(20), detail.Generations[0].TotalTokens)
}

func TestListConversationsLastCaptureAt(t *testing.T) {
	type record struct {
		id         string
		started    string
		completed  string
		receivedAt string
		imported   bool
	}
	cases := []struct {
		name         string
		records      []record
		wantCapture  string // empty: omitted
		wantActivity string
	}{
		{
			name:         "captured call",
			records:      []record{{id: "g1", started: "2026-05-21T10:00:00Z", completed: "2026-05-21T10:00:05Z", receivedAt: "2026-05-21T10:00:06Z"}},
			wantCapture:  "2026-05-21T10:00:05Z",
			wantActivity: "2026-05-21T10:00:05Z",
		},
		{
			name:         "imports only",
			records:      []record{{id: "g1", started: "2026-05-21T10:00:00Z", completed: "2026-05-21T10:00:05Z", receivedAt: "2026-05-21T10:00:06Z", imported: true}},
			wantActivity: "2026-05-21T10:00:05Z",
		},
		{
			name: "history arrives after a captured call",
			records: []record{
				{id: "g1", started: "2026-05-21T10:00:00Z", completed: "2026-05-21T10:00:05Z", receivedAt: "2026-05-21T10:00:06Z"},
				{id: "g2", started: "2026-05-21T11:00:00Z", completed: "2026-05-21T11:00:05Z", receivedAt: "2026-05-21T11:00:06Z", imported: true},
			},
			wantCapture:  "2026-05-21T10:00:05Z",
			wantActivity: "2026-05-21T11:00:05Z",
		},
		{
			name: "out of order appends take the latest call",
			records: []record{
				{id: "g2", started: "2026-05-21T10:01:00Z", completed: "2026-05-21T10:01:05Z", receivedAt: "2026-05-21T10:01:06Z"},
				{id: "g1", started: "2026-05-21T10:00:00Z", completed: "2026-05-21T10:00:05Z", receivedAt: "2026-05-21T10:02:00Z"},
			},
			wantCapture:  "2026-05-21T10:01:05Z",
			wantActivity: "2026-05-21T10:01:05Z",
		},
		{
			name:         "started after completed",
			records:      []record{{id: "g1", started: "2026-05-21T10:00:09Z", completed: "2026-05-21T10:00:05Z", receivedAt: "2026-05-21T10:00:10Z"}},
			wantCapture:  "2026-05-21T10:00:09Z",
			wantActivity: "2026-05-21T10:00:09Z",
		},
		{
			name:         "only a start time",
			records:      []record{{id: "g1", started: "2026-05-21T10:00:00Z", receivedAt: "2026-05-21T10:00:10Z"}},
			wantCapture:  "2026-05-21T10:00:00Z",
			wantActivity: "2026-05-21T10:00:00Z",
		},
		{
			name:         "untimed call ignores the receipt time",
			records:      []record{{id: "g1", receivedAt: "2026-05-21T10:00:10Z"}},
			wantActivity: "2026-05-21T10:00:10Z",
		},
		{
			name: "untimed call after a timed one",
			records: []record{
				{id: "g1", started: "2026-05-21T10:00:00Z", completed: "2026-05-21T10:00:05Z", receivedAt: "2026-05-21T10:00:06Z"},
				{id: "g2", receivedAt: "2026-05-21T10:05:00Z"},
			},
			wantCapture:  "2026-05-21T10:00:05Z",
			wantActivity: "2026-05-21T10:05:00Z",
		},
		{
			name: "a later import record replaces the captured one",
			records: []record{
				{id: "g1", started: "2026-05-21T10:00:00Z", completed: "2026-05-21T10:00:05Z", receivedAt: "2026-05-21T10:00:06Z"},
				{id: "g1", started: "2026-05-21T10:00:00Z", completed: "2026-05-21T10:00:05Z", receivedAt: "2026-05-21T10:10:00Z", imported: true},
			},
			wantActivity: "2026-05-21T10:00:05Z",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forEachStorage(t, func(t *testing.T, s *Storage) {
				for _, r := range tc.records {
					gen := agento11y.Generation{AgentName: "pi", Model: agento11y.ModelRef{Provider: "anthropic", Name: "claude-opus-4-7"}}
					if r.started != "" {
						gen.StartedAt = mustParse(t, r.started)
					}
					if r.completed != "" {
						gen.CompletedAt = mustParse(t, r.completed)
					}
					if r.imported {
						gen.Metadata = map[string]any{history.MetaBackfill: true}
					}
					writeGen(t, s, "conv", r.id, gen, r.receivedAt)
				}

				got, _, err := s.ListConversations(context.Background(), ConversationListOptions{})
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, mustParse(t, tc.wantActivity), got[0].LastActivity.UTC())

				var wire map[string]any
				raw, err := json.Marshal(got[0])
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(raw, &wire))
				if tc.wantCapture == "" {
					assert.True(t, got[0].LastCaptureAt.IsZero(), "last_capture_at = %v", got[0].LastCaptureAt)
					assert.NotContains(t, wire, "last_capture_at")
					return
				}
				assert.Equal(t, mustParse(t, tc.wantCapture), got[0].LastCaptureAt.UTC())
				assert.Equal(t, tc.wantCapture, wire["last_capture_at"])
			})
		})
	}
}

// TestListConversations_LimitAndEmpty covers the limit knob and the
// empty-store case in one table. The five fixtures share one received_at
// and stagger completed_at a minute apart, so the returned order comes
// from the activity each append stamped and not from the arrival time.
func TestListConversations_LimitAndEmpty(t *testing.T) {
	cases := []struct {
		name    string
		seed    int // how many conversations to write (oldest first)
		limit   int
		wantLen int
		wantIDs []string // expected ids in returned order; nil to skip
	}{
		{name: "missing dir returns empty", seed: 0, limit: 0, wantLen: 0},
		{name: "limit caps result, newest first", seed: 5, limit: 2, wantLen: 2, wantIDs: []string{"conv-E", "conv-D"}},
		{name: "unbounded returns every conversation", seed: 5, limit: 0, wantLen: 5, wantIDs: []string{"conv-E", "conv-D", "conv-C", "conv-B", "conv-A"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forEachStorage(t, func(t *testing.T, s *Storage) {
				for i := 0; i < tc.seed; i++ {
					id := "conv-" + string(rune('A'+i))
					writeGen(t, s, id, "g"+string(rune('0'+i)), agento11y.Generation{
						AgentName:   "pi",
						Model:       agento11y.ModelRef{Name: "m"},
						StartedAt:   mustParse(t, "2026-05-21T10:00:00Z").Add(time.Duration(i) * time.Minute),
						CompletedAt: mustParse(t, "2026-05-21T10:00:01Z").Add(time.Duration(i) * time.Minute),
					}, "2026-05-21T10:00:01Z")
				}
				got, _, err := s.ListConversations(context.Background(), ConversationListOptions{Limit: tc.limit})
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				if len(got) != tc.wantLen {
					t.Fatalf("len = %d, want %d", len(got), tc.wantLen)
				}
				for i, id := range tc.wantIDs {
					if got[i].ID != id {
						t.Errorf("got[%d].id = %q, want %q", i, got[i].ID, id)
					}
				}
			})
		})
	}
}

// TestListConversations_BoundedPage proves the page is cut before any
// conversation file is decoded: entries are ordered by modification time,
// the limit ends the walk, and ?since= drops older files. Files past the
// page are made unreadable, so a request that would open one fails and a
// bounded request cannot pass by accident.
func TestListConversations_BoundedPage(t *testing.T) {
	activity := map[string]string{
		"conv-a": "2026-08-03T12:00:00Z",
		"conv-b": "2026-08-03T11:00:00Z",
		"conv-c": "2026-08-03T10:00:00Z",
	}
	oldestFirst := []string{"conv-c", "conv-b", "conv-a"}

	cases := []struct {
		name string
		opts ConversationListOptions
		// blockFrom makes the files older than position blockFrom (in the
		// returned newest-first order) unreadable. -1 blocks nothing.
		blockFrom int
		wantIDs   []string
		wantErr   bool
	}{
		{name: "newest modification time first", blockFrom: -1, wantIDs: []string{"conv-a", "conv-b", "conv-c"}},
		{name: "limit stops before the older files", opts: ConversationListOptions{Limit: 2}, blockFrom: 2, wantIDs: []string{"conv-a", "conv-b"}},
		{name: "since excludes older files before decoding", opts: ConversationListOptions{Since: mustParse(t, "2026-08-03T11:30:00Z")}, blockFrom: 1, wantIDs: []string{"conv-a"}},
		{name: "since bound is inclusive", opts: ConversationListOptions{Since: mustParse(t, "2026-08-03T11:00:00Z")}, blockFrom: 2, wantIDs: []string{"conv-a", "conv-b"}},
		{name: "unbounded request reads every file", blockFrom: 2, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.blockFrom >= 0 {
				requireUnreadableFilesSupported(t)
			}
			s := newStorage(t)
			// Write oldest-first, so an order that follows the seeded
			// activity can only come from the stamp each append writes.
			for _, id := range oldestFirst {
				writeGen(t, s, id, "g-"+id, agento11y.Generation{
					AgentName:   "pi",
					Model:       agento11y.ModelRef{Name: "m"},
					StartedAt:   mustParse(t, activity[id]),
					CompletedAt: mustParse(t, activity[id]),
					Usage:       agento11y.TokenUsage{InputTokens: 1, OutputTokens: 1},
				}, activity[id])
			}
			if tc.blockFrom >= 0 {
				for _, id := range []string{"conv-a", "conv-b", "conv-c"}[tc.blockFrom:] {
					blockConversationFile(t, s, id)
				}
			}

			got, _, err := s.ListConversations(context.Background(), tc.opts)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			ids := make([]string, 0, len(got))
			for _, c := range got {
				ids = append(ids, c.ID)
			}
			assert.Equal(t, tc.wantIDs, ids)
		})
	}
}

// TestListConversations_SkipsMessageTrees proves the summary decoder never
// materialises the stored input and output trees. The second case stores
// trees that are not message-shaped at all: the summary reads them, and so
// does the detail view, which falls back to the same projection and shows
// the turn without messages instead of dropping it.
func TestListConversations_SkipsMessageTrees(t *testing.T) {
	big := strings.Repeat("x", 1<<20)
	cases := []struct {
		name         string
		inputOutput  string
		wantMessages bool
	}{
		{
			name:         "one megabyte message trees",
			inputOutput:  `"input":[{"role":"user","parts":[{"text":"` + big + `"}]}],"output":[{"role":"assistant","parts":[{"text":"` + big + `"}]}]`,
			wantMessages: true,
		},
		{
			name:        "trees that are not message shaped",
			inputOutput: `"input":42,"output":"not-a-message"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forEachStorage(t, func(t *testing.T, s *Storage) {
				gen := `{"id":"g1","conversation_id":"conv-big","conversation_title":"big session",` +
					`"agent_name":"pi","model":{"provider":"anthropic","name":"claude-sonnet-4"},` +
					`"usage":{"input_tokens":10,"output_tokens":5},` +
					`"started_at":"2026-08-03T10:00:00Z","completed_at":"2026-08-03T10:00:02Z",` +
					`"tags":{"cwd":"/repo"},` + tc.inputOutput + `}`
				require.NoError(t, s.AppendGeneration(generationRecord{
					ReceivedAt:     "2026-08-03T10:00:02Z",
					GenerationID:   "g1",
					ConversationID: "conv-big",
					Generation:     json.RawMessage(gen),
				}))

				got, _, err := s.ListConversations(context.Background(), ConversationListOptions{})
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, "conv-big", got[0].ID)
				assert.Equal(t, "big session", got[0].Title)
				assert.Equal(t, 1, got[0].Calls)
				assert.Equal(t, int64(15), got[0].TotalTokens)
				assert.Equal(t, []string{"claude-sonnet-4"}, got[0].Models)
				assert.Equal(t, "/repo", got[0].Workspace)

				period, matched, _, err := s.ConversationMetrics(context.Background(), ConversationListOptions{
					Since:  mustParse(t, "2026-08-03T10:00:00Z"),
					Before: mustParse(t, "2026-08-03T11:00:00Z"),
				})
				require.NoError(t, err)
				assert.Equal(t, 1, matched)
				require.Len(t, period, 1)
				assert.Equal(t, 1, period[0].Calls, "malformed message trees retain the period projection")

				// The detail view accepts every line the list counted, so a row
				// in the list always opens.
				detail, err := s.ConversationDetail("conv-big")
				require.NoError(t, err)
				require.NotNil(t, detail)
				require.Len(t, detail.Generations, 1)
				assert.Equal(t, int64(15), detail.Generations[0].TotalTokens)
				if tc.wantMessages {
					assert.NotEmpty(t, detail.Generations[0].Messages)
				} else {
					assert.Empty(t, detail.Generations[0].Messages, "an unreadable tree contributes no messages")
				}
			})
		})
	}
}

func TestListAndDetailUseProviderAwareTotalFallback(t *testing.T) {
	forEachStorage(t, testProviderAwareTotalFallback)
}

func testProviderAwareTotalFallback(t *testing.T, s *Storage) {
	writeGen(t, s, "conv-cache", "g-cache", agento11y.Generation{
		Model:       agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4"},
		StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:00:02Z"),
		Usage: agento11y.TokenUsage{
			InputTokens:           21,
			OutputTokens:          10077,
			CacheReadInputTokens:  297770,
			CacheWriteInputTokens: 57497,
		},
	}, "2026-05-21T10:00:02Z")

	summaries, _, err := s.ListConversations(context.Background(), ConversationListOptions{})
	require.NoError(t, err)
	require.Len(t, summaries, 1)
	assert.Equal(t, int64(365365), summaries[0].TotalTokens)
	assert.Equal(t, TokenBuckets{
		FreshInput: 21,
		CacheRead:  297770,
		CacheWrite: 57497,
		Output:     10077,
	}, summaries[0].TokenBuckets)

	detail, err := s.ConversationDetail("conv-cache")
	require.NoError(t, err)
	require.NotNil(t, detail)
	require.Len(t, detail.Generations, 1)
	assert.Equal(t, int64(365365), detail.Generations[0].TotalTokens)
}

func TestTotalTokensForViewProviderAwareFallback(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		usage    agento11y.TokenUsage
		want     int64
	}{
		{
			name:     "explicit total wins",
			provider: "anthropic",
			usage:    agento11y.TokenUsage{InputTokens: 1, OutputTokens: 2, TotalTokens: 42, CacheReadInputTokens: 100},
			want:     42,
		},
		{
			name:     "anthropic cache is additive",
			provider: "anthropic",
			usage: agento11y.TokenUsage{
				InputTokens:           21,
				OutputTokens:          10077,
				CacheReadInputTokens:  297770,
				CacheWriteInputTokens: 57497,
			},
			want: 365365,
		},
		{
			name:     "openai cache read is inside input",
			provider: "openai",
			usage:    agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30, ReasoningTokens: 10},
			want:     150,
		},
		{
			name:     "gemini reasoning stays additive",
			provider: "gemini",
			usage:    agento11y.TokenUsage{InputTokens: 80, OutputTokens: 40, CacheReadInputTokens: 20, ReasoningTokens: 10},
			want:     130,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, totalTokensForView(tc.usage, tc.provider))
		})
	}
}

// TestConversationDetail covers the per-conversation view: chronological
// ordering, duration math, tool extraction with preview unwrapping, and
// the not-found path.
func TestConversationDetail(t *testing.T) {
	forEachStorage(t, testConversationDetail)
}

func testConversationDetail(t *testing.T, s *Storage) {
	// Two generations, written out-of-order so the chronological sort
	// in ConversationDetail actually does work.
	bashInput, _ := json.Marshal(map[string]any{"command": "ls -la /var/log"})
	readInput, _ := json.Marshal(map[string]any{"file_path": "/etc/hosts"})

	writeGen(t, s, "conv-X", "g-second", agento11y.Generation{
		AgentName:   "pi",
		Model:       agento11y.ModelRef{Name: "claude-opus-4-7"},
		StartedAt:   mustParse(t, "2026-05-21T10:01:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:01:06.5Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 20, OutputTokens: 10},
		Output: []agento11y.Message{{Role: agento11y.RoleAssistant, Parts: []agento11y.Part{
			{Kind: agento11y.PartKindToolCall, ToolCall: &agento11y.ToolCall{Name: "read", InputJSON: readInput}},
		}}},
	}, "2026-05-21T10:01:06.5Z")

	writeGen(t, s, "conv-X", "g-first", agento11y.Generation{
		AgentName:   "pi",
		Model:       agento11y.ModelRef{Name: "claude-opus-4-7"},
		StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:00:03.19Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 10, OutputTokens: 5},
		Output: []agento11y.Message{{Role: agento11y.RoleAssistant, Parts: []agento11y.Part{
			{Kind: agento11y.PartKindText, Text: "thinking..."},
			{Kind: agento11y.PartKindToolCall, ToolCall: &agento11y.ToolCall{Name: "bash", InputJSON: bashInput}},
			// Case-only spelling differences are one tool.
			{Kind: agento11y.PartKindToolCall, ToolCall: &agento11y.ToolCall{Name: "Bash", InputJSON: bashInput}},
		}}},
	}, "2026-05-21T10:00:03.19Z")

	got, err := s.ConversationDetail("conv-X")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if got == nil {
		t.Fatal("got nil, want detail")
	}
	if got.ID != "conv-X" {
		t.Errorf("id = %q", got.ID)
	}
	if len(got.Generations) != 2 {
		t.Fatalf("len = %d, want 2", len(got.Generations))
	}

	first := got.Generations[0]
	if first.GenerationID != "g-first" {
		t.Errorf("first.generation_id = %q, want g-first (chronological order)", first.GenerationID)
	}
	if first.DurationSeconds < 3.18 || first.DurationSeconds > 3.20 {
		t.Errorf("first.duration_seconds = %v, want ~3.19", first.DurationSeconds)
	}
	if first.TotalTokens != 15 {
		t.Errorf("first.total_tokens = %d, want 15 (input+output via Normalize)", first.TotalTokens)
	}
	if first.TokenBuckets != (TokenBuckets{FreshInput: 10, Output: 5}) {
		t.Errorf("first.token_buckets = %+v, want fresh=10 output=5", first.TokenBuckets)
	}
	// Dedup keeps the first spelling; preview unwraps `command`.
	if len(first.Tools) != 1 || first.Tools[0] != "bash" {
		t.Errorf("first.tools = %v, want [bash]", first.Tools)
	}
	if first.ToolPreview != "ls -la /var/log" {
		t.Errorf("first.tool_preview = %q, want command unwrap", first.ToolPreview)
	}

	second := got.Generations[1]
	if second.GenerationID != "g-second" {
		t.Errorf("second.generation_id = %q, want g-second", second.GenerationID)
	}
	if second.ToolPreview != "/etc/hosts" {
		t.Errorf("second.tool_preview = %q, want file_path unwrap", second.ToolPreview)
	}

	t.Run("not found returns nil", func(t *testing.T) {
		got, err := s.ConversationDetail("does-not-exist")
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if got != nil {
			t.Fatalf("got = %+v, want nil", got)
		}
	})

	t.Run("canceled read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		got, err := s.ConversationDetailContext(ctx, "conv-X")
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, got)
	})

	t.Run("empty id returns error", func(t *testing.T) {
		if _, err := s.ConversationDetail(""); err == nil {
			t.Fatal("want error for empty id")
		}
	})
}

// TestConversationDetail_ThreadMessages verifies the display-order thread used
// by the local viewer: each step shows its own input followed by its own
// output, nothing moved or dropped. A tool result is rendered on the step that
// received it as input — not folded back into the step that issued the call.
func TestConversationDetail_ThreadMessages(t *testing.T) {
	toolInput, _ := json.Marshal(map[string]any{"command": "ls"})
	toolOutput, _ := json.Marshal([]string{"README.md"})
	type wantMessage struct {
		role       agento11y.Role
		partKind   agento11y.PartKind
		toolCallID string
		text       string
	}
	for _, tc := range []struct {
		name string
		gen  agento11y.Generation
		want []wantMessage
	}{
		{
			name: "step shows its input then its output",
			gen: agento11y.Generation{
				StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
				CompletedAt: mustParse(t, "2026-05-21T10:00:01Z"),
				Input: []agento11y.Message{
					{Role: agento11y.RoleUser, Parts: []agento11y.Part{{Kind: agento11y.PartKindText, Text: "list files"}}},
				},
				Output: []agento11y.Message{
					{Role: agento11y.RoleAssistant, Parts: []agento11y.Part{{Kind: agento11y.PartKindText, Text: "checking"}}},
					{Role: agento11y.RoleAssistant, Parts: []agento11y.Part{{Kind: agento11y.PartKindToolCall, ToolCall: &agento11y.ToolCall{ID: "call-1", Name: "Bash", InputJSON: toolInput}}}},
				},
			},
			want: []wantMessage{
				{role: agento11y.RoleUser, partKind: agento11y.PartKindText, text: "list files"},
				{role: agento11y.RoleAssistant, partKind: agento11y.PartKindText, text: "checking"},
				{role: agento11y.RoleAssistant, partKind: agento11y.PartKindToolCall, toolCallID: "call-1"},
			},
		},
		{
			name: "tool result renders on the step that received it",
			gen: agento11y.Generation{
				StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
				CompletedAt: mustParse(t, "2026-05-21T10:00:01Z"),
				Input: []agento11y.Message{
					{Role: agento11y.RoleTool, Parts: []agento11y.Part{{Kind: agento11y.PartKindToolResult, ToolResult: &agento11y.ToolResult{ToolCallID: "call-1", Name: "Bash", ContentJSON: toolOutput}}}},
				},
				Output: []agento11y.Message{
					{Role: agento11y.RoleAssistant, Parts: []agento11y.Part{{Kind: agento11y.PartKindText, Text: "README.md"}}},
				},
			},
			want: []wantMessage{
				{role: agento11y.RoleTool, partKind: agento11y.PartKindToolResult, toolCallID: "call-1"},
				{role: agento11y.RoleAssistant, partKind: agento11y.PartKindText, text: "README.md"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachStorage(t, func(t *testing.T, s *Storage) {
				writeGen(t, s, "conv-tools", "g-tools", tc.gen, "2026-05-21T10:00:01Z")

				got, err := s.ConversationDetail("conv-tools")
				require.NoError(t, err)
				require.NotNil(t, got)
				require.Len(t, got.Generations, 1)
				messages := got.Generations[0].Messages
				require.Len(t, messages, len(tc.want))
				for i, want := range tc.want {
					msg := messages[i]
					require.Len(t, msg.Parts, 1, "message %d", i)
					part := msg.Parts[0]
					assert.Equal(t, want.role, msg.Role, "message %d role", i)
					assert.Equal(t, want.partKind, part.Kind, "message %d part kind", i)
					switch want.partKind {
					case agento11y.PartKindToolCall:
						require.NotNil(t, part.ToolCall, "message %d tool call", i)
						assert.Equal(t, want.toolCallID, part.ToolCall.ID, "message %d tool call id", i)
					case agento11y.PartKindToolResult:
						require.NotNil(t, part.ToolResult, "message %d tool result", i)
						assert.Equal(t, want.toolCallID, part.ToolResult.ToolCallID, "message %d tool result id", i)
					case agento11y.PartKindText:
						assert.Equal(t, want.text, part.Text, "message %d text", i)
					case agento11y.PartKindThinking:
						// No thinking parts are used in this table; case included for exhaustiveness.
					case agento11y.PartKindMedia:
						// No media parts are used in this table; case included for exhaustiveness.
					}
				}
			})
		})
	}
}

// TestConversationDetail_InputOutputPassThrough verifies the detail
// endpoint exposes the captured input/output messages. The viewer uses
// Messages for display order, but Input/Output must stay intact for callers
// that inspect the raw SDK generation split.
func TestConversationDetail_InputOutputPassThrough(t *testing.T) {
	toolInput, _ := json.Marshal(map[string]any{"command": "ls"})
	toolOutput, _ := json.Marshal([]string{"README.md"})
	cases := []struct {
		name  string
		gen   agento11y.Generation
		check func(t *testing.T, view GenerationView)
	}{
		{
			name: "full capture—both sides preserved verbatim",
			gen: agento11y.Generation{
				StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
				CompletedAt: mustParse(t, "2026-05-21T10:00:01Z"),
				Input: []agento11y.Message{{
					Role:  agento11y.RoleUser,
					Parts: []agento11y.Part{{Kind: agento11y.PartKindText, Text: "hey"}},
				}},
				Output: []agento11y.Message{{
					Role:  agento11y.RoleAssistant,
					Parts: []agento11y.Part{{Kind: agento11y.PartKindText, Text: "Hey! What are you working on?"}},
				}},
			},
			check: func(t *testing.T, v GenerationView) {
				require.Len(t, v.Input, 1)
				assert.Equal(t, agento11y.RoleUser, v.Input[0].Role)
				assert.Equal(t, "hey", v.Input[0].Parts[0].Text)
				require.Len(t, v.Output, 1)
				assert.Equal(t, agento11y.RoleAssistant, v.Output[0].Role)
				assert.Equal(t, "Hey! What are you working on?", v.Output[0].Parts[0].Text)
			},
		},
		{
			name: "metadata-only capture—empty messages don't synthesize content",
			gen: agento11y.Generation{
				StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
				CompletedAt: mustParse(t, "2026-05-21T10:00:01Z"),
				// Input/Output left nil — the metadata-only mode.
			},
			check: func(t *testing.T, v GenerationView) {
				assert.Empty(t, v.Input)
				assert.Empty(t, v.Output)
			},
		},
		{
			name: "tool call in output kept alongside text",
			gen: agento11y.Generation{
				StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
				CompletedAt: mustParse(t, "2026-05-21T10:00:01Z"),
				Output: []agento11y.Message{{
					Role: agento11y.RoleAssistant,
					Parts: []agento11y.Part{
						{Kind: agento11y.PartKindText, Text: "running ls"},
						{Kind: agento11y.PartKindToolCall, ToolCall: &agento11y.ToolCall{Name: "bash", InputJSON: toolInput}},
					},
				}},
			},
			check: func(t *testing.T, v GenerationView) {
				require.Len(t, v.Output, 1)
				parts := v.Output[0].Parts
				require.Len(t, parts, 2)
				assert.Equal(t, agento11y.PartKindText, parts[0].Kind)
				assert.Equal(t, "running ls", parts[0].Text)
				assert.Equal(t, agento11y.PartKindToolCall, parts[1].Kind)
				require.NotNil(t, parts[1].ToolCall)
				assert.Equal(t, "bash", parts[1].ToolCall.Name)
			},
		},
		{
			name: "tool result stays in input and tool call stays in output",
			gen: agento11y.Generation{
				StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
				CompletedAt: mustParse(t, "2026-05-21T10:00:01Z"),
				Input: []agento11y.Message{
					{Role: agento11y.RoleUser, Parts: []agento11y.Part{{Kind: agento11y.PartKindText, Text: "list files"}}},
					{Role: agento11y.RoleTool, Parts: []agento11y.Part{{Kind: agento11y.PartKindToolResult, ToolResult: &agento11y.ToolResult{ToolCallID: "call-1", Name: "bash", ContentJSON: toolOutput}}}},
				},
				Output: []agento11y.Message{{
					Role:  agento11y.RoleAssistant,
					Parts: []agento11y.Part{{Kind: agento11y.PartKindToolCall, ToolCall: &agento11y.ToolCall{ID: "call-1", Name: "bash", InputJSON: toolInput}}},
				}},
			},
			check: func(t *testing.T, v GenerationView) {
				require.Len(t, v.Input, 2)
				gotResult := v.Input[1].Parts[0].ToolResult
				require.NotNil(t, gotResult)
				assert.Equal(t, "call-1", gotResult.ToolCallID)
				require.Len(t, v.Output, 1)
				gotCall := v.Output[0].Parts[0].ToolCall
				require.NotNil(t, gotCall)
				assert.Equal(t, "call-1", gotCall.ID)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forEachStorage(t, func(t *testing.T, s *Storage) {
				writeGen(t, s, "conv-io", "g", tc.gen, "2026-05-21T10:00:01Z")
				got, err := s.ConversationDetail("conv-io")
				require.NoError(t, err)
				require.NotNil(t, got)
				require.Len(t, got.Generations, 1)
				tc.check(t, got.Generations[0])
			})
		})
	}
}

// TestDisjointTokenUsage covers the split into non-overlapping buckets.
// Usage marked TokenInputSemanticsInclusive carries both cache buckets
// inside input_tokens, so both are carved back out whatever the provider
// is named. Without the marker the provider-name heuristic decides:
// Anthropic keeps cache tokens separate from input; OpenAI, Gemini, and
// codex fold cache_read into input; OpenAI and codex also fold
// cache_write into input and nest reasoning in output while Gemini keeps
// thoughts additive; unknown providers default to "separate" on both axes.
func TestDisjointTokenUsage(t *testing.T) {
	cases := []struct {
		name                                                 string
		provider                                             string
		usage                                                agento11y.TokenUsage
		freshInput, cacheRead, cacheWrite, output, reasoning int64
	}{
		{
			name:       "anthropic keeps cache additive",
			provider:   "anthropic",
			usage:      agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30, CacheWriteInputTokens: 20},
			freshInput: 100, cacheRead: 30, cacheWrite: 20, output: 50, reasoning: 0,
		},
		{
			name:       "openai carves cache_read out of input and reasoning out of output",
			provider:   "openai",
			usage:      agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30, ReasoningTokens: 10},
			freshInput: 70, cacheRead: 30, cacheWrite: 0, output: 40, reasoning: 10,
		},
		{
			// OpenAI counts cache writes inside prompt/input tokens, so
			// unmarked usage carves them out as well: 100 - 64 - 16 = 20.
			name:       "openai carves cache_write out of input",
			provider:   "openai",
			usage:      agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 64, CacheWriteInputTokens: 16},
			freshInput: 20, cacheRead: 64, cacheWrite: 16, output: 50, reasoning: 0,
		},
		{
			name:       "azure carves cache_write out of input",
			provider:   "azure",
			usage:      agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30, CacheWriteInputTokens: 20},
			freshInput: 50, cacheRead: 30, cacheWrite: 20, output: 50, reasoning: 0,
		},
		{
			// Gemini reports no cache writes; a stray value stays standalone.
			name:       "gemini keeps cache_write additive",
			provider:   "gemini",
			usage:      agento11y.TokenUsage{InputTokens: 80, OutputTokens: 20, CacheReadInputTokens: 20, CacheWriteInputTokens: 10},
			freshInput: 60, cacheRead: 20, cacheWrite: 10, output: 20, reasoning: 0,
		},
		{
			name:       "gemini fully cached prompt leaves zero fresh input",
			provider:   "gemini",
			usage:      agento11y.TokenUsage{InputTokens: 80, OutputTokens: 20, CacheReadInputTokens: 80},
			freshInput: 0, cacheRead: 80, cacheWrite: 0, output: 20, reasoning: 0,
		},
		{
			// Gemini carves cache_read out of input but keeps thoughts
			// additive: output stays at the candidate count.
			name:       "gemini keeps reasoning additive to output",
			provider:   "gemini",
			usage:      agento11y.TokenUsage{InputTokens: 80, OutputTokens: 40, CacheReadInputTokens: 20, ReasoningTokens: 10},
			freshInput: 60, cacheRead: 20, cacheWrite: 0, output: 40, reasoning: 10,
		},
		{
			// Azure OpenAI shares OpenAI's subset semantics on both axes.
			name:       "azure carves cache_read and reasoning out",
			provider:   "azure",
			usage:      agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30, ReasoningTokens: 10},
			freshInput: 70, cacheRead: 30, cacheWrite: 0, output: 40, reasoning: 10,
		},
		{
			// The codex agent falls back to provider "codex" for model
			// names it can't attribute; its usage comes from the
			// Responses API, so OpenAI subset semantics apply.
			name:       "codex shares openai subset semantics",
			provider:   "codex",
			usage:      agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30, ReasoningTokens: 10},
			freshInput: 70, cacheRead: 30, cacheWrite: 0, output: 40, reasoning: 10,
		},
		{
			// pi calls its Codex backend "openai-codex", but pi normalizes
			// usage in its own client: cache_read is disjoint from input, so
			// subtracting it would hide fresh input the model was charged for.
			// The shape below is the ordinary one in pi data: cache_read far
			// above input, which subset semantics cannot produce.
			name:       "pi openai-codex keeps cache_read additive",
			provider:   "openai-codex",
			usage:      agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30_000, ReasoningTokens: 10},
			freshInput: 100, cacheRead: 30_000, cacheWrite: 0, output: 50, reasoning: 10,
		},
		{
			// The same holds when cache_read happens to sit below input, which
			// is where a subset rule would look plausible and still be wrong.
			name:       "pi openai-codex keeps cache_read additive below input",
			provider:   "openai-codex",
			usage:      agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30, ReasoningTokens: 10},
			freshInput: 100, cacheRead: 30, cacheWrite: 0, output: 50, reasoning: 10,
		},
		{
			// pi's Gemini CLI backend reports the same disjoint counts.
			name:       "pi google-antigravity keeps cache_read additive",
			provider:   "google-antigravity",
			usage:      agento11y.TokenUsage{InputTokens: 80, OutputTokens: 40, CacheReadInputTokens: 20_000, ReasoningTokens: 10},
			freshInput: 80, cacheRead: 20_000, cacheWrite: 0, output: 40, reasoning: 10,
		},
		{
			// pi routes some models through a "grafana" provider that speaks the
			// Anthropic messages API, where both buckets are additive.
			name:       "pi grafana keeps anthropic additive semantics",
			provider:   "grafana",
			usage:      agento11y.TokenUsage{InputTokens: 2, OutputTokens: 311, CacheReadInputTokens: 0, CacheWriteInputTokens: 46226},
			freshInput: 2, cacheRead: 0, cacheWrite: 46226, output: 311, reasoning: 0,
		},
		{
			// Unknown provider keeps reasoning additive (never hide output).
			name:       "unknown provider keeps reasoning additive",
			provider:   "openrouter",
			usage:      agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, ReasoningTokens: 10},
			freshInput: 100, cacheRead: 0, cacheWrite: 0, output: 50, reasoning: 10,
		},
		{
			name:       "unknown provider defaults to separate (no subtraction)",
			provider:   "mystery-llm",
			usage:      agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30},
			freshInput: 100, cacheRead: 30, cacheWrite: 0, output: 50, reasoning: 0,
		},
		{
			name:       "empty provider defaults to separate",
			provider:   "",
			usage:      agento11y.TokenUsage{InputTokens: 100, CacheReadInputTokens: 30},
			freshInput: 100, cacheRead: 30, cacheWrite: 0, output: 0, reasoning: 0,
		},
		{
			name:       "subset cache_read larger than input clamps fresh input to zero",
			provider:   "openai",
			usage:      agento11y.TokenUsage{InputTokens: 10, OutputTokens: 5, CacheReadInputTokens: 30},
			freshInput: 0, cacheRead: 30, cacheWrite: 0, output: 5, reasoning: 0,
		},
		{
			name:       "reasoning larger than output clamps output to zero",
			provider:   "openai",
			usage:      agento11y.TokenUsage{InputTokens: 20, OutputTokens: 5, ReasoningTokens: 10},
			freshInput: 20, cacheRead: 0, cacheWrite: 0, output: 0, reasoning: 10,
		},
		{
			name:       "negative values clamp to zero",
			provider:   "anthropic",
			usage:      agento11y.TokenUsage{InputTokens: -5, OutputTokens: -1, CacheReadInputTokens: -3},
			freshInput: 0, cacheRead: 0, cacheWrite: 0, output: 0, reasoning: 0,
		},
		{
			// The claude-code mapper's golden turn: input_tokens is the
			// OTel-inclusive count (160 fresh + 15 cache read), so the
			// buckets must sum to the reported total of 193, not 208.
			name:     "inclusive anthropic carves cache_read out of input",
			provider: "anthropic",
			usage: agento11y.TokenUsage{
				InputTokens:          175,
				OutputTokens:         18,
				TotalTokens:          193,
				CacheReadInputTokens: 15,
				InputSemantics:       agento11y.TokenInputSemanticsInclusive,
			},
			freshInput: 160, cacheRead: 15, cacheWrite: 0, output: 18, reasoning: 0,
		},
		{
			// cache_write is inside input under the inclusive contract too,
			// unlike the provider-raw Anthropic case above it.
			name:     "inclusive anthropic carves both cache buckets out of input",
			provider: "anthropic",
			usage: agento11y.TokenUsage{
				InputTokens:           170,
				OutputTokens:          50,
				TotalTokens:           220,
				CacheReadInputTokens:  30,
				CacheWriteInputTokens: 20,
				InputSemantics:        agento11y.TokenInputSemanticsInclusive,
			},
			freshInput: 120, cacheRead: 30, cacheWrite: 20, output: 50, reasoning: 0,
		},
		{
			// The marker, not the provider name, decides the input axis; the
			// reasoning carve-out stays provider-driven.
			name:     "inclusive marker also applies to openai and leaves reasoning provider-driven",
			provider: "openai",
			usage: agento11y.TokenUsage{
				InputTokens:           100,
				OutputTokens:          50,
				CacheReadInputTokens:  30,
				CacheWriteInputTokens: 10,
				ReasoningTokens:       10,
				InputSemantics:        agento11y.TokenInputSemanticsInclusive,
			},
			freshInput: 60, cacheRead: 30, cacheWrite: 10, output: 40, reasoning: 10,
		},
		{
			// A fully cached prompt leaves no fresh input, and an
			// over-reported cache never turns fresh input negative.
			name:     "inclusive fully cached prompt leaves zero fresh input",
			provider: "anthropic",
			usage: agento11y.TokenUsage{
				InputTokens:          15,
				OutputTokens:         18,
				CacheReadInputTokens: 20,
				InputSemantics:       agento11y.TokenInputSemanticsInclusive,
			},
			freshInput: 0, cacheRead: 20, cacheWrite: 0, output: 18, reasoning: 0,
		},
		{
			// Same numbers as the golden turn without the marker: legacy
			// records keep the additive provider heuristic exactly as before.
			name:     "unspecified anthropic keeps the additive heuristic",
			provider: "anthropic",
			usage: agento11y.TokenUsage{
				InputTokens:          175,
				OutputTokens:         18,
				TotalTokens:          193,
				CacheReadInputTokens: 15,
			},
			freshInput: 175, cacheRead: 15, cacheWrite: 0, output: 18, reasoning: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := disjointTokenUsage(tc.usage, tc.provider)
			assert.Equal(t, TokenBuckets{
				FreshInput: tc.freshInput,
				CacheRead:  tc.cacheRead,
				CacheWrite: tc.cacheWrite,
				Output:     tc.output,
				Reasoning:  tc.reasoning,
			}, b)
		})
	}
}

// TestInputSemanticsMarkerSurvivesTheStore pins the whole local path for
// the marker the claude-code mapper sets. An inclusive Anthropic turn
// must reach every reader (detail view, conversation list, token chart,
// search) with disjoint buckets that sum to the reported total, and a
// record without the marker must keep the old additive numbers. The
// golden turn below is the one in
// internal/entry/testdata/golden/claude-code-subagent: input 175
// (inclusive of a 15-token cache read), output 18, total 193.
func TestInputSemanticsMarkerSurvivesTheStore(t *testing.T) {
	cases := []struct {
		name        string
		usageJSON   string
		wantBuckets TokenBuckets
		wantTotal   int64
		// wantBucketSum is what the five buckets add up to. For
		// inclusive usage it equals the reported total; for a legacy
		// record the additive heuristic still overshoots it, which is
		// exactly the behaviour this test freezes.
		wantBucketSum int64
	}{
		{
			name:          "inclusive marker as the proto-json enum name",
			usageJSON:     `{"input_tokens":"175","output_tokens":"18","total_tokens":"193","cache_read_input_tokens":"15","input_semantics":"TOKEN_INPUT_SEMANTICS_INCLUSIVE"}`,
			wantBuckets:   TokenBuckets{FreshInput: 160, CacheRead: 15, Output: 18},
			wantTotal:     193,
			wantBucketSum: 193,
		},
		{
			name:          "inclusive marker as the enum number",
			usageJSON:     `{"input_tokens":175,"output_tokens":18,"total_tokens":193,"cache_read_input_tokens":15,"input_semantics":1}`,
			wantBuckets:   TokenBuckets{FreshInput: 160, CacheRead: 15, Output: 18},
			wantTotal:     193,
			wantBucketSum: 193,
		},
		{
			name:          "record without the marker keeps the additive heuristic",
			usageJSON:     `{"input_tokens":"175","output_tokens":"18","total_tokens":"193","cache_read_input_tokens":"15"}`,
			wantBuckets:   TokenBuckets{FreshInput: 175, CacheRead: 15, Output: 18},
			wantTotal:     193,
			wantBucketSum: 208,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forEachStorage(t, func(t *testing.T, s *Storage) {
				// Written as raw JSON, not through agento11y.Generation, so the
				// test also covers the encoding the HTTP receiver stores.
				raw := json.RawMessage(`{"id":"g-sem","conversation_id":"conv-sem","agent_name":"claude-code",` +
					`"model":{"provider":"anthropic","name":"claude-sonnet-4"},` +
					`"started_at":"2026-05-21T10:00:00Z","completed_at":"2026-05-21T10:00:02Z",` +
					`"output":[{"role":"MESSAGE_ROLE_ASSISTANT","parts":[{"kind":"text","text":"semantics"}]}],` +
					`"usage":` + tc.usageJSON + `}`)
				require.NoError(t, s.AppendGeneration(generationRecord{
					ReceivedAt:     "2026-05-21T10:00:02Z",
					GenerationID:   "g-sem",
					ConversationID: "conv-sem",
					Generation:     raw,
				}))

				detail, err := s.ConversationDetail("conv-sem")
				require.NoError(t, err)
				require.NotNil(t, detail)
				require.Len(t, detail.Generations, 1)
				assert.Equal(t, tc.wantBuckets, detail.Generations[0].TokenBuckets, "detail buckets")
				assert.Equal(t, tc.wantTotal, detail.Generations[0].TotalTokens, "detail total")

				summaries, _, err := s.ListConversations(context.Background(), ConversationListOptions{})
				require.NoError(t, err)
				require.Len(t, summaries, 1)
				assert.Equal(t, tc.wantBuckets, summaries[0].TokenBuckets, "list buckets")
				assert.Equal(t, tc.wantTotal, summaries[0].TotalTokens, "list total")

				points, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{Interval: time.Hour})
				require.NoError(t, err)
				require.Len(t, points, 1)
				assert.Equal(t, tc.wantBuckets, points[0].TokenBuckets, "chart buckets")

				hits, err := s.SearchConversations(context.Background(), "semantics", 10)
				require.NoError(t, err)
				require.Len(t, hits, 1)
				assert.Equal(t, tc.wantBuckets, hits[0].TokenBuckets, "search buckets")

				b := detail.Generations[0].TokenBuckets
				sum := b.FreshInput + b.CacheRead + b.CacheWrite + b.Output + b.Reasoning
				assert.Equal(t, tc.wantBucketSum, sum, "buckets must stay disjoint")
			})
		})
	}
}

// TestTokenUsagePoints seeds generations across conversations and checks
// the flattened, time-sorted points: provider-aware buckets, model and
// provider tagging, call counts, the received_at timestamp fallback, and that
// timestamps bucketing cannot place are dropped.
func TestTokenUsagePoints(t *testing.T) {
	forEachStorage(t, testTokenUsagePoints)
}

func testTokenUsagePoints(t *testing.T, s *Storage) {
	writeGen(t, s, "conv-A", "g1", agento11y.Generation{
		Model:       agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4"},
		StartedAt:   mustParse(t, "2026-05-21T10:00:10Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:00:12Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30, CacheWriteInputTokens: 20},
	}, "2026-05-21T10:00:12Z")

	// Earlier than g1 so it must sort first; OpenAI subset semantics.
	writeGen(t, s, "conv-B", "g2", agento11y.Generation{
		Model:       agento11y.ModelRef{Provider: "openai", Name: "gpt-5-omni"},
		StartedAt:   mustParse(t, "2026-05-21T09:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T09:00:01Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadInputTokens: 30, ReasoningTokens: 10},
	}, "2026-05-21T09:00:01Z")

	// No started/completed: timestamp must fall back to received_at.
	writeGen(t, s, "conv-C", "g3", agento11y.Generation{
		Model: agento11y.ModelRef{Provider: "anthropic", Name: "claude-opus-4-7"},
		Usage: agento11y.TokenUsage{InputTokens: 5, OutputTokens: 3},
	}, "2026-05-21T12:00:00Z")

	// Zero tokens: retained because the generation is still a model call.
	writeGen(t, s, "conv-D", "g4", agento11y.Generation{
		Model:     agento11y.ModelRef{Provider: "anthropic", Name: "claude-opus-4-7"},
		StartedAt: mustParse(t, "2026-05-21T08:00:00Z"),
	}, "2026-05-21T08:00:00Z")

	// Past the year UnixNano covers: bucketing would wrap this into 1715 and
	// add phantom tokens to a real bar, so the point is dropped.
	writeGen(t, s, "conv-E", "g5", agento11y.Generation{
		Model:       agento11y.ModelRef{Provider: "anthropic", Name: "claude-opus-4-7"},
		StartedAt:   mustParse(t, "2300-01-01T00:00:00Z"),
		CompletedAt: mustParse(t, "2300-01-01T00:00:01Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 7, OutputTokens: 3},
	}, "2300-01-01T00:00:01Z")

	// One-minute buckets keep every seeded generation in its own bucket.
	points, interval, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{Interval: time.Minute})
	require.NoError(t, err)
	assert.Equal(t, time.Minute, interval)
	require.Len(t, points, 4, "only the unplaceable generation should be dropped")

	// Sorted oldest-first: g4 (08:00) → g2 (09:00) → g1 (10:00) → g3 (12:00 received_at).
	assert.Equal(t, "claude-opus-4-7", points[0].Model)
	assert.Equal(t, "gpt-5-omni", points[1].Model)
	assert.Equal(t, "claude-sonnet-4", points[2].Model)
	assert.Equal(t, "claude-opus-4-7", points[3].Model)
	assert.Equal(t, 1, points[0].Calls)
	assert.Equal(t, TokenBuckets{}, points[0].TokenBuckets)

	// g2 OpenAI: cache_read carved out of input, reasoning out of output.
	assert.Equal(t, TokenUsagePoint{
		Timestamp:    mustParse(t, "2026-05-21T09:00:00Z"),
		Model:        "gpt-5-omni",
		Provider:     "openai",
		Calls:        1,
		TokenBuckets: TokenBuckets{FreshInput: 70, CacheRead: 30, Output: 40, Reasoning: 10},
	}, points[1])

	// g1 Anthropic: cache stays additive; the point carries its bucket start.
	assert.Equal(t, TokenUsagePoint{
		Timestamp:    mustParse(t, "2026-05-21T10:00:00Z"),
		Model:        "claude-sonnet-4",
		Provider:     "anthropic",
		Calls:        1,
		TokenBuckets: TokenBuckets{FreshInput: 100, CacheRead: 30, CacheWrite: 20, Output: 50},
	}, points[2])

	// g3 timestamp falls back to received_at.
	assert.Equal(t, mustParse(t, "2026-05-21T12:00:00Z"), points[3].Timestamp)
	assert.Equal(t, 1, points[3].Calls)
}

func TestTokenUsagePointsBeforeAndWorkspace(t *testing.T) {
	forEachStorage(t, testTokenUsagePointsBeforeAndWorkspace)
}

func testTokenUsagePointsBeforeAndWorkspace(t *testing.T, s *Storage) {
	for _, seed := range []struct {
		conv, when, workspace string
		tokens                int64
	}{
		{conv: "repo-inside", when: "2026-05-21T10:00:00Z", workspace: "/repo", tokens: 10},
		{conv: "repo-upper", when: "2026-05-21T11:00:00Z", workspace: "/repo", tokens: 100},
		{conv: "other", when: "2026-05-21T10:30:00Z", workspace: "/other", tokens: 1000},
		{conv: "unknown", when: "2026-05-21T10:15:00Z", tokens: 7},
	} {
		writeGen(t, s, seed.conv, "g", agento11y.Generation{
			StartedAt: mustParse(t, seed.when),
			Usage:     agento11y.TokenUsage{InputTokens: seed.tokens},
			Tags:      map[string]string{"cwd": seed.workspace},
		}, seed.when)
	}
	since := mustParse(t, "2026-05-21T10:00:00Z")
	before := mustParse(t, "2026-05-21T11:00:00Z")
	repo := "/repo"
	points, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{
		Since: since, Before: before, Workspace: &repo, Interval: time.Hour,
	})
	require.NoError(t, err)
	require.Len(t, points, 1)
	assert.Equal(t, int64(10), points[0].FreshInput, "before is exclusive and other workspaces are excluded")

	blank := ""
	points, _, err = s.TokenUsagePoints(context.Background(), TokenUsageOptions{
		Since: since, Before: before, Workspace: &blank, Interval: time.Hour,
	})
	require.NoError(t, err)
	require.Len(t, points, 1)
	assert.Equal(t, int64(7), points[0].FreshInput, "present blank selects unknown workspace")
}

func TestTokenUsagePointsNanosecondBounds(t *testing.T) {
	forEachStorage(t, func(t *testing.T, s *Storage) {
		at := mustParse(t, "2026-05-21T12:00:00.123456789+02:00")
		workspace := "/repo"
		writeGen(t, s, "c", "started", agento11y.Generation{
			StartedAt: at, CompletedAt: at.Add(time.Hour), Tags: map[string]string{"cwd": workspace},
		}, at.Format(time.RFC3339Nano))
		writeGen(t, s, "c", "completed", agento11y.Generation{
			CompletedAt: at.Add(time.Nanosecond), Tags: map[string]string{"cwd": "/other"},
		}, at.Format(time.RFC3339Nano))
		writeGen(t, s, "c", "received", agento11y.Generation{}, at.Add(2*time.Nanosecond).Format(time.RFC3339Nano))
		ancient, future := mustParse(t, "1500-01-01T00:00:00Z"), mustParse(t, "2400-01-01T00:00:00Z")
		for _, tc := range []struct {
			name          string
			since, before time.Time
			want          []time.Time
		}{
			{"inclusive start and exclusive end", at.Add(time.Nanosecond), at.Add(2 * time.Nanosecond), []time.Time{at.Add(time.Nanosecond).UTC()}},
			{"bounds beyond the index", ancient, future, []time.Time{at.UTC(), at.Add(time.Nanosecond).UTC(), at.Add(2 * time.Nanosecond).UTC()}},
			{"before the index", time.Time{}, ancient, nil},
			{"after the index", future, time.Time{}, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				points, _, err := s.TokenUsagePoints(t.Context(), TokenUsageOptions{Since: tc.since, Before: tc.before, Workspace: &workspace, Interval: time.Nanosecond})
				require.NoError(t, err)
				require.Len(t, points, len(tc.want))
				for i, want := range tc.want {
					assert.Equal(t, TokenUsagePoint{Timestamp: want, Calls: 1}, points[i])
				}
			})
		}
	})
}

func TestTokenUsagePointsAtUnixNanoLimits(t *testing.T) {
	s := newSQLiteStorage(t)
	first := time.Unix(0, math.MinInt64).UTC()
	last := time.Unix(0, math.MaxInt64).UTC()
	for i, at := range []time.Time{first.Add(-1), first, last, last.Add(1)} {
		writeGen(t, s, "c", strconv.Itoa(i), agento11y.Generation{StartedAt: at}, at.Format(time.RFC3339Nano))
	}
	points, _, err := s.TokenUsagePoints(t.Context(), TokenUsageOptions{Since: first, Before: last, Interval: time.Second})
	require.NoError(t, err)
	require.Equal(t, []TokenUsagePoint{{Timestamp: first.Truncate(time.Second), Calls: 1}}, points)
	points, _, err = s.TokenUsagePoints(t.Context(), TokenUsageOptions{Since: first.Add(-1), Before: last.Add(1), Interval: time.Nanosecond})
	require.NoError(t, err)
	assert.Equal(t, []TokenUsagePoint{{Timestamp: first, Calls: 1}, {Timestamp: last, Calls: 1}}, points)
}

// TestTokenUsagePointsAgentUsesPeriodClippedSummary pins the agent facet to
// the rule ConversationMetrics applies: a conversation that used the selected
// agent only outside the range contributes none of its in-range tokens to the
// chart, so the chart and the cost KPIs beside it count the same sessions.
func TestTokenUsagePointsAgentUsesPeriodClippedSummary(t *testing.T) {
	forEachStorage(t, func(t *testing.T, s *Storage) {
		// One conversation, two agents: codex before the window, claude-code inside it.
		writeGen(t, s, "conv", "g-codex", agento11y.Generation{
			AgentName: "codex",
			StartedAt: mustParse(t, "2026-05-21T09:00:00Z"),
			Usage:     agento11y.TokenUsage{InputTokens: 100},
		}, "2026-05-21T09:00:00Z")
		writeGen(t, s, "conv", "g-claude", agento11y.Generation{
			AgentName: "claude-code",
			StartedAt: mustParse(t, "2026-05-21T10:30:00Z"),
			Usage:     agento11y.TokenUsage{InputTokens: 10},
		}, "2026-05-21T10:30:00Z")
		since := mustParse(t, "2026-05-21T10:00:00Z")
		before := mustParse(t, "2026-05-21T11:00:00Z")

		points, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{Since: since, Before: before, Agent: "codex", Interval: time.Hour})
		require.NoError(t, err)
		assert.Empty(t, points, "codex ran only before the window, so the facet excludes the conversation")

		points, _, err = s.TokenUsagePoints(context.Background(), TokenUsageOptions{Since: since, Before: before, Agent: "claude-code", Interval: time.Hour})
		require.NoError(t, err)
		require.Len(t, points, 1)
		assert.Equal(t, int64(10), points[0].FreshInput)

		points, _, err = s.TokenUsagePoints(context.Background(), TokenUsageOptions{Agent: "codex", Interval: time.Hour})
		require.NoError(t, err)
		var total int64
		for _, p := range points {
			total += p.FreshInput
		}
		assert.Equal(t, int64(110), total, "without a period the lifetime summary decides, as the list does")
	})
}

// TestTokenUsagePoints_InvertedTimestampsStayInRange covers completed_at
// preceding started_at. Metrics prefer started_at; list activity uses the
// later of started_at and completed_at.
func TestTokenUsagePoints_InvertedTimestampsStayInRange(t *testing.T) {
	forEachStorage(t, func(t *testing.T, s *Storage) {
		started := mustParse(t, "2026-05-21T10:00:00Z")
		writeGen(t, s, "conv-inverted", "g1", agento11y.Generation{
			Model:       agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4"},
			StartedAt:   started,
			CompletedAt: started.Add(-30 * time.Minute),
			Usage:       agento11y.TokenUsage{InputTokens: 5, OutputTokens: 3},
		}, started.Format(time.RFC3339Nano))

		if s.sql == nil {
			info, err := os.Stat(filepath.Join(s.Dir(), ConversationsDir, "conv-inverted.jsonl"))
			require.NoError(t, err)
			assert.WithinDuration(t, started, info.ModTime(), time.Second, "the stamp follows started_at")
		}

		points, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{
			Since:    started.Add(-time.Minute),
			Interval: time.Hour,
		})
		require.NoError(t, err)
		require.Len(t, points, 1)
		assert.Equal(t, int64(5), points[0].FreshInput)

		summaries, _, err := s.ListConversations(context.Background(), ConversationListOptions{Since: started.Add(-time.Minute)})
		require.NoError(t, err)
		require.Len(t, summaries, 1, "the list keeps the conversation its own bound covers")
	})
}

// TestTokenUsagePoints_Buckets covers the aggregation the chart reads: one
// point per bucket and model, ordered by timestamp then model, plus the
// range bound and the derived interval.
func TestTokenUsagePoints_Buckets(t *testing.T) {
	type seed struct {
		conv  string
		gen   string
		model string
		when  string
		in    int64
		out   int64
	}
	hourSeeds := []seed{
		{conv: "conv-1", gen: "g1", model: "model-a", when: "2026-08-03T10:05:00Z", in: 10},
		{conv: "conv-1", gen: "g2", model: "model-a", when: "2026-08-03T10:55:00Z", in: 20},
		{conv: "conv-2", gen: "g3", model: "model-b", when: "2026-08-03T10:30:00Z", in: 7},
		{conv: "conv-1", gen: "g4", model: "model-a", when: "2026-08-03T11:05:00Z", in: 5},
	}

	cases := []struct {
		name         string
		seeds        []seed
		opts         TokenUsageOptions
		wantInterval time.Duration
		wantPoints   []TokenUsagePoint
	}{
		{
			name:         "hourly buckets group by model",
			seeds:        hourSeeds,
			opts:         TokenUsageOptions{Interval: time.Hour},
			wantInterval: time.Hour,
			wantPoints: []TokenUsagePoint{
				{Timestamp: mustParse(t, "2026-08-03T10:00:00Z"), Model: "model-a", Calls: 2, TokenBuckets: TokenBuckets{FreshInput: 30}},
				{Timestamp: mustParse(t, "2026-08-03T10:00:00Z"), Model: "model-b", Calls: 1, TokenBuckets: TokenBuckets{FreshInput: 7}},
				{Timestamp: mustParse(t, "2026-08-03T11:00:00Z"), Model: "model-a", Calls: 1, TokenBuckets: TokenBuckets{FreshInput: 5}},
			},
		},
		{
			name:         "since drops earlier buckets",
			seeds:        hourSeeds,
			opts:         TokenUsageOptions{Interval: time.Hour, Since: mustParse(t, "2026-08-03T11:00:00Z")},
			wantInterval: time.Hour,
			wantPoints: []TokenUsagePoint{
				{Timestamp: mustParse(t, "2026-08-03T11:00:00Z"), Model: "model-a", Calls: 1, TokenBuckets: TokenBuckets{FreshInput: 5}},
			},
		},
		{
			// A conversation an import wrote carries a modification time of
			// now and generations that are months old, so the range bound has
			// to cut inside the file. The interval follows the points that
			// survive it, not the whole file's span.
			name: "a file straddling the bound is read from the bound",
			seeds: []seed{
				{conv: "conv-1", gen: "g1", model: "model-a", when: "2026-05-05T00:00:00Z", in: 3},
				{conv: "conv-1", gen: "g2", model: "model-a", when: "2026-08-03T10:00:00Z", in: 5},
			},
			opts:         TokenUsageOptions{Since: mustParse(t, "2026-08-03T09:00:00Z")},
			wantInterval: 10 * time.Second,
			wantPoints: []TokenUsagePoint{
				{Timestamp: mustParse(t, "2026-08-03T10:00:00Z"), Model: "model-a", Calls: 1, TokenBuckets: TokenBuckets{FreshInput: 5}},
			},
		},
		{
			name: "derived interval keeps the bucket count bounded",
			seeds: []seed{
				{conv: "conv-1", gen: "g1", model: "model-a", when: "2026-07-04T00:00:00Z", in: 1},
				{conv: "conv-2", gen: "g2", model: "model-a", when: "2026-08-03T00:00:00Z", in: 2},
			},
			// 30 days at one-hour buckets is 720, above the 500 cap, so the
			// next ladder step is used.
			wantInterval: 2 * time.Hour,
			wantPoints: []TokenUsagePoint{
				{Timestamp: mustParse(t, "2026-07-04T00:00:00Z"), Model: "model-a", Calls: 1, TokenBuckets: TokenBuckets{FreshInput: 1}},
				{Timestamp: mustParse(t, "2026-08-03T00:00:00Z"), Model: "model-a", Calls: 1, TokenBuckets: TokenBuckets{FreshInput: 2}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forEachStorage(t, func(t *testing.T, s *Storage) {
				for _, sd := range tc.seeds {
					writeGen(t, s, sd.conv, sd.gen, agento11y.Generation{
						Model:     agento11y.ModelRef{Name: sd.model},
						StartedAt: mustParse(t, sd.when),
						Usage:     agento11y.TokenUsage{InputTokens: sd.in, OutputTokens: sd.out},
					}, sd.when)
				}
				points, interval, err := s.TokenUsagePoints(context.Background(), tc.opts)
				require.NoError(t, err)
				assert.Equal(t, tc.wantInterval, interval)
				assert.Equal(t, tc.wantPoints, points)
			})
		})
	}
}

func seedTokenUsage(t testing.TB, s *Storage, start time.Time, generations int) {
	t.Helper()
	const perConv = 1_000
	models := []string{"model-a", "model-b", "model-c"}
	for conv := 0; conv*perConv < generations; conv++ {
		convID := "conv-" + strconv.Itoa(conv)
		num := min(perConv, generations-conv*perConv)
		recs := make([]generationRecord, 0, num)
		for i := range num {
			n := conv*perConv + i
			genID := "g-" + strconv.Itoa(n)
			// Spread the generations across a six-hour window and three
			// models; each carries one input token.
			raw, err := json.Marshal(agento11y.Generation{
				ID:             genID,
				ConversationID: convID,
				Model:          agento11y.ModelRef{Name: models[n%len(models)]},
				StartedAt:      start.Add(time.Duration(n%(6*60)) * time.Minute),
				Usage:          agento11y.TokenUsage{InputTokens: 1},
			})
			require.NoError(t, err)
			recs = append(recs, generationRecord{
				ReceivedAt:     start.Format(time.RFC3339Nano),
				GenerationID:   genID,
				ConversationID: convID,
				Generation:     raw,
			})
		}
		written, err := s.AppendGenerations(convID, recs)
		require.NoError(t, err)
		require.Equal(t, num, written)
	}
}

func BenchmarkSQLiteTokenUsagePoints60882(b *testing.B) {
	s, err := NewStorage(b.TempDir())
	require.NoError(b, err)
	require.NoError(b, s.openSQL(nil))
	b.Cleanup(func() { _ = s.Close() })
	require.True(b, s.sqlOnly)
	const generations = 60_882
	start := time.Date(2026, 8, 3, 6, 0, 0, 0, time.UTC)
	seedTokenUsage(b, s, start, generations)
	for _, tc := range []struct {
		name string
		opts TokenUsageOptions
		want int64
	}{
		{"full", TokenUsageOptions{}, generations},
		{"empty", TokenUsageOptions{Since: start.Add(-time.Hour), Before: start}, 0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := b.Context()
			points, _, err := s.TokenUsagePoints(ctx, tc.opts)
			require.NoError(b, err)
			require.Equal(b, tc.want, sumFreshInput(points))
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := s.TokenUsagePoints(ctx, tc.opts); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Six hourly buckets across three models must stay at 18 points or fewer,
// regardless of the generation count.
func TestTokenUsagePoints_ScaleFollowsBucketsNotGenerations(t *testing.T) {
	s := newStorage(t)
	const generations = 60_000
	start := mustParse(t, "2026-08-03T06:00:00Z")
	seedTokenUsage(t, s, start, generations)
	points, interval, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{
		Since:    start,
		Interval: time.Hour,
	})
	require.NoError(t, err)
	assert.Equal(t, time.Hour, interval)
	assert.LessOrEqual(t, len(points), 6*3, "points follow buckets times models")

	var total int64
	var calls int
	for _, p := range points {
		total += p.FreshInput
		calls += p.Calls
	}
	assert.Equal(t, int64(generations), total, "bucketing must preserve every token")
	assert.Equal(t, generations, calls, "bucketing must preserve every call")

	body, err := json.Marshal(map[string]any{"points": points, "interval_seconds": 3600})
	require.NoError(t, err)
	assert.Less(t, len(body), 100*1024, "token chart payload must stay under 100 KB")
}

// TestTokenUsagePoints_EmptyStore checks that TokenUsagePoints returns
// no points and no error before any conversations exist.
func TestTokenUsagePoints_EmptyStore(t *testing.T) {
	forEachStorage(t, func(t *testing.T, s *Storage) {
		points, interval, err := s.TokenUsagePoints(t.Context(), TokenUsageOptions{})
		require.NoError(t, err)
		assert.Empty(t, points)
		assert.Equal(t, 10*time.Second, interval, "an empty range derives the finest bucket")
	})
}

// TestConversationBranchFilter pins the branch match that opens an Analytics
// branch row: exact workspace and case-sensitive branch, applied before the row
// limit, with agent and half-open time bounds, across all three queries.
func TestConversationBranchFilter(t *testing.T) {
	forEachStorage(t, testConversationBranchFilter)
}

func testConversationBranchFilter(t *testing.T, s *Storage) {
	since := mustParse(t, "2026-05-21T10:00:00Z")
	before := mustParse(t, "2026-05-21T11:00:00Z")
	write := func(conv, agent, workspace, branch string, at time.Time, tokens int64) {
		tags := map[string]string{"cwd": workspace}
		if branch != "" {
			tags["git.branch"] = branch
		}
		writeGen(t, s, conv, "g-"+at.Format("150405"), agento11y.Generation{
			AgentName: agent, StartedAt: at, Tags: tags,
			Usage: agento11y.TokenUsage{InputTokens: tokens},
		}, at.Format(time.RFC3339Nano))
	}
	write("match", "claude-code", "/repo", "fix/queue", since.Add(-24*time.Hour), 1000)
	write("match", "claude-code", "/repo", "fix/queue", since.Add(5*time.Minute), 10)
	if s.sql == nil {
		setConversationModTime(t, s, "match", since.Add(6*time.Minute))
	}
	write("match-pi", "pi", "/repo", "fix/queue", since.Add(10*time.Minute), 20)
	write("late", "claude-code", "/repo", "fix/queue", before, 30)
	write("cased", "claude-code", "/repo", "Fix/Queue", since.Add(15*time.Minute), 40)
	write("other", "claude-code", "/other", "fix/queue", since.Add(20*time.Minute), 50)
	write("unknown", "claude-code", "/repo", "", since.Add(25*time.Minute), 7)
	const newer = 205
	for i := range newer {
		write("main-"+strconv.Itoa(i), "claude-code", "/repo", "main", since.Add(30*time.Minute+time.Duration(i)*time.Second), 1)
	}

	repo, branch, unknown := "/repo", "fix/queue", ""
	opts := ConversationListOptions{
		Limit: 200, Since: since, Before: before, Workspace: &repo, Branch: &branch,
		Agent: "claude-code", Exact: true,
	}
	listed, _, err := s.ListConversations(context.Background(), opts)
	require.NoError(t, err)
	assert.Equal(t, []string{"match"}, summaryIDs(listed), "an older match follows a full page of other branches")
	rows, matched, aggregate, err := s.ConversationMetrics(context.Background(), opts)
	require.NoError(t, err)
	assert.Equal(t, []string{"match"}, summaryIDs(rows))
	assert.Equal(t, 1, matched)
	assert.Equal(t, int64(10), aggregate.TokenBuckets.FreshInput, "only in-period usage counts")
	require.Len(t, aggregate.BranchRows, 1)
	assert.Equal(t, BranchAggregate{
		Name: "fix/queue", Workspace: "/repo", Sessions: 1,
		TokenBuckets: aggregate.BranchRows[0].TokenBuckets, TokenBucketsByModel: aggregate.BranchRows[0].TokenBucketsByModel,
		LastActivity: aggregate.BranchRows[0].LastActivity,
	}, aggregate.BranchRows[0])
	points, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{
		Since: since, Before: before, Workspace: &repo, Branch: &branch, Agent: "claude-code",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(10), sumFreshInput(points))

	opts.Branch = &unknown
	listed, _, err = s.ListConversations(context.Background(), opts)
	require.NoError(t, err)
	assert.Equal(t, []string{"unknown"}, summaryIDs(listed), "a present blank branch selects sessions without one")
	_, matched, _, err = s.ConversationMetrics(context.Background(), opts)
	require.NoError(t, err)
	assert.Equal(t, 1, matched)
	points, _, err = s.TokenUsagePoints(context.Background(), TokenUsageOptions{
		Since: since, Before: before, Workspace: &repo, Branch: &unknown, Agent: "claude-code",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(7), sumFreshInput(points))

	opts.Branch, opts.Limit = nil, 0
	_, matched, _, err = s.ConversationMetrics(context.Background(), opts)
	require.NoError(t, err)
	assert.Equal(t, newer+3, matched, "omitting the branch keeps known and unknown branches")
	points, _, err = s.TokenUsagePoints(context.Background(), TokenUsageOptions{
		Since: since, Before: before, Workspace: &repo, Agent: "claude-code",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(10+40+7+newer), sumFreshInput(points))
}

func sumFreshInput(points []TokenUsagePoint) int64 {
	var total int64
	for _, point := range points {
		total += point.FreshInput
	}
	return total
}

// TestListConversations_WorkspaceFacets checks that the list summary
// derives the workspace and branch from the generation's cwd/git.branch
// tags (first non-empty across the conversation) and counts subagent
// steps by the "parent/child" agent_name suffix. These back the Sessions
// view's workspace sidebar and orchestration signal.
func TestListConversations_WorkspaceFacets(t *testing.T) {
	forEachStorage(t, testListWorkspaceFacets)
}

func testListWorkspaceFacets(t *testing.T, s *Storage) {
	writeGen(t, s, "conv-A", "g1", agento11y.Generation{
		AgentName:   "claude-code",
		Model:       agento11y.ModelRef{Name: "claude-opus-4-7"},
		StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:00:01Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 10, OutputTokens: 5},
		Tags:        map[string]string{"cwd": "/some/repo", "git.branch": "main"},
	}, "2026-05-21T10:00:01Z")
	// A spawned subagent step: agent_name carries a "parent/child" suffix.
	// cwd is left blank here to prove the first non-empty wins.
	writeGen(t, s, "conv-A", "g2", agento11y.Generation{
		AgentName:   "claude-code/general-purpose",
		Model:       agento11y.ModelRef{Name: "claude-opus-4-7"},
		StartedAt:   mustParse(t, "2026-05-21T10:00:02Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:00:03Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 4, OutputTokens: 2},
	}, "2026-05-21T10:00:03Z")

	writeGen(t, s, "conv-B", "g3", agento11y.Generation{
		AgentName:   "pi",
		Model:       agento11y.ModelRef{Name: "claude-sonnet-4"},
		StartedAt:   mustParse(t, "2026-05-21T11:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T11:00:01Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 3, OutputTokens: 1},
		Tags:        map[string]string{"cwd": "/other/repo"},
	}, "2026-05-21T11:00:01Z")

	got, _, err := s.ListConversations(context.Background(), ConversationListOptions{})
	require.NoError(t, err)
	require.Len(t, got, 2)

	byID := map[string]ConversationSummary{}
	for _, c := range got {
		byID[c.ID] = c
	}

	a := byID["conv-A"]
	assert.Equal(t, "/some/repo", a.Workspace)
	assert.Equal(t, "main", a.Branch)
	assert.Equal(t, 1, a.Subagents, "one generation carries a parent/child agent_name suffix")

	b := byID["conv-B"]
	assert.Equal(t, "/other/repo", b.Workspace)
	assert.Empty(t, b.Branch)
	assert.Equal(t, 0, b.Subagents)
}

// TestConversationDetail_SubagentTreeAndThinking checks that the detail
// view carries the ParentGenerationIDs edges (used to build the subagent
// tree) and the thinking flag through to each step.
func TestConversationDetail_SubagentTreeAndThinking(t *testing.T) {
	forEachStorage(t, testDetailSubagentTreeAndThinking)
}

func testDetailSubagentTreeAndThinking(t *testing.T, s *Storage) {
	thinking := true
	writeGen(t, s, "conv-T", "parent-1", agento11y.Generation{
		AgentName:       "claude-code",
		Model:           agento11y.ModelRef{Name: "claude-opus-4-7"},
		StartedAt:       mustParse(t, "2026-05-21T10:00:00Z"),
		CompletedAt:     mustParse(t, "2026-05-21T10:00:01Z"),
		Usage:           agento11y.TokenUsage{InputTokens: 10, OutputTokens: 5},
		ThinkingEnabled: &thinking,
	}, "2026-05-21T10:00:01Z")
	writeGen(t, s, "conv-T", "child-1", agento11y.Generation{
		AgentName:           "claude-code/general-purpose",
		Model:               agento11y.ModelRef{Name: "claude-opus-4-7"},
		StartedAt:           mustParse(t, "2026-05-21T10:00:02Z"),
		CompletedAt:         mustParse(t, "2026-05-21T10:00:03Z"),
		Usage:               agento11y.TokenUsage{InputTokens: 4, OutputTokens: 2},
		ParentGenerationIDs: []string{"parent-1"},
	}, "2026-05-21T10:00:03Z")

	got, err := s.ConversationDetail("conv-T")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Len(t, got.Generations, 2)

	byID := map[string]GenerationView{}
	for _, g := range got.Generations {
		byID[g.GenerationID] = g
	}

	parent := byID["parent-1"]
	assert.True(t, parent.ThinkingEnabled, "parent step reasoned")
	assert.Empty(t, parent.ParentGenerationIDs)

	child := byID["child-1"]
	assert.False(t, child.ThinkingEnabled)
	assert.Equal(t, []string{"parent-1"}, child.ParentGenerationIDs, "child links back to its spawning generation")
	assert.Equal(t, []string{"child-1"}, got.ChildGenerationIDs)
}

// TestConversationDetail_ChildGenerationIDs covers the children the viewer
// cannot see in a generation: a sidechain that only the subagent tag marks.
// Records are written out of order; the list follows display order.
func TestConversationDetail_ChildGenerationIDs(t *testing.T) {
	type rec struct {
		id, agent, started string
		tags               map[string]string
	}
	cases := []struct {
		name string
		gens []rec
		want []string
	}{
		{
			name: "tag-only and suffixed children in display order",
			gens: []rec{
				{id: "tagged", agent: "claude-code", started: "2026-05-21T10:00:04Z", tags: map[string]string{"subagent": "true"}},
				{id: "root", agent: "claude-code", started: "2026-05-21T10:00:00Z"},
				{id: "suffixed", agent: "claude-code/Explore", started: "2026-05-21T10:00:02Z"},
				{id: "not-a-child", agent: "claude-code", started: "2026-05-21T10:00:06Z", tags: map[string]string{"subagent": "false"}},
			},
			want: []string{"suffixed", "tagged"},
		},
		{
			name: "no children",
			gens: []rec{
				{id: "root", agent: "pi", started: "2026-05-21T10:00:00Z"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forEachStorage(t, func(t *testing.T, s *Storage) {
				for _, g := range tc.gens {
					writeGen(t, s, "conv-C", g.id, agento11y.Generation{
						AgentName: g.agent,
						StartedAt: mustParse(t, g.started),
						Tags:      g.tags,
					}, g.started)
				}
				got, err := s.ConversationDetail("conv-C")
				require.NoError(t, err)
				require.NotNil(t, got)
				assert.Equal(t, tc.want, got.ChildGenerationIDs)
				body, err := json.Marshal(got)
				require.NoError(t, err)
				assert.Equal(t, tc.want != nil, strings.Contains(string(body), `"child_generation_ids"`))
			})
		})
	}
}

// TestConversationDetail_Resume covers which recorded identity and directory
// the detail response offers for a resume command. Records are written in the
// listed order, which is not always chronological.
func TestConversationDetail_Resume(t *testing.T) {
	const (
		piID       = "01a1b6bf-e6c8-7627-a64e-26fbc210f69f"
		claudeID   = "9F3C2A10-4B7E-4D21-9C5A-0E8F6D1B2C3A"
		codexID    = "019a2b3c-4d5e-7f60-8a9b-0c1d2e3f4a5b"
		opencodeID = "ses_1f2e3d4c5b6aAbCdEfGhIjKl09"
	)
	type rec struct {
		agent    string
		tags     map[string]string
		metadata map[string]any
		started  string
	}
	unavailable := func(reason string) *ResumeInfo {
		return &ResumeInfo{Status: "unavailable", Reason: reason}
	}
	cwd := func(dir string) map[string]string { return map[string]string{"cwd": dir} }
	cases := []struct {
		name   string
		convID string
		recs   []rec
		want   *ResumeInfo
	}{
		{
			name:   "pi root with one directory",
			convID: piID,
			recs:   []rec{{agent: "pi", tags: cwd("/work/it's here")}},
			want:   &ResumeInfo{Status: "ready", Agent: "pi", SessionID: piID, CWD: "/work/it's here"},
		},
		{
			name:   "claude root keeps the id spelling and ignores child directories",
			convID: claudeID,
			recs: []rec{
				{agent: "claude-code/explore", tags: cwd("/work/child"), started: "2026-05-21T09:00:00Z"},
				{agent: "claude-code", tags: cwd("/work/repo"), started: "2026-05-21T10:00:00Z"},
				{agent: "claude-code", tags: map[string]string{"cwd": "/work/sidechain", "subagent": "true"}},
			},
			want: &ResumeInfo{Status: "ready", Agent: "claude-code", SessionID: claudeID, CWD: "/work/repo"},
		},
		{
			name:   "out-of-order records with one directory and approximate timestamps",
			convID: piID,
			recs: []rec{
				{agent: "pi", tags: cwd("/work/repo"), started: "2026-05-21T10:05:00Z"},
				{agent: "pi", started: "2026-05-21T10:05:00Z"},
				{agent: "pi", tags: cwd("/work/repo"), started: "2026-05-21T10:00:00Z"},
			},
			want: &ResumeInfo{Status: "ready", Agent: "pi", SessionID: piID, CWD: "/work/repo"},
		},
		{
			name:   "pi fork keeps its own session id",
			convID: piID,
			recs: []rec{{agent: "pi", tags: cwd("/work/repo"), metadata: map[string]any{
				"pi.fork.parent_session_id":    "11111111-2222-4333-8444-555555555555",
				"pi.fork.parent_generation_id": "g-parent",
			}}},
			want: &ResumeInfo{Status: "ready", Agent: "pi", SessionID: piID, CWD: "/work/repo"},
		},
		{
			name:   "codex cli session",
			convID: codexID,
			recs:   []rec{{agent: "codex", tags: cwd("/work/repo")}},
			want:   &ResumeInfo{Status: "ready", Agent: "codex", SessionID: codexID, CWD: "/work/repo"},
		},
		{
			name:   "mistral vibe session",
			convID: codexID,
			recs:   []rec{{agent: "mistral-vibe", tags: cwd("/work/repo")}},
			want:   &ResumeInfo{Status: "ready", Agent: "mistral-vibe", SessionID: codexID, CWD: "/work/repo"},
		},
		{
			name:   "kiro cli session",
			convID: codexID,
			recs:   []rec{{agent: "kiro", tags: cwd("/work/repo")}},
			want:   &ResumeInfo{Status: "ready", Agent: "kiro", SessionID: codexID, CWD: "/work/repo"},
		},
		{
			name:   "copilot cli session",
			convID: codexID,
			recs:   []rec{{agent: "copilot", tags: map[string]string{"cwd": "/work/repo", "hook.surface": "copilot-cli"}}},
			want:   &ResumeInfo{Status: "ready", Agent: "copilot", SessionID: codexID, CWD: "/work/repo"},
		},
		{
			name:   "antigravity cli session",
			convID: codexID,
			recs:   []rec{{agent: "agy", tags: map[string]string{"cwd": "/work/repo", "agy.surface": "cli"}}},
			want:   &ResumeInfo{Status: "ready", Agent: "agy", SessionID: codexID, CWD: "/work/repo"},
		},
		{
			name:   "codex desktop thread",
			convID: codexID,
			recs:   []rec{{agent: "codex", tags: map[string]string{"cwd": "/work/repo", "codex.originator": "Codex Desktop"}}},
			want:   &ResumeInfo{Status: "ready", Agent: "codex", SessionID: codexID, CWD: "/work/repo"},
		},
		{
			name:   "imported codex session keeps its rollout id",
			convID: codexID,
			recs: []rec{{agent: "codex", tags: map[string]string{
				"cwd": "/work/repo", "entrypoint": "codex", "codex.originator": "codex_cli_rs",
			}}},
			want: &ResumeInfo{Status: "ready", Agent: "codex", SessionID: codexID, CWD: "/work/repo"},
		},
		{
			name:   "codex subagent directory does not select the workspace",
			convID: codexID,
			recs: []rec{
				{agent: "codex", tags: cwd("/work/repo")},
				{agent: "codex/subagent", tags: map[string]string{"cwd": "/tmp/other", "subagent": "true"}},
			},
			want: &ResumeInfo{Status: "ready", Agent: "codex", SessionID: codexID, CWD: "/work/repo"},
		},
		{
			name:   "vibe child in another directory",
			convID: codexID,
			recs: []rec{
				{agent: "mistral-vibe", tags: cwd("/work/repo")},
				{agent: "mistral-vibe", tags: map[string]string{"cwd": "/tmp/other", "vibe.parent_session_id": codexID}},
				{agent: "mistral-vibe", tags: map[string]string{"cwd": "/tmp/third", "vibe.child_session_id": piID}},
			},
			want: &ResumeInfo{Status: "ready", Agent: "mistral-vibe", SessionID: codexID, CWD: "/work/repo"},
		},
		{
			name:   "only vibe child records",
			convID: codexID,
			recs: []rec{
				{agent: "mistral-vibe", tags: map[string]string{"cwd": "/work/repo", "vibe.parent_session_id": piID}},
				{agent: "mistral-vibe", tags: map[string]string{"cwd": "/work/repo", "vibe.parent_session_id": piID, "vibe.child_session_id": codexID}},
			},
			want: unavailable("missing_root"),
		},
		{
			name:   "copilot chat in vs code omits resume",
			convID: codexID,
			recs:   []rec{{agent: "copilot", tags: map[string]string{"cwd": "/work/repo", "hook.surface": "vscode"}}},
		},
		{
			name:   "copilot without a surface omits resume",
			convID: codexID,
			recs:   []rec{{agent: "copilot", tags: cwd("/work/repo")}},
		},
		{
			name:   "copilot with one unconfirmed record omits resume",
			convID: codexID,
			recs: []rec{
				{agent: "copilot", tags: map[string]string{"cwd": "/work/repo", "hook.surface": "copilot-cli"}},
				{agent: "copilot", tags: cwd("/work/repo")},
			},
		},
		{
			name:   "antigravity desktop omits resume",
			convID: codexID,
			recs:   []rec{{agent: "agy", tags: map[string]string{"cwd": "/work/repo", "agy.surface": "desktop"}}},
		},
		{
			name:   "mixed antigravity clients omit resume",
			convID: codexID,
			recs: []rec{
				{agent: "agy", tags: map[string]string{"cwd": "/work/repo", "agy.surface": "cli"}},
				{agent: "agy", tags: map[string]string{"cwd": "/work/repo", "agy.surface": "desktop"}},
			},
		},
		{
			name:   "antigravity desktop next to another host omits resume",
			convID: codexID,
			recs: []rec{
				{agent: "codex", tags: cwd("/work/repo")},
				{agent: "agy", tags: map[string]string{"cwd": "/work/repo", "agy.surface": "desktop"}},
			},
		},
		{
			name:   "opencode session",
			convID: opencodeID,
			recs:   []rec{{agent: "opencode:build", tags: cwd("/work/repo")}},
			want:   &ResumeInfo{Status: "ready", Agent: "opencode", SessionID: opencodeID, CWD: "/work/repo"},
		},
		{
			name:   "opencode mode switch",
			convID: opencodeID,
			recs: []rec{
				{agent: "opencode:plan", tags: cwd("/work/repo"), started: "2026-05-21T09:00:00Z"},
				{agent: "opencode:build", tags: cwd("/work/repo"), started: "2026-05-21T10:00:00Z"},
				{agent: "opencode", tags: cwd("/work/repo")},
			},
			want: &ResumeInfo{Status: "ready", Agent: "opencode", SessionID: opencodeID, CWD: "/work/repo"},
		},
		{
			name:   "imported opencode session with a subagent",
			convID: opencodeID,
			recs: []rec{
				{agent: "opencode:build", tags: map[string]string{"cwd": "/work/repo", "entrypoint": "opencode"}},
				{agent: "opencode:general", tags: map[string]string{"cwd": "/tmp/child", "subagent": "true"}},
			},
			want: &ResumeInfo{Status: "ready", Agent: "opencode", SessionID: opencodeID, CWD: "/work/repo"},
		},
		{
			name:   "opencode with only subagent records",
			convID: opencodeID,
			recs:   []rec{{agent: "opencode:general", tags: map[string]string{"cwd": "/work/repo", "subagent": "true"}}},
			want:   unavailable("missing_root"),
		},
		{
			name:   "short opencode id",
			convID: "ses_1f2e3d4c5b6aAbCdEf",
			recs:   []rec{{agent: "opencode:build", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "opencode id with an upper-case time part",
			convID: "ses_1F2E3D4C5B6AAbCdEfGhIjKl09",
			recs:   []rec{{agent: "opencode:build", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "opencode id with a symbol",
			convID: "ses_1f2e3d4c5b6aAbCdEfGhIj-l09",
			recs:   []rec{{agent: "opencode", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "opencode id with another prefix",
			convID: "msg_1f2e3d4c5b6aAbCdEfGhIjKl09",
			recs:   []rec{{agent: "opencode", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "opencode with a uuid",
			convID: codexID,
			recs:   []rec{{agent: "opencode", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "codex with an opencode id",
			convID: opencodeID,
			recs:   []rec{{agent: "codex", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "codex import collision id",
			convID: "histconv-0123456789abcdef",
			recs:   []rec{{agent: "codex", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "short codex uuid",
			convID: "019a2b3c-4d5e",
			recs:   []rec{{agent: "codex", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "copilot session name",
			convID: "fix-login-bug",
			recs:   []rec{{agent: "copilot", tags: map[string]string{"cwd": "/work/repo", "hook.surface": "copilot-cli"}}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "vibe session name",
			convID: "my-vibe-session",
			recs:   []rec{{agent: "mistral-vibe", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "kiro cloud id",
			convID: "sess_0123456789abcdef0123456789",
			recs:   []rec{{agent: "kiro", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "antigravity short id",
			convID: "019a2b3c",
			recs:   []rec{{agent: "agy", tags: map[string]string{"cwd": "/work/repo", "agy.surface": "cli"}}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "kiro without a directory",
			convID: codexID,
			recs:   []rec{{agent: "kiro"}},
			want:   unavailable("missing_workspace"),
		},
		{
			name:   "conflicting root directories regardless of timestamps",
			convID: piID,
			recs: []rec{
				{agent: "pi", tags: cwd("/work/b"), started: "2026-05-21T11:00:00Z"},
				{agent: "pi", tags: cwd("/work/a"), started: "2026-05-21T10:00:00Z"},
			},
			want: unavailable("conflicting_workspace"),
		},
		{
			name:   "claude root that cd'd into subfolders keeps the enclosing directory",
			convID: claudeID,
			recs: []rec{
				{agent: "claude-code", tags: cwd("/work/repo/web/src"), started: "2026-05-21T09:00:00Z"},
				{agent: "claude-code", tags: cwd("/work/repo"), started: "2026-05-21T11:00:00Z"},
				{agent: "claude-code", tags: cwd("/work/repo/go"), started: "2026-05-21T10:00:00Z"},
			},
			want: &ResumeInfo{Status: "ready", Agent: "claude-code", SessionID: claudeID, CWD: "/work/repo"},
		},
		{
			name:   "root directory nested under the filesystem root",
			convID: piID,
			recs: []rec{
				{agent: "pi", tags: cwd("/work")},
				{agent: "pi", tags: cwd("/")},
			},
			want: &ResumeInfo{Status: "ready", Agent: "pi", SessionID: piID, CWD: "/"},
		},
		{
			name:   "sibling with a shared name prefix is not nested",
			convID: piID,
			recs: []rec{
				{agent: "pi", tags: cwd("/work/repo")},
				{agent: "pi", tags: cwd("/work/repo-old")},
			},
			want: unavailable("conflicting_workspace"),
		},
		{
			name:   "nested directories plus an unrelated one",
			convID: piID,
			recs: []rec{
				{agent: "pi", tags: cwd("/work/repo")},
				{agent: "pi", tags: cwd("/work/repo/sub")},
				{agent: "pi", tags: cwd("/tmp")},
			},
			want: unavailable("conflicting_workspace"),
		},
		{
			name:   "missing root directory even when a child recorded one",
			convID: claudeID,
			recs: []rec{
				{agent: "claude-code"},
				{agent: "claude-code/general-purpose", tags: cwd("/work/child")},
			},
			want: unavailable("missing_workspace"),
		},
		{
			name:   "relative directory",
			convID: piID,
			recs:   []rec{{agent: "pi", tags: cwd("work/repo")}},
			want:   unavailable("invalid_workspace"),
		},
		{
			name:   "windows directory",
			convID: piID,
			recs:   []rec{{agent: "pi", tags: cwd(`C:\work\repo`)}},
			want:   unavailable("invalid_workspace"),
		},
		{
			name:   "directory with a newline",
			convID: piID,
			recs:   []rec{{agent: "pi", tags: cwd("/work/a\nrm -rf ~")}},
			want:   unavailable("invalid_workspace"),
		},
		{
			name:   "directory with a line separator",
			convID: piID,
			recs:   []rec{{agent: "pi", tags: cwd("/work/a\u2028b")}},
			want:   unavailable("invalid_workspace"),
		},
		{
			name:   "synthetic import id",
			convID: "histconv-0123456789abcdef",
			recs:   []rec{{agent: "claude-code", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "custom non-uuid id",
			convID: "my-session",
			recs:   []rec{{agent: "pi", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "unhyphenated uuid",
			convID: "01a1b6bfe6c87627a64e26fbc210f69f",
			recs:   []rec{{agent: "pi", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "shortened id",
			convID: "01a1b6bf",
			recs:   []rec{{agent: "pi", tags: cwd("/work/repo")}},
			want:   unavailable("unsupported_id"),
		},
		{
			name:   "mixed root agents",
			convID: piID,
			recs: []rec{
				{agent: "pi", tags: cwd("/work/repo")},
				{agent: "claude-code", tags: cwd("/work/repo")},
			},
			want: unavailable("ambiguous_agent"),
		},
		{
			name:   "supported root with another host's child",
			convID: piID,
			recs: []rec{
				{agent: "pi", tags: cwd("/work/repo")},
				{agent: "claude-code/explore"},
			},
			want: unavailable("ambiguous_agent"),
		},
		{
			name:   "unsupported root with a supported child",
			convID: piID,
			recs: []rec{
				{agent: "grok-build", tags: cwd("/work/repo")},
				{agent: "pi/explore"},
			},
			want: unavailable("ambiguous_agent"),
		},
		{
			name:   "child-only records",
			convID: claudeID,
			recs: []rec{
				{agent: "claude-code/explore", tags: cwd("/work/repo")},
				{agent: "claude-code", tags: map[string]string{"cwd": "/work/repo", "subagent": "true"}},
			},
			want: unavailable("missing_root"),
		},
		{
			name:   "grok build omits resume",
			convID: piID,
			recs:   []rec{{agent: "grok-build", tags: cwd("/work/repo")}},
		},
		{
			name:   "legacy cursor omits resume",
			convID: piID,
			recs:   []rec{{agent: "cursor", tags: cwd("/work/repo")}},
		},
		{
			name:   "agent names are matched exactly",
			convID: claudeID,
			recs:   []rec{{agent: "Claude-Code", tags: cwd("/work/repo")}},
		},
		{
			name:   "records without an agent name omit resume",
			convID: piID,
			recs:   []rec{{tags: cwd("/work/repo")}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forEachStorage(t, func(t *testing.T, s *Storage) {
				for i, r := range tc.recs {
					started := r.started
					if started == "" {
						started = "2026-05-21T10:00:00Z"
					}
					writeGen(t, s, tc.convID, "g-"+strconv.Itoa(i), agento11y.Generation{
						AgentName: r.agent,
						Tags:      r.tags,
						Metadata:  r.metadata,
						StartedAt: mustParse(t, started),
					}, started)
				}
				got, err := s.ConversationDetail(tc.convID)
				require.NoError(t, err)
				require.NotNil(t, got)
				assert.Equal(t, tc.want, got.Resume)
			})
		})
	}
}

// TestConversationDetail_MediaPartsPreserved checks that media message
// parts (upstream #386878f) survive the store round-trip and come back
// through the query layer with their kind and ordering intact.
func TestConversationDetail_MediaPartsPreserved(t *testing.T) {
	forEachStorage(t, testDetailMediaPartsPreserved)
}

func testDetailMediaPartsPreserved(t *testing.T, s *Storage) {
	writeGen(t, s, "conv-M", "g-media", agento11y.Generation{
		AgentName:   "pi",
		Model:       agento11y.ModelRef{Name: "claude-opus-4-7"},
		StartedAt:   mustParse(t, "2026-05-21T10:00:00Z"),
		CompletedAt: mustParse(t, "2026-05-21T10:00:01Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 10, OutputTokens: 5},
		Input: []agento11y.Message{{Role: agento11y.RoleUser, Parts: []agento11y.Part{
			{Kind: agento11y.PartKindText, Text: "look at this"},
			{Kind: agento11y.PartKindMedia, Media: &agento11y.Media{Kind: "image", URL: "https://example.com/a.png", MIMEType: "image/png", Name: "a.png"}},
		}}},
	}, "2026-05-21T10:00:01Z")

	got, err := s.ConversationDetail("conv-M")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Len(t, got.Generations, 1)

	parts := got.Generations[0].Input[0].Parts
	require.Len(t, parts, 2)
	assert.Equal(t, agento11y.PartKindText, parts[0].Kind)
	require.Equal(t, agento11y.PartKindMedia, parts[1].Kind)
	require.NotNil(t, parts[1].Media)
	assert.Equal(t, "https://example.com/a.png", parts[1].Media.URL)
	assert.Equal(t, "image/png", parts[1].Media.MIMEType)
}

// TestReadsReportSkippedLines covers a line no projection can decode: the
// truncated tail an interrupted append leaves behind. Every read drops it,
// keeps the records around it, and says so once per request.
func TestReadsReportSkippedLines(t *testing.T) {
	s := newStorage(t)
	var logs strings.Builder
	s.SetLogger(log.New(&logs, "", 0))

	writeGen(t, s, "conv-A", "g1", agento11y.Generation{
		Model:       agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4"},
		StartedAt:   mustParse(t, "2026-08-03T10:00:00Z"),
		CompletedAt: mustParse(t, "2026-08-03T10:00:01Z"),
		Usage:       agento11y.TokenUsage{InputTokens: 10, OutputTokens: 5},
	}, "2026-08-03T10:00:01Z")
	path := filepath.Join(s.Dir(), ConversationsDir, "conv-A.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(`{"received_at":"2026-08-03T10:00:02Z","generation` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	convs, total, err := s.ListConversations(context.Background(), ConversationListOptions{})
	require.NoError(t, err)
	require.Len(t, convs, 1)
	assert.Equal(t, 1, total)
	assert.Equal(t, 1, convs[0].Calls)

	detail, err := s.ConversationDetail("conv-A")
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Len(t, detail.Generations, 1)

	points, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{Interval: time.Minute})
	require.NoError(t, err)
	assert.Len(t, points, 1)

	// The list and the token chart answer the second round from the cached
	// summaries. The count describes the store, so a cache hit reports it
	// again instead of reporting zero. The detail read has no cache, so it
	// scans the file again and reports its own count twice.
	again, _, err := s.ListConversations(context.Background(), ConversationListOptions{})
	require.NoError(t, err)
	assert.Equal(t, convs, again)
	againDetail, err := s.ConversationDetail("conv-A")
	require.NoError(t, err)
	assert.Equal(t, detail, againDetail)
	againPoints, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{Interval: time.Minute})
	require.NoError(t, err)
	assert.Equal(t, points, againPoints)

	for _, want := range []string{
		"local: list conversations: skipped 1 unparseable lines",
		"local: conversation conv-A: skipped 1 unparseable lines",
		"local: token metrics: skipped 1 unparseable lines",
	} {
		assert.Equal(t, 2, strings.Count(logs.String(), want), "%q reported once per request", want)
	}
}

// TestReadsShareOneDecodePerFile pins the cache's reach across the two
// endpoints: they read the same per-file summary, so whichever runs first
// pays the decode and the other one does not.
func TestReadsShareOneDecodePerFile(t *testing.T) {
	list := func(t *testing.T, s *Storage) {
		t.Helper()
		convs, _, err := s.ListConversations(context.Background(), ConversationListOptions{})
		require.NoError(t, err)
		require.Len(t, convs, 1)
		assert.Equal(t, int64(10), convs[0].InputTokens)
	}
	tokens := func(t *testing.T, s *Storage) {
		t.Helper()
		points, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{Interval: time.Hour})
		require.NoError(t, err)
		require.Len(t, points, 1)
		assert.Equal(t, TokenBuckets{FreshInput: 10, Output: 3}, points[0].TokenBuckets)
	}
	cases := []struct {
		name         string
		first, other func(*testing.T, *Storage)
	}{
		{name: "the list warms the token chart", first: list, other: tokens},
		{name: "the token chart warms the list", first: tokens, other: list},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStorage(t)
			writeGen(t, s, "conv-A", "g1", agento11y.Generation{
				Model:     agento11y.ModelRef{Name: "m"},
				StartedAt: mustParse(t, "2026-08-03T10:00:00Z"),
				Usage:     agento11y.TokenUsage{InputTokens: 10, OutputTokens: 3},
			}, "2026-08-03T10:00:01Z")
			decoded := recordDecodes(&s.summaries)

			tc.first(t, s)
			tc.other(t, s)
			assert.Equal(t, []string{"conv-A"}, *decoded)
		})
	}
}

// TestTokenUsagePointsFollowAppends checks that usage appended between two
// requests lands in the totals.
func TestTokenUsagePointsFollowAppends(t *testing.T) {
	forEachStorage(t, testTokenUsagePointsFollowAppends)
}

func testTokenUsagePointsFollowAppends(t *testing.T, s *Storage) {
	for _, id := range []string{"conv-A", "conv-B"} {
		writeGen(t, s, id, "g-"+id, agento11y.Generation{
			Model:     agento11y.ModelRef{Name: "m"},
			StartedAt: mustParse(t, "2026-08-03T10:00:00Z"),
			Usage:     agento11y.TokenUsage{InputTokens: 4, OutputTokens: 1},
		}, "2026-08-03T10:00:01Z")
	}
	before, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{Interval: time.Hour})
	require.NoError(t, err)
	require.Len(t, before, 1)
	assert.Equal(t, TokenBuckets{FreshInput: 8, Output: 2}, before[0].TokenBuckets)

	writeGen(t, s, "conv-A", "g-extra", agento11y.Generation{
		Model:     agento11y.ModelRef{Name: "m"},
		StartedAt: mustParse(t, "2026-08-03T10:30:00Z"),
		Usage:     agento11y.TokenUsage{InputTokens: 13, OutputTokens: 2},
	}, "2026-08-03T10:30:01Z")

	after, _, err := s.TokenUsagePoints(context.Background(), TokenUsageOptions{Interval: time.Hour})
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, TokenBuckets{FreshInput: 21, Output: 4}, after[0].TokenBuckets)
}

// seedPagedConversations writes n one-generation conversations named
// conv-000, conv-001, ... Every tie consecutive conversations share one file
// modification time, and every matchEvery-th one runs agent "pi" in /repo
// while the rest run "claude-code" in /other.
func seedPagedConversations(t *testing.T, s *Storage, base time.Time, n, tie, matchEvery int) {
	t.Helper()
	for i := range n {
		id := "conv-" + strconv.Itoa(1000 + i)[1:]
		agent, cwd := "claude-code", "/other"
		if i%matchEvery == 0 {
			agent, cwd = "pi", "/repo"
		}
		at := base.Add(time.Duration(i) * time.Second)
		if s.sql != nil {
			at = base.Add(time.Duration(i/tie) * time.Second)
		}
		writeGen(t, s, id, "g-"+id, agento11y.Generation{
			AgentName:   agent,
			Model:       agento11y.ModelRef{Name: "m"},
			StartedAt:   at,
			CompletedAt: at,
			Tags:        map[string]string{"cwd": cwd},
		}, at.Format(time.RFC3339Nano))
		if s.sql == nil {
			setConversationModTime(t, s, id, base.Add(time.Duration(i/tie)*time.Minute))
		}
	}
}

func TestListConversationsPage(t *testing.T) {
	base := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	repo := "/repo"
	for _, tc := range []struct {
		name       string
		sessions   int
		tie        int
		matchEvery int
		opts       ConversationListOptions
		wantPages  []int
	}{
		{name: "empty store", opts: ConversationListOptions{Limit: 200}, wantPages: []int{0}},
		{name: "one full page", sessions: 200, opts: ConversationListOptions{Limit: 200}, wantPages: []int{200}},
		{name: "one row past a page", sessions: 201, opts: ConversationListOptions{Limit: 200}, wantPages: []int{200, 1}},
		{name: "three pages", sessions: 401, opts: ConversationListOptions{Limit: 200}, wantPages: []int{200, 200, 1}},
		{
			name: "tied modification times break on id", sessions: 7, tie: 3,
			opts: ConversationListOptions{Limit: 2}, wantPages: []int{2, 2, 2, 1},
		},
		{
			name: "sparse facet counts only matches", sessions: 30, tie: 2, matchEvery: 7,
			opts: ConversationListOptions{Limit: 2, Agent: "pi"}, wantPages: []int{2, 2, 1},
		},
		{
			name: "sparse exact workspace and period", sessions: 30, matchEvery: 7,
			opts: ConversationListOptions{
				Limit: 2, Exact: true, Workspace: &repo,
				Since: base.Add(7 * time.Second), Before: base.Add(time.Minute),
			},
			wantPages: []int{2, 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachStorage(t, func(t *testing.T, s *Storage) {
				seedPagedConversations(t, s, base, tc.sessions, max(tc.tie, 1), max(tc.matchEvery, 1))
				unpaged := tc.opts
				unpaged.Limit = 0
				want, _, err := s.ListConversations(context.Background(), unpaged)
				require.NoError(t, err)

				var got []string
				var sizes []int
				opts := tc.opts
				for range len(tc.wantPages) + 1 {
					page, next, total, err := s.ListConversationsPage(context.Background(), opts)
					require.NoError(t, err)
					assert.Equal(t, tc.sessions, total)
					sizes = append(sizes, len(page))
					got = append(got, summaryIDs(page)...)
					if next == nil {
						break
					}
					opts.After = next
				}
				assert.Equal(t, tc.wantPages, sizes)
				assert.Equal(t, summaryIDs(want), got, "pages return every match once, in list order")
			})
		})
	}
}
