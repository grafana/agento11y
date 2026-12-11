package hook

import (
	"log"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/timeutil"
)

type plannedCompaction struct {
	compaction transcript.Compaction
	// parentID is the turn generation that was running when the compaction
	// started; blank when no turn this plugin exported covers that time.
	parentID string
}

type compactionPlan struct {
	items []plannedCompaction
	// turnParentID is the compaction the stopping turn follows.
	turnParentID string
	// nextPendingID is a compaction that completed during the stopping turn;
	// the next turn is the first one that runs on the compacted context.
	nextPendingID string
}

// planCompactions finds the compactions in the transcript that were not
// exported yet and works out the parent edges: turn, then compaction, then the
// next turn. Copilot compacts in the background and hooks never see it, so the
// only evidence is the transcript, read at Stop, and edges are found by time.
func planCompactions(frag *fragment.Fragment, session *fragment.Session, turnGenerationID string, mode agento11y.ContentCaptureMode, logger *log.Logger) compactionPlan {
	plan := compactionPlan{turnParentID: session.PendingTurnParentID}
	if frag == nil || frag.TranscriptPath == "" {
		return plan
	}
	includeSummary := mode != agento11y.ContentCaptureModeMetadataOnly
	found, err := transcript.ReadCompactions(frag.TranscriptPath, includeSummary)
	if err != nil {
		logger.Printf("stop: read compactions: %v", err)
		return plan
	}
	exported := make(map[string]bool, len(session.ExportedCompactions))
	for _, key := range session.ExportedCompactions {
		exported[key] = true
	}
	// The session state is deleted at sessionEnd, but a resumed session
	// writes to the same events.jsonl, and a first install finds a transcript
	// full of old compactions. Only compactions that completed after the
	// plugin started tracking this session are new; the older ones were
	// exported in an earlier life or predate the plugin. Remembering keys
	// across sessionEnd would not be enough: the stale-state cleanup removes
	// any session file after a day idle, and a first install has no keys.
	since := timeutil.ParseTimestamp(session.StartedAt, time.Time{})
	marks := append(append([]fragment.TurnMark(nil), session.TurnMarks...), fragment.TurnMark{GenerationID: turnGenerationID, StartedAt: frag.StartedAt})
	turnStart := timeutil.ParseTimestamp(frag.StartedAt, time.Time{})
	var latestBeforeTurn time.Time
	for _, c := range found {
		key := c.Key()
		if exported[key] {
			continue
		}
		exported[key] = true
		completed := timeutil.ParseTimestamp(c.CompletedAt, time.Time{})
		if !since.IsZero() && !completed.IsZero() && completed.Before(since) {
			continue
		}
		parent := parentTurnAt(marks, mapper.CompactionStartedAt(c, completed))
		plan.items = append(plan.items, plannedCompaction{compaction: c, parentID: parent})
		// A compaction with no known parent predates this session's state
		// (for example one exported before a resume). Linking a new turn to it
		// would claim an order nobody saw, so it gets no child.
		if parent == "" || completed.IsZero() || turnStart.IsZero() {
			continue
		}
		id := mapper.CompactionGenerationID(frag.SessionID, c)
		if completed.Before(turnStart) {
			if !completed.Before(latestBeforeTurn) {
				plan.turnParentID = id
				latestBeforeTurn = completed
			}
			continue
		}
		plan.nextPendingID = id
	}
	return plan
}

// parentTurnAt returns the turn that had started most recently at t.
func parentTurnAt(marks []fragment.TurnMark, t time.Time) string {
	if t.IsZero() {
		return ""
	}
	var (
		best     string
		bestTime time.Time
	)
	for _, m := range marks {
		started := timeutil.ParseTimestamp(m.StartedAt, time.Time{})
		if started.IsZero() || started.After(t) || started.Before(bestTime) {
			continue
		}
		best, bestTime = m.GenerationID, started
	}
	return best
}

// recordExport saves what a successful Stop exported, so the next Stop neither
// re-sends those compactions nor loses the edge to the next turn.
func recordExport(s *fragment.Session, turn fragment.TurnMark, compactionKeys []string, pendingParentID string) {
	s.ExportedCompactions = appendCapped(s.ExportedCompactions, compactionKeys, fragment.MaxExportedCompactions)
	if turn.GenerationID != "" && turn.StartedAt != "" {
		s.TurnMarks = appendCapped(s.TurnMarks, []fragment.TurnMark{turn}, fragment.MaxTurnMarks)
	}
	s.PendingTurnParentID = pendingParentID
}

func appendCapped[T any](list, add []T, limit int) []T {
	list = append(list, add...)
	if len(list) > limit {
		list = append([]T(nil), list[len(list)-limit:]...)
	}
	return list
}
