package history

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
)

func TestClaudeHistoryJSONToolResultSecretsDoNotReachExport(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", "false")
	home := t.TempDir()
	setHomeDir(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("AGENTO11Y_USER_ID", "history-test")

	object := map[string]any{
		"status":        "visible-tool-status",
		"authorization": "Basic placeholder-auth-value",
		"headers": map[string]any{
			"cookie":              "session=placeholder-cookie-value",
			"proxy-authorization": "Basic placeholder-proxy-value",
			"set-cookie":          "sid=placeholder-set-cookie-value",
		},
		"note": "export PASSWORD=placeholder-env-value",
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	const session = "sess-json-tool"
	root := t.TempDir()
	args, err := json.Marshal(map[string]any{"authorization": "argument-only-placeholder", "status": "visible-tool-status"})
	if err != nil {
		t.Fatal(err)
	}
	var input any
	if err := json.Unmarshal(args, &input); err != nil {
		t.Fatal(err)
	}
	body := claudeUserLine(session, "/work/repo", "2026-01-10T12:00:00Z", "check the response") +
		claudeAssistantLine(session, "/work/repo", "2026-01-10T12:00:01Z", "req-tools", "calling the tool", []map[string]any{
			{"type": "tool_use", "id": "call-object", "name": "WebFetch", "input": input},
			{"type": "tool_use", "id": "call-string", "name": "WebFetch", "input": input},
			{"type": "tool_use", "id": "call-blocks", "name": "WebFetch", "input": input},
		}) +
		claudeToolResultContentLine(session, "2026-01-10T12:00:02Z", []map[string]any{
			{"type": "tool_result", "tool_use_id": "call-object", "content": json.RawMessage(encoded)},
			{"type": "tool_result", "tool_use_id": "call-string", "content": string(encoded)},
			{"type": "tool_result", "tool_use_id": "call-blocks", "content": []any{map[string]any{"type": "text", "text": string(encoded)}}},
		}) +
		claudeAssistantLine(session, "/work/repo", "2026-01-10T12:00:03Z", "req-done", "done", nil)
	path := writeFile(t, filepath.Join(root, "-work-repo", session+".jsonl"), body)

	var mu sync.Mutex
	var raw []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		mu.Lock()
		raw = append(raw, payload...)
		mu.Unlock()
		var req struct {
			Generations []struct {
				ID string `json:"id"`
			} `json:"generations"`
		}
		if err := json.Unmarshal(payload, &req); err != nil {
			http.Error(w, "decode", http.StatusBadRequest)
			return
		}
		results := make([]map[string]any, 0, len(req.Generations))
		for _, gen := range req.Generations {
			results = append(results, map[string]any{"generation_id": gen.ID, "accepted": true})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(server.Close)

	exporter, cleanup, err := NewTargetExporter(t.Context(), Target{
		Endpoint: server.URL, Protocol: agento11y.GenerationExportProtocolHTTP, ContentMode: "full",
	}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = cleanup(ctx)
	})

	imp := claudeImporterAt(root)
	preview, ok, err := imp.Preview(t.Context(), path)
	if err != nil || !ok {
		t.Fatalf("Preview: ok=%v err=%v", ok, err)
	}
	result, err := RunImport(t.Context(), ImportOptions{
		Agent:    AgentClaudeCode,
		Sessions: []SessionPreview{preview},
		Importer: imp,
		Exporter: exporter,
		Ledger:   testLedger(t),
	})
	if err != nil {
		t.Fatalf("RunImport: %v", err)
	}
	if result.Imported == 0 || result.Failed != 0 {
		t.Fatalf("RunImport = %+v", result)
	}

	mu.Lock()
	exported := string(raw)
	mu.Unlock()
	if exported == "" {
		t.Fatal("history import exported no generation")
	}
	for _, secret := range []string{
		"Basic placeholder-auth-value",
		"session=placeholder-cookie-value",
		"Basic placeholder-proxy-value",
		"sid=placeholder-set-cookie-value",
		"argument-only-placeholder",
		"placeholder-env-value",
	} {
		if strings.Contains(exported, secret) {
			t.Errorf("exported history still contains %q", secret)
		}
	}
	if !strings.Contains(exported, "visible-tool-status") {
		t.Fatal("exported history dropped the non-secret tool result field")
	}
}

func claudeToolResultContentLine(sessionID, ts string, blocks []map[string]any) string {
	return claudeLine(map[string]any{
		"type":      "user",
		"sessionId": sessionID,
		"timestamp": ts,
		"message": map[string]any{
			"role":    "user",
			"content": blocks,
		},
	})
}
