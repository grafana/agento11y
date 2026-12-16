package mapper

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
)

// Secrets reused across the redaction tests: a tier-1 token and a value
// under a sensitive JSON key.
const (
	testToken  = "glc_abcdefghijklmnopqrstuvwxyz"
	testAPIKey = "kR7fQ2wLmZ9xTb4vNc1JhY6s"
)

// fixedTime gives every test a deterministic "now".
var fixedTime = time.Date(2026, 4, 28, 12, 0, 0, 0, time.UTC)

func basicFragment(t *testing.T) *fragment.Fragment {
	t.Helper()
	return &fragment.Fragment{
		ConversationID:  "conv-1",
		GenerationID:    "gen-1",
		UserPrompt:      "hello",
		Assistant:       []fragment.AssistantSegment{{Text: "hi there"}},
		Tools:           []fragment.ToolRecord{{ToolName: "Read", ToolUseID: "t1", ToolInput: json.RawMessage(`{"path":"x"}`), ToolOutput: json.RawMessage(`"contents"`), Status: "completed", Cwd: "/repo"}},
		Model:           "claude-sonnet-4-6",
		Provider:        "anthropic",
		StartedAt:       "2026-04-28T11:59:00Z",
		LastEventAt:     "2026-04-28T12:00:30Z",
		ThinkingPresent: true,
	}
}

// TestMapFragment_BasicFields covers the non-content-capture-dependent
// fields that MapFragment populates from a fragment.
func TestMapFragment_BasicFields(t *testing.T) {
	got := MapFragment(Inputs{
		Fragment:       basicFragment(t),
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            fixedTime,
	})

	if got.StopStatus != StopStatusCompleted {
		t.Errorf("StopStatus = %v; want completed", got.StopStatus)
	}
	if got.Generation.Model.Provider != "anthropic" || got.Generation.Model.Name != "claude-sonnet-4-6" {
		t.Errorf("Model = %+v; want anthropic/claude-sonnet-4-6", got.Generation.Model)
	}
	if got.Generation.ThinkingEnabled == nil || !*got.Generation.ThinkingEnabled {
		t.Errorf("ThinkingEnabled = %v; want true", got.Generation.ThinkingEnabled)
	}
}

// TestMapFragment_ContentCaptureModes covers what every supported
// ContentCaptureMode includes or strips in the gRPC payload that
// buildMessages produces.
//
//   - Full and FullWithMetadataSpans carry full content; they only diverge
//     in what the OTel span exposes, which is decided elsewhere.
//   - NoToolContent keeps the tool_call/tool_result skeleton but strips
//     argument and result bytes.
//   - MetadataOnly drops user prompts, assistant text, and the tool_result
//     message entirely.
//   - Default is the zero-value enum. envconfig.ResolveContentMode maps it
//     to MetadataOnly, but a caller that bypasses the config layer (or
//     constructs Inputs directly in tests) might pass it through, so
//     buildMessages re-applies the same mapping defensively.
//
// Every content field carries a secret, so each case also asserts that the
// mode exports no raw secret and that the redaction marker appears exactly
// in the modes that keep content.
func TestMapFragment_ContentCaptureModes(t *testing.T) {
	cases := []struct {
		name            string
		mode            agento11y.ContentCaptureMode
		wantUserPrompt  bool
		wantAssistant   bool
		wantToolInput   bool
		wantToolResult  bool // tool_result message present in input
		wantToolContent bool // tool_result carries ContentJSON or Content
	}{
		{"full", agento11y.ContentCaptureModeFull, true, true, true, true, true},
		{"full_with_metadata_spans", agento11y.ContentCaptureModeFullWithMetadataSpans, true, true, true, true, true},
		{"no_tool_content", agento11y.ContentCaptureModeNoToolContent, true, true, false, true, false},
		{"metadata_only", agento11y.ContentCaptureModeMetadataOnly, false, false, false, false, false},
		{"default", agento11y.ContentCaptureModeDefault, false, false, false, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frag := basicFragment(t)
			frag.UserPrompt = "hello " + testToken
			frag.Assistant = []fragment.AssistantSegment{{Text: "hi there " + testToken}}
			frag.Tools[0].ToolInput = json.RawMessage(`{"path":"x","api_key":"` + testAPIKey + `"}`)
			frag.Tools[0].ToolOutput = json.RawMessage(`"contents ` + testToken + `"`)

			got := MapFragment(Inputs{
				Fragment:       frag,
				ContentCapture: tc.mode,
				Now:            fixedTime,
			})

			var gotPrompt, gotAssistant, gotToolInput, gotToolResult, gotToolContent bool
			for _, msg := range got.Generation.Input {
				for _, p := range msg.Parts {
					if strings.HasPrefix(p.Text, "hello") {
						gotPrompt = true
					}
				}
				if msg.Role == agento11y.RoleTool {
					gotToolResult = true
					for _, p := range msg.Parts {
						if p.ToolResult != nil && (p.ToolResult.Content != "" || len(p.ToolResult.ContentJSON) > 0) {
							gotToolContent = true
						}
					}
				}
			}
			for _, msg := range got.Generation.Output {
				for _, p := range msg.Parts {
					if strings.HasPrefix(p.Text, "hi there") {
						gotAssistant = true
					}
					if p.ToolCall != nil && len(p.ToolCall.InputJSON) > 0 {
						gotToolInput = true
					}
				}
			}

			if gotPrompt != tc.wantUserPrompt {
				t.Errorf("user prompt present = %v; want %v", gotPrompt, tc.wantUserPrompt)
			}
			if gotAssistant != tc.wantAssistant {
				t.Errorf("assistant text present = %v; want %v", gotAssistant, tc.wantAssistant)
			}
			if gotToolInput != tc.wantToolInput {
				t.Errorf("tool_call InputJSON present = %v; want %v", gotToolInput, tc.wantToolInput)
			}
			if gotToolResult != tc.wantToolResult {
				t.Errorf("tool_result message present = %v; want %v", gotToolResult, tc.wantToolResult)
			}
			if gotToolContent != tc.wantToolContent {
				t.Errorf("tool_result content present = %v; want %v", gotToolContent, tc.wantToolContent)
			}

			// ToolCall.InputJSON and ToolResult.ContentJSON are
			// json.RawMessage, so marshaling the generation keeps them
			// readable and one scan covers every content field.
			body, err := json.Marshal(got.Generation)
			if err != nil {
				t.Fatalf("marshal generation: %v", err)
			}
			for _, secret := range []string{testToken, testAPIKey} {
				if bytes.Contains(body, []byte(secret)) {
					t.Errorf("mode %s leaks raw secret %q: %s", tc.mode, secret, body)
				}
			}
			// Title is derived from the prompt and is redacted in every
			// mode; the SDK strips it later under metadata_only. The
			// prompt itself only carries the marker in modes that keep it.
			wantTitle := "hello [REDACTED:grafana-cloud-token]"
			if got.Generation.ConversationTitle != wantTitle {
				t.Errorf("ConversationTitle = %q; want %q", got.Generation.ConversationTitle, wantTitle)
			}
			if !bytes.Contains(body, []byte("[REDACTED:")) {
				t.Errorf("expected redaction marker on title: %s", body)
			}
		})
	}
}

// TestMapFragment_RedactsSecrets covers the redaction boundary: every
// content field the mapper exports in full mode goes through the shared
// redactor, and nothing else in the generation moves.
func TestMapFragment_RedactsSecrets(t *testing.T) {
	const token = testToken
	const apiKey = testAPIKey

	in, out := int64(80), int64(22)
	frag := &fragment.Fragment{
		ConversationID: "conv-1",
		GenerationID:   "gen-1",
		UserPrompt:     "deploy using " + token,
		Assistant:      []fragment.AssistantSegment{{Text: "I used " + token}},
		Tools: []fragment.ToolRecord{{
			ToolName:   "Bash",
			ToolUseID:  "t1",
			ToolInput:  json.RawMessage(`{"command":"deploy.sh","api_key":"` + apiKey + `"}`),
			ToolOutput: json.RawMessage(`{"stdout":"authenticated with ` + token + `"}`),
			Status:     "completed",
			Cwd:        "/repo/" + token,
		}},
		Model:      "gpt-5-cursor",
		Provider:   "openai",
		TokenUsage: &fragment.TokenCounts{InputTokens: &in, OutputTokens: &out},
	}

	got := MapFragment(Inputs{
		Fragment:       frag,
		Session:        &fragment.Session{ConversationTitle: "deploy using " + token},
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            fixedTime,
	})

	var userText, assistantText, toolInput, toolOutput string
	for _, msg := range got.Generation.Input {
		for _, p := range msg.Parts {
			if msg.Role == agento11y.RoleUser && p.Kind == agento11y.PartKindText {
				userText = p.Text
			}
			if p.ToolResult != nil {
				toolOutput = string(p.ToolResult.ContentJSON)
			}
		}
	}
	for _, msg := range got.Generation.Output {
		for _, p := range msg.Parts {
			if p.Kind == agento11y.PartKindText {
				assistantText = p.Text
			}
			if p.ToolCall != nil {
				toolInput = string(p.ToolCall.InputJSON)
			}
		}
	}

	fields := []struct {
		name     string
		value    string
		wantMark string
	}{
		{"conversation_title", got.Generation.ConversationTitle, "[REDACTED:grafana-cloud-token]"},
		{"start conversation_title", got.Start.ConversationTitle, "[REDACTED:grafana-cloud-token]"},
		{"user prompt", userText, "[REDACTED:grafana-cloud-token]"},
		{"assistant text", assistantText, "[REDACTED:grafana-cloud-token]"},
		{"tool_call input", toolInput, "[REDACTED:json-secret-field]"},
		{"tool_result content", toolOutput, "[REDACTED:grafana-cloud-token]"},
	}
	for _, f := range fields {
		t.Run(f.name, func(t *testing.T) {
			if f.value == "" {
				t.Fatalf("%s is empty; expected redacted content", f.name)
			}
			if strings.Contains(f.value, token) {
				t.Errorf("%s leaks the raw token: %s", f.name, f.value)
			}
			if strings.Contains(f.value, apiKey) {
				t.Errorf("%s leaks the raw api_key: %s", f.name, f.value)
			}
			if !strings.Contains(f.value, f.wantMark) {
				t.Errorf("%s = %s; want it to contain %s", f.name, f.value, f.wantMark)
			}
		})
	}

	t.Run("tool json stays structurally valid", func(t *testing.T) {
		var input map[string]any
		if err := json.Unmarshal([]byte(toolInput), &input); err != nil {
			t.Fatalf("tool_call input is not valid JSON: %v (%s)", err, toolInput)
		}
		if input["command"] != "deploy.sh" {
			t.Errorf("non-secret tool argument changed: command = %v; want deploy.sh", input["command"])
		}
		var output map[string]any
		if err := json.Unmarshal([]byte(toolOutput), &output); err != nil {
			t.Fatalf("tool_result content is not valid JSON: %v (%s)", err, toolOutput)
		}
	})

	t.Run("metadata untouched", func(t *testing.T) {
		if len(got.Generation.Tools) != 1 || got.Generation.Tools[0].Name != "Bash" {
			t.Errorf("tool definitions = %+v; want a single Bash entry", got.Generation.Tools)
		}
		if got.Generation.Usage.InputTokens != 80 || got.Generation.Usage.OutputTokens != 22 {
			t.Errorf("usage = %+v; want 80/22", got.Generation.Usage)
		}
		// A secret-shaped cwd proves the tag path skips the redactor:
		// redaction touches content, not metadata.
		if want := "/repo/" + token; got.Generation.Tags["cwd"] != want {
			t.Errorf("cwd tag = %q; want %q", got.Generation.Tags["cwd"], want)
		}
		if got.Generation.ID != "gen-1" || got.Generation.ConversationID != "conv-1" {
			t.Errorf("ids = %q/%q; want gen-1/conv-1", got.Generation.ID, got.Generation.ConversationID)
		}
		if got.Generation.Model.Name != "gpt-5-cursor" || got.Generation.Model.Provider != "openai" {
			t.Errorf("model = %+v; want openai/gpt-5-cursor", got.Generation.Model)
		}
	})
}

func TestMapFragment_UserPromptRedactionOptOut(t *testing.T) {
	const token = testToken

	tests := []struct {
		name                string
		skipPromptRedaction bool
		wantPrompt          string
	}{
		{name: "redacts the prompt by default", wantPrompt: "deploy using [REDACTED:grafana-cloud-token]"},
		{name: "opt-out exports the prompt unredacted", skipPromptRedaction: true, wantPrompt: "deploy using " + token},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MapFragment(Inputs{
				Fragment: &fragment.Fragment{
					ConversationID: "conv-1",
					GenerationID:   "gen-1",
					UserPrompt:     "deploy using " + token,
					Assistant:      []fragment.AssistantSegment{{Text: "I used " + token}},
				},
				Session:             &fragment.Session{ConversationTitle: "deploy using " + token},
				ContentCapture:      agento11y.ContentCaptureModeFull,
				SkipPromptRedaction: tt.skipPromptRedaction,
				Now:                 fixedTime,
			})

			if len(got.Generation.Input) == 0 || len(got.Generation.Input[0].Parts) == 0 {
				t.Fatalf("expected a user message: %+v", got.Generation.Input)
			}
			if prompt := got.Generation.Input[0].Parts[0].Text; prompt != tt.wantPrompt {
				t.Errorf("prompt = %q, want %q", prompt, tt.wantPrompt)
			}

			// The opt-out covers the prompt only.
			if len(got.Generation.Output) == 0 || len(got.Generation.Output[0].Parts) == 0 {
				t.Fatalf("expected an assistant message: %+v", got.Generation.Output)
			}
			if text := got.Generation.Output[0].Parts[0].Text; strings.Contains(text, token) {
				t.Errorf("assistant text leaks the raw token: %s", text)
			}
			if title := got.Generation.ConversationTitle; strings.Contains(title, token) {
				t.Errorf("conversation title leaks the raw token: %s", title)
			}
		})
	}
}

// TestMapFragment_RedactionTiers pins the per-field tier split: the prompt
// gets tier 1 + tier 2, the title and assistant text get tier 1 only.
// Without these cases one field can be swapped for the other's tier with no
// test turning red, because every other secret in the package is a tier-1
// token or a sensitive JSON key.
func TestMapFragment_RedactionTiers(t *testing.T) {
	cases := []struct {
		name          string
		title         string
		text          string
		wantTitle     string
		wantPrompt    string
		wantAssistant string
	}{
		{
			// Tier 2's `KEY: value` heuristic would swallow the rest of the
			// line. Cursor titles are truncated first prompts, so ordinary
			// text like this is the common case.
			name:          "title survives the tier 2 heuristic",
			title:         "fix the API key: rotation script",
			text:          "hello",
			wantTitle:     "fix the API key: rotation script",
			wantPrompt:    "hello",
			wantAssistant: "hello",
		},
		{
			name:          "tier 1 token is redacted everywhere",
			title:         "deploy using " + testToken,
			text:          "deploy using " + testToken,
			wantTitle:     "deploy using [REDACTED:grafana-cloud-token]",
			wantPrompt:    "deploy using [REDACTED:grafana-cloud-token]",
			wantAssistant: "deploy using [REDACTED:grafana-cloud-token]",
		},
		{
			// The prompt is where a human pastes a config file, so it takes
			// tier 2. Assistant text is model prose and keeps tier 1, like
			// the title.
			name:          "only the prompt gets tier 2",
			title:         "run with PASSWORD=hunter2",
			text:          "run with PASSWORD=hunter2",
			wantTitle:     "run with PASSWORD=hunter2",
			wantPrompt:    "run with PASSWORD=[REDACTED:env-secret-value]",
			wantAssistant: "run with PASSWORD=hunter2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frag := basicFragment(t)
			frag.UserPrompt = tc.text
			frag.Assistant = []fragment.AssistantSegment{{Text: tc.text}}

			got := MapFragment(Inputs{
				Fragment:       frag,
				Session:        &fragment.Session{ConversationTitle: tc.title},
				ContentCapture: agento11y.ContentCaptureModeFull,
				Now:            fixedTime,
			})

			if got.Generation.ConversationTitle != tc.wantTitle {
				t.Errorf("title = %q; want %q", got.Generation.ConversationTitle, tc.wantTitle)
			}
			var prompt, assistant string
			for _, msg := range got.Generation.Input {
				for _, p := range msg.Parts {
					if msg.Role == agento11y.RoleUser && p.Kind == agento11y.PartKindText {
						prompt = p.Text
					}
				}
			}
			for _, msg := range got.Generation.Output {
				for _, p := range msg.Parts {
					if p.Kind == agento11y.PartKindText {
						assistant = p.Text
					}
				}
			}
			if prompt != tc.wantPrompt {
				t.Errorf("prompt = %q; want %q", prompt, tc.wantPrompt)
			}
			if assistant != tc.wantAssistant {
				t.Errorf("assistant text = %q; want %q", assistant, tc.wantAssistant)
			}
		})
	}
}

func TestResolveStopStatus(t *testing.T) {
	cases := []struct {
		in   string
		want StopStatus
	}{
		{"", StopStatusCompleted},
		{"completed", StopStatusCompleted},
		{"success", StopStatusCompleted},
		{"ok", StopStatusCompleted},
		{"aborted", StopStatusAborted},
		{"cancelled", StopStatusAborted},
		{"canceled", StopStatusAborted},
		{"ABORTED", StopStatusAborted},
		{"error", StopStatusError},
		{"failed", StopStatusError},
		{"  ERROR  ", StopStatusError},
		{"unknown_value", StopStatusCompleted},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got := resolveStopStatus(&StopInput{Status: tc.in})
			if got != tc.want {
				t.Errorf("resolveStopStatus(%q) = %v; want %v", tc.in, got, tc.want)
			}
		})
	}
	if got := resolveStopStatus(nil); got != StopStatusCompleted {
		t.Errorf("nil StopInput should resolve to completed; got %v", got)
	}
}

// Cursor infers the provider via the shared mapperutil.InferProvider helper.
// MapFragment must keep wiring it into Model.Provider for the documented cases;
// the helper's own edge cases are covered in internal/mapperutil.
func TestMapFragment_InfersProviderFromModel(t *testing.T) {
	cases := []struct{ model, want string }{
		{"claude-sonnet-4-6", "anthropic"},
		{"gpt-5", "openai"},
		{"o3-mini", "openai"},
		{"gemini-2.5-pro", "gemini"},
		{"grok-4.5", "x-ai"},
		{"cursor-grok-4.6-high-fast", "x-ai"},
		{"some-random-model", "cursor"}, // no match → cursor fallback
		{"composer-2.5-fast", "cursor"},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			frag := &fragment.Fragment{ConversationID: "c", GenerationID: "g", Model: tc.model}
			got := MapFragment(Inputs{Fragment: frag, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: fixedTime})
			if got.Generation.Model.Provider != tc.want {
				t.Errorf("provider for model %q = %q; want %q", tc.model, got.Generation.Model.Provider, tc.want)
			}
		})
	}
}

func TestCanonicalizeCursorModel(t *testing.T) {
	cases := []struct{ in, want string }{
		{"cursor-grok-4.6-high-fast", "grok-4.6"},
		{"cursor-grok-4.6-xhigh-fast", "grok-4.6"},
		{"cursor-grok-4.6-xhigh", "grok-4.6"},
		{"cursor-grok-4.6-extra-high-fast", "grok-4.6"},
		{"cursor-grok-4.5-high-fast", "grok-4.5"},
		{"cursor-grok-4.5-medium", "grok-4.5"},
		{"cursor-grok-4.5", "grok-4.5"},
		{"CURSOR-GROK-4.6-HIGH-FAST", "GROK-4.6"},
		{"grok-4.5", "grok-4.5"},             // already a catalog id
		{"grok-4.7", "grok-4.7"},             // already a catalog id
		{"grok-4.7-high", "grok-4.7"},        // current composer slug, no cursor- prefix
		{"grok-4.7-medium", "grok-4.7"},      // current composer slug, no cursor- prefix
		{"grok-4.7-high-fast", "grok-4.7"},   // effort and speed, no cursor- prefix
		{"grok-4.7-medium-fast", "grok-4.7"}, // effort and speed, no cursor- prefix
		{"grok-4.1-fast", "grok-4.1-fast"},   // xAI's own *-fast SKU
		{"claude-sonnet-4-6", "claude-sonnet-4-6"},
		{"claude-opus-4-8-thinking-max", "claude-opus-4-8-thinking-max"},
		{"composer-2.5-fast", "composer-2.5-fast"},
		{"gpt-5-cursor", "gpt-5-cursor"},
		{"gpt-6.2-sol-medium", "gpt-6.2-sol"},
		{"gpt-5.6-sol-xhigh", "gpt-5.6-sol"},
		{"gpt-6.2-astra-high-fast", "gpt-6.2-astra"},
		{"gemini-4-neon-high", "gemini-4-neon"},
		{"muse-wonder-1.0-high", "muse-wonder-1.0"},
		{"claude-opus-5-5-high", "claude-opus-5-5"},
		{"o3-mini-high", "o3-mini"},
		{"gpt-6.2-sol", "gpt-6.2-sol"},                           // already a catalog id
		{"gpt-6.2-sol-healthcare", "gpt-6.2-sol-healthcare"},     // catalog variant, not an effort tier
		{"gpt-5.6-sol-pro", "gpt-5.6-sol-pro"},                   // catalog variant, not an effort tier
		{"claude-opus-5-5-fast", "claude-opus-5-5-fast"},         // Anthropic's own *-fast SKU
		{"mistral-medium", "mistral-medium"},                     // tier word is the model name
		{"claw-high", "claw-high"},                               // tier word is the model name
		{"cursor-composer-2.5-fast", "cursor-composer-2.5-fast"}, // cursor- prefix is Grok-only
		{"", ""},
		{"  cursor-grok-4.6-high-fast  ", "grok-4.6"},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			if got := canonicalizeCursorModel(tc.in); got != tc.want {
				t.Errorf("canonicalizeCursorModel(%q) = %q; want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestMapFragment_CanonicalizesCursorGrokForPricing(t *testing.T) {
	cases := []struct {
		name         string
		model        string
		provider     string
		wantProvider string
		wantName     string
		wantResponse string
	}{
		{
			name:         "high-fast slug",
			model:        "cursor-grok-4.6-high-fast",
			wantProvider: "x-ai",
			wantName:     "grok-4.6",
			wantResponse: "cursor-grok-4.6-high-fast",
		},
		{
			name:         "xhigh-fast slug is not truncated to grok-*-x",
			model:        "cursor-grok-4.6-xhigh-fast",
			wantProvider: "x-ai",
			wantName:     "grok-4.6",
			wantResponse: "cursor-grok-4.6-xhigh-fast",
		},
		{
			name:         "xhigh slug",
			model:        "cursor-grok-4.6-xhigh",
			wantProvider: "x-ai",
			wantName:     "grok-4.6",
			wantResponse: "cursor-grok-4.6-xhigh",
		},
		{
			name:         "medium slug",
			model:        "cursor-grok-4.5-medium",
			wantProvider: "x-ai",
			wantName:     "grok-4.5",
			wantResponse: "cursor-grok-4.5-medium",
		},
		{
			name:         "bare model_id",
			model:        "grok-4.5",
			wantProvider: "x-ai",
			wantName:     "grok-4.5",
			wantResponse: "grok-4.5",
		},
		{
			name:         "current composer slug without cursor- prefix",
			model:        "grok-4.7-high",
			wantProvider: "x-ai",
			wantName:     "grok-4.7",
			wantResponse: "grok-4.7-high",
		},
		{
			name:         "generic cursor provider is overridden",
			model:        "cursor-grok-4.5-high-fast",
			provider:     "cursor",
			wantProvider: "x-ai",
			wantName:     "grok-4.5",
			wantResponse: "cursor-grok-4.5-high-fast",
		},
		{
			name:         "explicit vendor is kept",
			model:        "cursor-grok-4.5-high-fast",
			provider:     "xai",
			wantProvider: "xai",
			wantName:     "grok-4.5",
			wantResponse: "cursor-grok-4.5-high-fast",
		},
		{
			name:         "gpt effort slug",
			model:        "gpt-6.2-sol-medium",
			provider:     "cursor",
			wantProvider: "openai",
			wantName:     "gpt-6.2-sol",
			wantResponse: "gpt-6.2-sol-medium",
		},
		{
			name:         "gemini effort slug",
			model:        "gemini-4-neon-high",
			provider:     "cursor",
			wantProvider: "gemini",
			wantName:     "gemini-4-neon",
			wantResponse: "gemini-4-neon-high",
		},
		{
			name:         "claude composer slug is unchanged",
			model:        "claude-opus-4-8-thinking-max",
			wantProvider: "anthropic",
			wantName:     "claude-opus-4-8-thinking-max",
			wantResponse: "claude-opus-4-8-thinking-max",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frag := &fragment.Fragment{
				ConversationID: "c",
				GenerationID:   "g",
				Model:          tc.model,
				Provider:       tc.provider,
			}
			got := MapFragment(Inputs{Fragment: frag, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: fixedTime})
			if got.Generation.Model.Provider != tc.wantProvider {
				t.Errorf("Provider = %q; want %q", got.Generation.Model.Provider, tc.wantProvider)
			}
			if got.Generation.Model.Name != tc.wantName {
				t.Errorf("Name = %q; want %q", got.Generation.Model.Name, tc.wantName)
			}
			if got.Generation.ResponseModel != tc.wantResponse {
				t.Errorf("ResponseModel = %q; want %q", got.Generation.ResponseModel, tc.wantResponse)
			}
			if got.Start.Model.Provider != tc.wantProvider || got.Start.Model.Name != tc.wantName {
				t.Errorf("Start.Model = %+v; want %s/%s", got.Start.Model, tc.wantProvider, tc.wantName)
			}
		})
	}
}

func TestResolveUserID(t *testing.T) {
	cases := []struct {
		name         string
		override     string
		payloadEmail string
		want         string
	}{
		{"override wins", "alice@example.com", "bob@example.com", "alice@example.com"},
		{"override trimmed", "  alice@example.com\t", "bob@example.com", "alice@example.com"},
		{"falls back to payload email", "", "bob@example.com", "bob@example.com"},
		{"payload email trimmed", "", "  bob@example.com  ", "bob@example.com"},
		{"whitespace override falls through", "   ", "bob@example.com", "bob@example.com"},
		{"both empty", "", "", ""},
		{"both whitespace-only", "  ", "\t", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveUserID(tc.override, tc.payloadEmail); got != tc.want {
				t.Fatalf("resolveUserID(%q, %q) = %q; want %q",
					tc.override, tc.payloadEmail, got, tc.want)
			}
		})
	}
}

func TestMapFragment_MissingModelAndProvider_FallsBackToCursor(t *testing.T) {
	frag := &fragment.Fragment{
		ConversationID: "conv",
		GenerationID:   "gen",
	}
	got := MapFragment(Inputs{
		Fragment:       frag,
		ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
		Now:            fixedTime,
	})
	if got.Generation.Model.Provider != "cursor" {
		t.Errorf("Provider = %q; want cursor", got.Generation.Model.Provider)
	}
	if got.Generation.Model.Name != "unknown" {
		t.Errorf("Name = %q; want unknown", got.Generation.Model.Name)
	}
}

func TestMapFragment_ConversationTitleFromSession(t *testing.T) {
	got := MapFragment(Inputs{
		Fragment: basicFragment(t),
		Session: &fragment.Session{
			ConversationID:    "conv-1",
			ConversationTitle: "list go files",
		},
		ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
		Now:            fixedTime,
	})
	if got.Start.ConversationTitle != "list go files" {
		t.Errorf("Start.ConversationTitle = %q; want %q", got.Start.ConversationTitle, "list go files")
	}
	if got.Generation.ConversationTitle != "list go files" {
		t.Errorf("Generation.ConversationTitle = %q; want %q", got.Generation.ConversationTitle, "list go files")
	}
}

func TestMapFragment_ConversationTitleFallsBackToUserPrompt(t *testing.T) {
	got := MapFragment(Inputs{
		Fragment:       basicFragment(t),
		ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
		Now:            fixedTime,
	})
	if got.Start.ConversationTitle != "hello" {
		t.Errorf("Start.ConversationTitle = %q; want hello from UserPrompt", got.Start.ConversationTitle)
	}
	if got.Generation.ConversationTitle != "hello" {
		t.Errorf("Generation.ConversationTitle = %q; want hello from UserPrompt", got.Generation.ConversationTitle)
	}
}

func TestMapFragment_ConversationTitleFallsBackToConversationID(t *testing.T) {
	frag := basicFragment(t)
	frag.UserPrompt = ""
	got := MapFragment(Inputs{
		Fragment:       frag,
		ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
		Now:            fixedTime,
	})
	if got.Start.ConversationTitle != "conv-1" {
		t.Errorf("Start.ConversationTitle = %q; want conv-1", got.Start.ConversationTitle)
	}
	if got.Generation.ConversationTitle != "conv-1" {
		t.Errorf("Generation.ConversationTitle = %q; want conv-1", got.Generation.ConversationTitle)
	}
}

func TestMapFragment_ConversationTitlePrefersSessionOverPrompt(t *testing.T) {
	got := MapFragment(Inputs{
		Fragment: basicFragment(t),
		Session: &fragment.Session{
			ConversationID:    "conv-1",
			ConversationTitle: "session title",
		},
		ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
		Now:            fixedTime,
	})
	if got.Generation.ConversationTitle != "session title" {
		t.Errorf("ConversationTitle = %q; want session title", got.Generation.ConversationTitle)
	}
}

func TestMapFragment_BuiltinTags(t *testing.T) {
	got := MapFragment(Inputs{
		Fragment: basicFragment(t),
		Session: &fragment.Session{
			ConversationID: "conv-1",
			WorkspaceRoots: []string{"/no-such-dir-without-git"},
		},
		// Full capture: metadata_only leaves cwd out, so where it comes from
		// is only visible here.
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            fixedTime,
	})
	// No real .git → git.branch absent.
	if _, ok := got.Generation.Tags["git.branch"]; ok {
		t.Errorf("git.branch should be absent when no .git resolves; got %q",
			got.Generation.Tags["git.branch"])
	}
	if got.Generation.Tags["cwd"] != "/repo" {
		t.Errorf("cwd should come from first tool record; got %q", got.Generation.Tags["cwd"])
	}
}

func TestMapFragment_TokenUsage(t *testing.T) {
	in, out := int64(100), int64(50)
	frag := basicFragment(t)
	frag.TokenUsage = &fragment.TokenCounts{InputTokens: &in, OutputTokens: &out}

	got := MapFragment(Inputs{
		Fragment:       frag,
		ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
		Now:            fixedTime,
	})
	if got.Generation.Usage.InputTokens != 100 {
		t.Errorf("InputTokens = %d; want 100", got.Generation.Usage.InputTokens)
	}
	if got.Generation.Usage.OutputTokens != 50 {
		t.Errorf("OutputTokens = %d; want 50", got.Generation.Usage.OutputTokens)
	}
	if got.Generation.Usage.TotalTokens != 150 {
		t.Errorf("TotalTokens = %d; want 150", got.Generation.Usage.TotalTokens)
	}
}

func TestExtractCallError(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{"nil error", nil, "cursor_stop_error"},
		{"empty bytes", []byte(""), "cursor_stop_error"},
		{"json string", []byte(`"boom"`), "boom"},
		{"json object with message", []byte(`{"message":"timeout","code":"E1"}`), "timeout"},
		{"json object missing message", []byte(`{"code":"E1"}`), "cursor_stop_error"},
		{"unparseable", []byte("garbage"), "cursor_stop_error"},
		{
			"secret in string is redacted",
			[]byte(`"auth failed for glc_abcdefghijklmnopqrstuvwxyz"`),
			"auth failed for [REDACTED:grafana-cloud-token]",
		},
		{
			"secret in object message is redacted",
			[]byte(`{"message":"auth failed for glc_abcdefghijklmnopqrstuvwxyz","code":"E1"}`),
			"auth failed for [REDACTED:grafana-cloud-token]",
		},
		{
			// Tier 1 only: a message like `retry limit: 3` must survive.
			"tier 2 heuristic does not fire",
			[]byte(`"request failed, retry limit: 3"`),
			"request failed, retry limit: 3",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractCallError(&StopInput{Error: tc.in}, redact.New())
			if got.Error() != tc.want {
				t.Errorf("got %q; want %q", got.Error(), tc.want)
			}
		})
	}
}

func TestMapFragment_StopStatusError_PopulatesCallError(t *testing.T) {
	got := MapFragment(Inputs{
		Fragment:       basicFragment(t),
		Stop:           &StopInput{Status: "error", Error: []byte(`"network failure"`)},
		ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
		Now:            fixedTime,
	})
	if got.StopStatus != StopStatusError {
		t.Errorf("StopStatus = %v; want error", got.StopStatus)
	}
	if got.CallError == nil || got.CallError.Error() != "network failure" {
		t.Errorf("CallError = %v; want 'network failure'", got.CallError)
	}
}

func TestBuildToolDefinitions_DedupAndSort(t *testing.T) {
	tools := []fragment.ToolRecord{
		{ToolName: "Write"},
		{ToolName: "Read"},
		{ToolName: "Read"}, // dup
		{ToolName: ""},     // skipped
		{ToolName: "Bash"},
	}
	got := buildToolDefinitions(tools)
	if len(got) != 3 {
		t.Fatalf("got %d defs; want 3 (got %+v)", len(got), got)
	}
	wantNames := []string{"Bash", "Read", "Write"}
	for i, def := range got {
		if def.Name != wantNames[i] {
			t.Errorf("got[%d].Name = %q; want %q", i, def.Name, wantNames[i])
		}
		if def.Type != "function" {
			t.Errorf("got[%d].Type = %q; want function", i, def.Type)
		}
	}
}

func TestMapFragment_EffectiveVersionStableAcrossToolSubsets(t *testing.T) {
	session := &fragment.Session{CursorVersion: "0.45.2"}

	fragA := basicFragment(t)
	fragA.Tools = []fragment.ToolRecord{{ToolName: "Read", ToolUseID: "t1"}}

	fragB := basicFragment(t)
	fragB.Tools = []fragment.ToolRecord{{ToolName: "Bash", ToolUseID: "t2"}}

	gotA := MapFragment(Inputs{Fragment: fragA, Session: session, ContentCapture: agento11y.ContentCaptureModeFull, Now: fixedTime})
	gotB := MapFragment(Inputs{Fragment: fragB, Session: session, ContentCapture: agento11y.ContentCaptureModeFull, Now: fixedTime})

	if gotA.Generation.EffectiveVersion == "" {
		t.Fatalf("EffectiveVersion is empty; expected raw cursorVersion")
	}
	if gotA.Generation.EffectiveVersion != gotB.Generation.EffectiveVersion {
		t.Fatalf("EffectiveVersion mismatch across turns: %q vs %q", gotA.Generation.EffectiveVersion, gotB.Generation.EffectiveVersion)
	}
	if gotA.Generation.EffectiveVersion != gotA.Generation.AgentVersion {
		t.Fatalf("EffectiveVersion %q should equal AgentVersion %q", gotA.Generation.EffectiveVersion, gotA.Generation.AgentVersion)
	}
	if gotA.Start.EffectiveVersion != gotA.Generation.EffectiveVersion {
		t.Fatalf("Start.EffectiveVersion %q != Generation.EffectiveVersion %q", gotA.Start.EffectiveVersion, gotA.Generation.EffectiveVersion)
	}
}

// TestMapFragmentAgentNameOverride pins the exported identity against
// Inputs.AgentName on both the start and the generation.
func TestMapFragmentAgentNameOverride(t *testing.T) {
	tests := []struct {
		name      string
		agentName string
		want      string
	}{
		{name: "blank keeps the product name", want: AgentName},
		{name: "override", agentName: "cursor-e2e", want: "cursor-e2e"},
		{name: "override is trimmed", agentName: "  spaced  ", want: "spaced"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MapFragment(Inputs{
				Fragment:       basicFragment(t),
				AgentName:      tt.agentName,
				ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
				Now:            fixedTime,
			})
			if got.Generation.AgentName != tt.want || got.Start.AgentName != tt.want {
				t.Fatalf("AgentName = %q/%q, want %q", got.Start.AgentName, got.Generation.AgentName, tt.want)
			}
		})
	}
}

// TestMapFragment_EntrypointTag pins the built-in entrypoint tag the other
// coding-agent plugins set: Codex hardcodes its product name and Claude Code
// copies the transcript's entrypoint. Cursor's tags.Build already supported
// it; the mapper just never set it.
func TestMapFragment_EntrypointTag(t *testing.T) {
	got := MapFragment(Inputs{
		Fragment:       basicFragment(t),
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            fixedTime,
	})
	if got.Generation.Tags["entrypoint"] != "grok-build" {
		t.Fatalf("Generation.Tags[entrypoint] = %q; want grok-build", got.Generation.Tags["entrypoint"])
	}
	if got.Start.Tags["entrypoint"] != "grok-build" {
		t.Fatalf("Start.Tags[entrypoint] = %q; want grok-build", got.Start.Tags["entrypoint"])
	}
}

func TestMapFragment_PushesTag(t *testing.T) {
	frag := basicFragment(t)
	frag.Pushes = "fixture/deploy:feat@abc"
	got := MapFragment(Inputs{Fragment: frag, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: fixedTime})
	if got.Generation.Tags[autotag.KeyPushes] != "fixture/deploy:feat@abc" {
		t.Fatalf("Generation.Tags[%s] = %q; want the fragment's pushes", autotag.KeyPushes, got.Generation.Tags[autotag.KeyPushes])
	}

	got = MapFragment(Inputs{Fragment: basicFragment(t), ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: fixedTime})
	if _, ok := got.Generation.Tags[autotag.KeyPushes]; ok {
		t.Fatalf("Generation.Tags[%s] set without pushes", autotag.KeyPushes)
	}
}

// TestMapFragment_AgentVersionOverride pins the AGENTO11Y_AGENT_VERSION path:
// the override replaces the session's cursor_version on the generation and
// its start, and a blank override keeps the session's version.
func TestMapFragment_AgentVersionOverride(t *testing.T) {
	session := &fragment.Session{CursorVersion: "0.45.2"}

	got := MapFragment(Inputs{
		Fragment:       basicFragment(t),
		Session:        session,
		ContentCapture: agento11y.ContentCaptureModeFull,
		AgentVersion:   "9.9.9",
		Now:            fixedTime,
	})
	if got.Generation.AgentVersion != "9.9.9" || got.Generation.EffectiveVersion != "9.9.9" {
		t.Fatalf("AgentVersion = %q, EffectiveVersion = %q; want the override on both", got.Generation.AgentVersion, got.Generation.EffectiveVersion)
	}
	if got.Start.AgentVersion != "9.9.9" || got.Start.EffectiveVersion != "9.9.9" {
		t.Fatalf("Start.AgentVersion = %q, Start.EffectiveVersion = %q; want the override on both", got.Start.AgentVersion, got.Start.EffectiveVersion)
	}

	got = MapFragment(Inputs{
		Fragment:       basicFragment(t),
		Session:        session,
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            fixedTime,
	})
	if got.Generation.AgentVersion != "0.45.2" {
		t.Fatalf("AgentVersion = %q; want the session version without an override", got.Generation.AgentVersion)
	}
}

// TestMapFragmentBoundsToolPayloads pins the export bound on tool arguments
// and results, the same cap the Claude Code and Codex mappers apply.
func TestMapFragmentBoundsToolPayloads(t *testing.T) {
	frag := basicFragment(t)
	frag.Tools[0].ToolInput = json.RawMessage(`"` + strings.Repeat("a", mapperutil.MaxToolInputBytes+100) + `"`)
	frag.Tools[0].ToolOutput = json.RawMessage(`"` + strings.Repeat("b", mapperutil.MaxToolResultBytes+100) + `"`)

	got := MapFragment(Inputs{
		Fragment:       frag,
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            fixedTime,
	})

	var input, result []byte
	for _, msg := range got.Generation.Output {
		for _, p := range msg.Parts {
			if p.ToolCall != nil {
				input = p.ToolCall.InputJSON
			}
		}
	}
	for _, msg := range got.Generation.Input {
		for _, p := range msg.Parts {
			if p.ToolResult != nil {
				result = p.ToolResult.ContentJSON
			}
		}
	}
	if input == nil || result == nil {
		t.Fatal("full mode should export both the tool call and the tool result")
	}
	for _, tt := range []struct {
		what  string
		raw   []byte
		limit int
	}{{"tool input", input, mapperutil.MaxToolInputBytes}, {"tool result", result, mapperutil.MaxToolResultBytes}} {
		if !json.Valid(tt.raw) {
			t.Fatalf("%s is not valid JSON after bounding: %.60s", tt.what, tt.raw)
		}
		if !strings.Contains(string(tt.raw), "[truncated]") {
			t.Fatalf("%s was not truncated: %d bytes", tt.what, len(tt.raw))
		}
		if len(tt.raw) > tt.limit+32 {
			t.Fatalf("%s is %d bytes after bounding, want at most %d plus the marker", tt.what, len(tt.raw), tt.limit)
		}
	}
}

// TestMapFragment_WorkingDirectoryTagFollowsCaptureMode pins that the mapper
// passes its capture mode to the built-in tags: metadata_only leaves out the
// working directory.
func TestMapFragment_WorkingDirectoryTagFollowsCaptureMode(t *testing.T) {
	for _, tc := range []struct {
		mode agento11y.ContentCaptureMode
		want bool
	}{
		{agento11y.ContentCaptureModeFull, true},
		{agento11y.ContentCaptureModeMetadataOnly, false},
	} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			got := MapFragment(Inputs{Fragment: basicFragment(t), ContentCapture: tc.mode, Now: fixedTime})
			for name, tags := range map[string]map[string]string{"start": got.Start.Tags, "generation": got.Generation.Tags} {
				if _, present := tags["cwd"]; present != tc.want {
					t.Errorf("%s cwd tag present = %v, want %v", name, present, tc.want)
				}
			}
		})
	}
}

// TestMapFragment_ThinkingText pins the thinking export: one thinking part per
// stored block, redacted and bounded, ahead of the tool calls and text, and
// dropped under metadata_only while ThinkingEnabled stays.
func TestMapFragment_ThinkingText(t *testing.T) {
	long := strings.Repeat("x", mapperutil.MaxThinkingBytes+10)
	for _, tc := range []struct {
		mode agento11y.ContentCaptureMode
		want bool
	}{
		{agento11y.ContentCaptureModeFull, true},
		{agento11y.ContentCaptureModeNoToolContent, true},
		{agento11y.ContentCaptureModeMetadataOnly, false},
	} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			frag := basicFragment(t)
			frag.Thinking = []fragment.ThinkingSegment{{Text: "found " + testToken}, {Text: long}}

			got := MapFragment(Inputs{Fragment: frag, ContentCapture: tc.mode, Now: fixedTime})

			if got.Generation.ThinkingEnabled == nil || !*got.Generation.ThinkingEnabled {
				t.Error("ThinkingEnabled not set")
			}
			var thinking []string
			for _, msg := range got.Generation.Output {
				for _, p := range msg.Parts {
					if p.Kind == agento11y.PartKindThinking {
						thinking = append(thinking, p.Thinking)
					}
				}
			}
			if !tc.want {
				if len(thinking) != 0 {
					t.Errorf("thinking exported in %s: %d parts", tc.mode, len(thinking))
				}
				return
			}
			if len(thinking) != 2 {
				t.Fatalf("thinking parts = %d; want 2", len(thinking))
			}
			if thinking[0] != "found [REDACTED:grafana-cloud-token]" {
				t.Errorf("thinking[0] = %q; want redacted", thinking[0])
			}
			if thinking[1] != strings.Repeat("x", mapperutil.MaxThinkingBytes)+" [truncated]" {
				t.Errorf("thinking[1] = %d bytes; want bounded to %d plus marker", len(thinking[1]), mapperutil.MaxThinkingBytes)
			}
			if first := got.Generation.Output[0].Parts[0]; first.Kind != agento11y.PartKindThinking {
				t.Errorf("first output part = %q; want thinking ahead of tool calls and text", first.Kind)
			}
		})
	}
}
