package hook

import (
	"os"
	"path/filepath"
	"testing"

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
