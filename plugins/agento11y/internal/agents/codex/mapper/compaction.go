package mapper

import (
	"maps"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/codexlog"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/cwdtag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/timeutil"
)

const (
	// CallKindTag marks a generation that is not a regular turn. OpenCode and
	// Pi use the same tag with their own prefix.
	CallKindTag = "codex.call_kind"
	// CallKindCompaction is the CallKindTag value of a context compaction.
	CallKindCompaction = "compaction"

	metaCompactionReason       = "codex.compaction.reason"
	metaCompactionReasonSource = "codex.compaction.reason_source"
	metaCompactionModelSource  = "codex.compaction.model_source"
	metaCompactionWindowNumber = "codex.compaction.window_number"
	metaCompactionTokensBefore = "codex.compaction.tokens_before"
	metaCompactionTokensAfter  = "codex.compaction.tokens_after"
	// metaCompactionSummaryOmitted says why the output has no summary even
	// though Codex wrote one.
	metaCompactionSummaryOmitted = "codex.compaction.summary_omitted"

	// MetaSessionStartSource is set on the first generation of a session that
	// Codex started because the user ran /clear.
	MetaSessionStartSource = "codex.session_start_source"
)

// CompactionInputs maps one compaction. Session is the turn whose Stop found
// it: the compaction belongs to the same session, so it takes that turn's
// conversation, agent, workspace, and tags.
type CompactionInputs struct {
	Session        *fragment.Fragment
	SubagentLink   *fragment.SubagentLink
	ParentTitle    string
	Compaction     codexlog.Compaction
	ContentCapture agento11y.ContentCaptureMode
	AgentName      string
	UserID         string
	Originator     string
	// Trigger is what the PostCompact hook reported, manual or auto. Blank
	// when the hook did not run, and the rollout shape decides.
	Trigger string
	// HookModel is the model the PostCompact hook reported for the turn.
	HookModel string
	// RawContent leaves the summary unredacted; see [Inputs.RawContent].
	RawContent bool
	Now        time.Time
}

// CompactionID is the generation id of a compaction. It hashes the session and
// the compaction's key, so every reread of the rollout gives the same id.
func CompactionID(sessionID string, c codexlog.Compaction) string {
	return CompactionKeyID(sessionID, c.Key())
}

// CompactionKeyID is [CompactionID] from a compaction's key.
func CompactionKeyID(sessionID, key string) string {
	return mapperutil.DeterministicID("codex", sessionID, key)
}

// MapCompaction builds the generation for one compaction, the way OpenCode
// exports its compactions: no input, the summary as the output, the
// compaction call's own usage, and a parent edge to the turn before, or to
// the compaction before when nothing ran between the two.
func MapCompaction(in CompactionInputs) Mapped {
	sess := in.Session
	c := in.Compaction
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	// Codex records when the compaction finished but not how long it took.
	completedAt := timeutil.ParseTimestamp(c.Timestamp, now)
	startedAt := completedAt

	metadata := map[string]any{}
	modelName, modelSource := compactionModel(in)
	metadata[metaCompactionModelSource] = modelSource
	model := agento11y.ModelRef{Provider: mapperutil.InferProvider(modelName), Name: modelName}
	if model.Provider == "" {
		model.Provider = "codex"
	}

	reason, reasonSource := compactionReason(in)
	metadata[metaCompactionReason] = reason
	metadata[metaCompactionReasonSource] = reasonSource
	if c.WindowNumber != nil {
		metadata[metaCompactionWindowNumber] = *c.WindowNumber
	}
	if c.TokensBefore > 0 {
		metadata[metaCompactionTokensBefore] = c.TokensBefore
	}
	if c.TokensAfter > 0 {
		metadata[metaCompactionTokensAfter] = c.TokensAfter
	}
	if c.SummaryOmitted != "" {
		metadata[metaCompactionSummaryOmitted] = c.SummaryOmitted
	}

	// The same built-in tags as the session's turns, minus the Stop payload's
	// own flag, which says nothing about a compaction.
	tags := map[string]string{"entrypoint": "codex", CallKindTag: CallKindCompaction}
	cwdtag.Set(tags, sess.Cwd, in.ContentCapture)
	if branch := gitbranch.Resolve(sess.Cwd); branch != "" {
		tags["git.branch"] = branch
	}
	if sess.Source != "" {
		tags["hook.source"] = sess.Source
	}
	if o := strings.TrimSpace(in.Originator); o != "" {
		tags["codex.originator"] = o
	}
	base := AgentName
	if n := strings.TrimSpace(in.AgentName); n != "" {
		base = n
	}
	// A subagent's compaction joins the parent conversation exactly as its
	// turns do. The spawn edge stays on the turns: the compaction's parent is
	// the turn before it.
	conversationID, agentName, linkParents, linkMeta := linkFields(sess, in.SubagentLink, tags, base)
	maps.Copy(metadata, linkMeta)
	title := conversationTitle(sess, conversationID)
	if len(linkParents) > 0 {
		title = strings.TrimSpace(in.ParentTitle)
		if title == "" {
			title = conversationID
		}
	}

	var parentIDs []string
	switch {
	case c.PreviousKey != "" && c.PreviousKey != c.Key():
		parentIDs = []string{CompactionKeyID(sess.SessionID, c.PreviousKey)}
	case c.PreviousTurnID != "" && !strings.HasPrefix(c.PreviousTurnID, "compaction:"):
		parentIDs = []string{GenerationID(sess.SessionID, c.PreviousTurnID)}
	}

	usage := agento11y.TokenUsage{}
	if c.Usage != nil && hasPositiveCodexUsage(*c.Usage) {
		// Same convention as a turn: Responses API input_tokens already
		// counts the cached tokens.
		usage = agento11y.TokenUsage{
			InputTokens:          c.Usage.InputTokens,
			OutputTokens:         c.Usage.OutputTokens,
			TotalTokens:          c.Usage.TotalTokens,
			CacheReadInputTokens: c.Usage.CachedInputTokens,
			ReasoningTokens:      c.Usage.ReasoningOutputTokens,
			InputSemantics:       agento11y.TokenInputSemanticsInclusive,
		}
		metadata["codex.token_usage.source"] = "token_usage_record"
	}

	var output []agento11y.Message
	payloadMode := mapperutil.NormalizePayloadContentMode(in.ContentCapture)
	if payloadMode != agento11y.ContentCaptureModeMetadataOnly && strings.TrimSpace(c.Summary) != "" {
		summary := c.Summary
		if !in.RawContent {
			// The summary can quote secrets from tool output and config, so
			// it gets the full redactor, not the lighter assistant-text one.
			summary = redact.New().Redact(summary)
		}
		output = []agento11y.Message{agento11y.AssistantTextMessage(summary)}
	}

	id := CompactionID(sess.SessionID, c)
	uid := strings.TrimSpace(in.UserID)
	start := agento11y.GenerationStart{
		ID:                  id,
		ConversationID:      conversationID,
		ConversationTitle:   title,
		UserID:              uid,
		AgentName:           agentName,
		Mode:                agento11y.GenerationModeSync,
		OperationName:       "generateText",
		Model:               model,
		ParentGenerationIDs: parentIDs,
		Tags:                mapperutil.Clone(tags),
		Metadata:            mapperutil.Clone(metadata),
		StartedAt:           startedAt,
		ContentCapture:      mapperutil.NormalizeStartContentMode(in.ContentCapture),
	}
	gen := agento11y.Generation{
		ID:                  id,
		ConversationID:      conversationID,
		ConversationTitle:   title,
		UserID:              uid,
		AgentName:           agentName,
		Mode:                agento11y.GenerationModeSync,
		OperationName:       "generateText",
		Model:               model,
		ResponseModel:       modelName,
		Output:              output,
		ParentGenerationIDs: parentIDs,
		Usage:               usage,
		StopReason:          "end_turn",
		StartedAt:           startedAt,
		CompletedAt:         completedAt,
		Tags:                mapperutil.Clone(tags),
		Metadata:            mapperutil.Clone(metadata),
	}
	return Mapped{Start: start, Generation: gen}
}

// compactionModel picks the model of the compaction call. Codex compacts with
// the turn's model, which the PostCompact hook and the turn's turn_context
// both name. Without either, the session's current model stands in and the
// metadata says so.
func compactionModel(in CompactionInputs) (name, source string) {
	if m := strings.TrimSpace(in.HookModel); m != "" {
		return m, "hook"
	}
	if m := strings.TrimSpace(in.Compaction.Model); m != "" {
		return m, "turn_context"
	}
	if m := strings.TrimSpace(in.Session.Model); m != "" {
		return m, "session"
	}
	return "unknown", "unavailable"
}

// compactionReason is manual or auto. The PostCompact hook says which. When it
// did not run, the rollout shape decides: a manual /compact is a turn of its
// own with no model activity, an automatic one runs inside a working turn.
func compactionReason(in CompactionInputs) (reason, source string) {
	switch strings.TrimSpace(in.Trigger) {
	case "manual":
		return "manual", "hook"
	case "auto":
		return "auto", "hook"
	}
	if in.Compaction.Standalone {
		return "manual", "rollout"
	}
	return "auto", "rollout"
}

// FollowingCompaction returns the id of the compaction the turn continues
// from, when the turn is the first one after it. Of several compactions in a
// row it is the last, which chains to the ones before. A compaction in the
// middle of a turn gets no such edge: that turn is already its parent.
func FollowingCompaction(sessionID, turnID string, compactions []codexlog.Compaction) string {
	// Turn IDs and compaction keys share the existing generation ID hash.
	// Never link a malformed turn in the reserved compaction namespace.
	if strings.HasPrefix(turnID, "compaction:") {
		return ""
	}
	id := ""
	for _, c := range compactions {
		if c.NextTurnID != "" && c.NextTurnID == turnID {
			id = CompactionID(sessionID, c)
		}
	}
	return id
}
