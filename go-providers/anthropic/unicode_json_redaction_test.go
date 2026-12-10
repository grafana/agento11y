package anthropic

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	asdk "github.com/anthropics/anthropic-sdk-go"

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

func TestStreamedToolJSONUnicodeEscapeReachesSanitizer(t *testing.T) {
	token := fixtureGrafanaToken
	partial := `{"id":"stream-tool-call","note":"` + jsonUnicodeEscape(token) + `"}`
	req := asdk.BetaMessageNewParams{
		MaxTokens: 32,
		Model:     asdk.Model("claude-test"),
		Messages:  []asdk.BetaMessageParam{asdk.NewBetaUserMessage(asdk.NewBetaTextBlock("look up the note"))},
	}
	summary := StreamSummary{
		Events: []asdk.BetaRawMessageStreamEventUnion{
			{
				Type:  "content_block_start",
				Index: 0,
				ContentBlock: asdk.BetaRawContentBlockStartEventContentBlockUnion{
					Type: "tool_use",
					ID:   "toolu_1",
					Name: "lookup",
				},
			},
			{
				Type:  "content_block_delta",
				Index: 0,
				Delta: asdk.BetaRawMessageStreamEventUnionDelta{PartialJSON: partial},
			},
		},
	}

	generation, err := FromStream(req, summary)
	if err != nil {
		t.Fatalf("map stream: %v", err)
	}
	var inputJSON []byte
	for _, message := range generation.Output {
		for _, part := range message.Parts {
			if part.ToolCall != nil && len(part.ToolCall.InputJSON) > 0 {
				inputJSON = part.ToolCall.InputJSON
			}
		}
	}
	if string(inputJSON) != partial {
		t.Fatal("stream mapper did not keep the partial tool JSON")
	}

	sanitized := agento11y.NewSecretRedactionSanitizer(agento11y.SecretRedactionOptions{})(generation)
	var checked bool
	for _, message := range sanitized.Output {
		for _, part := range message.Parts {
			if part.ToolCall == nil || len(part.ToolCall.InputJSON) == 0 {
				continue
			}
			checked = true
			var doc map[string]any
			if err := json.Unmarshal(part.ToolCall.InputJSON, &doc); err != nil {
				t.Fatalf("tool JSON does not parse: %v", err)
			}
			secret, _ := doc["note"].(string)
			if strings.Contains(secret, token) {
				t.Error("parsed tool JSON still contains the fixture token")
			}
			if !strings.Contains(secret, "[REDACTED:grafana-cloud-token]") {
				t.Error("parsed tool JSON is missing the redaction marker")
			}
		}
	}
	if !checked {
		t.Fatal("sanitized generation has no tool call")
	}
}
