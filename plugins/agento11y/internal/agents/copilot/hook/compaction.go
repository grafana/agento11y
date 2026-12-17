package hook

import (
	"context"
	"errors"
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
	// id is the compaction's generation id.
	id string
	// parentID is the compaction just before it when no turn started in
	// between, else the turn that was running when it started; blank when
	// neither is known.
	parentID string
	// rejected is set when the SDK refused the generation as invalid. It is
	// done, so it is not read again, but it never reached the backend.
	rejected bool
}

type compactionPlan struct {
	items []plannedCompaction
	// turnParentID is the compaction the stopping turn follows.
	turnParentID string
	// scan is where the next scan starts. Nil when nothing was read.
	scan *transcript.CompactionScan
}

// recordCompaction is emit.Record; tests replace it to make one export fail.
var recordCompaction = emit.Record

// liveScanOptions is transcript.LiveCompactionScanOptions; tests shrink its
// byte caps so small files stand for a long transcript.
var liveScanOptions = transcript.LiveCompactionScanOptions

// Stop exports one piece and can look ahead for its parent. At sessionEnd
// only the time budget limits how many pieces can be exported.
const (
	stopScanPieces       = 1
	sessionEndScanPieces = 0
	scanBudget           = 2 * time.Second
)

// planCompactions reads the transcript from where the last scan stopped,
// keeps the compactions not exported yet, and works out the parent edges:
// turn, then each compaction in turn, then the next turn. Copilot compacts in
// the background and no hook fires for it, so the transcript is the only
// evidence and the edges are found by time. current is nil when no turn is active.
//
// Every edge points back in time: a compaction's parent turn started no later
// than the compaction, the compaction before it completed earlier, and a
// turn's compaction completed before the turn started. With distinct ids no
// generation can become its own ancestor.
func planCompactions(path, sessionID string, session *fragment.Session, current *fragment.TurnMark, mode agento11y.ContentCaptureMode, pieces int, logger *log.Logger) compactionPlan {
	var plan compactionPlan
	// A resume can move the transcript. Use the latest hook's path when
	// available, and the carried cursor only when this life supplied none.
	path = firstNonEmpty(path, session.TranscriptPath)
	if path == "" && session.CompactionScan != nil {
		path = session.CompactionScan.Path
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
	if current != nil {
		marks = append(marks, *current)
	}
	// known holds the compactions a turn can follow: the last one exported
	// before this plan, then the ones read now.
	var known []compactionMark
	last := markOf(session.LastCompaction)
	if !last.at.IsZero() {
		known = append(known, last)
	}
	if path != "" {
		plan.scan = scanCompactions(path, session, mode, pieces, since, logger, func(c transcript.Compaction, preview bool) {
			completed := timeutil.ParseTimestamp(c.CompletedAt, time.Time{})
			id := mapper.CompactionGenerationID(sessionID, c)
			if !completed.IsZero() {
				known = append(known, compactionMark{id: id, at: completed})
			}
			if preview {
				return
			}
			started := compactionOpenedAt(c, completed)
			parent, parentStarted := parentTurnAt(marks, started)
			// Compactions in a row between the same two turns form a chain:
			// the one before completed after that turn started, and before
			// this one started.
			if last.id != "" && !started.IsZero() && !last.at.After(started) && last.at.Before(completed) &&
				(parent == "" || !last.at.Before(parentStarted)) {
				parent = last.id
			}
			plan.items = append(plan.items, plannedCompaction{compaction: c, id: id, parentID: parent})
			if completed.After(last.at) {
				last = compactionMark{id: id, at: completed}
			}
		})
	}
	if current != nil {
		plan.turnParentID = turnParent(marks, *current, known, since)
	}
	return plan
}

// Beyond the export budget, preview only the metadata. The stopping turn
// needs its parent now, even if a later hook will export that compaction.
// A preview never advances the saved cursor.
func scanCompactions(path string, session *fragment.Session, mode agento11y.ContentCaptureMode, pieces int, since time.Time, logger *log.Logger, visit func(transcript.Compaction, bool)) *transcript.CompactionScan {
	var scan transcript.CompactionScan
	if session.CompactionScan != nil {
		scan = *session.CompactionScan
	}
	opts := liveScanOptions(mode != agento11y.ContentCaptureModeMetadataOnly)
	opts.Deadline = time.Now().Add(scanBudget)
	resume := scan
	exported := make(map[string]bool, len(session.ExportedCompactions))
	for _, key := range session.ExportedCompactions {
		exported[key] = true
	}
	for i := 0; time.Now().Before(opts.Deadline); i++ {
		preview := pieces > 0 && i >= pieces
		if preview {
			opts.IncludeSummary = false
		}
		got, next, err := transcript.ScanCompactions(path, scan, opts)
		for _, c := range got {
			key := c.Key()
			if exported[key] {
				continue
			}
			exported[key] = true
			completed := timeutil.ParseTimestamp(c.CompletedAt, time.Time{})
			if !completed.IsZero() && completed.Before(since) {
				continue
			}
			visit(c, preview)
		}
		if err != nil {
			logger.Printf("read compactions: %v", err)
			break
		}
		if !preview {
			resume = next
		}
		if next.Offset-scan.Offset < opts.MaxBytes && next.Path == scan.Path && next.Offset >= scan.Offset {
			break
		}
		scan = next
	}
	return &resume
}

// turnParent returns the compaction the turn follows: the latest one that
// completed before the turn started and after the turn before it started.
// One that completed earlier was already there for the turn before, which is
// exported, so it is not given to a second turn. That also covers a scan that
// reads a compaction late, and one read again after its export failed. With
// no turn before, the session start is the lower bound; with neither, no
// order is known and the turn gets no parent.
func turnParent(marks []fragment.TurnMark, current fragment.TurnMark, known []compactionMark, since time.Time) string {
	start := timeutil.ParseTimestamp(current.StartedAt, time.Time{})
	if start.IsZero() {
		return ""
	}
	lower := since
	for _, m := range marks {
		if m.GenerationID == current.GenerationID {
			continue
		}
		started := timeutil.ParseTimestamp(m.StartedAt, time.Time{})
		if !started.IsZero() && started.Before(start) && started.After(lower) {
			lower = started
		}
	}
	if lower.IsZero() {
		return ""
	}
	var best compactionMark
	for _, k := range known {
		if k.at.Before(lower) || !k.at.Before(start) || k.at.Before(best.at) {
			continue
		}
		best = k
	}
	return best.id
}

type compactionMark struct {
	id string
	at time.Time
}

func markOf(m *fragment.CompactionMark) compactionMark {
	if m == nil {
		return compactionMark{}
	}
	return compactionMark{id: m.GenerationID, at: timeutil.ParseTimestamp(m.CompletedAt, time.Time{})}
}

// laterCompaction returns whichever of the saved last compaction and the
// ones just sent completed last.
func laterCompaction(saved *fragment.CompactionMark, sent []plannedCompaction) *fragment.CompactionMark {
	best, out := markOf(saved), saved
	for _, item := range sent {
		if item.rejected {
			continue
		}
		at := timeutil.ParseTimestamp(item.compaction.CompletedAt, time.Time{})
		if !at.IsZero() && at.After(best.at) {
			best = compactionMark{id: item.id, at: at}
			out = &fragment.CompactionMark{GenerationID: item.id, CompletedAt: item.compaction.CompletedAt}
		}
	}
	return out
}

// compactionOpenedAt is when the compaction began, for finding the turn it
// interrupted: the recorded compaction_start when the transcript has one.
// A background compaction can outlast its turn, and completion minus the
// summarizing call's duration can then fall in a later turn, so that
// estimate is only the fallback. A start after the completion is not
// trusted: the edges must keep pointing back in time.
func compactionOpenedAt(c transcript.Compaction, completed time.Time) time.Time {
	if opened := timeutil.ParseTimestamp(c.StartedAt, time.Time{}); !opened.IsZero() && (completed.IsZero() || !opened.After(completed)) {
		return opened
	}
	return mapper.CompactionStartedAt(c, completed)
}

// parentTurnAt returns the turn that had started most recently at t, and
// when it started.
func parentTurnAt(marks []fragment.TurnMark, t time.Time) (string, time.Time) {
	if t.IsZero() {
		return "", time.Time{}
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
	return best, bestTime
}

// rememberFinishedTurn records a turn once it has finished, before its export
// can fail: the turn ran whether or not it reached the backend, and Stop
// retries the export under the same id. A compaction that starts during it
// then follows it, not the turn before. It also keeps the model and version
// sessionEnd needs for a late compaction. A retried Stop adds no second mark.
func rememberFinishedTurn(s *fragment.Session, turn fragment.TurnMark, frag *fragment.Fragment) {
	if turn.GenerationID != "" && turn.StartedAt != "" && !slices.ContainsFunc(s.TurnMarks, func(m fragment.TurnMark) bool { return m.GenerationID == turn.GenerationID }) {
		s.TurnMarks = append(s.TurnMarks, turn)
		if len(s.TurnMarks) > fragment.MaxTurnMarks {
			// A background compaction can span many short turns. Retain
			// its opening turn until we have read its completion.
			drop := 0
			if scan := s.CompactionScan; scan != nil && scan.OpenedAt != "" {
				parent, _ := parentTurnAt(s.TurnMarks, timeutil.ParseTimestamp(scan.OpenedAt, time.Time{}))
				if parent == s.TurnMarks[0].GenerationID {
					drop = 1
				}
			}
			s.TurnMarks = slices.Delete(s.TurnMarks, drop, drop+1)
		}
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
func recordExport(s *fragment.Session, sent []plannedCompaction, scan *transcript.CompactionScan) {
	s.ExportedCompactions = append(s.ExportedCompactions, compactionKeys(sent)...)
	s.LastCompaction = laterCompaction(s.LastCompaction, sent)
	if scan != nil {
		s.CompactionScan = scan
	}
}

func compactionKeys(items []plannedCompaction) []string {
	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.compaction.Key())
	}
	return keys
}

// emitCompactions records one generation per planned compaction and returns
// the ones that are done: sent, or rejected by the SDK's validation, which
// fails the same way on every retry and would otherwise hold the scan cursor
// on it for good. allSent is false when any of them failed to enqueue for
// another reason, so a later Stop reads it again.
func emitCompactions(ctx context.Context, client *agento11y.Client, items []plannedCompaction, frag *fragment.Fragment, session *fragment.Session, cfg config.Config, userID string, logger *log.Logger) (done []plannedCompaction, allSent bool) {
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
			if errors.Is(err, agento11y.ErrValidationFailed) {
				item.rejected = true
				done = append(done, item)
				continue
			}
			allSent = false
			continue
		}
		logger.Printf("export compaction id=%s conversation=%s", cm.Generation.ID, cm.Generation.ConversationID)
		done = append(done, item)
	}
	return done, allSent
}

// carriedSession is what sessionEnd keeps of a session for a resume: its turn
// numbering, where the transcript scan stopped and what it exported. A resume
// (copilot --resume) writes to the same events.jsonl under the same session
// id; without the cursor its first Stops would spend their budget rereading
// the earlier life and miss the new compactions. StartedAt stays the first
// life's, so the resumed life still skips only what predates the plugin.
// NextTurnIndex stays too, so the resumed turns go on numbering instead of
// reusing the ids of the turns in TurnMarks: a compaction from the earlier
// life can have such a turn as its parent and the next turn as its child,
// and a reused id would make that turn its own ancestor. The numbering is
// kept even when no transcript was read: a reused id would also overwrite
// the earlier turn's generation. The rest of the state belongs to one life
// and is dropped, as before. Nil when the session has neither a scan nor a
// turn: the session state is then deleted.
//
// The stale-state cleanup still removes this file after a day idle, so a
// resume after that starts over as a new session would.
func carriedSession(s *fragment.Session, scan *transcript.CompactionScan, sent []plannedCompaction) *fragment.Session {
	if scan == nil {
		scan = s.CompactionScan
	}
	if scan != nil && scan.Path == "" {
		scan = nil
	}
	if scan == nil && s.NextTurnIndex <= 0 {
		return nil
	}
	return &fragment.Session{
		SessionID:           s.SessionID,
		StartedAt:           s.StartedAt,
		NextTurnIndex:       s.NextTurnIndex,
		ExportedCompactions: append(slices.Clone(s.ExportedCompactions), compactionKeys(sent)...),
		LastCompaction:      laterCompaction(s.LastCompaction, sent),
		TurnMarks:           s.TurnMarks,
		CompactionScan:      scan,
		LastModel:           s.LastModel,
		AgentVersion:        s.AgentVersion,
	}
}

// Copilot kills the sessionEnd hook after 10 seconds (launch.go,
// plugins/copilot/hooks.json). The compaction export at sessionEnd, from the
// scan to the last shutdown, ends within sessionEndBudget, and the export and
// flushes leave sessionEndCleanupReserve of it for the shutdowns. The rest of
// the 10 seconds is for saving the state. Vars so tests can shrink them.
var (
	sessionEndBudget         = 7 * time.Second
	sessionEndCleanupReserve = 2 * time.Second
)

// exportSessionEndCompactions exports the compactions written after the last
// Stop. Copilot compacts in the background, so one can complete after the
// session's last turn, when no Stop follows. It returns how far the
// transcript was read and the compactions it sent, for
// carriedSession. The scan is nil when an export failed: the compaction is
// not done then, and the resumed session reads it again from the old cursor.
// It completed after the carried StartedAt, so the resume does not skip it.
// What went out is saved as soon as the flush confirms it, so a hook killed
// during the shutdowns does not send it again after a resume.
//
// A session no Stop has scanned yet (a /compact before the first prompt) is
// read from the start of transcriptPath, the path sessionStart or sessionEnd
// reported; StartedAt keeps out what predates the session.
func exportSessionEndCompactions(p Payload, session *fragment.Session, cfg config.Config, logger *log.Logger) (*transcript.CompactionScan, []plannedCompaction) {
	deadline := time.Now().Add(sessionEndBudget)
	sessionID, transcriptPath := p.SessionID(), p.TranscriptPath()
	var current *fragment.TurnMark
	if session.ActiveTurnID != "" {
		if active := loadFragment(sessionID, session.ActiveTurnID, logger); active != nil {
			current = &fragment.TurnMark{GenerationID: mapper.GenerationID(sessionID, active.TurnID), StartedAt: active.StartedAt}
			transcriptPath = firstNonEmpty(transcriptPath, active.TranscriptPath)
		}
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
	plan := planCompactions(transcriptPath, sessionID, session, current, cfg.ContentCapture, sessionEndScanPieces, logger)
	if len(plan.items) == 0 {
		return plan.scan, nil
	}
	// An interrupted turn can be discarded on resume without an agentStop.
	// Keep its place in the timeline, but omit links to the missing generation.
	if current != nil {
		switch p.Reason() {
		case "abort", "timeout", "error", "user_exit":
			for i := range plan.items {
				if plan.items[i].parentID == current.GenerationID {
					plan.items[i].parentID = ""
				}
			}
		}
	}
	// Use the session fields without exporting an unfinished turn.
	frag := &fragment.Fragment{
		SessionID:      sessionID,
		Cwd:            session.Cwd,
		Source:         session.Source,
		Surface:        session.Surface,
		TranscriptPath: plan.scan.Path,
		Model:          session.LastModel,
		AgentVersion:   session.AgentVersion,
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline.Add(-sessionEndCleanupReserve))
	defer cancel()
	cleanupCtx, cleanupCancel := context.WithDeadline(context.Background(), deadline)
	defer cleanupCancel()
	providers := emit.SetupOTel(ctx, sessionID, logger)
	if providers != nil {
		defer func() {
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
	defer func() { _ = client.Shutdown(cleanupCtx) }()
	sent, allSent := emitCompactions(ctx, client, plan.items, frag, session, cfg, envconfig.Getenv("USER_ID"), logger)
	if err := client.Flush(ctx); err != nil {
		logger.Printf("sessionEnd: agento11y flush: %v", err)
		return nil, nil
	}
	scan := plan.scan
	if !allSent {
		// As in Stop: the keys keep the ones that went out from going twice.
		scan = nil
	}
	// Stop may still arrive. Save its parent before a newer compaction
	// replaces LastCompaction, leaving the rest of the turn intact.
	if current != nil && plan.turnParentID != "" {
		if err := fragment.Update(sessionID, session.ActiveTurnID, logger, func(f *fragment.Fragment) bool {
			f.CompactionParentID = plan.turnParentID
			return true
		}); err != nil {
			logger.Printf("sessionEnd: save turn parent: %v", err)
		}
	}
	if err := fragment.UpdateSession(sessionID, logger, func(s *fragment.Session) bool {
		recordExport(s, sent, scan)
		return true
	}); err != nil {
		logger.Printf("sessionEnd: save export state: %v", err)
	}
	if err := providers.ForceFlushContext(ctx); err != nil {
		logger.Printf("sessionEnd: otel flush: %v", err)
	}
	return scan, sent
}
