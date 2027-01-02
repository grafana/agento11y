package history

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
)

const (
	historyNestedSessionValue = "nested-session-placeholder"
	historyNestedBenignOp     = "list-files"
)

// TestSanitizeRemovesNestedJSONSecrets checks history import, which redacts
// tool-call arguments and tool-result JSON once before export.
func TestSanitizeRemovesNestedJSONSecrets(t *testing.T) {
	objectPayload := historyNestedJSON(t, map[string]string{
		"cookie":        historyNestedSessionValue,
		"authorization": historyNestedSessionValue,
		"session_token": historyNestedSessionValue,
		"op":            historyNestedBenignOp,
	})
	arrayPayload := historyNestedJSON(t, []map[string]string{{
		"set_cookie": historyNestedSessionValue,
		"op":         historyNestedBenignOp,
	}})
	g := HistoricalGeneration{
		Gen: agento11y.Generation{
			Output: []agento11y.Message{{
				Role: agento11y.RoleAssistant,
				Parts: []agento11y.Part{{
					Kind: agento11y.PartKindToolCall,
					ToolCall: &agento11y.ToolCall{
						ID:        "call-1",
						Name:      "shell",
						InputJSON: objectPayload,
					},
				}},
			}},
			Input: []agento11y.Message{{
				Role: agento11y.RoleTool,
				Parts: []agento11y.Part{{
					Kind: agento11y.PartKindToolResult,
					ToolResult: &agento11y.ToolResult{
						ToolCallID:  "call-1",
						Name:        "shell",
						ContentJSON: arrayPayload,
					},
				}},
			}},
		},
	}
	Sanitizer{}.Sanitize(&g)
	raw, err := json.Marshal(g.Gen)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), historyNestedSessionValue) {
		t.Fatalf("nested session value remained in sanitized generation: %s", raw)
	}
	if !strings.Contains(string(raw), historyNestedBenignOp) {
		t.Fatalf("sanitizer dropped non-secret tool content: %s", raw)
	}
	if !json.Valid(g.Gen.Output[0].Parts[0].ToolCall.InputJSON) || !json.Valid(g.Gen.Input[0].Parts[0].ToolResult.ContentJSON) {
		t.Fatalf("sanitized tool JSON is not valid: input %s result %s", g.Gen.Output[0].Parts[0].ToolCall.InputJSON, g.Gen.Input[0].Parts[0].ToolResult.ContentJSON)
	}
}

func historyNestedJSON(t *testing.T, inner any) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(inner)
	if err != nil {
		t.Fatal(err)
	}
	outer, err := json.Marshal(map[string]string{"stdout": string(encoded)})
	if err != nil {
		t.Fatal(err)
	}
	return outer
}
