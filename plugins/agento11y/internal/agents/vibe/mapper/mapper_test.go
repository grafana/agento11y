package mapper

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/vibe/meta"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/vibe/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/vibe/transcript"
)

func TestMap_GoldenFixture(t *testing.T) {
	tp := filepath.Join("..", "testdata", "messages.jsonl")
	lines, _, err := transcript.Read(tp, 0)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	m, err := meta.Load(tp)
	if err != nil {
		t.Fatalf("load meta: %v", err)
	}

	now := time.Date(2026, 6, 18, 12, 0, 0, 0, time.UTC)
	out := Map(Inputs{
		SessionID:      "session-A",
		CWD:            "/repo/x",
		Lines:          lines,
		Meta:           m,
		PriorState:     state.Session{},
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            now,
	}, m.Stats.Steps)

	g := out.Generation

	if g.AgentName != "mistral-vibe" {
		t.Errorf("AgentName = %q, want mistral-vibe", g.AgentName)
	}
	if g.ConversationID != "session-A" {
		t.Errorf("ConversationID = %q, want session-A", g.ConversationID)
	}
	if g.Model.Provider != "mistral" {
		t.Errorf("Provider = %q, want mistral", g.Model.Provider)
	}
	if g.Model.Name != "mistral-medium-3.5" {
		t.Errorf("Model.Name = %q (display alias), want mistral-medium-3.5", g.Model.Name)
	}
	if g.ResponseModel != "mistral-vibe-cli-latest" {
		t.Errorf("ResponseModel = %q, want API id mistral-vibe-cli-latest", g.ResponseModel)
	}
	if g.StopReason != "completed" {
		t.Errorf("StopReason = %q, want completed", g.StopReason)
	}
	if !strings.HasPrefix(g.ID, "vibe-") {
		t.Errorf("ID = %q, want vibe- prefix", g.ID)
	}
	if g.SystemPrompt == "" {
		t.Errorf("SystemPrompt is empty in Full mode")
	}

	// The fixture is a mid-session capture (steps=7) exported with no prior
	// state, which means state was lost (or this is the first export after
	// install). Billing the full cumulative session to one turn would
	// over-count, so usage falls back to the last-turn figures.
	if g.Usage.InputTokens != m.Stats.LastTurnPromptTokens {
		t.Errorf("Usage.InputTokens = %d, want last-turn %d", g.Usage.InputTokens, m.Stats.LastTurnPromptTokens)
	}
	if g.Usage.OutputTokens != m.Stats.LastTurnCompletionTokens {
		t.Errorf("Usage.OutputTokens = %d, want last-turn %d", g.Usage.OutputTokens, m.Stats.LastTurnCompletionTokens)
	}

	// Tools come from meta.json's tools_available; verify the first tool
	// flows through with a usable input_schema.
	if len(g.Tools) == 0 {
		t.Fatalf("Tools is empty")
	}
	if g.Tools[0].Type != "function" {
		t.Errorf("Tools[0].Type = %q, want function", g.Tools[0].Type)
	}

	// Messages: the fixture contains user prompts, assistant tool calls,
	// tool results, and assistant text. Check that all three Input
	// classes and at least one assistant tool-call landed.
	var sawUserText, sawToolResult bool
	for _, msg := range g.Input {
		for _, part := range msg.Parts {
			if part.Text != "" && msg.Role == agento11y.RoleUser {
				sawUserText = true
			}
			if part.ToolResult != nil {
				sawToolResult = true
			}
		}
	}
	if !sawUserText {
		t.Error("Input missing user text")
	}
	if !sawToolResult {
		t.Error("Input missing tool result")
	}

	var sawToolCall, sawAssistantText bool
	var firstCallArgs string
	for _, msg := range g.Output {
		for _, part := range msg.Parts {
			if part.ToolCall != nil {
				sawToolCall = true
				if firstCallArgs == "" {
					firstCallArgs = string(part.ToolCall.InputJSON)
				}
			}
			if part.Text != "" {
				sawAssistantText = true
			}
		}
	}
	if !sawToolCall {
		t.Error("Output missing assistant tool_call")
	}
	if !sawAssistantText {
		t.Error("Output missing assistant text")
	}
	// vibe encodes arguments as a JSON-encoded string. The mapper must
	// pass those bytes through verbatim so the result parses as JSON.
	if firstCallArgs != "" {
		var v any
		if err := json.Unmarshal([]byte(firstCallArgs), &v); err != nil {
			t.Errorf("InputJSON is not valid JSON: %v (got %q)", err, firstCallArgs)
		}
	}
}

func TestMap_TurnUsage(t *testing.T) {
	tests := []struct {
		name            string
		stats           meta.Stats
		prior           state.Session
		priorFound      bool
		turnSeq         int
		wantIn, wantOut int64
	}{
		{
			name:    "first turn no prior uses full session totals",
			stats:   meta.Stats{Steps: 1, SessionPromptTokens: 200, SessionCompletionTokens: 50},
			turnSeq: 1,
			wantIn:  200, wantOut: 50,
		},
		{
			name:    "state lost mid-session falls back to last-turn",
			stats:   meta.Stats{Steps: 7, SessionPromptTokens: 104734, SessionCompletionTokens: 1023, LastTurnPromptTokens: 22918, LastTurnCompletionTokens: 21},
			turnSeq: 7,
			wantIn:  22918, wantOut: 21,
		},
		{
			name:       "normal delta against prior snapshot",
			stats:      meta.Stats{SessionPromptTokens: 1000, SessionCompletionTokens: 250},
			prior:      state.Session{SessionPromptTokens: 800, SessionCompletionTokens: 200},
			priorFound: true,
			turnSeq:    3,
			wantIn:     200, wantOut: 50,
		},
		{
			name:       "regressed totals fall back to last-turn",
			stats:      meta.Stats{SessionPromptTokens: 10, SessionCompletionTokens: 5, LastTurnPromptTokens: 4, LastTurnCompletionTokens: 2},
			prior:      state.Session{SessionPromptTokens: 999, SessionCompletionTokens: 999},
			priorFound: true,
			turnSeq:    4,
			wantIn:     4, wantOut: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Map(Inputs{
				SessionID:       "s",
				Meta:            meta.Meta{Stats: tt.stats},
				PriorState:      tt.prior,
				PriorStateFound: tt.priorFound,
				ContentCapture:  agento11y.ContentCaptureModeFull,
			}, tt.turnSeq).Generation.Usage
			if got.InputTokens != tt.wantIn || got.OutputTokens != tt.wantOut {
				t.Errorf("usage = %d/%d, want %d/%d", got.InputTokens, got.OutputTokens, tt.wantIn, tt.wantOut)
			}
			if got.TotalTokens != tt.wantIn+tt.wantOut {
				t.Errorf("TotalTokens = %d, want %d", got.TotalTokens, tt.wantIn+tt.wantOut)
			}
		})
	}
}

func TestMap_TurnCost(t *testing.T) {
	tests := []struct {
		name       string
		stats      meta.Stats
		prior      state.Session
		priorFound bool
		turnSeq    int
		want       float64
		wantAbsent bool
	}{
		{
			name:    "first turn no prior uses full session cost",
			stats:   meta.Stats{Steps: 1, SessionCost: new(0.5)},
			turnSeq: 1,
			want:    0.5,
		},
		{
			name:    "free first turn reports zero",
			stats:   meta.Stats{Steps: 1, SessionCost: new(0.0)},
			turnSeq: 1,
			want:    0,
		},
		{
			name:       "no session cost reported omits the key",
			stats:      meta.Stats{Steps: 1},
			turnSeq:    1,
			wantAbsent: true,
		},
		{
			name:       "negative session cost omits the key",
			stats:      meta.Stats{Steps: 1, SessionCost: new(-0.5)},
			turnSeq:    1,
			wantAbsent: true,
		},
		{
			name:       "state lost mid-session omits the key",
			stats:      meta.Stats{Steps: 7, SessionCost: new(4.2)},
			turnSeq:    7,
			wantAbsent: true,
		},
		{
			name:       "normal delta against prior snapshot",
			stats:      meta.Stats{SessionCost: new(0.5)},
			prior:      state.Session{SessionCost: 0.3},
			priorFound: true,
			turnSeq:    3,
			want:       0.2,
		},
		{
			name:       "zero delta reports zero",
			stats:      meta.Stats{SessionCost: new(0.3)},
			prior:      state.Session{SessionCost: 0.3},
			priorFound: true,
			turnSeq:    3,
			want:       0,
		},
		{
			name:       "regressed totals omit the key",
			stats:      meta.Stats{SessionCost: new(0.1)},
			prior:      state.Session{SessionCost: 9.9},
			priorFound: true,
			turnSeq:    4,
			wantAbsent: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			md := Map(Inputs{
				SessionID:       "s",
				Meta:            meta.Meta{Stats: tt.stats},
				PriorState:      tt.prior,
				PriorStateFound: tt.priorFound,
				ContentCapture:  agento11y.ContentCaptureModeFull,
			}, tt.turnSeq).Generation.Metadata
			got, ok := md["cost_usd"]
			if tt.wantAbsent {
				if ok {
					t.Errorf("cost_usd = %v, want absent", got)
				}
				return
			}
			if !ok {
				t.Fatalf("cost_usd absent, want %v", tt.want)
			}
			if f, isFloat := got.(float64); !isFloat || math.Abs(f-tt.want) > 1e-9 {
				t.Errorf("cost_usd = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMap_ContentCaptureModes(t *testing.T) {
	tp := filepath.Join("..", "testdata", "messages.jsonl")
	lines, _, err := transcript.Read(tp, 0)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	m, err := meta.Load(tp)
	if err != nil {
		t.Fatalf("load meta: %v", err)
	}

	tests := []struct {
		name string
		mode agento11y.ContentCaptureMode
		// In MetadataOnly we still expect the structural assistant
		// tool-call message (Agent Observability needs the call sequence to render
		// the conversation), but no text content.
		skipPromptRedaction bool
		wantUserText        bool
		wantAssistantText   bool
		wantToolArgs        bool
		wantSystemPrompt    bool
	}{
		{name: "full", mode: agento11y.ContentCaptureModeFull, wantUserText: true, wantAssistantText: true, wantToolArgs: true, wantSystemPrompt: true},
		{name: "no_tool_content", mode: agento11y.ContentCaptureModeNoToolContent, wantUserText: true, wantAssistantText: true, wantToolArgs: false, wantSystemPrompt: true},
		{name: "metadata_only", mode: agento11y.ContentCaptureModeMetadataOnly, wantUserText: false, wantAssistantText: false, wantToolArgs: false, wantSystemPrompt: false},
		// The redaction opt-out does not export a prompt the capture mode drops.
		{name: "metadata_only with the redaction opt-out", mode: agento11y.ContentCaptureModeMetadataOnly, skipPromptRedaction: true, wantUserText: false, wantAssistantText: false, wantToolArgs: false, wantSystemPrompt: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := Map(Inputs{
				SessionID:           "s",
				Lines:               lines,
				Meta:                m,
				ContentCapture:      tt.mode,
				SkipPromptRedaction: tt.skipPromptRedaction,
			}, m.Stats.Steps).Generation

			var hasUserText, hasAssistantText, hasToolArgs bool
			for _, msg := range g.Input {
				for _, p := range msg.Parts {
					if msg.Role == agento11y.RoleUser && p.Text != "" {
						hasUserText = true
					}
				}
			}
			for _, msg := range g.Output {
				for _, p := range msg.Parts {
					if p.Text != "" {
						hasAssistantText = true
					}
					if p.ToolCall != nil && len(p.ToolCall.InputJSON) > 0 {
						hasToolArgs = true
					}
				}
			}
			hasSystemPrompt := g.SystemPrompt != ""

			if hasUserText != tt.wantUserText {
				t.Errorf("user text: got %v want %v", hasUserText, tt.wantUserText)
			}
			if hasAssistantText != tt.wantAssistantText {
				t.Errorf("assistant text: got %v want %v", hasAssistantText, tt.wantAssistantText)
			}
			if hasToolArgs != tt.wantToolArgs {
				t.Errorf("tool args: got %v want %v", hasToolArgs, tt.wantToolArgs)
			}
			if hasSystemPrompt != tt.wantSystemPrompt {
				t.Errorf("system prompt: got %v want %v", hasSystemPrompt, tt.wantSystemPrompt)
			}
		})
	}
}

func TestMap_UserPromptRedaction(t *testing.T) {
	const secret = "glc_abcdefghijklmnopqrstuvwxyz"

	tests := []struct {
		name                string
		skipPromptRedaction bool
		wantPrompt          string
	}{
		{name: "redacts the prompt by default", wantPrompt: "my token is [REDACTED:grafana-cloud-token]"},
		{name: "opt-out exports the prompt unredacted", skipPromptRedaction: true, wantPrompt: "my token is " + secret},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := []transcript.Line{
				{Role: "user", Content: "my token is " + secret},
				{Role: "assistant", Content: "assistant saw " + secret, MessageID: "m1"},
			}

			g := Map(Inputs{
				SessionID:           "s",
				Lines:               lines,
				ContentCapture:      agento11y.ContentCaptureModeFull,
				SkipPromptRedaction: tt.skipPromptRedaction,
			}, 1).Generation

			if len(g.Input) == 0 || len(g.Input[0].Parts) == 0 {
				t.Fatalf("expected a user message: %+v", g.Input)
			}
			if got := g.Input[0].Parts[0].Text; got != tt.wantPrompt {
				t.Errorf("prompt = %q, want %q", got, tt.wantPrompt)
			}

			// The opt-out covers the prompt only: assistant text stays redacted.
			if len(g.Output) == 0 || len(g.Output[0].Parts) == 0 {
				t.Fatalf("expected an assistant message: %+v", g.Output)
			}
			if got := g.Output[0].Parts[0].Text; got != "assistant saw [REDACTED:grafana-cloud-token]" {
				t.Errorf("assistant text = %q, want it redacted", got)
			}
		})
	}
}

// TestMap_RedactsEveryContentField walks the fields a generation carries and
// pins the tier each one gets. The title, the system prompt and the tool-call
// arguments used to ship unredacted.
func TestMap_RedactsEveryContentField(t *testing.T) {
	const token = "glc_abcdefghijklmnopqrstuvwxyz"

	in := Inputs{
		SessionID: "s",
		Meta: meta.Meta{
			Title:        "rotate " + token,
			SystemPrompt: meta.SystemPrompt{Content: "you are a bot. DB_PASSWORD=hunter2"},
		},
		Lines: []transcript.Line{
			{Role: "user", Content: "deploy with PASSWORD=hunter2"},
			{
				Role:             "assistant",
				ReasoningContent: "the user set PASSWORD=hunter2 and " + token,
				MessageID:        "m1",
			},
			{
				Role:      "assistant",
				MessageID: "m2",
				ToolCalls: []transcript.ToolCall{toolCall("c1", "bash", `{"cmd":"deploy","password":"hunter2"}`)},
			},
			{Role: "tool", ToolCallID: "c1", Name: "bash", Content: "wrote PASSWORD=hunter2"},
			{Role: "assistant", Content: "done, PASSWORD=hunter2 is set, " + token, MessageID: "m3"},
		},
		ContentCapture: agento11y.ContentCaptureModeFull,
	}

	mapped := Map(in, 1)
	g := mapped.Generation

	// Prose keeps tier 1 only, so the env-style pair survives in the title,
	// the reasoning and the assistant text. Everything else takes tier 2 too.
	const wantTitle = "rotate [REDACTED:grafana-cloud-token]"
	if g.ConversationTitle != wantTitle {
		t.Errorf("title = %q, want %q", g.ConversationTitle, wantTitle)
	}
	if mapped.Start.ConversationTitle != wantTitle {
		t.Errorf("start title = %q, want %q", mapped.Start.ConversationTitle, wantTitle)
	}
	if want := "you are a bot. DB_PASSWORD=[REDACTED:env-secret-value]"; g.SystemPrompt != want {
		t.Errorf("system prompt = %q, want %q", g.SystemPrompt, want)
	}

	prompt := firstPart(t, g.Input, agento11y.RoleUser, agento11y.PartKindText).Text
	if want := "deploy with PASSWORD=[REDACTED:env-secret-value]"; prompt != want {
		t.Errorf("prompt = %q, want %q", prompt, want)
	}

	thinking := firstPart(t, g.Output, agento11y.RoleAssistant, agento11y.PartKindThinking).Thinking
	if want := "the user set PASSWORD=hunter2 and [REDACTED:grafana-cloud-token]"; thinking != want {
		t.Errorf("thinking = %q, want %q", thinking, want)
	}

	text := firstPart(t, g.Output, agento11y.RoleAssistant, agento11y.PartKindText).Text
	if want := "done, PASSWORD=hunter2 is set, [REDACTED:grafana-cloud-token]"; text != want {
		t.Errorf("assistant text = %q, want %q", text, want)
	}

	args := string(firstPart(t, g.Output, agento11y.RoleAssistant, agento11y.PartKindToolCall).ToolCall.InputJSON)
	if want := `{"cmd":"deploy","password":"[REDACTED:json-secret-field]"}`; args != want {
		t.Errorf("tool args = %s, want %s", args, want)
	}

	result := firstPart(t, g.Input, agento11y.RoleTool, agento11y.PartKindToolResult).ToolResult.Content
	if want := "wrote PASSWORD=[REDACTED:env-secret-value]"; result != want {
		t.Errorf("tool result = %q, want %q", result, want)
	}
}

func toolCall(id, name, args string) transcript.ToolCall {
	var tc transcript.ToolCall
	tc.ID = id
	tc.Function.Name = name
	tc.Function.Arguments = args
	return tc
}

// firstPart returns the first part of the given kind on a message with the
// given role, failing the test when there is none.
func firstPart(t *testing.T, msgs []agento11y.Message, role agento11y.Role, kind agento11y.PartKind) agento11y.Part {
	t.Helper()
	for _, msg := range msgs {
		if msg.Role != role {
			continue
		}
		for _, p := range msg.Parts {
			if p.Kind == kind {
				return p
			}
		}
	}
	t.Fatalf("no %s part on a %s message: %+v", kind, role, msgs)
	return agento11y.Part{}
}

func TestGenerationID_Deterministic(t *testing.T) {
	a := GenerationID("sess", 3)
	b := GenerationID("sess", 3)
	if a != b {
		t.Errorf("not deterministic: %q vs %q", a, b)
	}
	if !strings.HasPrefix(a, "vibe-") {
		t.Errorf("missing prefix: %q", a)
	}
	if GenerationID("sess", 3) == GenerationID("sess", 4) {
		t.Error("turn seq did not influence ID")
	}
}

func TestMap_Reasoning(t *testing.T) {
	tp := filepath.Join("..", "testdata", "messages.jsonl")
	lines, _, err := transcript.Read(tp, 0)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	m, err := meta.Load(tp)
	if err != nil {
		t.Fatalf("load meta: %v", err)
	}

	full := Map(Inputs{SessionID: "s", Lines: lines, Meta: m, ContentCapture: agento11y.ContentCaptureModeFull}, 1).Generation
	if full.ThinkingEnabled == nil || !*full.ThinkingEnabled {
		t.Fatal("ThinkingEnabled not set in Full mode despite reasoning_content in the fixture")
	}
	sawThinking := false
	for _, msg := range full.Output {
		for _, p := range msg.Parts {
			if p.Kind == agento11y.PartKindThinking && strings.TrimSpace(p.Thinking) != "" {
				sawThinking = true
			}
		}
	}
	if !sawThinking {
		t.Error("Full output missing a thinking part")
	}

	// metadata_only keeps the thinking_enabled signal but drops the text.
	metaOnly := Map(Inputs{SessionID: "s", Lines: lines, Meta: m, ContentCapture: agento11y.ContentCaptureModeMetadataOnly}, 1).Generation
	if metaOnly.ThinkingEnabled == nil || !*metaOnly.ThinkingEnabled {
		t.Error("ThinkingEnabled not set in metadata_only mode")
	}
	for _, msg := range metaOnly.Output {
		for _, p := range msg.Parts {
			if p.Kind == agento11y.PartKindThinking {
				t.Error("metadata_only must not emit thinking text")
			}
		}
	}
}

func TestMap_ToolFailureMetadata(t *testing.T) {
	in := Inputs{
		SessionID: "s",
		Meta: meta.Meta{Stats: meta.Stats{
			SessionPromptTokens: 100, SessionCompletionTokens: 10,
			ToolCallsFailed:   2,
			ToolCallsRejected: 1,
		}},
		PriorState: state.Session{
			SessionPromptTokens: 80, SessionCompletionTokens: 5,
			ToolCallsFailed: 1,
		},
		PriorStateFound: true,
		ContentCapture:  agento11y.ContentCaptureModeFull,
	}
	md := Map(in, 2).Generation.Metadata
	if md["vibe.tool_calls_failed"] != int64(1) {
		t.Errorf("vibe.tool_calls_failed = %v, want 1 (2-1)", md["vibe.tool_calls_failed"])
	}
	if md["vibe.tool_calls_rejected"] != int64(1) {
		t.Errorf("vibe.tool_calls_rejected = %v, want 1 (1-0)", md["vibe.tool_calls_rejected"])
	}
	if _, ok := md["vibe.tool_calls_hook_denied"]; ok {
		t.Error("vibe.tool_calls_hook_denied set despite zero delta")
	}
}

func TestMap_ParentLinkage(t *testing.T) {
	resolved := Map(Inputs{
		SessionID:          "child",
		ParentSessionID:    "parent",
		ParentGenerationID: "vibe-parentgen",
		Meta:               meta.Meta{Stats: meta.Stats{Steps: 1}},
		ContentCapture:     agento11y.ContentCaptureModeFull,
	}, 1).Generation
	if resolved.ConversationID != "parent" {
		t.Errorf("ConversationID = %q, want parent (reparented onto the parent session)", resolved.ConversationID)
	}
	if len(resolved.ParentGenerationIDs) != 1 || resolved.ParentGenerationIDs[0] != "vibe-parentgen" {
		t.Errorf("ParentGenerationIDs = %v, want [vibe-parentgen]", resolved.ParentGenerationIDs)
	}
	if resolved.Tags["vibe.parent_session_id"] != "parent" {
		t.Error("parent session hint tag missing")
	}
	// The child's own session id must survive reparenting so the subagent
	// turn can be tied back to it.
	if resolved.Tags["vibe.child_session_id"] != "child" {
		t.Errorf("child session id tag = %q, want child", resolved.Tags["vibe.child_session_id"])
	}
	if resolved.Metadata["vibe.child_session_id"] != "child" {
		t.Errorf("child session id metadata = %v, want child", resolved.Metadata["vibe.child_session_id"])
	}

	// Without a resolved parent generation, the conversation stays on the
	// child session and only the hint tag/metadata is recorded.
	hintOnly := Map(Inputs{
		SessionID:       "child",
		ParentSessionID: "parent",
		Meta:            meta.Meta{Stats: meta.Stats{Steps: 1}},
		ContentCapture:  agento11y.ContentCaptureModeFull,
	}, 1).Generation
	if hintOnly.ConversationID != "child" {
		t.Errorf("ConversationID = %q, want child when no parent gen resolved", hintOnly.ConversationID)
	}
	if len(hintOnly.ParentGenerationIDs) != 0 {
		t.Errorf("ParentGenerationIDs = %v, want empty without a resolved parent gen", hintOnly.ParentGenerationIDs)
	}
	// Not reparented: conversation_id is already the child, so there is no
	// separate child-session tag.
	if _, ok := hintOnly.Tags["vibe.child_session_id"]; ok {
		t.Error("child session id tag set without reparenting")
	}
}

func TestMap_StateLossMidSessionUsesLatestTurnMessages(t *testing.T) {
	// No prior state (priorFound=false) at steps>1 means the handler read
	// the whole transcript from offset 0. The export must carry only the
	// latest turn's messages, matching the last-turn usage fallback, not the
	// full history.
	lines := []transcript.Line{
		{Role: "user", Content: "first prompt"},
		{Role: "assistant", Content: "first answer"},
		{Role: "user", Content: "second prompt"},
		{Role: "assistant", Content: "second answer"},
	}
	g := Map(Inputs{
		SessionID:      "s",
		Lines:          lines,
		Meta:           meta.Meta{Stats: meta.Stats{Steps: 2}},
		ContentCapture: agento11y.ContentCaptureModeFull,
	}, 2).Generation

	if got := messageText(g.Input); strings.Contains(got, "first prompt") || !strings.Contains(got, "second prompt") {
		t.Errorf("input text = %q, want only the latest-turn prompt", got)
	}
	if got := messageText(g.Output); strings.Contains(got, "first answer") || !strings.Contains(got, "second answer") {
		t.Errorf("output text = %q, want only the latest-turn response", got)
	}
}

func TestMap_GitBranchTag(t *testing.T) {
	// CWD points at a temp dir; when it holds a `.git/HEAD` the gitbranch
	// resolver finds the branch without shelling out, otherwise the tag is
	// omitted. Mirrors the codex and copilot mapper fixtures.
	tests := []struct {
		name string
		head string // .git/HEAD contents; empty means no checkout
		want string // expected git.branch tag; empty means absent
	}{
		{name: "regular branch", head: "ref: refs/heads/feature/vibe\n", want: "feature/vibe"},
		{name: "detached HEAD", head: "abcdef0123456789abcdef0123456789abcdef01\n", want: "abcdef012345"},
		{name: "no checkout", head: "", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.head != "" {
				gitHead := filepath.Join(root, ".git", "HEAD")
				if err := os.MkdirAll(filepath.Dir(gitHead), 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(gitHead, []byte(tc.head), 0o644); err != nil {
					t.Fatalf("write head: %v", err)
				}
			}
			g := Map(Inputs{
				SessionID:      "s",
				CWD:            root,
				ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
				Now:            time.Unix(1, 0),
			}, 1).Generation
			if got := g.Tags["git.branch"]; got != tc.want {
				t.Fatalf("git.branch = %q, want %q", got, tc.want)
			}
			// The branch still resolves from the working directory, but
			// metadata_only keeps the path itself on the machine.
			if _, ok := g.Tags["cwd"]; ok {
				t.Fatalf("cwd exported under metadata_only: %+v", g.Tags)
			}
		})
	}
}

func messageText(messages []agento11y.Message) string {
	var b strings.Builder
	for _, msg := range messages {
		for _, part := range msg.Parts {
			b.WriteString(part.Text)
		}
	}
	return b.String()
}

// TestMap_AgentNameOverride pins the exported identity against Inputs.AgentName
// on both the start and the generation.
func TestMap_AgentNameOverride(t *testing.T) {
	tests := []struct {
		name      string
		agentName string
		want      string
	}{
		{name: "blank keeps the product name", want: AgentName},
		{name: "override", agentName: "vibe-e2e", want: "vibe-e2e"},
		{name: "override is trimmed", agentName: "  spaced  ", want: "spaced"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Map(Inputs{
				SessionID:      "s",
				Meta:           meta.Meta{},
				PriorState:     state.Session{},
				AgentName:      tt.agentName,
				ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
			}, 1)
			if got.Generation.AgentName != tt.want || got.Start.AgentName != tt.want {
				t.Fatalf("AgentName = %q/%q, want %q", got.Start.AgentName, got.Generation.AgentName, tt.want)
			}
		})
	}
}

// TestMap_WorkingDirectoryTagFollowsCaptureMode pins that a metadata_only
// export leaves out the session's working directory, whose absolute path
// usually holds the OS account name.
func TestMap_WorkingDirectoryTagFollowsCaptureMode(t *testing.T) {
	tp := filepath.Join("..", "testdata", "messages.jsonl")
	lines, _, err := transcript.Read(tp, 0)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	m, err := meta.Load(tp)
	if err != nil {
		t.Fatalf("load meta: %v", err)
	}
	for _, tc := range []struct {
		mode agento11y.ContentCaptureMode
		want bool
	}{
		{agento11y.ContentCaptureModeFull, true},
		{agento11y.ContentCaptureModeMetadataOnly, false},
	} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			got := Map(Inputs{SessionID: "s", Lines: lines, Meta: m, ContentCapture: tc.mode, CWD: "/Users/robin.example/src/nordwind"}, m.Stats.Steps)
			for name, tags := range map[string]map[string]string{"start": got.Start.Tags, "generation": got.Generation.Tags} {
				if _, present := tags["cwd"]; present != tc.want {
					t.Errorf("%s cwd tag present = %v, want %v", name, present, tc.want)
				}
			}
		})
	}
}
