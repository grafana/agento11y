package hook

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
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
	if err := fragment.Save(frag); err != nil {
		logger.Printf("stop: save pending status: %v", err)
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

	// The first turn stop exports after a compaction points at it.
	var parents []string
	if session != nil && session.PendingCompactionID != "" {
		parents = []string{session.PendingCompactionID}
	}

	mapped := mapper.MapFragment(mapper.Inputs{
		Fragment:            frag,
		Session:             session,
		Stop:                &mapper.StopInput{Status: p.Status, Error: frag.PendingStop.Error},
		ContentCapture:      cfg.ContentCapture,
		UserIDOverride:      cfg.UserIDOverride,
		SkipPromptRedaction: cfg.SkipPromptRedaction,
		AgentName:           cfg.Agent(),
		AgentVersion:        cfg.AgentVersion,
		ParentGenerationIDs: parents,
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
	rememberExportedTurn(frag, parents, logger)
	logger.Printf("stop: emitted gen=%s stopReason=%s", p.GenerationID, mapped.StopStatus)
}

// rememberExportedTurn saves the turn stop just exported, which a later
// compaction takes as its parent and, when its payload names no model, as its
// model. It also clears the compaction this turn pointed to, so only the first
// turn after a compaction links to it.
func rememberExportedTurn(frag *fragment.Fragment, parents []string, logger *log.Logger) {
	err := fragment.UpdateSession(frag.ConversationID, logger, func(s *fragment.Session) bool {
		s.LastGenerationID = frag.GenerationID
		if frag.Model != "" {
			s.LastModel = frag.Model
			s.LastProvider = frag.Provider
		}
		// A compaction that landed while this turn was exporting stays for
		// the next turn.
		if len(parents) > 0 && s.PendingCompactionID == parents[0] {
			s.PendingCompactionID = ""
		}
		return true
	})
	if err != nil {
		logger.Printf("stop: save session: %v", err)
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
