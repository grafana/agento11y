package hook

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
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
// as it was here, so the retry exports the same id, parent and model. A
// payload Cursor delivers again for a compaction already handled is skipped.
func PreCompact(p Payload, cfg config.Config, logger *log.Logger) {
	if p.ConversationID == "" {
		logger.Print("preCompact: missing conversation_id")
		return
	}

	// The timestamp keeps two compactions in one turn apart in the id. Without
	// one, and without counts, two compactions would share an id and the
	// second would be skipped as a repeated delivery, so the hook's own clock
	// stands in. A repeated delivery without a timestamp then exports twice,
	// which loses less than dropping a compaction.
	if p.Timestamp == "" {
		p.Timestamp = p.ResolvedTimestamp()
	}

	protocol, transportErr := envconfig.ResolveGenerationTransport()
	if transportErr == nil && protocol == agento11y.GenerationExportProtocolHTTP && !config.HasCredentials() {
		logger.Print("preCompact: missing SIGIL_ENDPOINT/SIGIL_AUTH_TENANT_ID/SIGIL_AUTH_TOKEN — skipping emission")
		return
	}

	// The id comes from the payload alone.
	id := mapper.CompactionID(compactionInputs(p, nil, cfg))
	path := fragment.CompactionFilePath(p.ConversationID, id)
	// The record's lock is held from the save to the delete or the metrics
	// mark. A sweep in another hook takes the same lock, so it never exports
	// a compaction this hook is still exporting, and this hook never writes
	// back a record the sweep already exported and removed. A delivery of the
	// same payload waits for it too, and then finds it handled.
	locked := false
	err := fragmentstore.WithFileLock(path, func() error {
		locked = true
		session := fragment.LoadSession(p.ConversationID, logger)
		if session.HandledCompaction(id) {
			logger.Printf("preCompact: compaction gen=%s already handled, skipping the repeated delivery", id)
			return nil
		}
		exportCompaction(p, cfg, compactionInputs(p, session, cfg), path, transportErr, logger)
		return nil
	})
	if !locked {
		// Only a hook handling the same payload holds this lock, and it
		// exports the compaction.
		logger.Printf("preCompact: compaction gen=%s is held by another hook, leaving it: %v", id, err)
	}
}

// exportCompaction saves, exports and settles one compaction. The caller
// holds the record's lock.
func exportCompaction(p Payload, cfg config.Config, in mapper.CompactionInputs, path string, transportErr error, logger *log.Logger) {
	id := mapper.CompactionID(in)
	pending := pendingCompactionFor(in, p.ResolvedTimestamp())
	marked := false
	if err := saveRecord(path, compactionRecord{CompactionInputs: in}); err != nil {
		// Without the saved copy a failed export is lost, but the export
		// itself can still work, so go on and mark it once it is confirmed.
		logger.Printf("preCompact: save compaction gen=%s: %v", id, err)
	} else {
		// The compaction reaches the backend now or at the sweep, so the next
		// turn can point at it either way.
		markPendingCompaction(p.ConversationID, pending, logger)
		marked = true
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
	if !marked {
		markPendingCompaction(p.ConversationID, pending, logger)
	}
	if _, err := settleCompaction(recorded[0].c); err != nil {
		logger.Printf("preCompact: delete compaction gen=%s: %v", id, err)
	}
	logger.Printf("preCompact: emitted compaction gen=%s reason=%v", id, mapped.Generation.Metadata[mapper.MetaCompactionReason])
}

// pendingCompactionFor describes the compaction in for the session: its
// the turn its chain follows, which that turn must never claim, and the turn
// in progress when it happened.
func pendingCompactionFor(in mapper.CompactionInputs, at string) fragment.PendingCompaction {
	pc := fragment.PendingCompaction{ID: mapper.CompactionID(in), At: at, OpenTurnID: openTurnAtCompaction(in)}
	s := in.Session
	if s == nil {
		return pc
	}
	if prev := s.PendingCompaction; prev != nil {
		pc.RootTurnID = prev.RootTurnID
	} else {
		pc.RootTurnID = s.LastGenerationID
	}
	return pc
}

// openTurnAtCompaction is the turn in progress when the compaction happened:
// the one beforeSubmitPrompt opened. Cursor does not always give that prompt
// a generation_id, and then no turn is open in the session although one is
// running. The payload's generation_id names it when that turn has a
// fragment stop has not finished, as the turn's first hook with an id
// created it.
func openTurnAtCompaction(in mapper.CompactionInputs) string {
	if in.Session != nil && in.Session.OpenGenerationID != "" {
		return in.Session.OpenGenerationID
	}
	if in.GenerationID == "" {
		return ""
	}
	if frag := fragment.LoadTolerant(in.ConversationID, in.GenerationID, nil); frag != nil && frag.PendingStop == nil {
		return in.GenerationID
	}
	return ""
}

// markPendingCompaction makes the compaction the parent the next turn, or
// the next compaction, claims, and records it as handled.
func markPendingCompaction(conversationID string, pc fragment.PendingCompaction, logger *log.Logger) {
	if err := fragment.UpdateSession(conversationID, logger, func(s *fragment.Session) bool {
		s.PendingCompaction = &pc
		if !s.HandledCompaction(pc.ID) {
			s.HandledCompactions = append(s.HandledCompactions, pc.ID)
			if over := len(s.HandledCompactions) - fragment.MaxHandledCompactions; over > 0 {
				s.HandledCompactions = slices.Delete(s.HandledCompactions, 0, over)
			}
		}
		return true
	}); err != nil {
		logger.Printf("preCompact: save session: %v", err)
	}
}

// compactionRecord is what compaction-<id>.json holds: the inputs preCompact
// mapped, whether an export that later failed already delivered the
// compaction's metrics, as Fragment.MetricsRecorded does for a turn, and
// whether the export was confirmed but the record could not be deleted.
type compactionRecord struct {
	mapper.CompactionInputs
	MetricsRecorded bool `json:"metricsRecorded,omitempty"`
	Exported        bool `json:"exported,omitempty"`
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
// applies to turns. The caller holds each record's lock.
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
		if err := markCompactionMetricsRecorded(r.c); err != nil {
			logger.Printf("save recorded compaction metrics gen=%s: %v", mapper.CompactionID(r.c.rec.CompactionInputs), err)
		}
	}
}

// markCompactionMetricsRecorded sets the metrics mark on a saved compaction.
// The caller holds the record's lock.
func markCompactionMetricsRecorded(c pendingCompaction) error {
	return rewriteCompaction(c, func(rec *compactionRecord) { rec.MetricsRecorded = true })
}

// settleCompaction ends the record of a compaction whose export was
// confirmed. It marks the record exported before it deletes it, so a record
// the delete leaves behind is dropped by the next sweep instead of exported
// and counted again. confirmed reports that the record is gone or marked; err
// is what went wrong on the way. The caller holds the record's lock.
func settleCompaction(c pendingCompaction) (confirmed bool, err error) {
	markErr := rewriteCompaction(c, func(rec *compactionRecord) { rec.Exported = true })
	removeErr := removeCompaction(c.path)
	if removeErr == nil {
		return true, nil
	}
	return markErr == nil, errors.Join(markErr, removeErr)
}

// rewriteCompaction saves a saved compaction with set applied. A record that
// is gone was exported and removed, and writing it back would export the
// compaction again, so it is left gone. The caller holds the record's lock,
// which keeps the check and the write together.
func rewriteCompaction(c pendingCompaction, set func(rec *compactionRecord)) error {
	if _, err := os.Stat(c.path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	rec := c.rec
	set(&rec)
	return fragmentstore.WriteJSON(c.path, rec)
}

// withCompactionLocks runs fn holding the lock of every compaction record in
// paths it can take. held lists those; a record another hook holds past the
// lock timeout is left out and stays for a later sweep.
func withCompactionLocks(paths []string, logger *log.Logger, fn func(held []string)) {
	var step func(i int, held []string)
	step = func(i int, held []string) {
		if i == len(paths) {
			fn(held)
			return
		}
		locked := false
		err := fragmentstore.WithFileLock(paths[i], func() error {
			locked = true
			step(i+1, append(slices.Clip(held), paths[i]))
			return nil
		})
		if !locked {
			logger.Printf("sessionEnd: compaction %s is held by another hook, leaving it: %v", filepath.Base(paths[i]), err)
			step(i+1, held)
		}
	}
	step(0, nil)
}

// loadPendingCompactions reads the compactions in a conversation whose export
// was not confirmed. An unreadable record is logged and removed: it holds only
// counts, and keeping it would make every later sweep fail on it again. A
// record marked exported is removed too: its export was confirmed and only
// the delete failed.
func loadPendingCompactions(paths []string, logger *log.Logger) []pendingCompaction {
	var out []pendingCompaction
	for _, path := range paths {
		rec, corrupt, err := fragmentstore.ReadJSON[compactionRecord](path)
		if err == nil && rec == nil {
			// preCompact exported and removed it before the sweep got the lock.
			continue
		}
		if err != nil || rec.ConversationID == "" {
			fragmentstore.LogLoadErr(logger, "compaction ", path, corrupt, err)
			if err := removeCompaction(path); err != nil {
				logger.Printf("sessionEnd: delete unreadable compaction: %v", err)
			}
			continue
		}
		if rec.Exported {
			if err := removeCompaction(path); err != nil {
				logger.Printf("sessionEnd: delete exported compaction: %v", err)
			}
			continue
		}
		out = append(out, pendingCompaction{path: path, rec: *rec})
	}
	return out
}

// saveRecord saves a new compaction record; tests replace it to make the
// save fail.
var saveRecord = func(path string, rec compactionRecord) error { return fragmentstore.WriteJSON(path, rec) }

// removeFile is os.Remove; tests replace it to make a delete fail.
var removeFile = os.Remove

func removeCompaction(path string) error {
	if err := removeFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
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
