// Package codexlog reads Codex rollout transcripts.
//
// It is the one rollout reader. The live hook uses it to recover a turn's token
// usage and its subagent spawn link; the history importer uses the same
// scanner and payload parsers to rebuild whole sessions from disk. Anything
// that decodes a rollout line belongs here, so the two paths cannot drift.
package codexlog

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	// DefaultMaxLineBytes bounds one rollout line. A tool result can be large,
	// so this is generous. A line past it is skipped when SkipOversizedLines
	// is set, as both budgets do, and fails the scan otherwise.
	DefaultMaxLineBytes = 16 * 1024 * 1024
	// liveMaxLineBytes and liveMaxTranscriptBytes bound the live hook, which
	// runs inside an agent's stop handler and must not spend unbounded time on
	// a huge rollout. The importer sets its own budget: it is expected to read
	// whole sessions, and rollouts of several hundred megabytes exist.
	liveMaxLineBytes       = 1024 * 1024
	liveMaxTranscriptBytes = 32 * 1024 * 1024
	// oversizedPrefixBytes is how much of a skipped line is kept, enough for
	// the envelope type and payload type that come before any large field.
	oversizedPrefixBytes = 4096
)

type SessionMeta struct {
	SessionID       string
	ThreadSource    string
	ParentSessionID string
	AgentRole       string
	AgentNickname   string
	AgentDepth      int
	// Cwd is the workspace the session ran in. Only session_meta carries it,
	// which is what makes a rollout attributable to a repository.
	Cwd string
	// Originator names the client that wrote the rollout, such as
	// "Codex Desktop" for the chatgpt desktop app. hook payloads do not carry
	// it, so the transcript is the only way to tell the app from the cli.
	Originator string
	// ForkedFromID names the thread a forked or subagent rollout copied its
	// history from.
	ForkedFromID string
}

type SpawnLink struct {
	ChildSessionID     string
	ParentSessionID    string
	ParentTurnID       string
	ParentGenerationID string
	SpawnCallID        string
	AgentNickname      string
}

type TokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

type TokenUsageInfo struct {
	TotalTokenUsage    TokenUsage `json:"total_token_usage"`
	LastTokenUsage     TokenUsage `json:"last_token_usage"`
	ModelContextWindow int64      `json:"model_context_window"`
}

type TokenSnapshot struct {
	TurnID             string
	TurnUsage          TokenUsage
	BaselineUsage      TokenUsage
	LastUsage          TokenUsage
	TotalUsage         TokenUsage
	ModelContextWindow int64
	Source             string
}

// Record is one decoded rollout line: the envelope, with the payload left as
// raw JSON for the Parse* helpers below.
type Record struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	// Line is the record's 1-based line in the rollout. A rollout is only
	// ever appended to, so it stays the same across rereads and can key a
	// record that carries no id of its own.
	Line int `json:"-"`
}

// ScanOptions bounds one rollout scan.
type ScanOptions struct {
	// MaxLineBytes caps a single line. Zero uses DefaultMaxLineBytes.
	MaxLineBytes int
	// MaxBytes caps the whole scan and fails past it. Zero means no cap, which
	// is what the importer needs to read a large rollout to the end.
	MaxBytes int64
	// SkipMalformedLines drops an undecodable line instead of failing. The
	// importer sets it: one torn line in a months-old rollout should cost that
	// line, not the session.
	SkipMalformedLines bool
	// SkipOversizedLines drops a line longer than MaxLineBytes and keeps
	// reading, instead of failing the scan. Both budgets set it: a rollout
	// with one large tool result or pasted screenshot should still yield every
	// other turn. Skipping does not spend budget that failing would save, since
	// the scanner drains the whole line before it knows the line is too long
	// and MaxBytes counts those bytes either way.
	SkipOversizedLines bool
}

// LiveScanOptions is the budget for the live hook, which runs inside an agent's
// stop handler. Malformed lines are skipped: the hook reads a rollout the
// running Codex process is still appending to, so a half-written final line is
// ordinary and must cost that line rather than the whole scan. Oversized lines
// are skipped too: every Stop rereads the rollout from the start, so failing on
// one line would cost that turn and every later turn in the session their
// usage. MaxBytes bounds the time either way.
func LiveScanOptions() ScanOptions {
	return ScanOptions{
		MaxLineBytes:       liveMaxLineBytes,
		MaxBytes:           liveMaxTranscriptBytes,
		SkipMalformedLines: true,
		SkipOversizedLines: true,
	}
}

// ImportScanOptions is the budget for the history importer. It sets no total
// cap: an import is expected to read a whole rollout, and rollouts of several
// hundred megabytes exist.
func ImportScanOptions() ScanOptions {
	return ScanOptions{SkipMalformedLines: true, SkipOversizedLines: true}
}

// ScanRecords decodes path one line at a time and calls visit for each record.
// visit returning true stops the scan. Nothing is buffered beyond the current
// line, so a caller can stream a rollout of any size.
func ScanRecords(path string, opts ScanOptions, visit func(Record) (bool, error)) error {
	return scanRecords(path, opts, visit, nil)
}

// scanRecords is ScanRecords with a hook for skipped lines: when
// SkipOversizedLines drops a line, skipped gets its line number and first
// oversizedPrefixBytes and can stop the scan like visit.
func scanRecords(path string, opts ScanOptions, visit func(Record) (bool, error), skipped func(line int, prefix []byte) (bool, error)) error {
	_, err := scanRecordsFrom(context.Background(), path, ScanPosition{}, opts, false, visit, skipped)
	return err
}

// ScanPosition is a point in a rollout: the bytes and lines before it.
type ScanPosition struct {
	Offset int64 `json:"offset,omitempty"`
	Line   int   `json:"line,omitempty"`
	// AtEnd means the scan reached the last complete line without
	// exhausting its budget, even if another line is being written.
	AtEnd bool `json:"-"`
}

// scanRecordsFrom is scanRecords starting at from, returning where it
// stopped. resumable is for a caller that reads a growing rollout a piece at
// a time: the scan stops before an unterminated last line, which the writer
// is still appending, and stops after MaxBytes instead of failing, so the next
// call carries on from the returned position.
func scanRecordsFrom(ctx context.Context, path string, from ScanPosition, opts ScanOptions, resumable bool, visit func(Record) (bool, error), skipped func(line int, prefix []byte) (bool, error)) (ScanPosition, error) {
	maxLine := opts.MaxLineBytes
	if maxLine <= 0 {
		maxLine = DefaultMaxLineBytes
	}
	f, err := os.Open(path)
	if err != nil {
		return from, err
	}
	defer func() { _ = f.Close() }()
	if from.Offset > 0 {
		if _, err := f.Seek(from.Offset, io.SeekStart); err != nil {
			return from, fmt.Errorf("codexlog: seek: %w", err)
		}
	}

	r := bufio.NewReaderSize(f, 64*1024)
	pos := from
	pos.AtEnd = false
	var read int64
	for {
		line, consumed, tooLong, terminated, err := readLine(ctx, r, maxLine)
		if errors.Is(err, io.EOF) || (err == nil && resumable && !terminated) {
			pos.AtEnd = ctx.Err() == nil
			break
		}
		if err != nil {
			return pos, fmt.Errorf("codexlog: scan: %w", err)
		}
		read += consumed
		if !resumable && opts.MaxBytes > 0 && read > opts.MaxBytes {
			return pos, fmt.Errorf("codexlog: transcript byte budget exceeded")
		}
		pos.Offset += consumed
		pos.Line++
		done, err := scanLine(pos.Line, line, tooLong, maxLine, opts, visit, skipped)
		if err != nil || done {
			return pos, err
		}
		if resumable && opts.MaxBytes > 0 && read >= opts.MaxBytes {
			break
		}
	}
	return pos, nil
}

// scanLine decodes one line and hands it to visit, or its prefix to skipped
// when it is too long.
func scanLine(lineNo int, line []byte, tooLong bool, maxLine int, opts ScanOptions, visit func(Record) (bool, error), skipped func(line int, prefix []byte) (bool, error)) (bool, error) {
	if tooLong {
		if !opts.SkipOversizedLines {
			return false, fmt.Errorf("codexlog: line %d: exceeds %d bytes", lineNo, maxLine)
		}
		if skipped == nil {
			return false, nil
		}
		return skipped(lineNo, line)
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return false, nil
	}
	var rec Record
	if err := json.Unmarshal(line, &rec); err != nil {
		if opts.SkipMalformedLines {
			return false, nil
		}
		return false, fmt.Errorf("codexlog: line %d: %w", lineNo, err)
	}
	rec.Line = lineNo
	return visit(rec)
}

// readLine returns the next line without its trailing newline, and the bytes
// consumed including the newline. A line longer than max is discarded as it
// streams past, never buffered past its first oversizedPrefixBytes, and
// reported through tooLong with that prefix as line, so one oversized line
// costs itself and nothing after it. This is the behavior bufio.Scanner
// cannot give: its ErrTooLong is terminal and abandons the rest of the file.
// terminated reports whether the line ended in a newline. io.EOF is returned
// when nothing remains or the scan deadline has expired.
func readLine(ctx context.Context, r *bufio.Reader, max int) (line []byte, consumed int64, tooLong, terminated bool, err error) {
	var buf []byte
	for {
		// A single replacement history can span many buffers. On timeout
		// leave the whole unfinished line for the next resumable scan.
		if ctx.Err() != nil {
			return nil, 0, false, false, io.EOF
		}
		chunk, rerr := r.ReadSlice('\n')
		consumed += int64(len(chunk))
		if !tooLong {
			if len(buf)+len(chunk) > max {
				tooLong = true
				if room := oversizedPrefixBytes - len(buf); room > 0 {
					buf = append(buf, chunk[:min(len(chunk), room)]...)
				}
				buf = buf[:min(len(buf), oversizedPrefixBytes)]
			} else {
				buf = append(buf, chunk...)
			}
		}
		if rerr == nil {
			terminated = true
			break
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			if consumed == 0 {
				return nil, 0, false, false, io.EOF
			}
			break
		}
		return nil, consumed, tooLong, false, rerr
	}
	line = bytes.TrimSuffix(buf, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	return line, consumed, tooLong, terminated, nil
}

// ReadSessionMeta returns the session_meta record of a rollout. opts bounds the
// scan: the live hook passes [LiveScanOptions], the importer
// [ImportScanOptions], which is what lets it read a rollout past the live cap.
func ReadSessionMeta(path string, opts ScanOptions) (SessionMeta, bool, error) {
	var found SessionMeta
	ok := false
	err := ScanRecords(path, opts, func(rec Record) (bool, error) {
		if rec.Type != "session_meta" {
			return false, nil
		}
		meta, metaOK := ParseSessionMeta(rec.Payload)
		if !metaOK {
			return true, nil
		}
		found = meta
		ok = true
		return true, nil
	})
	return found, ok, err
}

// ResolveSpawnLink finds the turn in a parent rollout that spawned one child
// session. opts bounds the scan; see [ReadSessionMeta].
func ResolveSpawnLink(parentTranscriptPath, childSessionID string, opts ScanOptions, generationID func(sessionID, turnID string) string) (SpawnLink, bool, error) {
	var (
		parentSessionID string
		latestTurnID    string
		calls           = map[string]string{}
		found           SpawnLink
		ok              bool
	)

	err := ScanRecords(parentTranscriptPath, opts, func(rec Record) (bool, error) {
		switch rec.Type {
		case "session_meta":
			// A fork writes its own session_meta before the copied source history.
			if parentSessionID != "" {
				return false, nil
			}
			if meta, metaOK := ParseSessionMeta(rec.Payload); metaOK && meta.SessionID != "" {
				parentSessionID = meta.SessionID
			}
		case "turn_context":
			if turnID := ParseTurnContext(rec.Payload).TurnID; turnID != "" {
				latestTurnID = turnID
			}
		case "response_item":
			item, itemOK := ParseResponseItem(rec.Payload)
			if !itemOK {
				return false, nil
			}
			switch item.Type {
			case "function_call":
				if item.Name == "spawn_agent" && item.CallID != "" {
					calls[item.CallID] = latestTurnID
				}
			case "function_call_output":
				parentTurnID, callOK := calls[item.CallID]
				if !callOK || parentTurnID == "" {
					return false, nil
				}
				agentID, nickname := ParseSpawnOutput(item.Output)
				if agentID == "" || agentID != childSessionID {
					return false, nil
				}
				found = SpawnLink{
					ChildSessionID:  childSessionID,
					ParentSessionID: parentSessionID,
					ParentTurnID:    parentTurnID,
					SpawnCallID:     item.CallID,
					AgentNickname:   nickname,
				}
				if found.ParentSessionID != "" && generationID != nil {
					found.ParentGenerationID = generationID(found.ParentSessionID, found.ParentTurnID)
				}
				ok = true
				return true, nil
			}
		}
		return false, nil
	})
	return found, ok, err
}

// ReadTokenUsageForTurn recovers one turn's token usage from a rollout. opts
// bounds the scan; see [ReadSessionMeta].
func ReadTokenUsageForTurn(path, turnID string, opts ScanOptions) (TokenSnapshot, bool, error) {
	if path == "" || turnID == "" {
		return TokenSnapshot{}, false, nil
	}

	var (
		activeTurnID      string
		seenAnyTurn       bool
		targetStarted     bool
		targetIsFirstTurn bool
		targetModelActive bool
		haveBaseline      bool
		baseline          TokenUsage
		haveLastTotal     bool
		lastTotal         TokenUsage
		haveFinal         bool
		finalInfo         TokenUsageInfo
		unattributable    bool
	)

	visit := func(rec Record) (bool, error) {
		switch rec.Type {
		case "turn_context":
			nextTurnID := ParseTurnContext(rec.Payload).TurnID
			if nextTurnID == "" {
				return false, nil
			}
			if !seenAnyTurn {
				targetIsFirstTurn = nextTurnID == turnID
			}
			seenAnyTurn = true
			activeTurnID = nextTurnID
			if nextTurnID == turnID && !targetStarted {
				targetStarted = true
				targetModelActive = false
				if haveLastTotal {
					baseline = lastTotal
					haveBaseline = true
				}
			}
		case "response_item":
			if activeTurnID != turnID || !targetStarted {
				return false, nil
			}
			item, ok := ParseResponseItem(rec.Payload)
			if !ok {
				return false, nil
			}
			if IsModelActivity(item) {
				targetModelActive = true
			}
		case "event_msg":
			info, ok := ParseTokenUsageInfo(rec.Payload)
			if !ok {
				return false, nil
			}
			if activeTurnID == turnID && targetStarted {
				if !targetModelActive {
					baseline = info.TotalTokenUsage
					haveBaseline = true
					lastTotal = info.TotalTokenUsage
					haveLastTotal = true
					return false, nil
				}
				finalInfo = info
				haveFinal = true
			}
			lastTotal = info.TotalTokenUsage
			haveLastTotal = true
		}
		return false, nil
	}
	// A skipped line still moves the turn state, as far as its prefix shows:
	// a turn_context ends the target turn, and anything else inside it is
	// model activity. Once another turn is active, including one whose
	// turn_context was skipped, a line cannot be the target's baseline or
	// final count and is ignored. Before that, a skipped token_count, or a
	// line of unknown type, may have been either, so the turn gets no usage
	// rather than a wrong one.
	skipped := func(_ int, prefix []byte) (bool, error) {
		recordType, payloadType := oversizedLineTypes(prefix)
		switch {
		case recordType == "turn_context":
			seenAnyTurn = true
			activeTurnID = ""
		case targetStarted && activeTurnID != turnID:
		case recordType == "", recordType == "event_msg" && (payloadType == "" || payloadType == "token_count"):
			unattributable = true
			return true, nil
		case targetStarted:
			targetModelActive = true
		}
		return false, nil
	}
	if err := scanRecords(path, opts, visit, skipped); err != nil {
		return TokenSnapshot{}, false, err
	}
	if unattributable || !targetStarted || !haveFinal {
		return TokenSnapshot{}, false, nil
	}
	if !haveBaseline {
		if !targetIsFirstTurn {
			return TokenSnapshot{}, false, nil
		}
		baseline = TokenUsage{}
	}
	turnUsage, ok := SubtractUsage(finalInfo.TotalTokenUsage, baseline)
	if !ok || !HasPositiveUsage(turnUsage) {
		return TokenSnapshot{}, false, nil
	}
	return TokenSnapshot{
		TurnID:             turnID,
		TurnUsage:          turnUsage,
		BaselineUsage:      baseline,
		LastUsage:          finalInfo.LastTokenUsage,
		TotalUsage:         finalInfo.TotalTokenUsage,
		ModelContextWindow: finalInfo.ModelContextWindow,
		Source:             "turn_context_delta",
	}, true, nil
}

// oversizedLineTypes reads the envelope type and payload type from the start
// of a line too long to decode, walking keys until the prefix runs out. Either
// is empty when the prefix does not reach it.
func oversizedLineTypes(prefix []byte) (recordType, payloadType string) {
	dec := json.NewDecoder(bytes.NewReader(prefix))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "", ""
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return recordType, ""
		}
		switch key {
		case "type":
			if err := dec.Decode(&recordType); err != nil {
				return "", ""
			}
		case "payload":
			if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
				return recordType, ""
			}
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					break
				}
				if key == "type" {
					_ = dec.Decode(&payloadType)
					break
				}
				if err := dec.Decode(new(json.RawMessage)); err != nil {
					break
				}
			}
			return recordType, payloadType
		default:
			if err := dec.Decode(new(json.RawMessage)); err != nil {
				return recordType, ""
			}
		}
	}
	return recordType, payloadType
}

// ParseSessionMeta decodes a session_meta payload. Codex has moved these
// fields around across releases, so each one is read from every spelling it
// has used.
func ParseSessionMeta(raw json.RawMessage) (SessionMeta, bool) {
	var p struct {
		ID              string          `json:"id"`
		SessionID       string          `json:"session_id"`
		Cwd             string          `json:"cwd"`
		ThreadSource    string          `json:"thread_source"`
		ParentSessionID string          `json:"parent_session_id"`
		ParentThreadID  string          `json:"parent_thread_id"`
		AgentRole       string          `json:"agent_role"`
		AgentNickname   string          `json:"agent_nickname"`
		AgentDepth      int             `json:"agent_depth"`
		Depth           int             `json:"depth"`
		Originator      string          `json:"originator"`
		ForkedFromID    string          `json:"forked_from_id"`
		Source          json.RawMessage `json:"source"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return SessionMeta{}, false
	}
	meta := SessionMeta{
		SessionID:       firstNonEmpty(p.ID, p.SessionID),
		Cwd:             p.Cwd,
		ThreadSource:    p.ThreadSource,
		ParentSessionID: firstNonEmpty(p.ParentSessionID, p.ParentThreadID),
		AgentRole:       p.AgentRole,
		AgentNickname:   p.AgentNickname,
		AgentDepth:      firstNonZero(p.AgentDepth, p.Depth),
		Originator:      p.Originator,
		ForkedFromID:    p.ForkedFromID,
	}
	var source struct {
		Subagent struct {
			ThreadSpawn struct {
				ParentThreadID string `json:"parent_thread_id"`
				Depth          int    `json:"depth"`
				AgentNickname  string `json:"agent_nickname"`
				AgentRole      string `json:"agent_role"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	// Other source variants must not discard outer metadata or add partial linkage.
	if err := json.Unmarshal(p.Source, &source); err == nil {
		spawn := source.Subagent.ThreadSpawn
		meta.ParentSessionID = firstNonEmpty(meta.ParentSessionID, spawn.ParentThreadID)
		meta.AgentRole = firstNonEmpty(meta.AgentRole, spawn.AgentRole)
		meta.AgentNickname = firstNonEmpty(meta.AgentNickname, spawn.AgentNickname)
		meta.AgentDepth = firstNonZero(meta.AgentDepth, spawn.Depth)
	}
	if meta.ThreadSource == "" && meta.ParentSessionID != "" {
		meta.ThreadSource = "subagent"
	}
	return meta, meta.SessionID != "" || meta.ParentSessionID != "" || meta.ThreadSource != ""
}

// TurnContext is the decoded turn_context payload, which opens a turn.
type TurnContext struct {
	TurnID string `json:"turn_id"`
	Cwd    string `json:"cwd"`
	Model  string `json:"model"`
}

// ParseTurnContext decodes a turn_context payload. A payload that does not
// decode yields the zero value, whose empty TurnID the caller treats as
// "no turn ID recorded".
func ParseTurnContext(raw json.RawMessage) TurnContext {
	var p TurnContext
	_ = json.Unmarshal(raw, &p)
	return p
}

// EventMsg is the decoded event_msg payload shared by the live hook and the
// importer. Only the fields both need are declared; ParseTokenUsageInfo reads
// the token_count body.
type EventMsg struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func ParseEventMsg(raw json.RawMessage) EventMsg {
	var p EventMsg
	_ = json.Unmarshal(raw, &p)
	return p
}

// CommandExecution is a shell command Codex finished, from an item_completed
// event_msg.
type CommandExecution struct {
	// Command is the script the shell ran: the argument after `-c` or `-lc`
	// when Codex wrapped it in a shell, else the words joined with spaces.
	Command string
	Output  string
}

// ParseCommandExecution decodes an item_completed event_msg payload for a
// completed CommandExecution item. ok is false for any other payload.
func ParseCommandExecution(raw json.RawMessage) (CommandExecution, bool) {
	var p struct {
		Type string `json:"type"`
		Item struct {
			Type             string   `json:"type"`
			Command          []string `json:"command"`
			Status           string   `json:"status"`
			AggregatedOutput string   `json:"aggregated_output"`
		} `json:"item"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Type != "item_completed" || p.Item.Type != "CommandExecution" || p.Item.Status != "completed" {
		return CommandExecution{}, false
	}
	return CommandExecution{Command: shellScript(p.Item.Command), Output: p.Item.AggregatedOutput}, true
}

// shellScript is the script in a command like ["/bin/zsh", "-lc", "git push"].
func shellScript(words []string) string {
	if len(words) == 3 && (words[1] == "-c" || words[1] == "-lc") {
		return words[2]
	}
	return strings.Join(words, " ")
}

// ParseTokenUsageInfo decodes a token_count event_msg payload. ok is false for
// any other event.
func ParseTokenUsageInfo(raw json.RawMessage) (TokenUsageInfo, bool) {
	var p struct {
		Type string          `json:"type"`
		Info *TokenUsageInfo `json:"info"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return TokenUsageInfo{}, false
	}
	if p.Type != "token_count" || p.Info == nil {
		return TokenUsageInfo{}, false
	}
	return *p.Info, true
}

// SubtractUsage returns final minus baseline. Codex reports cumulative session
// totals, so a turn's own usage is the difference between two snapshots. ok is
// false when any component would go negative, which means the two snapshots do
// not belong to the same run.
func SubtractUsage(final, baseline TokenUsage) (TokenUsage, bool) {
	out := TokenUsage{
		InputTokens:           final.InputTokens - baseline.InputTokens,
		CachedInputTokens:     final.CachedInputTokens - baseline.CachedInputTokens,
		OutputTokens:          final.OutputTokens - baseline.OutputTokens,
		ReasoningOutputTokens: final.ReasoningOutputTokens - baseline.ReasoningOutputTokens,
		TotalTokens:           final.TotalTokens - baseline.TotalTokens,
	}
	if out.InputTokens < 0 ||
		out.CachedInputTokens < 0 ||
		out.OutputTokens < 0 ||
		out.ReasoningOutputTokens < 0 ||
		out.TotalTokens < 0 {
		return TokenUsage{}, false
	}
	return out, true
}

// HasPositiveUsage reports whether any token count is above zero.
func HasPositiveUsage(u TokenUsage) bool {
	return u.InputTokens > 0 ||
		u.CachedInputTokens > 0 ||
		u.OutputTokens > 0 ||
		u.ReasoningOutputTokens > 0 ||
		u.TotalTokens > 0
}

// ResponseItem is the decoded response_item payload: one model output, tool
// call, tool result, or reasoning block.
type ResponseItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Name      string          `json:"name"`
	CallID    string          `json:"call_id"`
	Arguments json.RawMessage `json:"arguments"`
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
	Content   json.RawMessage `json:"content"`
	// Raw is the undecoded payload. A local_shell_call keeps its command in a
	// shape that has changed across Codex releases, so the importer falls back
	// to the raw payload for it.
	Raw json.RawMessage `json:"-"`
}

// IsModelActivity reports whether an item is evidence the model ran, which is
// what separates a real turn from a bookkeeping segment.
func IsModelActivity(item ResponseItem) bool {
	switch item.Type {
	case "reasoning", "function_call", "custom_tool_call", "local_shell_call":
		return true
	case "message":
		return item.Role == "assistant"
	default:
		return false
	}
}

// ParseResponseItem decodes a response_item payload, accepting both the flat
// shape and the {"item": {...}} wrapper Codex has used.
func ParseResponseItem(raw json.RawMessage) (ResponseItem, bool) {
	var item ResponseItem
	if err := json.Unmarshal(raw, &item); err == nil && item.Type != "" {
		item.Raw = raw
		return item, true
	}
	var wrapped struct {
		Item ResponseItem `json:"item"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Item.Type != "" {
		wrapped.Item.Raw = raw
		return wrapped.Item, true
	}
	return ResponseItem{Raw: raw}, false
}

// MessageText flattens a message content field, which Codex writes either as a
// plain string or as an array of typed text parts.
func MessageText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part.Type {
		case "input_text", "output_text", "text":
			if part.Text != "" {
				out = append(out, part.Text)
			}
		}
	}
	return strings.Join(out, "\n")
}

// ParseSpawnOutput reads the child session ID and nickname out of a
// spawn_agent tool result, which is how a parent rollout names the subagent it
// started.
func ParseSpawnOutput(raw json.RawMessage) (agentID, nickname string) {
	if len(raw) == 0 {
		return "", ""
	}
	payload := raw
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		payload = []byte(asString)
	}
	var out struct {
		AgentID   string `json:"agent_id"`
		SessionID string `json:"session_id"`
		ThreadID  string `json:"thread_id"`
		Nickname  string `json:"nickname"`
	}
	if err := json.Unmarshal(payload, &out); err != nil {
		return "", ""
	}
	return firstNonEmpty(out.AgentID, out.SessionID, out.ThreadID), out.Nickname
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func firstNonZero(values ...int) int {
	for _, value := range values {
		if value != 0 {
			return value
		}
	}
	return 0
}
