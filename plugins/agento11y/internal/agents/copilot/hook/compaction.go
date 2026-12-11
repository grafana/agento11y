package hook

import (
	"context"
	"log"
	"slices"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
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
	// scan is where the next scan starts. Nil when nothing was read.
	scan *transcript.CompactionScan
}

// recordCompaction is emit.Record; tests replace it to make one export fail.
var recordCompaction = emit.Record

// Scan budgets: a Stop reads one piece of the transcript, so a long backlog
// (a first install in a large session) cannot stall a turn's export. The
// sessionEnd hook is the last chance for the session's tail and reads more.
const (
	stopScanPieces       = 1
	sessionEndScanPieces = 4
)

// planCompactions reads the transcript from where the last scan stopped,
// keeps the compactions not exported yet, and works out the parent edges:
// turn, then compaction, then the next turn. Copilot compacts in the
// background and no hook fires for it, so the transcript is the only evidence
// and the edges are found by time. current is the stopping turn; nil at
// sessionEnd, where no turn is running.
func planCompactions(path, sessionID string, session *fragment.Session, current *fragment.TurnMark, mode agento11y.ContentCaptureMode, pieces int, logger *log.Logger) compactionPlan {
	plan := compactionPlan{turnParentID: session.PendingTurnParentID}
	if path == "" {
		return plan
	}
	var scan transcript.CompactionScan
	if session.CompactionScan != nil {
		scan = *session.CompactionScan
	}
	opts := transcript.LiveCompactionScanOptions(mode != agento11y.ContentCaptureModeMetadataOnly)
	var found []transcript.Compaction
	for range pieces {
		got, next, err := transcript.ScanCompactions(path, scan, opts)
		found = append(found, got...)
		if err != nil {
			logger.Printf("read compactions: %v", err)
			break
		}
		progressed := next.Offset != scan.Offset || next.Path != scan.Path
		scan = next
		if !progressed {
			break
		}
	}
	plan.scan = &scan

	exported := make(map[string]bool, len(session.ExportedCompactions))
	for _, key := range session.ExportedCompactions {
		exported[key] = true
	}
	// A first install finds a transcript full of old compactions, and so does
	// a session whose state the stale-state cleanup removed after a day idle.
	// Only compactions that completed after the plugin started tracking this
	// session are new; the older ones were exported before the state was lost
	// or predate the plugin. sessionEnd keeps the scan and StartedAt (see
	// carriedSession), so a resume that follows soon goes on from the cursor
	// and still counts from the first life's start.
	since := timeutil.ParseTimestamp(session.StartedAt, time.Time{})
	marks := append([]fragment.TurnMark(nil), session.TurnMarks...)
	var turnStart time.Time
	if current != nil {
		marks = append(marks, *current)
		turnStart = timeutil.ParseTimestamp(current.StartedAt, time.Time{})
	}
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
		// A compaction with no parent turn still completed in this session
		// (older ones were skipped above), for example a /compact before the
		// first turn, so the next turn follows it. Only without a session
		// start to compare with could it predate the state; linking a turn
		// to it would then claim an order nobody saw.
		if (parent == "" && since.IsZero()) || completed.IsZero() || turnStart.IsZero() {
			continue
		}
		id := mapper.CompactionGenerationID(sessionID, c)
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

// rememberFinishedTurn records a turn once it has finished, before its export
// can fail: the turn ran whether or not it reached the backend, and Stop
// retries the export under the same id. A compaction that starts during it
// then follows it, not the turn before. It also keeps the model and version
// sessionEnd needs for a late compaction. A retried Stop adds no second mark.
func rememberFinishedTurn(s *fragment.Session, turn fragment.TurnMark, frag *fragment.Fragment) {
	if turn.GenerationID != "" && turn.StartedAt != "" && !slices.ContainsFunc(s.TurnMarks, func(m fragment.TurnMark) bool { return m.GenerationID == turn.GenerationID }) {
		s.TurnMarks = appendCapped(s.TurnMarks, []fragment.TurnMark{turn}, fragment.MaxTurnMarks)
	}
	if frag != nil {
		if frag.Model != "" {
			s.LastModel = frag.Model
		}
		if frag.AgentVersion != "" {
			s.AgentVersion = frag.AgentVersion
		}
	}
}

// recordExport saves what a successful Stop exported, so the next Stop neither
// re-sends those compactions nor loses the edge to the next turn. scan is nil
// when a compaction failed to export: the next Stop then reads the same range
// again, and the saved keys keep the ones that did go out from going twice.
func recordExport(s *fragment.Session, compactionKeys []string, pendingParentID string, scan *transcript.CompactionScan) {
	s.ExportedCompactions = appendCapped(s.ExportedCompactions, compactionKeys, fragment.MaxExportedCompactions)
	s.PendingTurnParentID = pendingParentID
	if scan != nil {
		s.CompactionScan = scan
	}
}

func appendCapped[T any](list, add []T, limit int) []T {
	list = append(list, add...)
	if len(list) > limit {
		list = append([]T(nil), list[len(list)-limit:]...)
	}
	return list
}

// emitCompactions records one generation per planned compaction. allSent is
// false when any of them failed to enqueue.
func emitCompactions(ctx context.Context, client *agento11y.Client, items []plannedCompaction, frag *fragment.Fragment, session *fragment.Session, cfg config.Config, userID string, logger *log.Logger) (keys []string, allSent bool) {
	allSent = true
	for _, item := range items {
		cm := mapper.MapCompaction(mapper.CompactionInputs{
			Compaction:         item.compaction,
			Fragment:           frag,
			Session:            session,
			ContentCapture:     cfg.ContentCapture,
			UserIDOverride:     userID,
			AgentName:          cfg.Agent(),
			ParentGenerationID: item.parentID,
		})
		if err := recordCompaction(ctx, client, cm.Start, cm.Generation, cm.CallError, nil); err != nil {
			logger.Printf("emit compaction %s: %v", cm.Generation.ID, err)
			allSent = false
			continue
		}
		logger.Printf("export compaction id=%s conversation=%s", cm.Generation.ID, cm.Generation.ConversationID)
		keys = append(keys, item.compaction.Key())
	}
	return keys, allSent
}

// carriedSession is what sessionEnd keeps of a session that has read its
// transcript: where the scan stopped and what it exported. A resume
// (copilot --resume) writes to the same events.jsonl under the same session
// id; without the cursor its first Stops would spend their budget rereading
// the earlier life and miss the new compactions. StartedAt stays the first
// life's, so the resumed life still skips only what predates the plugin.
// NextTurnIndex stays too, so the resumed turns go on numbering instead of
// reusing the ids of the turns in TurnMarks: a compaction from the earlier
// life can have such a turn as its parent and the next turn as its child,
// and a reused id would make that turn its own ancestor. The rest of the
// state belongs to one life and is dropped, as before. Nil when nothing was
// scanned: the session state is then deleted.
func carriedSession(s *fragment.Session, scan *transcript.CompactionScan, keys []string) *fragment.Session {
	if scan == nil {
		scan = s.CompactionScan
	}
	if scan == nil || scan.Path == "" {
		return nil
	}
	return &fragment.Session{
		SessionID:           s.SessionID,
		StartedAt:           s.StartedAt,
		NextTurnIndex:       s.NextTurnIndex,
		ExportedCompactions: appendCapped(append([]string(nil), s.ExportedCompactions...), keys, fragment.MaxExportedCompactions),
		TurnMarks:           s.TurnMarks,
		CompactionScan:      scan,
		LastModel:           s.LastModel,
		AgentVersion:        s.AgentVersion,
	}
}

// exportSessionEndCompactions exports the compactions written after the last
// Stop. Copilot compacts in the background, so one can complete after the
// session's last turn, when no Stop follows. It returns how far the
// transcript was read and the keys of the compactions it sent, for
// carriedSession. The scan is nil when an export failed: the compaction is
// not done then, and the resumed session reads it again from the old cursor.
// It completed after the carried StartedAt, so the resume does not skip it.
func exportSessionEndCompactions(sessionID string, session *fragment.Session, cfg config.Config, logger *log.Logger) (*transcript.CompactionScan, []string) {
	if session.CompactionScan == nil || session.CompactionScan.Path == "" {
		return nil, nil
	}
	plan := planCompactions(session.CompactionScan.Path, sessionID, session, nil, cfg.ContentCapture, sessionEndScanPieces, logger)
	if len(plan.items) == 0 {
		return plan.scan, nil
	}
	protocol, err := envconfig.ResolveGenerationTransport()
	if err != nil {
		logger.Printf("sessionEnd: generation transport: %v", err)
		return nil, nil
	}
	if protocol == agento11y.GenerationExportProtocolHTTP {
		envconfig.ApplyLocalAuthPlaceholders()
		if !config.HasCredentials() {
			logger.Print("sessionEnd: missing SIGIL_ENDPOINT/SIGIL_AUTH_TENANT_ID/SIGIL_AUTH_TOKEN; skipping compactions")
			return nil, nil
		}
	}
	// No turn is running, so the session-level fields stand in for one.
	frag := &fragment.Fragment{
		SessionID:      sessionID,
		Cwd:            session.Cwd,
		Source:         session.Source,
		Surface:        session.Surface,
		TranscriptPath: session.CompactionScan.Path,
		Model:          session.LastModel,
		AgentVersion:   session.AgentVersion,
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopExportTimeout)
	defer cancel()
	providers := emit.SetupOTel(ctx, sessionID, logger)
	if providers != nil {
		defer func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanupCancel()
			if err := providers.Shutdown(cleanupCtx); err != nil {
				logger.Printf("otel: shutdown: %v", err)
			}
		}()
	}
	client, err := buildClient(cfg, frag.Cwd, providers, logger)
	if err != nil {
		logger.Printf("sessionEnd: build client: %v", err)
		return nil, nil
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = client.Shutdown(cleanupCtx)
	}()
	keys, allSent := emitCompactions(ctx, client, plan.items, frag, session, cfg, envconfig.Getenv("USER_ID"), logger)
	if err := client.Flush(ctx); err != nil {
		logger.Printf("sessionEnd: agento11y flush: %v", err)
		return nil, nil
	}
	if providers != nil {
		if err := providers.ForceFlush(); err != nil {
			logger.Printf("sessionEnd: otel flush: %v", err)
		}
	}
	if !allSent {
		// As in Stop: the keys keep the ones that went out from going twice.
		return nil, keys
	}
	return plan.scan, keys
}
