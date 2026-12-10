package hook

import (
	"log"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
)

// headlessPlaceholder is what Grok Build's agent host sends where it has no
// value: cursor_version on every hook, and model and model_id on tool hooks.
// It names neither a model nor a version, so it is treated as absent.
const headlessPlaceholder = "headless"

// Normalize adapts a payload from Grok Build's agent host to the shape the
// handlers expect from Cursor. It drops the "headless" placeholder, and gives a
// tool hook whose generation_id is the conversation ID the turn that
// beforeSubmitPrompt opened, so its tool record lands on that turn rather than
// on a fragment no stop ever emits. A tool hook with no open turn keeps the ID
// it was sent with. Payloads from Cursor pass through unchanged.
func Normalize(p Payload, logger *log.Logger) Payload {
	p.Model = dropPlaceholder(p.Model)
	p.ModelID = dropPlaceholder(p.ModelID)
	p.CursorVersion = dropPlaceholder(p.CursorVersion)
	if !isToolHook(p.HookEventName) || p.ConversationID == "" || p.GenerationID != p.ConversationID {
		return p
	}
	s := fragment.LoadSession(p.ConversationID, logger)
	if s == nil || s.OpenGenerationID == "" {
		return p
	}
	logger.Printf("%s: conversation-scoped generation_id, using open turn gen=%s", p.HookEventName, s.OpenGenerationID)
	p.GenerationID = s.OpenGenerationID
	return p
}

func dropPlaceholder(v string) string {
	if strings.TrimSpace(v) == headlessPlaceholder {
		return ""
	}
	return v
}

func isToolHook(event string) bool {
	switch event {
	case "preToolUse", "postToolUse", "postToolUseFailure":
		return true
	}
	return false
}

// openTurn records generationID as the conversation's open turn.
func openTurn(conversationID, generationID string, logger *log.Logger) {
	err := fragment.UpdateSession(conversationID, logger, func(s *fragment.Session) bool {
		if s.OpenGenerationID == generationID {
			return false
		}
		s.OpenGenerationID = generationID
		return true
	})
	if err != nil {
		logger.Printf("open turn gen=%s: %v", generationID, err)
	}
}

// closeTurn clears the conversation's open turn when it is generationID. A
// stop for any other turn leaves it, so a late stop cannot close a newer turn.
func closeTurn(conversationID, generationID string, logger *log.Logger) {
	err := fragment.UpdateSession(conversationID, logger, func(s *fragment.Session) bool {
		if s.OpenGenerationID != generationID {
			return false
		}
		s.OpenGenerationID = ""
		return true
	})
	if err != nil {
		logger.Printf("close turn gen=%s: %v", generationID, err)
	}
}
