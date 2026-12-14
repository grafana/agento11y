package hook

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/mapper"
)

// A sweep may export and remove a record while preCompact still holds its
// result. Writing the metrics mark back would make the next sweep export the
// compaction again, so a removed record stays removed.
func TestMarkCompactionMetricsRecordedLeavesRemovedRecordGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compaction-x.json")
	c := pendingCompaction{path: path, rec: compactionRecord{CompactionInputs: mapper.CompactionInputs{ConversationID: "conv"}}}
	if err := markCompactionMetricsRecorded(c); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("mark recreated a removed record: %v", err)
	}

	if err := os.WriteFile(path, []byte(`{"ConversationID":"conv"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := markCompactionMetricsRecorded(c); err != nil {
		t.Fatal(err)
	}
	recs := loadPendingCompactions([]string{path}, nil)
	if len(recs) != 1 || !recs[0].rec.MetricsRecorded {
		t.Fatalf("mark not saved: %+v", recs)
	}
}

// A compaction preCompact exported and flushed is done, even when deleting
// its record then fails. The sweep must not export it a second time.
func TestConfirmedCompactionWithStuckRecordIsNotExportedAgain(t *testing.T) {
	h := newClaimHarness(t, "conv-acme")
	// The record cannot be deleted right after the confirmed export, as when
	// another process has it open on Windows.
	restore := swap(t, &removeFile, func(string) error { return errors.New("file in use") })
	h.compact("gen-1", "2026-11-09T08:00:00Z", 150000)
	restore()
	h.sessionEnd("2026-11-09T08:05:00Z")

	if parents, compaction := h.parents(); len(parents) != 1 || len(parents[compaction]) != 1 {
		t.Errorf("stored %v, want the compaction once\nhook log:\n%s", parents, h.logs.String())
	}
	if left := fragment.CompactionFilePaths("conv-acme"); len(left) != 0 {
		t.Errorf("sweep left %v", left)
	}
}
