package agy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"path/filepath"
	"strings"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/filelock"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
	"github.com/grafana/agento11y/plugins/agento11y/internal/xdg"
)

type guardSource string

const (
	globalGuard    guardSource = "global"
	workspaceGuard guardSource = "workspace"
	// The second hook starts with the same event, either alongside the
	// first one or just after it finishes. A receipt pairs the two calls
	// once and expires quickly if only one scope was active.
	guardOverlapWindow      = 5 * time.Second
	guardReceiptLockTimeout = 100 * time.Millisecond
	guardReceiptPoll        = 20 * time.Millisecond
	// Guard hooks run for at most 30 seconds. A pending receipt expires
	// if its process is killed before it can finish.
	guardClaimWindow = 30 * time.Second
)

type guardReceipt struct {
	Source    guardSource
	Started   time.Time
	Completed time.Time
}

func (e hookEvent) identifiedGuardEvent() bool {
	if e.Conversation == "" {
		return false
	}
	if e.Event == "PreInvocation" {
		return e.InitialSteps != nil && *e.InitialSteps >= 0
	}
	return strings.TrimSpace(e.Tool.ID) != ""
}

// guardEvent stores a receipt by the full event digest. Sharding the
// receipt files bounds disk use. Their locks protect only local I/O.
type guardEvent struct {
	path string
	key  string
}

func guardEventFor(raw []byte) guardEvent {
	hash := sha256.Sum256(raw)
	key := hex.EncodeToString(hash[:])
	return guardEvent{
		path: filepath.Join(xdg.AppStateRoot(), "agy", "guard-overlap", key[:2]+".json"),
		key:  key,
	}
}

func guardOnce(ctx context.Context, source guardSource, raw []byte, logger *log.Logger, evaluate func() error) error {
	return guardEventFor(raw).evaluateOnce(ctx, source, logger, evaluate)
}

// evaluateOnce waits only for a matching event. A duplicate from the other
// scope consumes a completed receipt and leaves the original verdict in effect.
func (event guardEvent) evaluateOnce(ctx context.Context, source guardSource, logger *log.Logger, evaluate func() error) error {
	for {
		claim, duplicate, err := event.claim(ctx, source)
		switch {
		case err != nil:
			logger.Printf("agy: coordinate guard hooks: %v", err)
			return evaluate()
		case duplicate:
			return nil
		case !claim.IsZero():
			err := evaluate()
			// Finish the local bookkeeping even if the wait deadline elapsed
			// during evaluation. update still bounds its receipt lock wait.
			if finishErr := event.finish(context.WithoutCancel(ctx), claim, err == nil); finishErr != nil {
				logger.Printf("agy: finish guard receipt: %v", finishErr)
			}
			return err
		}

		select {
		case <-ctx.Done():
			return evaluate()
		case <-time.After(guardReceiptPoll):
		}
	}
}

// claim returns a zero time without a duplicate when this event is already
// in flight. A receipt from the same scope never stands in for a new check.
func (event guardEvent) claim(ctx context.Context, source guardSource) (started time.Time, duplicate bool, err error) {
	// Receipt writes are atomic. Checking for a pending event without the
	// lock lets its evaluator publish completion while duplicates poll.
	stored, _, _ := fragmentstore.ReadJSON[map[string]guardReceipt](event.path)
	if stored != nil {
		if pending, ok := (*stored)[event.key]; ok && pending.Completed.IsZero() && pending.live(time.Now()) {
			return time.Time{}, false, nil
		}
	}

	err = event.update(ctx, func(receipts map[string]guardReceipt) bool {
		if first, ok := receipts[event.key]; ok {
			if first.Completed.IsZero() {
				return false
			}
			if first.Source != source {
				delete(receipts, event.key)
				duplicate = true
				return true
			}
		}
		started = time.Now()
		receipts[event.key] = guardReceipt{Source: source, Started: started}
		return true
	})
	return started, duplicate, err
}

func (event guardEvent) finish(ctx context.Context, claim time.Time, evaluated bool) error {
	return event.update(ctx, func(receipts map[string]guardReceipt) bool {
		receipt, ok := receipts[event.key]
		if !ok || !receipt.Started.Equal(claim) {
			return false
		}
		if evaluated {
			receipt.Completed = time.Now()
			receipts[event.key] = receipt
		} else {
			// A failed evaluation or write to stdout can't suppress the
			// other hook.
			delete(receipts, event.key)
		}
		return true
	})
}

func (event guardEvent) update(ctx context.Context, change func(map[string]guardReceipt) bool) error {
	ctx, cancel := context.WithTimeout(ctx, guardReceiptLockTimeout)
	defer cancel()
	lock, err := filelock.AcquireContext(ctx, event.path+".lock")
	if err != nil {
		return err
	}
	defer lock.Release()

	stored, corrupt, err := fragmentstore.ReadJSON[map[string]guardReceipt](event.path)
	if err != nil && !corrupt {
		return err
	}
	receipts := make(map[string]guardReceipt)
	if stored != nil && *stored != nil {
		receipts = *stored
	}
	now := time.Now()
	for key, receipt := range receipts {
		if !receipt.live(now) {
			delete(receipts, key)
		}
	}
	if !change(receipts) {
		return nil
	}
	return fragmentstore.WriteJSON(event.path, receipts)
}

func (receipt guardReceipt) live(now time.Time) bool {
	if receipt.Source != globalGuard && receipt.Source != workspaceGuard {
		return false
	}
	since, window := receipt.Started, guardClaimWindow
	if !receipt.Completed.IsZero() {
		since, window = receipt.Completed, guardOverlapWindow
	}
	age := now.Sub(since)
	return age >= 0 && age < window
}
