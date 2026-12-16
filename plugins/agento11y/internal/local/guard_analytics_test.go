package local

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/guard"
)

func guardTS(t *testing.T, raw string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, raw)
	require.NoError(t, err)
	return ts
}

// guardFixture is seven records across two UTC days. r1 and r2 sit either
// side of midnight, so day and offset bucketing split them.
func guardFixture(t *testing.T) []guardRecord {
	t.Helper()
	call := func(id string) []guardToolCall { return []guardToolCall{{ID: id, Name: "Bash"}} }
	return []guardRecord{
		{V: 1, TS: guardTS(t, "2026-12-08T23:59:59Z"), Phase: "postflight", Agent: "claude-code", ConversationID: "c1", ToolCalls: call("toolu_1"),
			Outcome: guardOutcomeDeny, DecidedBy: guardDecidedLocal, RuleID: "pack.destructive", LatencyMs: 3},
		{V: 1, TS: guardTS(t, "2026-12-09T00:00:00Z"), Phase: "postflight", Agent: "claude-code/general-purpose", ConversationID: "c1", ToolCalls: call("toolu_2"),
			Outcome: guardOutcomeRedact, DecidedBy: guardDecidedLocal, RuleID: "pack.secrets",
			Redactions: []guardRedaction{{RuleID: "pack.secrets", PatternID: "github-pat", Count: 2}}, LatencyMs: 1},
		{V: 1, TS: guardTS(t, "2026-12-09T01:00:00Z"), Phase: "postflight", Agent: "codex", ConversationID: "c2", ToolCalls: call("call_1"),
			Outcome: guardOutcomeAllow, DecidedBy: guardDecidedLocal},
		{V: 1, TS: guardTS(t, "2026-12-09T02:00:00Z"), Phase: "postflight", Agent: "codex", ConversationID: "c2", ToolCalls: call("call_2"),
			Outcome: guardOutcomeFailOpen, DecidedBy: guardDecidedNone,
			Redactions: []guardRedaction{{RuleID: "redact.key", PatternID: "api_key", Count: 1}}, LatencyMs: 2000},
		{V: 1, TS: guardTS(t, "2026-12-09T03:00:00Z"), Phase: "postflight", Agent: "codex", ToolCalls: call("call_3"),
			Outcome: guardOutcomeFailClosed, DecidedBy: guardDecidedNone, RuleID: guard.EvaluationFailureRuleID},
		{V: 1, TS: guardTS(t, "2026-12-09T04:00:00Z"), Phase: "preflight", Agent: "pi", ConversationID: "c3",
			Outcome: guardOutcomeDeny, DecidedBy: guardDecidedCloud, RuleID: "cloud.r1", LatencyMs: 40},
		{V: 1, TS: guardTS(t, "2026-12-09T05:00:00Z"), Phase: "postflight", Agent: "claude-code", ConversationID: "c1", ToolCalls: call("toolu_3"),
			Outcome: guardOutcomeAllow, DecidedBy: guardDecidedLocal},
	}
}

// writeGuardFixture writes records straight into the day files, the way the
// daemon lays them out, plus lines a reader must skip.
func writeGuardFixture(t *testing.T, s *Server, records []guardRecord) {
	t.Helper()
	for _, rec := range records {
		require.NoError(t, s.storage.AppendGuardRecord(rec))
	}
	dir := filepath.Join(s.storage.Dir(), GuardsDir)
	f, err := os.OpenFile(filepath.Join(dir, "2026-12-09.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString("not json\n{\"v\":1}\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignored"), 0o600))
}

func newGuardFixtureServer(t *testing.T) *Server {
	t.Helper()
	s, _ := newTestServer(t)
	s.now = func() time.Time { return guardTS(t, "2026-12-10T00:00:00Z") }
	writeGuardFixture(t, s, guardFixture(t))
	writeGen(t, s.storage, "c1", "g1", agento11y.Generation{
		ConversationTitle: "Fix the build",
		AgentName:         "claude-code",
		Model:             agento11y.ModelRef{Name: "m"},
		StartedAt:         guardTS(t, "2026-12-08T23:50:00Z"),
		CompletedAt:       guardTS(t, "2026-12-08T23:51:00Z"),
	}, "2026-12-08T23:51:00Z")
	return s
}

func getGuardMetrics(t *testing.T, s *Server, query url.Values) guardMetrics {
	t.Helper()
	var m guardMetrics
	require.Equal(t, http.StatusOK, getJSON(t, s, "/api/v1/metrics/guards?"+query.Encode(), &m))
	return m
}

func getGuardEvents(t *testing.T, s *Server, query url.Values) guardEventsPage {
	t.Helper()
	var page guardEventsPage
	require.Equal(t, http.StatusOK, getJSON(t, s, "/api/v1/guards/events?"+query.Encode(), &page))
	return page
}

func counts(blocked, redacted, unchecked int) guardOutcomeCounts {
	return guardOutcomeCounts{Blocked: blocked, Redacted: redacted, Unchecked: unchecked}
}

func TestGuardMetrics_EmptyStore(t *testing.T) {
	s, _ := newTestServer(t)
	for path, want := range map[string]string{
		"/api/v1/metrics/guards": `{"totals":{"checks":0,"blocked":0,"redacted":0,"unchecked":0,"sessions_with_block":0},` +
			`"buckets":[],"agents":[],"rules":[],"decided_by":{"local":0,"cloud":0,"none":0},"interval_seconds":86400}`,
		"/api/v1/guards/events": `{"sessions":[],"matched_sessions":0,"matched_events":0}`,
	} {
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, newLocalRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, rr.Code, path)
		assert.Equal(t, want, strings.TrimSpace(rr.Body.String()), path)
	}
}

func TestGuardMetrics_Unfiltered(t *testing.T) {
	s := newGuardFixtureServer(t)
	m := getGuardMetrics(t, s, nil)

	assert.Equal(t, guardTotals{Checks: 7, guardOutcomeCounts: counts(3, 1, 1), SessionsWithBlock: 3}, m.Totals)
	assert.Equal(t, guardDecidedBy{Local: 4, Cloud: 1, None: 2}, m.DecidedBy)
	assert.Equal(t, int64(86400), m.IntervalSeconds)
	assert.Equal(t, []guardBucket{
		{T: guardTS(t, "2026-12-08T00:00:00Z"), guardOutcomeCounts: counts(1, 0, 0)},
		{T: guardTS(t, "2026-12-09T00:00:00Z"), guardOutcomeCounts: counts(2, 1, 1)},
	}, m.Buckets)
	assert.Equal(t, []guardAgentRow{
		{Agent: "claude-code", Checks: 3, guardOutcomeCounts: counts(1, 1, 0)},
		{Agent: "codex", Checks: 3, guardOutcomeCounts: counts(1, 0, 1)},
		{Agent: "pi", Checks: 1, guardOutcomeCounts: counts(1, 0, 0)},
	}, m.Agents)
	assert.Equal(t, []guardRuleRow{
		{RuleID: guard.EvaluationFailureRuleID, Title: "Guard evaluation failed", Outcome: guardOutcomeFailClosed, Hits: 1, Sessions: 1},
		{RuleID: "cloud.r1", Outcome: guardOutcomeDeny, Hits: 1, Sessions: 1},
		{RuleID: "pack.destructive", Title: "Destructive commands", Outcome: guardOutcomeDeny, Hits: 1, Sessions: 1},
		{RuleID: "pack.secrets", PatternID: "github-pat", Title: "Secret redaction", Outcome: guardOutcomeRedact, Hits: 1, Sessions: 1},
		{RuleID: "redact.key", PatternID: "api_key", Outcome: guardOutcomeRedact, Hits: 1, Sessions: 1},
	}, m.Rules)
}

func TestGuardMetrics_RangeIsHalfOpen(t *testing.T) {
	s := newGuardFixtureServer(t)
	midnight := "2026-12-09T00:00:00Z"

	before := getGuardMetrics(t, s, url.Values{"before": {midnight}})
	assert.Equal(t, guardTotals{Checks: 1, guardOutcomeCounts: counts(1, 0, 0), SessionsWithBlock: 1}, before.Totals)

	since := getGuardMetrics(t, s, url.Values{"since": {midnight}})
	assert.Equal(t, guardTotals{Checks: 6, guardOutcomeCounts: counts(2, 1, 1), SessionsWithBlock: 2}, since.Totals)
	assert.Equal(t, []guardBucket{{T: guardTS(t, midnight), guardOutcomeCounts: counts(2, 1, 1)}}, since.Buckets)
}

func TestGuardMetrics_OffsetBuckets(t *testing.T) {
	s := newGuardFixtureServer(t)

	// UTC+1: r1 is 00:59 on 9 December, so every record shares one local day.
	east := getGuardMetrics(t, s, url.Values{"offset": {"3600"}})
	assert.Equal(t, []guardBucket{{T: guardTS(t, "2026-12-08T23:00:00Z"), guardOutcomeCounts: counts(3, 1, 1)}}, east.Buckets)

	// UTC-1: r2 is 23:00 on 8 December and joins r1; r3 onwards fall on the 9th.
	west := getGuardMetrics(t, s, url.Values{"offset": {"-3600"}})
	assert.Equal(t, []guardBucket{
		{T: guardTS(t, "2026-12-08T01:00:00Z"), guardOutcomeCounts: counts(1, 1, 0)},
		{T: guardTS(t, "2026-12-09T01:00:00Z"), guardOutcomeCounts: counts(2, 0, 1)},
	}, west.Buckets)

	hourly := getGuardMetrics(t, s, url.Values{"interval": {"3600"}, "since": {"2026-12-09T00:00:00Z"}})
	assert.Equal(t, int64(3600), hourly.IntervalSeconds)
	assert.Len(t, hourly.Buckets, 4, "the allow-only hours are not returned")
}

// TestGuardMetrics_CrossFilter checks each panel applies every filter but
// its own.
func TestGuardMetrics_CrossFilter(t *testing.T) {
	s := newGuardFixtureServer(t)

	t.Run("agent", func(t *testing.T) {
		m := getGuardMetrics(t, s, url.Values{"agent": {"claude-code"}})
		// The subagent's redaction matches its host.
		assert.Equal(t, guardTotals{Checks: 3, guardOutcomeCounts: counts(1, 1, 0), SessionsWithBlock: 1}, m.Totals)
		assert.Equal(t, guardDecidedBy{Local: 3}, m.DecidedBy)
		assert.Len(t, m.Agents, 3, "By agent ignores the agent filter")
		require.Len(t, m.Rules, 2)
		assert.Equal(t, "pack.destructive", m.Rules[0].RuleID)
		assert.Equal(t, "pack.secrets", m.Rules[1].RuleID)
		assert.Equal(t, []guardBucket{
			{T: guardTS(t, "2026-12-08T00:00:00Z"), guardOutcomeCounts: counts(1, 0, 0)},
			{T: guardTS(t, "2026-12-09T00:00:00Z"), guardOutcomeCounts: counts(0, 1, 0)},
		}, m.Buckets)
	})

	t.Run("rule through a redaction", func(t *testing.T) {
		m := getGuardMetrics(t, s, url.Values{"rule": {"redact.key"}})
		assert.Equal(t, guardTotals{Checks: 7, guardOutcomeCounts: counts(0, 0, 1)}, m.Totals, "checks ignores the rule filter")
		assert.Len(t, m.Rules, 5, "Top rules ignores the rule filter")
		assert.Equal(t, []guardAgentRow{
			{Agent: "claude-code", Checks: 3},
			{Agent: "codex", Checks: 3, guardOutcomeCounts: counts(0, 0, 1)},
			{Agent: "pi", Checks: 1},
		}, m.Agents)
	})

	t.Run("rule by record", func(t *testing.T) {
		m := getGuardMetrics(t, s, url.Values{"rule": {"pack.destructive"}})
		assert.Equal(t, counts(1, 0, 0), m.Totals.guardOutcomeCounts)
	})

	t.Run("pattern", func(t *testing.T) {
		m := getGuardMetrics(t, s, url.Values{"rule": {"pack.secrets"}, "pattern": {"github-pat"}})
		assert.Equal(t, counts(0, 1, 0), m.Totals.guardOutcomeCounts)
		assert.Len(t, m.Rules, 5, "Top rules ignores the pattern filter")
	})

	t.Run("outcome", func(t *testing.T) {
		m := getGuardMetrics(t, s, url.Values{"outcome": {"deny,fail_closed"}})
		assert.Equal(t, guardTotals{Checks: 7, guardOutcomeCounts: counts(3, 0, 0), SessionsWithBlock: 3}, m.Totals)
		assert.Len(t, m.Rules, 3)
		for _, row := range m.Rules {
			assert.True(t, guardBlocked(row.Outcome), row.RuleID)
		}
		assert.Equal(t, []guardBucket{
			{T: guardTS(t, "2026-12-08T00:00:00Z"), guardOutcomeCounts: counts(1, 0, 0)},
			{T: guardTS(t, "2026-12-09T00:00:00Z"), guardOutcomeCounts: counts(2, 0, 0)},
		}, m.Buckets)
	})

	t.Run("window", func(t *testing.T) {
		m := getGuardMetrics(t, s, url.Values{"window_since": {"2026-12-09T00:00:00Z"}, "window_before": {"2026-12-10T00:00:00Z"}})
		assert.Equal(t, guardTotals{Checks: 6, guardOutcomeCounts: counts(2, 1, 1), SessionsWithBlock: 2}, m.Totals)
		assert.Len(t, m.Buckets, 2, "the chart ignores the window filter")
		assert.Equal(t, []guardAgentRow{
			{Agent: "codex", Checks: 3, guardOutcomeCounts: counts(1, 0, 1)},
			{Agent: "claude-code", Checks: 2, guardOutcomeCounts: counts(0, 1, 0)},
			{Agent: "pi", Checks: 1, guardOutcomeCounts: counts(1, 0, 0)},
		}, m.Agents)
		assert.Len(t, m.Rules, 4)
	})
}

func TestGuardEndpoints_BadParameters(t *testing.T) {
	s := newGuardFixtureServer(t)
	for _, path := range []string{
		"/api/v1/metrics/guards?since=yesterday",
		"/api/v1/metrics/guards?before=2026-12-09",
		"/api/v1/metrics/guards?outcome=blocked",
		"/api/v1/metrics/guards?outcome=deny,",
		"/api/v1/metrics/guards?interval=0",
		"/api/v1/metrics/guards?interval=day",
		"/api/v1/metrics/guards?offset=90000",
		"/api/v1/metrics/guards?offset=east",
		"/api/v1/metrics/guards?window_since=noon",
		"/api/v1/metrics/guards?window_before=noon",
		"/api/v1/metrics/guards?interval=60&since=2026-12-01T00:00:00Z",
		// With no since, the oldest record bounds the range.
		"/api/v1/metrics/guards?interval=60",
		"/api/v1/guards/events?since=yesterday",
		"/api/v1/guards/events?outcome=nope",
		"/api/v1/guards/events?limit=0",
		"/api/v1/guards/events?cursor=!!!",
		"/api/v1/guards/events?cursor=e30",
	} {
		t.Run(path, func(t *testing.T) {
			assert.Equal(t, http.StatusBadRequest, getJSON(t, s, path, nil))
		})
	}
}

func TestGuardEvents_GroupsBySession(t *testing.T) {
	s := newGuardFixtureServer(t)
	page := getGuardEvents(t, s, nil)

	assert.Equal(t, 4, page.MatchedSessions)
	assert.Equal(t, 5, page.MatchedEvents, "allow records are never listed")
	assert.Empty(t, page.NextCursor)
	var ids []string
	for _, g := range page.Sessions {
		ids = append(ids, g.ConversationID)
	}
	assert.Equal(t, []string{"c3", "", "c2", "c1"}, ids, "newest event first")

	c1 := page.Sessions[3]
	assert.Equal(t, "Fix the build", c1.Title)
	require.NotNil(t, c1.StartedAt)
	assert.Equal(t, guardTS(t, "2026-12-08T23:50:00Z"), *c1.StartedAt)
	assert.Equal(t, "claude-code", c1.Agent)
	assert.Equal(t, counts(1, 1, 0), c1.Counts)
	assert.Equal(t, 2, c1.TotalEvents)
	require.Len(t, c1.Events, 2)
	assert.Equal(t, guardEvent{
		TS: guardTS(t, "2026-12-08T23:59:59Z"), Phase: "postflight", Agent: "claude-code",
		ToolCalls: []guardToolCall{{ID: "toolu_1", Name: "Bash"}}, Outcome: guardOutcomeDeny, DecidedBy: guardDecidedLocal,
		RuleID: "pack.destructive", RuleTitle: "Destructive commands", Redactions: []guardRedaction{}, LatencyMs: 3,
	}, c1.Events[0], "events are oldest first")
	assert.Equal(t, "Secret redaction", c1.Events[1].RuleTitle)

	c2 := page.Sessions[2]
	assert.Empty(t, c2.Title, "a session that is not stored has no title")
	assert.Nil(t, c2.StartedAt)
	assert.Equal(t, 1, c2.TotalEvents)

	blank := page.Sessions[1]
	assert.Equal(t, "codex", blank.Agent)
	assert.Equal(t, "Guard evaluation failed", blank.Events[0].RuleTitle)

	c3 := page.Sessions[0]
	assert.Equal(t, "preflight", c3.Events[0].Phase)
	assert.Equal(t, []guardToolCall{}, c3.Events[0].ToolCalls)
}

func TestGuardEvents_Filters(t *testing.T) {
	s := newGuardFixtureServer(t)

	page := getGuardEvents(t, s, url.Values{"outcome": {"redact"}})
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, "c1", page.Sessions[0].ConversationID)
	assert.Len(t, page.Sessions[0].Events, 1)
	assert.Equal(t, 2, page.Sessions[0].TotalEvents, "the blocked event is hidden by the filter")

	page = getGuardEvents(t, s, url.Values{"agent": {"claude-code"}, "since": {"2026-12-09T00:00:00Z"}})
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, "claude-code/general-purpose", page.Sessions[0].Events[0].Agent)
	assert.Equal(t, 1, page.Sessions[0].TotalEvents, "the range bounds the total")

	page = getGuardEvents(t, s, url.Values{"rule": {"redact.key"}})
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, "c2", page.Sessions[0].ConversationID)

	page = getGuardEvents(t, s, url.Values{"pattern": {"github-pat"}})
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, "c1", page.Sessions[0].ConversationID)

	page = getGuardEvents(t, s, url.Values{"conversation_id": {"c1"}})
	require.Len(t, page.Sessions, 1)
	assert.Len(t, page.Sessions[0].Events, 2)

	page = getGuardEvents(t, s, url.Values{"conversation_id": {"missing"}})
	assert.Empty(t, page.Sessions)
}

func TestGuardEvents_CursorIsStableUnderAppends(t *testing.T) {
	s := newGuardFixtureServer(t)
	first := getGuardEvents(t, s, url.Values{"limit": {"2"}})
	require.Len(t, first.Sessions, 2)
	assert.Equal(t, 4, first.MatchedSessions)
	require.NotEmpty(t, first.NextCursor)

	// A newer session arrives between pages.
	require.NoError(t, s.storage.AppendGuardRecord(guardRecord{
		V: 1, TS: guardTS(t, "2026-12-09T06:00:00Z"), Phase: "postflight", Agent: "pi", ConversationID: "c4",
		Outcome: guardOutcomeDeny, DecidedBy: guardDecidedLocal, RuleID: "pack.git",
	}))

	second := getGuardEvents(t, s, url.Values{"limit": {"2"}, "cursor": {first.NextCursor}})
	var ids []string
	for _, g := range append(first.Sessions, second.Sessions...) {
		ids = append(ids, g.ConversationID)
	}
	assert.Equal(t, []string{"c3", "", "c2", "c1"}, ids)
	assert.Empty(t, second.NextCursor)

	assert.Equal(t, encodeGuardCursor(guardCursor{TS: guardTS(t, "2026-12-09T03:00:00Z"), AsOf: guardTS(t, "2026-12-10T00:00:00Z")}),
		first.NextCursor, "the cursor names the last group shown and the time of the first page")
}

func TestGuardEvents_CursorKeepsPlaceOfSessionWithNewRecord(t *testing.T) {
	s := newGuardFixtureServer(t)
	first := getGuardEvents(t, s, url.Values{"limit": {"2"}})
	require.Len(t, first.Sessions, 2)
	require.NotEmpty(t, first.NextCursor)

	// c1 belongs on page 2 and gets a newer record before "Load more".
	s.now = func() time.Time { return guardTS(t, "2026-12-10T02:00:00Z") }
	require.NoError(t, s.storage.AppendGuardRecord(guardRecord{
		V: 1, TS: guardTS(t, "2026-12-10T01:00:00Z"), Phase: "postflight", Agent: "claude-code", ConversationID: "c1",
		Outcome: guardOutcomeDeny, DecidedBy: guardDecidedLocal, RuleID: "pack.git",
	}))

	second := getGuardEvents(t, s, url.Values{"limit": {"2"}, "cursor": {first.NextCursor}})
	var ids []string
	for _, g := range second.Sessions {
		ids = append(ids, g.ConversationID)
	}
	assert.Equal(t, []string{"c2", "c1"}, ids)
	assert.Len(t, second.Sessions[1].Events, 2, "the record newer than the first page is ignored")
	assert.Equal(t, 2, second.Sessions[1].TotalEvents)

	fresh := getGuardEvents(t, s, url.Values{"limit": {"2"}})
	assert.Equal(t, "c1", fresh.Sessions[0].ConversationID, "a new first page sees the record")
}

func TestGuardEvents_LimitIsClamped(t *testing.T) {
	s, _ := newTestServer(t)
	base := guardTS(t, "2026-12-09T00:00:00Z")
	for i := range guardEventsMaxLimit + 1 {
		require.NoError(t, s.storage.AppendGuardRecord(guardRecord{
			V: 1, TS: base.Add(time.Duration(i) * time.Second), Phase: "postflight",
			ConversationID: fmt.Sprintf("s%04d", i),
			Outcome:        guardOutcomeDeny, DecidedBy: guardDecidedLocal, RuleID: "r",
		}))
	}
	page := getGuardEvents(t, s, url.Values{"limit": {"100000"}})
	assert.Len(t, page.Sessions, guardEventsMaxLimit)
	assert.Equal(t, guardEventsMaxLimit+1, page.MatchedSessions)
	assert.NotEmpty(t, page.NextCursor)

	page = getGuardEvents(t, s, nil)
	assert.Len(t, page.Sessions, guardEventsDefaultLimit)
}

func TestConversationSummary(t *testing.T) {
	s := newGuardFixtureServer(t)
	sum, ok := s.storage.conversationSummary("c1")
	require.True(t, ok)
	assert.Equal(t, "Fix the build", sum.Title)

	for _, id := range []string{"missing", "", "../c1", "con"} {
		_, ok := s.storage.conversationSummary(id)
		assert.False(t, ok, id)
	}
}
