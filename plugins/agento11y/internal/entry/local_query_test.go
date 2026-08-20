package entry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
)

func seedLocalConversation(t *testing.T, stateRoot string, gens ...agento11y.Generation) {
	t.Helper()
	store, err := local.NewStorage(filepath.Join(stateRoot, "agento11y", "local"))
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	for _, g := range gens {
		raw, err := json.Marshal(g)
		if err != nil {
			t.Fatalf("marshal generation: %v", err)
		}
		rec := map[string]any{
			"received_at":     time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
			"generation_id":   g.ID,
			"conversation_id": g.ConversationID,
			"generation":      json.RawMessage(raw),
		}
		if err := store.Append(filepath.Join(local.ConversationsDir, g.ConversationID+".jsonl"), rec); err != nil {
			t.Fatalf("append generation: %v", err)
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("broken pipe")
}

func TestLocalSearchAndShow_MissingStateDirStaysAbsent(t *testing.T) {
	tmp := t.TempDir()
	stateHome := filepath.Join(tmp, "missing-state")
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "missing-config"))

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"local", "search", "anything", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("search exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	raw := stdout.String()
	if !strings.Contains(raw, `"hits": []`) {
		t.Fatalf("expected non-null empty hits array in raw JSON, got:\n%s", raw)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("decode search json: %v (raw=%q)", err, raw)
	}
	if len(envelope) != 2 || string(envelope["mode"]) != `"fts"` || string(envelope["hits"]) != `[]` {
		t.Fatalf("unexpected search JSON envelope (want exact HTTP parity): %v", envelope)
	}
	if _, err := os.Stat(stateHome); !os.IsNotExist(err) {
		t.Fatalf("stateHome was created by read-only search: err=%v", err)
	}

	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "show", "conv-missing"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit == nil || *gotExit != 1 {
		t.Fatalf("show missing exit = %v, want 1 (stderr=%q)", gotExit, stderr.String())
	}
	if _, err := os.Stat(stateHome); !os.IsNotExist(err) {
		t.Fatalf("stateHome was created by read-only show: err=%v", err)
	}
}

func TestLocalQueryWarnsAboutPendingHistory(t *testing.T) {
	state := t.TempDir()
	dir := filepath.Join(state, "agento11y", "local")
	_, receiver, err := local.EnsureHosted(t.Context(), dir, local.HostOptions{ConfigPath: filepath.Join(state, "config.env")})
	if err != nil || receiver == nil {
		t.Fatalf("start test receiver: %v", err)
	}
	if err := receiver.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	seedLocalConversation(t, state, agento11y.Generation{ID: "gen", ConversationID: "pending", ConversationTitle: "needle"})
	for _, cmd := range []string{"search", "show"} {
		t.Run(cmd, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			withExit(t, func() {
				if cmd == "search" {
					runLocalSearch([]string{"needle", "--json"}, dir, &stdout, &stderr)
				} else {
					runLocalShow([]string{"pending"}, dir, &stdout, &stderr)
				}
			})
			if !strings.Contains(stderr.String(), "local restart") || strings.Contains(stdout.String(), "local restart") {
				t.Fatalf("expected a warning on stderr only, stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
			if _, err := os.Stat(filepath.Join(dir, local.StatusFile)); !os.IsNotExist(err) {
				t.Fatalf("query started receiver: %v", err)
			}
		})
	}
}

func TestLocalSearchAndShow_EndToEnd(t *testing.T) {
	tmp := t.TempDir()
	stateHome := filepath.Join(tmp, "state")
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))

	longText := "    indented line\n" + strings.Repeat("details ", 120) + "\n"
	t1 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(2 * time.Minute)
	seedLocalConversation(t, stateHome,
		agento11y.Generation{
			ID:                "gen-1",
			ConversationID:    "conv-alpha",
			ConversationTitle: "Investigate retry backoff",
			AgentName:         "codex",
			Model:             agento11y.ModelRef{Provider: "openai", Name: "gpt-5"},
			StartedAt:         t1,
			CompletedAt:       t1.Add(3 * time.Second),
			Usage:             agento11y.TokenUsage{InputTokens: 1000, OutputTokens: 200},
			Input:             []agento11y.Message{agento11y.UserTextMessage("Check exponential backoff behavior")},
			Output:            []agento11y.Message{agento11y.AssistantTextMessage("Found backoff jitter bug.\n" + longText)},
		},
		agento11y.Generation{
			ID:                "gen-2",
			ConversationID:    "conv-alpha",
			ConversationTitle: "Investigate retry backoff",
			AgentName:         "codex",
			Model:             agento11y.ModelRef{Provider: "openai", Name: "gpt-5"},
			StartedAt:         t2,
			CompletedAt:       t2.Add(2 * time.Second),
			Usage:             agento11y.TokenUsage{InputTokens: 500, OutputTokens: 100},
			Input:             []agento11y.Message{agento11y.UserTextMessage("Run tests")},
			Output:            []agento11y.Message{agento11y.AssistantTextMessage("All tests pass")},
		},
	)

	// Search with flags after positional query (interspersed)
	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"local", "search", "backoff", "jitter", "--limit", "5", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("search exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	var searchOut struct {
		Mode string            `json:"mode"`
		Hits []local.SearchHit `json:"hits"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &searchOut); err != nil {
		t.Fatalf("decode search output: %v", err)
	}
	if searchOut.Mode != "fts" || len(searchOut.Hits) != 1 || searchOut.Hits[0].ID != "conv-alpha" || searchOut.Hits[0].GenerationID != "gen-1" {
		t.Fatalf("unexpected search hits: %+v", searchOut)
	}

	// Show bounded text output
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "show", "conv-alpha"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("show exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	text := stdout.String()
	if !strings.Contains(text, "Conversation: conv-alpha") || !strings.Contains(text, "Generation gen-1") || !strings.Contains(text, "long messages were truncated") {
		t.Fatalf("unexpected bounded show output:\n%s", text)
	}

	// Plain show --json matches local.ConversationDetail payload
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "show", "conv-alpha", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("show --json exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	var detail local.ConversationDetail
	if err := json.Unmarshal(stdout.Bytes(), &detail); err != nil {
		t.Fatalf("decode conversation detail json: %v", err)
	}
	if detail.ID != "conv-alpha" || detail.Title != "Investigate retry backoff" || len(detail.Generations) != 2 {
		t.Fatalf("unexpected conversation detail json: %+v", detail)
	}

	// --full --limit 1 caps generation count while preserving full untruncated text and whitespace
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "show", "conv-alpha", "--full", "--limit", "1"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("show --full --limit 1 exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	fullLimited := stdout.String()
	if !strings.Contains(fullLimited, "Generation gen-1") {
		t.Fatalf("missing gen-1 in --full --limit 1 output:\n%s", fullLimited)
	}
	if strings.Contains(fullLimited, "Generation gen-2") {
		t.Fatalf("--full must not override --limit 1:\n%s", fullLimited)
	}
	if !strings.Contains(fullLimited, "1 more generation(s) omitted (pass --limit 0 or --generation <id>)") {
		t.Fatalf("missing omitted notice in --full --limit 1 output:\n%s", fullLimited)
	}
	if !strings.Contains(fullLimited, longText) {
		t.Fatalf("--full did not preserve full text including leading indentation and trailing newline:\n%s", fullLimited)
	}

	// Show specific generation in JSON
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "show", "conv-alpha", "--generation", "gen-1", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("show --generation exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	var genOut struct {
		ID         string               `json:"id"`
		Generation local.GenerationView `json:"generation"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &genOut); err != nil {
		t.Fatalf("decode generation json: %v", err)
	}
	if genOut.ID != "conv-alpha" || genOut.Generation.GenerationID != "gen-1" {
		t.Fatalf("unexpected generation output: %+v", genOut)
	}

	// Trailing whitespace in conversation ID is not trimmed; shared validator rejects it
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "show", "conv-alpha "}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit == nil || *gotExit != 1 {
		t.Fatalf("show with trailing space exit = %v, want 1 (stderr=%q)", gotExit, stderr.String())
	}
}

func TestLocalShow_FlagValidation(t *testing.T) {
	tmp := t.TempDir()
	stateHome := filepath.Join(tmp, "state")
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))

	t1 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	seedLocalConversation(t, stateHome, agento11y.Generation{
		ID:             "-dash-gen",
		ConversationID: "conv-flags",
		AgentName:      "codex",
		StartedAt:      t1,
		CompletedAt:    t1.Add(time.Second),
		Input:          []agento11y.Message{agento11y.UserTextMessage("hi")},
		Output:         []agento11y.Message{agento11y.AssistantTextMessage("hello")},
	})

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "empty generation equals", args: []string{"local", "show", "conv-flags", "--generation="}},
		{name: "blank generation", args: []string{"local", "show", "conv-flags", "--generation", "   "}},
		{name: "generation eating json flag", args: []string{"local", "show", "conv-flags", "--generation", "--json"}},
		{name: "generation eating limit flag", args: []string{"local", "show", "conv-flags", "--generation", "--limit", "1"}},
		{name: "limit eating json flag", args: []string{"local", "search", "hi", "--limit", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(tc.args, strings.NewReader(""), &stdout, &stderr)
			})
			if gotExit == nil || *gotExit != 2 {
				t.Fatalf("args=%v exit = %v, want 2 (stdout=%q stderr=%q)", tc.args, gotExit, stdout.String(), stderr.String())
			}
		})
	}

	// Dash-prefixed generation ID works via --generation=<val>
	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"local", "show", "conv-flags", "--generation=-dash-gen", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("dash-prefixed generation exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	var genOut struct {
		Generation local.GenerationView `json:"generation"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &genOut); err != nil {
		t.Fatalf("decode dash-prefixed generation: %v", err)
	}
	if genOut.Generation.GenerationID != "-dash-gen" {
		t.Fatalf("generation_id = %q, want -dash-gen", genOut.Generation.GenerationID)
	}
}

func TestLocalSearch_DefaultLimitMatchesServer(t *testing.T) {
	tmp := t.TempDir()
	stateHome := filepath.Join(tmp, "state")
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))

	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for i := range 25 {
		ts := base.Add(time.Duration(i) * time.Minute)
		seedLocalConversation(t, stateHome, agento11y.Generation{
			ID:                fmt.Sprintf("g-%02d", i),
			ConversationID:    fmt.Sprintf("conv-%02d", i),
			ConversationTitle: fmt.Sprintf("Session %02d", i),
			AgentName:         "codex",
			StartedAt:         ts,
			CompletedAt:       ts.Add(time.Second),
			Input:             []agento11y.Message{agento11y.UserTextMessage("commonterm")},
			Output:            []agento11y.Message{agento11y.AssistantTextMessage("ok")},
		})
	}

	// Default limit is local.DefaultSearchLimit (100), so all 25 match
	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"local", "search", "commonterm", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("default search exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	var out struct {
		Hits []local.SearchHit `json:"hits"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode default search: %v", err)
	}
	if len(out.Hits) != 25 {
		t.Fatalf("default search hit count = %d, want 25", len(out.Hits))
	}

	// Custom --limit caps results
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "search", "commonterm", "--limit", "5", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("limited search exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	out.Hits = nil
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode limited search: %v", err)
	}
	if len(out.Hits) != 5 {
		t.Fatalf("limited search hit count = %d, want 5", len(out.Hits))
	}
}

func TestLocalQuery_TitlesToolResultsAndWriteErrors(t *testing.T) {
	tmp := t.TempDir()
	stateHome := filepath.Join(tmp, "state")
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))

	t1 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	rawTitle := "Line one\n  line\ttwo\n"
	seedLocalConversation(t, stateHome,
		agento11y.Generation{
			ID:                "gen-tool",
			ConversationID:    "conv-tools",
			ConversationTitle: rawTitle,
			AgentName:         "claude-code",
			StartedAt:         t1,
			CompletedAt:       t1.Add(time.Second),
			Input: []agento11y.Message{
				{
					Role: agento11y.RoleTool,
					Parts: []agento11y.Part{{
						Kind: agento11y.PartKindToolResult,
						ToolResult: &agento11y.ToolResult{
							ToolCallID: "toolu_abc123",
							Name:       "",
							Content:    "claude tool output needle",
						},
					}},
				},
			},
			Output: []agento11y.Message{
				{
					Role: agento11y.RoleAssistant,
					Parts: []agento11y.Part{{
						Kind: agento11y.PartKindToolCall,
						ToolCall: &agento11y.ToolCall{
							ID:        "toolu_xyz789",
							Name:      "Bash",
							InputJSON: json.RawMessage(`{"command":"ls"}`),
						},
					}},
				},
			},
		},
		agento11y.Generation{
			ID:                "gen-blank-title",
			ConversationID:    "conv-blank-title",
			ConversationTitle: "   \n\t  ",
			AgentName:         "claude-code",
			StartedAt:         t1.Add(time.Minute),
			CompletedAt:       t1.Add(time.Minute + time.Second),
			Input:             []agento11y.Message{agento11y.UserTextMessage("blanktitleterm")},
			Output:            []agento11y.Message{agento11y.AssistantTextMessage("done")},
		},
	)

	// Search text output collapses multiline title
	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"local", "search", "needle"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("search text exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	if !strings.Contains(stdout.String(), "conv-tools  Line one line two\n") {
		t.Fatalf("expected collapsed multiline title in search text:\n%s", stdout.String())
	}

	// Search JSON preserves raw title
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "search", "needle", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("search json exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	var searchOut struct {
		Hits []local.SearchHit `json:"hits"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &searchOut); err != nil {
		t.Fatalf("decode search json: %v", err)
	}
	if len(searchOut.Hits) != 1 || searchOut.Hits[0].Title != rawTitle {
		t.Fatalf("raw title not preserved in search json: %+v", searchOut.Hits)
	}

	// Whitespace-only title renders as (untitled) in text output
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "search", "blanktitleterm"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("blank-title search exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	if !strings.Contains(stdout.String(), "conv-blank-title  (untitled)\n") {
		t.Fatalf("expected (untitled) for whitespace-only title:\n%s", stdout.String())
	}

	// Show text output collapses title and renders Claude Code ToolCallID-only tool result cleanly
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "show", "conv-tools"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("show text exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	showText := stdout.String()
	if !strings.Contains(showText, "Title:        Line one line two\n") {
		t.Fatalf("expected collapsed title in show text:\n%s", showText)
	}
	if !strings.Contains(showText, "[tool_result] toolu_abc123: claude tool output needle") {
		t.Fatalf("expected ToolCallID label for empty-name tool result:\n%s", showText)
	}
	if !strings.Contains(showText, `[tool_call] Bash [toolu_xyz789]({"command":"ls"})`) {
		t.Fatalf("expected name [id] label for tool call:\n%s", showText)
	}

	// Text write errors exit 1 cleanly
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "search", "needle"}, strings.NewReader(""), failingWriter{}, &stderr)
	})
	if gotExit == nil || *gotExit != 1 {
		t.Fatalf("search write error exit = %v, want 1", gotExit)
	}

	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "show", "conv-tools"}, strings.NewReader(""), failingWriter{}, &stderr)
	})
	if gotExit == nil || *gotExit != 1 {
		t.Fatalf("show write error exit = %v, want 1", gotExit)
	}
}

func TestLocalQuery_EscapesMetadataAndPreservesGenIDWhitespace(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	t1 := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	seedLocalConversation(t, stateHome,
		agento11y.Generation{
			ID:                " g2 ",
			ConversationID:    "conv-meta-esc",
			ConversationTitle: "Safe title",
			AgentName:         "agent\x1b[31mred",
			Model:             agento11y.ModelRef{Provider: "anthropic", Name: "model\x1b[2Jclear"},
			StartedAt:         t1,
			CompletedAt:       t1.Add(time.Second),
			Input: []agento11y.Message{
				agento11y.UserTextMessage("metaescapeprobe"),
				{
					Role: agento11y.RoleTool,
					Parts: []agento11y.Part{{
						Kind: agento11y.PartKindToolResult,
						ToolResult: &agento11y.ToolResult{
							ToolCallID: "tc\x1b[33m1",
							Name:       "tool\x1b[32mres",
							Content:    "ok",
						},
					}},
				},
			},
			Output: []agento11y.Message{
				{
					Role: agento11y.RoleAssistant,
					Parts: []agento11y.Part{{
						Kind: agento11y.PartKindToolCall,
						ToolCall: &agento11y.ToolCall{
							ID:        "tc\x1b[33m1",
							Name:      "Bash\x1b[31m",
							InputJSON: json.RawMessage(`{"cmd":"true"}`),
						},
					}},
				},
			},
		},
	)

	// Search text must escape all control sequences in agent/model/gen metadata.
	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"local", "search", "metaescapeprobe"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("search exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	if strings.Contains(stdout.String(), "\x1b") {
		t.Fatalf("search text leaked raw ESC byte:\n%q", stdout.String())
	}

	// Show text must escape metadata and match the exact whitespace-padded generation ID.
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "show", "conv-meta-esc", "--generation", " g2 "}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("show --generation ' g2 ' exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	if strings.Contains(stdout.String(), "\x1b") {
		t.Fatalf("show text leaked raw ESC byte:\n%q", stdout.String())
	}
}

func TestLocalSearchAndShow_NegativeAndCorruptPaths(t *testing.T) {
	tmp := t.TempDir()
	stateHome := filepath.Join(tmp, "state")
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))

	t1 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	seedLocalConversation(t, stateHome, agento11y.Generation{
		ID:             "g-ok",
		ConversationID: "conv-valid",
		AgentName:      "codex",
		StartedAt:      t1,
		CompletedAt:    t1.Add(time.Second),
		Input:          []agento11y.Message{agento11y.UserTextMessage("hello")},
		Output:         []agento11y.Message{agento11y.AssistantTextMessage("world")},
	})

	// Write a corrupt-only conversation file (null generation + garbage line).
	convDir := filepath.Join(stateHome, "agento11y", "local", "conversations")
	if err := os.WriteFile(filepath.Join(convDir, "conv-corrupt.jsonl"), []byte("{\"generation\":null}\nnot-json\n"), 0o600); err != nil {
		t.Fatalf("write corrupt conversation: %v", err)
	}

	// Zero-match search text output.
	var stdout, stderr bytes.Buffer
	if got := withExit(t, func() {
		run([]string{"local", "search", "nonexistentterm"}, strings.NewReader(""), &stdout, &stderr)
	}); got != nil {
		t.Fatalf("zero-match search exit = %d, stderr=%q", *got, stderr.String())
	}
	if !strings.Contains(stdout.String(), "No matching conversations.") {
		t.Fatalf("expected empty search notice, got:\n%s", stdout.String())
	}

	// Usage errors (exit 2) and runtime errors (exit 1).
	cases := []struct {
		args     []string
		wantExit int
		wantErr  string
	}{
		{[]string{"local", "search"}, 2, "missing search query"},
		{[]string{"local", "search", "hello", "--limit", "-1"}, 2, "--limit must be >= 0"},
		{[]string{"local", "show"}, 2, "want exactly one conversation id"},
		{[]string{"local", "show", "a", "b"}, 2, "want exactly one conversation id"},
		{[]string{"local", "show", "conv-valid", "--generation", "missing-gen"}, 1, "not found"},
		{[]string{"local", "show", "conv-corrupt"}, 1, "unreadable record"},
	}
	for _, tc := range cases {
		stdout.Reset()
		stderr.Reset()
		got := withExit(t, func() {
			run(tc.args, strings.NewReader(""), &stdout, &stderr)
		})
		if got == nil || *got != tc.wantExit {
			t.Fatalf("args=%v exit = %v, want %d (stderr=%q)", tc.args, got, tc.wantExit, stderr.String())
		}
		if !strings.Contains(stderr.String(), tc.wantErr) {
			t.Fatalf("args=%v stderr = %q, want substring %q", tc.args, stderr.String(), tc.wantErr)
		}
	}
}
