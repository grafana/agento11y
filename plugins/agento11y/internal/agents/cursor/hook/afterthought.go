package hook

import (
	"log"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
)

// AfterAgentThought marks `thinkingPresent=true` on the fragment and, when
// Cursor sent a model on the common payload, fills frag.Model if still empty.
//
// Cursor fires this event for every model "thought" — potentially many per
// generation — and often keys it with a per-step generation_id
// (`<turn-uuid>-<n>-<xxxx>`). We collapse that onto the turn id so thoughts
// attach to the same fragment as tools and stop, rather than creating
// orphan thought-only files that sessionEnd would later emit as empty
// generations with model "unknown".
//
// `text` is the block's aggregated thinking. It is gated like assistant text:
// stored in full / no_tool_content, never written to disk otherwise. The
// mapper redacts it at export.
func AfterAgentThought(p Payload, cfg config.Config, logger *log.Logger) {
	if p.ConversationID == "" || p.GenerationID == "" {
		logger.Print("afterAgentThought: missing conversation_id or generation_id")
		return
	}
	genID := turnGenerationID(p.GenerationID)
	ts := p.ResolvedTimestamp()
	keepText := keepsAssistantText(cfg.ContentCapture)

	err := fragment.Update(p.ConversationID, genID, logger, func(f *fragment.Fragment) bool {
		changed := false
		if !f.ThinkingPresent {
			fragment.Touch(f, ts)
			f.ThinkingPresent = true
			changed = true
		}
		if keepText && recordThinking(f, p.Text, ts) {
			fragment.Touch(f, ts)
			changed = true
		}
		if applyModelMeta(f, p) {
			changed = true
		}
		return changed
	})
	if err != nil {
		logger.Printf("afterAgentThought: save: %v", err)
		return
	}
}

// recordThinking appends one thinking block and reports whether the fragment
// changed. Cursor can fire the same block twice, once under the step id and
// once under the bare turn id, and in either order, so blocks are matched by
// text rather than by id: a block already stored is skipped, and a longer
// resend that extends a stored block replaces it. Two distinct blocks that
// think exactly the same text are kept once.
func recordThinking(f *fragment.Fragment, text, ts string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	for i := range f.Thinking {
		seg := &f.Thinking[i]
		switch {
		case strings.HasPrefix(seg.Text, text):
			return false
		case strings.HasPrefix(text, seg.Text):
			seg.Text = text
			seg.Timestamp = ts
			return true
		}
	}
	f.Thinking = append(f.Thinking, fragment.ThinkingSegment{Text: text, Timestamp: ts})
	return true
}
