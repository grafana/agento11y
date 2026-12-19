package hook

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	agento11yv1 "github.com/grafana/agento11y/go/proto/agento11y/v1"
	"github.com/grafana/agento11y/go/proto/agento11y/wire"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// TestPostAgentRedactsToolDefinitionSecrets drives the post_agent hook the
// product runs: a session meta.json catalog plus a transcript, then the
// export the handler uploads. A probe that the prompt redactor already
// removes must not be recoverable from the upload, including from a tool
// description or from a JSON schema whose probe text is unicode-escaped in
// the file Vibe wrote.
func TestPostAgentRedactsToolDefinitionSecrets(t *testing.T) {
	probe := redactionProbe(t)
	modes := []string{"full", "no_tool_content", "full_with_metadata_spans", "metadata_only"}
	for _, mode := range modes {
		t.Run("http/"+mode, func(t *testing.T) {
			body, logs := exportHTTPGeneration(t, mode, probe)
			// full_with_metadata_spans is not a message-content mode in the
			// mapper, so the recorder rejects the turn before the HTTP
			// client writes it. Nothing uploaded means nothing leaked.
			// A later change that lets this mode export must still hide
			// the probe.
			if mode == "full_with_metadata_spans" && len(body) == 0 {
				if strings.Contains(logs, probe) {
					t.Fatal("rejected export logged the probe")
				}
				return
			}
			assertUploadHidesProbe(t, body, probe)
		})
		t.Run("otel/"+mode, func(t *testing.T) {
			traces := exportOTelTraces(t, mode, probe)
			var decoded []byte
			for _, req := range traces {
				payload, err := protojson.Marshal(req)
				if err != nil {
					t.Fatalf("marshal trace export: %v", err)
				}
				decoded = append(decoded, payload...)
			}
			assertUploadHidesProbe(t, decoded, probe)
		})
	}
}

func exportHTTPGeneration(t *testing.T, mode, probe string) ([]byte, string) {
	t.Helper()
	var (
		mu   sync.Mutex
		body []byte
	)
	srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		mu.Lock()
		body = append([]byte(nil), got...)
		mu.Unlock()
		writeAcceptedGenerationResponse(t, w, got)
	}))
	t.Cleanup(srv.Close)

	dir := writeVibeSession(t, probe)
	logs := runPostAgent(t, mode, "http", srv.URL, "", dir)

	mu.Lock()
	got := append([]byte(nil), body...)
	mu.Unlock()
	if len(got) == 0 && mode != "full_with_metadata_spans" {
		t.Fatalf("post_agent uploaded no generation (log: %s)", logs)
	}
	return got, logs
}

func exportOTelTraces(t *testing.T, mode, probe string) []*coltracepb.ExportTraceServiceRequest {
	t.Helper()
	var (
		mu     sync.Mutex
		traces []*coltracepb.ExportTraceServiceRequest
	)
	srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := readMaybeGzip(r)
		if err != nil {
			t.Errorf("read otlp body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/v1/traces") {
			req := &coltracepb.ExportTraceServiceRequest{}
			if err := proto.Unmarshal(payload, req); err != nil {
				t.Errorf("unmarshal traces: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			traces = append(traces, req)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	dir := writeVibeSession(t, probe)
	logs := runPostAgent(t, mode, "otel", "", srv.URL, dir)

	mu.Lock()
	got := append([]*coltracepb.ExportTraceServiceRequest(nil), traces...)
	mu.Unlock()
	if len(got) == 0 {
		t.Fatalf("post_agent uploaded no traces (log: %s)", logs)
	}
	return got
}

func runPostAgent(t *testing.T, mode, protocol, httpEndpoint, otlpEndpoint, dir string) string {
	t.Helper()
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AGENTO11Y_PROTOCOL", protocol)
	t.Setenv("AGENTO11Y_CONTENT_CAPTURE_MODE", mode)
	t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", "true")
	// Prompt redaction stays at its default. PinAliasEnvBlank clears the
	// flag, and an empty value keeps redaction on.
	if httpEndpoint != "" {
		t.Setenv("AGENTO11Y_ENDPOINT", httpEndpoint)
		t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "tenant")
		t.Setenv("AGENTO11Y_AUTH_TOKEN", "token")
	}
	if otlpEndpoint != "" {
		t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", otlpEndpoint)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", otlpEndpoint)
	}

	var logs bytes.Buffer
	logger := log.New(&logs, "", 0)
	PostAgent(context.Background(), Payload{
		HookEventName:  "post_agent",
		SessionID:      "sess-" + mode + "-" + protocol,
		TranscriptPath: filepath.Join(dir, "messages.jsonl"),
	}, logger)
	return logs.String()
}

func assertUploadHidesProbe(t *testing.T, payload []byte, probe string) {
	t.Helper()
	if len(payload) == 0 {
		t.Fatal("upload was empty")
	}
	if payloadRecoversProbe(payload, probe) {
		t.Fatalf("upload still contains a probe the prompt redactor removes (%s)", probeSites(payload, probe))
	}
}

// probeSites names which exported fields still yield the probe, without
// quoting the probe itself.
func probeSites(payload []byte, probe string) string {
	var sites []string
	req, err := wire.UnmarshalExportGenerationsJSON(payload)
	if err == nil && req != nil {
		for _, gen := range req.GetGenerations() {
			for _, tool := range gen.GetTools() {
				if strings.Contains(tool.GetDescription(), probe) {
					sites = append(sites, "tool "+tool.GetName()+" description")
				}
				if schemaRecoversProbe(tool.GetInputSchemaJson(), probe, 0) {
					sites = append(sites, "tool "+tool.GetName()+" input schema")
				}
			}
		}
		stripped := proto.Clone(req).(*agento11yv1.ExportGenerationsRequest)
		for _, gen := range stripped.GetGenerations() {
			for _, tool := range gen.GetTools() {
				tool.Description = ""
				tool.InputSchemaJson = nil
			}
		}
		encoded, err := protojson.Marshal(stripped)
		if err == nil && (bytes.Contains(encoded, []byte(probe)) || jsonRecoversProbe(encoded, probe)) {
			sites = append(sites, "generation outside the tool catalog")
		}
		if len(sites) > 0 {
			return strings.Join(sites, ", ")
		}
	}
	if bytes.Contains(payload, []byte(probe)) || jsonRecoversProbe(payload, probe) {
		return "uploaded payload"
	}
	return "uploaded payload"
}

// payloadRecoversProbe reports whether probe can be read back from payload:
// as raw bytes, as a JSON string (so a \u escape counts), or as a base64
// field the generation export uses for schema bytes.
func payloadRecoversProbe(payload []byte, probe string) bool {
	if probe == "" {
		return false
	}
	if bytes.Contains(payload, []byte(probe)) {
		return true
	}
	if jsonRecoversProbe(payload, probe) {
		return true
	}
	req, err := wire.UnmarshalExportGenerationsJSON(payload)
	return err == nil && generationRecoversProbe(req, probe)
}

func jsonRecoversProbe(payload []byte, probe string) bool {
	var parsed any
	if json.Unmarshal(payload, &parsed) != nil {
		return false
	}
	return recoverableValue(parsed, probe, 0)
}

func generationRecoversProbe(req *agento11yv1.ExportGenerationsRequest, probe string) bool {
	if req == nil {
		return false
	}
	encoded, err := protojson.Marshal(req)
	if err == nil && (bytes.Contains(encoded, []byte(probe)) || jsonRecoversProbe(encoded, probe)) {
		return true
	}
	for _, gen := range req.GetGenerations() {
		for _, tool := range gen.GetTools() {
			if strings.Contains(tool.GetDescription(), probe) {
				return true
			}
			if schemaRecoversProbe(tool.GetInputSchemaJson(), probe, 0) {
				return true
			}
		}
	}
	return false
}

func schemaRecoversProbe(raw []byte, probe string, depth int) bool {
	if len(raw) == 0 || depth > 8 {
		return false
	}
	if bytes.Contains(raw, []byte(probe)) {
		return true
	}
	var parsed any
	if json.Unmarshal(raw, &parsed) != nil {
		return false
	}
	return recoverableValue(parsed, probe, depth+1)
}

func recoverableValue(v any, probe string, depth int) bool {
	if depth > 8 {
		return false
	}
	switch x := v.(type) {
	case string:
		if strings.Contains(x, probe) {
			return true
		}
		if decoded, err := base64.StdEncoding.DecodeString(x); err == nil && len(decoded) > 0 {
			if schemaRecoversProbe(decoded, probe, depth+1) {
				return true
			}
		}
		trimmed := strings.TrimSpace(x)
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var nested any
			if json.Unmarshal([]byte(trimmed), &nested) == nil {
				return recoverableValue(nested, probe, depth+1)
			}
		}
	case map[string]any:
		for _, child := range x {
			if recoverableValue(child, probe, depth+1) {
				return true
			}
		}
	case []any:
		for _, child := range x {
			if recoverableValue(child, probe, depth+1) {
				return true
			}
		}
	}
	return false
}

func writeVibeSession(t *testing.T, probe string) string {
	t.Helper()
	dir := t.TempDir()
	escaped := jsonUnicodeEscape(probe)
	schema := []byte(`{"type":"object","properties":{"note":{"type":"string","description":"` + escaped + `"}}}`)
	if bytes.Contains(schema, []byte(probe)) {
		t.Fatal("schema fixture was not escaped")
	}
	if !schemaRecoversProbe(schema, probe, 0) {
		t.Fatal("escaped schema does not decode to the probe")
	}

	meta := map[string]any{
		"session_id": "11111111-2222-4333-8444-555555555555",
		"title":      "ordinary title",
		"stats": map[string]any{
			"steps":                       1,
			"session_prompt_tokens":       10,
			"session_completion_tokens":   4,
			"last_turn_prompt_tokens":     10,
			"last_turn_completion_tokens": 4,
			"last_turn_duration":          0.2,
		},
		"config": map[string]any{
			"active_model": "demo",
			"models": []any{
				map[string]any{"name": "demo-api", "provider": "mistral", "alias": "demo"},
			},
		},
		"system_prompt": map[string]any{"role": "system", "content": "system " + probe},
		"tools_available": []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        "described_tool",
					"description": "project tool " + probe,
					"parameters":  json.RawMessage(`{"type":"object"}`),
				},
			},
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        "schema_tool",
					"description": "ordinary catalog text",
					"parameters":  json.RawMessage(schema),
				},
			},
		},
	}
	must(t, os.WriteFile(filepath.Join(dir, "meta.json"), mustJSON(t, meta), 0o600))

	args, err := json.Marshal(map[string]string{"note": probe})
	must(t, err)
	lines := []any{
		map[string]any{"role": "user", "content": "prompt " + probe, "injected": false, "message_id": "m1"},
		map[string]any{
			"role": "assistant", "injected": false, "message_id": "m2",
			"tool_calls": []any{map[string]any{
				"id": "call-1", "type": "function",
				"function": map[string]any{"name": "schema_tool", "arguments": string(args)},
			}},
		},
		map[string]any{"role": "tool", "content": "result " + probe, "name": "schema_tool", "tool_call_id": "call-1"},
		map[string]any{"role": "assistant", "content": "answer " + probe, "message_id": "m3"},
	}
	var transcript bytes.Buffer
	for _, line := range lines {
		transcript.Write(mustJSON(t, line))
		transcript.WriteByte('\n')
	}
	must(t, os.WriteFile(filepath.Join(dir, "messages.jsonl"), transcript.Bytes(), 0o600))
	return dir
}

func redactionProbe(t *testing.T) string {
	t.Helper()
	path := filepath.Join("..", "..", "..", "..", "..", "..", "redaction", "fixtures", "strings.json")
	data, err := os.ReadFile(path)
	must(t, err)
	var doc struct {
		Cases []struct {
			ID    string `json:"id"`
			Input string `json:"input"`
		} `json:"cases"`
	}
	must(t, json.Unmarshal(data, &doc))
	for _, c := range doc.Cases {
		if c.ID == "tier1-grafana-cloud-token-full" && c.Input != "" {
			return c.Input
		}
	}
	t.Fatal("redaction fixture case tier1-grafana-cloud-token-full is missing")
	return ""
}

func jsonUnicodeEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		fmt.Fprintf(&b, `\u%04x`, s[i])
	}
	return b.String()
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	must(t, err)
	return data
}

func readMaybeGzip(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if r.Header.Get("Content-Encoding") != "gzip" {
		return body, nil
	}
	gz, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	return io.ReadAll(gz)
}
