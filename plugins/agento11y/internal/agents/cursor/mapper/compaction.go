package mapper

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/tags"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/timeutil"
)

// Keys the compaction generation carries. They keep the cursor prefix the
// other Cursor metadata uses, although the product is now Grok Build.
const (
	CallKindTag                      = "cursor.call_kind"
	CallKindCompaction               = "compaction"
	MetaCompactionReason             = "cursor.compaction.reason"
	MetaCompactionTokensBefore       = "cursor.compaction.tokens_before"
	MetaCompactionContextUsage       = "cursor.compaction.context_usage_percent"
	MetaCompactionContextWindowSize  = "cursor.compaction.context_window_size"
	MetaCompactionMessageCount       = "cursor.compaction.message_count"
	MetaCompactionMessagesToCompact  = "cursor.compaction.messages_to_compact"
	MetaCompactionModelSource        = "cursor.compaction.model_source"
	compactionStopReason             = "end_turn"
	compactionModelSourceSession     = "session"
	compactionModelSourceUnavailable = "unavailable"
)

// CompactionInputs carries one preCompact payload into MapCompaction. The
// counts are float64 because they arrive as JSON numbers, and a count sent as
// 12.0 must not fail the whole payload decode.
type CompactionInputs struct {
	ConversationID string
	// GenerationID is the payload's generation_id: the turn the compaction
	// happened in, or the one it followed.
	GenerationID string
	// Timestamp is the payload's timestamp, part of the id key. preCompact
	// puts its own clock here only when the payload has none, and the saved
	// record keeps it, so a retry gets the same id.
	Timestamp           string
	Trigger             string
	ContextTokens       *float64
	ContextUsagePercent *float64
	ContextWindowSize   *float64
	MessageCount        *float64
	MessagesToCompact   *float64
	Model               string
	Provider            string
	// The payload's own workspace, email, version and background flag. The
	// saved session wins, as it does for turns.
	WorkspaceRoots    []string
	UserEmail         string
	CursorVersion     string
	IsBackgroundAgent bool

	Session        *fragment.Session
	ContentCapture agento11y.ContentCaptureMode
	UserIDOverride string
	AgentName      string
	AgentVersion   string
	Now            time.Time
}

// CompactionID is the generation id of one preCompact. Every part comes from
// the payload, so the same payload always gives the same id. The timestamp
// and counts keep two compactions inside one long turn apart, because both
// carry that turn's generation_id.
func CompactionID(in CompactionInputs) string {
	return mapperutil.DeterministicID("cursor",
		"compaction:"+in.ConversationID,
		in.GenerationID,
		in.Timestamp,
		numberKey(in.MessageCount),
		numberKey(in.ContextTokens),
	)
}

// CompactionParentID is the generation a compaction follows, or "" when
// there is none. That is the last finished turn, which is exported or waits
// for the sessionEnd retry under its id; preCompact's own generation_id can
// name a turn still in progress, which may never finish if the window closes
// first. A compaction no turn has claimed yet comes after that turn, so a
// second compaction follows it instead. preCompact never maps a compaction it
// already handled again, so the pending one is never in itself.
func CompactionParentID(in CompactionInputs) string {
	s := in.Session
	if s == nil {
		return ""
	}
	if pc := s.PendingCompaction; pc != nil {
		return pc.ID
	}
	return s.LastGenerationID
}

// MapCompaction builds the generation for one Cursor compaction.
//
// preCompact fires before Cursor summarizes, and Cursor never reports the
// summary or the tokens the summary call used, so the generation has no
// input, no output and no usage. What it does carry is how full the context
// was, which is what makes a compaction worth seeing next to the turns.
func MapCompaction(in CompactionInputs) Mapped {
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	// preCompact is the only compaction hook, so there is no end time. Start
	// and completion are the same moment rather than a made-up duration.
	at := timeutil.ParseTimestamp(in.Timestamp, now)

	metadata := map[string]any{MetaCompactionReason: compactionReason(in.Trigger)}
	putCount(metadata, MetaCompactionTokensBefore, in.ContextTokens)
	putCount(metadata, MetaCompactionContextWindowSize, in.ContextWindowSize)
	putCount(metadata, MetaCompactionMessageCount, in.MessageCount)
	putCount(metadata, MetaCompactionMessagesToCompact, in.MessagesToCompact)
	if in.ContextUsagePercent != nil && !math.IsNaN(*in.ContextUsagePercent) && !math.IsInf(*in.ContextUsagePercent, 0) {
		metadata[MetaCompactionContextUsage] = *in.ContextUsagePercent
	}

	// The payload names the model the conversation runs on. Without it the
	// last exported turn's model stands in, since the SDK rejects an empty
	// model name and the compaction ran in that conversation.
	modelSlug, providerName := strings.TrimSpace(in.Model), strings.TrimSpace(in.Provider)
	if modelSlug == "" {
		if in.Session != nil && strings.TrimSpace(in.Session.LastModel) != "" {
			modelSlug = strings.TrimSpace(in.Session.LastModel)
			if providerName == "" {
				providerName = strings.TrimSpace(in.Session.LastProvider)
			}
			metadata[MetaCompactionModelSource] = compactionModelSourceSession
		} else {
			metadata[MetaCompactionModelSource] = compactionModelSourceUnavailable
		}
	}
	provider, modelName, responseModel := resolveModel(&fragment.Fragment{Model: modelSlug, Provider: providerName})
	model := agento11y.ModelRef{Provider: provider, Name: modelName}

	workspaceRoots := in.WorkspaceRoots
	userEmail := strings.TrimSpace(in.UserEmail)
	cursorVersion := in.CursorVersion
	isBackgroundAgent := in.IsBackgroundAgent
	if s := in.Session; s != nil {
		if len(s.WorkspaceRoots) > 0 {
			workspaceRoots = s.WorkspaceRoots
		}
		if v := strings.TrimSpace(s.UserEmail); v != "" {
			userEmail = v
		}
		if s.CursorVersion != "" {
			cursorVersion = s.CursorVersion
		}
		isBackgroundAgent = isBackgroundAgent || s.IsBackgroundAgent
	}
	if in.AgentVersion != "" {
		cursorVersion = in.AgentVersion
	}
	var workspaceRoot string
	if len(workspaceRoots) > 0 {
		workspaceRoot = workspaceRoots[0]
	}

	tagMap := tags.Build(tags.BuiltinInputs{
		Entrypoint:        AgentName,
		WorkspaceRoot:     workspaceRoot,
		GitBranch:         gitbranch.Resolve(workspaceRoot),
		IsBackgroundAgent: isBackgroundAgent,
		ContentCapture:    in.ContentCapture,
	})
	if tagMap == nil {
		tagMap = map[string]string{}
	}
	tagMap[CallKindTag] = CallKindCompaction

	var parents []string
	if parent := CompactionParentID(in); parent != "" {
		parents = []string{parent}
	}

	inputs := Inputs{AgentName: in.AgentName}
	id := CompactionID(in)
	title := conversationTitle(in.Session, &fragment.Fragment{ConversationID: in.ConversationID})
	uid := resolveUserID(in.UserIDOverride, userEmail)

	start := agento11y.GenerationStart{
		ID:                  id,
		ConversationID:      in.ConversationID,
		ConversationTitle:   title,
		UserID:              uid,
		AgentName:           inputs.agent(),
		AgentVersion:        cursorVersion,
		EffectiveVersion:    cursorVersion,
		Mode:                agento11y.GenerationModeSync,
		OperationName:       "generateText",
		Model:               model,
		ParentGenerationIDs: parents,
		Tags:                tagMap,
		Metadata:            metadata,
		StartedAt:           at,
		ContentCapture:      in.ContentCapture,
	}
	gen := agento11y.Generation{
		ID:                  id,
		ConversationID:      in.ConversationID,
		ConversationTitle:   title,
		UserID:              uid,
		AgentName:           inputs.agent(),
		AgentVersion:        cursorVersion,
		EffectiveVersion:    cursorVersion,
		Mode:                agento11y.GenerationModeSync,
		OperationName:       "generateText",
		Model:               model,
		ResponseModel:       responseModel,
		ParentGenerationIDs: parents,
		StopReason:          compactionStopReason,
		StartedAt:           at,
		CompletedAt:         at,
		Tags:                tagMap,
		Metadata:            metadata,
	}
	return Mapped{Start: start, Generation: gen, StopStatus: StopStatusCompleted}
}

// compactionReason maps Cursor's trigger onto manual or auto. Cursor documents
// only those two values, and anything it did not start on a /compact is the
// automatic path.
func compactionReason(trigger string) string {
	if strings.EqualFold(strings.TrimSpace(trigger), "manual") {
		return "manual"
	}
	return "auto"
}

// putCount stores a count as an integer. A fractional or non-finite value is
// left out rather than rounded into a number Cursor never sent.
func putCount(metadata map[string]any, key string, v *float64) {
	if n, ok := wholeNumber(v); ok {
		metadata[key] = n
	}
}

func wholeNumber(v *float64) (int64, bool) {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v != math.Trunc(*v) {
		return 0, false
	}
	if *v > math.MaxInt64 || *v < math.MinInt64 {
		return 0, false
	}
	return int64(*v), true
}

func numberKey(v *float64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatFloat(*v, 'g', -1, 64)
}
