package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

// nestedSessionValue is a stand-in for a session cookie, authorization
// header, or session token whose shape matches none of the text patterns.
const nestedSessionValue = "nested-session-placeholder"

// nestedBenignOp is ordinary tool content that must survive redaction.
const nestedBenignOp = "list-files"

// nestedObjectToolJSON is a tool payload whose string field is itself a JSON
// object with secret-bearing keys.
func nestedObjectToolJSON(t *testing.T) json.RawMessage {
	t.Helper()
	return nestJSONString(t, "stdout", map[string]string{
		"cookie":        nestedSessionValue,
		"authorization": nestedSessionValue,
		"session_token": nestedSessionValue,
		"op":            nestedBenignOp,
	})
}

// nestedArrayToolJSON is a tool payload whose string field is a JSON array of
// objects with a secret-bearing key.
func nestedArrayToolJSON(t *testing.T) json.RawMessage {
	t.Helper()
	return nestJSONString(t, "items", []map[string]string{{
		"set_cookie": nestedSessionValue,
		"op":         nestedBenignOp,
	}})
}

func nestJSONString(t *testing.T, field string, inner any) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(inner)
	if err != nil {
		t.Fatal(err)
	}
	outer, err := json.Marshal(map[string]string{field: string(encoded)})
	if err != nil {
		t.Fatal(err)
	}
	return outer
}

func assertNestedSessionRemoved(t *testing.T, payload string) {
	t.Helper()
	if strings.Contains(payload, nestedSessionValue) {
		t.Fatalf("nested session value remained in tool payload: %s", payload)
	}
	if !strings.Contains(payload, nestedBenignOp) {
		t.Fatalf("tool payload lost non-secret content: %s", payload)
	}
	if !json.Valid([]byte(payload)) {
		t.Fatalf("redacted tool payload is not JSON: %s", payload)
	}
}

// TestNestedJSONStringSecretsAreRemoved checks the shared JSON redactor: a
// string that decodes as an object or array is secret-bearing content, not
// prose, and values under cookie, authorization, session token, and set-cookie
// keys must not remain in the exported JSON.
func TestNestedJSONStringSecretsAreRemoved(t *testing.T) {
	r := New()
	for _, raw := range []json.RawMessage{nestedObjectToolJSON(t), nestedArrayToolJSON(t)} {
		for _, got := range []json.RawMessage{r.ToolPayloadJSON(raw), r.RedactJSON(raw)} {
			assertNestedSessionRemoved(t, string(got))
		}
	}
}
