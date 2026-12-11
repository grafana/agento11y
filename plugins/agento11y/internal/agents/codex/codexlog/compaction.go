package codexlog

import (
	"bytes"
	"encoding/json"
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
	// NextTurnID is the first turn with model activity after the compaction,
	// when that is a different turn from PreviousTurnID. It is empty when the
	// compaction ran in the middle of a turn, which then continues on the
	// compacted history.
	NextTurnID string
}

// Key identifies the compaction within its session, stable across rereads of
// a rollout that is still growing.
func (c Compaction) Key() string {
	if c.ResponseID != "" {
		return "compaction:" + c.ResponseID
	}
	return "compaction:line:" + strconv.Itoa(c.Line)
}

// tokenUsageRecord is the payload of a token_usage_record line.
type tokenUsageRecord struct {
	ResponseID string      `json:"response_id"`
	TurnID     string      `json:"turn_id"`
	Usage      *TokenUsage `json:"usage"`
}

type compactedPayload struct {
	Message                string            `json:"message"`
	CompactionResponseID   *string           `json:"compaction_response_id"`
	WindowNumber           *int64            `json:"window_number"`
	LatestTokenUsageRecord *tokenUsageRecord `json:"latest_token_usage_record"`
}

// ReadCompactions returns every compaction in a rollout, in order. opts bounds
// the scan; see [ReadSessionMeta]. The summary text is only held in memory for
// the caller and never logged.
func ReadCompactions(path string, opts ScanOptions) ([]Compaction, error) {
	if path == "" {
		return nil, nil
	}
	r := &compactionReader{activeTurns: map[string]bool{}, turnModels: map[string]string{}}
	if err := scanRecords(path, opts, r.visit, r.skipped); err != nil {
		return nil, err
	}
	for i := range r.out {
		r.out[i].Model = r.turnModels[r.out[i].TurnID]
		r.out[i].Standalone = r.out[i].TurnID != "" && !r.activeTurns[r.out[i].TurnID]
	}
	return r.out, nil
}

// compactionReader is the state of one ReadCompactions scan.
type compactionReader struct {
	out            []Compaction
	seenTurn       bool
	activeTurnID   string
	lastActiveTurn string
	activeTurns    map[string]bool
	turnModels     map[string]string
	// lastUsage is the token_usage_record on the line just before, which
	// is where Codex writes the compaction call's record.
	lastUsage     *tokenUsageRecord
	lastUsageLine int
	lastContext   int64
	// pending are compactions still waiting for the next model activity,
	// which tells the next turn and the context size after.
	pending []int
}

func (r *compactionReader) visit(rec Record) (bool, error) {
	switch rec.Type {
	case "turn_context":
		r.turnContext(ParseTurnContext(rec.Payload))
	case "event_msg":
		r.eventMsg(rec.Payload)
	case "response_item":
		if item, ok := ParseResponseItem(rec.Payload); ok && IsModelActivity(item) {
			r.activity()
		}
	case "token_usage_record":
		var u tokenUsageRecord
		if json.Unmarshal(rec.Payload, &u) == nil {
			r.lastUsage = &u
			r.lastUsageLine = rec.Line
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
	ts, recordType, payloadType := oversizedLineHead(prefix)
	switch recordType {
	case "compacted":
		r.addCompaction(Compaction{Timestamp: ts}, line)
	case "turn_context":
		// The turn changed, but to a turn we cannot name.
		r.seenTurn = true
		r.activeTurnID = ""
	case "response_item":
		switch payloadType {
		case "reasoning", "function_call", "custom_tool_call", "local_shell_call":
			r.activity()
		}
	}
	return false, nil
}

func (r *compactionReader) turnContext(tc TurnContext) {
	if tc.TurnID == "" {
		return
	}
	r.seenTurn = true
	r.activeTurnID = tc.TurnID
	if tc.Model != "" {
		r.turnModels[tc.TurnID] = tc.Model
	}
}

// eventMsg tracks the context size from token_count and the turn from
// task_started, which comes before the turn's turn_context.
func (r *compactionReader) eventMsg(raw json.RawMessage) {
	if info, ok := ParseTokenUsageInfo(raw); ok {
		size := info.LastTokenUsage.TotalTokens
		if size > 0 {
			for _, i := range r.pending {
				if r.out[i].TokensAfter == 0 {
					r.out[i].TokensAfter = size
				}
			}
			r.lastContext = size
		}
		return
	}
	var ev struct {
		Type   string `json:"type"`
		TurnID string `json:"turn_id"`
	}
	if json.Unmarshal(raw, &ev) == nil && ev.Type == "task_started" && ev.TurnID != "" {
		r.seenTurn = true
		r.activeTurnID = ev.TurnID
	}
}

func (r *compactionReader) activity() {
	if r.activeTurnID == "" {
		return
	}
	r.activeTurns[r.activeTurnID] = true
	for _, i := range r.pending {
		if r.activeTurnID != r.out[i].PreviousTurnID {
			r.out[i].NextTurnID = r.activeTurnID
		}
	}
	r.pending = r.pending[:0]
	r.lastActiveTurn = r.activeTurnID
}

func (r *compactionReader) addCompaction(c Compaction, line int) {
	if !r.seenTurn {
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
		c.TurnID = r.activeTurnID
	}
	if u := r.lastUsage; c.Usage == nil && c.ResponseID != "" && u != nil && u.ResponseID == c.ResponseID && u.Usage != nil {
		usage := *u.Usage
		c.Usage = &usage
	}
	if c.TurnID == r.lastActiveTurn {
		c.PreviousTurnID = c.TurnID
	} else {
		c.PreviousTurnID = r.lastActiveTurn
	}
	c.TokensBefore = r.lastContext
	r.out = append(r.out, c)
	r.pending = append(r.pending, len(r.out)-1)
	// The compaction's turn continues on the compacted history.
	r.activeTurnID = c.TurnID
}

// usageOnLine returns the last token_usage_record when it sits on line.
func (r *compactionReader) usageOnLine(line int) *tokenUsageRecord {
	if r.lastUsage == nil || r.lastUsageLine != line {
		return nil
	}
	return r.lastUsage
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

// oversizedLineHead reads the timestamp, envelope type, and payload type from
// the start of a line too long to decode. Each is empty when the prefix does
// not reach it.
func oversizedLineHead(prefix []byte) (timestamp, recordType, payloadType string) {
	recordType, payloadType = oversizedLineTypes(prefix)
	dec := json.NewDecoder(bytes.NewReader(prefix))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "", recordType, payloadType
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil || key == "payload" {
			break
		}
		if key == "timestamp" {
			_ = dec.Decode(&timestamp)
			break
		}
		if err := dec.Decode(new(json.RawMessage)); err != nil {
			break
		}
	}
	return timestamp, recordType, payloadType
}
