package weavertest

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestToolSpanPolicy(t *testing.T) {
	if _, err := exec.LookPath("weaver"); err != nil {
		t.Skip("weaver is not on PATH")
	}
	root := t.TempDir()
	var registry strings.Builder
	registry.WriteString("groups:\n  - id: registry.test\n    type: attribute_group\n    brief: Policy test attributes.\n    attributes:\n")
	for _, key := range []string{"gen_ai.operation.name", "gen_ai.tool.name", "gen_ai.agent.name", "gen_ai.skill.name", "gen_ai.skill.resource.name", "process.executable.name", "error.type"} {
		registry.WriteString("      - id: " + key + "\n        type: string\n        brief: Policy test attribute.\n        stability: development\n")
	}
	if err := os.WriteFile(filepath.Join(root, "registry.yaml"), []byte(registry.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	policies, config, err := writeInputs(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	for _, executionKinds := range []bool{false, true} {
		name := "legacy"
		if executionKinds {
			name = "execution_kinds"
		}
		t.Run(name, func(t *testing.T) {
			attributes := map[string]string{"gen_ai.operation.name": "required", "gen_ai.tool.name": "required"}
			if executionKinds {
				attributes["gen_ai.agent.name"] = "recommended"
			}
			model := map[string]any{
				"spans": map[string]any{"gen_ai.execute_tool.internal": map[string]any{
					"kind": "internal", "attributes": attributes,
				}},
				"enums": map[string]any{"gen_ai.operation.name": []string{"execute_tool"}},
			}
			if executionKinds {
				model["tool_execution_kinds"] = map[string]any{"gen_ai.execute_tool.load_skill.internal": map[string]any{}}
			}
			data, err := json.Marshal(model)
			if err != nil {
				t.Fatal(err)
			}
			advice := filepath.Join(root, "coverage-model.json")
			if err := os.WriteFile(advice, data, 0o644); err != nil {
				t.Fatal(err)
			}
			assets := Assets{Registry: root, Policies: policies, Config: config, AdviceData: advice}
			var samples []Sample
			var want []string
			for _, tc := range []struct {
				name               string
				attrs              map[string]string
				executionKindsOnly bool
				invalid            bool
			}{
				{name: "execute_tool tool"},
				{name: "execute_tool tool", attrs: map[string]string{"gen_ai.skill.name": "review"}},
				{name: "execute_tool tool review", attrs: map[string]string{"gen_ai.skill.name": "review"}, executionKindsOnly: true},
				{name: "execute_tool tool review notes.md", attrs: map[string]string{"gen_ai.skill.name": "review", "gen_ai.skill.resource.name": "notes.md"}, executionKindsOnly: true},
				{name: "execute_tool tool notes.md", attrs: map[string]string{"gen_ai.skill.resource.name": "notes.md"}, executionKindsOnly: true},
				{name: "execute_tool tool bash", attrs: map[string]string{"process.executable.name": "bash"}, executionKindsOnly: true},
				{name: "execute_tool tool bash", attrs: map[string]string{"gen_ai.skill.name": "review", "process.executable.name": "bash"}, executionKindsOnly: true},
				{name: "execute_tool wrong", invalid: true},
				{name: "execute_tool tool arbitrary", invalid: true},
				{name: "execute_tool tool wrong", attrs: map[string]string{"gen_ai.skill.name": "review"}, invalid: true},
				{name: "execute_tool tool notes.md review", attrs: map[string]string{"gen_ai.skill.name": "review", "gen_ai.skill.resource.name": "notes.md"}, invalid: true},
				{name: "execute_tool", invalid: true},
			} {
				attrs := map[string]string{"gen_ai.operation.name": "execute_tool", "gen_ai.tool.name": "tool"}
				maps.Copy(attrs, tc.attrs)
				sample := Sample{Span: SampleSpan{Name: tc.name, Kind: "internal", Status: SampleSpanStatus{Code: "unset"}, SpanEvents: []SampleSpanEvent{}, SpanLinks: []SampleSpanLink{}}}
				for key, value := range attrs {
					encoded, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					sample.Span.Attributes = append(sample.Span.Attributes, SampleAttribute{Name: key, Value: encoded})
				}
				samples = append(samples, sample)
				if tc.invalid || (tc.executionKindsOnly && !executionKinds) {
					want = append(want, tc.name)
				}
			}
			findings, err := LiveCheck(ctx, assets, samples)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]int{}
			for _, finding := range findings {
				if finding.ID != "genai_span_name_format" {
					t.Errorf("unexpected finding: %+v", finding)
				}
				got[finding.Span]++
			}
			expected := map[string]int{}
			for _, span := range want {
				expected[span]++
			}
			if !maps.Equal(got, expected) {
				t.Errorf("name violations = %v, want %v", got, expected)
			}
		})
	}
}

// The output-message schema is cut down from semantic-conventions-genai v0.1.0
// to the parts the malformed-content case needs.
const outputMessagesSchema = `{
  "type": "array",
  "items": {"$ref": "#/$defs/OutputMessage"},
  "$defs": {
    "OutputMessage": {
      "type": "object",
      "required": ["role", "parts"],
      "properties": {"parts": {"type": "array", "items": {"anyOf": [{"$ref": "#/$defs/TextPart"}]}}}
    },
    "TextPart": {
      "type": "object",
      "required": ["type", "content"],
      "properties": {"type": {"const": "text"}, "content": {"type": "string"}}
    }
  }
}`

func TestGenAIPolicySpanTypeNaming(t *testing.T) {
	if _, err := exec.LookPath("weaver"); err != nil {
		t.Skip("weaver is not on PATH")
	}
	root := t.TempDir()
	var registry strings.Builder
	registry.WriteString("groups:\n  - id: registry.test\n    type: attribute_group\n    brief: Policy test attributes.\n    attributes:\n")
	for _, attr := range []struct{ key, kind string }{
		{"gen_ai.operation.name", "string"},
		{"gen_ai.provider.name", "string"},
		{"gen_ai.request.model", "string"},
		{"gen_ai.agent.name", "string"},
		{"gen_ai.tool.name", "string"},
		{"gen_ai.memory.store.name", "string"},
		{"gen_ai.input.messages", "any"},
		{"gen_ai.tool.call.result", "any"},
		{"gen_ai.output.messages", "any"},
	} {
		registry.WriteString("      - id: " + attr.key + "\n        type: " + attr.kind + "\n        brief: Policy test attribute.\n        stability: development\n")
	}
	if err := os.WriteFile(filepath.Join(root, "registry.yaml"), []byte(registry.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	policies, config, err := writeInputs(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	for _, scheme := range []struct {
		name              string
		inference         string
		embeddings        string
		clientAgent       string
		tool              string
		structuredContent bool
	}{
		{
			name:        "before v0.1.0",
			inference:   "gen_ai.inference.client",
			embeddings:  "gen_ai.embeddings.client",
			clientAgent: "gen_ai.invoke_agent.client",
			tool:        "gen_ai.execute_tool.internal",
		},
		{
			name:              "v0.1.0",
			inference:         "gen_ai.client.inference",
			embeddings:        "gen_ai.client.embeddings",
			clientAgent:       "gen_ai.client.invoke_agent",
			tool:              "gen_ai.execute_tool",
			structuredContent: true,
		},
	} {
		t.Run(scheme.name, func(t *testing.T) {
			span := func(kind string, required ...string) map[string]any {
				attributes := map[string]string{"gen_ai.operation.name": "required"}
				for _, attr := range required {
					attributes[attr] = "required"
				}
				return map[string]any{"kind": kind, "attributes": attributes}
			}
			model := map[string]any{
				"spans": map[string]any{
					scheme.inference:               span("client", "gen_ai.provider.name"),
					scheme.embeddings:              span("client"),
					scheme.clientAgent:             span("client", "gen_ai.provider.name"),
					"gen_ai.invoke_agent.internal": span("internal"),
					scheme.tool:                    span("internal", "gen_ai.tool.name"),
					"gen_ai.memory.client":         span("client", "gen_ai.memory.store.name"),
					// The fallback lookup must pick gen_ai.plan.internal and
					// not also gen_ai.planner.internal.
					"gen_ai.plan.internal":    span("internal", "gen_ai.agent.name"),
					"gen_ai.planner.internal": span("internal", "gen_ai.tool.name"),
				},
				"enums": map[string]any{"gen_ai.operation.name": []string{
					"chat", "embeddings", "invoke_agent", "execute_tool", "search_memory", "plan",
				}},
			}
			advice := t.TempDir()
			for name, value := range map[string]any{
				"coverage-model.json":          model,
				"weavertest-registry.json":     map[string]bool{"structured_content": scheme.structuredContent},
				"gen-ai-output-messages.json":  json.RawMessage(outputMessagesSchema),
				"gen-ai-tool-call-result.json": map[string]string{"type": "object"},
			} {
				data, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(advice, name), data, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			assets := Assets{Registry: root, Policies: policies, Config: config, AdviceData: filepath.Join(advice, "*.json")}

			messages := `[{"role":"user","parts":[{"type":"text","content":"hi"}]}]`
			samples := []Sample{
				policySample(t, "chat model", "client", map[string]any{
					"gen_ai.operation.name": "chat", "gen_ai.request.model": "model",
				}),
				policySample(t, "invoke_agent agent", "client", map[string]any{
					"gen_ai.operation.name": "invoke_agent", "gen_ai.agent.name": "agent",
				}),
				policySample(t, "embeddings model", "internal", map[string]any{
					"gen_ai.operation.name": "embeddings", "gen_ai.request.model": "model",
				}),
				policySample(t, "execute_tool", "internal", map[string]any{
					"gen_ai.operation.name": "execute_tool",
				}),
				policySample(t, "execute_tool weather", "internal", map[string]any{
					"gen_ai.operation.name": "execute_tool", "gen_ai.tool.name": "weather",
					"gen_ai.tool.call.result": "sunny",
				}),
				// Weaver's OTLP receiver passes a kvlist as null and an array of
				// kvlists as []. Null is skipped. [] still fails the object schema.
				policySample(t, "execute_tool kvlist", "internal", map[string]any{
					"gen_ai.operation.name": "execute_tool", "gen_ai.tool.name": "kvlist",
					"gen_ai.tool.call.result": nil,
				}),
				policySample(t, "execute_tool list", "internal", map[string]any{
					"gen_ai.operation.name": "execute_tool", "gen_ai.tool.name": "list",
					"gen_ai.tool.call.result": []any{},
				}),
				policySample(t, "search_memory store", "internal", map[string]any{
					"gen_ai.operation.name": "search_memory",
				}),
				policySample(t, "plan", "internal", map[string]any{
					"gen_ai.operation.name": "plan",
				}),
				policySample(t, "chat string", "client", map[string]any{
					"gen_ai.operation.name": "chat", "gen_ai.request.model": "string",
					"gen_ai.provider.name": "openai", "gen_ai.input.messages": messages,
				}),
				policySample(t, "chat invalid", "client", map[string]any{
					"gen_ai.operation.name": "chat", "gen_ai.request.model": "invalid",
					"gen_ai.provider.name": "openai", "gen_ai.output.messages": "not json",
				}),
				policySample(t, "chat malformed", "client", map[string]any{
					"gen_ai.operation.name": "chat", "gen_ai.request.model": "malformed",
					"gen_ai.provider.name": "openai",
					"gen_ai.output.messages": []any{map[string]any{
						"role": "assistant", "parts": []any{map[string]any{"type": "text"}},
					}},
				}),
			}
			want := map[Finding]bool{
				{Span: "chat model", ID: "genai_expected_attribute_missing", Level: LevelViolation, Detail: "missing_attribute=gen_ai.provider.name, operation=chat"}:                       true,
				{Span: "invoke_agent agent", ID: "genai_expected_attribute_missing", Level: LevelViolation, Detail: "missing_attribute=gen_ai.provider.name, operation=invoke_agent"}:       true,
				{Span: "search_memory store", ID: "genai_expected_attribute_missing", Level: LevelViolation, Detail: "missing_attribute=gen_ai.memory.store.name, operation=search_memory"}: true,
				{Span: "plan", ID: "genai_expected_attribute_missing", Level: LevelViolation, Detail: "missing_attribute=gen_ai.agent.name"}:                                                true,
				{Span: "embeddings model", ID: "genai_span_kind_unexpected", Level: LevelViolation, Detail: "kind=internal, operation=embeddings"}:                                          true,
				// Detail leaves out operation=execute_tool because it repeats the span name.
				{Span: "execute_tool", ID: "genai_expected_attribute_missing", Level: LevelViolation, Detail: "missing_attribute=gen_ai.tool.name"}: true,
				{Span: "chat malformed", ID: "genai_content_schema", Level: LevelViolation, Target: "gen_ai.output.messages"}:                       true,
				{Span: "execute_tool list", ID: "genai_content_schema", Level: LevelViolation, Target: "gen_ai.tool.call.result"}:                   true,
			}
			// From v0.1.0 a string value gets one finding, genai_content_not_structured.
			// Before it, only invalid JSON is reported, and a plain-text tool result passes.
			if scheme.structuredContent {
				for span, target := range map[string]string{
					"chat string":          "gen_ai.input.messages",
					"chat invalid":         "gen_ai.output.messages",
					"execute_tool weather": "gen_ai.tool.call.result",
				} {
					want[Finding{Span: span, ID: "genai_content_not_structured", Level: LevelViolation, Target: target}] = true
				}
			} else {
				want[Finding{Span: "chat invalid", ID: "genai_content_schema", Level: LevelViolation, Target: "gen_ai.output.messages"}] = true
			}

			findings, err := LiveCheck(ctx, assets, samples)
			if err != nil {
				t.Fatal(err)
			}
			got := map[Finding]bool{}
			for _, finding := range findings {
				switch finding.ID {
				case "genai_content_schema":
					// The schema errors repeat Weaver's validator wording.
					finding.Detail = ""
				case "genai_expected_attribute_missing", "genai_span_kind_unexpected", "genai_content_not_structured":
				default:
					continue
				}
				got[finding] = true
			}
			if !maps.Equal(got, want) {
				t.Errorf("findings = %v, want %v", got, want)
			}
		})
	}
}

func policySample(t *testing.T, name, kind string, attrs map[string]any) Sample {
	t.Helper()
	sample := Sample{Span: SampleSpan{Name: name, Kind: kind, Status: SampleSpanStatus{Code: "unset"}, SpanEvents: []SampleSpanEvent{}, SpanLinks: []SampleSpanLink{}}}
	for key, value := range attrs {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		sample.Span.Attributes = append(sample.Span.Attributes, SampleAttribute{Name: key, Value: encoded})
	}
	return sample
}

func TestViolationsCollectsEverySpanLocation(t *testing.T) {
	finding := func(id string) map[string]any {
		return map[string]any{
			"id":      id,
			"level":   LevelViolation,
			"context": map[string]any{"case": id},
		}
	}
	result := func(id string) map[string]any {
		return map[string]any{"all_advice": []any{finding(id)}}
	}
	report, err := json.Marshal(map[string]any{
		"samples": []any{map[string]any{
			"span": map[string]any{
				"name":              "chat model",
				"live_check_result": result("span"),
				"attributes": []any{map[string]any{
					"name":              "gen_ai.operation.name",
					"live_check_result": result("span_attribute"),
				}},
				"span_events": []any{map[string]any{
					"name":              "gen_ai.client.inference.operation.details",
					"live_check_result": result("event"),
					"attributes": []any{map[string]any{
						"name":              "gen_ai.input.messages",
						"value":             "{malformed",
						"live_check_result": result("event_attribute"),
					}},
				}},
				"span_links": []any{map[string]any{
					"live_check_result": result("link"),
					"attributes": []any{map[string]any{
						"name":              "gen_ai.output.messages",
						"value":             map[string]any{"structured": true},
						"live_check_result": result("link_attribute"),
					}},
				}},
			},
		}},
	})
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}

	findings, err := violations(report)
	if err != nil {
		t.Fatalf("violations: %v", err)
	}
	got := make(map[string]string, len(findings))
	for _, finding := range findings {
		if finding.Span != "chat model" || finding.Level != LevelViolation {
			t.Errorf("finding identity = %#v", finding)
		}
		got[finding.ID] = finding.Target
	}
	want := map[string]string{
		"span":           "",
		"span_attribute": "gen_ai.operation.name",
		"event":          "event[0]:gen_ai.client.inference.operation.details",
		"event_attribute": "event[0]:gen_ai.client.inference.operation.details/" +
			"gen_ai.input.messages",
		"link":           "link[0]",
		"link_attribute": "link[0]/gen_ai.output.messages",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("finding targets = %#v, want %#v", got, want)
	}
}
