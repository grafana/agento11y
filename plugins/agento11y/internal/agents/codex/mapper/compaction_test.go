package mapper

import (
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/codexlog"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/fragment"
)

const fakeSecret = "glc_abcdefghijklmnopqrstuvwxyz0123456789" // trufflehog:ignore

func compactionFixture() codexlog.Compaction {
	window := int64(2)
	return codexlog.Compaction{
		Line:           10,
		Timestamp:      "2026-11-02T09:10:00.020Z",
		ResponseID:     "resp_auto",
		TurnID:         "turn-2",
		Summary:        "Nordwind summary, token " + fakeSecret,
		WindowNumber:   &window,
		Usage:          &codexlog.TokenUsage{InputTokens: 230000, CachedInputTokens: 200000, OutputTokens: 3000, ReasoningOutputTokens: 100, TotalTokens: 233000},
		Model:          "gpt-5.5",
		TokensBefore:   230000,
		TokensAfter:    20000,
		PreviousTurnID: "turn-2",
	}
}

func compactionSession() *fragment.Fragment {
	return &fragment.Fragment{SessionID: "acme", TurnID: "turn-3", Model: "gpt-5.5-mini", ConversationTitle: "Acme rollout"}
}

func TestMapCompactionAutoFromRollout(t *testing.T) {
	m := MapCompaction(CompactionInputs{
		Session:        compactionSession(),
		Compaction:     compactionFixture(),
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            time.Unix(0, 0),
	})
	g := m.Generation
	if g.ID != CompactionID("acme", compactionFixture()) || m.Start.ID != g.ID {
		t.Fatalf("id = %q / %q", g.ID, m.Start.ID)
	}
	if g.ConversationID != "acme" || g.ConversationTitle != "Acme rollout" || g.AgentName != AgentName {
		t.Fatalf("session fields: %q %q %q", g.ConversationID, g.ConversationTitle, g.AgentName)
	}
	if g.Mode != agento11y.GenerationModeSync || g.OperationName != "generateText" || g.StopReason != "end_turn" {
		t.Fatalf("mode/op/stop = %v %q %q", g.Mode, g.OperationName, g.StopReason)
	}
	if g.Model.Name != "gpt-5.5" || g.ResponseModel != "gpt-5.5" || g.Metadata["codex.compaction.model_source"] != "turn_context" {
		t.Fatalf("model = %+v source=%v", g.Model, g.Metadata["codex.compaction.model_source"])
	}
	if g.Tags[CallKindTag] != CallKindCompaction || g.Tags["entrypoint"] != "codex" {
		t.Fatalf("tags = %+v", g.Tags)
	}
	if _, ok := g.Tags["codex.stop_hook_active"]; ok {
		t.Fatalf("compaction carries the Stop flag: %+v", g.Tags)
	}
	want := map[string]any{
		"codex.compaction.reason":        "auto",
		"codex.compaction.reason_source": "rollout",
		"codex.compaction.window_number": int64(2),
		"codex.compaction.tokens_before": int64(230000),
		"codex.compaction.tokens_after":  int64(20000),
		"codex.token_usage.source":       "token_usage_record",
	}
	for k, v := range want {
		if g.Metadata[k] != v {
			t.Fatalf("metadata[%s] = %#v, want %#v", k, g.Metadata[k], v)
		}
	}
	u := g.Usage
	if u.InputTokens != 230000 || u.CacheReadInputTokens != 200000 || u.OutputTokens != 3000 || u.ReasoningTokens != 100 || u.TotalTokens != 233000 || u.InputSemantics != agento11y.TokenInputSemanticsInclusive {
		t.Fatalf("usage = %+v", u)
	}
	if len(g.Input) != 0 || len(g.Tools) != 0 {
		t.Fatalf("input/tools = %+v %+v", g.Input, g.Tools)
	}
	if len(g.ParentGenerationIDs) != 1 || g.ParentGenerationIDs[0] != GenerationID("acme", "turn-2") {
		t.Fatalf("parents = %v", g.ParentGenerationIDs)
	}
	if !g.StartedAt.Equal(g.CompletedAt) || g.CompletedAt.Format(time.RFC3339Nano) != "2026-11-02T09:10:00.02Z" {
		t.Fatalf("times = %v %v", g.StartedAt, g.CompletedAt)
	}
	if len(g.Output) != 1 || g.Output[0].Role != agento11y.RoleAssistant || len(g.Output[0].Parts) != 1 {
		t.Fatalf("output = %+v", g.Output)
	}
	text := g.Output[0].Parts[0].Text
	if !strings.Contains(text, "Nordwind summary") || strings.Contains(text, fakeSecret) || !strings.Contains(text, "[REDACTED:") {
		t.Fatalf("summary not redacted: %q", text)
	}
}

func TestMapCompactionManualFromHook(t *testing.T) {
	c := compactionFixture()
	c.Model = ""
	m := MapCompaction(CompactionInputs{
		Session:        compactionSession(),
		Compaction:     c,
		ContentCapture: agento11y.ContentCaptureModeFull,
		Trigger:        "manual",
		HookModel:      "gpt-5.5-codex",
	})
	g := m.Generation
	if g.Metadata["codex.compaction.reason"] != "manual" || g.Metadata["codex.compaction.reason_source"] != "hook" {
		t.Fatalf("reason = %v / %v", g.Metadata["codex.compaction.reason"], g.Metadata["codex.compaction.reason_source"])
	}
	if g.Model.Name != "gpt-5.5-codex" || g.Metadata["codex.compaction.model_source"] != "hook" {
		t.Fatalf("model = %q source %v", g.Model.Name, g.Metadata["codex.compaction.model_source"])
	}
}

func TestMapCompactionStandaloneIsManualWithoutHook(t *testing.T) {
	c := compactionFixture()
	c.Standalone = true
	c.Model = ""
	g := MapCompaction(CompactionInputs{Session: compactionSession(), Compaction: c}).Generation
	if g.Metadata["codex.compaction.reason"] != "manual" || g.Metadata["codex.compaction.reason_source"] != "rollout" {
		t.Fatalf("reason = %v", g.Metadata["codex.compaction.reason"])
	}
	// Neither the hook nor the rollout named a model: the session's stands in.
	if g.Model.Name != "gpt-5.5-mini" || g.Metadata["codex.compaction.model_source"] != "session" {
		t.Fatalf("model = %q source %v", g.Model.Name, g.Metadata["codex.compaction.model_source"])
	}
}

func TestMapCompactionMetadataOnlyDropsSummary(t *testing.T) {
	for _, mode := range []agento11y.ContentCaptureMode{agento11y.ContentCaptureModeMetadataOnly, agento11y.ContentCaptureModeDefault} {
		g := MapCompaction(CompactionInputs{Session: compactionSession(), Compaction: compactionFixture(), ContentCapture: mode}).Generation
		if len(g.Output) != 0 || len(g.Input) != 0 {
			t.Fatalf("mode %v: output %+v input %+v", mode, g.Output, g.Input)
		}
		if g.Usage.TotalTokens != 233000 {
			t.Fatalf("mode %v: usage dropped: %+v", mode, g.Usage)
		}
	}
}

func TestMapCompactionWithoutUsageOrSummary(t *testing.T) {
	c := compactionFixture()
	c.Usage = nil
	c.Summary = ""
	c.TokensBefore, c.TokensAfter = 0, 0
	c.WindowNumber = nil
	g := MapCompaction(CompactionInputs{Session: compactionSession(), Compaction: c, ContentCapture: agento11y.ContentCaptureModeFull}).Generation
	if g.Usage != (agento11y.TokenUsage{}) || len(g.Output) != 0 {
		t.Fatalf("usage %+v output %+v", g.Usage, g.Output)
	}
	for _, k := range []string{"codex.token_usage.source", "codex.compaction.tokens_before", "codex.compaction.tokens_after", "codex.compaction.window_number"} {
		if _, ok := g.Metadata[k]; ok {
			t.Fatalf("metadata %s set without a value: %+v", k, g.Metadata)
		}
	}
}

func TestCompactionIDIsStable(t *testing.T) {
	a := MapCompaction(CompactionInputs{Session: compactionSession(), Compaction: compactionFixture()}).Generation.ID
	b := MapCompaction(CompactionInputs{Session: compactionSession(), Compaction: compactionFixture()}).Generation.ID
	if a != b || a == GenerationID("acme", "turn-2") || !strings.HasPrefix(a, "codex-") {
		t.Fatalf("ids %q %q", a, b)
	}
	lineKeyed := compactionFixture()
	lineKeyed.ResponseID = ""
	if CompactionID("acme", lineKeyed) == a {
		t.Fatal("line-keyed compaction shares the response-keyed id")
	}
}

// A subagent's compaction joins the parent conversation like its turns, but
// its parent edge is the turn before it, not the spawn.
func TestMapCompactionSubagentConversation(t *testing.T) {
	link := &fragment.SubagentLink{ChildSessionID: "acme", ParentSessionID: "nordwind", ParentGenerationID: "codex-parent"}
	g := MapCompaction(CompactionInputs{Session: compactionSession(), SubagentLink: link, ParentTitle: "Nordwind", Compaction: compactionFixture()}).Generation
	if g.ConversationID != "nordwind" || g.AgentName != SubagentAgentName || g.ConversationTitle != "Nordwind" {
		t.Fatalf("conversation %q agent %q title %q", g.ConversationID, g.AgentName, g.ConversationTitle)
	}
	if len(g.ParentGenerationIDs) != 1 || g.ParentGenerationIDs[0] != GenerationID("acme", "turn-2") {
		t.Fatalf("parents = %v", g.ParentGenerationIDs)
	}
}

func TestFollowingCompaction(t *testing.T) {
	manual := codexlog.Compaction{ResponseID: "resp_manual", TurnID: "turn-2", PreviousTurnID: "turn-1", NextTurnID: "turn-3"}
	inline := codexlog.Compaction{ResponseID: "resp_inline", TurnID: "turn-3", PreviousTurnID: "turn-3"}
	list := []codexlog.Compaction{manual, inline}
	if got := FollowingCompaction("acme", "turn-3", list); got != CompactionID("acme", manual) {
		t.Fatalf("turn-3 parent = %q", got)
	}
	if got := FollowingCompaction("acme", "turn-4", list); got != "" {
		t.Fatalf("turn-4 parent = %q, want none", got)
	}
}

func TestMapTurnLinksCompactionAndStartSource(t *testing.T) {
	f := &fragment.Fragment{SessionID: "acme", TurnID: "turn-3", Model: "gpt-5.5", SessionStartSource: "clear"}
	g := Map(Inputs{Fragment: f, CompactionParentID: "codex-compaction"}).Generation
	if len(g.ParentGenerationIDs) != 1 || g.ParentGenerationIDs[0] != "codex-compaction" {
		t.Fatalf("parents = %v", g.ParentGenerationIDs)
	}
	if g.Metadata[MetaSessionStartSource] != "clear" {
		t.Fatalf("metadata = %+v", g.Metadata)
	}
	// The conversation title is the turn's own, not a subagent parent's.
	if g.ConversationTitle != "acme" {
		t.Fatalf("title = %q", g.ConversationTitle)
	}
	plain := Map(Inputs{Fragment: &fragment.Fragment{SessionID: "acme", TurnID: "turn-4"}}).Generation
	if len(plain.ParentGenerationIDs) != 0 || plain.Metadata[MetaSessionStartSource] != nil {
		t.Fatalf("plain turn: parents %v metadata %+v", plain.ParentGenerationIDs, plain.Metadata)
	}
}

func TestMapCompactionFlagsAnOmittedSummary(t *testing.T) {
	c := compactionFixture()
	c.Summary = ""
	c.SummaryOmitted = "too_large"
	g := MapCompaction(CompactionInputs{Session: compactionSession(), Compaction: c, ContentCapture: agento11y.ContentCaptureModeFull}).Generation
	if g.Metadata["codex.compaction.summary_omitted"] != "too_large" || len(g.Output) != 0 {
		t.Fatalf("metadata %+v output %+v", g.Metadata, g.Output)
	}
	plain := MapCompaction(CompactionInputs{Session: compactionSession(), Compaction: compactionFixture(), ContentCapture: agento11y.ContentCaptureModeFull}).Generation
	if _, ok := plain.Metadata["codex.compaction.summary_omitted"]; ok {
		t.Fatalf("flag set on a readable summary: %+v", plain.Metadata)
	}
}
