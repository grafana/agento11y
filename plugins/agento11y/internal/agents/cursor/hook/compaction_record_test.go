package hook

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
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
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var (
		mu     sync.Mutex
		stored = map[string]int{}
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/generations:export" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request struct {
			Generations []map[string]any `json:"generations"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		results := make([]map[string]any, 0, len(request.Generations))
		for _, g := range request.Generations {
			id, _ := g["id"].(string)
			stored[id]++
			results = append(results, map[string]any{"generation_id": id, "accepted": true})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer server.Close()
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	t.Setenv("SIGIL_PROTOCOL", "http")
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", "")

	var logs bytes.Buffer
	logger := log.New(&logs, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}

	// The record cannot be deleted right after the confirmed export, as when
	// another process has it open on Windows.
	removeFile = func(string) error { return errors.New("file in use") }
	PreCompact(Payload{HookEventName: "preCompact", ConversationID: "conv-acme", GenerationID: "gen-1", Model: "gpt-5", Trigger: "auto", Timestamp: "2026-11-09T08:00:00Z"}, cfg, logger)
	removeFile = os.Remove

	SessionEnd(Payload{HookEventName: "sessionEnd", ConversationID: "conv-acme", Timestamp: "2026-11-09T08:05:00Z"}, cfg, logger)

	mu.Lock()
	defer mu.Unlock()
	if len(stored) != 1 {
		t.Fatalf("stored = %v, want one compaction\nhook log:\n%s", stored, logs.String())
	}
	for id, n := range stored {
		if n != 1 {
			t.Errorf("compaction %s stored %d times, want once\nhook log:\n%s", id, n, logs.String())
		}
	}
	if left := fragment.CompactionFilePaths("conv-acme"); len(left) != 0 {
		t.Errorf("sweep left %v", left)
	}
}
