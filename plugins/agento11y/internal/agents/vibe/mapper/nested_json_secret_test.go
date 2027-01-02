package mapper

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/vibe/transcript"
)

const (
	vibeNestedSessionValue = "nested-session-placeholder"
	vibeNestedBenignOp     = "list-files"
)

// TestMapFullRemovesNestedJSONSecrets checks Vibe tool arguments. The host
// already JSON-encodes function arguments, and full capture sends those bytes
// through the shared JSON redactor.
func TestMapFullRemovesNestedJSONSecrets(t *testing.T) {
	var call transcript.ToolCall
	call.ID = "call-1"
	call.Function.Name = "shell"
	call.Function.Arguments = string(vibeNestedToolJSON(t))
	got := Map(Inputs{
		SessionID: "sess",
		Lines: []transcript.Line{{
			Role:      "assistant",
			ToolCalls: []transcript.ToolCall{call},
		}},
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            time.Unix(1, 0),
	}, 1)
	raw, err := json.Marshal(got.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), vibeNestedSessionValue) {
		t.Fatalf("nested session value remained in generation: %s", raw)
	}
	if !strings.Contains(string(raw), vibeNestedBenignOp) {
		t.Fatalf("generation dropped non-secret tool content: %s", raw)
	}
}

func vibeNestedToolJSON(t *testing.T) json.RawMessage {
	t.Helper()
	inner, err := json.Marshal(map[string]string{
		"cookie":        vibeNestedSessionValue,
		"authorization": vibeNestedSessionValue,
		"session_token": vibeNestedSessionValue,
		"op":            vibeNestedBenignOp,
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
