package hook

import (
	"context"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/timeutil"
)

// SessionEnd sweeps any stranded fragments left by crashed or aborted turns,
// emits each with `stopReason="aborted"` (or the pendingStop status saved by
// handleStop on flush failure), and any compaction whose preCompact export
// failed, then removes the conversation's fragments.
// The session file stays, because Cursor ends the session when the window or
// the chat closes and can reopen that chat later without another sessionStart.
//
// On any emission failure the fragments are preserved so a later sweep can
// retry rather than silently dropping the data.
func SessionEnd(p Payload, cfg config.Config, logger *log.Logger) {
	if p.ConversationID == "" {
		logger.Print("sessionEnd: missing conversation_id")
		return
	}

	protocol, err := envconfig.ResolveGenerationTransport()
	if err != nil {
		logger.Printf("sessionEnd: generation transport conv=%s (preserving conversation for retry): %v", p.ConversationID, err)
		return
	}

	// Every saved compaction stays locked until the sweep has exported and
	// removed it or marked its metrics, so it cannot race a preCompact that is
	// still exporting the same compaction.
	paths := fragment.CompactionFilePaths(p.ConversationID)
	withCompactionLocks(paths, logger, func(held []string) {
		sweepConversation(p, cfg, protocol, held, len(held) == len(paths), logger)
	})
}

// sweepConversation is SessionEnd's sweep. held lists the saved compactions
// whose locks it holds; allLocked is false when another hook held one, which
// stays for a later sweep.
func sweepConversation(p Payload, cfg config.Config, protocol agento11y.GenerationExportProtocol, held []string, allLocked bool, logger *log.Logger) {
	ids := fragment.ListFragmentIDs(p.ConversationID, logger)
	compactions := loadPendingCompactions(held, logger)

	if len(ids) == 0 && len(compactions) == 0 {
		if allLocked {
			finishConversation(p.ConversationID, logger)
		} else {
			// No turn is left, whatever the locked compactions do.
			clearOpenTurn(p.ConversationID, logger)
		}
		return
	}

	if protocol == agento11y.GenerationExportProtocolHTTP && !config.HasCredentials() {
		logger.Print("sessionEnd: missing credentials — dropping fragments without emission")
		dropped := make([]string, 0, len(compactions))
		for _, c := range compactions {
			if err := removeCompaction(c.path); err != nil {
				logger.Printf("sessionEnd: delete compaction: %v", err)
			}
			dropped = append(dropped, mapper.CompactionID(c.rec.CompactionInputs))
		}
		forgetPendingCompaction(p.ConversationID, dropped, logger)
		finishConversation(p.ConversationID, logger)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	providers := setupOTelIfConfigured(ctx, p.ConversationID, logger)
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = providers.Shutdown(cleanupCtx)
	}()

	session := fragment.LoadSession(p.ConversationID, logger)
	client, err := buildClient(p, session, cfg, providers, logger)
	if err != nil {
		logger.Printf("sessionEnd: build client conv=%s (preserving conversation for retry): %v", p.ConversationID, err)
		return
	}

	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = client.Shutdown(cleanupCtx)
	}()

	// A fragment whose metrics an earlier hook delivered goes through a client
	// without metrics, so a retried turn is counted once.
	var quiet *agento11y.Client
	defer func() {
		if quiet == nil {
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = quiet.Shutdown(cleanupCtx)
	}()
	quietClient := func() (*agento11y.Client, error) {
		if quiet == nil {
			var err error
			if quiet, err = buildClientWithoutMetrics(p, session, cfg, providers, logger); err != nil {
				return nil, err
			}
		}
		return quiet, nil
	}
	recorded := map[string]recordedFragment{}
	clientFor := func(generationID string, frag *fragment.Fragment) (*agento11y.Client, func(), error) {
		if !frag.MetricsRecorded {
			return client, func() { recorded[generationID] = recordedFragment{frag: frag, at: time.Now()} }, nil
		}
		q, err := quietClient()
		if err != nil {
			return nil, nil, err
		}
		return q, func() {}, nil
	}

	claimCompactionForStrandedTurn(p.ConversationID, ids, logger)

	allEmitted := allLocked
	// Compactions whose preCompact export failed go out with the inputs
	// preCompact saved, so they keep their id and parent, and through the
	// client without metrics when preCompact's metrics already arrived.
	var emittedCompactions []pendingCompaction
	recordedCompactions := map[string]recordedCompaction{}
	for _, c := range compactions {
		in := c.rec.CompactionInputs
		// The record keeps the mode preCompact saw. A retry never exports
		// more than the mode in force now allows.
		in.ContentCapture = stricterCapture(in.ContentCapture, cfg.ContentCapture)
		mapped := mapper.MapCompaction(in)
		target := client
		if c.rec.MetricsRecorded {
			q, err := quietClient()
			if err != nil {
				logger.Printf("sessionEnd: build client gen=%s: %v", mapped.Generation.ID, err)
				allEmitted = false
				continue
			}
			target = q
		}
		err := emit.Record(ctx, target, mapped.Start, mapped.Generation, nil, nil)
		if !c.rec.MetricsRecorded {
			recordedCompactions[c.path] = recordedCompaction{c: c, at: time.Now()}
		}
		if err != nil {
			logger.Printf("sessionEnd: emit compaction gen=%s: %v", mapped.Generation.ID, err)
			allEmitted = false
			continue
		}
		emittedCompactions = append(emittedCompactions, c)
	}
	// turnsDone tracks the turns alone. Once every one is exported and
	// removed, the open turn is closed even when a compaction stays for a
	// later sweep, so a late tool hook cannot bring an exported turn back.
	turnsDone := true
	var emittedIDs []string
	for _, gid := range ids {
		emitted, ok := emitOneStranded(ctx, clientFor, session, p.ConversationID, gid, cfg, logger)
		if !ok {
			allEmitted = false
			turnsDone = false
		}
		if emitted {
			emittedIDs = append(emittedIDs, gid)
		}
	}

	flushOK := true
	if err := client.Flush(ctx); err != nil {
		flushOK = false
		logger.Printf("sessionEnd: flush: %v", err)
	}
	if quiet != nil {
		if err := quiet.Flush(ctx); err != nil {
			flushOK = false
			logger.Printf("sessionEnd: flush: %v", err)
		}
	}
	if flushOK {
		for _, c := range emittedCompactions {
			confirmed, err := settleCompaction(c)
			if err != nil {
				logger.Printf("sessionEnd: delete compaction: %v", err)
				allEmitted = false
			}
			if confirmed {
				delete(recordedCompactions, c.path)
			}
		}
		for _, gid := range emittedIDs {
			if err := fragment.Delete(p.ConversationID, gid); err != nil {
				logger.Printf("sessionEnd: delete gen=%s: %v", gid, err)
				allEmitted = false
				turnsDone = false
				continue
			}
			delete(recorded, gid)
		}
	}
	// What is left was recorded but stays on disk for the next sessionEnd.
	rememberDeliveredMetrics(providers, slices.Collect(maps.Values(recorded)), logger)
	rememberDeliveredCompactionMetrics(providers, slices.Collect(maps.Values(recordedCompactions)), logger)

	if err := providers.ForceFlush(); err != nil {
		logger.Printf("sessionEnd: otel flush: %v", err)
	}

	if allEmitted && flushOK {
		finishConversation(p.ConversationID, logger)
	} else {
		if turnsDone && flushOK {
			clearOpenTurn(p.ConversationID, logger)
		}
		logger.Printf("sessionEnd: preserving conv=%s for retry (emitted=%v flushed=%v)",
			p.ConversationID, allEmitted, flushOK)
	}
}

// stricterCapture returns the capture mode of a and b that exports less.
// metadata_only, and a mode that is not set, win over everything; between the
// others, full_with_metadata_spans keeps content off spans and no_tool_content
// keeps tool content out, both of which full exports.
func stricterCapture(a, b agento11y.ContentCaptureMode) agento11y.ContentCaptureMode {
	rank := func(m agento11y.ContentCaptureMode) int {
		switch m {
		case agento11y.ContentCaptureModeFull:
			return 0
		case agento11y.ContentCaptureModeNoToolContent:
			return 1
		case agento11y.ContentCaptureModeFullWithMetadataSpans:
			return 2
		default:
			return 3
		}
	}
	if rank(a) >= rank(b) {
		if rank(a) == 3 {
			return agento11y.ContentCaptureModeMetadataOnly
		}
		return a
	}
	if rank(b) == 3 {
		return agento11y.ContentCaptureModeMetadataOnly
	}
	return b
}

// forgetPendingCompaction clears the pending compaction when it is one of
// dropped, compactions removed without an export, so no later turn points at
// a generation the backend never got.
func forgetPendingCompaction(conversationID string, dropped []string, logger *log.Logger) {
	if len(dropped) == 0 {
		return
	}
	err := fragment.UpdateSession(conversationID, logger, func(s *fragment.Session) bool {
		if s.PendingCompaction == nil || !slices.Contains(dropped, s.PendingCompaction.ID) {
			return false
		}
		s.PendingCompaction = nil
		return true
	})
	if err != nil {
		logger.Printf("sessionEnd: save session: %v", err)
	}
}

// claimCompactionForStrandedTurn gives the compaction no turn has claimed yet
// to a stranded turn that never reached stop, as stop would have: the turn in
// progress when it happened, else the earliest one started after it. A turn
// that may not take it, such as one an earlier failed sweep left behind, is
// passed over for the next. A turn whose stop claimed a compaction but could
// not save it gets that parent back. Parents are saved on the fragments
// before the sweep exports them, so a retried sweep carries the same edges.
func claimCompactionForStrandedTurn(conversationID string, ids []string, logger *log.Logger) {
	session := fragment.LoadSession(conversationID, logger)
	if session == nil || (session.PendingCompaction == nil && len(session.CompactionClaims) == 0) {
		return
	}
	openTurn := ""
	if session.PendingCompaction != nil {
		openTurn = session.PendingCompaction.OpenTurnID
	}
	var stranded []*fragment.Fragment
	for _, gid := range ids {
		frag := fragment.LoadTolerant(conversationID, gid, logger)
		if frag == nil || len(frag.ParentGenerationIDs) > 0 || isThoughtOnlyFragment(frag) {
			continue
		}
		stranded = append(stranded, frag)
	}
	slices.SortStableFunc(stranded, func(a, b *fragment.Fragment) int {
		if c := boolOrder(a.GenerationID == openTurn, b.GenerationID == openTurn); c != 0 {
			return c
		}
		return compareStart(a, b)
	})
	for _, frag := range stranded {
		// A turn stop saw decided its parent there and claims nothing new.
		if claimCompactionParent(frag, frag.PendingStop == nil, logger) == "" {
			continue
		}
		if err := fragment.Save(frag); err != nil {
			logger.Printf("sessionEnd: save compaction parent gen=%s: %v", frag.GenerationID, err)
		}
	}
}

// boolOrder sorts true before false.
func boolOrder(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	default:
		return 1
	}
}

// compareStart orders turns by start, those with no known start last.
func compareStart(a, b *fragment.Fragment) int {
	at := timeutil.ParseTimestamp(a.StartedAt, time.Time{})
	bt := timeutil.ParseTimestamp(b.StartedAt, time.Time{})
	if at.IsZero() || bt.IsZero() {
		return boolOrder(!at.IsZero(), !bt.IsZero())
	}
	return at.Compare(bt)
}

// Emitted fragments must remain on disk until the caller confirms the batch.
func emitOneStranded(
	ctx context.Context,
	clientFor func(generationID string, frag *fragment.Fragment) (client *agento11y.Client, recorded func(), err error),
	session *fragment.Session,
	conversationID, generationID string,
	cfg config.Config,
	logger *log.Logger,
) (emitted, ok bool) {
	frag := fragment.LoadTolerant(conversationID, generationID, logger)
	if frag == nil {
		// Tolerant loader already logged the failure. Quarantine the
		// unreadable file rather than unlinking it so the data can be
		// inspected later instead of vanishing.
		if err := fragment.Quarantine(conversationID, generationID); err != nil {
			logger.Printf("sessionEnd: quarantine gen=%s: %v", generationID, err)
		} else {
			logger.Printf("sessionEnd: quarantined unreadable gen=%s", generationID)
		}
		// Treat as successfully processed so the dir cleanup proceeds — the corrupt file
		// has been moved out of the sweep path.
		return false, true
	}

	// Thought-only leftovers come from older afterAgentThought handlers that
	// keyed fragments by Cursor's per-step generation_id. They carry no
	// prompt, tools, or assistant text — emitting them floods the dashboard
	// with model=unknown generations. Drop them instead of exporting.
	if isThoughtOnlyFragment(frag) {
		if err := fragment.Delete(conversationID, generationID); err != nil {
			logger.Printf("sessionEnd: delete thought-only gen=%s: %v", generationID, err)
		} else {
			logger.Printf("sessionEnd: dropped thought-only gen=%s", generationID)
		}
		return false, true
	}

	// Prefer the status that handleStop saw if it preserved the fragment on
	// a flush failure. Otherwise this is a truly stranded turn — default to
	// "aborted".
	stop := &mapper.StopInput{Status: "aborted"}
	if frag.PendingStop != nil {
		stop.Status = frag.PendingStop.Status
		stop.Error = frag.PendingStop.Error
	}

	mapped := mapper.MapFragment(mapper.Inputs{
		Fragment:            frag,
		Session:             session,
		Stop:                stop,
		ContentCapture:      cfg.ContentCapture,
		UserIDOverride:      cfg.UserIDOverride,
		SkipPromptRedaction: cfg.SkipPromptRedaction,
		AgentName:           cfg.Agent(),
		AgentVersion:        cfg.AgentVersion,
		Now:                 time.Now(),
	})

	// A stranded turn is finished and keeps its id through every retry, so it
	// counts as the conversation's latest turn just as one stop saw does.
	rememberFinishedTurn(frag, logger)

	client, recorded, err := clientFor(generationID, frag)
	if err != nil {
		logger.Printf("sessionEnd: build client gen=%s: %v", generationID, err)
		return false, false
	}
	// The recorder records metrics when it ends, even when it then fails.
	emitErr := emitGeneration(ctx, client, frag, mapped, logger)
	recorded()
	if emitErr != nil {
		logger.Printf("sessionEnd: emit gen=%s: %v", generationID, emitErr)
		return false, false
	}

	logger.Printf("sessionEnd: recorded gen=%s stopReason=%s", generationID, mapped.StopStatus)
	return true, true
}

// isThoughtOnlyFragment reports leftovers from the old afterAgentThought
// per-step generation_id bug: a file keyed by Cursor's suffixed step id
// (`<turn-uuid>-<n>-<xxxx>`) that holds no prompt, tools, assistant text,
// tokens, pending stop, or model.
//
// Bare turn-level generation IDs are never dropped here — even when
// metadata_only left only thinkingPresent on disk — so a real aborted turn
// still gets swept.
func isThoughtOnlyFragment(frag *fragment.Fragment) bool {
	if frag == nil {
		return false
	}
	// Only step-id orphans. Collapsed/new turns use the bare turn id.
	if turnGenerationID(frag.GenerationID) == frag.GenerationID {
		return false
	}
	if len(frag.Tools) > 0 ||
		len(frag.Assistant) > 0 ||
		strings.TrimSpace(frag.UserPrompt) != "" ||
		frag.PendingStop != nil ||
		frag.TokenUsage != nil ||
		frag.Model != "" ||
		frag.Provider != "" {
		return false
	}
	return true
}

// finishConversation removes the conversation's fragments, keeping its session
// for a reopened chat without its open turn, and prunes the conversations nobody has used for
// fragment.IdleConversationAge.
func finishConversation(conversationID string, logger *log.Logger) {
	clearOpenTurn(conversationID, logger)
	if err := fragment.RemoveFragments(conversationID); err != nil {
		logger.Printf("sessionEnd: cleanup conv=%s: %v", conversationID, err)
	} else {
		logger.Printf("sessionEnd: cleaned conv=%s", conversationID)
	}
	fragment.PruneIdleConversations(time.Now().Add(-fragment.IdleConversationAge), conversationID, logger)
}
