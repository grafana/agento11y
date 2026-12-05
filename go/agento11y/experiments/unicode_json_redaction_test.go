package experiments

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agento11y "github.com/grafana/agento11y/go/agento11y"
	agento11yv1 "github.com/grafana/agento11y/go/proto/agento11y/v1"
	"github.com/grafana/agento11y/go/proto/agento11y/wire"
)

// fixtureGrafanaToken is an obvious placeholder shaped like a high-confidence
// token. It is not a credential.
const fixtureGrafanaToken = "glc_abcdefghijklmnopqrstuvwxyz1234"

// jsonUnicodeEscape encodes every character of value as a JSON \u escape so
// the raw text no longer contains the contiguous token.
func jsonUnicodeEscape(value string) string {
	var b strings.Builder
	for _, r := range value {
		fmt.Fprintf(&b, `\u%04x`, r)
	}
	return b.String()
}

func toolJSON(id, field, value string, escape bool) []byte {
	if escape {
		value = jsonUnicodeEscape(value)
	}
	return []byte(`{"id":"` + id + `","` + field + `":"` + value + `"}`)
}

func assertParsedToolJSONRedacted(t *testing.T, raw []byte, token string) string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("tool JSON does not parse: %v", err)
	}
	id, _ := doc["id"].(string)
	if id == "" {
		t.Fatal("parsed tool JSON is missing id")
	}
	var secret string
	switch {
	case doc["note"] != nil:
		secret, _ = doc["note"].(string)
	case doc["body"] != nil:
		secret, _ = doc["body"].(string)
	default:
		t.Fatalf("%s: parsed tool JSON has no string value to check", id)
	}
	if strings.Contains(secret, token) {
		t.Errorf("%s: parsed tool JSON still contains the fixture token", id)
	}
	if !strings.Contains(secret, "[REDACTED:grafana-cloud-token]") {
		t.Errorf("%s: parsed tool JSON is missing the redaction marker", id)
	}
	return id
}

func TestEscapedToolJSONSurvivesGenerationExport(t *testing.T) {
	token := fixtureGrafanaToken
	var exported []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/v1/generations:export" {
			exported = body
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"generation_id":"gen-escaped","accepted":true}]}`))
	}))
	t.Cleanup(server.Close)

	client, err := NewClient(ClientOptions{
		Endpoint:    server.URL,
		IngestToken: "placeholder-ingest-token",
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	generation := agento11y.Generation{
		Model: agento11y.ModelRef{Provider: "openai", Name: "gpt-test"},
		Input: []agento11y.Message{
			{Role: agento11y.RoleAssistant, Parts: []agento11y.Part{
				agento11y.ToolCallPart(agento11y.ToolCall{
					ID:        "prev-call",
					Name:      "lookup",
					InputJSON: toolJSON("input-tool-call", "note", token, true),
				}),
			}},
			{Role: agento11y.RoleTool, Parts: []agento11y.Part{
				agento11y.ToolResultPart(agento11y.ToolResult{
					ToolCallID:  "prev-call",
					Name:        "lookup",
					ContentJSON: toolJSON("input-tool-result-json", "body", token, true),
				}),
				agento11y.ToolResultPart(agento11y.ToolResult{
					ToolCallID: "prev-call",
					Name:       "lookup",
					Content:    string(toolJSON("input-tool-result-text", "body", token, true)),
				}),
			}},
		},
		Output: []agento11y.Message{
			{Role: agento11y.RoleAssistant, Parts: []agento11y.Part{
				agento11y.ToolCallPart(agento11y.ToolCall{
					ID:        "call-clear",
					Name:      "lookup",
					InputJSON: toolJSON("output-tool-call-clear", "note", token, false),
				}),
				agento11y.ToolCallPart(agento11y.ToolCall{
					ID:        "call-escaped",
					Name:      "lookup",
					InputJSON: toolJSON("output-tool-call", "note", token, true),
				}),
			}},
			{Role: agento11y.RoleTool, Parts: []agento11y.Part{
				agento11y.ToolResultPart(agento11y.ToolResult{
					ToolCallID:  "call-escaped",
					Name:        "lookup",
					ContentJSON: toolJSON("output-tool-result-json", "body", token, true),
				}),
				agento11y.ToolResultPart(agento11y.ToolResult{
					ToolCallID: "call-escaped",
					Name:       "lookup",
					Content:    string(toolJSON("output-tool-result-text", "body", token, true)),
				}),
			}},
		},
	}

	err = client.Core().ExportGeneration(context.Background(), agento11y.GenerationStart{
		ID:    "gen-escaped",
		Model: generation.Model,
	}, generation)
	if err != nil {
		t.Fatalf("export generation: %v", err)
	}
	if len(exported) == 0 {
		t.Fatal("generation export body was empty")
	}

	decoded, err := wire.UnmarshalExportGenerationsJSON(exported)
	if err != nil {
		t.Fatalf("unmarshal export: %v", err)
	}
	if len(decoded.GetGenerations()) != 1 {
		t.Fatalf("generations: got %d", len(decoded.GetGenerations()))
	}

	seen := map[string]bool{}
	collect := func(messages []*agento11yv1.Message) {
		for _, message := range messages {
			for _, part := range message.GetParts() {
				if call := part.GetToolCall(); call != nil && len(call.GetInputJson()) > 0 {
					seen[assertParsedToolJSONRedacted(t, call.GetInputJson(), token)] = true
				}
				if result := part.GetToolResult(); result != nil {
					if len(result.GetContentJson()) > 0 {
						seen[assertParsedToolJSONRedacted(t, result.GetContentJson(), token)] = true
					}
					if result.GetContent() != "" {
						seen[assertParsedToolJSONRedacted(t, []byte(result.GetContent()), token)] = true
					}
				}
			}
		}
	}
	gen := decoded.GetGenerations()[0]
	collect(gen.GetInput())
	collect(gen.GetOutput())

	for _, id := range []string{
		"input-tool-call",
		"input-tool-result-json",
		"input-tool-result-text",
		"output-tool-call-clear",
		"output-tool-call",
		"output-tool-result-json",
		"output-tool-result-text",
	} {
		if !seen[id] {
			t.Errorf("exported generation is missing %s", id)
		}
	}
}

func TestEscapedJSONArtifactAndScoreSurviveRedaction(t *testing.T) {
	token := fixtureGrafanaToken
	document := toolJSON("artifact", "note", token, true)
	var uploaded []byte
	var scoreBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "artifacts:upload"):
			uploaded = body
			_, _ = w.Write([]byte(`{"artifact_id":"art-1","name":"tool-output","kind":"json"}`))
		case r.URL.Path == "/api/v1/scores:export":
			_ = json.Unmarshal(body, &scoreBody)
			_, _ = w.Write([]byte(`{"accepted":1,"results":[{"score_id":"score-1","accepted":true}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	client, err := NewClient(ClientOptions{
		Endpoint:    server.URL,
		IngestToken: "placeholder-ingest-token",
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	if _, err := client.UploadArtifact(context.Background(), "exp-1", "trial-1", agento11y.TrialArtifactUpload{
		Name:    "tool-output",
		Kind:    "json",
		MIME:    "application/json",
		Content: document,
	}); err != nil {
		t.Fatalf("upload artifact: %v", err)
	}
	if len(uploaded) == 0 {
		t.Fatal("artifact upload body was empty")
	}
	assertParsedToolJSONRedacted(t, uploaded, token)

	explanation := string(toolJSON("score-explanation", "note", token, true))
	value := string(toolJSON("score-value", "note", token, true))
	metadata := map[string]any{"payload": string(toolJSON("score-metadata", "note", token, true))}
	if _, err := client.ExportScores(context.Background(), []ScoreItem{{
		ScoreID:          "score-1",
		GenerationID:     "gen-1",
		EvaluatorID:      "eval-1",
		EvaluatorVersion: "v1",
		ScoreKey:         "notes",
		Value:            agento11y.StringScoreValue(value),
		Explanation:      explanation,
		Metadata:         metadata,
	}}); err != nil {
		t.Fatalf("export scores: %v", err)
	}
	scores, _ := scoreBody["scores"].([]any)
	if len(scores) != 1 {
		t.Fatalf("scores: got %#v", scoreBody)
	}
	score, _ := scores[0].(map[string]any)
	valueObj, _ := score["value"].(map[string]any)
	assertParsedToolJSONRedacted(t, []byte(fmt.Sprint(valueObj["string"])), token)
	assertParsedToolJSONRedacted(t, []byte(fmt.Sprint(score["explanation"])), token)
	meta, _ := score["metadata"].(map[string]any)
	assertParsedToolJSONRedacted(t, []byte(fmt.Sprint(meta["payload"])), token)
}
