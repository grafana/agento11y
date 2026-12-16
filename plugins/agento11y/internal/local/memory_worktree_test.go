package local

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func checkMemoryWorktree(t *testing.T, dir, wantRoot, wantCommon string) {
	t.Helper()
	root, common := memoryWorktree(dir)
	require.Equal(t, wantRoot, root, "root for %q", dir)
	require.Equal(t, wantCommon, common, "common directory for %q", dir)
}

func writeMemoryGitFile(t *testing.T, name, text string) {
	t.Helper()
	require.NoError(t, os.WriteFile(name, []byte(text), 0o600))
}

// Nest the second checkout inside the first so that a broken link also tests
// whether discovery skips past it to a valid parent repository.
func memoryWorktreeFixture(t *testing.T) (main, linked, entry string) {
	t.Helper()
	main, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	linked = filepath.Join(main, "topic checkout")
	common := filepath.Join(main, ".git")
	entry = filepath.Join(common, "worktrees", "topic")
	for _, dir := range []string{entry, filepath.Join(common, "refs"), filepath.Join(common, "objects"), filepath.Join(linked, "pkg")} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	marker := filepath.Join(linked, ".git")
	writeMemoryGitFile(t, filepath.Join(common, "HEAD"), "ref: refs/heads/main\n")
	writeMemoryGitFile(t, marker, "gitdir: "+entry+"\n")
	writeMemoryGitFile(t, filepath.Join(entry, "HEAD"), strings.Repeat("a", 40)+"\n")
	writeMemoryGitFile(t, filepath.Join(entry, "commondir"), "../..\n")
	writeMemoryGitFile(t, filepath.Join(entry, "gitdir"), marker+"\n")
	return main, linked, entry
}

func TestMemoryWorktreeDiscovery(t *testing.T) {
	main, linked, entry := memoryWorktreeFixture(t)
	common := filepath.Join(main, ".git")
	checkMemoryWorktree(t, main, main, common)
	checkMemoryWorktree(t, linked, linked, common)
	checkMemoryWorktree(t, filepath.Join(linked, "pkg"), linked, common)
	checkMemoryWorktree(t, entry, "", "")
	checkMemoryWorktree(t, filepath.Join(linked, "missing"), "", "")
	checkMemoryWorktree(t, ".", "", "")

	writeMemoryGitFile(t, filepath.Join(linked, ".git"), "gitdir: ../.git/worktrees/topic\r\n")
	writeMemoryGitFile(t, filepath.Join(entry, "gitdir"), "../../../topic checkout/.git\n")
	writeMemoryGitFile(t, filepath.Join(entry, "commondir"), common)
	checkMemoryWorktree(t, linked, linked, common)
}

func TestMemoryWorktreeNestedRepository(t *testing.T) {
	main, _, _ := memoryWorktreeFixture(t)
	nested := filepath.Join(main, "vendor", "other")
	marker := filepath.Join(nested, ".git")
	require.NoError(t, os.MkdirAll(nested, 0o700))
	checkMemoryWorktree(t, nested, main, filepath.Join(main, ".git"))
	require.NoError(t, os.Mkdir(marker, 0o700))
	checkMemoryWorktree(t, nested, "", "")
	require.NoError(t, os.Mkdir(filepath.Join(marker, "objects"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(marker, "refs"), 0o700))
	writeMemoryGitFile(t, filepath.Join(marker, "HEAD"), "ref: refs/heads/main\n")
	checkMemoryWorktree(t, nested, nested, marker)
	bare := filepath.Join(nested, "bare.git")
	require.NoError(t, os.Rename(marker, bare))
	checkMemoryWorktree(t, bare, "", "")
}

func TestMemoryWorktreeRejectsForgedLinks(t *testing.T) {
	main, linked, entry := memoryWorktreeFixture(t)
	other, impostor, _ := memoryWorktreeFixture(t)
	marker := filepath.Join(linked, ".git")
	writeMemoryGitFile(t, filepath.Join(impostor, ".git"), "gitdir: "+entry+"\n")
	checkMemoryWorktree(t, impostor, "", "")

	// A local pair of matching pointers cannot grant access to another repo.
	writeMemoryGitFile(t, filepath.Join(entry, "commondir"), filepath.Join(other, ".git")+"\n")
	checkMemoryWorktree(t, linked, "", "")

	writeMemoryGitFile(t, filepath.Join(entry, "commondir"), "../..\n")
	require.NoError(t, os.Rename(filepath.Dir(entry), filepath.Join(main, ".git", "modules")))
	writeMemoryGitFile(t, marker, "gitdir: ../.git/modules/topic\n")
	checkMemoryWorktree(t, linked, "", "")
}

func TestMemoryWorktreeRejectsBrokenMetadata(t *testing.T) {
	for _, tc := range []struct{ name, path, text string }{
		{"missing prefix", "topic checkout/.git", "../.git/worktrees/topic\n"},
		{"multiple lines", "topic checkout/.git", "gitdir: ../.git/worktrees/topic\n\n"},
		{"stale entry", "topic checkout/.git", "gitdir: ../.git/worktrees/missing\n"},
		{"oversized file", ".git/HEAD", "ref: refs/heads/" + strings.Repeat("a", 8192)},
		{"stale backpointer", ".git/worktrees/topic/gitdir", "../../../old/.git\n"},
		{"embedded NUL", ".git/worktrees/topic/commondir", "../..\x00elsewhere"},
		{"empty commondir", ".git/worktrees/topic/commondir", ""},
		{"stray carriage return", ".git/worktrees/topic/commondir", "../..\r"},
		{"redirected common directory", ".git/commondir", "..\n"},
		{"invalid HEAD", ".git/HEAD", "not a repository\n"},
		{"empty worktree HEAD", ".git/worktrees/topic/HEAD", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			main, linked, _ := memoryWorktreeFixture(t)
			writeMemoryGitFile(t, filepath.Join(main, tc.path), tc.text)
			checkMemoryWorktree(t, filepath.Join(linked, "pkg"), "", "")
		})
	}
}

func TestMemoryWorktreeRejectsSymlinks(t *testing.T) {
	for _, path := range []string{
		"topic checkout/.git", ".git", ".git/worktrees", ".git/worktrees/topic",
		".git/worktrees/topic/commondir", ".git/worktrees/topic/gitdir", ".git/worktrees/topic/HEAD",
		".git/HEAD", ".git/objects",
	} {
		t.Run(path, func(t *testing.T) {
			main, linked, _ := memoryWorktreeFixture(t)
			name := filepath.Join(main, path)
			require.NoError(t, os.Rename(name, name+".original"))
			if err := os.Symlink(name+".original", name); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			checkMemoryWorktree(t, linked, "", "")
			if path == ".git" {
				checkMemoryWorktree(t, main, "", "")
			}
		})
	}
	t.Run("symlink before dot-dot", func(t *testing.T) {
		main, linked, _ := memoryWorktreeFixture(t)
		if err := os.Symlink(main, filepath.Join(linked, "link")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		writeMemoryGitFile(t, filepath.Join(linked, ".git"), "gitdir: link/../../.git/worktrees/topic\n")
		checkMemoryWorktree(t, linked, "", "")
	})
}

func TestMemoryWorktreeRealGit(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(git, args...)
		cmd.Dir = base
		cmd.Env = []string{"HOME=" + base, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "LC_ALL=C"}
		out, err := cmd.CombinedOutput()
		if err != nil && strings.Contains(string(out), "unknown option") && strings.Contains(string(out), "orphan") {
			t.Skip("git worktree add needs --orphan support")
		}
		require.NoError(t, err, "%s", out)
	}
	run("init", "--template=", "main")
	run("-C", "main", "worktree", "add", "--orphan", "-b", "topic", "../topic")
	main := filepath.Join(base, "main")
	linked := filepath.Join(base, "topic")
	common := filepath.Join(main, ".git")
	checkMemoryWorktree(t, main, main, common)
	checkMemoryWorktree(t, linked, linked, common)
}
