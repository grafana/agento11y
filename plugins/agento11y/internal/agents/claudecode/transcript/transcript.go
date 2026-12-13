package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
)

// Line represents a single JSONL line from a Claude Code transcript.
type Line struct {
	Type        string          `json:"type"`
	UUID        string          `json:"uuid"`
	ParentUUID  string          `json:"parentUuid"`
	Timestamp   string          `json:"timestamp"`
	SessionID   string          `json:"sessionId"`
	Version     string          `json:"version"`
	GitBranch   string          `json:"gitBranch"`
	CWD         string          `json:"cwd"`
	Entrypoint  string          `json:"entrypoint"`
	RequestID   string          `json:"requestId"`
	IsSidechain bool            `json:"isSidechain"`
	Message     json.RawMessage `json:"message"`

	// AgentID identifies the subagent that produced a sidechain line. Claude
	// Code names the subagent's own transcript file after it
	// (subagents/agent-<agentId>.jsonl); the history importer matches a
	// subagent transcript to its parent from that filename rather than from
	// this field.
	AgentID string `json:"agentId"`
	// AttributionAgent is the subagent type a sidechain line ran under, for
	// example "general-purpose". The mapper appends it to the agent name so a
	// subagent turn is distinguishable from a main-thread one.
	AttributionAgent string `json:"attributionAgent"`
	// AttributionSkill is the skill Claude Code attributes an assistant line
	// to. It confirms that a slash command the user typed ran as a skill.
	AttributionSkill string `json:"attributionSkill"`
	// IsMeta marks a user line Claude Code wrote itself rather than one the
	// user typed: the caveat in front of a local command such as /model, or
	// the expanded body of a slash command or skill.
	IsMeta bool `json:"isMeta"`
	// AITitle and CustomTitle are set on Claude Code's "ai-title" and
	// "custom-title" lines, which ReadWithTitles returns as Titles rather than
	// as lines.
	AITitle     string `json:"aiTitle"`
	CustomTitle string `json:"customTitle"`
	// ToolUseResult is the part of a tool result line's toolUseResult that
	// the mapper reads.
	ToolUseResult ToolUseResult `json:"toolUseResult,omitzero"`
	// Subtype names the kind of a "system" line. The reader keeps only
	// "compact_boundary", and only as a Titles side record.
	Subtype string `json:"subtype"`
	// CompactMetadata is set on a compact_boundary line.
	CompactMetadata *CompactMetadata `json:"compactMetadata,omitempty"`
	// IsCompactSummary marks the user line Claude Code writes after a
	// compaction: the summary the model continues from. The user did not type
	// it, so the mapper must not export it as a prompt.
	IsCompactSummary bool `json:"isCompactSummary"`

	// StartOffset and EndOffset bound this record in the transcript file,
	// including its line ending. Readers set them; JSON does not carry them.
	StartOffset int64 `json:"-"`
	EndOffset   int64 `json:"-"`
	// LegacyGroups is how many pre-merge assistant generations this line
	// represents. Coalesce sets it; 1 is a normal turn, 2+ means fragments of
	// one message were merged across a tool_result. History import uses it so
	// a merged turn keeps its first part's TurnIndex.
	LegacyGroups int `json:"-"`
	// AssistantSources preserves raw scope and source ranges through coalescing.
	// It is transient; persisted tool state never includes these messages.
	AssistantSources []Line `json:"-"`
}

// ToolUseResult holds what the mapper reads from a tool result line's
// toolUseResult. Claude Code writes an object there for most tools and a
// plain string for some errors, so anything but an object decodes to the zero
// value instead of failing the line.
type ToolUseResult struct {
	// BackgroundTaskID is set when a Bash call ran in the background, whether
	// it asked to or Claude Code moved it there once it ran long. The result
	// then arrives before the command has finished.
	BackgroundTaskID string `json:"backgroundTaskId,omitempty"`
}

// UnmarshalJSON decodes an object and ignores any other JSON value.
func (r *ToolUseResult) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	var v struct {
		BackgroundTaskID string `json:"backgroundTaskId"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	r.BackgroundTaskID = v.BackgroundTaskID
	return nil
}

// CompactMetadata is what Claude Code records about one context compaction.
type CompactMetadata struct {
	// Trigger is "manual" for /compact and "auto" when Claude Code compacted
	// because the context was nearly full.
	Trigger string `json:"trigger"`
	// PreTokens and PostTokens are Claude Code's own count of the context
	// before and after the compaction, not the compaction call's usage.
	PreTokens  int64 `json:"preTokens"`
	PostTokens int64 `json:"postTokens"`
	DurationMs int64 `json:"durationMs"`
	// Precomputed is true when Claude Code prepared the summary in the
	// background before the context filled up.
	Precomputed *bool `json:"precomputed,omitempty"`
}

// Compaction is one compact_boundary line and the summary that follows it.
type Compaction struct {
	Boundary Line
	// Summary is the text of the isCompactSummary user line written right
	// after the boundary, empty when that line was not in the read range.
	Summary string
}

// AssistantMessage is the decoded message for type="assistant" lines.
type AssistantMessage struct {
	Model      string         `json:"model"`
	ID         string         `json:"id"`
	Content    []ContentBlock `json:"content"`
	StopReason string         `json:"stop_reason"`
	Usage      Usage          `json:"usage"`
}

// ContentBlock is a single block within an assistant message.
type ContentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// Thinking holds the reasoning text of a "thinking" block, which Claude
	// Code writes under its own key rather than under "text". It can be empty
	// when the model returned no visible reasoning.
	Thinking string `json:"thinking,omitempty"`
}

// Usage tracks token consumption for an assistant message.
type Usage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

// UserMessage is the decoded message for type="user" lines.
// Content can be a string or []UserContentBlock; use ParseUserContent.
type UserMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// UserContentBlock is a typed block within a user message array content.
// RawContent can be a plain string or an array of content blocks
// (e.g. [{"type":"text","text":"..."}]) depending on the tool.
type UserContentBlock struct {
	Type       string          `json:"type"`
	ToolUseID  string          `json:"tool_use_id,omitempty"`
	RawContent json.RawMessage `json:"content,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
	Text       string          `json:"text,omitempty"`
}

// Content returns the tool result content as a string, handling both
// plain string and array-of-blocks formats from Claude Code transcripts.
func (b *UserContentBlock) Content() string {
	if len(b.RawContent) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(b.RawContent, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(b.RawContent, &blocks); err == nil {
		var parts []string
		for _, bl := range blocks {
			if bl.Text != "" {
				parts = append(parts, bl.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return string(b.RawContent)
}

// ParseUserContent parses the polymorphic Content field of a UserMessage.
// Returns the text prompt if content is a string, or the parsed blocks if it's an array.
func ParseUserContent(raw json.RawMessage) (text string, blocks []UserContentBlock, err error) {
	if err = json.Unmarshal(raw, &text); err == nil {
		return text, nil, nil
	}
	err = json.Unmarshal(raw, &blocks)
	return "", blocks, err
}

// maxLineBytes bounds one transcript line. Tool results can be large, so this
// is generous. A line past it is skipped like an unparseable one and reading
// continues, so one oversized line never costs the rest of the file. A var so
// tests can lower it.
var maxLineBytes = 10 * 1024 * 1024

// Titles holds the newest title records Claude Code wrote in a read range.
type Titles struct {
	// AI is the title Claude Code generates for the session (an "ai-title"
	// line). Claude Code writes it once the session has something to
	// summarise, before or after the first answer, and rewrites it as the
	// session goes on. A session of one trivial prompt may never get one.
	AI string
	// Custom is the name the user gave the session, with /rename or in the
	// IDE (a "custom-title" line).
	Custom string
	// Compactions are the context compactions in the read range, in file
	// order. They travel here rather than as lines because a boundary is not a
	// turn: as a line it could sit at the tail of a read, where the Stop
	// settle logic would wait on it, and every coalescing rule would have to
	// learn to step over it. The mapper places each one between the turns by
	// its file offset.
	Compactions []Compaction
}

// note records the title an "ai-title" or "custom-title" line carries and
// the compact_boundary system lines, and ignores every other kind. An empty
// title changes nothing.
func (t *Titles) note(line Line) {
	switch line.Type {
	case "system":
		if line.Subtype == "compact_boundary" {
			// A boundary without metadata is still a compaction; it just
			// carries no trigger or sizes.
			if line.CompactMetadata == nil {
				line.CompactMetadata = &CompactMetadata{}
			}
			t.Compactions = append(t.Compactions, Compaction{Boundary: line})
		}
	case "ai-title":
		if v := strings.TrimSpace(line.AITitle); v != "" {
			t.AI = v
		}
	case "custom-title":
		if v := strings.TrimSpace(line.CustomTitle); v != "" {
			t.Custom = v
		}
	}
}

// noteSummary attaches a compact summary line's text to the newest
// compaction that has none yet. Claude Code writes the summary as the line
// right after its boundary, so both always land in the same read.
func (t *Titles) noteSummary(line Line) {
	if len(t.Compactions) == 0 {
		return
	}
	last := &t.Compactions[len(t.Compactions)-1]
	if last.Summary != "" || line.StartOffset < last.Boundary.EndOffset {
		return
	}
	var msg UserMessage
	if json.Unmarshal(line.Message, &msg) != nil {
		return
	}
	text, blocks, err := ParseUserContent(msg.Content)
	if err != nil {
		return
	}
	if text == "" {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		text = strings.Join(parts, "\n")
	}
	last.Summary = text
}

// Read reads JSONL lines from path starting at the given byte offset.
// Returns parsed lines, the new byte offset, and any I/O error.
// Lines other than user and assistant turns, unparseable lines, and lines
// longer than maxLineBytes are skipped; the returned offset always advances
// past them.
func Read(path string, offset int64) ([]Line, int64, error) {
	lines, pos, _, err := ReadWithTitles(path, offset)
	return lines, pos, err
}

// ReadWithTitles is Read that also returns the newest title records in the
// range. The title records are not returned as lines, for the same reason no
// other non-turn line is.
func ReadWithTitles(path string, offset int64) ([]Line, int64, Titles, error) {
	return readWithTitles(path, offset, false)
}

// ReadComplete is Read for a growing transcript. An unterminated final record
// stays unread, even when it is invalid or oversized, until its newline arrives.
func ReadComplete(path string, offset int64) ([]Line, int64, error) {
	lines, pos, _, err := ReadCompleteWithTitles(path, offset)
	return lines, pos, err
}

// ReadCompleteWithTitles is ReadComplete with the newest complete title records.
// An unterminated title does not change the returned titles or cursor.
func ReadCompleteWithTitles(path string, offset int64) ([]Line, int64, Titles, error) {
	return readWithTitles(path, offset, true)
}

func readWithTitles(path string, offset int64, completeOnly bool) ([]Line, int64, Titles, error) {
	var titles Titles
	f, err := os.Open(path)
	if err != nil {
		return nil, offset, titles, err
	}
	defer func() { _ = f.Close() }()

	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, offset, titles, err
		}
	}

	r := bufio.NewReaderSize(f, 64*1024)

	var lines []Line
	pos := offset

	for {
		data, consumed, tooLong, err := readLine(r, maxLineBytes, completeOnly)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return lines, pos, titles, err
		}
		start := pos
		pos += consumed
		if tooLong {
			continue
		}

		var line Line
		if err := json.Unmarshal(data, &line); err != nil {
			continue
		}

		// Only user and assistant lines carry turns. Claude Code writes many
		// other kinds (ai-title, system, atis-latch, mode, ...); keeping any of
		// them would let one sit at the tail of a read, where the Stop settle
		// read mistakes it for a turn still landing.
		line.StartOffset = start
		line.EndOffset = pos
		if line.Type != "user" && line.Type != "assistant" {
			titles.note(line)
			continue
		}

		if line.IsCompactSummary {
			titles.noteSummary(line)
		}
		lines = append(lines, line)
	}

	return lines, pos, titles, nil
}

// readLine returns the next line without its trailing newline, and the bytes
// consumed including the newline. A line longer than max is discarded as it
// streams past, never buffered, and reported through tooLong, so one oversized
// line costs itself and nothing after it. This is the behavior bufio.Scanner
// cannot give: its ErrTooLong is terminal and abandons the rest of the file.
// With completeOnly, io.EOF also leaves an unterminated final record unread.
// Otherwise, io.EOF is returned only when nothing remains.
func readLine(r *bufio.Reader, max int, completeOnly bool) (line []byte, consumed int64, tooLong bool, err error) {
	var buf []byte
	for {
		chunk, rerr := r.ReadSlice('\n')
		consumed += int64(len(chunk))
		if !tooLong {
			if len(buf)+len(chunk) > max {
				tooLong = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		if rerr == nil {
			break
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			if consumed == 0 || completeOnly {
				return nil, consumed, tooLong, io.EOF
			}
			break
		}
		return nil, consumed, tooLong, rerr
	}
	line = bytes.TrimSuffix(buf, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	return line, consumed, tooLong, nil
}

// TagText returns the trimmed text between <tag> and </tag> in s, or "" when s
// has no such element or it is not closed. Claude Code writes slash command
// records this way, for example <command-name>/review</command-name>.
func TagText(s, tag string) string {
	_, rest, ok := strings.Cut(s, "<"+tag+">")
	if !ok {
		return ""
	}
	inner, _, ok := strings.Cut(rest, "</"+tag+">")
	if !ok {
		return ""
	}
	return strings.TrimSpace(inner)
}
