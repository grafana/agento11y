package local

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
)

const (
	// GuardsDir holds one JSONL file of guard verdicts per UTC day, named
	// YYYY-MM-DD.jsonl.
	GuardsDir = "guards"

	// guardLogRetention is how long a day file is kept. Older files are
	// deleted when the daemon starts.
	guardLogRetention = 365 * 24 * time.Hour

	guardRecordVersion = 1
	guardDayLayout     = "2006-01-02"
)

// Guard record outcomes.
const (
	guardOutcomeAllow      = "allow"
	guardOutcomeRedact     = "redact"
	guardOutcomeDeny       = "deny"
	guardOutcomeFailOpen   = "fail_open"
	guardOutcomeFailClosed = "fail_closed"
)

// Who decided a guard record's verdict. none is a fail mode: local evaluation
// failed, which always denies, or the Cloud relay failed or ran out of time,
// which gives the AGENTO11Y_GUARDS_FAIL_OPEN answer.
const (
	guardDecidedLocal = "local"
	guardDecidedCloud = "cloud"
	guardDecidedNone  = "none"
)

// guardRecord is one acted-on hook verdict. Guards see content whatever the
// capture mode, so a record holds only IDs, enums, counts and latencies:
// never tool input, prompt text, matched values, or any guard's explanation
// or reason. The viewer takes content from the conversation store instead.
type guardRecord struct {
	V              int               `json:"v"`
	TS             time.Time         `json:"ts"`
	Phase          string            `json:"phase"`
	Agent          string            `json:"agent,omitempty"`
	AgentVersion   string            `json:"agent_version,omitempty"`
	ConversationID string            `json:"conversation_id,omitempty"`
	ToolCalls      []guardToolCall   `json:"tool_calls,omitempty"`
	Outcome        string            `json:"outcome"`
	DecidedBy      string            `json:"decided_by"`
	RuleID         string            `json:"rule_id,omitempty"`
	Evaluations    []guardEvaluation `json:"evaluations,omitempty"`
	Redactions     []guardRedaction  `json:"redactions,omitempty"`
	LatencyMs      int64             `json:"latency_ms"`
}

type guardToolCall struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// guardEvaluation is guardeval.Evaluation without Explanation and Reason,
// which can quote the content they matched.
type guardEvaluation struct {
	RuleID        string `json:"rule_id,omitempty"`
	EvaluatorID   string `json:"evaluator_id,omitempty"`
	EvaluatorKind string `json:"evaluator_kind,omitempty"`
	Effect        string `json:"effect,omitempty"`
	Passed        bool   `json:"passed"`
	LatencyMs     int64  `json:"latency_ms"`
}

// guardRedaction is how many values one pattern of one rule replaced. The
// rule is kept because a record's rule_id names one rule, so any other rules
// that redacted appear only in its redactions.
type guardRedaction struct {
	RuleID    string `json:"rule_id"`
	PatternID string `json:"pattern_id"`
	Count     int    `json:"count"`
}

// newGuardRecord builds the record for the verdict the agent acts on. resp is
// that verdict and local is the local engine's own. A decidedBy of none marks
// a fail mode, so the outcome follows the action alone.
func newGuardRecord(now time.Time, req agento11y.HookEvaluateRequest, resp, local guardeval.Response, decidedBy string, latency time.Duration) guardRecord {
	phase := strings.ToLower(strings.TrimSpace(string(req.Phase)))
	if phase == "" {
		phase = string(agento11y.HookPhasePostflight)
	}
	rec := guardRecord{
		V:              guardRecordVersion,
		TS:             now.UTC(),
		Phase:          phase,
		Agent:          strings.TrimSpace(req.Context.AgentName),
		AgentVersion:   strings.TrimSpace(req.Context.AgentVersion),
		ConversationID: strings.TrimSpace(req.Context.ConversationID),
		DecidedBy:      decidedBy,
		RuleID:         resp.RuleID,
		LatencyMs:      latency.Milliseconds(),
	}
	for _, msg := range req.Input.Output {
		for _, part := range msg.Parts {
			// proto-JSON kind passes through raw, so the tool call itself is the test.
			if part.ToolCall == nil {
				continue
			}
			rec.ToolCalls = append(rec.ToolCalls, guardToolCall{
				ID:   strings.TrimSpace(part.ToolCall.ID),
				Name: strings.TrimSpace(part.ToolCall.Name),
			})
		}
	}
	for _, ev := range resp.Evaluations {
		rec.Evaluations = append(rec.Evaluations, guardEvaluation{
			RuleID:        ev.RuleID,
			EvaluatorID:   ev.EvaluatorID,
			EvaluatorKind: ev.EvaluatorKind,
			Effect:        ev.Effect,
			Passed:        ev.Passed,
			LatencyMs:     ev.LatencyMs,
		})
	}

	deny := resp.Action == agento11y.HookActionDeny
	switch {
	case decidedBy == guardDecidedNone && deny:
		rec.Outcome = guardOutcomeFailClosed
	case decidedBy == guardDecidedNone:
		rec.Outcome = guardOutcomeFailOpen
	case deny:
		rec.Outcome = guardOutcomeDeny
	case resp.TransformedInput != nil:
		rec.Outcome = guardOutcomeRedact
	default:
		rec.Outcome = guardOutcomeAllow
	}
	// A transformed call that ran is named by the rule that rewrote it, even
	// when Cloud allowed the call or gave no verdict. local.RuleID names an
	// allow rule that tripped after the rewrite, so the first redaction names
	// the rule that rewrote. The counts describe the same call.
	if local.TransformedInput != nil && (rec.Outcome == guardOutcomeRedact || rec.Outcome == guardOutcomeFailOpen) {
		rec.RuleID = local.RuleID
		if len(local.Redactions) > 0 {
			rec.RuleID = local.Redactions[0].RuleID
		}
		for _, c := range local.Redactions {
			rec.Redactions = append(rec.Redactions, guardRedaction{RuleID: c.RuleID, PatternID: c.PatternID, Count: c.Count})
		}
	}
	return rec
}

// answerHook writes the verdict, then records it. The response carries its
// length and is flushed first, so the agent has its answer before the record
// is written. A forwarded request is recorded by the daemon that relayed it.
func (s *Server) answerHook(w http.ResponseWriter, r *http.Request, req agento11y.HookEvaluateRequest, start time.Time, resp, local guardeval.Response, decidedBy string) {
	data, err := json.Marshal(encodeHookEvaluateResponse(resp))
	if err != nil {
		http.Error(w, "marshal response: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	if s.storage == nil || isForwardedRequest(r) {
		return
	}
	rec := newGuardRecord(s.now(), req, resp, local, decidedBy, time.Since(start))
	if err := s.storage.AppendGuardRecord(rec); err != nil {
		s.logger.Printf("local: record guard verdict: %v", err)
	}
}

// AppendGuardRecord appends rec to the day file of its timestamp.
func (s *Storage) AppendGuardRecord(rec guardRecord) error {
	return s.Append(filepath.Join(GuardsDir, rec.TS.UTC().Format(guardDayLayout)+".jsonl"), rec)
}

type guardDayFile struct {
	day  time.Time
	path string
}

// guardDayFiles lists the dated day files, oldest first. Any other name is
// ignored.
func (s *Storage) guardDayFiles() ([]guardDayFile, error) {
	dir := filepath.Join(s.dir, GuardsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]guardDayFile, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		stem, ok := strings.CutSuffix(entry.Name(), ".jsonl")
		if !ok {
			continue
		}
		day, err := time.Parse(guardDayLayout, stem)
		if err != nil || day.Format(guardDayLayout) != stem {
			continue
		}
		out = append(out, guardDayFile{day: day, path: filepath.Join(dir, entry.Name())})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].day.Before(out[j].day) })
	return out, nil
}

// PruneGuardLog deletes the day files whose whole day ended keep or more
// before now. A failed remove is logged and skipped: on Windows a file a scan
// has open cannot be removed.
func (s *Storage) PruneGuardLog(now time.Time, keep time.Duration) {
	files, err := s.guardDayFiles()
	if err != nil {
		s.logf("local: prune %s: %v", GuardsDir, err)
		return
	}
	cutoff := now.Add(-keep)
	for _, f := range files {
		if f.day.Add(24 * time.Hour).After(cutoff) {
			continue
		}
		if err := os.Remove(f.path); err != nil && !os.IsNotExist(err) {
			s.logf("local: prune %s: %v", f.path, err)
		}
	}
}

// scanGuardRecords visits the records in the half-open range [since, before),
// oldest file first, opening only the day files that overlap it. A zero bound
// is open.
func (s *Storage) scanGuardRecords(since, before time.Time, visit func(guardRecord)) error {
	files, err := s.guardDayFiles()
	if err != nil {
		return err
	}
	for _, f := range files {
		if !since.IsZero() && !f.day.Add(24*time.Hour).After(since) {
			continue
		}
		if !before.IsZero() && !f.day.Before(before) {
			continue
		}
		skipped, err := scanJSONL(f.path, decodeGuardRecord, func(rec guardRecord) {
			if inPeriod(rec.TS, since, before) {
				visit(rec)
			}
		})
		s.logSkipped("guard log "+filepath.Base(f.path), skipped)
		if err != nil {
			return err
		}
	}
	return nil
}

func decodeGuardRecord(line []byte) (guardRecord, bool) {
	var rec guardRecord
	if err := json.Unmarshal(line, &rec); err != nil || rec.TS.IsZero() {
		return guardRecord{}, false
	}
	return rec, true
}
