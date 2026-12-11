package entry

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
)

func TestLocalCost_SingleConversation(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	t1 := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	seedLocalConversation(t, stateHome,
		agento11y.Generation{
			ID:                "gen-1",
			ConversationID:    "conv-cost-1",
			ConversationTitle: "Token usage test",
			AgentName:         "claude-code",
			Model:             agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4-5"},
			StartedAt:         t1,
			CompletedAt:       t1.Add(time.Second),
			Input:             []agento11y.Message{agento11y.UserTextMessage("costprobe alpha")},
			Output:            []agento11y.Message{agento11y.AssistantTextMessage("done")},
			Usage: agento11y.TokenUsage{
				InputTokens:           1_000,
				CacheReadInputTokens:  500,
				CacheWriteInputTokens: 200,
				OutputTokens:          300,
			},
		},
		agento11y.Generation{
			ID:                "gen-2",
			ConversationID:    "conv-cost-1",
			ConversationTitle: "Token usage test",
			AgentName:         "claude-code",
			Model:             agento11y.ModelRef{Provider: "openai", Name: "gpt-5.4"},
			StartedAt:         t1.Add(time.Minute),
			CompletedAt:       t1.Add(time.Minute + time.Second),
			Input:             []agento11y.Message{agento11y.UserTextMessage("follow up")},
			Output:            []agento11y.Message{agento11y.AssistantTextMessage("ok")},
			Usage: agento11y.TokenUsage{
				InputTokens:  400,
				OutputTokens: 100,
			},
		},
	)

	// Text output with --by-model
	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"local", "cost", "conv-cost-1", "--by-model"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("local cost text exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	text := stdout.String()
	for _, want := range []string{"Conversation: conv-cost-1", "Tokens:       2500 total", "By model:", "claude-sonnet-4-5", "gpt-5.4"} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %q in text output:\n%s", want, text)
		}
	}

	// JSON output
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "cost", "conv-cost-1", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("local cost json exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	var res localThreadCostResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode json: %v\n%s", err, stdout.String())
	}
	if res.Unit != "tokens" || res.ID != "conv-cost-1" || res.TotalTokens != 2500 || res.Calls != 2 {
		t.Fatalf("unexpected json result: %+v", res)
	}
	if len(res.ByModel) != 2 || res.ByModel[0].Model != "claude-sonnet-4-5" || res.ByModel[0].TotalTokens != 2000 {
		t.Fatalf("unexpected by_model: %+v", res.ByModel)
	}
}

func TestLocalCost_QueryAndLimit(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	t1 := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	seedLocalConversation(t, stateHome,
		agento11y.Generation{
			ID:                "q1",
			ConversationID:    "conv-q1",
			ConversationTitle: "First match",
			AgentName:         "codex",
			Model:             agento11y.ModelRef{Provider: "openai", Name: "gpt-5.4"},
			StartedAt:         t1,
			CompletedAt:       t1.Add(time.Second),
			Input:             []agento11y.Message{agento11y.UserTextMessage("costneedle costneedle")},
			Output:            []agento11y.Message{agento11y.AssistantTextMessage("ok")},
			Usage:             agento11y.TokenUsage{InputTokens: 600, OutputTokens: 100},
		},
		agento11y.Generation{
			ID:                "q2",
			ConversationID:    "conv-q2",
			ConversationTitle: "Second match",
			AgentName:         "codex",
			Model:             agento11y.ModelRef{Provider: "openai", Name: "gpt-5.4"},
			StartedAt:         t1.Add(time.Minute),
			CompletedAt:       t1.Add(time.Minute + time.Second),
			Input:             []agento11y.Message{agento11y.UserTextMessage("costneedle")},
			Output:            []agento11y.Message{agento11y.AssistantTextMessage("ok")},
			Usage:             agento11y.TokenUsage{InputTokens: 300, OutputTokens: 50},
		},
	)

	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"local", "cost", "--query", "costneedle", "--limit", "1", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("local cost --query exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	var out localQueryCostResult
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode query json: %v", err)
	}
	if out.MatchedCount != 2 || out.ReturnedCount != 1 || !out.Truncated || out.SubtotalTokens != 700 {
		t.Fatalf("unexpected query result: %+v", out)
	}
}

func TestLocalCost_EscapesMetadataAndReportsSkippedRecords(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	t1 := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	seedLocalConversation(t, stateHome,
		agento11y.Generation{
			ID:                "g1",
			ConversationID:    "conv-corrupt",
			ConversationTitle: "Escaped \x1b[31mtitle",
			AgentName:         "agent\x1b[32m",
			Model:             agento11y.ModelRef{Provider: "anthropic", Name: "claude\x1b[2Jbad"},
			StartedAt:         t1,
			CompletedAt:       t1.Add(time.Second),
			Input:             []agento11y.Message{agento11y.UserTextMessage("corruptprobe")},
			Output:            []agento11y.Message{agento11y.AssistantTextMessage("ok")},
			Usage:             agento11y.TokenUsage{InputTokens: 100, OutputTokens: 50},
		},
	)

	// Append one corrupt JSONL line to the conversation file.
	convPath := filepath.Join(stateHome, "agento11y", "local", local.ConversationsDir, "conv-corrupt.jsonl")
	f, err := os.OpenFile(convPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open conv file: %v", err)
	}
	if _, err := f.WriteString("{not valid json\n"); err != nil {
		_ = f.Close()
		t.Fatalf("append corrupt line: %v", err)
	}
	_ = f.Close()

	// Text output escapes control characters and warns on stderr + stdout.
	var stdout, stderr bytes.Buffer
	gotExit := withExit(t, func() {
		run([]string{"local", "cost", "conv-corrupt", "--by-model"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("local cost text exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	if strings.Contains(stdout.String(), "\x1b") || strings.Contains(stderr.String(), "\x1b") {
		t.Fatalf("raw ESC leaked: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "skipped 1 unparseable") {
		t.Fatalf("expected skipped record warning on stderr, got %q", stderr.String())
	}
	if !strings.Contains(stdout.String(), "1 unreadable record(s) skipped") {
		t.Fatalf("expected skipped record warning in text output:\n%s", stdout.String())
	}

	// JSON output surfaces skipped_records > 0.
	stdout.Reset()
	stderr.Reset()
	gotExit = withExit(t, func() {
		run([]string{"local", "cost", "conv-corrupt", "--json"}, strings.NewReader(""), &stdout, &stderr)
	})
	if gotExit != nil {
		t.Fatalf("local cost json exit = %d, stderr=%q", *gotExit, stderr.String())
	}
	var res localThreadCostResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if res.SkippedRecords != 1 {
		t.Fatalf("SkippedRecords = %d, want 1", res.SkippedRecords)
	}
}

func TestLocalCost_UsageErrors(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing target", []string{"local", "cost"}},
		{"both id and query", []string{"local", "cost", "conv-1", "--query", "foo"}},
		{"explicit empty query", []string{"local", "cost", "conv-1", "--query="}},
		{"negative limit", []string{"local", "cost", "--query", "foo", "--limit", "-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			gotExit := withExit(t, func() {
				run(tc.args, strings.NewReader(""), &stdout, &stderr)
			})
			if gotExit == nil || *gotExit != 2 {
				t.Fatalf("exit = %v, want 2 (stderr=%q)", gotExit, stderr.String())
			}
		})
	}
}

func TestLocalCost_MissingCorruptAndZeroMatch(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	t1 := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)
	seedLocalConversation(t, stateHome, agento11y.Generation{
		ID:             "g-1",
		ConversationID: "conv-ok",
		AgentName:      "codex",
		Model:          agento11y.ModelRef{Provider: "openai", Name: "gpt-5"},
		StartedAt:      t1,
		CompletedAt:    t1.Add(time.Second),
		Input:          []agento11y.Message{agento11y.UserTextMessage("costprobe")},
		Output:         []agento11y.Message{agento11y.AssistantTextMessage("done")},
		Usage: agento11y.TokenUsage{
			InputTokens:          200,
			OutputTokens:         50,
			CacheReadInputTokens: 100,
			ReasoningTokens:      20,
			TotalTokens:          250,
		},
	})

	convDir := filepath.Join(stateHome, "agento11y", "local", "conversations")
	if err := os.WriteFile(filepath.Join(convDir, "conv-broken.jsonl"), []byte("{\"generation\":null}\n"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}

	// Missing conversation -> exit 1.
	var stdout, stderr bytes.Buffer
	if got := withExit(t, func() {
		run([]string{"local", "cost", "conv-does-not-exist"}, strings.NewReader(""), &stdout, &stderr)
	}); got == nil || *got != 1 {
		t.Fatalf("missing conv exit = %v, want 1 (stderr=%q)", got, stderr.String())
	}

	// Corrupt-only conversation -> exit 1.
	stdout.Reset()
	stderr.Reset()
	if got := withExit(t, func() {
		run([]string{"local", "cost", "conv-broken"}, strings.NewReader(""), &stdout, &stderr)
	}); got == nil || *got != 1 || !strings.Contains(stderr.String(), "unreadable record") {
		t.Fatalf("corrupt conv exit=%v stderr=%q", got, stderr.String())
	}

	// Zero-match query -> exit 0 with empty notice and scan-wide skipped count.
	stdout.Reset()
	stderr.Reset()
	if got := withExit(t, func() {
		run([]string{"local", "cost", "--query", "nomatchterm"}, strings.NewReader(""), &stdout, &stderr)
	}); got != nil || !strings.Contains(stdout.String(), "No matching conversations.") || !strings.Contains(stdout.String(), "1 unreadable record(s) skipped") {
		t.Fatalf("zero-match query exit=%v stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}

	// Query --by-model text output includes per-model line.
	stdout.Reset()
	stderr.Reset()
	if got := withExit(t, func() {
		run([]string{"local", "cost", "--query", "costprobe", "--by-model"}, strings.NewReader(""), &stdout, &stderr)
	}); got != nil || !strings.Contains(stdout.String(), "gpt-5") {
		t.Fatalf("query --by-model exit=%v stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}
}
