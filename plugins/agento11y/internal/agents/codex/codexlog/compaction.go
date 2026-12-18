package codexlog

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strconv"
)

// Compaction is one context compaction Codex recorded in a rollout.
//
// Codex writes a token_usage_record for the compaction call, then a compacted
// record that replaces the history. An automatic compaction runs inside a
// turn, before or between its model calls. A manual /compact runs as a turn of
// its own that holds nothing but the compaction, and no Stop hook fires for it.
type Compaction struct {
	// Line is the compacted record's line in the rollout. It keys the
	// compaction when ResponseID is missing, as in older rollouts.
	Line      int
	Timestamp string
	// ResponseID is the compaction call's response id. Its token_usage_record
	// carries the same id, which is how the usage is paired.
	ResponseID string
	// TurnID is the turn the compaction ran in.
	TurnID string
	// Summary is the summary text Codex wrote. It is empty when the provider
	// compacted remotely and returned only encrypted content, and when the
	// record was too large to read.
	Summary string
	// SummaryOmitted says why a summary Codex wrote is missing: "too_large"
	// when the compacted record passed the line cap and its message was not
	// empty, or could not be told apart from empty.
	SummaryOmitted string
	// WindowNumber counts the context windows of the thread, when recorded.
	WindowNumber *int64
	// Usage is the compaction call's own token usage. token_count totals leave
	// the compaction call out, so only its token_usage_record has these tokens.
	// Nil when the rollout has no matching record.
	Usage *TokenUsage
	// Model is the model of the compaction's turn, from its turn_context.
	Model string
	// TokensBefore is the context size Codex last measured before the
	// compaction, and TokensAfter the size it counts right after. Zero when
	// the rollout does not have them.
	TokensBefore int64
	TokensAfter  int64
	// Standalone is true when the compaction's turn holds no model activity,
	// which is the shape of a manual /compact.
	Standalone bool
	// PreviousTurnID is the last turn with model activity at or before the
	// compaction: its own turn when the compaction ran between model calls,
	// otherwise the turn before.
	PreviousTurnID string
	PreviousTurnAt string // Last activity, for excluding pre-instrumentation turns.
	// NextTurnID is the first turn with model activity after the compaction,
	// when that is a different turn from PreviousTurnID. It is empty when the
	// compaction ran in the middle of a turn, which then continues on the
	// compacted history.
	NextTurnID string
	// PreviousKey is the Key of the compaction just before this one when no
	// model activity came between them, as with /compact run twice. This
	// compaction continues from that one rather than from PreviousTurnID.
	PreviousKey string
}

// Key identifies the compaction within its session, stable across rereads of
// a rollout that is still growing.
func (c Compaction) Key() string {
	if c.ResponseID != "" {
		return "compaction:" + c.ResponseID
	}
	return "compaction:line:" + strconv.Itoa(c.Line)
}

// UsageRecord is the payload of a token_usage_record line.
type UsageRecord struct {
	ResponseID string      `json:"response_id"`
	TurnID     string      `json:"turn_id"`
	Usage      *TokenUsage `json:"usage"`
}

type compactedPayload struct {
	Message                string       `json:"message"`
	CompactionResponseID   *string      `json:"compaction_response_id"`
	WindowNumber           *int64       `json:"window_number"`
	LatestTokenUsageRecord *UsageRecord `json:"latest_token_usage_record"`
}

// CompactionScan is how far [ScanCompactions] has read a rollout and what it
// needs to carry on from there. The live hook saves it between Stops, so each
// Stop reads only the lines written since the last one: a long session, which
// is the kind that compacts, would otherwise pass the live byte budget and
// lose every compaction from then on.
type CompactionScan struct {
	Path string `json:"path,omitempty"`
	ScanPosition
	SeenTurn bool `json:"seenTurn,omitempty"`
	// SeenMeta, OwnID and Inherited track the copied prefix of a forked or
	// subagent rollout; see [compactionReader.inherited].
	SeenMeta        bool   `json:"seenMeta,omitempty"`
	OwnID           string `json:"ownId,omitempty"`
	Inherited       bool   `json:"inherited,omitempty"`
	ActiveTurnID    string `json:"activeTurnId,omitempty"`
	ActiveTurnModel string `json:"activeTurnModel,omitempty"`
	LastActiveTurn  string `json:"lastActiveTurn,omitempty"`
	LastActiveAt    string `json:"lastActiveAt,omitempty"`
	// ParentTurns have already preceded a compaction. Replaying one of
	// these turns cannot make it a child of a later compaction as well.
	ParentTurns map[string]bool `json:"parentTurns,omitempty"`
	// LastUsage is the latest token_usage_record. Codex writes the
	// compaction call's record on the line just before the compacted one.
	LastUsage     *UsageRecord `json:"lastUsage,omitempty"`
	LastUsageLine int          `json:"lastUsageLine,omitempty"`
	LastContext   int64        `json:"lastContext,omitempty"`
	// Pending are compactions still waiting for the next model activity,
	// which settles the next turn, the context size after, and whether the
	// compaction's turn held anything else.
	Pending []Compaction `json:"pending,omitempty"`
	// Trailing is the last compaction SettleCompactions settled with no next
	// turn, as at session end. If the session goes on, the next model activity
	// settles it again with that turn as its next turn, or the next compaction
	// chains from it.
	Trailing *Compaction `json:"trailing,omitempty"`
}

// ReadCompactions returns every compaction in a rollout, in order. opts bounds
// the scan; see [ReadSessionMeta]. The summary text is only held in memory for
// the caller and never logged.
func ReadCompactions(path string, opts ScanOptions) ([]Compaction, error) {
	if path == "" {
		return nil, nil
	}
	r := &compactionReader{state: CompactionScan{Path: path}}
	if _, err := scanRecordsFrom(context.Background(), path, ScanPosition{}, opts, false, r.visit, r.skipped); err != nil {
		return nil, err
	}
	// The rollout ends here, so nothing will settle the pending ones.
	settled, _ := SettleCompactions(r.state)
	return append(r.ready, settled...), nil
}

// SettleCompactions returns the compactions still pending in scan as settled
// at the end of the rollout, with no next turn, and the state without them.
// The live hook calls it when the session ends: no later model activity will
// settle them, unless the session is resumed, which Trailing is kept for.
func SettleCompactions(scan CompactionScan) ([]Compaction, CompactionScan) {
	settled := make([]Compaction, 0, len(scan.Pending))
	for _, c := range scan.Pending {
		c.Standalone = c.TurnID != "" && c.PreviousTurnID != c.TurnID
		settled = append(settled, c)
	}
	if n := len(settled); n > 0 {
		last := settled[n-1]
		scan.Trailing = &last
	}
	scan.Pending = nil
	return settled, scan
}

// StopTurn settles the first activity of a finished turn when Stop beat
// the rollout writer. A compaction after activity in this turn still waits
// for the next turn, just as it does when all response items are visible.
func (scan *CompactionScan) StopTurn(turnID string) []Compaction {
	if turnID == "" || scan.LastActiveTurn == turnID || scan.Inherited {
		return nil
	}
	r := compactionReader{state: *scan}
	r.turnContext(TurnContext{TurnID: turnID})
	r.activity("")
	*scan = r.state
	return r.ready
}

// ScanCompactions reads the rollout from where scan stopped and returns the
// compactions settled on the way, with the state to pass to the next call.
// opts.MaxBytes bounds one call: past it the scan stops and the next call goes
// on, so a rollout of any size is read in pieces. An unterminated last line is
// left for the next call. A scan of another path, or of a rollout shorter than
// the saved offset, starts over from the beginning.
func ScanCompactions(path string, scan CompactionScan, opts ScanOptions) ([]Compaction, CompactionScan, error) {
	return ScanCompactionsContext(context.Background(), path, scan, opts)
}

// ScanCompactionsContext stops at the last complete line if ctx expires.
func ScanCompactionsContext(ctx context.Context, path string, scan CompactionScan, opts ScanOptions) ([]Compaction, CompactionScan, error) {
	if path == "" {
		return nil, scan, nil
	}
	if scan.Path != path || scan.Offset > fileSize(path) {
		scan = CompactionScan{Path: path}
	}
	r := &compactionReader{state: scan}
	pos, err := scanRecordsFrom(ctx, path, scan.ScanPosition, opts, true, r.visit, r.skipped)
	if err != nil {
		return nil, scan, err
	}
	r.state.ScanPosition = pos
	return r.ready, r.state, nil
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// compactionReader is the state of one scan.
type compactionReader struct {
	state CompactionScan
	// ready are the compactions settled during this scan.
	ready []Compaction
}

// inherited reports whether rec belongs to the history a forked or subagent
// rollout copied from its parent. Codex writes the parent's rollout items,
// turn_context and compacted records included, right after the child's
// session_meta, and ends the copy with a thread_settings_applied event of the
// child thread (codex-rs/core/src/session/mod.rs, InitialHistory::Forked).
// Those compactions ran in the parent, which exports them, so nothing is read
// until that event. A fork whose copy has no such event exports no
// compactions rather than the parent's.
func (r *compactionReader) inherited(rec Record) bool {
	st := &r.state
	if !st.SeenMeta && rec.Type == "session_meta" {
		st.SeenMeta = true
		if meta, ok := ParseSessionMeta(rec.Payload); ok && meta.ForkedFromID != "" {
			st.OwnID = meta.SessionID
			st.Inherited = st.OwnID != ""
		}
		return false
	}
	if !st.Inherited {
		return false
	}
	if rec.Type == "event_msg" {
		var ev struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
		}
		if json.Unmarshal(rec.Payload, &ev) == nil && ev.Type == "thread_settings_applied" && ev.ThreadID == st.OwnID {
			st.Inherited = false
		}
	}
	return true
}

func (r *compactionReader) visit(rec Record) (bool, error) {
	if r.inherited(rec) {
		return false, nil
	}
	switch rec.Type {
	case "turn_context":
		r.turnContext(ParseTurnContext(rec.Payload))
	case "event_msg":
		r.eventMsg(rec.Payload)
	case "response_item":
		if item, ok := ParseResponseItem(rec.Payload); ok && IsModelActivity(item) {
			r.activity(rec.Timestamp)
		}
	case "token_usage_record":
		var u UsageRecord
		if json.Unmarshal(rec.Payload, &u) == nil {
			r.state.LastUsage = &u
			r.state.LastUsageLine = rec.Line
		}
	case "compacted":
		if c, ok := parseCompacted(rec); ok {
			r.addCompaction(c, rec.Line)
		}
	}
	return false, nil
}

// skipped reads a line too long to decode as far as its prefix shows. A
// compacted record can pass the live line cap: it holds the whole replacement
// history. Such a compaction is still exported, without its summary, keyed and
// paired through the usage record on the line before.
func (r *compactionReader) skipped(line int, prefix []byte) (bool, error) {
	rec := oversizedRecord(prefix)
	rec.Line = line
	if rec.Type != "compacted" {
		// Preserve any complete fields before the large value, including
		// fork boundaries, turn IDs and the role of a message.
		return r.visit(rec)
	}
	if !r.state.Inherited {
		c := Compaction{Timestamp: rec.Timestamp}
		var p struct {
			Message *string `json:"message"`
		}
		if json.Unmarshal(rec.Payload, &p) != nil || p.Message == nil || *p.Message != "" {
			c.SummaryOmitted = "too_large"
		}
		r.addCompaction(c, line)
	}
	return false, nil
}

func (r *compactionReader) turnContext(tc TurnContext) {
	if tc.TurnID == "" {
		return
	}
	st := &r.state
	st.SeenTurn = true
	if st.ActiveTurnID != tc.TurnID {
		st.ActiveTurnModel = ""
	}
	st.ActiveTurnID = tc.TurnID
	if tc.Model == "" {
		return
	}
	st.ActiveTurnModel = tc.Model
	// A manual /compact writes its turn's turn_context after the compacted
	// record.
	for i := range st.Pending {
		if st.Pending[i].TurnID == tc.TurnID {
			st.Pending[i].Model = tc.Model
		}
	}
}

// eventMsg tracks the context size from token_count and the turn from
// task_started, which comes before the turn's turn_context.
func (r *compactionReader) eventMsg(raw json.RawMessage) {
	st := &r.state
	if info, ok := ParseTokenUsageInfo(raw); ok {
		size := info.LastTokenUsage.TotalTokens
		if size > 0 {
			for i := range st.Pending {
				if st.Pending[i].TokensAfter == 0 {
					st.Pending[i].TokensAfter = size
				}
			}
			st.LastContext = size
		}
		return
	}
	var ev struct {
		Type   string `json:"type"`
		TurnID string `json:"turn_id"`
	}
	if json.Unmarshal(raw, &ev) != nil || ev.TurnID == "" {
		return
	}
	switch ev.Type {
	case "turn_aborted":
		// An interrupted turn never gets a Stop. If its activity settled
		// the last compaction, keep that edge for the next finished turn.
		if n := len(r.ready); n > 0 && len(st.Pending) == 0 && r.ready[n-1].NextTurnID == ev.TurnID {
			c := r.ready[n-1]
			r.ready = r.ready[:n-1]
			c.NextTurnID = ""
			st.Pending = append(st.Pending, c)
		}
	case "task_started":
		st.SeenTurn = true
		if st.ActiveTurnID != ev.TurnID {
			st.ActiveTurnModel = ""
		}
		st.ActiveTurnID = ev.TurnID
	}
}

// activity is model activity in the active turn. It settles every pending
// compaction: the turn it runs in is the next turn, unless the compaction ran
// in the middle of that same turn, and a compaction whose turn had no activity
// before it and none now is a standalone /compact.
func (r *compactionReader) activity(timestamp string) {
	st := &r.state
	active := st.ActiveTurnID
	if active == "" {
		return
	}
	if t := st.Trailing; t != nil {
		// Settled before, with no next turn: this is its next turn.
		c := *t
		if active != c.PreviousTurnID && !st.ParentTurns[active] {
			c.NextTurnID = active
		}
		r.ready = append(r.ready, c)
		st.Trailing = nil
	}
	for _, c := range st.Pending {
		if active != c.PreviousTurnID && !st.ParentTurns[active] {
			c.NextTurnID = active
		}
		c.Standalone = c.TurnID != "" && c.PreviousTurnID != c.TurnID && active != c.TurnID
		r.ready = append(r.ready, c)
	}
	st.Pending = nil
	st.LastActiveTurn = active
	st.LastActiveAt = timestamp
}

func (r *compactionReader) addCompaction(c Compaction, line int) {
	st := &r.state
	if !st.SeenTurn {
		// A forked or subagent rollout opens with the parent's compacted
		// history, before its own first turn. That compaction ran in the
		// parent session, which exports it.
		return
	}
	c.Line = line
	if prev := r.usageOnLine(line - 1); prev != nil {
		// A compacted line too long to decode loses the fields after its
		// replacement history. The usage record right before it names the
		// same response.
		if c.ResponseID == "" {
			c.ResponseID = prev.ResponseID
		}
		if c.TurnID == "" {
			c.TurnID = prev.TurnID
		}
	}
	if c.TurnID == "" {
		c.TurnID = st.ActiveTurnID
	}
	if u := st.LastUsage; c.Usage == nil && c.ResponseID != "" && u != nil && u.ResponseID == c.ResponseID && u.Usage != nil {
		usage := *u.Usage
		c.Usage = &usage
	}
	if c.TurnID == st.ActiveTurnID {
		c.Model = st.ActiveTurnModel
	}
	c.PreviousTurnID = st.LastActiveTurn
	c.PreviousTurnAt = st.LastActiveAt
	if c.PreviousTurnID != "" {
		if st.ParentTurns == nil {
			st.ParentTurns = make(map[string]bool)
		}
		st.ParentTurns[c.PreviousTurnID] = true
	}
	c.TokensBefore = st.LastContext
	if n := len(st.Pending); n > 0 {
		c.PreviousKey = st.Pending[n-1].Key()
	} else if st.Trailing != nil {
		c.PreviousKey = st.Trailing.Key()
		st.Trailing = nil
	}
	st.Pending = append(st.Pending, c)
	// The compaction's turn continues on the compacted history.
	if st.ActiveTurnID != c.TurnID {
		st.ActiveTurnModel = ""
	}
	st.ActiveTurnID = c.TurnID
}

// usageOnLine returns the last token_usage_record when it sits on line.
func (r *compactionReader) usageOnLine(line int) *UsageRecord {
	if r.state.LastUsage == nil || r.state.LastUsageLine != line {
		return nil
	}
	return r.state.LastUsage
}

// parseCompacted decodes a compacted record. Its embedded usage record counts
// only when it names the compaction's own response.
func parseCompacted(rec Record) (Compaction, bool) {
	var p compactedPayload
	if json.Unmarshal(rec.Payload, &p) != nil {
		return Compaction{}, false
	}
	c := Compaction{Timestamp: rec.Timestamp, Summary: p.Message, WindowNumber: p.WindowNumber}
	if p.CompactionResponseID != nil {
		c.ResponseID = *p.CompactionResponseID
	}
	if ltur := p.LatestTokenUsageRecord; ltur != nil && c.ResponseID != "" && ltur.ResponseID == c.ResponseID {
		c.TurnID = ltur.TurnID
		if ltur.Usage != nil {
			u := *ltur.Usage
			c.Usage = &u
		}
	}
	return c, true
}

// oversizedRecord decodes only the complete top-level fields in a truncated
// payload. Stop at the first incomplete value, even inside a nested object.
func oversizedRecord(prefix []byte) Record {
	var rec Record
	dec := json.NewDecoder(bytes.NewReader(prefix))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return rec
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			break
		}
		switch key {
		case "type":
			err = dec.Decode(&rec.Type)
		case "timestamp":
			err = dec.Decode(&rec.Timestamp)
		case "payload":
			if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
				return rec
			}
			start := dec.InputOffset() - 1
			end := start + 1
			for dec.More() {
				if _, err := dec.Token(); err != nil || dec.Decode(new(json.RawMessage)) != nil {
					break
				}
				end = dec.InputOffset()
			}
			rec.Payload = append(prefix[start:end:end], '}')
			return rec
		default:
			err = dec.Decode(new(json.RawMessage))
		}
		if err != nil {
			break
		}
	}
	return rec
}
