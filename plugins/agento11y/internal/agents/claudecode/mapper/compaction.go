package mapper

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/timeutil"
)

const (
	// CallKindTag marks a generation Claude Code made outside a user turn.
	// The opencode and pi plugins use the same key under their own prefix.
	CallKindTag = "claude_code.call_kind"
	// CallKindCompaction is the CallKindTag value of a context compaction.
	CallKindCompaction = "compaction"

	metaCompactionReason      = "claude_code.compaction.reason"
	metaCompactionTokensPre   = "claude_code.compaction.tokens_before"
	metaCompactionTokensPost  = "claude_code.compaction.tokens_after"
	metaCompactionDurationMs  = "claude_code.compaction.duration_ms"
	metaCompactionPrecomputed = "claude_code.compaction.precomputed"
	metaCompactionModelSource = "claude_code.compaction.model_source"
	metaSessionStartSource    = "claude_code.session_start_source"
	metaPreviousSessionID     = "claude_code.previous_session_id"
)

// IsCompaction reports whether gen is a compaction generation from this
// mapper.
func IsCompaction(gen agento11y.Generation) bool {
	return gen.Tags[CallKindTag] == CallKindCompaction
}

// RestoreLastTurn handles checkpoints from before the hook saved turn IDs.
// Look back only on the first compaction after an upgrade. Usually the last
// line before the offset is the answer, but a child can end in user records.
func RestoreLastTurn(path string, st *state.Session, opts Options) {
	if st.Offset == 0 || st.LastGenerationID != "" || len(opts.Titles.Compactions) == 0 {
		return
	}
	for size := int64(64 << 10); ; size *= 2 {
		start := max(0, st.Offset-size)
		lines, _, err := transcript.ReadComplete(path, start)
		if err != nil {
			return
		}
		if !opts.Subagent {
			// Replay the main hook's completion rules so an interrupted
			// answer skipped before the checkpoint cannot become a parent.
			// Keep trailing tool results, but exclude later responses.
			if i := slices.IndexFunc(lines, func(l transcript.Line) bool {
				return l.Type == "assistant" && l.EndOffset > st.Offset
			}); i >= 0 {
				lines = lines[:i]
			}
			lines, _ = Coalesce(lines)
		}
		for _, line := range slices.Backward(lines) {
			if line.EndOffset > st.Offset || line.Type != "assistant" || line.IsSidechain && !opts.Subagent {
				continue
			}
			var msg transcript.AssistantMessage
			if json.Unmarshal(line.Message, &msg) == nil && msg.Usage.OutputTokens > 0 {
				st.LastGenerationID = generationID(line)
				st.LastModel = msg.Model
				st.LastAgentName = lineAgentName(line, opts.agent())
				return
			}
		}
		if start == 0 {
			return
		}
	}
}

// compactionQueue hands out the compactions of one Process call in file
// order, so each lands between the turns it sat between in the transcript.
type compactionQueue struct {
	items []transcript.Compaction
}

// newCompactionQueue keeps the compactions that are new to this session: at or
// after the exported offset, and not exported before. The live hook reads from
// an earlier offset when it replays tool state, so the offset filter matters.
func newCompactionQueue(all []transcript.Compaction, st *state.Session) compactionQueue {
	var q compactionQueue
	for _, c := range all {
		if c.Boundary.StartOffset < max(st.Offset, st.Compaction.End) {
			continue
		}
		if slices.Contains(st.ExportedCompactions, compactionGenerationID(c.Boundary)) {
			continue
		}
		q.items = append(q.items, c)
	}
	return q
}

// before removes and returns the compactions that start before offset.
func (q *compactionQueue) before(offset int64) []transcript.Compaction {
	n := 0
	for n < len(q.items) && q.items[n].Boundary.StartOffset < offset {
		n++
	}
	out := q.items[:n]
	q.items = q.items[n:]
	return out
}

// rest removes and returns every compaction left.
func (q *compactionQueue) rest() []transcript.Compaction {
	out := q.items
	q.items = nil
	return out
}

// compactionGeneration maps one compaction to its own generation, shaped like
// the compaction generations of the opencode and pi plugins.
//
// The transcript keeps no usage for the summarising call, only Claude Code's
// own context size before and after, so Usage stays empty rather than
// guessed. The model is the one of the turn before it: Claude Code compacts
// with the session's main model.
func compactionGeneration(c transcript.Compaction, opts Options, r *redact.Redactor, parentID, model string) agento11y.Generation {
	line := c.Boundary
	meta := c.Boundary.CompactMetadata
	completedAt := timeutil.ParseTimestamp(line.Timestamp, time.Time{})
	startedAt := completedAt
	if meta.DurationMs > 0 && !completedAt.IsZero() {
		startedAt = completedAt.Add(-time.Duration(meta.DurationMs) * time.Millisecond)
	}

	// A subagent's boundary line need not say isSidechain; the read does.
	tags := buildTags(line, line.IsSidechain || opts.Subagent, opts.ExtraTags, opts.ContentCapture)
	if tags == nil {
		tags = map[string]string{}
	}
	tags[CallKindTag] = CallKindCompaction

	metadata := map[string]any{
		metaCompactionReason: compactionReason(meta.Trigger),
	}
	if meta.PreTokens > 0 {
		metadata[metaCompactionTokensPre] = meta.PreTokens
	}
	if meta.PostTokens > 0 {
		metadata[metaCompactionTokensPost] = meta.PostTokens
	}
	if meta.DurationMs > 0 {
		metadata[metaCompactionDurationMs] = meta.DurationMs
	}
	if meta.Precomputed != nil {
		metadata[metaCompactionPrecomputed] = *meta.Precomputed
	}
	if model == "" {
		model = "unknown"
	}
	metadata[metaCompactionModelSource] = "session"

	gen := agento11y.Generation{
		ID:                compactionGenerationID(line),
		ConversationID:    opts.SessionID,
		ConversationTitle: opts.SessionID,
		AgentName:         lineAgentName(line, opts.agent()),
		AgentVersion:      opts.version(line),
		EffectiveVersion:  opts.version(line),
		Mode:              agento11y.GenerationModeSync,
		OperationName:     "generateText",
		Model:             agento11y.ModelRef{Provider: "anthropic", Name: model},
		ResponseModel:     model,
		StopReason:        "end_turn",
		StartedAt:         startedAt,
		CompletedAt:       completedAt,
		Tags:              tags,
		Metadata:          metadata,
	}
	if parentID != "" {
		gen.ParentGenerationIDs = []string{parentID}
	}
	// The summary is model output that restates the whole session, tool
	// results and config included, so it gets the full redaction a prompt
	// gets, not the lighter pass for assistant text, and only where content
	// is exported at all.
	if summary := strings.TrimSpace(c.Summary); summary != "" && opts.ContentCapture != agento11y.ContentCaptureModeMetadataOnly {
		if r != nil {
			summary = r.Redact(summary)
		}
		// Bounded like a tool result, so one runaway summary cannot push the
		// generation past the SDK's payload limit.
		summary = mapperutil.BoundText(summary, mapperutil.MaxToolResultBytes)
		gen.Output = []agento11y.Message{{
			Role:  agento11y.RoleAssistant,
			Parts: []agento11y.Part{{Kind: agento11y.PartKindText, Text: summary}},
		}}
	}
	return gen
}

// compactionReason keeps the two values Claude Code writes and folds anything
// new into "auto", the case where Claude Code decided on its own.
func compactionReason(trigger string) string {
	if strings.TrimSpace(trigger) == "manual" {
		return "manual"
	}
	return "auto"
}

// compactionGenerationID derives the id from the boundary line's UUID, so a
// compaction read again on resume maps to the same generation.
func compactionGenerationID(line transcript.Line) string {
	return compactionIDFor(line.SessionID, compactionKey(line))
}

// compactionKey is what identifies a compaction: its boundary line's UUID,
// or its timestamp for a boundary without one.
func compactionKey(line transcript.Line) string {
	if line.UUID != "" {
		return line.UUID
	}
	return line.Timestamp
}

func compactionIDFor(sessionID, key string) string {
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte(sessionID+":compaction:"+key)).String()
}

// pendingCompactionParent returns the compaction the next turn descends from
// when the last generation an earlier run exported was a compaction: /compact
// right before quitting goes out at SessionEnd, and the turn after it only in
// the run after a resume. The recent list also covers state
// written before there was a separate compaction checkpoint.
func pendingCompactionParent(st *state.Session) string {
	if st.Compaction.Pending || slices.Contains(st.ExportedCompactions, st.LastGenerationID) {
		return st.LastGenerationID
	}
	return ""
}

// noteStartSource puts the way the session started on its first generation,
// once per session.
func noteStartSource(gen *agento11y.Generation, st *state.Session) {
	if st.StartSource == "" || st.StartSourceExported {
		return
	}
	if gen.Metadata == nil {
		gen.Metadata = map[string]any{}
	}
	gen.Metadata[metaSessionStartSource] = st.StartSource
	if st.PreviousSessionID != "" {
		gen.Metadata[metaPreviousSessionID] = st.PreviousSessionID
	}
	st.StartSourceExported = true
}

// maxExportedCompactions bounds the remembered compaction ids. The list is
// shared across transcripts. Each transcript also keeps its own checkpoint
// so eviction cannot cause a replay or lose the next turn's parent.
const maxExportedCompactions = 256

func rememberCompaction(ids []string, id string) []string {
	ids = append(ids, id)
	if len(ids) > maxExportedCompactions {
		ids = slices.Clone(ids[len(ids)-maxExportedCompactions:])
	}
	return ids
}
