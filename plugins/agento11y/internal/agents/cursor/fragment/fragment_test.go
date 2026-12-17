package fragment

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// withTempState points the package's state root at a fresh tempdir for one test.
func withTempState(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	return dir
}

func newTestLogger() *log.Logger {
	return log.New(&bytes.Buffer{}, "", 0)
}

func TestUpdate_AppliesMutation(t *testing.T) {
	withTempState(t)
	logger := newTestLogger()

	err := Update("conv", "gen1", logger, func(f *Fragment) bool {
		f.UserPrompt = "hello"
		Touch(f, "2026-04-28T00:00:00Z")
		return true
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	got := LoadTolerant("conv", "gen1", logger)
	if got == nil {
		t.Fatal("expected fragment, got nil")
	}
	if got.UserPrompt != "hello" {
		t.Errorf("UserPrompt = %q; want %q", got.UserPrompt, "hello")
	}
	if got.StartedAt != "2026-04-28T00:00:00Z" {
		t.Errorf("StartedAt = %q; want %q", got.StartedAt, "2026-04-28T00:00:00Z")
	}
}

func TestSave_CreatesPrivateConversationDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions only")
	}
	withTempState(t)
	logger := newTestLogger()

	if err := Update("conv", "gen1", logger, func(f *Fragment) bool { return true }); err != nil {
		t.Fatalf("Update: %v", err)
	}

	dirInfo, err := os.Stat(ConversationDir("conv"))
	if err != nil {
		t.Fatalf("stat conversation dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Errorf("conversation dir mode = %o; want 700", got)
	}

	fileInfo, err := os.Stat(FragmentFilePath("conv", "gen1"))
	if err != nil {
		t.Fatalf("stat fragment: %v", err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Errorf("fragment file mode = %o; want 600", got)
	}
}

func TestUpdate_MutatorReturnsFalseSkipsSave(t *testing.T) {
	withTempState(t)
	logger := newTestLogger()

	// First write so the file exists.
	err := Update("conv", "gen1", logger, func(f *Fragment) bool {
		f.ThinkingPresent = true
		return true
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	path := FragmentFilePath("conv", "gen1")
	stat1, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	// Sleep a tick so a rewrite would change mtime detectably.
	if err := os.Chtimes(path, stat1.ModTime().Add(-1), stat1.ModTime().Add(-1)); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	stat1, _ = os.Stat(path)

	// Mutator returns false — should not rewrite.
	err = Update("conv", "gen1", logger, func(f *Fragment) bool {
		// thinkingPresent already true — caller would skip save.
		if f.ThinkingPresent {
			return false
		}
		f.ThinkingPresent = true
		return true
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	stat2, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after: %v", err)
	}
	if !stat2.ModTime().Equal(stat1.ModTime()) {
		t.Errorf("file was rewritten: mtime %v -> %v", stat1.ModTime(), stat2.ModTime())
	}
}

func TestLoadTolerant(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T)
		want  bool // true means non-nil result expected
	}{
		{
			name: "corrupt fragment treated as missing",
			setup: func(t *testing.T) {
				path := FragmentFilePath("conv", "gen1")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(path, []byte("{not valid json"), 0o600); err != nil {
					t.Fatalf("write: %v", err)
				}
			},
		},
		{
			name:  "missing fragment returns nil",
			setup: func(t *testing.T) {},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withTempState(t)
			tc.setup(t)
			got := LoadTolerant("conv", "gen1", newTestLogger())
			if (got != nil) != tc.want {
				t.Errorf("got %+v; want non-nil=%v", got, tc.want)
			}
		})
	}
}

func TestUpdate_ReassertsIDs(t *testing.T) {
	withTempState(t)
	logger := newTestLogger()

	// Mutator (somehow) overwrites the IDs to point at a different generation.
	// The Update wrapper should defensively reassert the locked IDs so the save
	// still goes to the original key.
	err := Update("conv", "gen1", logger, func(f *Fragment) bool {
		f.ConversationID = "other-conv"
		f.GenerationID = "other-gen"
		f.UserPrompt = "x"
		return true
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	got := LoadTolerant("conv", "gen1", logger)
	if got == nil {
		t.Fatal("expected fragment at original key, got nil")
	}
	if got.UserPrompt != "x" {
		t.Errorf("UserPrompt = %q; want %q", got.UserPrompt, "x")
	}

	// And nothing should land at the would-be-target keys.
	if other := LoadTolerant("other-conv", "other-gen", logger); other != nil {
		t.Errorf("save should not have escaped the lock; got %+v", other)
	}
}

func TestListFragmentIDs(t *testing.T) {
	cases := []struct {
		name  string
		conv  string
		setup func(t *testing.T, logger *log.Logger)
		want  []string
	}{
		{
			name: "lists fragments and ignores non-fragment files",
			conv: "conv",
			setup: func(t *testing.T, logger *log.Logger) {
				for _, gid := range []string{"gen1", "gen2", "gen3"} {
					if err := Update("conv", gid, logger, func(f *Fragment) bool { return true }); err != nil {
						t.Fatalf("seed %s: %v", gid, err)
					}
				}
				// Drop a non-fragment file; must not show up.
				noisePath := filepath.Join(ConversationDir("conv"), "session.json")
				if err := os.WriteFile(noisePath, []byte("{}"), 0o600); err != nil {
					t.Fatalf("write noise: %v", err)
				}
			},
			want: []string{"gen1", "gen2", "gen3"},
		},
		{
			name:  "missing dir returns empty",
			conv:  "nonexistent",
			setup: func(t *testing.T, _ *log.Logger) {},
			want:  nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withTempState(t)
			logger := newTestLogger()
			tc.setup(t, logger)
			got := ListFragmentIDs(tc.conv, logger)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d ids; want %d (got=%v want=%v)", len(got), len(tc.want), got, tc.want)
			}
			sort.Strings(got)
			want := append([]string(nil), tc.want...)
			sort.Strings(want)
			for i := range got {
				if got[i] != want[i] {
					t.Errorf("id[%d] = %q; want %q", i, got[i], want[i])
				}
			}
			// Round-trip: every returned ID must load its fragment back.
			for _, id := range got {
				if f := LoadTolerant(tc.conv, id, logger); f == nil {
					t.Errorf("LoadTolerant(%q, %q) returned nil; ListFragmentIDs must return loadable ids", tc.conv, id)
				}
			}
		})
	}
}

func TestSaveSessionAndLoadSession(t *testing.T) {
	withTempState(t)
	logger := newTestLogger()

	err := SaveSession(Session{
		ConversationID: "conv",
		WorkspaceRoots: []string{"/ws"},
		UserEmail:      "alice@example.com",
		CursorVersion:  "1.0",
	})
	if err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	got := LoadSession("conv", logger)
	if got == nil {
		t.Fatal("expected session, got nil")
	}
	if got.UserEmail != "alice@example.com" {
		t.Errorf("UserEmail = %q; want %q", got.UserEmail, "alice@example.com")
	}
	if len(got.WorkspaceRoots) != 1 || got.WorkspaceRoots[0] != "/ws" {
		t.Errorf("WorkspaceRoots = %v; want [/ws]", got.WorkspaceRoots)
	}
}

func TestUpdateSession_PreservesExistingFields(t *testing.T) {
	withTempState(t)
	logger := newTestLogger()

	if err := SaveSession(Session{
		ConversationID: "conv",
		WorkspaceRoots: []string{"/ws"},
		UserEmail:      "alice@example.com",
		CursorVersion:  "1.0",
	}); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	if err := UpdateSession("conv", logger, func(s *Session) bool {
		s.ConversationTitle = "list go files"
		return true
	}); err != nil {
		t.Fatalf("UpdateSession: %v", err)
	}

	got := LoadSession("conv", logger)
	if got == nil {
		t.Fatal("expected session")
	}
	if got.ConversationTitle != "list go files" {
		t.Errorf("ConversationTitle = %q; want list go files", got.ConversationTitle)
	}
	if got.UserEmail != "alice@example.com" {
		t.Errorf("UserEmail = %q; want alice@example.com", got.UserEmail)
	}
	if len(got.WorkspaceRoots) != 1 || got.WorkspaceRoots[0] != "/ws" {
		t.Errorf("WorkspaceRoots = %v; want [/ws]", got.WorkspaceRoots)
	}
}

func TestDelete_Idempotent(t *testing.T) {
	withTempState(t)
	logger := newTestLogger()

	if err := Update("conv", "gen1", logger, func(f *Fragment) bool { return true }); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := Delete("conv", "gen1"); err != nil {
		t.Fatalf("first delete: %v", err)
	}
	// Deleting again must succeed — we want idempotent cleanup so concurrent
	// stop/sessionEnd retries don't error on each other.
	if err := Delete("conv", "gen1"); err != nil {
		t.Errorf("second delete should be idempotent; got %v", err)
	}
}

// A closed Cursor chat can be reopened without another sessionStart, so
// clearing a conversation at sessionEnd must keep its session file.
func TestRemoveFragments_KeepsSession(t *testing.T) {
	withTempState(t)
	logger := newTestLogger()

	if err := SaveSession(Session{ConversationID: "conv", UserEmail: "alice@example.com", ConversationTitle: "list go files"}); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	if err := Save(&Fragment{ConversationID: "conv", GenerationID: "gen1"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := Save(&Fragment{ConversationID: "conv", GenerationID: "bad"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := Quarantine("conv", "bad"); err != nil {
		t.Fatalf("Quarantine: %v", err)
	}

	if err := RemoveFragments("conv"); err != nil {
		t.Fatalf("RemoveFragments: %v", err)
	}

	entries, err := os.ReadDir(ConversationDir("conv"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 1 || names[0] != "session.json" {
		t.Errorf("conversation dir holds %v; want only session.json", names)
	}
	got := LoadSession("conv", logger)
	if got == nil || got.UserEmail != "alice@example.com" || got.ConversationTitle != "list go files" {
		t.Errorf("session = %+v; want it unchanged", got)
	}
	if err := RemoveFragments("missing"); err != nil {
		t.Errorf("RemoveFragments on a missing conversation: %v", err)
	}
}

func TestPruneIdleConversations(t *testing.T) {
	withTempState(t)
	now := time.Now()
	cutoff := now.Add(-IdleConversationAge)
	old := cutoff.Add(-time.Hour)

	seed := func(id string, withFragment bool, modTime time.Time) {
		t.Helper()
		if err := SaveSession(Session{ConversationID: id}); err != nil {
			t.Fatalf("SaveSession: %v", err)
		}
		if withFragment {
			if err := Save(&Fragment{ConversationID: id, GenerationID: "gen1"}); err != nil {
				t.Fatalf("Save: %v", err)
			}
		}
		if id == "pending-compaction" {
			// A compaction whose export failed waits for its own sessionEnd.
			if err := os.WriteFile(CompactionFilePath(id, "cursor-acme"), []byte(`{"ConversationID":"pending-compaction"}`), 0o600); err != nil {
				t.Fatalf("write compaction: %v", err)
			}
		}
		if err := os.Chtimes(ConversationDir(id), modTime, modTime); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
	}
	seed("idle", false, old)
	seed("recent", false, now)
	seed("stranded", true, old)
	seed("current", false, old)
	seed("pending-compaction", false, old)

	PruneIdleConversations(cutoff, "current", newTestLogger())

	for id, wantKept := range map[string]bool{
		"idle":     false,
		"recent":   true,
		"stranded": true,
		"current":  true,
		// A failed compaction export is retry state just like a fragment.
		"pending-compaction": true,
	} {
		_, err := os.Stat(ConversationDir(id))
		if kept := err == nil; kept != wantKept {
			t.Errorf("%s kept = %v; want %v (stat err %v)", id, kept, wantKept, err)
		}
	}
}

func TestSessionTitle(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "trims", in: "  fix the bug \n", want: "fix the bug"},
		{
			name: "cuts at 100 bytes and trims what the cut leaves",
			in:   strings.Repeat("a", 99) + " and then some",
			want: strings.Repeat("a", 99),
		},
		{name: "keeps a rune whole", in: strings.Repeat("a", 99) + "é", want: strings.Repeat("a", 99)},
		{
			// Regression: the cut ran before redaction, so a secret it split
			// no longer matched its pattern and its first part was kept.
			name: "redacts a secret before the cut splits it",
			in:   strings.Repeat("x", 70) + " ghp_" + strings.Repeat("A", 36) + " please",
			want: strings.Repeat("x", 70) + " [REDACTED:github-pat] please",
		},
		{
			name: "does not cut a redaction marker in half",
			in:   strings.Repeat("x", 85) + " ghp_" + strings.Repeat("A", 36) + " please",
			want: strings.Repeat("x", 85),
		},
		{
			name: "does not leave the start of a redaction marker",
			in:   strings.Repeat("x", 92) + " ghp_" + strings.Repeat("A", 36) + " please",
			want: strings.Repeat("x", 92),
		},
		{
			// Only the head is redacted; a secret near the start still is.
			name: "redacts the head of a large paste",
			in:   "token ghp_" + strings.Repeat("A", 36) + " " + strings.Repeat("y", 100<<10),
			want: "token [REDACTED:github-pat] " + strings.Repeat("y", 100-len("token [REDACTED:github-pat] ")),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SessionTitle(tt.in); got != tt.want {
				t.Errorf("SessionTitle() = %q, want %q", got, tt.want)
			}
		})
	}
}
