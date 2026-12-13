package hook

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/timeutil"
)

// Stop maps the accumulated fragment to an agento11y Generation and emits it.
// On flush failure the fragment is preserved on disk (with the stop payload's
// status/error stamped onto it) so the sessionEnd sweeper can retry rather
// than silently drop the data.
func Stop(p Payload, cfg config.Config, logger *log.Logger) {
	if p.ConversationID == "" || p.GenerationID == "" {
		logger.Print("stop: missing conversation_id or generation_id")
		return
	}
	closeTurn(p.ConversationID, p.GenerationID, logger)

	protocol, transportErr := envconfig.ResolveGenerationTransport()
	if transportErr == nil && protocol == agento11y.GenerationExportProtocolHTTP && !config.HasCredentials() {
		logger.Print("stop: missing SIGIL_ENDPOINT/SIGIL_AUTH_TENANT_ID/SIGIL_AUTH_TOKEN — skipping emission")
		if err := fragment.Delete(p.ConversationID, p.GenerationID); err != nil {
			logger.Printf("stop: delete fragment: %v", err)
		}
		return
	}

	ts := p.ResolvedTimestamp()

	frag := fragment.LoadTolerant(p.ConversationID, p.GenerationID, logger)
	if frag == nil {
		// sessionEnd already swept this generation (or beforeSubmitPrompt
		// never ran). Don't fabricate an empty Generation — that would be a
		// contentless duplicate.
		logger.Printf("stop: no fragment for gen=%s (already swept) — skipping", p.GenerationID)
		return
	}

	fragment.Touch(frag, ts)
	applyStopModel(frag, p)
	// Stop's token counts reflect the full turn including cache + tool
	// rounds; prefer them over earlier afterAgentResponse counts.
	if p.InputTokens != nil || p.OutputTokens != nil ||
		p.CacheReadTokens != nil || p.CacheWriteTokens != nil {
		if frag.TokenUsage == nil {
			frag.TokenUsage = &fragment.TokenCounts{}
		}
		if p.InputTokens != nil {
			frag.TokenUsage.InputTokens = p.InputTokens
		}
		if p.OutputTokens != nil {
			frag.TokenUsage.OutputTokens = p.OutputTokens
		}
		if p.CacheReadTokens != nil {
			frag.TokenUsage.CacheReadTokens = p.CacheReadTokens
		}
		if p.CacheWriteTokens != nil {
			frag.TokenUsage.CacheWriteTokens = p.CacheWriteTokens
		}
	}

	// Persist stop's status/error before client construction so a build
	// failure (or anything else past this point) leaves sessionEnd enough
	// state to replay with the original status.
	frag.PendingStop = &fragment.PendingStop{
		Status: p.Status,
		Error:  stripJSONNull(p.Error),
	}
	claimCompactionParent(frag, true, logger)
	saved := true
	if err := saveFragment(frag); err != nil {
		saved = false
		logger.Printf("stop: save pending status: %v", err)
	} else {
		// The turn is finished and reaches the backend under this id now or
		// at the sessionEnd retry, so a compaction after it follows it either
		// way.
		rememberFinishedTurn(frag, logger)
	}

	if transportErr != nil {
		logger.Printf("stop: generation transport gen=%s (preserving fragment for sessionEnd retry): %v", p.GenerationID, transportErr)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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
		logger.Printf("stop: build client gen=%s (preserving fragment for sessionEnd retry): %v", p.GenerationID, err)
		return
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = client.Shutdown(cleanupCtx)
	}()

	mapped := mapper.MapFragment(mapper.Inputs{
		Fragment:            frag,
		Session:             session,
		Stop:                &mapper.StopInput{Status: p.Status, Error: frag.PendingStop.Error},
		ContentCapture:      cfg.ContentCapture,
		UserIDOverride:      cfg.UserIDOverride,
		SkipPromptRedaction: cfg.SkipPromptRedaction,
		AgentName:           cfg.Agent(),
		AgentVersion:        cfg.AgentVersion,
		Now:                 time.Now(),
	})

	// The recorder records the turn's metrics when it ends, even when the
	// export then fails, so a fragment kept for the sessionEnd retry notes
	// whether they arrived.
	emitErr := emitGeneration(ctx, client, frag, mapped, logger)
	recorded := []recordedFragment{{frag: frag, at: time.Now()}}
	if emitErr != nil {
		logger.Printf("stop: emit gen=%s (preserving fragment for sessionEnd retry): %v", p.GenerationID, emitErr)
		rememberDeliveredMetrics(providers, recorded, logger)
		return
	}

	if err := client.Flush(ctx); err != nil {
		logger.Printf("stop: flush gen=%s (preserving fragment for sessionEnd retry): %v", p.GenerationID, err)
		rememberDeliveredMetrics(providers, recorded, logger)
		return
	}

	if err := providers.ForceFlush(); err != nil {
		logger.Printf("stop: otel flush: %v", err)
	}

	if err := fragment.Delete(p.ConversationID, p.GenerationID); err != nil {
		logger.Printf("stop: delete fragment: %v", err)
	}
	if !saved {
		rememberFinishedTurn(frag, logger)
	}
	logger.Printf("stop: emitted gen=%s stopReason=%s", p.GenerationID, mapped.StopStatus)
}

// saveFragment is fragment.Save; tests replace it to make a save fail.
var saveFragment = fragment.Save

// claimCompactionParent sets the compaction this turn follows as its parent
// and returns its id, or "" when there is none. A compaction the turn claimed
// before, in a stop whose fragment save failed, is found again. Otherwise,
// when takePending is set, the turn claims the compaction no turn has
// claimed yet, if it belongs to it (see mayClaimCompaction): the claim moves
// it out of the session's pending slot in the same write, so no other turn
// can claim it whether or not the fragment is saved. The parent is kept on
// the fragment, so the export stop makes and a later sessionEnd retry carry
// the same edge.
func claimCompactionParent(frag *fragment.Fragment, takePending bool, logger *log.Logger) string {
	// Conversation-scoped tools reuse their ID across sweeps. Linking
	// that ID as a turn on both sides of compactions can close a cycle.
	if frag.GenerationID == frag.ConversationID || len(frag.ParentGenerationIDs) > 0 {
		return ""
	}
	claimed := ""
	err := fragment.UpdateSession(frag.ConversationID, logger, func(s *fragment.Session) bool {
		if claimed = s.ClaimedCompaction(frag.GenerationID); claimed != "" {
			return false
		}
		pc := s.PendingCompaction
		if !takePending || pc == nil || !mayClaimCompaction(frag, pc) {
			return false
		}
		claimed = pc.ID
		s.PendingCompaction = nil
		s.CompactionClaims = append(s.CompactionClaims, fragment.CompactionClaim{TurnID: frag.GenerationID, CompactionID: pc.ID})
		if over := len(s.CompactionClaims) - fragment.MaxCompactionClaims; over > 0 {
			s.CompactionClaims = slices.Delete(s.CompactionClaims, 0, over)
		}
		return true
	})
	if err != nil {
		logger.Printf("claim compaction gen=%s: %v", frag.GenerationID, err)
		return ""
	}
	if claimed != "" {
		frag.ParentGenerationIDs = []string{claimed}
	}
	return claimed
}

// mayClaimCompaction reports whether a turn may take a pending compaction as
// its parent. The turn the compaction's chain follows never may, as that
// would close a cycle. Otherwise the turn in progress when it happened may,
// and so may one that did not start before it. A turn that started earlier,
// such as a stop that arrives after the next turn was submitted, may not.
// When either time is unknown the turn may, as it always could before.
func mayClaimCompaction(frag *fragment.Fragment, pc *fragment.PendingCompaction) bool {
	if frag.GenerationID == pc.RootTurnID {
		return false
	}
	if frag.GenerationID == pc.OpenTurnID {
		return true
	}
	startedAt := timeutil.ParseTimestamp(frag.StartedAt, time.Time{})
	compactedAt := timeutil.ParseTimestamp(pc.At, time.Time{})
	return startedAt.IsZero() || compactedAt.IsZero() || !startedAt.Before(compactedAt)
}

// rememberFinishedTurn saves a finished turn as the conversation's latest,
// which the next compaction takes as its parent and, when its payload names no
// model, as its model. Stop calls it once the turn is saved for a retry or
// exported, and the sessionEnd sweep before it exports a stranded turn, so a
// turn waiting for a retry still counts. A turn the sweep exports late is
// older than one stop already finished and is skipped.
func rememberFinishedTurn(frag *fragment.Fragment, logger *log.Logger) {
	if frag.GenerationID == frag.ConversationID {
		return
	}
	at := timeutil.ParseTimestamp(frag.LastEventAt, time.Time{})
	err := fragment.UpdateSession(frag.ConversationID, logger, func(s *fragment.Session) bool {
		if last := timeutil.ParseTimestamp(s.LastTurnAt, time.Time{}); !last.IsZero() && at.Before(last) {
			return false
		}
		s.LastGenerationID = frag.GenerationID
		s.LastTurnAt = frag.LastEventAt
		if frag.Model != "" {
			s.LastModel = frag.Model
			s.LastProvider = frag.Provider
		}
		return true
	})
	if err != nil {
		logger.Printf("save session: %v", err)
	}
}

// stripJSONNull turns a literal JSON `null` into nil bytes so the mapper
// doesn't trip on `null` thinking it's a valid error.
func stripJSONNull(b json.RawMessage) []byte {
	if len(b) == 0 {
		return nil
	}
	if string(b) == "null" {
		return nil
	}
	return b
}
