package openai

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	osdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/shared"

	"github.com/grafana/agento11y/go/agento11y"
)

func TestChatCompletionsPreservesUnicodeEscapesUntilRedaction(t *testing.T) {
	token := "glc_" + strings.Repeat("a", 24)
	document := func(value string) map[string]any {
		return map[string]any{
			"note":   value,
			"label":  "lookup",
			"extra":  []any{value, "keep me"},
			"nested": map[string]any{"value": value, "count": float64(42)},
		}
	}
	raw, err := json.Marshal(document(token))
	if err != nil {
		t.Fatal(err)
	}
	escaped := strings.ReplaceAll(string(raw), token, `\u0067`+token[1:])
	wrapped, err := json.Marshal(escaped)
	if err != nil {
		t.Fatal(err)
	}

	req := osdk.ChatCompletionNewParams{
		Model: shared.ChatModel("gpt-5"),
		Messages: []osdk.ChatCompletionMessageParamUnion{
			osdk.UserMessage("look this up"),
			{OfAssistant: &osdk.ChatCompletionAssistantMessageParam{
				ToolCalls: []osdk.ChatCompletionMessageToolCallUnionParam{
					{OfFunction: &osdk.ChatCompletionMessageFunctionToolCallParam{
						ID: "call-prior",
						Function: osdk.ChatCompletionMessageFunctionToolCallFunctionParam{
							Name: "lookup", Arguments: escaped,
						},
					}},
				},
			}},
			osdk.ToolMessage(escaped, "call-prior"),
			// Unlike tool messages, legacy function results populate both content fields.
			{OfFunction: &osdk.ChatCompletionFunctionMessageParam{
				Name: "lookup", Content: osdk.String(string(wrapped)),
			}},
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
	checkCopies := func(g agento11y.Generation, value string) {
		t.Helper()
		want := document(value)
		check := func(name string, raw []byte, wrapped bool) {
			t.Helper()
			if strings.Contains(string(raw), token) {
				t.Errorf("%s: raw JSON contains the placeholder", name)
			}
			if wrapped {
				var inner string
				if err := json.Unmarshal(raw, &inner); err != nil {
					t.Errorf("%s: invalid JSON string wrapper: %v", name, err)
					return
				}
				raw = []byte(inner)
			}
			var got map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Errorf("%s: invalid JSON document: %v", name, err)
			} else if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: decoded %v, want %v", name, got, want)
			}
		}
		check("prior.InputJSON", g.Input[1].Parts[0].ToolCall.InputJSON, false)
		result := g.Input[2].Parts[0].ToolResult
		check("result.Content", []byte(result.Content), false)
		if len(result.ContentJSON) > 0 {
			check("result.ContentJSON", result.ContentJSON, false)
		}
		function := g.Input[3].Parts[0].ToolResult
		check("function.Content", []byte(function.Content), true)
		check("function.ContentJSON", function.ContentJSON, true)
		check("output.InputJSON", g.Output[0].Parts[0].ToolCall.InputJSON, false)
	}
	checkCopies(generation, token)
	sanitized := agento11y.NewSecretRedactionSanitizer(agento11y.SecretRedactionOptions{})(generation)
	checkCopies(sanitized, "[REDACTED:grafana-cloud-token]")
}
