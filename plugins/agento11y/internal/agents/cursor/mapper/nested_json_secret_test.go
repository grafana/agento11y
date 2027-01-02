package mapper

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
)

const (
	cursorNestedSessionValue = "nested-session-placeholder"
	cursorNestedBenignOp     = "list-files"
)

// TestMapFragmentFullRemovesNestedJSONSecrets checks live Grok Build capture.
// Full mode exports tool arguments and tool results through the shared JSON redactor.
func TestMapFragmentFullRemovesNestedJSONSecrets(t *testing.T) {
	payload := cursorNestedToolJSON(t)
	got := MapFragment(Inputs{
		Fragment: &fragment.Fragment{
			ConversationID: "conv-1",
			GenerationID:   "gen-1",
			Model:          "grok-4",
			Tools: []fragment.ToolRecord{{
				ToolName:   "shell",
				ToolUseID:  "tool-1",
				ToolInput:  payload,
				ToolOutput: payload,
				Status:     "completed",
			}},
		},
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            time.Unix(1, 0),
	})
	raw, err := json.Marshal(got.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), cursorNestedSessionValue) {
		t.Fatalf("nested session value remained in generation: %s", raw)
	}
	if !strings.Contains(string(raw), cursorNestedBenignOp) {
		t.Fatalf("generation dropped non-secret tool content: %s", raw)
	}
}

func cursorNestedToolJSON(t *testing.T) json.RawMessage {
	t.Helper()
	inner, err := json.Marshal(map[string]string{
		"cookie":        cursorNestedSessionValue,
		"authorization": cursorNestedSessionValue,
		"session_token": cursorNestedSessionValue,
		"op":            cursorNestedBenignOp,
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
