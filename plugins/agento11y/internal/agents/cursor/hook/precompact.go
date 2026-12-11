package hook

import (
	"context"
	"errors"
	"log"
	"os"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
	"github.com/grafana/agento11y/plugins/agento11y/internal/otel"
)

// PreCompact exports one generation for a Cursor context compaction, manual
// (/compact) or automatic.
//
// preCompact is the only signal Cursor sends: no hook follows the summary, so
// the generation goes out right away. It carries no summary and no usage
// because Cursor reports neither. The mapped inputs are saved first and
// removed once the export is confirmed, so a failed export is retried by the
// sessionEnd sweep instead of being lost. The saved inputs include the session
// as it was here, so the retry exports the same id, parent and model.
func PreCompact(p Payload, cfg config.Config, logger *log.Logger) {
	if p.ConversationID == "" {
		logger.Print("preCompact: missing conversation_id")
		return
	}

	protocol, transportErr := envconfig.ResolveGenerationTransport()
	if transportErr == nil && protocol == agento11y.GenerationExportProtocolHTTP && !config.HasCredentials() {
		logger.Print("preCompact: missing SIGIL_ENDPOINT/SIGIL_AUTH_TENANT_ID/SIGIL_AUTH_TOKEN — skipping emission")
		return
	}

	in := compactionInputs(p, fragment.LoadSession(p.ConversationID, logger), cfg)
	id := mapper.CompactionID(in)
	path := fragment.CompactionFilePath(p.ConversationID, id)
	if err := fragmentstore.WriteJSON(path, compactionRecord{CompactionInputs: in}); err != nil {
		// Without the saved copy a failed export is lost, but the export
		// itself can still work, so go on.
		logger.Printf("preCompact: save compaction gen=%s: %v", id, err)
	} else {
		// The compaction reaches the backend now or at the sweep, so the next
		// turn can point at it either way.
		markPendingCompaction(p.ConversationID, id, logger)
	}

	if transportErr != nil {
		logger.Printf("preCompact: generation transport gen=%s (preserving compaction for sessionEnd retry): %v", id, transportErr)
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

	client, err := buildClient(p, in.Session, cfg, providers, logger)
	if err != nil {
		logger.Printf("preCompact: build client gen=%s (preserving compaction for sessionEnd retry): %v", id, err)
		return
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_ = client.Shutdown(cleanupCtx)
	}()

	mapped := mapper.MapCompaction(in)
	// The recorder records the compaction's metrics when it ends, even when
	// the export then fails, so the saved record notes whether they arrived
	// and the sweep does not count them again.
	emitErr := emit.Record(ctx, client, mapped.Start, mapped.Generation, nil, nil)
	recorded := []recordedCompaction{{c: pendingCompaction{path: path, rec: compactionRecord{CompactionInputs: in}}, at: time.Now()}}
	if emitErr != nil {
		logger.Printf("preCompact: emit gen=%s (preserving compaction for sessionEnd retry): %v", id, emitErr)
		rememberDeliveredCompactionMetrics(providers, recorded, logger)
		return
	}
	if err := client.Flush(ctx); err != nil {
		logger.Printf("preCompact: flush gen=%s (preserving compaction for sessionEnd retry): %v", id, err)
		rememberDeliveredCompactionMetrics(providers, recorded, logger)
		return
	}
	if err := providers.ForceFlush(); err != nil {
		logger.Printf("preCompact: otel flush: %v", err)
	}
	if err := removeCompaction(path); err != nil {
		logger.Printf("preCompact: delete compaction gen=%s: %v", id, err)
	}
	logger.Printf("preCompact: emitted compaction gen=%s reason=%v", id, mapped.Generation.Metadata[mapper.MetaCompactionReason])
}

// markPendingCompaction makes the compaction the parent the next turn claims.
func markPendingCompaction(conversationID, id string, logger *log.Logger) {
	if err := fragment.UpdateSession(conversationID, logger, func(s *fragment.Session) bool {
		s.PendingCompactionID = id
		return true
	}); err != nil {
		logger.Printf("preCompact: save session: %v", err)
	}
}

// compactionRecord is what compaction-<id>.json holds: the inputs preCompact
// mapped, and whether an export that later failed already delivered the
// compaction's metrics, as Fragment.MetricsRecorded does for a turn.
type compactionRecord struct {
	mapper.CompactionInputs
	MetricsRecorded bool `json:"metricsRecorded,omitempty"`
}

// pendingCompaction is a compaction whose export was not confirmed, and the
// file it waits in.
type pendingCompaction struct {
	path string
	rec  compactionRecord
}

// recordedCompaction is a compaction a hook recorded, and when its recorder
// ended, which is when its metrics were recorded.
type recordedCompaction struct {
	c  pendingCompaction
	at time.Time
}

// rememberDeliveredCompactionMetrics notes on compactions kept for a retry
// that their metrics were delivered, by the rule rememberDeliveredMetrics
// applies to turns.
func rememberDeliveredCompactionMetrics(providers *otel.Providers, recorded []recordedCompaction, logger *log.Logger) {
	// Without OTel providers no metrics were recorded.
	if len(recorded) == 0 || providers == nil {
		return
	}
	_ = providers.FlushMetrics()
	deliveredAt := providers.MetricsDeliveredAt()
	for _, r := range recorded {
		if r.c.rec.MetricsRecorded || r.at.After(deliveredAt) {
			continue
		}
		rec := r.c.rec
		rec.MetricsRecorded = true
		if err := fragmentstore.WriteJSON(r.c.path, rec); err != nil {
			logger.Printf("save recorded compaction metrics gen=%s: %v", mapper.CompactionID(rec.CompactionInputs), err)
		}
	}
}

// loadPendingCompactions reads the compactions in a conversation whose export
// was not confirmed. An unreadable record is logged and removed: it holds only
// counts, and keeping it would make every later sweep fail on it again.
func loadPendingCompactions(conversationID string, logger *log.Logger) []pendingCompaction {
	var out []pendingCompaction
	for _, path := range fragment.CompactionFilePaths(conversationID) {
		rec, corrupt, err := fragmentstore.ReadJSON[compactionRecord](path)
		if err != nil || rec == nil || rec.ConversationID == "" {
			fragmentstore.LogLoadErr(logger, "compaction ", path, corrupt, err)
			if err := removeCompaction(path); err != nil {
				logger.Printf("sessionEnd: delete unreadable compaction: %v", err)
			}
			continue
		}
		out = append(out, pendingCompaction{path: path, rec: *rec})
	}
	return out
}

func removeCompaction(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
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
