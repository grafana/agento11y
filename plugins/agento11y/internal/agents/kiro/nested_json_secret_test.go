package kiro

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
)

const (
	kiroNestedSessionValue = "nested-session-placeholder"
	kiroNestedBenignOp     = "list-files"
)

// TestHookStoresNestedJSONSecretsRedacted checks the Kiro hook. Full capture
// writes tool arguments and tool results to the local session file, then
// exports that stored turn.
func TestHookStoresNestedJSONSecretsRedacted(t *testing.T) {
	setupHook(t)
	t.Setenv("AGENTO11Y_CONTENT_CAPTURE_MODE", "full")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "full")

	objectPayload := kiroNestedJSON(t, map[string]string{
		"cookie":        kiroNestedSessionValue,
		"authorization": kiroNestedSessionValue,
		"session_token": kiroNestedSessionValue,
		"op":            kiroNestedBenignOp,
	})
	arrayPayload := kiroNestedJSON(t, []map[string]string{{
		"set_cookie": kiroNestedSessionValue,
		"op":         kiroNestedBenignOp,
	}})
	body, err := json.Marshal(map[string]any{
		"hook_event_name": "postToolUse",
		"session_id":      "nested-json",
		"tool_name":       "shell",
		"tool_input":      objectPayload,
		"tool_response":   arrayPayload,
	})
	if err != nil {
		t.Fatal(err)
	}
	fire(t, string(body))

	stored, _, err := fragmentstore.ReadJSON[session](statePath("nested-json"))
	if err != nil {
		t.Fatal(err)
	}
	if stored == nil || len(stored.Turns) != 1 || len(stored.Turns[0].Tools) != 1 {
		t.Fatalf("tool payload was not stored: %+v", stored)
	}
	disk, err := json.Marshal(stored.Turns[0].Tools[0])
	if err != nil {
		t.Fatal(err)
	}
	assertKiroNestedSessionRemoved(t, string(disk))

	exportTurn = func(_ context.Context, sessionID string, tr turn, mode agento11y.ContentCaptureMode, _ *log.Logger) error {
		if sessionID != "nested-json" {
			t.Fatalf("session = %s", sessionID)
		}
		if mode != agento11y.ContentCaptureModeFull {
			t.Fatalf("export mode = %s, want full", mode)
		}
		_, gen := mapTurn(sessionID, tr, mode)
		raw, err := json.Marshal(gen)
		if err != nil {
			t.Fatal(err)
		}
		assertKiroNestedSessionRemoved(t, string(raw))
		return nil
	}
	fire(t, `{"hook_event_name":"stop","session_id":"nested-json"}`)
}

func kiroNestedJSON(t *testing.T, inner any) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(inner)
	if err != nil {
		t.Fatal(err)
	}
	outer, err := json.Marshal(map[string]string{"stdout": string(encoded)})
	if err != nil {
		t.Fatal(err)
	}
	return outer
}

func assertKiroNestedSessionRemoved(t *testing.T, payload string) {
	t.Helper()
	if strings.Contains(payload, kiroNestedSessionValue) {
		t.Fatalf("nested session value remained in stored tool payload: %s", payload)
	}
	if !strings.Contains(payload, kiroNestedBenignOp) {
		t.Fatalf("stored tool payload lost non-secret content: %s", payload)
	}
}
