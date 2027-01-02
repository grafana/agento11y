package local

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
)

const (
	localNestedSessionValue = "nested-session-placeholder"
	localNestedBenignOp     = "list-files"
)

// TestLocalModeFullCaptureStillRedactsNestedJSONSecrets checks the capture
// mode local launches force. That mode exports tool payloads, so a stringified
// header object must not keep a session value that the JSON redactor treats as
// secret when the key is at the top level.
func TestLocalModeFullCaptureStillRedactsNestedJSONSecrets(t *testing.T) {
	applied := LaunchEnv{Endpoint: "http://127.0.0.1:9", OTLPEndpoint: "http://127.0.0.1:9"}.Apply(nil)
	var modes []string
	for _, kv := range applied {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if key == envconfig.PreferredKey("CONTENT_CAPTURE_MODE") || key == envconfig.LegacyKey("CONTENT_CAPTURE_MODE") {
			modes = append(modes, value)
		}
	}
	if len(modes) != 2 {
		t.Fatalf("local mode set %d capture-mode values, want both spellings", len(modes))
	}
	for _, mode := range modes {
		if mode != "full" {
			t.Fatalf("local capture mode = %q, want full", mode)
		}
	}

	got := string(redact.New().ToolPayloadJSON(localNestedToolJSON(t)))
	if strings.Contains(got, localNestedSessionValue) {
		t.Fatalf("nested session value remained in tool payload captured at full: %s", got)
	}
	if !strings.Contains(got, localNestedBenignOp) {
		t.Fatalf("full capture dropped non-secret tool content: %s", got)
	}
}

func localNestedToolJSON(t *testing.T) json.RawMessage {
	t.Helper()
	inner, err := json.Marshal(map[string]string{
		"cookie":        localNestedSessionValue,
		"authorization": localNestedSessionValue,
		"session_token": localNestedSessionValue,
		"op":            localNestedBenignOp,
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
