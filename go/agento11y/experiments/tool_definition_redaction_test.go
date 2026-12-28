package experiments

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	agento11y "github.com/grafana/agento11y/go/agento11y"
	agento11yv1 "github.com/grafana/agento11y/go/proto/agento11y/v1"
	"github.com/grafana/agento11y/go/proto/agento11y/wire"
	"google.golang.org/protobuf/proto"
)

func TestExperimentsClientDefaultRedactionKeepsToolDefinitionsOutOfExport(t *testing.T) {
	placeholders := []namedPlaceholder{
		{name: "tool description", value: toolDescriptionSecret},
		{name: "tool schema token", value: toolSchemaTokenSecret},
		{name: "tool schema credential field", value: toolSchemaFieldSecret},
	}
	tool := agento11y.ToolDefinition{
		Name:        "lookup",
		Description: "Example credential " + toolDescriptionSecret,
		Type:        "function",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"note":{"type":"string","description":"` + toolSchemaTokenSecret + `"}},"api_key":"` + toolSchemaFieldSecret + `"}`),
	}
	recorded := generationWithToolSecret(tool)

	capture := &generationCapture{}
	server := httptest.NewServer(capture)
	t.Cleanup(server.Close)

	// RedactSecrets is left unset, so the experiments client installs the
	// built-in generation sanitizer itself.
	client, err := NewClient(ClientOptions{
		Endpoint:    server.URL,
		IngestToken: "ingest-placeholder",
	})
	if err != nil {
		t.Fatalf("new experiments client: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Shutdown(context.Background())
	})

	cases := []struct {
		name  string
		start agento11y.GenerationStart
		gen   agento11y.Generation
	}{
		{
			name: "tools on the recorded generation",
			start: agento11y.GenerationStart{
				ID:    "exp-gen-tool-def",
				Model: agento11y.ModelRef{Provider: "openai", Name: "gpt-5"},
			},
			gen: recorded,
		},
		{
			name: "tools copied from the generation start",
			start: agento11y.GenerationStart{
				ID:    "exp-gen-tool-seed",
				Model: agento11y.ModelRef{Provider: "openai", Name: "gpt-5"},
				Tools: []agento11y.ToolDefinition{tool},
			},
			gen: generationWithToolSecret(agento11y.ToolDefinition{}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capture.reset()
			if err := client.Core().ExportGeneration(context.Background(), tc.start, tc.gen); err != nil {
				t.Fatalf("export generation: %v", err)
			}
			request := capture.request(t)
			if len(request.GetGenerations()) != 1 {
				t.Fatalf("exported %d generations", len(request.GetGenerations()))
			}
			gen := request.GetGenerations()[0]
			if !toolResultRedacted(gen, placeholders) {
				t.Fatal("tool result still exposes a placeholder, so the default experiments sanitizer did not run on a field it already covers")
			}
			if names := generationRevealedPlaceholders(gen, placeholders); len(names) > 0 {
				t.Errorf("exported generation still exposes placeholders: %s", strings.Join(names, ", "))
			}
		})
	}
}

const (
	toolDescriptionSecret = "glc_descriptionplaceholdersecret"
	toolSchemaTokenSecret = "glc_schemaplaceholdersecretvalue"
	toolSchemaFieldSecret = "schema-placeholder-value"
)

type namedPlaceholder struct {
	name  string
	value string
}

func generationWithToolSecret(tool agento11y.ToolDefinition) agento11y.Generation {
	gen := agento11y.Generation{
		Model: agento11y.ModelRef{Provider: "openai", Name: "gpt-5"},
		Output: []agento11y.Message{
			{Role: agento11y.RoleAssistant, Parts: []agento11y.Part{{Kind: agento11y.PartKindText, Text: "done"}}},
			{Role: agento11y.RoleTool, Parts: []agento11y.Part{{
				Kind: agento11y.PartKindToolResult,
				ToolResult: &agento11y.ToolResult{
					ToolCallID: "call-1",
					Name:       "lookup",
					Content: "result " + toolDescriptionSecret + " " + toolSchemaTokenSecret +
						` {"api_key":"` + toolSchemaFieldSecret + `"}`,
				},
			}}},
		},
		Usage: agento11y.TokenUsage{InputTokens: 1, OutputTokens: 1},
	}
	if tool.Name != "" {
		gen.Tools = []agento11y.ToolDefinition{tool}
	}
	return gen
}

type generationCapture struct {
	mu   sync.Mutex
	body []byte
}

func (c *generationCapture) reset() {
	c.mu.Lock()
	c.body = nil
	c.mu.Unlock()
}

func (c *generationCapture) request(t *testing.T) *agento11yv1.ExportGenerationsRequest {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.body) == 0 {
		t.Fatal("generation export request was not captured")
	}
	request, err := wire.UnmarshalExportGenerationsJSON(c.body)
	if err != nil {
		t.Fatalf("decode generation export: %v", err)
	}
	return request
}

func (c *generationCapture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	request, err := wire.UnmarshalExportGenerationsJSON(body)
	if err != nil {
		http.Error(w, "decode", http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	c.body = append([]byte(nil), body...)
	c.mu.Unlock()

	results := make([]*agento11yv1.ExportGenerationResult, len(request.GetGenerations()))
	for i, generation := range request.GetGenerations() {
		results[i] = &agento11yv1.ExportGenerationResult{
			GenerationId: generation.GetId(),
			Accepted:     true,
		}
	}
	payload, err := wire.MarshalExportGenerationsResponseJSON(&agento11yv1.ExportGenerationsResponse{Results: results})
	if err != nil {
		http.Error(w, "encode", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", wire.ContentTypeJSON)
	_, _ = w.Write(payload)
}

func toolResultRedacted(gen *agento11yv1.Generation, placeholders []namedPlaceholder) bool {
	found := false
	for _, message := range gen.GetOutput() {
		for _, part := range message.GetParts() {
			result := part.GetToolResult()
			if result == nil {
				continue
			}
			found = true
			blob := result.GetContent() + "\n" + string(result.GetContentJson())
			if revealedPlaceholder(blob, placeholders) != "" {
				return false
			}
		}
	}
	return found
}

func generationRevealedPlaceholders(gen *agento11yv1.Generation, placeholders []namedPlaceholder) []string {
	var blobs []string
	for _, tool := range gen.GetTools() {
		blobs = append(blobs, tool.GetDescription(), string(tool.GetInputSchemaJson()))
	}
	raw, err := proto.Marshal(gen)
	if err != nil {
		return []string{"unreadable generation"}
	}
	blobs = append(blobs, string(raw))
	var names []string
	for _, placeholder := range placeholders {
		if revealedPlaceholder(strings.Join(blobs, "\n"), []namedPlaceholder{placeholder}) != "" {
			names = append(names, placeholder.name)
		}
	}
	return names
}

func revealedPlaceholder(text string, placeholders []namedPlaceholder) string {
	return revealedPlaceholderDepth(text, placeholders, 0)
}

func revealedPlaceholderDepth(text string, placeholders []namedPlaceholder, depth int) string {
	if depth > 6 {
		return ""
	}
	for _, placeholder := range placeholders {
		if placeholder.value != "" && strings.Contains(text, placeholder.value) {
			return placeholder.name
		}
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	if decoded, ok := decodeBase64(trimmed); ok {
		if name := revealedPlaceholderDepth(decoded, placeholders, depth+1); name != "" {
			return name
		}
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
		if name := valueRevealsPlaceholder(parsed, placeholders, depth+1); name != "" {
			return name
		}
	}
	return ""
}

func valueRevealsPlaceholder(value any, placeholders []namedPlaceholder, depth int) string {
	if depth > 6 {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return revealedPlaceholderDepth(typed, placeholders, depth+1)
	case []any:
		for _, item := range typed {
			if name := valueRevealsPlaceholder(item, placeholders, depth+1); name != "" {
				return name
			}
		}
	case map[string]any:
		for key, item := range typed {
			if name := revealedPlaceholderDepth(key, placeholders, depth+1); name != "" {
				return name
			}
			if name := valueRevealsPlaceholder(item, placeholders, depth+1); name != "" {
				return name
			}
		}
	}
	return ""
}

func decodeBase64(text string) (string, bool) {
	if len(text) < 16 || len(text)%4 != 0 {
		return "", false
	}
	for _, decode := range []func(string) ([]byte, error){
		base64.StdEncoding.DecodeString,
		base64.RawStdEncoding.DecodeString,
	} {
		decoded, err := decode(text)
		if err != nil || len(decoded) == 0 {
			continue
		}
		return string(decoded), true
	}
	return "", false
}
