package hook

import (
	"context"
	"log"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
)

// PreCompact exports one generation for a Cursor context compaction, manual
// (/compact) or automatic.
//
// preCompact is the only signal Cursor sends: no hook follows the summary, so
// the generation goes out right away instead of waiting in a fragment. It
// carries no summary and no usage because Cursor reports neither. A failed
// export is logged and dropped. Nothing of the conversation's content is
// lost with it, and keeping it for sessionEnd would mean a second retry path
// for a record that has only counts in it.
func PreCompact(p Payload, cfg config.Config, logger *log.Logger) {
	if p.ConversationID == "" {
		logger.Print("preCompact: missing conversation_id")
		return
	}

	protocol, err := envconfig.ResolveGenerationTransport()
	if err != nil {
		logger.Printf("preCompact: generation transport conv=%s: %v", p.ConversationID, err)
		return
	}
	if protocol == agento11y.GenerationExportProtocolHTTP && !config.HasCredentials() {
		logger.Print("preCompact: missing SIGIL_ENDPOINT/SIGIL_AUTH_TENANT_ID/SIGIL_AUTH_TOKEN — skipping emission")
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
		logger.Printf("preCompact: build client conv=%s: %v", p.ConversationID, err)
		return
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = client.Shutdown(cleanupCtx)
	}()

	mapped := mapper.MapCompaction(compactionInputs(p, session, cfg))
	if err := emit.Record(ctx, client, mapped.Start, mapped.Generation, nil, nil); err != nil {
		logger.Printf("preCompact: emit conv=%s: %v", p.ConversationID, err)
		return
	}
	if err := client.Flush(ctx); err != nil {
		logger.Printf("preCompact: flush conv=%s: %v", p.ConversationID, err)
		return
	}
	if err := providers.ForceFlush(); err != nil {
		logger.Printf("preCompact: otel flush: %v", err)
	}

	// Only an exported compaction becomes the next turn's parent, so the
	// graph never points at a generation the backend does not have.
	id := mapped.Generation.ID
	if err := fragment.UpdateSession(p.ConversationID, logger, func(s *fragment.Session) bool {
		s.PendingCompactionID = id
		return true
	}); err != nil {
		logger.Printf("preCompact: save session: %v", err)
	}
	logger.Printf("preCompact: emitted compaction gen=%s reason=%v", id, mapped.Generation.Metadata[mapper.MetaCompactionReason])
}

func compactionInputs(p Payload, session *fragment.Session, cfg config.Config) mapper.CompactionInputs {
	return mapper.CompactionInputs{
		ConversationID:      p.ConversationID,
		GenerationID:        turnGenerationID(p.GenerationID),
		Timestamp:           p.Timestamp,
		Trigger:             p.Trigger,
		ContextTokens:       p.ContextTokens,
		ContextUsagePercent: p.ContextUsagePercent,
		ContextWindowSize:   p.ContextWindowSize,
		MessageCount:        p.MessageCount,
		MessagesToCompact:   p.MessagesToCompact,
		Model:               resolvedModel(p),
		Provider:            p.Provider,
		WorkspaceRoots:      p.WorkspaceRoots,
		UserEmail:           p.UserEmail,
		CursorVersion:       p.CursorVersion,
		IsBackgroundAgent:   p.IsBackgroundAgent,
		Session:             session,
		ContentCapture:      cfg.ContentCapture,
		UserIDOverride:      cfg.UserIDOverride,
		AgentName:           cfg.Agent(),
		AgentVersion:        cfg.AgentVersion,
		Now:                 time.Now(),
	}
}
