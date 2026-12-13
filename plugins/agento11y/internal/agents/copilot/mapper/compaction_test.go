package mapper

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/transcript"
)

func autoCompaction() transcript.Compaction {
	return transcript.Compaction{
		EventID:              "ev-5",
		CompletedAt:          "2026-05-18T12:01:10Z",
		StartedAt:            "2026-05-18T12:00:10Z",
		Trigger:              "threshold",
		Success:              new(true),
		RequestID:            "cmp-req-1",
		CheckpointNumber:     new(int64(1)),
		PreCompactionTokens:  new(int64(150000)),
		PostCompactionTokens: new(int64(40000)),
		MessagesRemoved:      new(int64(90)),
		TokensRemoved:        new(int64(110000)),
		TokenLimit:           new(int64(160000)),
		// A tier 1 token and a tier 2 pair: the summary needs both tiers.
		Summary:          "Acme deploy notes " + testSecret + " and DB_PASSWORD=hunter2",
		Model:            "claude-sonnet-4.6",
		ProviderID:       "copilot",
		InputTokens:      new(int64(151000)),
		OutputTokens:     new(int64(3000)),
		CacheReadTokens:  new(int64(20000)),
		CacheWriteTokens: new(int64(500)),
		DurationMs:       new(float64(45000)),
		RequestCount:     new(int64(1)),
	}
}

func compactionFragment() *fragment.Fragment {
	return &fragment.Fragment{
		SessionID:    "sess-1",
		TurnID:       "turn-000002",
		Cwd:          "/work/nordwind",
		Surface:      "copilot-cli",
		AgentVersion: "1.0.60",
		Model:        "gpt-5.4",
		Prompt:       "turn prompt must not leak into the compaction",
		Subagents:    []fragment.SubagentRecord{{AgentName: "explore"}},
	}
}

func TestMapCompactionAutoContractFields(t *testing.T) {
	session := &fragment.Session{SessionID: "sess-1", Source: "new", Surface: "copilot-cli"}
	got := MapCompaction(CompactionInputs{
		Compaction:         autoCompaction(),
		Fragment:           compactionFragment(),
		Session:            session,
		ContentCapture:     agento11y.ContentCaptureModeFull,
		UserIDOverride:     "robin@example.com",
		ParentGenerationID: "copilot-parent",
	})
	gen := got.Generation

	assert.NoError(t, got.CallError)
	assert.Equal(t, CompactionGenerationID("sess-1", autoCompaction()), gen.ID)
	assert.Equal(t, gen.ID, got.Start.ID)
	assert.NotEqual(t, GenerationID("sess-1", "turn-000002"), gen.ID)
	assert.Equal(t, "sess-1", gen.ConversationID)
	assert.Equal(t, "copilot", gen.AgentName)
	assert.Equal(t, "1.0.60", gen.AgentVersion)
	assert.Equal(t, "robin@example.com", gen.UserID)
	assert.Equal(t, agento11y.GenerationModeSync, gen.Mode)
	assert.Equal(t, "generateText", gen.OperationName)
	assert.Equal(t, agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4.6"}, gen.Model)
	assert.Equal(t, "claude-sonnet-4.6", gen.ResponseModel)
	assert.Equal(t, "cmp-req-1", gen.ResponseID)
	assert.Equal(t, "end_turn", gen.StopReason)
	assert.Equal(t, []string{"copilot-parent"}, gen.ParentGenerationIDs)
	assert.Equal(t, []string{"copilot-parent"}, got.Start.ParentGenerationIDs)
	assert.Empty(t, gen.Input)

	completed := time.Date(2026, 5, 18, 12, 1, 10, 0, time.UTC)
	assert.True(t, gen.CompletedAt.Equal(completed))
	assert.True(t, gen.StartedAt.Equal(completed.Add(-45*time.Second)), "start is completion minus the reported duration, got %v", gen.StartedAt)
	assert.True(t, got.Start.StartedAt.Equal(gen.StartedAt))

	assert.Equal(t, agento11y.TokenUsage{
		InputTokens:           151000,
		OutputTokens:          3000,
		TotalTokens:           154000,
		CacheReadInputTokens:  20000,
		CacheWriteInputTokens: 500,
		InputSemantics:        agento11y.TokenInputSemanticsInclusive,
	}, gen.Usage)

	assert.Equal(t, "compaction", gen.Tags["copilot.call_kind"])
	assert.Equal(t, "copilot", gen.Tags["entrypoint"])
	assert.Equal(t, "copilot-cli", gen.Tags["hook.surface"])
	assert.Equal(t, "new", gen.Tags["hook.source"])
	assert.NotContains(t, gen.Tags, "copilot.subagent_activity")

	md := gen.Metadata
	assert.Equal(t, "auto", md["copilot.compaction.reason"])
	assert.Equal(t, "threshold", md["copilot.compaction.trigger"])
	assert.Equal(t, int64(150000), md["copilot.compaction.tokens_before"])
	assert.Equal(t, int64(40000), md["copilot.compaction.tokens_after"])
	assert.Equal(t, int64(90), md["copilot.compaction.messages_removed"])
	assert.Equal(t, int64(110000), md["copilot.compaction.tokens_removed"])
	assert.Equal(t, int64(160000), md["copilot.compaction.token_limit"])
	assert.Equal(t, int64(1), md["copilot.compaction.checkpoint_number"])
	assert.Equal(t, int64(1), md["copilot.compaction.request_count"])
	assert.Equal(t, "event", md["copilot.compaction.model_source"])
	assert.Equal(t, "copilot", md["copilot.compaction.provider_id"])
	assert.Equal(t, "cmp-req-1", md["copilot.request_id"])
	assert.Equal(t, "copilot-cli", md["copilot.hook_surface"])

	require.Len(t, gen.Output, 1)
	require.Len(t, gen.Output[0].Parts, 1)
	assert.Equal(t, agento11y.RoleAssistant, gen.Output[0].Role)
	text := gen.Output[0].Parts[0].Text
	assert.Contains(t, text, "Acme deploy notes")
	assert.NotContains(t, text, testSecret)
	assert.NotContains(t, text, "hunter2", "the summary goes through the full redactor")
	for _, msg := range gen.Output {
		for _, part := range msg.Parts {
			assert.NotContains(t, part.Text, "turn prompt")
		}
	}
}

func TestMapCompactionManual(t *testing.T) {
	c := transcript.Compaction{
		EventID:              "ev-8",
		CompletedAt:          "2026-05-18T12:02:30Z",
		StartedAt:            "2026-05-18T12:02:05Z",
		Trigger:              "manual",
		Success:              new(true),
		RequestID:            "cmp-req-2",
		PreCompactionTokens:  new(int64(60000)),
		PostCompactionTokens: new(int64(20000)),
		Summary:              "Second summary",
	}
	got := MapCompaction(CompactionInputs{
		Compaction:     c,
		Fragment:       compactionFragment(),
		ContentCapture: agento11y.ContentCaptureModeNoToolContent,
	})
	gen := got.Generation

	assert.Equal(t, "manual", gen.Metadata["copilot.compaction.reason"])
	// No compactionTokensUsed: no usage at all, and the session's model.
	assert.Equal(t, agento11y.TokenUsage{}, gen.Usage)
	assert.Equal(t, agento11y.ModelRef{Provider: "openai", Name: "gpt-5.4"}, gen.Model)
	assert.Equal(t, "session", gen.Metadata["copilot.compaction.model_source"])
	// No duration: the compaction_start timestamp is the start.
	assert.True(t, gen.StartedAt.Equal(time.Date(2026, 5, 18, 12, 2, 5, 0, time.UTC)))
	assert.Empty(t, gen.ParentGenerationIDs)
	require.Len(t, gen.Output, 1)
	assert.Equal(t, "Second summary", gen.Output[0].Parts[0].Text)
}

func TestMapCompactionMetadataOnlyDropsSummary(t *testing.T) {
	got := MapCompaction(CompactionInputs{
		Compaction:     autoCompaction(),
		Fragment:       compactionFragment(),
		ContentCapture: agento11y.ContentCaptureModeMetadataOnly,
	})
	assert.Empty(t, got.Generation.Output)
	assert.Empty(t, got.Generation.Input)
	assert.NotContains(t, got.Generation.Tags, "cwd")
	assert.Equal(t, int64(150000), got.Generation.Metadata["copilot.compaction.tokens_before"])
}

func TestMapCompactionIDIsStable(t *testing.T) {
	first := MapCompaction(CompactionInputs{Compaction: autoCompaction(), Fragment: compactionFragment(), Now: fixedTime})
	// A later Stop sees the same compaction from a different turn.
	laterFrag := compactionFragment()
	laterFrag.TurnID = "turn-000007"
	second := MapCompaction(CompactionInputs{Compaction: autoCompaction(), Fragment: laterFrag, Now: fixedTime.Add(time.Hour)})
	assert.Equal(t, first.Generation.ID, second.Generation.ID)
	assert.True(t, strings.HasPrefix(first.Generation.ID, "copilot-"))

	other := autoCompaction()
	other.RequestID = "cmp-req-9"
	assert.NotEqual(t, first.Generation.ID, CompactionGenerationID("sess-1", other))
	assert.NotEqual(t, first.Generation.ID, CompactionGenerationID("sess-2", autoCompaction()))
}

func TestMapCompactionFailure(t *testing.T) {
	c := autoCompaction()
	c.Success = new(false)
	c.Summary = ""
	got := MapCompaction(CompactionInputs{Compaction: c, Fragment: compactionFragment(), ContentCapture: agento11y.ContentCaptureModeFull})
	require.Error(t, got.CallError)
	assert.True(t, errors.Is(got.CallError, errCompactionFailed))
	assert.Equal(t, "error", got.Generation.StopReason)
	assert.Empty(t, got.Generation.Output)
}

func TestMapCompactionUnknownTriggerAndModel(t *testing.T) {
	frag := compactionFragment()
	frag.Model = ""
	got := MapCompaction(CompactionInputs{
		Compaction: transcript.Compaction{RequestID: "cmp-req-3", Trigger: "something_new", CompletedAt: "2026-05-18T12:00:00Z"},
		Fragment:   frag,
	})
	gen := got.Generation
	assert.Equal(t, "auto", gen.Metadata["copilot.compaction.reason"], "a trigger the user did not ask for is automatic")
	assert.Equal(t, "something_new", gen.Metadata["copilot.compaction.trigger"])
	assert.Equal(t, agento11y.ModelRef{Provider: "copilot", Name: "unknown"}, gen.Model)
	assert.Equal(t, "unavailable", gen.Metadata["copilot.compaction.model_source"])
	assert.Equal(t, true, gen.Metadata["copilot.compaction.start_time_approximate"])
	assert.True(t, gen.StartedAt.Equal(gen.CompletedAt))
	// Copilot turns carry no conversation title (TestMapDoesNotSetConversationTitle),
	// so the compaction carries none either.
	assert.Empty(t, gen.ConversationTitle)
	assert.Empty(t, got.Start.ConversationTitle)
}

func TestMapTurnParent(t *testing.T) {
	frag := basicFragment()
	got := Map(Inputs{
		Fragment:            frag,
		Session:             &fragment.Session{SessionID: "sess-1", Source: "new"},
		ParentGenerationIDs: []string{"copilot-compaction"},
		Now:                 fixedTime,
	})
	assert.Equal(t, []string{"copilot-compaction"}, got.Generation.ParentGenerationIDs)
	assert.Equal(t, []string{"copilot-compaction"}, got.Start.ParentGenerationIDs)

	plain := Map(Inputs{Fragment: basicFragment(), Now: fixedTime})
	assert.Nil(t, plain.Generation.ParentGenerationIDs)
}

// A turn without a model of its own (its assistant message was not in the
// transcript yet) still has the session's last known model, which sessionEnd
// uses too.
func TestMapCompactionFallsBackToSessionModel(t *testing.T) {
	frag := compactionFragment()
	frag.Model = ""
	got := MapCompaction(CompactionInputs{
		Compaction: transcript.Compaction{RequestID: "cmp-req-4", Trigger: "threshold", CompletedAt: "2026-05-18T12:00:00Z"},
		Fragment:   frag,
		Session:    &fragment.Session{SessionID: "sess-1", LastModel: "claude-sonnet-4.6"},
	})
	assert.Equal(t, agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4.6"}, got.Generation.Model)
	assert.Equal(t, "session", got.Generation.Metadata["copilot.compaction.model_source"])
}
