package mapper

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/timeutil"
)

// errCompactionFailed is the call error of a compaction the CLI reported as
// unsuccessful. The CLI's own error text is never copied: it can quote the
// conversation.
var errCompactionFailed = errors.New("compaction_failed")

// CompactionInputs maps one Copilot compaction. Fragment is the turn whose
// Stop found the compaction; it supplies the session-level fields (cwd, surface,
// agent version, the fallback model), never content.
type CompactionInputs struct {
	Compaction     transcript.Compaction
	Fragment       *fragment.Fragment
	Session        *fragment.Session
	ContentCapture agento11y.ContentCaptureMode
	UserIDOverride string
	AgentName      string
	// ParentGenerationID is the turn that was running when the compaction
	// started. Blank when that turn is not known.
	ParentGenerationID string
	Now                time.Time
}

// CompactionGenerationID is the generation id of a compaction. It hashes the
// session id with the compaction's stable key, so reading the same transcript
// again yields the same id and the server keeps one copy.
func CompactionGenerationID(sessionID string, c transcript.Compaction) string {
	return mapperutil.DeterministicID("copilot", sessionID, c.Key())
}

// MapCompaction exports a compaction as its own generation, the way the
// OpenCode and Pi plugins do: tagged copilot.call_kind=compaction, the summary
// as its output, and the turn it interrupted as its parent. Copilot reports
// the compaction call's usage only in compactionTokensUsed, so that is the only
// usage used; nothing is estimated from context sizes.
func MapCompaction(in CompactionInputs) Mapped {
	c := in.Compaction
	frag := in.Fragment
	if frag == nil {
		frag = &fragment.Fragment{}
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	sessionID := frag.SessionID
	if sessionID == "" && in.Session != nil {
		sessionID = in.Session.SessionID
	}

	completedAt := timeutil.ParseTimestamp(c.CompletedAt, now)
	startedAt := CompactionStartedAt(c, completedAt)

	metadata := map[string]any{
		"copilot.compaction.model_source": "event",
	}
	modelName := c.Model
	if modelName == "" {
		// The SDK rejects an empty model name. The session's model is the best
		// guess for which model summarized, and the metadata says so: the
		// turn's model, else the last one the session saw, as at sessionEnd.
		modelName = strings.TrimSpace(frag.Model)
		if modelName == "" && in.Session != nil {
			modelName = strings.TrimSpace(in.Session.LastModel)
		}
		metadata["copilot.compaction.model_source"] = "session"
	}
	if modelName == "" {
		modelName = "unknown"
		metadata["copilot.compaction.model_source"] = "unavailable"
	}
	// Turns get their provider from the model name, because Copilot reports
	// none for them. compactionTokensUsed names the Copilot API ("copilot")
	// instead, so the same inference runs first and the same model groups
	// under one provider on both kinds of generation.
	provider := inferProvider(modelName)
	if provider == "" {
		provider = c.ProviderID
	}
	if provider == "" {
		provider = AgentName
	}
	if c.ProviderID != "" {
		metadata["copilot.compaction.provider_id"] = c.ProviderID
	}

	metadata["copilot.compaction.reason"] = compactionReason(c.Trigger)
	if c.Trigger != "" {
		metadata["copilot.compaction.trigger"] = c.Trigger
	}
	setInt := func(key string, v *int64) {
		if v != nil {
			metadata[key] = *v
		}
	}
	setInt("copilot.compaction.tokens_before", c.PreCompactionTokens)
	setInt("copilot.compaction.tokens_after", c.PostCompactionTokens)
	setInt("copilot.compaction.messages_removed", c.MessagesRemoved)
	setInt("copilot.compaction.tokens_removed", c.TokensRemoved)
	setInt("copilot.compaction.token_limit", c.TokenLimit)
	setInt("copilot.compaction.checkpoint_number", c.CheckpointNumber)
	setInt("copilot.compaction.request_count", c.RequestCount)
	if c.RequestID != "" {
		metadata["copilot.request_id"] = c.RequestID
	}
	if startedAt.Equal(completedAt) && !timeutil.ParseTimestamp(c.StartedAt, time.Time{}).Equal(completedAt) {
		metadata["copilot.compaction.start_time_approximate"] = true
	}
	if frag.AgentVersion != "" {
		metadata["copilot.agent_version"] = frag.AgentVersion
	}
	surface := frag.Surface
	if surface == "" && in.Session != nil {
		surface = in.Session.Surface
	}
	if surface != "" {
		metadata["copilot.hook_surface"] = surface
	}
	if in.Session != nil && in.Session.Source != "" {
		metadata["copilot.session_source"] = in.Session.Source
	}

	var callErr error
	stopReason := "end_turn"
	if c.Success != nil && !*c.Success {
		callErr = errCompactionFailed
		stopReason = "error"
		metadata["error.type"] = errCompactionFailed.Error()
	}

	// Only the session-level fields feed the tags; a turn's subagent activity
	// says nothing about the compaction.
	tagFrag := *frag
	tagFrag.Subagents = nil
	tags := buildTags(&tagFrag, in.Session, in.ContentCapture)
	tags["copilot.call_kind"] = "compaction"

	var output []agento11y.Message
	if mapperutil.NormalizePayloadContentMode(in.ContentCapture) != agento11y.ContentCaptureModeMetadataOnly {
		// The summary restates the conversation, tool output and config
		// included, so it gets the full redactor, not the lighter prose pass
		// assistant text gets.
		if summary := strings.TrimSpace(c.Summary); summary != "" {
			output = []agento11y.Message{agento11y.AssistantTextMessage(redact.New().Redact(summary))}
		}
	}

	usage := agento11y.TokenUsage{}
	if c.InputTokens != nil || c.OutputTokens != nil || c.CacheReadTokens != nil || c.CacheWriteTokens != nil {
		// Copilot's inputTokens already include the cached tokens (it exceeds
		// preCompactionTokens while cacheReadTokens is a part of it), so the
		// usage is marked inclusive to keep cache reads from being priced
		// twice.
		usage = agento11y.TokenUsage{
			InputTokens:           derefInt64(c.InputTokens),
			OutputTokens:          derefInt64(c.OutputTokens),
			CacheReadInputTokens:  derefInt64(c.CacheReadTokens),
			CacheWriteInputTokens: derefInt64(c.CacheWriteTokens),
			TotalTokens:           derefInt64(c.InputTokens) + derefInt64(c.OutputTokens),
			InputSemantics:        agento11y.TokenInputSemanticsInclusive,
		}
	}

	var parents []string
	if in.ParentGenerationID != "" {
		parents = []string{in.ParentGenerationID}
	}
	model := agento11y.ModelRef{Provider: provider, Name: modelName}
	id := CompactionGenerationID(sessionID, c)
	start := agento11y.GenerationStart{
		ID:                  id,
		ConversationID:      sessionID,
		UserID:              strings.TrimSpace(in.UserIDOverride),
		AgentName:           Inputs{AgentName: in.AgentName}.agent(),
		AgentVersion:        strings.TrimSpace(frag.AgentVersion),
		Mode:                agento11y.GenerationModeSync,
		OperationName:       "generateText",
		Model:               model,
		ParentGenerationIDs: slices.Clone(parents),
		Tags:                mapperutil.Clone(tags),
		Metadata:            mapperutil.Clone(metadata),
		StartedAt:           startedAt,
		ContentCapture:      mapperutil.NormalizeStartContentMode(in.ContentCapture),
	}
	gen := agento11y.Generation{
		ID:                  id,
		ConversationID:      sessionID,
		UserID:              strings.TrimSpace(in.UserIDOverride),
		AgentName:           start.AgentName,
		AgentVersion:        start.AgentVersion,
		Mode:                agento11y.GenerationModeSync,
		OperationName:       "generateText",
		Model:               model,
		ResponseID:          c.RequestID,
		ResponseModel:       modelName,
		Output:              output,
		Usage:               usage,
		StopReason:          stopReason,
		StartedAt:           startedAt,
		CompletedAt:         completedAt,
		ParentGenerationIDs: slices.Clone(parents),
		Tags:                mapperutil.Clone(tags),
		Metadata:            mapperutil.Clone(metadata),
	}
	return Mapped{Start: start, Generation: gen, CallError: callErr}
}

// CompactionStartedAt is when the compaction call began. The reported call
// duration is the most precise source; the compaction_start event is next
// (it also counts the CLI's work around the call); otherwise the start equals
// the completion.
func CompactionStartedAt(c transcript.Compaction, completedAt time.Time) time.Time {
	if c.DurationMs != nil && !completedAt.IsZero() {
		if d := time.Duration(*c.DurationMs * float64(time.Millisecond)); d > 0 {
			return completedAt.Add(-d)
		}
	}
	// A clock adjustment can put the recorded start after completion.
	// Using it for placement could make a turn and compaction parent each other.
	if start := timeutil.ParseTimestamp(c.StartedAt, completedAt); !start.After(completedAt) {
		return start
	}
	return completedAt
}

// compactionReason maps the CLI's trigger to the shared manual/auto value.
// "manual" is assumed for /compact. Everything else counts as automatic:
// "threshold" is what the CLI writes when the context fills up, and a trigger
// the user did not ask for is the CLI's own decision. The raw value stays in
// copilot.compaction.trigger.
func compactionReason(trigger string) string {
	if strings.EqualFold(strings.TrimSpace(trigger), "manual") {
		return "manual"
	}
	return "auto"
}
