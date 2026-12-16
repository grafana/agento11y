package history

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// gapNow is two days after the sessions writeClaudeSession writes, so they sit
// inside the default window and are no longer active.
var gapNow = time.Date(2026, 1, 12, 12, 0, 0, 0, time.UTC)

// writeGapSession writes a two-turn Claude session last written at
// 2026-01-10T12:01:10Z, as writeClaudeSession's last line says.
func writeGapSession(t *testing.T, root, sessionID string) string {
	t.Helper()
	path := writeClaudeSession(t, root, "-work-repo", sessionID)
	setModTime(t, path, time.Date(2026, 1, 10, 12, 1, 10, 0, time.UTC))
	return path
}

func findClaudeGaps(t *testing.T, root string, captured ...string) GapReport {
	t.Helper()
	held := map[string]bool{}
	for _, id := range captured {
		held[id] = true
	}
	report, err := FindGaps(context.Background(), GapOptions{
		Agents:   []AgentID{AgentClaudeCode},
		Now:      func() time.Time { return gapNow },
		Captured: func(id string) bool { return held[id] },
		Roots:    map[AgentID][]string{AgentClaudeCode: {root}},
	})
	if err != nil {
		t.Fatalf("FindGaps: %v", err)
	}
	return report
}

func TestFindGapsFlagsARecentSessionTheStoreNeverCaptured(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	writeGapSession(t, root, "sess-missed")
	writeGapSession(t, root, "sess-live")

	report := findClaudeGaps(t, root, "sess-live")

	if want := gapNow.Add(-DefaultGapWindow); !report.Since.Equal(want) {
		t.Errorf("Since = %s, want %s", report.Since, want)
	}
	if len(report.Gaps) != 1 {
		t.Fatalf("Gaps = %+v, want one agent", report.Gaps)
	}
	gap := report.Gaps[0]
	if gap.Agent != AgentClaudeCode || gap.Sessions != 1 {
		t.Errorf("gap = %+v, want one claude-code session", gap)
	}
	if want := time.Date(2026, 1, 10, 12, 1, 10, 0, time.UTC); !gap.Newest.Equal(want) {
		t.Errorf("Newest = %s, want %s", gap.Newest, want)
	}
}

func TestFindGapsReportsNothingWhenEverySessionWasCaptured(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	writeGapSession(t, root, "sess-a")
	writeGapSession(t, root, "sess-b")

	if report := findClaudeGaps(t, root, "sess-a", "sess-b"); len(report.Gaps) != 0 {
		t.Errorf("Gaps = %+v, want none", report.Gaps)
	}
}

// An old session is outside the window whatever the store holds: it says
// nothing about whether capture works now, and its file is never previewed.
func TestFindGapsIgnoresSessionsOutsideTheWindow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	path := writeGapSession(t, root, "sess-old")

	report, err := FindGaps(context.Background(), GapOptions{
		Agents: []AgentID{AgentClaudeCode},
		Now:    func() time.Time { return gapNow.Add(30 * 24 * time.Hour) },
		Roots:  map[AgentID][]string{AgentClaudeCode: {root}},
	})
	if err != nil {
		t.Fatalf("FindGaps: %v", err)
	}
	if len(report.Gaps) != 0 {
		t.Errorf("Gaps = %+v, want none for %s", report.Gaps, filepath.Base(path))
	}
}

// A file written within the window can still hold a session that ended
// before it, for instance after a copy. The session's own activity decides.
func TestFindGapsUsesSessionActivityNotOnlyTheFileTime(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	path := writeGapSession(t, root, "sess-copied")
	setModTime(t, path, gapNow.Add(-time.Hour))

	report, err := FindGaps(context.Background(), GapOptions{
		Agents: []AgentID{AgentClaudeCode},
		Since:  time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC),
		Now:    func() time.Time { return gapNow },
		Roots:  map[AgentID][]string{AgentClaudeCode: {root}},
	})
	if err != nil {
		t.Fatalf("FindGaps: %v", err)
	}
	if len(report.Gaps) != 0 {
		t.Errorf("Gaps = %+v, want none: the session ended before Since", report.Gaps)
	}
}

// A session an agent is still writing may not have reached the store yet.
func TestFindGapsSkipsActiveSessions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	path := writeGapSession(t, root, "sess-active")
	setModTime(t, path, gapNow.Add(-time.Minute))

	if report := findClaudeGaps(t, root); len(report.Gaps) != 0 {
		t.Errorf("Gaps = %+v, want none for an active session", report.Gaps)
	}
}

// Declining the import offer declines the history before it, so a session
// that ended before the decision is not a capture failure.
func TestFindGapsStartsAfterADeclinedOffer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	writeGapSession(t, root, "sess-declined")
	if err := MarkPrompt(AgentClaudeCode, PromptSkipped); err != nil {
		t.Fatalf("MarkPrompt: %v", err)
	}

	report, err := FindGaps(context.Background(), GapOptions{
		Agents: []AgentID{AgentClaudeCode},
		// MarkPrompt stamps the wall clock, so the session must end before it.
		Now:   func() time.Time { return time.Now().Add(time.Hour) },
		Since: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Roots: map[AgentID][]string{AgentClaudeCode: {root}},
	})
	if err != nil {
		t.Fatalf("FindGaps: %v", err)
	}
	if len(report.Gaps) != 0 {
		t.Errorf("Gaps = %+v, want none before the declined offer", report.Gaps)
	}
}

func TestSessionCapturedChecksEveryConversationATurnCanLandIn(t *testing.T) {
	sess := SessionPreview{Agent: AgentCodex, SessionID: "child", ParentSessionID: "parent", SourcePath: "/s/child.jsonl"}
	collided := "histconv-" + hashFields(AgentCodex.stableKey(), "child", "/s/child.jsonl")[:24]
	for _, tc := range []struct {
		name string
		held string
		want bool
	}{
		{name: "own conversation", held: "child", want: true},
		{name: "parent conversation", held: "parent", want: true},
		{name: "collision-scoped import", held: collided, want: true},
		{name: "none", held: "other", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sessionCaptured(sess, func(id string) bool { return id == tc.held })
			if got != tc.want {
				t.Errorf("sessionCaptured = %t, want %t", got, tc.want)
			}
		})
	}
	if !sessionCaptured(SessionPreview{Agent: AgentCodex}, func(string) bool { return false }) {
		t.Error("an unidentified session has no conversation to look up and must not count as missed")
	}
}

func TestFilterCapturedSkipsSessionsTheStoreHolds(t *testing.T) {
	filter := Filter{Captured: func(id string) bool { return id == "live" }}
	selected, skipped := filter.SelectSessions([]SessionPreview{
		{SessionID: "live"},
		{SessionID: "missed"},
	})
	if got := sessionIDs(selected); len(got) != 1 || got[0] != "missed" {
		t.Errorf("selected = %v, want [missed]", got)
	}
	if len(skipped) != 1 || skipped[0].Reason != SkipCaptured || skipped[0].Session.SessionID != "live" {
		t.Errorf("skipped = %+v, want live skipped as captured", skipped)
	}
}

func TestDiscoverModifiedSinceSkipsOlderFiles(t *testing.T) {
	root := t.TempDir()
	old := writeFile(t, filepath.Join(root, "old.jsonl"), "x")
	recent := writeFile(t, filepath.Join(root, "recent.jsonl"), "x")
	setModTime(t, old, gapNow.Add(-10*24*time.Hour))
	setModTime(t, recent, gapNow.Add(-24*time.Hour))
	// Preview runs on several workers.
	var mu sync.Mutex
	previewed := map[string]bool{}
	imp := &stubImporter{
		roots: []string{root},
		preview: func(_ context.Context, path string) (SessionPreview, bool, error) {
			mu.Lock()
			defer mu.Unlock()
			previewed[filepath.Base(path)] = true
			return SessionPreview{SessionID: filepath.Base(path)}, true, nil
		},
	}

	d, err := Discover(context.Background(), "stub", imp, DiscoverOptions{
		Now:           func() time.Time { return gapNow },
		ModifiedSince: gapNow.Add(-7 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if got := sessionIDs(d.Sessions); len(got) != 1 || got[0] != "recent.jsonl" {
		t.Errorf("sessions = %v, want [recent.jsonl]", got)
	}
	if previewed["old.jsonl"] {
		t.Error("a file last written before ModifiedSince was previewed")
	}
}
