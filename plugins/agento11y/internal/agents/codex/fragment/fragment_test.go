package fragment

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/codexlog"
	"github.com/stretchr/testify/require"
)

func TestDeliveryMarks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.Default()
	require.NoError(t, Save(&Fragment{SessionID: "s", TurnID: "t", PendingRetry: true, Tools: []ToolRecord{{ToolName: "shell"}}}))
	snapshot := LoadTolerant("s", "t", logger)
	require.False(t, snapshot.Tools[0].MetricsDelivered)
	require.NoError(t, Update("s", "t", logger, func(f *Fragment) bool { f.Tools = append(f.Tools, ToolRecord{ToolName: "shell"}); return true }))
	require.NoError(t, MarkToolsDelivered(snapshot, []int{0}, logger))
	got := LoadTolerant("s", "t", logger)
	require.True(t, got.Tools[0].MetricsDelivered)
	require.False(t, got.Tools[1].MetricsDelivered)
	require.NoError(t, Delete("s", "t"))
	require.NoError(t, MarkToolsDelivered(snapshot, []int{0}, logger))
	require.Nil(t, LoadTolerant("s", "t", logger))
	c := codexlog.Compaction{Line: 3}
	require.NoError(t, SaveSession(&Session{SessionID: "s", ReadyCompactions: []codexlog.Compaction{c}}))
	require.NoError(t, MarkCompactionsDelivered("s", map[string]bool{c.Key(): true, "gone": true}, logger))
	require.Equal(t, map[string]bool{c.Key(): true}, LoadSessionTolerant("s", logger).DeliveredCompactions)
}

func TestUpdateSaveLoadDelete(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(&bytes.Buffer{}, "", 0)
	if err := Update("sess", "turn", logger, func(f *Fragment) bool {
		f.Model = "gpt-5.5"
		return true
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got := LoadTolerant("sess", "turn", logger)
	if got == nil {
		t.Fatal("expected fragment")
	}
	if got.Model != "gpt-5.5" {
		t.Fatalf("Model = %q", got.Model)
	}
	if err := Delete("sess", "turn"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := LoadTolerant("sess", "turn", logger); got != nil {
		t.Fatalf("expected deleted fragment, got %+v", got)
	}
}

func TestUpdateSessionSaveLoad(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(&bytes.Buffer{}, "", 0)
	if err := UpdateSession("sess", logger, func(s *Session) bool {
		s.Model = "gpt-5.5"
		TouchSession(s, "2026-05-11T10:00:00Z")
		return true
	}); err != nil {
		t.Fatalf("UpdateSession: %v", err)
	}
	got := LoadSessionTolerant("sess", logger)
	if got == nil {
		t.Fatal("expected session")
	}
	if got.Model != "gpt-5.5" {
		t.Fatalf("Model = %q", got.Model)
	}
	if got.StartedAt == "" || got.LastEventAt == "" {
		t.Fatalf("timestamps not populated: %+v", got)
	}
}

func TestUpdateSubagentLinkSaveLoadDelete(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(&bytes.Buffer{}, "", 0)
	if err := UpdateSubagentLink("child", logger, func(link *SubagentLink) bool {
		link.ParentSessionID = "parent"
		link.AgentRole = "reviewer"
		return true
	}); err != nil {
		t.Fatalf("UpdateSubagentLink: %v", err)
	}
	got := LoadSubagentLinkTolerant("child", logger)
	if got == nil {
		t.Fatal("expected subagent link")
	}
	if got.ParentSessionID != "parent" || got.AgentRole != "reviewer" {
		t.Fatalf("unexpected link: %+v", got)
	}
	if err := DeleteSubagentLink("child"); err != nil {
		t.Fatalf("DeleteSubagentLink: %v", err)
	}
	if got := LoadSubagentLinkTolerant("child", logger); got != nil {
		t.Fatalf("expected deleted link, got %+v", got)
	}
}

func TestConcurrentUpdatesPreserveToolRecords(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(&bytes.Buffer{}, "", 0)
	const workers = 40

	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := Update("sess", "turn", logger, func(f *Fragment) bool {
				f.Tools = append(f.Tools, ToolRecord{ToolName: "Bash", ToolUseID: string(rune('a' + i))})
				return true
			}); err != nil {
				t.Errorf("Update(%d): %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	got := LoadTolerant("sess", "turn", logger)
	if got == nil {
		t.Fatal("expected fragment")
	}
	if len(got.Tools) != workers {
		t.Fatalf("tool records = %d, want %d", len(got.Tools), workers)
	}
}

func TestCleanupStaleRemovesOldFragmentsSessionsAndSubagentLinks(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	logger := log.New(&bytes.Buffer{}, "", 0)
	if err := Update("sess", "turn", logger, func(f *Fragment) bool {
		f.Model = "gpt-5.5"
		return true
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := UpdateSession("sess", logger, func(s *Session) bool {
		s.Model = "gpt-5.5"
		return true
	}); err != nil {
		t.Fatalf("UpdateSession: %v", err)
	}
	if err := UpdateSubagentLink("sess", logger, func(link *SubagentLink) bool {
		link.ParentSessionID = "parent"
		return true
	}); err != nil {
		t.Fatalf("UpdateSubagentLink: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, path := range []string{FragmentFilePath("sess", "turn"), SessionFilePath("sess"), SubagentLinkFilePath("sess")} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("chtimes %s: %v", path, err)
		}
	}

	CleanupStale(24*time.Hour, time.Now(), logger)

	for _, path := range []string{FragmentFilePath("sess", "turn"), SessionFilePath("sess"), SubagentLinkFilePath("sess")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected stale file removed: %s err=%v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(StateRoot(), "logs")); err == nil {
		t.Fatal("cleanup should not create or remove log directory")
	}
}

func TestSessionTitleRedactsBeforeCut(t *testing.T) {
	if got := SessionTitle("  run\nthe tests  "); got != "run the tests" {
		t.Fatalf("SessionTitle = %q, want collapsed prompt", got)
	}
	const secret = "glc_abcdefghijklmnopqrstuvwxyz0123456789" // trufflehog:ignore
	got := SessionTitle("prefix " + secret + " suffix")
	if strings.Contains(got, secret) || !strings.Contains(got, "[REDACTED:") {
		t.Fatalf("SessionTitle = %q, want the token redacted", got)
	}
	long := strings.Repeat("a", MaxTitleLen+40)
	got = SessionTitle(long)
	if len(got) > MaxTitleLen {
		t.Fatalf("SessionTitle length = %d, want at most %d", len(got), MaxTitleLen)
	}
	// A secret whose pattern would be split by the 100-byte cut must not leave
	// its prefix behind.
	split := strings.Repeat("b", 90) + " " + secret
	got = SessionTitle(split)
	if strings.Contains(got, "glc_") {
		t.Fatalf("SessionTitle = %q, want no secret prefix", got)
	}
	privateKey := "[REDACTED:private-key]"
	if got := SessionTitle(privateKey + "\nwhat is this?"); got != "[REDACTED:private-key] what is this?" {
		t.Fatalf("SessionTitle = %q, want the full private key redacted", got)
	}
}

func TestSessionTitleBoundsPrompt(t *testing.T) {
	// Collapsing this whole prompt would pull text past the redaction budget
	// into the title. Only the bounded prefix should contribute.
	prompt := "hello" + strings.Repeat(" ", titleRedactBytes) + "outside budget"
	if got := SessionTitle(prompt); got != "hello" {
		t.Fatalf("SessionTitle = %q, want hello", got)
	}
}
