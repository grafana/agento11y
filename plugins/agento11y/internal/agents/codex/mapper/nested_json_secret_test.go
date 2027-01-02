package mapper

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/fragment"
)

const (
	codexNestedSessionValue = "nested-session-placeholder"
	codexNestedBenignOp     = "list-files"
)

// TestMapFullRemovesNestedJSONSecrets checks live Codex capture. Full mode
// exports tool arguments and tool results through the shared JSON redactor.
func TestMapFullRemovesNestedJSONSecrets(t *testing.T) {
	payload := codexNestedToolJSON(t)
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
	assertCodexNestedSessionRemoved(t, string(raw))
}

func codexNestedToolJSON(t *testing.T) json.RawMessage {
	t.Helper()
	inner, err := json.Marshal(map[string]string{
		"cookie":        codexNestedSessionValue,
		"authorization": codexNestedSessionValue,
		"session_token": codexNestedSessionValue,
		"op":            codexNestedBenignOp,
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

func assertCodexNestedSessionRemoved(t *testing.T, payload string) {
	t.Helper()
	if strings.Contains(payload, codexNestedSessionValue) {
		t.Fatalf("nested session value remained in generation: %s", payload)
	}
	if !strings.Contains(payload, codexNestedBenignOp) {
		t.Fatalf("generation dropped non-secret tool content: %s", payload)
	}
}
