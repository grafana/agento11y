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

// String renders the ref as `owner/name:branch@sha`, with nothing after the
// `@` when there is no commit. A branch name cannot contain `:` or
// whitespace but can contain `@`, so the `@` is always written: a value
// splits at its first `:` and its last `@`, whatever the branch is called.
func (r Ref) String() string {
	return r.Repo + ":" + r.Branch + "@" + r.SHA
}

// ParseRef reads one value String wrote. It reports false when the value has
// no `:` or `@` or names no repo or branch.
func ParseRef(value string) (Ref, bool) {
	repo, rest, ok := strings.Cut(value, ":")
	at := strings.LastIndexByte(rest, '@')
	if !ok || at < 0 || repo == "" || at == 0 {
		return Ref{}, false
	}
	return Ref{Repo: repo, Branch: rest[:at], SHA: rest[at+1:]}, true
}

// userHomeDir is a test seam for os.UserHomeDir, used to expand `~` in a
// command's directory arguments.
var userHomeDir = os.UserHomeDir

// PushedRefs reports the branches a shell command pushed. It finds every
// `git push` in the command and the directory it ran in, from cwd, `cd` and
// `git -C`, reads its arguments, then reads that checkout from files. A branch
// counts only when its remote-tracking ref now equals the commit pushed to
// it, which is what a successful push leaves behind. That holds whether or
// not `-q` or a pipe hid the output.
//
// Without a refspec a push sends the current branch to its push remote. A
// refspec names the branch instead: `HEAD`, `src` or `src:dst`. Pushes that
// delete refs or send tags or every branch (`--delete`, `:dst`, `--tags`,
// `--all`, `--mirror`) and dry runs report nothing, because a remote-tracking
// ref that already matched would be reported as a push it was not. A push
// sent to the background with `&` keeps its branch and drops its commit.
//
// Call it after the command ran. It never runs git, and it returns nil when
// the command has no push, when a directory or argument depends on something
// the command computes at run time, or when nothing confirms a push.
func PushedRefs(cwd, command string) []Ref {
	var refs []Ref
	seen := map[Ref]bool{}
	for _, push := range pushCommands(cwd, command) {
		spec, ok := parsePush(push.args)
		if !ok {
			continue
		}
		for _, ref := range pushedRefs(push.dir, spec) {
			if push.background {
				// The command could return before the push finished, so the
				// read may predate the commit it pushes.
				ref.SHA = ""
			}
			if !seen[ref] {
				seen[ref] = true
				refs = append(refs, ref)
			}
		}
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
	for _, ref := range PushOutputRefs(command, output) {
		if !confirmed[[2]string{ref.Repo, ref.Branch}] {
			refs = append(refs, ref)
		}
	}
	return refs
}

// PushOutputRefs is ParsePushOutput for the output of command. It reads the
// output only when command runs a `git push` and none of its pushes is a dry
// run, because a dry run prints the same ref lines as a push, and the output
// of a command that runs no push names nothing it pushed.
func PushOutputRefs(command, output string) []Ref {
	if !pushOutputTrusted(command) {
		return nil
	}
	return ParsePushOutput(output)
}

// pushSpec is what a `git push` names: the remote, empty for the push
// remote of each branch, and its refspecs.
type pushSpec struct {
	remote   string
	refspecs []string
}

// redirectRe matches a redirection word such as `>/dev/null` or `2>`, with
// its target, if any, in the second group.
var redirectRe = regexp.MustCompile(`^[0-9]*(>>?|<|&>)(.*)$`)

// parsePush reads `git push` arguments. ok is false for a push this package
// does not report, and for an argument it could not expand.
func parsePush(args []arg) (pushSpec, bool) {
	var (
		spec       pushSpec
		positional []string
		options    = true
		repoOption bool
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !a.known {
			return pushSpec{}, false
		}
		text := a.text
		if m := redirectRe.FindStringSubmatch(text); m != nil {
			// A redirection is not an argument; `2>` alone takes the next word.
			if m[2] == "" {
				i++
			}
			continue
		}
		if !options || !strings.HasPrefix(text, "-") || text == "-" {
			positional = append(positional, text)
			continue
		}
		name, value, hasValue := strings.Cut(text, "=")
		switch {
		case text == "--":
			options = false
		case name == "--delete" || name == "--tags" || name == "--all" || name == "--branches" ||
			name == "--mirror" || name == "--dry-run" || name == "--help":
			return pushSpec{}, false
		case name == "--repo":
			if !hasValue {
				if i+1 >= len(args) || !args[i+1].known {
					return pushSpec{}, false
				}
				i++
				value = args[i].text
			}
			spec.remote, repoOption = value, true
		case name == "--push-option" || name == "--receive-pack" || name == "--exec":
			if !hasValue {
				i++
			}
		case !strings.HasPrefix(text, "--"):
			if !shortOptions(text, &i) {
				return pushSpec{}, false
			}
		}
	}
	switch {
	case repoOption:
		// --repo names the remote, so every positional is a refspec.
		spec.refspecs = positional
	case len(positional) > 0:
		spec.remote, spec.refspecs = positional[0], positional[1:]
	}
	return spec, true
}

// shortOptions reads a cluster of short options such as `-fu`. It is false
// for -d (--delete), -n (--dry-run) and -h (help). -o takes the rest of the
// word as its value, as in `-ofoo`, or else the next word, which it skips by
// advancing *i.
func shortOptions(text string, i *int) bool {
	for j := 1; j < len(text); j++ {
		switch text[j] {
		case 'd', 'n', 'h':
			return false
		case 'o':
			if j == len(text)-1 {
				*i++
			}
			return true
		}
	}
	return true
}

// checkout is a git checkout read from files.
type checkout struct {
	gitDir, commonDir string
	branch            string // checked out branch, "" on a detached HEAD
	cfg               map[string]string
}

func openCheckout(dir string) (checkout, bool) {
	// git fails in a directory that does not exist, so no push happened
	// there. Walking up from it would find an unrelated ancestor checkout.
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return checkout{}, false
	}
	gitDir := findGitDir(dir)
	if gitDir == "" {
		return checkout{}, false
	}
	commonDir := resolveCommonDir(gitDir)
	return checkout{
		gitDir:    gitDir,
		commonDir: commonDir,
		branch:    headSymbolicBranch(gitDir),
		cfg:       readConfig(filepath.Join(commonDir, "config")),
	}, true
}

// pushedRefs resolves one push in the checkout at dir.
func pushedRefs(dir string, spec pushSpec) []Ref {
	c, ok := openCheckout(dir)
	if !ok {
		return nil
	}
	if len(spec.refspecs) == 0 {
		if c.branch == "" {
			return nil
		}
		ref, ok := c.confirm(spec.remote, c.branch, "")
		if !ok {
			return nil
		}
		return []Ref{ref}
	}
	var refs []Ref
	for _, refspec := range spec.refspecs {
		src, dst, hasDst := strings.Cut(strings.TrimPrefix(refspec, "+"), ":")
		if src == "" || strings.Contains(refspec, "*") || (hasDst && dst == "") {
			// `:dst` deletes; a pattern pushes many refs.
			continue
		}
		if src == "HEAD" {
			src = c.branch
			if src == "" {
				if !hasDst {
					continue
				}
				src = "HEAD"
			}
		}
		src, ok := branchName(src)
		if !ok {
			continue
		}
		if hasDst {
			if dst, ok = branchName(dst); !ok {
				continue
			}
		} else {
			// Without :dst git updates the remote branch of the same name;
			// only a bare push follows the upstream's name.
			dst = src
		}
		if ref, ok := c.confirm(spec.remote, src, dst); ok {
			refs = append(refs, ref)
		}
	}
	return refs
}

// branchName strips refs/heads/ and rejects any other ref, such as a tag,
// and any name git would reject. HEAD stands for a detached HEAD.
func branchName(ref string) (string, bool) {
	if ref == "HEAD" {
		return ref, true
	}
	if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return name, validRefName(name)
	}
	return ref, !strings.HasPrefix(ref, "refs/") && validRefName(ref)
}

// badRefRune reports a character git does not allow anywhere in a ref name.
func badRefRune(r rune) bool {
	return r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r)
}

// validRefName reports whether a branch or remote name taken from a command
// is one git accepts, following the rules of `git check-ref-format`. Those
// names become paths under the git directory, so a name git refuses, such as
// `../x`, must not reach the filesystem.
func validRefName(name string) bool {
	if name == "" || name == "@" || strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.ContainsFunc(name, badRefRune) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// confirm reports src as pushed when the remote-tracking ref of the branch it
// was pushed to equals src's commit. remote is the one the command named, or
// "" for the push remote git picks: branch.<b>.pushRemote, then
// remote.pushDefault, then branch.<b>.remote, then origin. dst is the remote
// branch the command named, or "" for the upstream's name when src tracks that
// remote, else src's own name, which covers both `push.default` values agents
// meet in practice. src "HEAD" pushes a detached HEAD.
func (c checkout) confirm(remote, src, dst string) (Ref, bool) {
	section := "branch." + src + "."
	if remote == "" {
		remote = firstNonEmpty(c.cfg[section+"pushremote"], c.cfg["remote.pushdefault"], c.cfg[section+"remote"], "origin")
	}
	if remote == "." || !validRefName(remote) {
		return Ref{}, false
	}
	// A remote given as a URL has no remote-tracking refs to confirm against,
	// and a local remote does not identify a hosted repository.
	repo := repoFromRemoteURL(firstNonEmpty(c.cfg["remote."+remote+".pushurl"], c.cfg["remote."+remote+".url"]))
	if !strings.Contains(repo, "/") {
		return Ref{}, false
	}
	var head string
	if src == "HEAD" {
		head = c.detachedHead()
	} else {
		head = readRef(c.commonDir, "refs/heads/"+src)
	}
	if head == "" {
		return Ref{}, false
	}
	targets := []string{dst}
	if dst == "" {
		targets = []string{src}
		if c.cfg[section+"remote"] == remote {
			if upstream, ok := strings.CutPrefix(c.cfg[section+"merge"], "refs/heads/"); ok && upstream != src {
				targets = []string{upstream, src}
			}
		}
	}
	for _, target := range targets {
		if target != "HEAD" && readRef(c.commonDir, "refs/remotes/"+remote+"/"+target) == head {
			return Ref{Repo: repo, Branch: target, SHA: head}, true
		}
	}
	return Ref{}, false
}

// detachedHead returns the commit a detached HEAD points at.
func (c checkout) detachedHead() string {
	raw, err := os.ReadFile(filepath.Join(c.gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	if sha := strings.TrimSpace(string(raw)); fullSHARegex.MatchString(sha) {
		return sha
	}
	return ""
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
