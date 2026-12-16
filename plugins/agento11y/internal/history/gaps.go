package history

import (
	"context"
	"fmt"
	"time"
)

// DefaultGapWindow is how far back [FindGaps] looks. A gap is a sign that live
// capture stopped, so only recent sessions say anything about the setup as it
// is now. A week also keeps the scan to the files written in it.
const DefaultGapWindow = 7 * 24 * time.Hour

// GapOptions controls [FindGaps].
type GapOptions struct {
	// Agents limits the check. Empty means every registered agent.
	Agents []AgentID
	// Since is the oldest activity that counts. Zero uses DefaultGapWindow
	// before Now.
	Since time.Time
	// Now supplies the clock. nil uses time.Now.
	Now func() time.Time
	// Captured reports whether the store holds a conversation. FindGaps asks
	// it about every ID a session's turns could have been stored under, and
	// a session counts as captured when any of them is held.
	Captured func(conversationID string) bool
	// Roots overrides an agent's discovery roots. Tests set it; production
	// leaves it nil so each importer decides.
	Roots map[AgentID][]string
}

// AgentGap is one agent's recent sessions that the store has no turns for.
type AgentGap struct {
	Agent AgentID
	// Sessions counts the recent sessions with turns that the store never
	// captured.
	Sessions int
	// Newest is the last activity of the most recent such session.
	Newest time.Time
}

// GapReport is the outcome of [FindGaps]. Gaps lists only the agents that have
// one, in registry order.
type GapReport struct {
	Since    time.Time
	Gaps     []AgentGap
	Warnings []string
}

// FindGaps reports, per agent, the recent sessions on disk that the store has
// no turns for. Live capture stores every turn it sees, and an import stores
// the turns it reads, both under the session's conversation ID. A recent
// session with turns that is in neither therefore means live capture missed
// it: local mode was off, the hooks were not installed, or the turns went to
// another store.
//
// Discovery is metadata only, as for an import plan, and only files written
// since Since are previewed. Sessions still being written are left out,
// because live capture may not have stored their first turn yet. So are
// sessions that ended before the user declined the import offer: those are
// history the user chose not to import.
//
// The import ledger is not consulted. Its keys are per-turn hashes that only
// a full read of the session can rebuild, and a session whose turns were
// imported already has them in the store.
func FindGaps(ctx context.Context, opts GapOptions) (GapReport, error) {
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	at := now()
	since := opts.Since
	if since.IsZero() {
		since = at.Add(-DefaultGapWindow)
	}
	agents := opts.Agents
	if len(agents) == 0 {
		agents = AgentIDs()
	}
	captured := opts.Captured
	if captured == nil {
		captured = func(string) bool { return false }
	}

	report := GapReport{Since: since}
	for _, agent := range agents {
		if err := ctx.Err(); err != nil {
			return GapReport{}, err
		}
		floor := since
		if skipped := promptSkippedAt(agent); skipped.After(floor) {
			floor = skipped
		}
		if !floor.Before(at) {
			continue
		}
		imp, err := resolveImporter(agent, nil)
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s: %v", agent, err))
			continue
		}
		discovery, err := Discover(ctx, agent, imp, DiscoverOptions{
			Now:           func() time.Time { return at },
			Roots:         opts.Roots[agent],
			ModifiedSince: floor,
		})
		if err != nil {
			if ctx.Err() != nil {
				return GapReport{}, ctx.Err()
			}
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s: discovery failed: %v", agent, err))
			continue
		}
		report.Warnings = append(report.Warnings, discovery.Warnings...)

		gap := AgentGap{Agent: agent}
		for _, sess := range discovery.Sessions {
			if sess.Active || sess.LastActivityAt.Before(floor) {
				continue
			}
			if sess.TurnCount == 0 && !sess.ApproxTurns {
				continue // nothing to capture
			}
			if sessionCaptured(sess, captured) {
				continue
			}
			gap.Sessions++
			if sess.LastActivityAt.After(gap.Newest) {
				gap.Newest = sess.LastActivityAt
			}
		}
		if gap.Sessions > 0 {
			report.Gaps = append(report.Gaps, gap)
		}
	}
	return report, nil
}

// sessionCaptured reports whether the store holds any conversation a session's
// turns could have gone to: its own, the parent that live capture files a
// subagent under, or the source-scoped one an import gives a session whose ID
// another file also claims.
func sessionCaptured(sess SessionPreview, captured func(string) bool) bool {
	conversationID := sess.ConversationID
	if conversationID == "" {
		conversationID = sess.SessionID
	}
	if conversationID == "" {
		// An unidentified session gets a synthetic ID on import, so nothing
		// here can be looked up. Calling it a gap would be a guess.
		return true
	}
	candidates := []string{conversationID, sess.ParentSessionID}
	if sess.SourcePath != "" {
		candidates = append(candidates, "histconv-"+hashFields(sess.Agent.stableKey(), conversationID, sess.SourcePath)[:24])
	}
	for _, id := range candidates {
		if id != "" && captured(id) {
			return true
		}
	}
	return false
}
