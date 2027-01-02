package mapper

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
)

const (
	claudeNestedSessionValue = "nested-session-placeholder"
	claudeNestedBenignOp     = "list-files"
)

// TestToolInputJSONRemovesNestedJSONSecrets checks Claude Code tool arguments.
// The generation builder and the span helper share ToolInputJSON.
func TestToolInputJSONRemovesNestedJSONSecrets(t *testing.T) {
	block := transcript.ContentBlock{
		Type:  "tool_use",
		ID:    "call-1",
		Name:  "shell",
		Input: claudeNestedToolJSON(t),
	}
	redactor := redact.New()
	got := ToolInputJSON(block, redactor)
	assertClaudeNestedSessionRemoved(t, string(got))

	output := buildOutput([]transcript.ContentBlock{block}, redactor)
	if len(output) != 1 || output[0].Parts[0].ToolCall == nil {
		t.Fatalf("tool call was not exported: %+v", output)
	}
	assertClaudeNestedSessionRemoved(t, string(output[0].Parts[0].ToolCall.InputJSON))
}

func claudeNestedToolJSON(t *testing.T) json.RawMessage {
	t.Helper()
	inner, err := json.Marshal(map[string]string{
		"cookie":        claudeNestedSessionValue,
		"authorization": claudeNestedSessionValue,
		"session_token": claudeNestedSessionValue,
		"op":            claudeNestedBenignOp,
	})
	if err != nil {
		t.Fatal(err)
	}
	outer, err := json.Marshal(map[string]string{"stdout": string(inner)})
	if err != nil {
		t.Fatal(err)
	}
	return outer
}

func assertClaudeNestedSessionRemoved(t *testing.T, payload string) {
	t.Helper()
	if strings.Contains(payload, claudeNestedSessionValue) {
		t.Fatalf("nested session value remained in tool arguments: %s", payload)
	}
	if !strings.Contains(payload, claudeNestedBenignOp) {
		t.Fatalf("tool arguments lost non-secret content: %s", payload)
	}
	if !json.Valid([]byte(payload)) {
		t.Fatalf("tool arguments are not JSON: %s", payload)
	}
}
