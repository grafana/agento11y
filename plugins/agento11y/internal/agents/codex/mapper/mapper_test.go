package mapper

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/codexlog"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
)

func TestMapMetadataOnlyStripsTextButKeepsToolStructure(t *testing.T) {
	f := &fragment.Fragment{
		SessionID: "sess",
		TurnID:    "turn",
		Model:     "gpt-5.5",
		Prompt:    "hello",
		Tools: []fragment.ToolRecord{{
			ToolName:  "Bash",
			ToolUseID: "tool-1",
		}},
		LastAssistantMessage: "done",
	}
	got := Map(Inputs{Fragment: f, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})
	if len(got.Generation.Input) != 0 {
		t.Fatalf("metadata_only input len = %d, want 0", len(got.Generation.Input))
	}
	if len(got.Generation.Output) != 1 || got.Generation.Output[0].Parts[0].ToolCall == nil {
		t.Fatalf("metadata_only should retain tool-call structure, got %+v", got.Generation.Output)
	}
}

func TestMapFullRedactsContent(t *testing.T) {
	const secret = "glc_abcdefghijklmnopqrstuvwxyz"

	tests := []struct {
		name                string
		skipPromptRedaction bool
		wantPromptRedacted  bool
	}{
		{name: "redacts every field by default", wantPromptRedacted: true},
		{name: "opt-out exports the prompt unredacted", skipPromptRedaction: true, wantPromptRedacted: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]string{"token": secret})
			f := &fragment.Fragment{
				SessionID:            "sess",
				TurnID:               "turn",
				Model:                "gpt-5.5",
				Prompt:               "token " + secret + " PASSWORD=hunter2",
				LastAssistantMessage: "saw " + secret + " PASSWORD=hunter2",
				Tools: []fragment.ToolRecord{{
					ToolName:     "Bash",
					ToolUseID:    "tool-1",
					ToolInput:    raw,
					ToolResponse: raw,
				}},
			}
			got := Map(Inputs{
				Fragment:            f,
				ContentCapture:      agento11y.ContentCaptureModeFull,
				SkipPromptRedaction: tt.skipPromptRedaction,
				Now:                 time.Unix(1, 0),
			})

			prompt := got.Generation.Input[0].Parts[0].Text
			if gotRedacted := !strings.Contains(prompt, secret); gotRedacted != tt.wantPromptRedacted {
				t.Fatalf("prompt redacted = %v, want %v: %s", gotRedacted, tt.wantPromptRedacted, prompt)
			}

			// The opt-out covers the prompt only.
			assistant := got.Generation.Output[len(got.Generation.Output)-1].Parts[0].Text
			toolInput := string(got.Generation.Output[0].Parts[0].ToolCall.InputJSON)
			toolResult := string(got.Generation.Input[1].Parts[0].ToolResult.ContentJSON)
			if !json.Valid([]byte(toolInput)) || !json.Valid([]byte(toolResult)) {
				t.Fatalf("redacted tool JSON must remain valid: input=%s result=%s", toolInput, toolResult)
			}
			combined := assistant + toolInput + toolResult
			if strings.Contains(combined, secret) {
				t.Fatalf("unredacted secret outside the prompt: %s", combined)
			}
			if !strings.Contains(combined, "[REDACTED:grafana-cloud-token]") {
				t.Fatalf("expected redaction marker in generation: %s", combined)
			}

			// The tier split: a prompt is where a config file gets pasted, so
			// it takes tier 2 as well. Assistant prose keeps tier 1 only,
			// because tier 2 replaces the word after any `key:` in a sentence.
			wantTier2Prompt := tt.wantPromptRedacted
			if got := strings.Contains(prompt, "PASSWORD=[REDACTED:env-secret-value]"); got != wantTier2Prompt {
				t.Errorf("prompt got tier 2 = %v, want %v: %s", got, wantTier2Prompt, prompt)
			}
			if !strings.Contains(assistant, "PASSWORD=hunter2") {
				t.Errorf("assistant text got tier 2: %s", assistant)
			}

			// Structure, usage, and IDs do not depend on the flag.
			if got.Generation.ID != GenerationID("sess", "turn") {
				t.Errorf("generation ID = %q, want the deterministic session/turn ID", got.Generation.ID)
			}
			if got.Generation.Output[0].Parts[0].ToolCall.Name != "Bash" {
				t.Errorf("tool name = %q, want Bash", got.Generation.Output[0].Parts[0].ToolCall.Name)
			}
		})
	}
}

// TestMapRawContentSkipsRedaction covers the history importer, which runs one
// framework Sanitizer over every turn. Redacting here as well would run the
// same patterns twice over the same text.
func TestMapRawContentSkipsRedaction(t *testing.T) {
	secret := "glc_abcdefghijklmnopqrstuvwxyz"
	raw, _ := json.Marshal(map[string]string{"token": secret})
	newFragment := func() *fragment.Fragment {
		return &fragment.Fragment{
			SessionID:            "sess",
			TurnID:               "turn",
			Model:                "gpt-5.5",
			Prompt:               "token " + secret,
			LastAssistantMessage: "saw " + secret,
			Tools: []fragment.ToolRecord{{
				ToolName:     "Bash",
				ToolUseID:    "tool-1",
				ToolInput:    raw,
				ToolResponse: raw,
			}},
		}
	}

	tests := []struct {
		name       string
		rawContent bool
		wantSecret bool
	}{
		{name: "live capture redacts", rawContent: false, wantSecret: false},
		{name: "import keeps raw content", rawContent: true, wantSecret: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Map(Inputs{
				Fragment:       newFragment(),
				ContentCapture: agento11y.ContentCaptureModeFull,
				RawContent:     tt.rawContent,
				Now:            time.Unix(1, 0),
			})
			combined := got.Generation.Input[0].Parts[0].Text +
				got.Generation.Output[len(got.Generation.Output)-1].Parts[0].Text +
				string(got.Generation.Output[0].Parts[0].ToolCall.InputJSON) +
				string(got.Generation.Input[1].Parts[0].ToolResult.ContentJSON)
			if strings.Contains(combined, secret) != tt.wantSecret {
				t.Fatalf("secret present = %v, want %v: %s", !tt.wantSecret, tt.wantSecret, combined)
			}
			if tt.wantSecret && strings.Contains(combined, "[REDACTED:") {
				t.Fatalf("raw content still went through the redactor: %s", combined)
			}
		})
	}
}

func TestMapFullWithMetadataSpansPreservesStartModeAndFullPayload(t *testing.T) {
	f := &fragment.Fragment{
		SessionID:            "sess",
		TurnID:               "turn",
		Model:                "gpt-5.5",
		Prompt:               "hello",
		LastAssistantMessage: "done",
		Tools: []fragment.ToolRecord{{
			ToolName:     "Bash",
			ToolUseID:    "tool-1",
			ToolInput:    json.RawMessage(`{"cmd":"echo hi"}`),
			ToolResponse: json.RawMessage(`{"output":"hi"}`),
		}},
	}

	got := Map(Inputs{Fragment: f, ContentCapture: agento11y.ContentCaptureModeFullWithMetadataSpans, Now: time.Unix(1, 0)})
	if got.Start.ContentCapture != agento11y.ContentCaptureModeFullWithMetadataSpans {
		t.Fatalf("Start.ContentCapture = %v; want FullWithMetadataSpans", got.Start.ContentCapture)
	}
	if len(got.Generation.Input) == 0 || got.Generation.Input[0].Parts[0].Text == "" {
		t.Fatalf("full_with_metadata_spans should keep full gRPC input payload: %+v", got.Generation.Input)
	}
	if len(got.Generation.Output) == 0 || got.Generation.Output[0].Parts[0].ToolCall == nil || len(got.Generation.Output[0].Parts[0].ToolCall.InputJSON) == 0 {
		t.Fatalf("full_with_metadata_spans should keep full gRPC tool payload: %+v", got.Generation.Output)
	}
}

func TestMapFullRedactsInvalidJSONAsJSONString(t *testing.T) {
	secret := "glc_abcdefghijklmnopqrstuvwxyz"
	f := &fragment.Fragment{
		SessionID: "sess",
		TurnID:    "turn",
		Model:     "gpt-5.5",
		Tools: []fragment.ToolRecord{{
			ToolName:     "Bash",
			ToolUseID:    "tool-1",
			ToolResponse: json.RawMessage(`token=` + secret),
		}},
	}
	got := Map(Inputs{Fragment: f, ContentCapture: agento11y.ContentCaptureModeFull, Now: time.Unix(1, 0)})
	toolResult := got.Generation.Input[0].Parts[0].ToolResult.ContentJSON
	if !json.Valid(toolResult) {
		t.Fatalf("redacted invalid JSON fallback must be valid JSON: %s", string(toolResult))
	}
	if strings.Contains(string(toolResult), secret) {
		t.Fatalf("unredacted secret in generation: %s", string(toolResult))
	}
}

func TestMapFullRedactsSensitiveJSONKeys(t *testing.T) {
	raw := json.RawMessage(`{
		"password": "hunter2",
		"client_secret": "short-secret",
		"token": "short-token",
		"api_key": "short-api-key",
		"clientSecret": "short-camel-secret",
		"headers": {
			"Authorization": "Bearer short"
		},
		"nested": [
			{"access_key": "short-access-key"}
		],
		"safe": "visible"
	}`)
	f := &fragment.Fragment{
		SessionID: "sess",
		TurnID:    "turn",
		Model:     "gpt-5.5",
		Tools: []fragment.ToolRecord{{
			ToolName:     "Bash",
			ToolUseID:    "tool-1",
			ToolResponse: raw,
		}},
	}
	got := Map(Inputs{Fragment: f, ContentCapture: agento11y.ContentCaptureModeFull, Now: time.Unix(1, 0)})
	toolResult := string(got.Generation.Input[0].Parts[0].ToolResult.ContentJSON)
	for _, secret := range []string{"hunter2", "short-secret", "short-token", "short-api-key", "short-camel-secret", "Bearer short", "short-access-key"} {
		if strings.Contains(toolResult, secret) {
			t.Fatalf("secret %q leaked in redacted JSON: %s", secret, toolResult)
		}
	}
	if !strings.Contains(toolResult, "[REDACTED:json-secret-field]") {
		t.Fatalf("expected sensitive JSON field redaction marker: %s", toolResult)
	}
	if !strings.Contains(toolResult, "visible") {
		t.Fatalf("safe value should remain visible: %s", toolResult)
	}
	if !json.Valid([]byte(toolResult)) {
		t.Fatalf("redacted JSON must remain valid: %s", toolResult)
	}
}

func TestMapResolvesGitBranchFromCwd(t *testing.T) {
	// Fragment cwd points at a temp dir containing a `.git/HEAD` symbolic
	// ref, so the gitbranch resolver finds the branch without shelling
	// out. Mirrors the cursor tags-package fixture.
	cases := []struct {
		name    string
		headRaw string
		want    string
	}{
		{name: "regular branch", headRaw: "ref: refs/heads/feature/codex\n", want: "feature/codex"},
		{name: "detached HEAD", headRaw: "abcdef0123456789abcdef0123456789abcdef01\n", want: "abcdef012345"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			gitHead := filepath.Join(root, ".git", "HEAD")
			if err := os.MkdirAll(filepath.Dir(gitHead), 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(gitHead, []byte(tc.headRaw), 0o644); err != nil {
				t.Fatalf("write head: %v", err)
			}
			f := &fragment.Fragment{
				SessionID: "sess",
				TurnID:    "turn",
				Model:     "gpt-5.5",
				Cwd:       root,
			}
			got := Map(Inputs{Fragment: f, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})
			if got.Generation.Tags["git.branch"] != tc.want {
				t.Fatalf("git.branch = %q, want %q", got.Generation.Tags["git.branch"], tc.want)
			}
			// The branch still resolves from the working directory, but
			// metadata_only keeps the path itself on the machine.
			if _, ok := got.Generation.Tags["cwd"]; ok {
				t.Fatalf("cwd exported under metadata_only: %+v", got.Generation.Tags)
			}
		})
	}
}

func TestMapOmitsGitBranchWhenNoCheckout(t *testing.T) {
	root := t.TempDir()
	f := &fragment.Fragment{
		SessionID: "sess",
		TurnID:    "turn",
		Model:     "gpt-5.5",
		Cwd:       root,
	}
	got := Map(Inputs{Fragment: f, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})
	if _, ok := got.Generation.Tags["git.branch"]; ok {
		t.Fatalf("git.branch should be absent when no .git found; got tags=%+v", got.Generation.Tags)
	}
	// metadata_only keeps the working directory on the machine.
	if _, ok := got.Generation.Tags["cwd"]; ok {
		t.Fatalf("cwd exported under metadata_only: %+v", got.Generation.Tags)
	}
}

func TestMapAddsStopHookActiveTag(t *testing.T) {
	f := &fragment.Fragment{
		SessionID:      "sess",
		TurnID:         "turn",
		Model:          "gpt-5.5",
		StopHookActive: true,
	}
	got := Map(Inputs{Fragment: f, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})
	if got.Generation.Tags["codex.stop_hook_active"] != "true" {
		t.Fatalf("stop hook tag = %q, want true", got.Generation.Tags["codex.stop_hook_active"])
	}
}

func TestMapAddsOriginatorTag(t *testing.T) {
	f := &fragment.Fragment{SessionID: "sess", TurnID: "turn", Model: "gpt-5.5"}
	got := Map(Inputs{Fragment: f, Originator: " Codex Desktop ", ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})
	if got.Start.Tags["codex.originator"] != "Codex Desktop" || got.Generation.Tags["codex.originator"] != "Codex Desktop" {
		t.Fatalf("originator tags = start %q, generation %q; want Codex Desktop", got.Start.Tags["codex.originator"], got.Generation.Tags["codex.originator"])
	}

	got = Map(Inputs{Fragment: f, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})
	if _, ok := got.Generation.Tags["codex.originator"]; ok {
		t.Fatalf("originator tag set without an originator: %q", got.Generation.Tags["codex.originator"])
	}
}

func TestMapAddsPushesTag(t *testing.T) {
	f := &fragment.Fragment{SessionID: "sess", TurnID: "turn", Model: "gpt-5.5", Pushes: "fixture/deploy:feat@abc"}
	got := Map(Inputs{Fragment: f, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})
	if got.Generation.Tags[autotag.KeyPushes] != "fixture/deploy:feat@abc" {
		t.Fatalf("%s = %q, want the fragment's pushes", autotag.KeyPushes, got.Generation.Tags[autotag.KeyPushes])
	}

	f.Pushes = ""
	got = Map(Inputs{Fragment: f, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})
	if _, ok := got.Generation.Tags[autotag.KeyPushes]; ok {
		t.Fatalf("%s set without pushes: %q", autotag.KeyPushes, got.Generation.Tags[autotag.KeyPushes])
	}
}

func TestMapDoesNotShareTagOrMetadataMaps(t *testing.T) {
	f := &fragment.Fragment{
		SessionID: "child",
		TurnID:    "child-turn",
		Model:     "gpt-5.5",
	}
	link := &fragment.SubagentLink{
		ChildSessionID:     "child",
		ParentSessionID:    "parent",
		ParentGenerationID: "parent-gen",
	}

	got := Map(Inputs{Fragment: f, SubagentLink: link, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})
	got.Start.Tags["start-only"] = "true"
	got.Start.Metadata["start-only"] = "true"

	if _, ok := got.Generation.Tags["start-only"]; ok {
		t.Fatalf("Generation.Tags shares Start.Tags: %+v", got.Generation.Tags)
	}
	if _, ok := got.Generation.Metadata["start-only"]; ok {
		t.Fatalf("Generation.Metadata shares Start.Metadata: %+v", got.Generation.Metadata)
	}
}

func TestMapResolvedSubagentLink(t *testing.T) {
	f := &fragment.Fragment{
		SessionID: "child",
		TurnID:    "child-turn",
		Model:     "gpt-5.5",
		Prompt:    "child task",
	}
	link := &fragment.SubagentLink{
		ChildSessionID:     "child",
		ParentSessionID:    "parent",
		ParentTurnID:       "parent-turn",
		ParentGenerationID: "parent-gen",
		SpawnCallID:        "call_1",
		AgentRole:          "reviewer",
		AgentNickname:      "Dalton",
		AgentDepth:         1,
		Source:             "transcript.session_meta",
	}

	got := Map(Inputs{Fragment: f, SubagentLink: link, ParentTitle: "parent task", ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})

	if got.Generation.AgentName != SubagentAgentName || got.Start.AgentName != SubagentAgentName {
		t.Fatalf("AgentName = %q/%q, want %q", got.Start.AgentName, got.Generation.AgentName, SubagentAgentName)
	}
	if got.Generation.ConversationID != "parent" || got.Start.ConversationID != "parent" {
		t.Fatalf("ConversationID = %q/%q, want parent", got.Start.ConversationID, got.Generation.ConversationID)
	}
	if got.Generation.ConversationTitle != "parent task" || got.Start.ConversationTitle != "parent task" {
		t.Fatalf("ConversationTitle = %q/%q, want parent task", got.Start.ConversationTitle, got.Generation.ConversationTitle)
	}
	missingParentTitle := Map(Inputs{Fragment: f, SubagentLink: link, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})
	if missingParentTitle.Generation.ConversationTitle != "parent" {
		t.Fatalf("ConversationTitle = %q, want parent ID when its title is unavailable", missingParentTitle.Generation.ConversationTitle)
	}
	if len(got.Generation.ParentGenerationIDs) != 1 || got.Generation.ParentGenerationIDs[0] != "parent-gen" {
		t.Fatalf("ParentGenerationIDs = %+v, want parent-gen", got.Generation.ParentGenerationIDs)
	}
	if got.Start.ParentGenerationIDs[0] != "parent-gen" {
		t.Fatalf("Start.ParentGenerationIDs = %+v", got.Start.ParentGenerationIDs)
	}
	if got.Generation.Tags["subagent"] != "true" || got.Generation.Tags["codex.link_source"] != "transcript" || got.Generation.Tags["codex.agent_role"] != "reviewer" {
		t.Fatalf("unexpected tags: %+v", got.Generation.Tags)
	}
	if got.Generation.Metadata["codex.child_session_id"] != "child" ||
		got.Generation.Metadata["codex.parent_session_id"] != "parent" ||
		got.Generation.Metadata["codex.parent_turn_id"] != "parent-turn" ||
		got.Generation.Metadata["codex.spawn_call_id"] != "call_1" ||
		got.Generation.Metadata["codex.agent_nickname"] != "Dalton" ||
		got.Generation.Metadata["codex.agent_depth"] != 1 {
		t.Fatalf("unexpected metadata: %+v", got.Generation.Metadata)
	}
}

func TestMapPartialSubagentLink(t *testing.T) {
	f := &fragment.Fragment{
		SessionID: "child",
		TurnID:    "child-turn",
		Model:     "gpt-5.5",
		Prompt:    "child task",
	}
	link := &fragment.SubagentLink{
		ChildSessionID:  "child",
		ParentSessionID: "parent",
		AgentRole:       "default",
	}

	got := Map(Inputs{Fragment: f, SubagentLink: link, ParentTitle: "parent task", ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})

	if got.Generation.AgentName != SubagentAgentName {
		t.Fatalf("AgentName = %q, want %q", got.Generation.AgentName, SubagentAgentName)
	}
	if got.Generation.ConversationID != "child" {
		t.Fatalf("ConversationID = %q, want child for partial link", got.Generation.ConversationID)
	}
	if got.Generation.ConversationTitle != "child task" {
		t.Fatalf("ConversationTitle = %q, want child task for partial link", got.Generation.ConversationTitle)
	}
	if got.Generation.ParentGenerationIDs != nil {
		t.Fatalf("ParentGenerationIDs = %+v, want nil", got.Generation.ParentGenerationIDs)
	}
	if got.Generation.Tags["codex.link_source"] != "partial" {
		t.Fatalf("link source tag = %q, want partial", got.Generation.Tags["codex.link_source"])
	}
	if got.Generation.Metadata["codex.parent_session_id"] != "parent" {
		t.Fatalf("unexpected metadata: %+v", got.Generation.Metadata)
	}
}

func TestMapSetsUsageFromTokenSnapshot(t *testing.T) {
	f := &fragment.Fragment{
		SessionID: "sess",
		TurnID:    "turn",
		Model:     "gpt-5.5",
	}
	snapshot := &codexlog.TokenSnapshot{
		TurnID: "turn",
		TurnUsage: codexlog.TokenUsage{
			InputTokens:           160,
			CachedInputTokens:     120,
			OutputTokens:          30,
			ReasoningOutputTokens: 9,
			TotalTokens:           190,
		},
		TotalUsage: codexlog.TokenUsage{
			InputTokens:           260,
			CachedInputTokens:     140,
			OutputTokens:          40,
			ReasoningOutputTokens: 12,
			TotalTokens:           300,
		},
		ModelContextWindow: 258400,
		Source:             "turn_context_delta",
	}

	got := Map(Inputs{Fragment: f, TokenSnapshot: snapshot, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})

	if got.Generation.Usage.InputTokens != 160 ||
		got.Generation.Usage.CacheReadInputTokens != 120 ||
		got.Generation.Usage.OutputTokens != 30 ||
		got.Generation.Usage.ReasoningTokens != 9 ||
		got.Generation.Usage.TotalTokens != 190 {
		t.Fatalf("unexpected usage: %+v", got.Generation.Usage)
	}
	// input_tokens already counts the cached tokens, so the usage must say so
	// or they are priced twice.
	if got.Generation.Usage.InputSemantics != agento11y.TokenInputSemanticsInclusive {
		t.Fatalf("InputSemantics = %v, want inclusive", got.Generation.Usage.InputSemantics)
	}
	if got.Generation.Metadata["codex.token_usage.total.input_tokens"] != int64(260) ||
		got.Generation.Metadata["codex.token_usage.total.cached_input_tokens"] != int64(140) ||
		got.Generation.Metadata["codex.token_usage.total.output_tokens"] != int64(40) ||
		got.Generation.Metadata["codex.token_usage.total.reasoning_output_tokens"] != int64(12) ||
		got.Generation.Metadata["codex.token_usage.total.total_tokens"] != int64(300) ||
		got.Generation.Metadata["codex.token_usage.context_window"] != int64(258400) ||
		got.Generation.Metadata["codex.token_usage.source"] != "turn_context_delta" {
		t.Fatalf("unexpected metadata: %+v", got.Generation.Metadata)
	}
	if _, ok := got.Generation.Tags["codex.token_usage.total.total_tokens"]; ok {
		t.Fatalf("token counts should not be tags: %+v", got.Generation.Tags)
	}
}

func TestMapWithoutTokenSnapshotPreservesExistingBehavior(t *testing.T) {
	f := &fragment.Fragment{
		SessionID: "sess",
		TurnID:    "turn",
		Model:     "gpt-5.5",
	}
	got := Map(Inputs{Fragment: f, ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})

	if got.Generation.Usage != (agento11y.TokenUsage{}) {
		t.Fatalf("Usage = %+v, want zero", got.Generation.Usage)
	}
	if got.Generation.Metadata != nil {
		t.Fatalf("Metadata = %+v, want nil", got.Generation.Metadata)
	}
}

func TestMapUserID(t *testing.T) {
	f := &fragment.Fragment{SessionID: "sess", TurnID: "turn", Model: "gpt-5.5"}
	got := Map(Inputs{
		Fragment:       f,
		UserID:         "  wei@example.com  ",
		ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
		Now:            time.Unix(1, 0),
	})
	if got.Start.UserID != "wei@example.com" {
		t.Fatalf("Start.UserID = %q, want wei@example.com", got.Start.UserID)
	}
	if got.Generation.UserID != "wei@example.com" {
		t.Fatalf("Generation.UserID = %q, want wei@example.com", got.Generation.UserID)
	}

	blank := Map(Inputs{Fragment: f, UserID: "   ", ContentCapture: agento11y.ContentCaptureModeMetadataOnly, Now: time.Unix(1, 0)})
	if blank.Generation.UserID != "" {
		t.Fatalf("whitespace UserID = %q, want empty", blank.Generation.UserID)
	}
}

// TestMapAgentNameOverride pins the exported identity against Inputs.AgentName
// on both the plain and the linked-subagent path. Every case also asserts the
// entrypoint tag and the model provider, which name the product rather than the
// session and so must not move with the name.
func TestMapAgentNameOverride(t *testing.T) {
	tests := []struct {
		name         string
		agentName    string
		model        string
		link         *fragment.SubagentLink
		want         string
		wantProvider string
	}{
		{name: "blank keeps the product name", want: AgentName, wantProvider: "openai"},
		{name: "override on a plain turn", agentName: "codex-e2e", want: "codex-e2e", wantProvider: "openai"},
		{name: "override is trimmed", agentName: "  spaced  ", want: "spaced", wantProvider: "openai"},
		{
			name: "blank on a linked turn keeps the suffix",
			link: &fragment.SubagentLink{ChildSessionID: "child", ParentSessionID: "parent"},
			want: SubagentAgentName, wantProvider: "openai",
		},
		{
			name: "override on a linked turn keeps the suffix", agentName: "codex-e2e",
			link: &fragment.SubagentLink{ChildSessionID: "child", ParentSessionID: "parent"},
			want: "codex-e2e/subagent", wantProvider: "openai",
		},
		{
			// A model with no recognisable vendor falls back to the product
			// name as its provider, which the override must not replace.
			name: "override keeps the provider fallback", agentName: "codex-e2e",
			model: "some-unknown-model",
			want:  "codex-e2e", wantProvider: "codex",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := tt.model
			if model == "" {
				model = "gpt-5.5"
			}
			f := &fragment.Fragment{SessionID: "child", TurnID: "turn", Model: model}
			got := Map(Inputs{
				Fragment:       f,
				SubagentLink:   tt.link,
				AgentName:      tt.agentName,
				ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
				Now:            time.Unix(1, 0),
			})
			if got.Generation.AgentName != tt.want || got.Start.AgentName != tt.want {
				t.Fatalf("AgentName = %q/%q, want %q", got.Start.AgentName, got.Generation.AgentName, tt.want)
			}
			if got.Generation.Tags["entrypoint"] != "codex" {
				t.Fatalf("entrypoint tag = %q, want codex", got.Generation.Tags["entrypoint"])
			}
			if got.Generation.Model.Provider != tt.wantProvider {
				t.Fatalf("Model.Provider = %q, want %q", got.Generation.Model.Provider, tt.wantProvider)
			}
		})
	}
}

// TestMapBoundsToolPayloads pins the export bound on tool arguments and
// results. The SDK refuses a generation past PayloadMaxBytes, so an unbounded
// tool result would fail the turn's export and the stop hook's retry alike.
func TestMapBoundsToolPayloads(t *testing.T) {
	for _, tt := range []struct {
		name       string
		rawContent bool
	}{{"redacted", false}, {"raw content", true}} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fragment.Fragment{
				SessionID:            "sess",
				TurnID:               "turn",
				Model:                "gpt-5.5",
				Prompt:               "read the file",
				LastAssistantMessage: "done",
				Tools: []fragment.ToolRecord{{
					ToolName:     "Bash",
					ToolUseID:    "tool-1",
					ToolInput:    json.RawMessage(`"` + strings.Repeat("a", mapperutil.MaxToolInputBytes+100) + `"`),
					ToolResponse: json.RawMessage(`"` + strings.Repeat("b", mapperutil.MaxToolResultBytes+100) + `"`),
				}},
			}
			got := Map(Inputs{
				Fragment:       f,
				ContentCapture: agento11y.ContentCaptureModeFull,
				RawContent:     tt.rawContent,
				Now:            time.Unix(1, 0),
			})
			requireBounded(t, "tool input", got.Generation.Output[0].Parts[0].ToolCall.InputJSON, mapperutil.MaxToolInputBytes)
			requireBounded(t, "tool result", got.Generation.Input[1].Parts[0].ToolResult.ContentJSON, mapperutil.MaxToolResultBytes)
		})
	}
}

func TestMapConversationTitle(t *testing.T) {
	stored := Map(Inputs{
		Fragment: &fragment.Fragment{
			SessionID:         "sess",
			TurnID:            "turn",
			Model:             "gpt-5.5",
			Prompt:            "later prompt",
			ConversationTitle: "first prompt",
		},
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            time.Unix(1, 0),
	})
	if stored.Start.ConversationTitle != "first prompt" || stored.Generation.ConversationTitle != "first prompt" {
		t.Fatalf("stored title = %q / %q, want first prompt", stored.Start.ConversationTitle, stored.Generation.ConversationTitle)
	}

	derived := Map(Inputs{
		Fragment: &fragment.Fragment{
			SessionID: "sess",
			TurnID:    "turn",
			Model:     "gpt-5.5",
			Prompt:    "  list\ngo files  ",
		},
		ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
		Now:            time.Unix(1, 0),
	})
	if derived.Generation.ConversationTitle != "list go files" {
		t.Fatalf("derived title = %q, want list go files", derived.Generation.ConversationTitle)
	}

	fallback := Map(Inputs{
		Fragment:       &fragment.Fragment{SessionID: "sess", TurnID: "turn", Model: "gpt-5.5"},
		ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
		Now:            time.Unix(1, 0),
	})
	if fallback.Generation.ConversationTitle != "sess" {
		t.Fatalf("fallback title = %q, want the conversation id", fallback.Generation.ConversationTitle)
	}
}

func requireBounded(t *testing.T, what string, raw []byte, limit int) {
	t.Helper()
	if !json.Valid(raw) {
		t.Fatalf("%s is not valid JSON after bounding: %.60s", what, raw)
	}
	if !strings.Contains(string(raw), "[truncated]") {
		t.Fatalf("%s was not truncated: %d bytes", what, len(raw))
	}
	if len(raw) > limit+32 {
		t.Fatalf("%s is %d bytes after bounding, want at most %d plus the marker", what, len(raw), limit)
	}
}

// TestMapWorkingDirectoryTagFollowsCaptureMode pins that a metadata_only
// export leaves out the session's working directory, whose absolute path
// usually holds the OS account name. The branch tag still says where it ran.
func TestMapWorkingDirectoryTagFollowsCaptureMode(t *testing.T) {
	for _, tc := range []struct {
		mode agento11y.ContentCaptureMode
		want bool
	}{
		{agento11y.ContentCaptureModeFull, true},
		{agento11y.ContentCaptureModeMetadataOnly, false},
	} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			f := &fragment.Fragment{SessionID: "sess", TurnID: "turn", Model: "gpt-5.5", Cwd: "/Users/robin.example/src/nordwind"}
			got := Map(Inputs{Fragment: f, ContentCapture: tc.mode, Now: time.Unix(1, 0)})
			for name, tags := range map[string]map[string]string{"start": got.Start.Tags, "generation": got.Generation.Tags} {
				if _, present := tags["cwd"]; present != tc.want {
					t.Errorf("%s cwd tag present = %v, want %v", name, present, tc.want)
				}
			}
		})
	}
}
