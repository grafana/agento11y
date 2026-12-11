package gitbranch

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Ref is one branch a session pushed: the remote repository as `owner/name`,
// the branch on that remote, and the commit it points at. SHA is empty when
// the source names only the branch, as push output does for a new branch.
type Ref struct {
	Repo   string
	Branch string
	SHA    string
}

// String renders the ref as `owner/name:branch@sha`, or `owner/name:branch`
// without a commit. Git branch names cannot contain `:` or `@{`, and a ref
// never contains whitespace, so a list of refs packs into one
// space-separated tag value.
func (r Ref) String() string {
	if r.SHA == "" {
		return r.Repo + ":" + r.Branch
	}
	return r.Repo + ":" + r.Branch + "@" + r.SHA
}

// userHomeDir is a test seam for os.UserHomeDir, used to expand `~` in a
// command's directory arguments.
var userHomeDir = os.UserHomeDir

// PushedRefs reports the branches a shell command pushed. It finds every
// directory the command ran `git push` in, from cwd, `cd` and `git -C`, then
// reads each checkout from files: the current branch, the remote it pushes
// to, and the commit HEAD points at. A branch counts only when its
// remote-tracking ref now equals HEAD, which is what a successful push leaves
// behind. That holds whether or not `-q` or a pipe hid the output.
//
// Call it after the command ran. It never runs git, and it returns nil when
// the command has no push, when a directory depends on something the command
// computes at run time, or when nothing confirms a push.
func PushedRefs(cwd, command string) []Ref {
	var refs []Ref
	seen := map[Ref]bool{}
	for _, dir := range pushDirs(cwd, command) {
		ref, ok := pushedRef(dir)
		if !ok || seen[ref] {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return refs
}

// PushedRefsOrOutput is PushedRefs for live capture, plus the branches the
// push output names that no checkout confirmed. A checkout cannot confirm a
// push when it moved on between the push and the read, for example with a
// commit made after the push in the same turn. A branch both sources name
// keeps the checkout's full commit rather than the output's short one.
func PushedRefsOrOutput(cwd, command, output string) []Ref {
	refs := PushedRefs(cwd, command)
	confirmed := make(map[[2]string]bool, len(refs))
	for _, ref := range refs {
		confirmed[[2]string{ref.Repo, ref.Branch}] = true
	}
	for _, ref := range ParsePushOutput(output) {
		if !confirmed[[2]string{ref.Repo, ref.Branch}] {
			refs = append(refs, ref)
		}
	}
	return refs
}

// pushedRef reads the branch checked out at dir and reports it when its
// remote-tracking ref equals HEAD. The push remote is picked the way git picks
// it: branch.<b>.pushRemote, then remote.pushDefault, then branch.<b>.remote,
// then origin. The remote branch is the upstream's name when the branch
// tracks that remote, else the local name, which covers both `push.default`
// values agents meet in practice.
func pushedRef(dir string) (Ref, bool) {
	// git fails in a directory that does not exist, so no push happened
	// there. Walking up from it would find an unrelated ancestor checkout.
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return Ref{}, false
	}
	gitDir := findGitDir(dir)
	if gitDir == "" {
		return Ref{}, false
	}
	branch := headSymbolicBranch(gitDir)
	if branch == "" {
		return Ref{}, false
	}
	commonDir := resolveCommonDir(gitDir)
	cfg := readConfig(filepath.Join(commonDir, "config"))
	section := "branch." + branch + "."
	remote := firstNonEmpty(cfg[section+"pushremote"], cfg["remote.pushdefault"], cfg[section+"remote"], "origin")
	if remote == "." {
		return Ref{}, false
	}
	repo := repoFromRemoteURL(firstNonEmpty(cfg["remote."+remote+".pushurl"], cfg["remote."+remote+".url"]))
	if !strings.Contains(repo, "/") {
		// A local or unnamed remote does not identify a hosted repository.
		return Ref{}, false
	}
	head := readRef(commonDir, "refs/heads/"+branch)
	if head == "" {
		return Ref{}, false
	}
	targets := []string{branch}
	if cfg[section+"remote"] == remote {
		if upstream, ok := strings.CutPrefix(cfg[section+"merge"], "refs/heads/"); ok && upstream != branch {
			targets = []string{upstream, branch}
		}
	}
	for _, target := range targets {
		if readRef(commonDir, "refs/remotes/"+remote+"/"+target) == head {
			return Ref{Repo: repo, Branch: target, SHA: head}, true
		}
	}
	return Ref{}, false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// headSymbolicBranch returns the branch HEAD names, or "" on a detached HEAD,
// which has no branch to push.
func headSymbolicBranch(gitDir string) string {
	raw, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	if m := headRefRegex.FindStringSubmatch(strings.TrimSpace(string(raw))); len(m) >= 2 {
		return m[1]
	}
	return ""
}

var fullSHARegex = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// readRef resolves a ref to its commit from the loose ref file, else from
// packed-refs. Branch and remote-tracking refs live in the common directory,
// also for a linked worktree. A symbolic or unreadable ref, or a repository
// using the reftable backend, yields "".
func readRef(commonDir, name string) string {
	if raw, err := os.ReadFile(filepath.Join(commonDir, filepath.FromSlash(name))); err == nil {
		if sha := strings.TrimSpace(string(raw)); fullSHARegex.MatchString(sha) {
			return sha
		}
		return ""
	}
	f, err := os.Open(filepath.Join(commonDir, "packed-refs"))
	if err != nil {
		return ""
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		sha, ref, ok := strings.Cut(scan.Text(), " ")
		if ok && ref == name && fullSHARegex.MatchString(sha) {
			return sha
		}
	}
	return ""
}

var (
	sectionRe = regexp.MustCompile(`^\[\s*([A-Za-z0-9.-]+)(?:\s+"((?:[^"\\]|\\.)*)")?\s*\]`)
	configKey = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9-]*)\s*(?:=(.*))?$`)
)

// readConfig reads one git config file into `section.subsection.key` keys.
// Section and key names are lowercased because git compares them without
// case; a quoted subsection keeps its case, as in git. A later value
// replaces an earlier one, which is how git reads single-valued keys.
// Includes are not followed.
func readConfig(path string) map[string]string {
	out := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	prefix := ""
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if m := sectionRe.FindStringSubmatch(line); m != nil {
			// The legacy `[branch.name]` spelling lowercases the subsection.
			prefix = strings.ToLower(m[1]) + "."
			if m[2] != "" {
				prefix += strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(m[2]) + "."
			}
			continue
		}
		m := configKey.FindStringSubmatch(line)
		if m == nil || prefix == "" {
			continue
		}
		value := "true"
		if strings.Contains(line, "=") {
			value = configValue(strings.TrimSpace(m[2]))
		}
		out[prefix+strings.ToLower(m[1])] = value
	}
	return out
}

var (
	pushToLine = regexp.MustCompile(`^To (\S+)$`)
	// A human-readable ref line: an optional flag, then the summary
	// (`old..new`, `old...new` or a bracketed status), then `src -> dst`.
	pushRefLine = regexp.MustCompile(`^\s*([ +*=!-]?)\s*(\[[^\]]+\]|[0-9a-f]{4,}\.\.\.?[0-9a-f]{4,})\s+\S+\s+->\s+(\S+)`)
	shaRange    = regexp.MustCompile(`^[0-9a-f]{4,}\.\.\.?([0-9a-f]{4,})$`)
)

// ParsePushOutput reads the refs `git push` reported, for transcripts
// imported after the fact, when the checkout no longer shows what the push
// did. Each `To <url>` line names the remote; the ref lines under it give the
// destination branch and, for an update, the new commit. Rejected and deleted
// refs and tags are skipped. A new branch has no commit in the output, so its
// Ref has an empty SHA. Both the human-readable format and `--porcelain` are
// read.
func ParsePushOutput(output string) []Ref {
	var refs []Ref
	seen := map[Ref]bool{}
	repo := ""
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimRight(line, "\r")
		if m := pushToLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			repo = repoFromRemoteURL(m[1])
			if !strings.Contains(repo, "/") {
				repo = ""
			}
			continue
		}
		if repo == "" {
			continue
		}
		dst, summary, ok := porcelainRefLine(line)
		if !ok {
			m := pushRefLine.FindStringSubmatch(line)
			if m == nil || m[1] == "!" {
				continue
			}
			dst, summary = m[3], m[2]
		}
		branch, ok := pushedBranch(dst, summary)
		if !ok {
			continue
		}
		ref := Ref{Repo: repo, Branch: branch}
		if m := shaRange.FindStringSubmatch(summary); m != nil {
			ref.SHA = m[1]
		}
		if !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	return refs
}

// porcelainRefLine reads a `--porcelain` ref line, `<flag>\t<src>:<dst>\t<summary>`.
func porcelainRefLine(line string) (dst, summary string, ok bool) {
	fields := strings.Split(line, "\t")
	if len(fields) < 3 || len(fields[0]) != 1 || fields[0] == "!" {
		return "", "", false
	}
	_, dst, ok = strings.Cut(fields[1], ":")
	return dst, strings.TrimSpace(fields[2]), ok
}

// pushedBranch keeps branch destinations: a short name or `refs/heads/...`.
// Tags and other refs under `refs/` are not branches a pull request can use.
func pushedBranch(dst, summary string) (string, bool) {
	if strings.Contains(summary, "rejected") || summary == "[deleted]" || summary == "[new tag]" {
		return "", false
	}
	if branch, ok := strings.CutPrefix(dst, "refs/heads/"); ok {
		return branch, branch != ""
	}
	if strings.HasPrefix(dst, "refs/") || dst == "" {
		return "", false
	}
	return dst, true
}
