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
	guardOverlapWindow = 5 * time.Second
)

type guardReceipt struct {
	Source    guardSource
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

// guardOnce pairs identical guard events delivered to different hook scopes.
// A receipt records successful delivery of a verdict, including an empty
// response on allow. The second hook leaves that verdict in effect. The
// locks and receipts are sharded by event to avoid making a conversation's
// parallel tools wait on each other, and contain no prompt or tool content.
func guardOnce(ctx context.Context, source guardSource, raw []byte, logger *log.Logger, evaluate func() error) error {
	hash := sha256.Sum256(raw)
	key := hex.EncodeToString(hash[:])
	path := filepath.Join(xdg.AppStateRoot(), "agy", "guard-overlap", key[:2]+".json")
	lock, err := filelock.AcquireContext(ctx, path+".lock")
	if err != nil {
		logger.Printf("agy: coordinate guard hooks: %v", err)
		return evaluate()
	}
	defer lock.Release()

	receipts, _, err := fragmentstore.ReadJSON[map[string]guardReceipt](path)
	if err != nil {
		logger.Printf("agy: read guard receipts: %v", err)
	}
	recent := make(map[string]guardReceipt)
	if receipts != nil {
		for event, receipt := range *receipts {
			if age := time.Since(receipt.Completed); age >= 0 && age < guardOverlapWindow {
				recent[event] = receipt
			}
		}
	}
	if first, ok := recent[key]; ok {
		delete(recent, key)
		if err := fragmentstore.WriteJSON(path, recent); err != nil {
			logger.Printf("agy: consume guard receipt: %v", err)
		} else if (first.Source == globalGuard || first.Source == workspaceGuard) && first.Source != source {
			return nil
		}
	}

	// A failed evaluation or write to stdout can't suppress the other hook.
	if err := evaluate(); err != nil {
		return err
	}
	recent[key] = guardReceipt{Source: source, Completed: time.Now()}
	if err := fragmentstore.WriteJSON(path, recent); err != nil {
		logger.Printf("agy: write guard receipt: %v", err)
	}
	return nil
}
