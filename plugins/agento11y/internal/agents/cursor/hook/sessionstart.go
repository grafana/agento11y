package hook

import (
	"log"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/account"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
)

// accountEmail reads the app's signed-in account. Tests replace it so they
// never read the developer's own app state.
var accountEmail = account.Email

// payloadUserEmail is the payload's user_email or, when the payload has none,
// the email of the account signed in to the app. Headless sessions send an
// empty user_email.
func payloadUserEmail(p Payload) string {
	if email := strings.TrimSpace(p.UserEmail); email != "" {
		return email
	}
	return accountEmail()
}

// SessionStart records the workspace metadata so handleStop can resolve
// git.branch and the user id when it builds the Generation.
func SessionStart(p Payload, logger *log.Logger) {
	if p.ConversationID == "" {
		logger.Print("sessionStart: missing conversation_id")
		return
	}
	// UpdateSession holds the session lock so a racing beforeSubmit title
	// write cannot replace this file with a title-only session (and so we
	// keep a title that beforeSubmit already stamped).
	err := fragment.UpdateSession(p.ConversationID, logger, func(s *fragment.Session) bool {
		s.WorkspaceRoots = p.WorkspaceRoots
		// A failed account lookup must not clear an email beforeSubmit saved.
		if email := payloadUserEmail(p); email != "" {
			s.UserEmail = email
		}
		s.CursorVersion = p.CursorVersion
		s.IsBackgroundAgent = p.IsBackgroundAgent
		if ts := p.ResolvedTimestamp(); ts != "" {
			s.StartedAt = ts
		}
		return true
	})
	if err != nil {
		logger.Printf("sessionStart: save: %v", err)
		return
	}
	logger.Printf("sessionStart: saved session conv=%s", p.ConversationID)
}
