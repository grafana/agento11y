package openai

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	osdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/shared"

	"github.com/grafana/agento11y/go/agento11y"
)

// fixtureGrafanaToken is an obvious placeholder shaped like a high-confidence
// token. It is not a credential.
const fixtureGrafanaToken = "glc_abcdefghijklmnopqrstuvwxyz1234"

func jsonUnicodeEscape(value string) string {
	var b strings.Builder
	for _, r := range value {
		fmt.Fprintf(&b, `\u%04x`, r)
	}
	return b.String()
}

func TestModelToolJSONUnicodeEscapeReachesSanitizer(t *testing.T) {
	token := fixtureGrafanaToken
	arguments := `{"id":"model-tool-call","note":"` + jsonUnicodeEscape(token) + `"}`
	toolContent := `{"id":"model-tool-result","body":"` + jsonUnicodeEscape(token) + `"}`

	req := osdk.ChatCompletionNewParams{
		Model: shared.ChatModel("gpt-test"),
		Messages: []osdk.ChatCompletionMessageParamUnion{
			osdk.UserMessage("look up the note"),
			osdk.ToolMessage(toolContent, "call-prior"),
		},
	}
	resp := &osdk.ChatCompletion{
		ID:    "chatcmpl-test",
		Model: "gpt-test",
		Choices: []osdk.ChatCompletionChoice{{
			FinishReason: "tool_calls",
			Message: osdk.ChatCompletionMessage{
				ToolCalls: []osdk.ChatCompletionMessageToolCallUnion{{
					ID:   "call-1",
					Type: "function",
					Function: osdk.ChatCompletionMessageFunctionToolCallFunction{
						Name:      "lookup",
						Arguments: arguments,
					},
				}},
			},
		}},
	}

	generation, err := ChatCompletionsFromRequestResponse(req, resp)
	if err != nil {
		t.Fatalf("map completion: %v", err)
	}

	var inputJSON []byte
	var toolResult string
	for _, message := range generation.Input {
		for _, part := range message.Parts {
			if part.ToolResult != nil && part.ToolResult.Content != "" {
				toolResult = part.ToolResult.Content
			}
		}
	}
	for _, message := range generation.Output {
		for _, part := range message.Parts {
			if part.ToolCall != nil && len(part.ToolCall.InputJSON) > 0 {
				inputJSON = part.ToolCall.InputJSON
			}
		}
	}
	if string(inputJSON) != arguments {
		t.Fatal("mapper did not keep the model tool-call JSON")
	}
	if toolResult != toolContent {
		t.Fatal("mapper did not keep the tool-result JSON")
	}

	sanitized := agento11y.NewSecretRedactionSanitizer(agento11y.SecretRedactionOptions{})(generation)
	for _, message := range sanitized.Output {
		for _, part := range message.Parts {
			if part.ToolCall == nil || len(part.ToolCall.InputJSON) == 0 {
				continue
			}
			assertParsedRedacted(t, part.ToolCall.InputJSON, token)
		}
	}
	for _, message := range sanitized.Input {
		for _, part := range message.Parts {
			if part.ToolResult == nil || part.ToolResult.Content == "" {
				continue
			}
			assertParsedRedacted(t, []byte(part.ToolResult.Content), token)
		}
	}
}

func assertParsedRedacted(t *testing.T, raw []byte, token string) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("tool JSON does not parse: %v", err)
	}
	id, _ := doc["id"].(string)
	var secret string
	switch {
	case doc["note"] != nil:
		secret, _ = doc["note"].(string)
	case doc["body"] != nil:
		secret, _ = doc["body"].(string)
	default:
		t.Fatalf("%s: parsed tool JSON has no string value", id)
	}
	if strings.Contains(secret, token) {
		t.Errorf("%s: parsed tool JSON still contains the fixture token", id)
	}
	if !strings.Contains(secret, "[REDACTED:grafana-cloud-token]") {
		t.Errorf("%s: parsed tool JSON is missing the redaction marker", id)
	}
}
