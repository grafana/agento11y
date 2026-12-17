package agento11y

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	agento11yv1 "github.com/grafana/agento11y/go/proto/agento11y/v1"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/proto"
)

// Obvious placeholders. They match the built-in secret patterns, and they are
// not credentials. The description and schema token match the high-confidence
// token pattern. The schema field value matches only the JSON key/value pass
// that tool results already receive.
const (
	toolDescriptionSecret = "glc_descriptionplaceholdersecret"
	toolSchemaTokenSecret = "glc_schemaplaceholdersecretvalue"
	toolSchemaFieldSecret = "schema-placeholder-value"
)

type namedPlaceholder struct {
	name  string
	value string
}

func toolDefinitionPlaceholders() []namedPlaceholder {
	return []namedPlaceholder{
		{name: "tool description", value: toolDescriptionSecret},
		{name: "tool schema token", value: toolSchemaTokenSecret},
		{name: "tool schema credential field", value: toolSchemaFieldSecret},
	}
}

func toolDefinitionWithPlaceholders() ToolDefinition {
	return ToolDefinition{
		Name:        "lookup",
		Description: "Example credential " + toolDescriptionSecret,
		Type:        "function",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"note":{"type":"string","description":"` + toolSchemaTokenSecret + `"}},"api_key":"` + toolSchemaFieldSecret + `"}`),
	}
}

// generationWithToolDefinitionSecret puts the same placeholders in a tool
// result, which the sanitizer already rewrites, and in the tool definition.
func generationWithToolDefinitionSecret(tools []ToolDefinition) Generation {
	return Generation{
		Model: ModelRef{Provider: "openai", Name: "gpt-5"},
		Output: []Message{
			{Role: RoleAssistant, Parts: []Part{{Kind: PartKindText, Text: "done"}}},
			{Role: RoleTool, Parts: []Part{{
				Kind: PartKindToolResult,
				ToolResult: &ToolResult{
					ToolCallID: "call-1",
					Name:       "lookup",
					Content: "result " + toolDescriptionSecret + " " + toolSchemaTokenSecret +
						` {"api_key":"` + toolSchemaFieldSecret + `"}`,
				},
			}}},
		},
		Tools: tools,
		Usage: TokenUsage{InputTokens: 1, OutputTokens: 1},
	}
}

func TestSecretRedactionKeepsToolDefinitionsOutOfProtoExport(t *testing.T) {
	placeholders := toolDefinitionPlaceholders()
	cases := []struct {
		name  string
		start GenerationStart
		gen   Generation
	}{
		{
			name: "tools on the recorded generation",
			start: GenerationStart{
				ID:    "gen-tool-def",
				Model: ModelRef{Provider: "openai", Name: "gpt-5"},
			},
			gen: generationWithToolDefinitionSecret([]ToolDefinition{toolDefinitionWithPlaceholders()}),
		},
		{
			name: "tools copied from the generation start",
			start: GenerationStart{
				ID:    "gen-tool-seed",
				Model: ModelRef{Provider: "openai", Name: "gpt-5"},
				Tools: []ToolDefinition{toolDefinitionWithPlaceholders()},
			},
			gen: generationWithToolDefinitionSecret(nil),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exporter := &capturingGenerationExporter{}
			client := NewClient(Config{
				GenerationSanitizer: NewSecretRedactionSanitizer(SecretRedactionOptions{}),
				GenerationExport: GenerationExportConfig{
					QueueSize:      1,
					MaxRetries:     0,
					InitialBackoff: time.Millisecond,
					MaxBackoff:     time.Millisecond,
				},
				Tracer:                 noop.NewTracerProvider().Tracer("tool-definition-redaction"),
				Now:                    time.Now,
				testDisableWorker:      true,
				testGenerationExporter: exporter,
			})
			t.Cleanup(func() {
				_ = client.Shutdown(context.Background())
			})

			if err := client.ExportGeneration(context.Background(), tc.start, tc.gen); err != nil {
				t.Fatalf("export generation: %v", err)
			}

			exporter.mu.Lock()
			defer exporter.mu.Unlock()
			if len(exporter.requests) != 1 || len(exporter.requests[0].GetGenerations()) != 1 {
				t.Fatalf("exported %d requests", len(exporter.requests))
			}
			assertExportedGenerationHidesToolSecrets(t, exporter.requests[0].GetGenerations()[0], placeholders)
		})
	}
}

func TestSecretRedactionKeepsToolDefinitionsOutOfOTelExport(t *testing.T) {
	placeholders := toolDefinitionPlaceholders()
	cases := []struct {
		name  string
		start GenerationStart
		gen   Generation
	}{
		{
			name: "tools on the recorded generation",
			start: GenerationStart{
				Model: ModelRef{Provider: "openai", Name: "gpt-5"},
			},
			gen: generationWithToolDefinitionSecret([]ToolDefinition{toolDefinitionWithPlaceholders()}),
		},
		{
			name: "tools copied from the generation start",
			start: GenerationStart{
				Model: ModelRef{Provider: "openai", Name: "gpt-5"},
				Tools: []ToolDefinition{toolDefinitionWithPlaceholders()},
			},
			gen: generationWithToolDefinitionSecret(nil),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Leave content capture at the client default. That default keeps
			// tool descriptions and schemas on the span.
			client, recorder, _ := newOTelTestClient(t, func(cfg *Config) {
				cfg.ContentCapture = ContentCaptureModeDefault
				cfg.GenerationSanitizer = NewSecretRedactionSanitizer(SecretRedactionOptions{})
			})
			_, rec := client.StartGeneration(context.Background(), tc.start)
			rec.SetResult(tc.gen, nil)
			rec.End()
			if err := rec.Err(); err != nil {
				t.Fatalf("record generation: %v", err)
			}

			assertSpanHidesToolSecrets(t, onlySpan(t, recorder), placeholders)
		})
	}
}

func assertExportedGenerationHidesToolSecrets(t *testing.T, gen *agento11yv1.Generation, placeholders []namedPlaceholder) {
	t.Helper()
	if gen.GetId() == "" {
		t.Fatal("exported generation has no id")
	}
	if !exportedToolResultRedacted(gen, placeholders) {
		t.Fatal("tool result still exposes a placeholder, so the sanitizer did not run on a field it already covers")
	}
	if names := generationRevealedPlaceholders(gen, placeholders); len(names) > 0 {
		t.Errorf("exported generation still exposes placeholders: %s", strings.Join(names, ", "))
	}
}

func exportedToolResultRedacted(gen *agento11yv1.Generation, placeholders []namedPlaceholder) bool {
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
	return revealedPlaceholderNames(strings.Join(blobs, "\n"), placeholders)
}

func assertSpanHidesToolSecrets(t *testing.T, span sdktrace.ReadOnlySpan, placeholders []namedPlaceholder) {
	t.Helper()
	attrs := spanAttributeMapOf(span)
	output := attrs["gen_ai.output.messages"].AsString()
	if output == "" {
		t.Fatal("span is missing gen_ai.output.messages, so content capture did not keep generation content")
	}
	if revealedPlaceholder(output, placeholders) != "" {
		t.Fatal("span output still exposes a placeholder, so the sanitizer did not run on a field it already covers")
	}
	for key, value := range attrs {
		if names := revealedPlaceholderNames(value.Emit(), placeholders); len(names) > 0 {
			t.Errorf("span attribute %s still exposes placeholders: %s", key, strings.Join(names, ", "))
		}
	}
	for _, event := range span.Events() {
		for _, attr := range event.Attributes {
			if names := revealedPlaceholderNames(attr.Value.Emit(), placeholders); len(names) > 0 {
				t.Errorf("span event %s attribute %s still exposes placeholders: %s", event.Name, attr.Key, strings.Join(names, ", "))
			}
		}
	}
}

func revealedPlaceholderNames(text string, placeholders []namedPlaceholder) []string {
	var names []string
	for _, placeholder := range placeholders {
		if revealedPlaceholder(text, []namedPlaceholder{placeholder}) != "" {
			names = append(names, placeholder.name)
		}
	}
	return names
}

// revealedPlaceholder reports the name of a placeholder that can be recovered
// from text, from JSON nested in that text, or from a base64 field a decoder
// would turn back into the placeholder.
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
