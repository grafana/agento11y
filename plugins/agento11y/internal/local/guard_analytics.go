package local

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/guard"
)

const (
	// guardBucketLimit caps the buckets one /api/v1/metrics/guards request
	// can ask for.
	guardBucketLimit = 1000
	// guardEventsDefaultLimit and guardEventsMaxLimit bound the session
	// groups on one /api/v1/guards/events page.
	guardEventsDefaultLimit = 50
	guardEventsMaxLimit     = 500
	// guardMaxOffset is the widest UTC offset in use, UTC+14.
	guardMaxOffset = 14 * 60 * 60

	guardEvaluationFailureTitle = "Guard evaluation failed"
)

// guardFilter holds the filters both guard endpoints share. Every field is
// optional; a zero field does not filter.
type guardFilter struct {
	since, before time.Time
	agent         string
	rule          string
	pattern       string
	outcomes      map[string]bool
}

// parseGuardFilter reads since, before, agent, rule, pattern and outcome.
// A bad value is answered with a 400.
func parseGuardFilter(w http.ResponseWriter, r *http.Request) (guardFilter, bool) {
	// Guard records have no workspace, so that filter is ignored.
	since, before, _, ok := metricsPeriodParams(w, r)
	if !ok {
		return guardFilter{}, false
	}
	q := r.URL.Query()
	f := guardFilter{
		since:   since,
		before:  before,
		agent:   strings.TrimSpace(q.Get("agent")),
		rule:    strings.TrimSpace(q.Get("rule")),
		pattern: strings.TrimSpace(q.Get("pattern")),
	}
	if raw := strings.TrimSpace(q.Get("outcome")); raw != "" {
		f.outcomes = map[string]bool{}
		for part := range strings.SplitSeq(raw, ",") {
			outcome := strings.TrimSpace(part)
			switch outcome {
			case guardOutcomeAllow, guardOutcomeRedact, guardOutcomeDeny, guardOutcomeFailOpen, guardOutcomeFailClosed:
				f.outcomes[outcome] = true
			default:
				http.Error(w, "invalid outcome: want a comma-separated list of allow, redact, deny, fail_open, fail_closed", http.StatusBadRequest)
				return guardFilter{}, false
			}
		}
	}
	return f, true
}

func (f guardFilter) agentOK(rec guardRecord) bool {
	return f.agent == "" || agentHostListed([]string{rec.Agent}, f.agent)
}

// ruleOK matches the record's rule or the rule of any of its redactions: a
// record's rule_id names one rule, so any other rules that redacted appear
// only in its redactions.
func (f guardFilter) ruleOK(rec guardRecord) bool {
	if f.rule == "" || rec.RuleID == f.rule {
		return true
	}
	for _, red := range rec.Redactions {
		if red.RuleID == f.rule {
			return true
		}
	}
	return false
}

func (f guardFilter) patternOK(rec guardRecord) bool {
	if f.pattern == "" {
		return true
	}
	for _, red := range rec.Redactions {
		if red.PatternID == f.pattern {
			return true
		}
	}
	return false
}

func (f guardFilter) outcomeOK(rec guardRecord) bool {
	return f.outcomes == nil || f.outcomes[rec.Outcome]
}

func guardAgentHost(agent string) string {
	host, _, _ := strings.Cut(agent, "/")
	return host
}

func guardBlocked(outcome string) bool {
	return outcome == guardOutcomeDeny || outcome == guardOutcomeFailClosed
}

// guardRuleTitle names a rule for display: the pack title for a pack rule,
// a fixed title for the evaluation-failure rule, and blank otherwise, so the
// viewer shows the rule ID.
func guardRuleTitle(ruleID string, titles map[string]string) string {
	if ruleID == guard.EvaluationFailureRuleID {
		return guardEvaluationFailureTitle
	}
	if id, ok := packIDFromRule(ruleID); ok {
		return titles[id]
	}
	return ""
}

func guardPackTitles() map[string]string {
	packs := catalogPacks()
	titles := make(map[string]string, len(packs))
	for _, p := range packs {
		titles[p.ID] = p.Title
	}
	return titles
}

// guardOutcomeCounts counts activity: blocked is deny plus fail_closed, and
// unchecked is fail_open.
type guardOutcomeCounts struct {
	Blocked   int `json:"blocked"`
	Redacted  int `json:"redacted"`
	Unchecked int `json:"unchecked"`
}

func (c *guardOutcomeCounts) add(outcome string) {
	switch {
	case guardBlocked(outcome):
		c.Blocked++
	case outcome == guardOutcomeRedact:
		c.Redacted++
	case outcome == guardOutcomeFailOpen:
		c.Unchecked++
	}
}

type guardTotals struct {
	// Checks is the denominator, so it applies only the window and agent
	// filters.
	Checks int `json:"checks"`
	guardOutcomeCounts
	SessionsWithBlock int `json:"sessions_with_block"`
}

type guardBucket struct {
	T time.Time `json:"t"`
	guardOutcomeCounts
}

type guardAgentRow struct {
	Agent  string `json:"agent"`
	Checks int    `json:"checks"`
	guardOutcomeCounts
}

type guardRuleRow struct {
	RuleID    string `json:"rule_id"`
	PatternID string `json:"pattern_id,omitempty"`
	Title     string `json:"title"`
	Outcome   string `json:"outcome"`
	// Hits counts checks, not replaced values.
	Hits     int `json:"hits"`
	Sessions int `json:"sessions"`

	sessions map[string]bool
}

type guardDecidedBy struct {
	Local int `json:"local"`
	Cloud int `json:"cloud"`
	None  int `json:"none"`
}

// guardMetrics is the GET /api/v1/metrics/guards payload. Each panel applies
// every filter except its own, so a panel that picks a filter keeps showing
// the options it picks from.
type guardMetrics struct {
	Totals          guardTotals     `json:"totals"`
	Buckets         []guardBucket   `json:"buckets"`
	Agents          []guardAgentRow `json:"agents"`
	Rules           []guardRuleRow  `json:"rules"`
	DecidedBy       guardDecidedBy  `json:"decided_by"`
	IntervalSeconds int64           `json:"interval_seconds"`
}

// handleGuardMetrics serves GET /api/v1/metrics/guards. Besides the shared
// filters it takes interval (bucket seconds, default one day), offset
// (seconds east of UTC, so day bars start at the viewer's midnight) and the
// picked bar as window_since and window_before.
func (s *Server) handleGuardMetrics(w http.ResponseWriter, r *http.Request) {
	f, ok := parseGuardFilter(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	interval := 24 * time.Hour
	if raw := q.Get("interval"); raw != "" {
		seconds, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || seconds <= 0 || seconds > int64(365*24*60*60) {
			http.Error(w, "invalid interval: want 1 to 31536000 seconds", http.StatusBadRequest)
			return
		}
		interval = time.Duration(seconds) * time.Second
	}
	var offset time.Duration
	if raw := q.Get("offset"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < -guardMaxOffset || seconds > guardMaxOffset {
			http.Error(w, "invalid offset: want seconds east of UTC, at most 14 hours", http.StatusBadRequest)
			return
		}
		offset = time.Duration(seconds) * time.Second
	}
	windowSince, ok := guardTimeParam(w, r, "window_since")
	if !ok {
		return
	}
	windowBefore, ok := guardTimeParam(w, r, "window_before")
	if !ok {
		return
	}
	if !f.since.IsZero() && tooManyGuardBuckets(f.since, f.before, s.now(), interval) {
		http.Error(w, "invalid interval: the range would need more than "+strconv.Itoa(guardBucketLimit)+" buckets", http.StatusBadRequest)
		return
	}

	m := guardMetrics{IntervalSeconds: int64(interval / time.Second)}
	if s.storage == nil {
		s.writeJSON(w, http.StatusOK, m.finish())
		return
	}
	titles := guardPackTitles()
	buckets := map[time.Time]*guardBucket{}
	agents := map[string]*guardAgentRow{}
	rules := map[[3]string]*guardRuleRow{}
	blockSessions := map[string]bool{}
	var earliest time.Time
	err := s.storage.scanGuardRecords(f.since, f.before, func(rec guardRecord) {
		if earliest.IsZero() || rec.TS.Before(earliest) {
			earliest = rec.TS
		}
		inWindow := inPeriod(rec.TS, windowSince, windowBefore)
		agentOK, ruleOK := f.agentOK(rec), f.ruleOK(rec) && f.patternOK(rec)
		outcomeOK := f.outcomeOK(rec)

		if inWindow && agentOK {
			m.Totals.Checks++
			if ruleOK && outcomeOK {
				m.Totals.add(rec.Outcome)
				if guardBlocked(rec.Outcome) {
					blockSessions[rec.ConversationID] = true
				}
				switch rec.DecidedBy {
				case guardDecidedLocal:
					m.DecidedBy.Local++
				case guardDecidedCloud:
					m.DecidedBy.Cloud++
				default:
					m.DecidedBy.None++
				}
			}
		}
		if agentOK && ruleOK && outcomeOK && nanosRepresentable(rec.TS) {
			t := intervalStart(rec.TS.Add(offset), interval).Add(-offset)
			if b := buckets[t]; b != nil {
				b.add(rec.Outcome)
			} else if rec.Outcome != guardOutcomeAllow {
				b = &guardBucket{T: t}
				b.add(rec.Outcome)
				buckets[t] = b
			}
		}
		if inWindow {
			host := guardAgentHost(rec.Agent)
			row := agents[host]
			if row == nil {
				row = &guardAgentRow{Agent: host}
				agents[host] = row
			}
			row.Checks++
			if ruleOK && outcomeOK {
				row.add(rec.Outcome)
			}
		}
		if inWindow && agentOK && outcomeOK {
			addGuardRuleRows(rules, rec, titles)
		}
	})
	if err != nil {
		s.logger.Printf("local: guard metrics: %v", err)
		http.Error(w, "guard metrics: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if f.since.IsZero() && !earliest.IsZero() && tooManyGuardBuckets(earliest, f.before, s.now(), interval) {
		http.Error(w, "invalid interval: the range would need more than "+strconv.Itoa(guardBucketLimit)+" buckets", http.StatusBadRequest)
		return
	}
	m.Totals.SessionsWithBlock = len(blockSessions)
	for _, b := range buckets {
		m.Buckets = append(m.Buckets, *b)
	}
	sort.Slice(m.Buckets, func(i, j int) bool { return m.Buckets[i].T.Before(m.Buckets[j].T) })
	for _, row := range agents {
		m.Agents = append(m.Agents, *row)
	}
	sort.Slice(m.Agents, func(i, j int) bool {
		if m.Agents[i].Checks != m.Agents[j].Checks {
			return m.Agents[i].Checks > m.Agents[j].Checks
		}
		return m.Agents[i].Agent < m.Agents[j].Agent
	})
	for _, row := range rules {
		row.Sessions = len(row.sessions)
		m.Rules = append(m.Rules, *row)
	}
	sort.Slice(m.Rules, func(i, j int) bool {
		a, b := m.Rules[i], m.Rules[j]
		if a.Hits != b.Hits {
			return a.Hits > b.Hits
		}
		if a.RuleID != b.RuleID {
			return a.RuleID < b.RuleID
		}
		if a.PatternID != b.PatternID {
			return a.PatternID < b.PatternID
		}
		return a.Outcome < b.Outcome
	})
	s.writeJSON(w, http.StatusOK, m.finish())
}

// finish turns nil slices into empty ones so the viewer gets arrays.
func (m guardMetrics) finish() guardMetrics {
	if m.Buckets == nil {
		m.Buckets = []guardBucket{}
	}
	if m.Agents == nil {
		m.Agents = []guardAgentRow{}
	}
	if m.Rules == nil {
		m.Rules = []guardRuleRow{}
	}
	return m
}

// addGuardRuleRows adds a record to the Top rules rows.
func addGuardRuleRows(rows map[[3]string]*guardRuleRow, rec guardRecord, titles map[string]string) {
	hit := func(ruleID, patternID, outcome string) {
		key := [3]string{ruleID, patternID, outcome}
		row := rows[key]
		if row == nil {
			row = &guardRuleRow{RuleID: ruleID, PatternID: patternID, Outcome: outcome, Title: guardRuleTitle(ruleID, titles), sessions: map[string]bool{}}
			rows[key] = row
		}
		row.Hits++
		row.sessions[rec.ConversationID] = true
	}
	switch {
	case guardBlocked(rec.Outcome):
		hit(rec.RuleID, "", rec.Outcome)
	case rec.Outcome == guardOutcomeRedact || rec.Outcome == guardOutcomeFailOpen:
		seen := map[[2]string]bool{}
		for _, red := range rec.Redactions {
			key := [2]string{red.RuleID, red.PatternID}
			if seen[key] {
				continue
			}
			seen[key] = true
			hit(red.RuleID, red.PatternID, guardOutcomeRedact)
		}
		// A Cloud rewrite has no local counts, so its rule stands alone.
		if rec.Outcome == guardOutcomeRedact && len(rec.Redactions) == 0 {
			hit(rec.RuleID, "", guardOutcomeRedact)
		}
	}
}

func tooManyGuardBuckets(since, before, now time.Time, interval time.Duration) bool {
	if before.IsZero() {
		before = now
	}
	if !before.After(since) {
		return false
	}
	return before.Sub(since)/interval > guardBucketLimit
}

func guardTimeParam(w http.ResponseWriter, r *http.Request, name string) (time.Time, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return time.Time{}, true
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		http.Error(w, "invalid "+name+": want an RFC 3339 timestamp", http.StatusBadRequest)
		return time.Time{}, false
	}
	return t, true
}

// guardEvent is one listed verdict. Like the record it holds no content; the
// viewer takes each call's input from the conversation by tool call ID.
type guardEvent struct {
	TS         time.Time        `json:"ts"`
	Phase      string           `json:"phase"`
	Agent      string           `json:"agent,omitempty"`
	ToolCalls  []guardToolCall  `json:"tool_calls"`
	Outcome    string           `json:"outcome"`
	DecidedBy  string           `json:"decided_by"`
	RuleID     string           `json:"rule_id,omitempty"`
	RuleTitle  string           `json:"rule_title,omitempty"`
	Redactions []guardRedaction `json:"redactions"`
	LatencyMs  int64            `json:"latency_ms"`
}

// guardSessionGroup is one session's events, oldest first. Title and
// StartedAt come from the conversation store and are blank when the session
// is not stored, or when the records carry no conversation ID.
type guardSessionGroup struct {
	ConversationID string             `json:"conversation_id"`
	Agent          string             `json:"agent,omitempty"`
	Title          string             `json:"title,omitempty"`
	StartedAt      *time.Time         `json:"started_at,omitempty"`
	Counts         guardOutcomeCounts `json:"counts"`
	// TotalEvents counts the session's activity in the range whatever the
	// other filters, so the viewer can say how many they hide.
	TotalEvents int          `json:"total_events"`
	Events      []guardEvent `json:"events"`

	newest time.Time
}

type guardEventsPage struct {
	Sessions        []guardSessionGroup `json:"sessions"`
	MatchedSessions int                 `json:"matched_sessions"`
	MatchedEvents   int                 `json:"matched_events"`
	NextCursor      string              `json:"next_cursor,omitempty"`
}

// guardCursor is the last group of a page: groups are ordered by newest
// event, then by conversation ID, and the next page starts after it. AsOf is
// the time of the first page; later pages ignore newer records, so a session
// that gets a new record between pages keeps its place.
type guardCursor struct {
	TS   time.Time `json:"t"`
	ID   string    `json:"id"`
	AsOf time.Time `json:"asof"`
}

func encodeGuardCursor(c guardCursor) string {
	data, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeGuardCursor(raw string) (guardCursor, bool) {
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return guardCursor{}, false
	}
	var c guardCursor
	if err := json.Unmarshal(data, &c); err != nil || c.TS.IsZero() || c.AsOf.IsZero() {
		return guardCursor{}, false
	}
	return c, true
}

func guardGroupBefore(aTS time.Time, aID string, bTS time.Time, bID string) bool {
	if !aTS.Equal(bTS) {
		return aTS.After(bTS)
	}
	return aID < bID
}

// handleGuardEvents serves GET /api/v1/guards/events: guard activity grouped
// by session. allow records are never listed. Besides the shared filters it
// takes conversation_id, limit (session groups per page) and cursor.
func (s *Server) handleGuardEvents(w http.ResponseWriter, r *http.Request) {
	f, ok := parseGuardFilter(w, r)
	if !ok {
		return
	}
	limit, ok := limitParam(w, r, guardEventsDefaultLimit)
	if !ok {
		return
	}
	limit = min(limit, guardEventsMaxLimit)
	q := r.URL.Query()
	convID := strings.TrimSpace(q.Get("conversation_id"))
	asOf := s.now()
	var cursor *guardCursor
	if raw := q.Get("cursor"); raw != "" {
		c, ok := decodeGuardCursor(raw)
		if !ok {
			http.Error(w, "invalid cursor", http.StatusBadRequest)
			return
		}
		cursor = &c
		asOf = c.AsOf
	}

	page := guardEventsPage{Sessions: []guardSessionGroup{}}
	if s.storage == nil {
		s.writeJSON(w, http.StatusOK, page)
		return
	}
	titles := guardPackTitles()
	groups := map[string]*guardSessionGroup{}
	totals := map[string]int{}
	err := s.storage.scanGuardRecords(f.since, f.before, func(rec guardRecord) {
		if rec.Outcome == guardOutcomeAllow || (convID != "" && rec.ConversationID != convID) {
			return
		}
		if cursor != nil && rec.TS.After(asOf) {
			return
		}
		totals[rec.ConversationID]++
		if !f.agentOK(rec) || !f.ruleOK(rec) || !f.patternOK(rec) || !f.outcomeOK(rec) {
			return
		}
		g := groups[rec.ConversationID]
		if g == nil {
			g = &guardSessionGroup{ConversationID: rec.ConversationID}
			groups[rec.ConversationID] = g
		}
		g.Counts.add(rec.Outcome)
		g.Events = append(g.Events, newGuardEvent(rec, titles))
		if rec.TS.After(g.newest) {
			g.newest = rec.TS
		}
	})
	if err != nil {
		s.logger.Printf("local: guard events: %v", err)
		http.Error(w, "guard events: "+err.Error(), http.StatusInternalServerError)
		return
	}

	ordered := make([]*guardSessionGroup, 0, len(groups))
	for _, g := range groups {
		page.MatchedEvents += len(g.Events)
		ordered = append(ordered, g)
	}
	page.MatchedSessions = len(ordered)
	sort.Slice(ordered, func(i, j int) bool {
		return guardGroupBefore(ordered[i].newest, ordered[i].ConversationID, ordered[j].newest, ordered[j].ConversationID)
	})
	start := 0
	if cursor != nil {
		start = sort.Search(len(ordered), func(i int) bool {
			return guardGroupBefore(cursor.TS, cursor.ID, ordered[i].newest, ordered[i].ConversationID)
		})
	}
	end := min(start+limit, len(ordered))
	for _, g := range ordered[start:end] {
		g.TotalEvents = totals[g.ConversationID]
		// Day files are scanned in order, but lines inside one need not be.
		sort.SliceStable(g.Events, func(i, j int) bool { return g.Events[i].TS.Before(g.Events[j].TS) })
		g.Agent = guardAgentHost(g.Events[0].Agent)
		page.Sessions = append(page.Sessions, *g)
	}
	s.storage.addGuardSessionTitles(r.Context(), page.Sessions)
	if end < len(ordered) && end > start {
		last := ordered[end-1]
		page.NextCursor = encodeGuardCursor(guardCursor{TS: last.newest, ID: last.ConversationID, AsOf: asOf})
	}
	s.writeJSON(w, http.StatusOK, page)
}

func newGuardEvent(rec guardRecord, titles map[string]string) guardEvent {
	ev := guardEvent{
		TS:         rec.TS,
		Phase:      rec.Phase,
		Agent:      rec.Agent,
		ToolCalls:  rec.ToolCalls,
		Outcome:    rec.Outcome,
		DecidedBy:  rec.DecidedBy,
		RuleID:     rec.RuleID,
		RuleTitle:  guardRuleTitle(rec.RuleID, titles),
		Redactions: rec.Redactions,
		LatencyMs:  rec.LatencyMs,
	}
	if ev.ToolCalls == nil {
		ev.ToolCalls = []guardToolCall{}
	}
	if ev.Redactions == nil {
		ev.Redactions = []guardRedaction{}
	}
	return ev
}

// Guard events remain readable when their conversation metadata is unavailable.
func (s *Storage) addGuardSessionTitles(ctx context.Context, sessions []guardSessionGroup) {
	if len(sessions) == 0 {
		return
	}
	v, err := s.beginRead(ctx)
	if err != nil {
		s.logf("local: guard session titles: %v", err)
		return
	}
	defer v.close()
	for i := range sessions {
		if ctx.Err() != nil {
			return
		}
		g := &sessions[i]
		if sum, ok := v.conversationSummary(g.ConversationID); ok {
			g.Title = sum.Title
			if !sum.StartedAt.IsZero() {
				started := sum.StartedAt
				g.StartedAt = &started
			}
		}
	}
}

func (s *Storage) conversationSummary(id string) (ConversationSummary, bool) {
	v, err := s.beginRead(context.Background())
	if err != nil {
		s.logf("local: find %s: %v", id, err)
		return ConversationSummary{}, false
	}
	defer v.close()
	return v.conversationSummary(id)
}

func (v *readView) conversationSummary(id string) (ConversationSummary, bool) {
	if !validConversationID(id) {
		return ConversationSummary{}, false
	}
	file, ok, err := v.conversationFileByID(id)
	if err != nil {
		v.logf("local: find %s: %v", id, err)
		return ConversationSummary{}, false
	}
	if !ok {
		return ConversationSummary{}, false
	}
	entry, err := v.summaryEntryContext(v.ctx, file, nil)
	if err != nil {
		v.logf("local: summary of %s: %v", id, err)
		return ConversationSummary{}, false
	}
	if !entry.ok {
		return ConversationSummary{}, false
	}
	return entry.summary, true
}
