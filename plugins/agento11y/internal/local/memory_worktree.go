package local

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// memoryWorktree finds the checkout root and common .git directory for a
// resolved working directory. Stop at a broken .git so a nested checkout
// cannot share notes with the parent repository's other worktrees.
func memoryWorktree(dir string) (root, common string) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || strings.HasPrefix(filepath.VolumeName(dir), `\\`) {
		return "", ""
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return "", ""
	}
	for root = dir; ; root = filepath.Dir(root) {
		if strings.EqualFold(filepath.Base(root), ".git") {
			return "", ""
		}
		marker := filepath.Join(root, ".git")
		info, err := os.Lstat(marker)
		if os.IsNotExist(err) && root != filepath.Dir(root) {
			// A nested bare repository has no .git marker of its own.
			if memoryGitRepository(root) {
				return "", ""
			}
			continue
		}
		if err != nil {
			return "", ""
		}
		switch {
		case info.IsDir():
			common = marker
		case info.Mode().IsRegular():
			common = memoryLinkedCommon(marker)
		}
		if common == "" || !memoryGitRepository(common) {
			return "", ""
		}
		return root, common
	}
}

func memoryLinkedCommon(marker string) string {
	entry := memoryGitPath(marker, "gitdir: ")
	worktrees := filepath.Dir(entry)
	common := filepath.Dir(worktrees)
	if filepath.Base(worktrees) != "worktrees" || filepath.Base(common) != ".git" {
		return ""
	}
	if !memoryGitEntryDir(entry) {
		return ""
	}
	// Anyone can copy a .git file or write a commondir. Only accept an entry
	// inside the named repository that points back to this exact checkout.
	if memoryGitPath(filepath.Join(entry, "commondir"), "") != common ||
		memoryGitPath(filepath.Join(entry, "gitdir"), "") != marker ||
		!memoryGitHead.MatchString(memoryGitLine(filepath.Join(entry, "HEAD"))) {
		return ""
	}
	return common
}

// Check each directory before looking up its children. Following a link to
// check its destination could already access a network share on Windows.
func memoryGitEntryDir(entry string) bool {
	sep := string(filepath.Separator)
	volume := filepath.VolumeName(entry)
	dir := volume + sep
	for part := range strings.SplitSeq(strings.TrimPrefix(entry, dir), sep) {
		dir = filepath.Join(dir, part)
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return false
		}
	}
	if volume != "" {
		// EvalSymlinks also normalizes the case of Windows paths.
		real, err := filepath.EvalSymlinks(entry)
		return err == nil && real == entry
	}
	return true
}

var memoryGitHead = regexp.MustCompile(`^(ref: refs/\S+|[[:xdigit:]]{40}|[[:xdigit:]]{64})$`)

func memoryGitRepository(common string) bool {
	for _, name := range []string{"objects", "refs"} {
		if info, err := os.Lstat(filepath.Join(common, name)); err != nil || !info.IsDir() {
			return false
		}
	}
	// A second commondir would redirect Git to a different repository.
	if _, err := os.Lstat(filepath.Join(common, "commondir")); !os.IsNotExist(err) {
		return false
	}
	return memoryGitHead.MatchString(memoryGitLine(filepath.Join(common, "HEAD")))
}

func memoryGitPath(file, prefix string) string {
	line, ok := strings.CutPrefix(memoryGitLine(file), prefix)
	path := filepath.FromSlash(line)
	// Git can write relative links with leading .. components. Reject paths
	// that would remove a possible symlink (link/..) before we check it.
	if !ok || path == "" || strings.TrimSpace(path) != path || filepath.Clean(path) != path {
		return ""
	}
	if filepath.IsAbs(path) {
		if strings.HasPrefix(filepath.VolumeName(path), `\\`) {
			return ""
		}
		return path
	}
	if filepath.VolumeName(path) != "" || os.IsPathSeparator(path[0]) {
		return ""
	}
	return filepath.Join(filepath.Dir(file), path)
}

func memoryGitLine(path string) string {
	const limit = 4096
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) != info.Size() || !utf8.Valid(data) {
		return ""
	}
	line := string(data)
	if text, ok := strings.CutSuffix(line, "\n"); ok {
		line = strings.TrimSuffix(text, "\r")
	}
	if strings.ContainsAny(line, "\x00\r\n") {
		return ""
	}
	return line
}
