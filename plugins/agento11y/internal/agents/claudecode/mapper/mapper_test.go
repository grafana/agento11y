package mapper

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
)

func makeAssistantLine(model string, tokens int64, content []transcript.ContentBlock, stopReason string) transcript.Line {
	msg := transcript.AssistantMessage{
		Model:      model,
		Content:    content,
		StopReason: stopReason,
		Usage:      transcript.Usage{InputTokens: 100, OutputTokens: tokens, CacheReadInputTokens: 50},
	}
	raw, _ := json.Marshal(msg)
	return transcript.Line{
		Type:      "assistant",
		SessionID: "sess-1",
		Timestamp: "2025-06-01T12:00:00Z",
		Version:   "1.0.0",
		GitBranch: "main",
		CWD:       "/projects/test",
		RequestID: "req-1",
		Message:   raw,
	}
}

func makeAssistantFragment(requestID string, tokens int64, content []transcript.ContentBlock, stopReason string) transcript.Line {
	msg := transcript.AssistantMessage{
		Model:      "claude-sonnet-4-20250514",
		Content:    content,
		StopReason: stopReason,
		Usage:      transcript.Usage{InputTokens: 100, OutputTokens: tokens, CacheReadInputTokens: 50},
	}
	raw, _ := json.Marshal(msg)
	return transcript.Line{
		Type:      "assistant",
		SessionID: "sess-1",
		Timestamp: "2025-06-01T12:00:00Z",
		Version:   "1.0.0",
		RequestID: requestID,
		EndOffset: 100, // placeholder
		Message:   raw,
	}
}

func makeUserLine(content string) transcript.Line {
	msg := transcript.UserMessage{Role: "user", Content: json.RawMessage(`"` + content + `"`)}
	raw, _ := json.Marshal(msg)
	return transcript.Line{
		Type:      "user",
		SessionID: "sess-1",
		Timestamp: "2025-06-01T11:59:00Z",
		EndOffset: 50,
		Message:   raw,
	}
}

func makeToolResultLine(toolUseID, content string) transcript.Line {
	return makeMultiToolResultLine(map[string]string{toolUseID: content})
}

func makeMultiToolResultLine(results map[string]string) transcript.Line {
	var blocks []transcript.UserContentBlock
	for id, content := range results {
		contentJSON, _ := json.Marshal(content)
		blocks = append(blocks, transcript.UserContentBlock{Type: "tool_result", ToolUseID: id, RawContent: contentJSON})
	}
	blocksJSON, _ := json.Marshal(blocks)
	msg := transcript.UserMessage{Role: "user", Content: blocksJSON}
	raw, _ := json.Marshal(msg)
	return transcript.Line{
		Type:      "user",
		SessionID: "sess-1",
		EndOffset: 100,
		Message:   raw,
	}
}

// atTime returns a copy of line stamped with ts, so timing tests can order
// lines without changing the shared fixture builders.
func atTime(line transcript.Line, ts string) transcript.Line {
	line.Timestamp = ts
	return line
}

// onSidechain marks a line as belonging to a subagent chain.
func onSidechain(line transcript.Line) transcript.Line {
	line.IsSidechain = true
	return line
}

// TestProcess_GenerationWindowFromPrecedingLine covers the derived generation
// start: the transcript has no request-start field, so the previous line on the
// same chain stands in for it, clamped because transcript timestamps are not
// strictly monotonic.
func TestProcess_GenerationWindowFromPrecedingLine(t *testing.T) {
	const (
		t0      = "2025-06-01T12:00:00Z"
		t0Plus1 = "2025-06-01T12:00:01Z"
		t0Plus2 = "2025-06-01T12:00:02Z"
		t0Plus3 = "2025-06-01T12:00:03Z"
	)
	reply := func(requestID, ts string) transcript.Line {
		return atTime(makeAssistantFragment(requestID, 40, []transcript.ContentBlock{
			{Type: "text", Text: "done"},
		}, "end_turn"), ts)
	}

	// window is the expected window of one produced generation, in order.
	type window struct {
		start     string
		duration  time.Duration
		sidechain bool
	}

	tests := []struct {
		name  string
		lines []transcript.Line
		want  []window
	}{
		{
			name: "assistant reply after tool result",
			lines: []transcript.Line{
				atTime(makeToolResultLine("tu_1", "ok"), t0),
				reply("req-a", t0Plus2),
			},
			want: []window{{start: t0, duration: 2 * time.Second}},
		},
		{
			name: "non-monotonic transcript clamps to completion",
			lines: []transcript.Line{
				atTime(makeUserLine("hello"), t0Plus1),
				reply("req-a", t0),
			},
			want: []window{{start: t0, duration: 0}},
		},
		{
			name:  "batch starts with an assistant line",
			lines: []transcript.Line{reply("req-a", t0)},
			want:  []window{{start: t0, duration: 0}},
		},
		{
			// The reason prevAt is keyed by chain: each reply must take the
			// timestamp of its own chain's previous line, not of the line that
			// happens to sit before it in the file.
			name: "interleaved chains keep separate cursors",
			lines: []transcript.Line{
				onSidechain(atTime(makeUserLine("spawn subagent work"), t0)),
				atTime(makeUserLine("unrelated main-chain prompt"), t0Plus1),
				onSidechain(reply("req-side", t0Plus2)),
				reply("req-main", t0Plus3),
			},
			want: []window{
				{start: t0, duration: 2 * time.Second, sidechain: true},
				{start: t0Plus1, duration: 2 * time.Second},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gens, _ := Process(tt.lines, &state.Session{}, Options{SessionID: "sess-1"}, nil)
			if len(gens) != len(tt.want) {
				t.Fatalf("got %d generations, want %d", len(gens), len(tt.want))
			}

			for i, want := range tt.want {
				wantStart, err := time.Parse(time.RFC3339, want.start)
				if err != nil {
					t.Fatal(err)
				}
				if !gens[i].StartedAt.Equal(wantStart) {
					t.Errorf("gen[%d].StartedAt = %v, want %v", i, gens[i].StartedAt, wantStart)
				}
				if got := gens[i].CompletedAt.Sub(gens[i].StartedAt); got != want.duration {
					t.Errorf("gen[%d] window = %v, want %v", i, got, want.duration)
				}
				if got := gens[i].Tags["subagent"] == "true"; got != want.sidechain {
					t.Errorf("gen[%d] subagent = %v, want %v", i, got, want.sidechain)
				}
			}
		})
	}
}

func TestProcessGenerationSources(t *testing.T) {
	reply := func(text string) transcript.Line {
		return makeAssistantLine("claude", 10, []transcript.ContentBlock{{Type: "text", Text: text}}, "end_turn")
	}
	spawn := func(id string) transcript.Line {
		return makeAssistantLine("claude", 10, []transcript.ContentBlock{{
			Type: "tool_use", ID: id, Name: "Agent", Input: json.RawMessage(`{"subagent_type":"explorer"}`),
		}}, "tool_use")
	}
	fragment := withAssistantMessageID(makeAssistantFragment("req-1", 2, []transcript.ContentBlock{{
		Type: "tool_use", ID: "read", Name: "Read", Input: json.RawMessage(`{}`),
	}}, ""), "msg-1")
	finalFragment := withAssistantMessageID(reply("fragment end"), "msg-1")
	tests := []struct {
		name     string
		lines    []transcript.Line
		coalesce bool
		wantGens int
		want     map[int]int
	}{
		{name: "empty", want: map[int]int{}},
		{
			name: "reused generation IDs", lines: []transcript.Line{reply("first"), makeToolResultLine("other", "ok"), reply("second")},
			wantGens: 2, want: map[int]int{0: 0, 1: 2},
		},
		{
			name: "sidechains with reused IDs", lines: []transcript.Line{reply("main"), onSidechain(reply("child")), reply("main again")},
			wantGens: 3, want: map[int]int{0: 0, 1: 1, 2: 2},
		},
		{
			name: "coalesced fragments", lines: []transcript.Line{fragment, makeToolResultLine("read", "result"), finalFragment},
			coalesce: true, wantGens: 1, want: map[int]int{0: 2},
		},
		{
			name: "sidechain fragments", lines: []transcript.Line{onSidechain(fragment), onSidechain(makeToolResultLine("read", "result")), onSidechain(finalFragment)},
			coalesce: true, wantGens: 1, want: map[int]int{0: 2},
		},
		{
			name: "synthetic positions remain gaps", lines: []transcript.Line{
				spawn("agent-1"), makeToolResultLine("agent-1", "summary one"), reply("between"),
				spawn("agent-2"), makeToolResultLine("agent-2", "summary two"), reply("after"),
			},
			wantGens: 6, want: map[int]int{0: 0, 2: 2, 3: 3, 5: 5},
		},
		{
			name: "skipped assistant lines do not consume positions", lines: []transcript.Line{
				{Type: "assistant", Message: json.RawMessage(`{invalid`)},
				makeAssistantLine("claude", 0, nil, "end_turn"), reply("real"),
			},
			wantGens: 1, want: map[int]int{0: 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i := range tt.lines {
				tt.lines[i].UUID = string(rune('a' + i))
				tt.lines[i].StartOffset = int64(i * 100)
				tt.lines[i].EndOffset = int64((i + 1) * 100)
			}
			lines := tt.lines
			if tt.coalesce {
				lines = CoalesceSession(lines)
			}
			sources := map[int]transcript.Line{}
			gens, results := Process(lines, &state.Session{}, Options{SessionID: "sess-1", GenerationSources: sources}, nil)
			if len(gens) != tt.wantGens || len(sources) != len(tt.want) {
				t.Fatalf("got %d generations and %d sources, want %d and %d", len(gens), len(sources), tt.wantGens, len(tt.want))
			}
			for pos, rawIndex := range tt.want {
				source, ok := sources[pos]
				if !ok {
					t.Fatalf("missing source at output position %d", pos)
				}
				want := tt.lines[rawIndex]
				if tt.coalesce {
					for _, line := range lines {
						if line.Type == "assistant" && line.UUID == want.UUID {
							want = line
						}
					}
				}
				if !reflect.DeepEqual(source, want) {
					t.Errorf("source[%d] = %+v, want %+v", pos, source, want)
				}
				if gens[pos].ID != generationID(source) {
					t.Errorf("source[%d] does not identify its generation", pos)
				}
			}
			if len(gens) > 1 && gens[0].ID != gens[len(gens)-1].ID {
				t.Fatal("fixture must reuse generation IDs to test position-based association")
			}
			withoutSources, withoutResults := Process(lines, &state.Session{}, Options{SessionID: "sess-1"}, nil)
			if !reflect.DeepEqual(gens, withoutSources) || !reflect.DeepEqual(results, withoutResults) {
				t.Fatal("source bookkeeping changed mapper output")
			}
		})
	}
}

func TestProcess_SinglePromptResponse(t *testing.T) {
	lines := []transcript.Line{
		makeUserLine("What is Go?"),
		makeAssistantLine("claude-sonnet-4-20250514", 50, []transcript.ContentBlock{
			{Type: "text", Text: "Go is a programming language."},
		}, "end_turn"),
	}

	st := &state.Session{}
	gens, _ := Process(lines, st, Options{SessionID: "sess-1"}, nil)

	if len(gens) != 1 {
		t.Fatalf("got %d generations, want 1", len(gens))
	}

	gen := gens[0]
	if gen.ConversationID != "sess-1" {
		t.Errorf("ConversationID = %q", gen.ConversationID)
	}
	if gen.Model.Provider != "anthropic" || gen.Model.Name != "claude-sonnet-4-20250514" {
		t.Errorf("Model = %+v", gen.Model)
	}
	if gen.ResponseID != "req-1" {
		t.Errorf("ResponseID = %q", gen.ResponseID)
	}
	if gen.ResponseModel != "claude-sonnet-4-20250514" {
		t.Errorf("ResponseModel = %q", gen.ResponseModel)
	}
	if gen.Usage.OutputTokens != 50 {
		t.Errorf("OutputTokens = %d", gen.Usage.OutputTokens)
	}
	// The fixture reports 100 uncached input tokens plus a 50-token cache read,
	// and the exported input count is inclusive of both cache buckets.
	if gen.Usage.InputTokens != 150 {
		t.Errorf("InputTokens = %d, want 150", gen.Usage.InputTokens)
	}
	if gen.Usage.CacheReadInputTokens != 50 {
		t.Errorf("CacheReadInputTokens = %d, want 50", gen.Usage.CacheReadInputTokens)
	}
	if gen.Usage.TotalTokens != 200 {
		t.Errorf("TotalTokens = %d, want 200", gen.Usage.TotalTokens)
	}
	if gen.Usage.InputSemantics != agento11y.TokenInputSemanticsInclusive {
		t.Errorf("InputSemantics = %q, want %q", gen.Usage.InputSemantics, agento11y.TokenInputSemanticsInclusive)
	}
	if gen.StopReason != "end_turn" {
		t.Errorf("StopReason = %q", gen.StopReason)
	}
	if gen.AgentName != "claude-code" {
		t.Errorf("AgentName = %q", gen.AgentName)
	}
	if gen.AgentVersion != "1.0.0" {
		t.Errorf("AgentVersion = %q", gen.AgentVersion)
	}
	if gen.Mode != agento11y.GenerationModeSync {
		t.Errorf("Mode = %q", gen.Mode)
	}
}

func TestProcess_SkippedLines(t *testing.T) {
	tests := []struct {
		name  string
		lines []transcript.Line
	}{
		{
			name: "zero output tokens",
			lines: []transcript.Line{
				makeAssistantLine("claude-sonnet-4-20250514", 0, []transcript.ContentBlock{}, "end_turn"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &state.Session{}
			gens, _ := Process(tt.lines, st, Options{SessionID: "sess-1"}, nil)
			if len(gens) != 0 {
				t.Errorf("got %d generations, want 0", len(gens))
			}
		})
	}
}

func TestProcess_SubagentTag(t *testing.T) {
	line := makeAssistantLine("claude-sonnet-4-20250514", 50, []transcript.ContentBlock{
		{Type: "text", Text: "subagent response"},
	}, "end_turn")
	line.IsSidechain = true

	st := &state.Session{}
	gens, _ := Process([]transcript.Line{line}, st, Options{SessionID: "sess-1"}, nil)

	if len(gens) != 1 {
		t.Fatalf("got %d generations, want 1 (sidechain should not be skipped)", len(gens))
	}
	if gens[0].Tags["subagent"] != "true" {
		t.Errorf("missing subagent tag, tags = %v", gens[0].Tags)
	}
}

func TestProcess_ContentModes(t *testing.T) {
	lines := []transcript.Line{
		makeUserLine("explain concurrency"),
		makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
			{Type: "text", Text: "Concurrency is..."},
		}, "end_turn"),
	}

	tests := []struct {
		name       string
		redactor   *redact.Redactor
		wantOutput string
	}{
		{"without redactor", nil, "Concurrency is..."},
		{"with redactor", redact.New(), "Concurrency is..."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &state.Session{}
			gens, _ := Process(lines, st, Options{SessionID: "sess-1"}, tt.redactor)
			if len(gens) != 1 {
				t.Fatal("expected 1 generation")
			}
			if gens[0].Input == nil {
				t.Error("expected Input to be present")
			}
			if gens[0].Output == nil {
				t.Fatal("expected Output to be present")
			}
			if gens[0].Output[0].Parts[0].Text != tt.wantOutput {
				t.Errorf("Output text = %q, want %q", gens[0].Output[0].Parts[0].Text, tt.wantOutput)
			}
		})
	}
}

func TestProcess_ConversationTitle(t *testing.T) {
	tests := []struct {
		name          string
		state         state.Session
		lines         []transcript.Line
		wantTitle     string
		wantConvTitle string
		wantGenCnt    int
	}{
		{
			name:  "title from first prompt",
			state: state.Session{},
			lines: []transcript.Line{
				makeUserLine("fix the auth bug"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "text", Text: "ok"},
				}, "end_turn"),
				makeUserLine("also update the tests"),
				makeAssistantLine("claude-sonnet-4-20250514", 20, []transcript.ContentBlock{
					{Type: "text", Text: "done"},
				}, "end_turn"),
			},
			wantTitle:     "fix the auth bug",
			wantConvTitle: "fix the auth bug",
			wantGenCnt:    2,
		},
		{
			name:  "preserves existing title",
			state: state.Session{Title: "old title"},
			lines: []transcript.Line{
				makeUserLine("new prompt"),
				makeAssistantLine("claude-sonnet-4-20250514", 10, []transcript.ContentBlock{
					{Type: "text", Text: "ok"},
				}, "end_turn"),
			},
			wantTitle:     "old title",
			wantConvTitle: "old title",
			wantGenCnt:    1,
		},
		{
			name:  "falls back to session ID without user lines",
			state: state.Session{},
			lines: []transcript.Line{
				makeAssistantLine("claude-sonnet-4-20250514", 10, []transcript.ContentBlock{
					{Type: "text", Text: "hi"},
				}, "end_turn"),
			},
			wantTitle:     "",
			wantConvTitle: "sess-1",
			wantGenCnt:    1,
		},
		{
			name:  "truncates long prompt to 100 chars",
			state: state.Session{},
			lines: []transcript.Line{
				makeUserLine(strings.Repeat("a", 200)),
				makeAssistantLine("claude-sonnet-4-20250514", 10, []transcript.ContentBlock{
					{Type: "text", Text: "ok"},
				}, "end_turn"),
			},
			wantTitle:     strings.Repeat("a", 200),
			wantConvTitle: strings.Repeat("a", 100),
			wantGenCnt:    1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := tt.state
			gens, _ := Process(tt.lines, &st, Options{SessionID: "sess-1"}, nil)

			if st.Title != tt.wantTitle {
				t.Errorf("state.Title = %q, want %q", st.Title, tt.wantTitle)
			}
			if len(gens) != tt.wantGenCnt {
				t.Fatalf("got %d generations, want %d", len(gens), tt.wantGenCnt)
			}
			for i, gen := range gens {
				if gen.ConversationTitle != tt.wantConvTitle {
					t.Errorf("gen[%d].ConversationTitle = %q, want %q", i, gen.ConversationTitle, tt.wantConvTitle)
				}
			}
		})
	}
}

// A metadata_only export drops the title, so Process does not redact a prompt
// for it. The session state still records the title.
func TestProcess_TitleDroppedTitlesWithTheSessionID(t *testing.T) {
	st := state.Session{}
	lines := []transcript.Line{
		makeUserLine("fix the auth bug"),
		makeAssistantLine("claude-sonnet-4-20250514", 10, []transcript.ContentBlock{
			{Type: "text", Text: "ok"},
		}, "end_turn"),
	}
	gens, _ := Process(lines, &st, Options{SessionID: "sess-1", TitleDropped: true}, nil)
	if len(gens) != 1 {
		t.Fatalf("got %d generations, want 1", len(gens))
	}
	if gens[0].ConversationTitle != "sess-1" {
		t.Errorf("ConversationTitle = %q, want the session ID", gens[0].ConversationTitle)
	}
	if st.Title != "fix the auth bug" {
		t.Errorf("state.Title = %q, want the first prompt", st.Title)
	}
}

func TestSlashCommandTitle(t *testing.T) {
	tests := []struct {
		name   string
		record string
		want   string
	}{
		{
			name:   "name and args",
			record: "<command-name>/model</command-name>\n            <command-message>model</command-message>\n            <command-args>opus</command-args>",
			want:   "/model opus",
		},
		{
			name:   "message before name, no args",
			record: "<command-message>doctor</command-message>\n<command-name>/doctor</command-name>",
			want:   "/doctor",
		},
		{
			// Regression: an unclosed tag returned the rest of the record, so
			// the sibling tags leaked into the title.
			name:   "name not closed",
			record: "<command-name>/foo\n<command-args>bar baz</command-args>",
			want:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := slashCommandTitle(tt.record); got != tt.want {
				t.Errorf("slashCommandTitle = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestProcess_ToolUses(t *testing.T) {
	lines := []transcript.Line{
		makeUserLine("read file.go"),
		makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
			{Type: "text", Text: "Let me read that."},
			{Type: "tool_use", ID: "tu_1", Name: "Read", Input: json.RawMessage(`{"path":"file.go"}`)},
		}, "tool_use"),
		makeToolResultLine("tu_1", "package main\nfunc main() {}"),
		makeAssistantLine("claude-sonnet-4-20250514", 40, []transcript.ContentBlock{
			{Type: "text", Text: "The file contains a main package."},
		}, "end_turn"),
	}

	st := &state.Session{}
	gens, _ := Process(lines, st, Options{SessionID: "sess-1"}, nil)

	if len(gens) != 2 {
		t.Fatalf("got %d generations, want 2", len(gens))
	}
	if len(gens[0].Tools) != 1 || gens[0].Tools[0].Name != "Read" {
		t.Errorf("gen[0].Tools = %+v", gens[0].Tools)
	}
}

func TestProcess_DeduplicatedTools(t *testing.T) {
	lines := []transcript.Line{
		makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
			{Type: "tool_use", ID: "tu_1", Name: "Read", Input: json.RawMessage(`{}`)},
			{Type: "tool_use", ID: "tu_2", Name: "Read", Input: json.RawMessage(`{}`)},
			{Type: "tool_use", ID: "tu_3", Name: "Write", Input: json.RawMessage(`{}`)},
		}, "tool_use"),
	}

	st := &state.Session{}
	gens, _ := Process(lines, st, Options{SessionID: "sess-1"}, nil)

	if len(gens[0].Tools) != 2 {
		t.Fatalf("got %d tools, want 2 (deduplicated)", len(gens[0].Tools))
	}
	if gens[0].Tools[0].Name != "Read" || gens[0].Tools[1].Name != "Write" {
		t.Errorf("tools = %v", gens[0].Tools)
	}
}

func TestProcess_ThinkingEnabled(t *testing.T) {
	lines := []transcript.Line{
		makeUserLine("think about this"),
		makeAssistantLine("claude-sonnet-4-20250514", 50, []transcript.ContentBlock{
			{Type: "thinking", Text: "Let me think..."},
			{Type: "text", Text: "Here's my answer."},
		}, "end_turn"),
	}

	st := &state.Session{}
	gens, _ := Process(lines, st, Options{SessionID: "sess-1"}, nil)

	if len(gens) != 1 {
		t.Fatal("expected 1 generation")
	}
	if gens[0].ThinkingEnabled == nil || *gens[0].ThinkingEnabled != true {
		t.Error("expected ThinkingEnabled to be true")
	}
}

func TestProcess_ThinkingText(t *testing.T) {
	long := strings.Repeat("x", maxThinkingLen+10)
	lines := []transcript.Line{
		makeUserLine("think about this"),
		makeAssistantLine("claude-sonnet-4-20250514", 50, []transcript.ContentBlock{
			{Type: "thinking", Thinking: "the token glc_abcdefghijklmnopqrstuvwx looks leaked"},
			{Type: "thinking", Thinking: "  "},
			{Type: "thinking", Thinking: long},
			{Type: "text", Text: "Here's my answer."},
		}, "end_turn"),
	}

	gens, _ := Process(lines, &state.Session{}, Options{SessionID: "sess-1"}, redact.New())
	if len(gens) != 1 || len(gens[0].Output) != 1 {
		t.Fatalf("got %d generations, want 1 with one output message", len(gens))
	}
	parts := gens[0].Output[0].Parts
	if len(parts) != 3 {
		t.Fatalf("got %d parts, want 2 thinking + text (empty block skipped)", len(parts))
	}
	if parts[0].Kind != agento11y.PartKindThinking || parts[0].Thinking != "the token [REDACTED:grafana-cloud-token] looks leaked" {
		t.Errorf("parts[0] = %+v, want redacted thinking text", parts[0])
	}
	if parts[1].Kind != agento11y.PartKindThinking || parts[1].Thinking != strings.Repeat("x", maxThinkingLen)+" [truncated]" {
		t.Errorf("parts[1] thinking = %d bytes, want bounded to %d plus marker", len(parts[1].Thinking), maxThinkingLen)
	}
	if parts[2].Kind != agento11y.PartKindText {
		t.Errorf("parts[2].Kind = %q, want text", parts[2].Kind)
	}
	if gens[0].ThinkingEnabled == nil || !*gens[0].ThinkingEnabled {
		t.Error("expected ThinkingEnabled to be true")
	}
}

func TestProcess_EmptyThinkingKeepsPresenceFlag(t *testing.T) {
	lines := []transcript.Line{
		makeUserLine("think about this"),
		makeAssistantLine("claude-sonnet-4-20250514", 50, []transcript.ContentBlock{
			{Type: "thinking"},
			{Type: "text", Text: "Here's my answer."},
		}, "end_turn"),
	}

	gens, _ := Process(lines, &state.Session{}, Options{SessionID: "sess-1"}, nil)
	if len(gens) != 1 {
		t.Fatal("expected 1 generation")
	}
	if gens[0].ThinkingEnabled == nil || !*gens[0].ThinkingEnabled {
		t.Error("expected ThinkingEnabled to be true")
	}
	parts := gens[0].Output[0].Parts
	if len(parts) != 1 || parts[0].Kind != agento11y.PartKindText {
		t.Errorf("parts = %+v, want only the text part", parts)
	}
}

func TestProcess_ContentCaptureRedaction(t *testing.T) {
	lines := []transcript.Line{
		makeUserLine("use token glc_abcdefghijklmnopqrstuvwx"),
		makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
			{Type: "text", Text: "Found token glc_abcdefghijklmnopqrstuvwx in the code"},
		}, "end_turn"),
	}

	st := &state.Session{}
	gens, _ := Process(lines, st, Options{SessionID: "sess-1"}, redact.New())

	gen := gens[0]
	// User prompt gets Tier 1 redaction
	if !strings.Contains(gen.Input[0].Parts[0].Text, "[REDACTED:grafana-cloud-token]") {
		t.Errorf("user prompt was NOT redacted: %q", gen.Input[0].Parts[0].Text)
	}
	// Assistant text also has Tier 1 redaction
	if !strings.Contains(gen.Output[0].Parts[0].Text, "[REDACTED:grafana-cloud-token]") {
		t.Error("assistant text was NOT redacted")
	}
}

// TestProcess_RedactionTiers pins the per-field tier split. The prompt and the
// tool arguments used to get tier 1 only, which left an env-style pair and a
// secret-looking JSON key in clear text.
func TestProcess_RedactionTiers(t *testing.T) {
	lines := []transcript.Line{
		makeUserLine("deploy with PASSWORD=hunter2"),
		makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
			{Type: "text", Text: "running with PASSWORD=hunter2"},
			{Type: "tool_use", ID: "tu_1", Name: "Bash", Input: json.RawMessage(`{"cmd":"deploy.sh","api_key":"kR7fQ2wLmZ9xTb4vNc1JhY6s"}`)},
		}, "tool_use"),
	}

	st := &state.Session{}
	gens, _ := Process(lines, st, Options{SessionID: "sess-1"}, redact.New())

	prompt := gens[0].Input[0].Parts[0].Text
	if want := "deploy with PASSWORD=[REDACTED:env-secret-value]"; prompt != want {
		t.Errorf("prompt = %q, want %q", prompt, want)
	}

	// Assistant text is prose and keeps tier 1 only.
	if want := "running with PASSWORD=hunter2"; gens[0].Output[0].Parts[0].Text != want {
		t.Errorf("assistant text = %q, want %q", gens[0].Output[0].Parts[0].Text, want)
	}

	args := string(gens[0].Output[0].Parts[1].ToolCall.InputJSON)
	if strings.Contains(args, "kR7fQ2wLmZ9xTb4vNc1JhY6s") {
		t.Errorf("tool arguments leak the api key: %s", args)
	}
	if !strings.Contains(args, "[REDACTED:json-secret-field]") {
		t.Errorf("tool arguments are missing the marker: %s", args)
	}
	if !strings.Contains(args, "deploy.sh") {
		t.Errorf("tool arguments dropped a non-secret value: %s", args)
	}
}

func TestProcess_Tags(t *testing.T) {
	tests := []struct {
		name      string
		branch    string
		cwd       string
		entry     string
		extras    map[string]string
		wantNil   bool
		wantCount int
		wantTags  map[string]string // optional: assert specific key/value pairs
	}{
		{name: "all set", branch: "feature/auth", cwd: "/project", entry: "cli", wantCount: 3},
		{name: "all empty", wantNil: true},
		{name: "partial", branch: "main", wantCount: 1},
		{
			name:      "extras merged with built-ins",
			branch:    "main",
			extras:    map[string]string{"account": "work", "env": "dev"},
			wantCount: 3,
			wantTags:  map[string]string{"git.branch": "main", "account": "work", "env": "dev"},
		},
		{
			name:      "extras only, no built-ins",
			extras:    map[string]string{"account": "personal"},
			wantCount: 1,
			wantTags:  map[string]string{"account": "personal"},
		},
		{
			name:      "built-in wins on collision",
			branch:    "main",
			extras:    map[string]string{"git.branch": "user-override", "account": "work"},
			wantCount: 2,
			wantTags:  map[string]string{"git.branch": "main", "account": "work"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line := makeAssistantLine("claude-sonnet-4-20250514", 10, []transcript.ContentBlock{
				{Type: "text", Text: "hi"},
			}, "end_turn")
			line.GitBranch = tt.branch
			line.CWD = tt.cwd
			line.Entrypoint = tt.entry

			st := &state.Session{}
			gens, _ := Process([]transcript.Line{line}, st, Options{SessionID: "sess-1", ExtraTags: tt.extras, ContentCapture: agento11y.ContentCaptureModeFull}, nil)

			tags := gens[0].Tags
			if (tags == nil) != tt.wantNil {
				t.Errorf("tags nil = %v, want %v", tags == nil, tt.wantNil)
			}
			if len(tags) != tt.wantCount {
				t.Errorf("tags count = %d, want %d (got %v)", len(tags), tt.wantCount, tags)
			}
			for k, v := range tt.wantTags {
				if tags[k] != v {
					t.Errorf("tags[%q] = %q, want %q", k, tags[k], v)
				}
			}
		})
	}
}

// TestProcess_SubagentWindow covers the synthesised subagent generation: it runs
// from the spawning turn's completion to the tool_result that carries the
// subagent output, clamped when the transcript is not monotonic.
func TestProcess_SubagentWindow(t *testing.T) {
	const (
		promptAt = "2025-06-01T12:00:00Z"
		spawnAt  = "2025-06-01T12:00:01Z"
		resultAt = "2025-06-01T12:00:02.2Z"
	)
	spawn := func(ts string) transcript.Line {
		return atTime(makeAssistantFragment("req-a", 30, []transcript.ContentBlock{
			{Type: "tool_use", ID: "agent_1", Name: "Agent", Input: json.RawMessage(`{"subagent_type":"explore"}`)},
		}, "tool_use"), ts)
	}

	tests := []struct {
		name         string
		spawnLineAt  string
		resultLineAt string
		wantStart    string
		wantDuration time.Duration
	}{
		{
			name:         "result after the spawning turn",
			spawnLineAt:  spawnAt,
			resultLineAt: resultAt,
			wantStart:    spawnAt,
			wantDuration: 1200 * time.Millisecond,
		},
		{
			name:         "result before the spawning turn clamps to zero width",
			spawnLineAt:  spawnAt,
			resultLineAt: promptAt,
			wantStart:    promptAt,
			wantDuration: 0,
		},
		{
			// Without a spawn timestamp the parent completion is the zero time.
			// Keeping it would leave the span start to wall clock while the span
			// ended in the past, which is the inversion this ticket removes.
			name:         "spawning turn without a timestamp collapses to the result",
			spawnLineAt:  "",
			resultLineAt: resultAt,
			wantStart:    resultAt,
			wantDuration: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := []transcript.Line{
				atTime(makeUserLine("research this"), promptAt),
				spawn(tt.spawnLineAt),
				atTime(makeToolResultLine("agent_1", "agent output"), tt.resultLineAt),
			}
			gens, _ := Process(lines, &state.Session{}, Options{SessionID: "sess-1"}, nil)
			if len(gens) != 2 {
				t.Fatalf("got %d generations, want 2 (spawning turn, subagent)", len(gens))
			}
			sub := gens[1]
			if sub.AgentName != agentName+"/explore" {
				t.Fatalf("gen[1].AgentName = %q, want the synthesised subagent", sub.AgentName)
			}

			wantStart, err := time.Parse(time.RFC3339Nano, tt.wantStart)
			if err != nil {
				t.Fatal(err)
			}
			if !sub.StartedAt.Equal(wantStart) {
				t.Errorf("StartedAt = %v, want %v", sub.StartedAt, wantStart)
			}
			if got := sub.CompletedAt.Sub(sub.StartedAt); got != tt.wantDuration {
				t.Errorf("window = %v, want %v", got, tt.wantDuration)
			}
		})
	}
}

// TestProcess_ToolResultTimestamps covers the second return value: when each
// tool call's result arrived, which the hook turns into the end of the
// execute_tool span. A call is in the map only when its result line carried a
// parseable timestamp.
func TestProcess_ToolResultTimestamps(t *testing.T) {
	const (
		callAt   = "2025-06-01T12:00:00Z"
		firstAt  = "2025-06-01T12:00:00.5Z"
		secondAt = "2025-06-01T12:00:01.2Z"
	)
	call := atTime(makeAssistantFragment("req-a", 30, []transcript.ContentBlock{
		{Type: "tool_use", ID: "tu_1", Name: "Read", Input: json.RawMessage(`{}`)},
		{Type: "tool_use", ID: "tu_2", Name: "Bash", Input: json.RawMessage(`{}`)},
	}, "tool_use"), callAt)

	tests := []struct {
		name  string
		lines []transcript.Line
		want  map[string]string // tool call ID -> RFC3339 timestamp
	}{
		{
			name: "parallel results keep their own timestamps",
			lines: []transcript.Line{
				call,
				atTime(makeToolResultLine("tu_1", "contents"), firstAt),
				atTime(makeToolResultLine("tu_2", "ok"), secondAt),
			},
			want: map[string]string{"tu_1": firstAt, "tu_2": secondAt},
		},
		{
			name:  "result without a timestamp is absent",
			lines: []transcript.Line{call, makeToolResultLine("tu_1", "contents")},
			want:  map[string]string{},
		},
		{
			name:  "result with an unparseable timestamp is absent",
			lines: []transcript.Line{call, atTime(makeToolResultLine("tu_1", "contents"), "not-a-timestamp")},
			want:  map[string]string{},
		},
		{
			name:  "call without a result is absent",
			lines: []transcript.Line{call},
			want:  map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, resultAt := Process(tt.lines, &state.Session{}, Options{SessionID: "sess-1"}, nil)

			if len(resultAt) != len(tt.want) {
				t.Fatalf("got %d tool-result timestamps (%v), want %d", len(resultAt), resultAt, len(tt.want))
			}
			for id, wantRaw := range tt.want {
				got, ok := resultAt[id]
				if !ok {
					t.Errorf("missing timestamp for %q", id)
					continue
				}
				want, err := time.Parse(time.RFC3339, wantRaw)
				if err != nil {
					t.Fatal(err)
				}
				if !got.Equal(want) {
					t.Errorf("%s = %v, want %v", id, got, want)
				}
			}
		})
	}
}

func TestProcess_ToolResultsInInput(t *testing.T) {
	model := "claude-sonnet-4-20250514"
	toolUse := func(ids ...string) transcript.Line {
		var blocks []transcript.ContentBlock
		for _, id := range ids {
			blocks = append(blocks, transcript.ContentBlock{Type: "tool_use", ID: id, Name: "Read", Input: json.RawMessage(`{"path":"file.go"}`)})
		}
		return makeAssistantLine(model, 30, blocks, "tool_use")
	}
	reply := makeAssistantLine(model, 40, []transcript.ContentBlock{{Type: "text", Text: "The file has a main package."}}, "end_turn")
	sidechain := func(agentID string, line transcript.Line) transcript.Line {
		line.IsSidechain = true
		line.AgentID = agentID
		return line
	}
	tests := []struct {
		name  string
		lines []transcript.Line
		// wantResults lists the tool result IDs in each generation's input.
		// A nil entry after the first skips that generation.
		wantResults [][]string
	}{
		{
			name:        "one result",
			lines:       []transcript.Line{makeUserLine("read file.go"), toolUse("tu_1"), makeToolResultLine("tu_1", "package main"), reply},
			wantResults: [][]string{nil, {"tu_1"}},
		},
		{
			name: "parallel results on separate lines",
			lines: []transcript.Line{
				makeUserLine("read both"), toolUse("tu_a", "tu_b"),
				makeToolResultLine("tu_b", "package b"), makeToolResultLine("tu_a", "package a"), reply,
			},
			wantResults: [][]string{nil, {"tu_b", "tu_a"}},
		},
		{
			name: "results after a later turn start a new batch",
			lines: []transcript.Line{
				makeUserLine("read twice"), toolUse("tu_1"), makeToolResultLine("tu_1", "package one"),
				toolUse("tu_2"), makeToolResultLine("tu_2", "package two"), reply,
			},
			wantResults: [][]string{nil, {"tu_1"}, {"tu_2"}},
		},
		{
			name: "a main result does not join a sidechain batch",
			lines: []transcript.Line{
				makeUserLine("read with agent"), toolUse("tu_main"), sidechain("agent-1", toolUse("tu_side")),
				makeToolResultLine("tu_main", "package main"), sidechain("agent-1", makeToolResultLine("tu_side", "package side")),
				sidechain("agent-1", reply),
			},
			wantResults: [][]string{nil, nil, {"tu_side"}},
		},
		{
			name: "results of another subagent do not join a batch",
			lines: []transcript.Line{
				makeUserLine("run agents"), toolUse("tu_main"),
				sidechain("agent-a", toolUse("tu_a")), sidechain("agent-b", toolUse("tu_b")),
				sidechain("agent-a", makeToolResultLine("tu_a", "package a")), sidechain("agent-b", makeToolResultLine("tu_b", "package b")),
				sidechain("agent-b", reply),
			},
			wantResults: [][]string{nil, nil, nil, {"tu_b"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gens, _ := Process(tt.lines, &state.Session{}, Options{SessionID: "sess-1"}, redact.New())
			if len(gens) != len(tt.wantResults) {
				t.Fatalf("got %d gens, want %d", len(gens), len(tt.wantResults))
			}
			if gens[0].Input[0].Parts[0].Kind != agento11y.PartKindText {
				t.Errorf("gen[0] input kind = %q, want text", gens[0].Input[0].Parts[0].Kind)
			}
			for i, want := range tt.wantResults[1:] {
				if want == nil {
					continue
				}
				gen := gens[i+1]
				if len(gen.Input) != 1 || gen.Input[0].Role != agento11y.RoleTool {
					t.Fatalf("gen[%d] input = %+v, want one tool message", i+1, gen.Input)
				}
				var got []string
				for _, part := range gen.Input[0].Parts {
					if part.Kind != agento11y.PartKindToolResult {
						t.Fatalf("gen[%d] input kind = %q, want tool_result", i+1, part.Kind)
					}
					got = append(got, part.ToolResult.ToolCallID)
				}
				if !slices.Equal(got, want) {
					t.Errorf("gen[%d] tool results = %v, want %v", i+1, got, want)
				}
			}
		})
	}
}

func TestCoalesce(t *testing.T) {
	tests := []struct {
		name       string
		lines      func() []transcript.Line
		wantLines  int
		wantOffset int64
	}{
		{
			name: "single complete line",
			lines: func() []transcript.Line {
				l := makeAssistantFragment("req-1", 50, []transcript.ContentBlock{
					{Type: "text", Text: "hello"},
				}, "end_turn")
				l.EndOffset = 200
				return []transcript.Line{l}
			},
			wantLines:  1,
			wantOffset: 200,
		},
		{
			name: "excludes incomplete trailing group",
			lines: func() []transcript.Line {
				user := makeUserLine("hello")
				user.EndOffset = 50
				complete := makeAssistantFragment("req-1", 50, []transcript.ContentBlock{
					{Type: "text", Text: "hi"},
				}, "end_turn")
				complete.EndOffset = 150
				incomplete := makeAssistantFragment("req-2", 10, []transcript.ContentBlock{
					{Type: "thinking", Text: "..."},
				}, "")
				incomplete.EndOffset = 250
				return []transcript.Line{user, complete, incomplete}
			},
			wantLines:  2,
			wantOffset: 150,
		},
		{
			name: "multiple requests with interleaved user lines",
			lines: func() []transcript.Line {
				user := makeUserLine("hello")
				user.EndOffset = 50
				f1a := makeAssistantFragment("req-1", 10, []transcript.ContentBlock{
					{Type: "thinking", Text: "..."},
				}, "")
				f1a.EndOffset = 150
				f1b := makeAssistantFragment("req-1", 100, []transcript.ContentBlock{
					{Type: "text", Text: "response"},
				}, "end_turn")
				f1b.EndOffset = 250
				tr := makeToolResultLine("tu_1", "ok")
				tr.EndOffset = 350
				f2 := makeAssistantFragment("req-2", 50, []transcript.ContentBlock{
					{Type: "text", Text: "done"},
				}, "end_turn")
				f2.EndOffset = 450
				return []transcript.Line{user, f1a, f1b, tr, f2}
			},
			wantLines:  4,
			wantOffset: 450,
		},
		{
			name: "does not consume trailing user prompt",
			lines: func() []transcript.Line {
				user1 := makeUserLine("first")
				user1.EndOffset = 50
				asst := makeAssistantFragment("req-1", 50, []transcript.ContentBlock{
					{Type: "text", Text: "hi"},
				}, "end_turn")
				asst.EndOffset = 150
				user2 := makeUserLine("second")
				user2.EndOffset = 200
				return []transcript.Line{user1, asst, user2}
			},
			wantLines:  2,
			wantOffset: 150,
		},
		{
			name: "does not consume trailing tool result",
			lines: func() []transcript.Line {
				user := makeUserLine("read file")
				user.EndOffset = 50
				asst := makeAssistantFragment("req-1", 30, []transcript.ContentBlock{
					{Type: "tool_use", ID: "tu_1", Name: "Read", Input: json.RawMessage(`{}`)},
				}, "tool_use")
				asst.EndOffset = 150
				tr := makeToolResultLine("tu_1", "ok")
				tr.EndOffset = 250
				return []transcript.Line{user, asst, tr}
			},
			wantLines:  2,
			wantOffset: 150,
		},
		{
			name: "complete assistant without request id is safe before trailing context",
			lines: func() []transcript.Line {
				user1 := makeUserLine("first")
				user1.EndOffset = 50
				asst := makeAssistantFragment("", 50, []transcript.ContentBlock{
					{Type: "text", Text: "hi"},
				}, "end_turn")
				asst.UUID = "assistant-without-request-id"
				asst.EndOffset = 150
				user2 := makeUserLine("second")
				user2.EndOffset = 200
				return []transcript.Line{user1, asst, user2}
			},
			wantLines:  2,
			wantOffset: 150,
		},
		{
			name: "incomplete assistant without request id is not safe",
			lines: func() []transcript.Line {
				user := makeUserLine("hello")
				user.EndOffset = 50
				asst := makeAssistantFragment("", 10, []transcript.ContentBlock{
					{Type: "thinking", Text: "..."},
				}, "")
				asst.UUID = "incomplete-assistant-without-request-id"
				asst.EndOffset = 150
				return []transcript.Line{user, asst}
			},
			wantLines:  0,
			wantOffset: 0,
		},
		{
			name: "trailing user prompt with no prior assistant",
			lines: func() []transcript.Line {
				user := makeUserLine("hello")
				user.EndOffset = 100
				return []transcript.Line{user}
			},
			wantLines:  0,
			wantOffset: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines, offset := Coalesce(tt.lines())
			if len(lines) != tt.wantLines {
				t.Fatalf("got %d lines, want %d", len(lines), tt.wantLines)
			}
			if offset != tt.wantOffset {
				t.Errorf("offset = %d, want %d", offset, tt.wantOffset)
			}
		})
	}
}

func TestCoalesce_MergesFragmentContent(t *testing.T) {
	frag1 := makeAssistantFragment("req-1", 26, []transcript.ContentBlock{
		{Type: "thinking", Text: "Let me think..."},
	}, "")
	frag1.EndOffset = 100
	frag2 := makeAssistantFragment("req-1", 26, []transcript.ContentBlock{
		{Type: "tool_use", ID: "tu_1", Name: "Read", Input: json.RawMessage(`{}`)},
	}, "")
	frag2.EndOffset = 200
	frag3 := makeAssistantFragment("req-1", 611, []transcript.ContentBlock{
		{Type: "tool_use", ID: "tu_2", Name: "Write", Input: json.RawMessage(`{}`)},
	}, "tool_use")
	frag3.EndOffset = 300

	lines, _ := Coalesce([]transcript.Line{frag1, frag2, frag3})
	if len(lines) != 1 {
		t.Fatalf("got %d lines, want 1", len(lines))
	}

	var msg transcript.AssistantMessage
	if err := json.Unmarshal(lines[0].Message, &msg); err != nil {
		t.Fatal(err)
	}
	if len(msg.Content) != 3 {
		t.Fatalf("got %d content blocks, want 3", len(msg.Content))
	}
	if msg.Content[0].Type != "thinking" {
		t.Errorf("block[0].Type = %q, want thinking", msg.Content[0].Type)
	}
	if msg.Usage.OutputTokens != 611 {
		t.Errorf("OutputTokens = %d, want 611 (from final fragment)", msg.Usage.OutputTokens)
	}
	if msg.StopReason != "tool_use" {
		t.Errorf("StopReason = %q, want tool_use", msg.StopReason)
	}
}

// TestCoalesce_MergesSameRequestAcrossToolResult is the split-response shape
// Claude Code writes in subagent transcripts: one API call (same requestId
// and message id) arrives as several assistant lines, and a tool_result from
// a parallel tool call lands between them. Those fragments are one generation
// whose usage is the last line's.
func TestCoalesce_MergesSameRequestAcrossToolResult(t *testing.T) {
	const messageID = "msg_split"
	prompt := makeUserLine("inspect the repo")
	prompt.EndOffset = 50
	thinking := withAssistantMessageID(makeAssistantFragment("req-split", 2, []transcript.ContentBlock{
		{Type: "thinking", Thinking: "plan the reads"},
		{Type: "tool_use", ID: "tu_a", Name: "Read", Input: json.RawMessage(`{"file_path":"a.go"}`)},
	}, ""), messageID)
	thinking.EndOffset = 150
	result := makeToolResultLine("tu_a", "package a")
	result.EndOffset = 250
	nextTool := withAssistantMessageID(makeAssistantFragment("req-split", 40, []transcript.ContentBlock{
		{Type: "tool_use", ID: "tu_b", Name: "Read", Input: json.RawMessage(`{"file_path":"b.go"}`)},
	}, ""), messageID)
	nextTool.EndOffset = 350
	lines := []transcript.Line{prompt, thinking, result, nextTool}

	got, offset := Coalesce(lines)
	if offset != 350 {
		t.Fatalf("offset = %d, want 350 (end of the last fragment)", offset)
	}
	if len(got) != 3 {
		t.Fatalf("Coalesce returned %d lines, want 3 (prompt + one merged assistant + the interleaved tool_result)", len(got))
	}
	var msg transcript.AssistantMessage
	if err := json.Unmarshal(got[1].Message, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.ID != messageID {
		t.Errorf("message id = %q, want %q", msg.ID, messageID)
	}
	if msg.Usage.OutputTokens != 40 {
		t.Errorf("OutputTokens = %d, want 40 (last line's usage)", msg.Usage.OutputTokens)
	}
	if len(msg.Content) != 3 {
		t.Fatalf("merged content blocks = %d, want thinking + two tool_use", len(msg.Content))
	}
	if msg.Content[0].Type != "thinking" || msg.Content[1].ID != "tu_a" || msg.Content[2].ID != "tu_b" {
		t.Fatalf("merged content = %+v", msg.Content)
	}

	session := CoalesceSession(lines)
	if len(session) != 3 {
		t.Fatalf("CoalesceSession returned %d lines, want 3 (prompt + merged assistant + tool_result)", len(session))
	}

	gens, _ := Process(got, &state.Session{}, Options{SessionID: "sess-1"}, nil)
	if len(gens) != 1 {
		t.Fatalf("Process produced %d generations, want 1", len(gens))
	}
	if gens[0].Usage.OutputTokens != 40 {
		t.Errorf("generation output tokens = %d, want 40", gens[0].Usage.OutputTokens)
	}
	if gens[0].Usage.InputTokens != 150 {
		t.Errorf("generation input tokens = %d, want 150 (last line, not doubled)", gens[0].Usage.InputTokens)
	}
	if got[1].LegacyGroups != 2 {
		t.Errorf("LegacyGroups = %d, want 2 (unmerged first part + second part)", got[1].LegacyGroups)
	}
}

func TestCoalesceGrowing_HoldsOpenMessage(t *testing.T) {
	const messageID = "msg_open"
	prompt := makeUserLine("inspect the repo")
	prompt.EndOffset = 50
	first := withAssistantMessageID(makeAssistantFragment("req-split", 3, []transcript.ContentBlock{
		{Type: "thinking", Thinking: "plan"},
		{Type: "tool_use", ID: "tu_a", Name: "Read", Input: json.RawMessage(`{"file_path":"a.go"}`)},
	}, ""), messageID)
	first.EndOffset = 150
	result := makeToolResultLine("tu_a", "package a")
	result.EndOffset = 250

	held, offset := CoalesceGrowing([]transcript.Line{prompt, first, result})
	if len(held) != 0 || offset != 0 {
		t.Fatalf("growing Coalesce exported %d lines at offset %d; want the open message held", len(held), offset)
	}

	live, liveOffset := Coalesce([]transcript.Line{prompt, first, result})
	if len(live) != 2 || liveOffset != 150 {
		t.Fatalf("live Coalesce = %d lines offset %d, want the answered tool_use exported", len(live), liveOffset)
	}

	last := withAssistantMessageID(makeAssistantFragment("req-split", 660, []transcript.ContentBlock{
		{Type: "tool_use", ID: "tu_b", Name: "Read", Input: json.RawMessage(`{"file_path":"b.go"}`)},
	}, ""), messageID)
	last.EndOffset = 350
	next := withAssistantMessageID(makeAssistantFragment("req-next", 9, []transcript.ContentBlock{
		{Type: "text", Text: "done"},
	}, "end_turn"), "msg_next")
	next.EndOffset = 450

	ready, readyOffset := CoalesceGrowing([]transcript.Line{prompt, first, result, last, next})
	if readyOffset != 450 {
		t.Fatalf("offset = %d, want 450 after the next message started", readyOffset)
	}
	gens, _ := Process(ready, &state.Session{}, Options{SessionID: "sess-1"}, nil)
	if len(gens) != 2 {
		t.Fatalf("got %d generations, want the finished message plus the next turn", len(gens))
	}
	if gens[0].Usage.OutputTokens != 660 {
		t.Fatalf("first generation output = %d, want 660 (held until complete)", gens[0].Usage.OutputTokens)
	}
}

// A subagent that dies on an API error ends its transcript with a <synthetic>
// line that has no requestId. The response before it can no longer grow, so
// growing Coalesce must export it instead of holding it forever.
func TestCoalesceGrowing_ExportsResponseBeforeAPIError(t *testing.T) {
	prompt := makeUserLine("inspect the repo")
	prompt.EndOffset = 50
	last := withAssistantMessageID(makeAssistantFragment("req-last", 16, []transcript.ContentBlock{
		{Type: "tool_use", ID: "tu_a", Name: "Read", Input: json.RawMessage(`{"file_path":"a.go"}`)},
	}, ""), "msg_last")
	last.EndOffset = 150
	result := makeToolResultLine("tu_a", "package a")
	result.EndOffset = 250
	raw, _ := json.Marshal(transcript.AssistantMessage{
		Model:      "<synthetic>",
		Content:    []transcript.ContentBlock{{Type: "text", Text: "API Error: Can't reach the API server"}},
		StopReason: "stop_sequence",
	})
	apiError := transcript.Line{
		Type:      "assistant",
		SessionID: "sess-1",
		Timestamp: "2025-06-01T12:00:00Z",
		Version:   "1.0.0",
		EndOffset: 350,
		Message:   raw,
	}

	ready, offset := CoalesceGrowing([]transcript.Line{prompt, last, result, apiError})
	if offset < 250 {
		t.Fatalf("offset = %d, want at least 250 so the response before the API error is not held", offset)
	}
	gens, _ := Process(ready, &state.Session{}, Options{SessionID: "sess-1"}, nil)
	var output int64
	for _, gen := range gens {
		output += gen.Usage.OutputTokens
	}
	if output != 16 {
		t.Fatalf("exported output tokens = %d, want 16 from the response before the API error", output)
	}
}

func TestCoalesce_SameRequestWithoutMessageIDStaysTwoTurns(t *testing.T) {
	prompt := makeUserLine("inspect the repo")
	prompt.EndOffset = 50
	call := makeAssistantFragment("req-1", 25, []transcript.ContentBlock{
		{Type: "tool_use", ID: "tu_1", Name: "Read", Input: json.RawMessage(`{"file_path":"x.go"}`)},
	}, "")
	call.EndOffset = 150
	result := makeToolResultLine("tu_1", "package x")
	result.EndOffset = 250
	answer := makeAssistantFragment("req-1", 25, []transcript.ContentBlock{
		{Type: "text", Text: "It is package x."},
	}, "")
	answer.EndOffset = 350

	got := CoalesceSession([]transcript.Line{prompt, call, result, answer})
	if len(got) != 4 {
		t.Fatalf("got %d lines, want 4 (tool-call turn, result, answer stay separate without a message id)", len(got))
	}
	gens, _ := Process(got, &state.Session{}, Options{SessionID: "sess-1"}, nil)
	if len(gens) != 2 {
		t.Fatalf("Process produced %d generations, want 2", len(gens))
	}
}

func withAssistantMessageID(line transcript.Line, id string) transcript.Line {
	var msg transcript.AssistantMessage
	if err := json.Unmarshal(line.Message, &msg); err != nil {
		return line
	}
	msg.ID = id
	raw, err := json.Marshal(msg)
	if err != nil {
		return line
	}
	line.Message = raw
	return line
}

func TestCoalesce_PreservesContextWhenAssistantArrivesInLaterBatch(t *testing.T) {
	user1 := makeUserLine("user1 prompt")
	user1.EndOffset = 50
	asst1 := makeAssistantFragment("req-1", 30, []transcript.ContentBlock{
		{Type: "text", Text: "hi"},
	}, "end_turn")
	asst1.EndOffset = 150
	user2 := makeUserLine("user2 prompt")
	user2.EndOffset = 200

	// First batch: trailing user2 must not advance the safe offset past asst1.
	firstLines, firstOffset := Coalesce([]transcript.Line{user1, asst1, user2})
	if len(firstLines) != 2 {
		t.Fatalf("first Coalesce returned %d lines, want 2", len(firstLines))
	}
	if firstOffset != 150 {
		t.Fatalf("first Coalesce offset = %d, want 150 (end of asst1)", firstOffset)
	}

	// Second batch: starts at firstOffset, so user2 is re-read with the new
	// completed assistant response.
	asst2 := makeAssistantFragment("req-2", 30, []transcript.ContentBlock{
		{Type: "text", Text: "ok"},
	}, "end_turn")
	asst2.EndOffset = 300

	secondLines, secondOffset := Coalesce([]transcript.Line{user2, asst2})
	if len(secondLines) != 2 {
		t.Fatalf("second Coalesce returned %d lines, want 2", len(secondLines))
	}
	if secondOffset != 300 {
		t.Fatalf("second Coalesce offset = %d, want 300", secondOffset)
	}

	gens, _ := Process(secondLines, &state.Session{}, Options{SessionID: "sess-1"}, nil)
	if len(gens) != 1 {
		t.Fatalf("got %d generations, want 1", len(gens))
	}
	if len(gens[0].Input) == 0 || len(gens[0].Input[0].Parts) == 0 {
		t.Fatalf("gen[0].Input is empty: %+v", gens[0].Input)
	}
	if gens[0].Input[0].Parts[0].Text != "user2 prompt" {
		t.Errorf("gen[0].Input text = %q, want %q", gens[0].Input[0].Parts[0].Text, "user2 prompt")
	}
}

// --- Polymorphic tool_result content tests ---

func TestProcess_ToolResultContentFormats(t *testing.T) {
	tests := []struct {
		name        string
		rawContent  json.RawMessage
		wantContain string
	}{
		{
			name:        "string content",
			rawContent:  json.RawMessage(`"package main"`),
			wantContain: "package main",
		},
		{
			name:        "array content blocks",
			rawContent:  json.RawMessage(`[{"type":"text","text":"## Result\nFound 3 files"}]`),
			wantContain: "Found 3 files",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			blocks := []transcript.UserContentBlock{{
				Type:       "tool_result",
				ToolUseID:  "tu_1",
				RawContent: tt.rawContent,
			}}
			blocksJSON, _ := json.Marshal(blocks)
			msg := transcript.UserMessage{Role: "user", Content: blocksJSON}
			raw, _ := json.Marshal(msg)
			toolResultLine := transcript.Line{
				Type:      "user",
				SessionID: "sess-1",
				Message:   raw,
			}

			lines := []transcript.Line{
				makeUserLine("do something"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "tool_use", ID: "tu_1", Name: "Grep", Input: json.RawMessage(`{}`)},
				}, "tool_use"),
				toolResultLine,
				makeAssistantLine("claude-sonnet-4-20250514", 40, []transcript.ContentBlock{
					{Type: "text", Text: "Done."},
				}, "end_turn"),
			}

			st := &state.Session{}
			gens, _ := Process(lines, st, Options{SessionID: "sess-1"}, redact.New())

			if len(gens) != 2 {
				t.Fatalf("got %d gens, want 2", len(gens))
			}
			if len(gens[1].Input) == 0 {
				t.Fatal("gen[1] has no input")
			}
			if gens[1].Input[0].Parts[0].Kind != agento11y.PartKindToolResult {
				t.Errorf("gen[1] input kind = %q, want tool_result", gens[1].Input[0].Parts[0].Kind)
			}
			content := gens[1].Input[0].Parts[0].ToolResult.Content
			if !strings.Contains(content, tt.wantContain) {
				t.Errorf("tool result content = %q, want to contain %q", content, tt.wantContain)
			}
		})
	}
}

func TestToolInputJSON(t *testing.T) {
	longPrompt := `"description":"Audit","prompt":"look glc_abcdefghijklmnopqrstuvwx ` + strings.Repeat("here ", 1000) + `"`
	longSpawn := json.RawMessage(`{` + longPrompt + `,"run_in_background":true}`)
	tests := []struct {
		name       string
		tool       string
		raw        json.RawMessage
		wantPrefix string
	}{
		{name: "nil"},
		{name: "empty", raw: json.RawMessage{}},
		{name: "object", raw: json.RawMessage(`{"path":"file.go"}`)},
		{name: "array", raw: json.RawMessage(`["a",1,true]`)},
		{name: "null", raw: json.RawMessage(`null`)},
		{name: "invalid JSON", raw: json.RawMessage(`not JSON`)},
		{name: "secret", raw: json.RawMessage(`{"token":"glc_abcdefghijklmnopqrstuvwx","api_key":"kR7fQ2wLmZ9xTb4vNc1JhY6s"}`)},
		{name: "oversized UTF-8", raw: json.RawMessage(`"` + strings.Repeat("é", maxToolInputLen) + `"`)},
		{name: "long agent prompt", tool: "Agent", raw: longSpawn, wantPrefix: `{"run_in_background":true,"description":"Audit","prompt":"look `},
		{name: "long task prompt", tool: "Task", raw: longSpawn, wantPrefix: `{"run_in_background":true,"description":"Audit","prompt":"look `},
		{name: "foreground", tool: "Agent", raw: json.RawMessage(`{` + longPrompt + `,"run_in_background":false}`), wantPrefix: `{"run_in_background":false,`},
		{name: "no flag", tool: "Agent", raw: json.RawMessage(`{` + longPrompt + `}`)},
		{name: "other tool", tool: "Bash", raw: longSpawn},
		{name: "short prompt", tool: "Agent", raw: json.RawMessage(`{"prompt":"check","run_in_background":true}`)},
		{name: "redact before truncation", raw: json.RawMessage(`{"text":"` + strings.Repeat("x", maxToolInputLen-20) + `glc_abcdefghijklmnopqrstuvwx"}`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, r := range []*redact.Redactor{nil, redact.New()} {
				block := transcript.ContentBlock{Type: "tool_use", ID: "call", Name: tt.tool, Input: tt.raw}
				got := ToolInputJSON(block, r)
				if tt.wantPrefix != "" {
					var cut string
					if err := json.Unmarshal(got, &cut); err != nil {
						t.Fatal(err)
					}
					prefix, truncated := strings.CutSuffix(cut, " [truncated]")
					if !truncated || len(prefix) != maxToolInputLen || !strings.HasPrefix(prefix, tt.wantPrefix) {
						t.Errorf("unexpected truncated spawn input (%d bytes): %.80s", len(cut), cut)
					}
					if r != nil && strings.Contains(prefix, "glc_abcdefghijklmnopqrstuvwx") {
						t.Error("spawn prompt was not redacted")
					}
				} else if !reflect.DeepEqual(got, truncateJSON(transcript.ContentBlock{Input: tt.raw}, maxToolInputLen, r)) {
					t.Errorf("ToolInputJSON differs from existing input redaction/truncation")
				}
				output := buildOutput([]transcript.ContentBlock{block}, r)
				if !reflect.DeepEqual(output[0].Parts[0].ToolCall.InputJSON, got) {
					t.Error("generation output and exported helper differ")
				}
			}
		})
	}
}

func TestToolResultContent(t *testing.T) {
	large := strings.Repeat("é", mapperutil.MaxToolResultBytes/2+100)
	tests := []struct {
		name string
		raw  json.RawMessage
		text string
	}{
		{name: "absent"},
		{name: "null", raw: json.RawMessage(`null`)},
		{name: "string", raw: json.RawMessage(`"plain text"`), text: "plain text"},
		{name: "blocks", raw: json.RawMessage(`[{"type":"text","text":"one"},{"type":"image"},{"type":"text","text":"two"}]`), text: "one\ntwo"},
		{name: "object fallback", raw: json.RawMessage(`{"result":42}`), text: `{"result":42}`},
		{name: "secret", raw: json.RawMessage(`"glc_abcdefghijklmnopqrstuvwx PASSWORD=hunter2"`), text: "glc_abcdefghijklmnopqrstuvwx PASSWORD=hunter2"},
		{name: "oversized UTF-8", raw: json.RawMessage(`"` + large + `"`), text: large},
		{
			name: "redact before truncation", raw: json.RawMessage(`"` + strings.Repeat("x", mapperutil.MaxToolResultBytes-10) + `glc_abcdefghijklmnopqrstuvwx"`),
			text: strings.Repeat("x", mapperutil.MaxToolResultBytes-10) + "glc_abcdefghijklmnopqrstuvwx",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, r := range []*redact.Redactor{nil, redact.New()} {
				block := transcript.UserContentBlock{Type: "tool_result", ToolUseID: "call", RawContent: tt.raw, IsError: true}
				want := tt.text
				if r != nil {
					want = r.ToolPayload(want)
				}
				want = mapperutil.BoundText(want, mapperutil.MaxToolResultBytes)
				got := ToolResultContent(block, r)
				if got != want {
					t.Errorf("ToolResultContent differs from existing result redaction/truncation")
				}
				blocks, err := json.Marshal([]transcript.UserContentBlock{block})
				if err != nil {
					t.Fatal(err)
				}
				message, err := json.Marshal(transcript.UserMessage{Role: "user", Content: blocks})
				if err != nil {
					t.Fatal(err)
				}
				var ctx userContext
				processUserLine(transcript.Line{Message: message}, &ctx, &state.Session{}, r, Options{}, map[string]time.Time{})
				result := ctx.toolResults[0].Parts[0].ToolResult
				if result.Content != got || !result.IsError || result.ToolCallID != "call" {
					t.Error("generation result and exported helper differ")
				}
			}
		})
	}
}

func TestTruncateJSON(t *testing.T) {
	tests := []struct {
		name          string
		input         json.RawMessage
		maxLen        int
		wantUnchanged bool
		wantTruncated bool
		wantValidJSON bool
	}{
		{
			name:          "no truncation needed",
			input:         json.RawMessage(`{"path":"file.go"}`),
			maxLen:        4096,
			wantUnchanged: true,
			wantValidJSON: true,
		},
		{
			name:          "truncates large input",
			input:         json.RawMessage(`"` + strings.Repeat("a", 5000) + `"`),
			maxLen:        4096,
			wantTruncated: true,
			wantValidJSON: true,
		},
		{
			name:          "UTF-8 safety on truncation boundary",
			input:         json.RawMessage(`"` + strings.Repeat("é", 2048) + strings.Repeat("x", 2048) + `"`),
			maxLen:        4096,
			wantTruncated: true,
			wantValidJSON: true,
		},
		{
			name:          "empty input",
			input:         json.RawMessage(``),
			maxLen:        4096,
			wantUnchanged: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := truncateJSON(transcript.ContentBlock{Input: tt.input}, tt.maxLen, nil)
			if tt.wantUnchanged && string(result) != string(tt.input) {
				t.Errorf("input was modified: %s", result)
			}
			if tt.wantTruncated && !strings.Contains(string(result), "truncated") {
				t.Error("expected [truncated] marker")
			}
			if tt.wantValidJSON {
				var v any
				if err := json.Unmarshal(result, &v); err != nil {
					t.Errorf("result is not valid JSON: %v", err)
				}
			}
		})
	}
}

func TestProcess_ParentGenerationIDs(t *testing.T) {
	tests := []struct {
		name         string
		lines        []transcript.Line
		wantGenCount int
		// wantParents maps gen index → parent gen indices. Absent or nil means no parents.
		wantParents map[int][]int
		// wantAgentNames optionally checks AgentName per gen index.
		wantAgentNames map[int]string
	}{
		{
			name: "agent call synthesises subagent generation",
			lines: []transcript.Line{
				makeUserLine("research this"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "tool_use", ID: "agent_1", Name: "Agent", Input: json.RawMessage(`{"description":"test"}`)},
				}, "tool_use"),
				makeToolResultLine("agent_1", "agent result here"),
				makeAssistantLine("claude-sonnet-4-20250514", 40, []transcript.ContentBlock{
					{Type: "text", Text: "Based on the agent result..."},
				}, "end_turn"),
			},
			// gen[0] = parent, gen[1] = synthetic subagent, gen[2] = continuation
			wantGenCount:   3,
			wantParents:    map[int][]int{1: {0}},
			wantAgentNames: map[int]string{1: "claude-code/subagent"},
		},
		{
			name: "parallel agent calls produce multiple subagent generations",
			lines: []transcript.Line{
				makeUserLine("run two agents"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "tool_use", ID: "agent_a", Name: "Agent", Input: json.RawMessage(`{"description":"A"}`)},
					{Type: "tool_use", ID: "agent_b", Name: "Agent", Input: json.RawMessage(`{"description":"B"}`)},
				}, "tool_use"),
				makeMultiToolResultLine(map[string]string{"agent_a": "result A", "agent_b": "result B"}),
				makeAssistantLine("claude-sonnet-4-20250514", 50, []transcript.ContentBlock{
					{Type: "text", Text: "Both agents done."},
				}, "end_turn"),
			},
			// gen[0] = parent, gen[1..2] = synthetic subagents, gen[3] = continuation
			wantGenCount: 4,
			wantParents:  map[int][]int{1: {0}, 2: {0}},
		},
		{
			name: "parallel agent results on separate lines synthesise each subagent once",
			lines: []transcript.Line{
				makeUserLine("run two agents"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "tool_use", ID: "agent_a", Name: "Agent", Input: json.RawMessage(`{"description":"A"}`)},
					{Type: "tool_use", ID: "agent_b", Name: "Agent", Input: json.RawMessage(`{"description":"B"}`)},
				}, "tool_use"),
				makeToolResultLine("agent_a", "result A"),
				makeToolResultLine("agent_b", "result B"),
				makeAssistantLine("claude-sonnet-4-20250514", 50, []transcript.ContentBlock{
					{Type: "text", Text: "Both agents done."},
				}, "end_turn"),
			},
			wantGenCount: 4,
			wantParents:  map[int][]int{1: {0}, 2: {0}},
		},
		{
			name: "non-agent tool calls do not synthesise",
			lines: []transcript.Line{
				makeUserLine("read a file"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "tool_use", ID: "tu_read", Name: "Read", Input: json.RawMessage(`{"path":"f.go"}`)},
				}, "tool_use"),
				makeToolResultLine("tu_read", "file contents"),
				makeAssistantLine("claude-sonnet-4-20250514", 40, []transcript.ContentBlock{
					{Type: "text", Text: "The file says..."},
				}, "end_turn"),
			},
			wantGenCount: 2,
			wantParents:  nil,
		},
		{
			name: "subagent_type lowercase",
			lines: []transcript.Line{
				makeUserLine("explore"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "tool_use", ID: "agent_gp", Name: "Agent", Input: json.RawMessage(`{"subagent_type":"general-purpose","description":"test"}`)},
				}, "tool_use"),
				makeToolResultLine("agent_gp", "result"),
				makeAssistantLine("claude-sonnet-4-20250514", 40, []transcript.ContentBlock{
					{Type: "text", Text: "done"},
				}, "end_turn"),
			},
			wantGenCount:   3,
			wantParents:    map[int][]int{1: {0}},
			wantAgentNames: map[int]string{1: "claude-code/general-purpose"},
		},
		{
			name: "subagent_type PascalCase lowercased",
			lines: []transcript.Line{
				makeUserLine("explore"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "tool_use", ID: "agent_ex", Name: "Agent", Input: json.RawMessage(`{"subagent_type":"Explore","description":"…"}`)},
				}, "tool_use"),
				makeToolResultLine("agent_ex", "result"),
				makeAssistantLine("claude-sonnet-4-20250514", 40, []transcript.ContentBlock{
					{Type: "text", Text: "done"},
				}, "end_turn"),
			},
			wantGenCount:   3,
			wantParents:    map[int][]int{1: {0}},
			wantAgentNames: map[int]string{1: "claude-code/explore"},
		},
		{
			name: "plugin-namespaced subagent_type preserved verbatim",
			lines: []transcript.Line{
				makeUserLine("create agent"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "tool_use", ID: "agent_plug", Name: "Agent", Input: json.RawMessage(`{"subagent_type":"plugin-dev:agent-creator","description":"…"}`)},
				}, "tool_use"),
				makeToolResultLine("agent_plug", "result"),
				makeAssistantLine("claude-sonnet-4-20250514", 40, []transcript.ContentBlock{
					{Type: "text", Text: "done"},
				}, "end_turn"),
			},
			wantGenCount:   3,
			wantParents:    map[int][]int{1: {0}},
			wantAgentNames: map[int]string{1: "claude-code/plugin-dev:agent-creator"},
		},
		{
			name: "empty subagent_type falls back",
			lines: []transcript.Line{
				makeUserLine("call agent"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "tool_use", ID: "agent_empty", Name: "Agent", Input: json.RawMessage(`{"subagent_type":"","description":"test"}`)},
				}, "tool_use"),
				makeToolResultLine("agent_empty", "result"),
				makeAssistantLine("claude-sonnet-4-20250514", 40, []transcript.ContentBlock{
					{Type: "text", Text: "done"},
				}, "end_turn"),
			},
			wantGenCount:   3,
			wantParents:    map[int][]int{1: {0}},
			wantAgentNames: map[int]string{1: "claude-code/subagent"},
		},
		{
			// json.Marshal validates RawMessage syntactically, so genuinely
			// malformed bytes can't survive the assistant-message round-trip.
			// Use a valid-JSON-but-wrong-shape input (array) to exercise the
			// json.Unmarshal error fallback in mapper.go.
			name: "unparseable subagent_type input falls back",
			lines: []transcript.Line{
				makeUserLine("call agent"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "tool_use", ID: "agent_bad", Name: "Agent", Input: json.RawMessage(`[]`)},
				}, "tool_use"),
				makeToolResultLine("agent_bad", "result"),
				makeAssistantLine("claude-sonnet-4-20250514", 40, []transcript.ContentBlock{
					{Type: "text", Text: "done"},
				}, "end_turn"),
			},
			wantGenCount:   3,
			wantParents:    map[int][]int{1: {0}},
			wantAgentNames: map[int]string{1: "claude-code/subagent"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &state.Session{}
			gens, _ := Process(tt.lines, st, Options{SessionID: "sess-1"}, nil)

			if len(gens) != tt.wantGenCount {
				t.Fatalf("got %d generations, want %d", len(gens), tt.wantGenCount)
			}
			for i, gen := range gens {
				wantIdxs, hasEntry := tt.wantParents[i]
				if !hasEntry {
					if gen.ParentGenerationIDs != nil {
						t.Errorf("gen[%d]: unexpected parent_generation_ids = %v", i, gen.ParentGenerationIDs)
					}
					continue
				}
				if len(gen.ParentGenerationIDs) != len(wantIdxs) {
					t.Fatalf("gen[%d]: got %d parents, want %d", i, len(gen.ParentGenerationIDs), len(wantIdxs))
				}
				for j, idx := range wantIdxs {
					if gen.ParentGenerationIDs[j] != gens[idx].ID {
						t.Errorf("gen[%d].ParentGenerationIDs[%d] = %q, want gen[%d].ID = %q",
							i, j, gen.ParentGenerationIDs[j], idx, gens[idx].ID)
					}
				}
				if wantName, ok := tt.wantAgentNames[i]; ok && gen.AgentName != wantName {
					t.Errorf("gen[%d].AgentName = %q, want %q", i, gen.AgentName, wantName)
				}
			}
		})
	}
}

func TestProcess_EffectiveVersionStableAcrossToolSubsets(t *testing.T) {
	lines := []transcript.Line{
		makeUserLine("first"),
		makeAssistantLine("claude-sonnet-4-20250514", 20, []transcript.ContentBlock{
			{Type: "tool_use", ID: "tu_a", Name: "Read", Input: json.RawMessage(`{"path":"a"}`)},
		}, "end_turn"),
		makeUserLine("second"),
		makeAssistantLine("claude-sonnet-4-20250514", 20, []transcript.ContentBlock{
			{Type: "tool_use", ID: "tu_b", Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`)},
		}, "end_turn"),
	}

	st := &state.Session{}
	gens, _ := Process(lines, st, Options{SessionID: "sess-1"}, nil)

	if len(gens) != 2 {
		t.Fatalf("got %d generations, want 2", len(gens))
	}
	if gens[0].EffectiveVersion == "" {
		t.Fatalf("gen[0].EffectiveVersion is empty; expected raw line.Version")
	}
	if gens[0].EffectiveVersion != gens[1].EffectiveVersion {
		t.Fatalf("EffectiveVersion mismatch across turns: %q vs %q", gens[0].EffectiveVersion, gens[1].EffectiveVersion)
	}
	if gens[0].EffectiveVersion != gens[0].AgentVersion {
		t.Fatalf("EffectiveVersion %q should equal AgentVersion %q", gens[0].EffectiveVersion, gens[0].AgentVersion)
	}
}

func TestProcess_UserPromptRedaction(t *testing.T) {
	tests := []struct {
		name                string
		redactor            *redact.Redactor
		skipPromptRedaction bool
		wantRedact          bool
	}{
		{name: "with redactor", redactor: redact.New(), wantRedact: true},
		{name: "without redactor", redactor: nil, wantRedact: false},
		{name: "opt-out exports the prompt unredacted", redactor: redact.New(), skipPromptRedaction: true, wantRedact: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := []transcript.Line{
				makeUserLine("my token is glc_abcdefghijklmnopqrstuvwx"),
				makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
					{Type: "text", Text: "assistant saw glc_abcdefghijklmnopqrstuvwx"},
				}, "end_turn"),
			}

			st := &state.Session{}
			gens, _ := Process(lines, st, Options{
				SessionID:           "sess-1",
				SkipPromptRedaction: tt.skipPromptRedaction,
			}, tt.redactor)

			if gens[0].Input == nil {
				t.Fatal("expected Input to be present")
			}

			input := gens[0].Input[0].Parts[0].Text
			if tt.wantRedact {
				if strings.Contains(input, "glc_abcdefghijklmnopqrstuvwx") {
					t.Errorf("unredacted token in prompt: %q", input)
				}
				if !strings.Contains(input, "[REDACTED:grafana-cloud-token]") {
					t.Errorf("missing redaction marker: %q", input)
				}
			} else {
				if !strings.Contains(input, "glc_abcdefghijklmnopqrstuvwx") {
					t.Errorf("expected raw token in prompt: %q", input)
				}
			}

			// The opt-out covers the prompt only. Assistant text keeps its
			// redaction whenever a redactor is configured.
			output := gens[0].Output[0].Parts[0].Text
			wantOutputRedacted := tt.redactor != nil
			if got := strings.Contains(output, "[REDACTED:grafana-cloud-token]"); got != wantOutputRedacted {
				t.Errorf("assistant text redacted = %v, want %v: %q", got, wantOutputRedacted, output)
			}
		})
	}
}

// TestCoalesce_AnsweredToolUse covers the transcripts where Claude Code leaves
// stop_reason null on every assistant line: every subagent transcript, and
// every main-thread transcript from versions 2.0.62 to 2.1.63. Without the
// tool_result completion rule those runs map to nothing.
func TestCoalesce_AnsweredToolUse(t *testing.T) {
	sidechain := func(l transcript.Line) transcript.Line {
		l.IsSidechain = true
		l.AttributionAgent = "general-purpose"
		return l
	}

	tests := []struct {
		name           string
		lines          []transcript.Line
		wantLines      int
		wantOffset     int64
		wantStopReason string
	}{
		{
			name: "answered tool_use completes the turn",
			lines: func() []transcript.Line {
				prompt := sidechain(makeUserLine("inspect the repo"))
				frag1 := sidechain(makeAssistantFragment("req-side", 4, []transcript.ContentBlock{
					{Type: "text", Text: "Looking."},
				}, ""))
				frag1.EndOffset = 150
				frag2 := sidechain(makeAssistantFragment("req-side", 4, []transcript.ContentBlock{
					{Type: "tool_use", ID: "tu_side", Name: "Read", Input: json.RawMessage(`{"file_path":"x.go"}`)},
				}, ""))
				frag2.EndOffset = 250
				result := sidechain(makeToolResultLine("tu_side", "file contents"))
				result.EndOffset = 350
				return []transcript.Line{prompt, frag1, frag2, result}
			}(),
			wantLines:      2,
			wantOffset:     250,
			wantStopReason: "tool_use",
		},
		{
			name: "unanswered tool_use waits for its result",
			lines: func() []transcript.Line {
				prompt := sidechain(makeUserLine("inspect the repo"))
				frag := sidechain(makeAssistantFragment("req-side", 4, []transcript.ContentBlock{
					{Type: "tool_use", ID: "tu_side", Name: "Read", Input: json.RawMessage(`{}`)},
				}, ""))
				frag.EndOffset = 150
				return []transcript.Line{prompt, frag}
			}(),
			wantLines:  0,
			wantOffset: 0,
		},
		{
			// A main-thread turn is completed by the same rule. Versions 2.0.62
			// to 2.1.63 wrote stop_reason null there too, and a tool_result only
			// exists because the assistant message that called the tool was
			// finished.
			name: "a main-thread turn with an answered tool_use completes",
			lines: func() []transcript.Line {
				prompt := makeUserLine("inspect the repo")
				frag1 := makeAssistantFragment("req-main", 4, []transcript.ContentBlock{
					{Type: "text", Text: "Looking."},
				}, "")
				frag1.EndOffset = 100
				frag2 := makeAssistantFragment("req-main", 4, []transcript.ContentBlock{
					{Type: "tool_use", ID: "tu_main", Name: "Read", Input: json.RawMessage(`{}`)},
				}, "")
				frag2.EndOffset = 150
				result := makeToolResultLine("tu_main", "file contents")
				result.EndOffset = 250
				return []transcript.Line{prompt, frag1, frag2, result}
			}(),
			wantLines:      2,
			wantOffset:     150,
			wantStopReason: "tool_use",
		},
		{
			name: "an unanswered main-thread turn waits",
			lines: func() []transcript.Line {
				prompt := makeUserLine("inspect the repo")
				frag := makeAssistantFragment("req-main", 4, []transcript.ContentBlock{
					{Type: "tool_use", ID: "tu_main", Name: "Read", Input: json.RawMessage(`{}`)},
				}, "")
				frag.EndOffset = 150
				return []transcript.Line{prompt, frag}
			}(),
			wantLines:  0, // nothing is safe until the turn is known to be complete
			wantOffset: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines, offset := Coalesce(tt.lines)
			if len(lines) != tt.wantLines {
				t.Fatalf("got %d lines, want %d", len(lines), tt.wantLines)
			}
			if offset != tt.wantOffset {
				t.Fatalf("offset = %d, want %d", offset, tt.wantOffset)
			}
			if tt.wantStopReason == "" {
				return
			}
			var msg transcript.AssistantMessage
			if err := json.Unmarshal(lines[len(lines)-1].Message, &msg); err != nil {
				t.Fatal(err)
			}
			if msg.StopReason != tt.wantStopReason {
				t.Fatalf("StopReason = %q, want %q", msg.StopReason, tt.wantStopReason)
			}
			if len(msg.Content) != 2 || msg.Content[1].Type != "tool_use" {
				t.Fatalf("merged content = %+v, want text plus tool_use", msg.Content)
			}
		})
	}
}

// TestCoalesceSession_WholeSession covers the importer's reader: a transcript
// on disk is complete, so its last turn is kept even when nothing marks it
// finished. A subagent run ends in a plain-text answer with stop_reason null
// and no tool call, which is exactly that case.
func TestCoalesceSession_WholeSession(t *testing.T) {
	prompt := makeUserLine("summarize the repo")
	prompt.EndOffset = 50
	call := makeAssistantFragment("req-1", 4, []transcript.ContentBlock{
		{Type: "tool_use", ID: "tu_1", Name: "Read", Input: json.RawMessage(`{}`)},
	}, "")
	call.EndOffset = 150
	result := makeToolResultLine("tu_1", "file contents")
	result.EndOffset = 250
	answer := makeAssistantFragment("req-2", 9, []transcript.ContentBlock{
		{Type: "text", Text: "Here is the summary."},
	}, "")
	answer.EndOffset = 350
	lines := []transcript.Line{prompt, call, result, answer}

	live, _ := Coalesce(lines)
	if len(live) != 2 {
		t.Fatalf("Coalesce kept %d lines, want 2 (everything after the last complete turn is held back)", len(live))
	}

	whole := CoalesceSession(lines)
	if len(whole) != 4 {
		t.Fatalf("CoalesceSession kept %d lines, want 4", len(whole))
	}
	gens, _ := Process(whole, &state.Session{}, Options{SessionID: "sess"}, nil)
	if len(gens) != 2 {
		t.Fatalf("got %d generations, want 2", len(gens))
	}
	last := gens[len(gens)-1]
	if len(last.Output) != 1 || last.Output[0].Parts[0].Text != "Here is the summary." {
		t.Fatalf("final turn output = %+v, want the plain-text answer", last.Output)
	}
}

func TestProcess_SidechainAgentName(t *testing.T) {
	tests := []struct {
		name             string
		sidechain        bool
		attributionAgent string
		// agentName is Options.AgentName: the caller's per-run override, blank
		// for the default.
		agentName string
		want      string
	}{
		{name: "main thread", want: "claude-code"},
		{name: "sidechain with a type", sidechain: true, attributionAgent: "General-Purpose", want: "claude-code/general-purpose"},
		{name: "sidechain without a type", sidechain: true, want: "claude-code"},
		{name: "override on the main thread", agentName: "claude-code-e2e", want: "claude-code-e2e"},
		{
			name: "override on a sidechain keeps the suffix", sidechain: true,
			attributionAgent: "General-Purpose", agentName: "claude-code-e2e",
			want: "claude-code-e2e/general-purpose",
		},
		{name: "override is trimmed", agentName: "  spaced  ", want: "spaced"},
		{name: "blank override keeps the default", agentName: "   ", want: "claude-code"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line := makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
				{Type: "text", Text: "done"},
			}, "end_turn")
			line.IsSidechain = tt.sidechain
			line.AttributionAgent = tt.attributionAgent

			gens, _ := Process([]transcript.Line{makeUserLine("go"), line}, &state.Session{},
				Options{SessionID: "sess-1", AgentName: tt.agentName}, nil)
			if len(gens) != 1 {
				t.Fatalf("got %d generations, want 1", len(gens))
			}
			if gens[0].AgentName != tt.want {
				t.Fatalf("AgentName = %q, want %q", gens[0].AgentName, tt.want)
			}
		})
	}
}

// TestProcess_SuppressSyntheticSubagentToolCallIDs covers the import case where
// the subagent's own transcript is mapped separately. Keeping the synthetic
// summary as well would show the same subagent run twice.
func TestProcess_SuppressSyntheticSubagentToolCallIDs(t *testing.T) {
	spawn := makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
		{Type: "tool_use", ID: "tu_agent", Name: "Agent", Input: json.RawMessage(`{"subagent_type":"explorer"}`)},
	}, "tool_use")
	lines := []transcript.Line{
		makeUserLine("explore"),
		spawn,
		makeToolResultLine("tu_agent", "subagent summary"),
	}

	tests := []struct {
		name      string
		suppress  map[string]bool
		agentName string
		wantGens  int
		wantAgent string
	}{
		{name: "live capture keeps the summary", wantGens: 2, wantAgent: "claude-code/explorer"},
		{name: "import suppresses the summary", suppress: map[string]bool{"tu_agent": true}, wantGens: 1},
		{name: "an unrelated id suppresses nothing", suppress: map[string]bool{"tu_other": true}, wantGens: 2, wantAgent: "claude-code/explorer"},
		{
			// The synthesised subagent generation is a second copy of the name
			// literal, so it needs its own case.
			name: "override renames the synthesised subagent", agentName: "claude-code-e2e",
			wantGens: 2, wantAgent: "claude-code-e2e/explorer",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gens, _ := Process(lines, &state.Session{}, Options{
				SessionID:                            "sess-1",
				AgentName:                            tt.agentName,
				SuppressSyntheticSubagentToolCallIDs: tt.suppress,
			}, nil)
			if len(gens) != tt.wantGens {
				t.Fatalf("got %d generations, want %d", len(gens), tt.wantGens)
			}
			if tt.wantAgent == "" {
				return
			}
			if gens[len(gens)-1].AgentName != tt.wantAgent {
				t.Fatalf("AgentName = %q, want %q", gens[len(gens)-1].AgentName, tt.wantAgent)
			}
		})
	}
}

// TestProcessHonorsAgentVersionOverride pins the AGENTO11Y_AGENT_VERSION
// path: the override replaces the transcript's version on both fields, and
// a blank override leaves the transcript's version alone.
func TestProcessHonorsAgentVersionOverride(t *testing.T) {
	lines := []transcript.Line{
		makeUserLine("What is Go?"),
		makeAssistantLine("claude-sonnet-4-20250514", 50, []transcript.ContentBlock{
			{Type: "text", Text: "A language."},
		}, "end_turn"),
	}

	gens, _ := Process(lines, &state.Session{}, Options{SessionID: "sess-1", AgentVersion: "9.9.9"}, nil)
	if len(gens) != 1 {
		t.Fatalf("got %d gens, want 1", len(gens))
	}
	if gens[0].AgentVersion != "9.9.9" || gens[0].EffectiveVersion != "9.9.9" {
		t.Fatalf("AgentVersion = %q, EffectiveVersion = %q; want the override on both", gens[0].AgentVersion, gens[0].EffectiveVersion)
	}

	gens, _ = Process(lines, &state.Session{}, Options{SessionID: "sess-1"}, nil)
	if gens[0].AgentVersion != "1.0.0" || gens[0].EffectiveVersion != "1.0.0" {
		t.Fatalf("AgentVersion = %q, EffectiveVersion = %q; want the transcript version without an override", gens[0].AgentVersion, gens[0].EffectiveVersion)
	}
}

// TestProcessBoundsToolResultContent pins the export bound on tool results.
// Tool inputs have been capped at maxToolInputLen since the first release;
// results were not, and a single large one, a file read or a subagent's
// retrieval, could push the generation past the SDK's payload limit.
func TestProcessBoundsToolResultContent(t *testing.T) {
	huge := strings.Repeat("x", mapperutil.MaxToolResultBytes+100)
	blocks := []transcript.UserContentBlock{{
		Type:       "tool_result",
		ToolUseID:  "tu_1",
		RawContent: json.RawMessage(`"` + huge + `"`),
	}}
	blocksJSON, _ := json.Marshal(blocks)
	msg := transcript.UserMessage{Role: "user", Content: blocksJSON}
	raw, _ := json.Marshal(msg)
	toolResultLine := transcript.Line{Type: "user", SessionID: "sess-1", Message: raw}

	lines := []transcript.Line{
		makeUserLine("read the file"),
		makeAssistantLine("claude-sonnet-4-20250514", 30, []transcript.ContentBlock{
			{Type: "tool_use", ID: "tu_1", Name: "Read", Input: json.RawMessage(`{}`)},
		}, "tool_use"),
		toolResultLine,
		makeAssistantLine("claude-sonnet-4-20250514", 40, []transcript.ContentBlock{
			{Type: "text", Text: "Done."},
		}, "end_turn"),
	}

	st := &state.Session{}
	gens, _ := Process(lines, st, Options{SessionID: "sess-1"}, redact.New())
	if len(gens) != 2 {
		t.Fatalf("got %d gens, want 2", len(gens))
	}
	content := gens[1].Input[0].Parts[0].ToolResult.Content
	if !strings.HasSuffix(content, " [truncated]") {
		t.Fatalf("tool result content was not bounded: %d bytes", len(content))
	}
	if len(content) > mapperutil.MaxToolResultBytes+len(" [truncated]") {
		t.Fatalf("tool result content is %d bytes, want at most %d plus the marker", len(content), mapperutil.MaxToolResultBytes)
	}
}

func TestProcess_PushedRefs(t *testing.T) {
	assistant := makeAssistantLine("claude-sonnet-4-20250514", 10, []transcript.ContentBlock{
		{Type: "tool_use", ID: "push_1", Name: "Bash", Input: json.RawMessage(`{"command":"git push -q"}`)},
		{Type: "tool_use", ID: "push_2", Name: "Bash", Input: json.RawMessage(`{"command":"git -C /b push"}`)},
		{Type: "tool_use", ID: "ls", Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`)},
		{Type: "tool_use", ID: "read", Name: "Read", Input: json.RawMessage(`{"file_path":"push.go"}`)},
	}, "tool_use")
	// One block per result, in call order: makeMultiToolResultLine ranges over
	// a map, and the packed value keeps the order results arrive in.
	var blocks []transcript.UserContentBlock
	for _, r := range [][2]string{{"push_1", ""}, {"push_2", "To https://github.com/o/b.git"}, {"ls", "push.go"}, {"read", "package push"}} {
		content, _ := json.Marshal(r[1])
		blocks = append(blocks, transcript.UserContentBlock{Type: "tool_result", ToolUseID: r[0], RawContent: content})
	}
	blocksJSON, _ := json.Marshal(blocks)
	msgJSON, _ := json.Marshal(transcript.UserMessage{Role: "user", Content: blocksJSON})
	results := transcript.Line{Type: "user", SessionID: "sess-1", EndOffset: 100, Message: msgJSON}

	type call struct{ cwd, command, output string }
	var calls []call
	opts := Options{SessionID: "sess-1", ContentCapture: agento11y.ContentCaptureModeFull}
	opts.PushedRefs = func(cwd, command, output string) []gitbranch.Ref {
		calls = append(calls, call{cwd, command, output})
		if command == "git push -q" {
			return []gitbranch.Ref{{Repo: "o/a", Branch: "main", SHA: "abc"}}
		}
		return []gitbranch.Ref{{Repo: "o/b", Branch: "feat"}}
	}
	gens, _ := Process([]transcript.Line{assistant, results}, &state.Session{}, opts, nil)
	if got, want := gens[0].Tags[autotag.KeyPushes], "o/a:main@abc o/b:feat@"; got != want {
		t.Fatalf("%s = %q, want %q", autotag.KeyPushes, got, want)
	}
	want := []call{
		{"/projects/test", "git push -q", ""},
		{"/projects/test", "git -C /b push", "To https://github.com/o/b.git"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("PushedRefs calls = %+v, want %+v", calls, want)
	}

	opts.PushedRefs = nil
	gens, _ = Process([]transcript.Line{assistant, results}, &state.Session{}, opts, nil)
	if _, ok := gens[0].Tags[autotag.KeyPushes]; ok {
		t.Fatalf("tag set without PushedRefs: %v", gens[0].Tags)
	}

	opts.PushedRefs = func(string, string, string) []gitbranch.Ref { return nil }
	gens, _ = Process([]transcript.Line{assistant, results}, &state.Session{}, opts, nil)
	if _, ok := gens[0].Tags[autotag.KeyPushes]; ok {
		t.Fatalf("tag set when nothing was pushed: %v", gens[0].Tags)
	}
}

// TestProcess_PushedRefsResultInLaterBatch covers a Stop that reads the
// transcript before the call's result lands: the generation is exported in
// this batch, so the call is resolved without output instead of never.
func TestProcess_PushedRefsResultInLaterBatch(t *testing.T) {
	assistant := makeAssistantLine("claude-sonnet-4-20250514", 10, []transcript.ContentBlock{
		{Type: "tool_use", ID: "push", Name: "Bash", Input: json.RawMessage(`{"command":"git push -q"}`)},
	}, "tool_use")
	var outputs []string
	opts := Options{SessionID: "sess-1", PushedRefs: func(_, _, output string) []gitbranch.Ref {
		outputs = append(outputs, output)
		return []gitbranch.Ref{{Repo: "o/n", Branch: "main", SHA: "abc"}}
	}}
	gens, _ := Process([]transcript.Line{assistant}, &state.Session{}, opts, nil)
	if got := gens[0].Tags[autotag.KeyPushes]; got != "o/n:main@abc" {
		t.Fatalf("%s = %q, want o/n:main@abc", autotag.KeyPushes, got)
	}
	if !reflect.DeepEqual(outputs, []string{""}) {
		t.Fatalf("PushedRefs outputs = %q, want one call without output", outputs)
	}

	// The next batch starts with the held-back result and no call to match.
	gens, _ = Process([]transcript.Line{makeToolResultLine("push", "")}, &state.Session{}, opts, nil)
	if len(gens) != 0 || len(outputs) != 1 {
		t.Fatalf("later batch: %d generations, %d calls; want none and no second call", len(gens), len(outputs))
	}
}

func TestProcess_PushedRefsUnansweredInCallOrder(t *testing.T) {
	var content []transcript.ContentBlock
	for _, id := range []string{"c", "a", "d", "b"} {
		content = append(content, transcript.ContentBlock{Type: "tool_use", ID: id, Name: "Bash", Input: json.RawMessage(`{"command":"git push ` + id + `"}`)})
	}
	assistant := makeAssistantLine("claude-sonnet-4-20250514", 10, content, "tool_use")
	opts := Options{SessionID: "sess-1", PushedRefs: func(_, command, _ string) []gitbranch.Ref {
		return []gitbranch.Ref{{Repo: "o/n", Branch: strings.TrimPrefix(command, "git push ")}}
	}}
	for range 20 {
		gens, _ := Process([]transcript.Line{assistant}, &state.Session{}, opts, nil)
		if got := gens[0].Tags[autotag.KeyPushes]; got != "o/n:c@ o/n:a@ o/n:d@ o/n:b@" {
			t.Fatalf("%s = %q, want the calls in order", autotag.KeyPushes, got)
		}
	}
}

// TestProcess_PushedRefsResolvesUnsettledCalls covers calls that may still
// be running when the batch is mapped: a background call, answered before its
// command ends, and an unanswered call in a subagent transcript, which can be
// finished with its result held back for the next batch. Both are read, so a
// finished push is not lost, but the commit is dropped because the read can
// come before the command's own commit. A settled call keeps its commit.
func TestProcess_PushedRefsResolvesUnsettledCalls(t *testing.T) {
	background := makeAssistantLine("claude-sonnet-4-20250514", 10, []transcript.ContentBlock{
		{Type: "tool_use", ID: "bg", Name: "Bash", Input: json.RawMessage(`{"command":"git push bg","run_in_background":true}`)},
	}, "tool_use")
	subagent := onSidechain(makeAssistantLine("claude-sonnet-4-20250514", 10, []transcript.ContentBlock{
		{Type: "tool_use", ID: "sub", Name: "Bash", Input: json.RawMessage(`{"command":"git push sub"}`)},
	}, "tool_use"))
	foreground := makeAssistantLine("claude-sonnet-4-20250514", 10, []transcript.ContentBlock{
		{Type: "tool_use", ID: "fg", Name: "Bash", Input: json.RawMessage(`{"command":"git push fg"}`)},
	}, "tool_use")
	type call struct{ command, output string }
	var calls []call
	opts := Options{SessionID: "sess-1", PushedRefs: func(_, command, output string) []gitbranch.Ref {
		calls = append(calls, call{command, output})
		return []gitbranch.Ref{{Repo: "o/n", Branch: strings.TrimPrefix(command, "git push "), SHA: "abc"}}
	}}
	lines := []transcript.Line{background, makeToolResultLine("bg", "Command running in background"), subagent, foreground}
	gens, _ := Process(lines, &state.Session{}, opts, nil)
	want := []call{{"git push bg", "Command running in background"}, {"git push sub", ""}, {"git push fg", ""}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("PushedRefs calls = %+v, want %+v", calls, want)
	}
	got := []string{gens[0].Tags[autotag.KeyPushes], gens[1].Tags[autotag.KeyPushes], gens[2].Tags[autotag.KeyPushes]}
	if !slices.Equal(got, []string{"o/n:bg@", "o/n:sub@", "o/n:fg@abc"}) {
		t.Fatalf("%s values = %q", autotag.KeyPushes, got)
	}
}

// TestProcess_PushedRefsMovedToBackground covers a call that did not ask to
// run in the background but was moved there once it ran long: its result
// line carries a background task ID, so the commit is dropped.
func TestProcess_PushedRefsMovedToBackground(t *testing.T) {
	assistant := makeAssistantLine("claude-sonnet-4-20250514", 10, []transcript.ContentBlock{
		{Type: "tool_use", ID: "slow", Name: "Bash", Input: json.RawMessage(`{"command":"git push"}`)},
	}, "tool_use")
	result := makeToolResultLine("slow", "")
	result.ToolUseResult.BackgroundTaskID = "b1"
	opts := Options{SessionID: "sess-1", PushedRefs: func(string, string, string) []gitbranch.Ref {
		return []gitbranch.Ref{{Repo: "o/n", Branch: "main", SHA: "abc"}}
	}}
	gens, _ := Process([]transcript.Line{assistant, result}, &state.Session{}, opts, nil)
	if got := gens[0].Tags[autotag.KeyPushes]; got != "o/n:main@" {
		t.Fatalf("%s = %q, want the branch without its commit", autotag.KeyPushes, got)
	}
}
