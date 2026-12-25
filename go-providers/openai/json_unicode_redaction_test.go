package openai

import (
	"encoding/json"
	"strings"
	"testing"

	osdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/shared"

	"github.com/grafana/agento11y/go/agento11y"
)

func TestChatCompletionsPreservesUnicodeEscapesUntilRedaction(t *testing.T) {
	token := "glc_" + strings.Repeat("a", 24)
	escaped := escapeTokenInJSON(string(mustJSON(t, map[string]any{
		"note":   token,
		"extra":  []any{token},
		"nested": map[string]any{"value": token},
	})), token)
	if strings.Contains(escaped, token) {
		t.Fatal("fixture still contains the placeholder")
	}
	var decoded any
	if err := json.Unmarshal([]byte(escaped), &decoded); err != nil {
		t.Fatalf("fixture is not JSON: %v", err)
	}

	req := osdk.ChatCompletionNewParams{
		Model: shared.ChatModel("gpt-5"),
		Messages: []osdk.ChatCompletionMessageParamUnion{
			osdk.UserMessage("look this up"),
			osdk.ToolMessage(escaped, "call-prior"),
		},
	}
	resp := &osdk.ChatCompletion{
		ID:    "chatcmpl_unicode",
		Model: "gpt-5",
		Choices: []osdk.ChatCompletionChoice{
			{
				FinishReason: "tool_calls",
				Message: osdk.ChatCompletionMessage{
					ToolCalls: []osdk.ChatCompletionMessageToolCallUnion{
						{
							ID:   "call-now",
							Type: "function",
							Function: osdk.ChatCompletionMessageFunctionToolCallFunction{
								Name:      "lookup",
								Arguments: escaped,
							},
						},
					},
				},
			},
		},
	}

	generation, err := ChatCompletionsFromRequestResponse(req, resp)
	if err != nil {
		t.Fatalf("map chat completion: %v", err)
	}
	outputJSON := toolCallInput(t, generation.Output)
	if !decodedJSONContains(outputJSON, token) {
		t.Fatalf("provider dropped the unicode escape before redaction: %s", outputJSON)
	}
	toolContent := toolResultContent(t, generation.Input)
	if !decodedJSONContains([]byte(toolContent), token) {
		t.Fatalf("provider dropped the tool result before redaction: %s", toolContent)
	}

	sanitized := agento11y.NewSecretRedactionSanitizer(agento11y.SecretRedactionOptions{})(generation)
	assertRedactedJSON(t, toolCallInput(t, sanitized.Output), token)
	assertRedactedJSON(t, []byte(toolResultContent(t, sanitized.Input)), token)
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

func escapeTokenInJSON(jsonText, token string) string {
	text := jsonText
	start := 0
	for start < len(text) {
		at := strings.Index(text[start:], token)
		if at < 0 {
			break
		}
		at += start
		text = text[:at] + `\u` + hexCodeUnit(text[at]) + text[at+1:]
		start = at + 6
	}
	return text
}

func hexCodeUnit(b byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{'0', '0', digits[b>>4], digits[b&0x0f]})
}

func toolCallInput(t *testing.T, messages []agento11y.Message) []byte {
	t.Helper()
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.Kind == agento11y.PartKindToolCall && part.ToolCall != nil && len(part.ToolCall.InputJSON) > 0 {
				return part.ToolCall.InputJSON
			}
		}
	}
	t.Fatal("mapped generation has no tool call")
	return nil
}

func toolResultContent(t *testing.T, messages []agento11y.Message) string {
	t.Helper()
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.Kind == agento11y.PartKindToolResult && part.ToolResult != nil && part.ToolResult.Content != "" {
				return part.ToolResult.Content
			}
		}
	}
	t.Fatal("mapped generation has no tool result")
	return ""
}

func decodedJSONContains(raw []byte, token string) bool {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return false
	}
	return jsonTreeContains(parsed, token)
}

func jsonTreeContains(value any, token string) bool {
	switch typed := value.(type) {
	case string:
		return strings.Contains(typed, token)
	case []any:
		for _, entry := range typed {
			if jsonTreeContains(entry, token) {
				return true
			}
		}
	case map[string]any:
		for _, entry := range typed {
			if jsonTreeContains(entry, token) {
				return true
			}
		}
	}
	return false
}

func assertRedactedJSON(t *testing.T, raw []byte, token string) {
	t.Helper()
	if decodedJSONContains(raw, token) || !strings.Contains(string(raw), "[REDACTED:") {
		t.Fatalf("sanitized payload still decodes to the placeholder: %s", raw)
	}
}
