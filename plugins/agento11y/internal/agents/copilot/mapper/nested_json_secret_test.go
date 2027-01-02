package mapper

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/fragment"
)

const (
	copilotNestedSessionValue = "nested-session-placeholder"
	copilotNestedBenignOp     = "list-files"
)

// TestMapFullRemovesNestedJSONSecrets checks live Copilot capture. Full mode
// exports tool arguments and tool results through the shared JSON redactor.
func TestMapFullRemovesNestedJSONSecrets(t *testing.T) {
	payload := copilotNestedToolJSON(t)
	got := Map(Inputs{
		Fragment: &fragment.Fragment{
			SessionID: "sess",
			TurnID:    "turn",
			Model:     "gpt-5.5",
			Tools: []fragment.ToolRecord{{
				ToolName:     "shell",
				ToolUseID:    "tool-1",
				ToolInput:    payload,
				ToolResponse: payload,
			}},
		},
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            time.Unix(1, 0),
	})
	raw, err := json.Marshal(got.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), copilotNestedSessionValue) {
		t.Fatalf("nested session value remained in generation: %s", raw)
	}
	if !strings.Contains(string(raw), copilotNestedBenignOp) {
		t.Fatalf("generation dropped non-secret tool content: %s", raw)
	}
}

func copilotNestedToolJSON(t *testing.T) json.RawMessage {
	t.Helper()
	inner, err := json.Marshal(map[string]string{
		"cookie":        copilotNestedSessionValue,
		"authorization": copilotNestedSessionValue,
		"session_token": copilotNestedSessionValue,
		"op":            copilotNestedBenignOp,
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
