package gitbranch

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Merge status of a recorded session branch against the workspace's current
// default branch (origin/HEAD, else main/master/trunk). Ancestry needs git;
// Resolve and Repo stay file-only.
const (
	MergeDefault = "default"
	MergeMerged  = "merged"
	MergeOpen    = "open"
	MergeClosed  = "closed"
)

const gitTimeout = 2 * time.Second
const mergeWorkBudget = 4 * time.Second

// commitWorkBudget bounds the checks StatusAt runs for branches that no
// longer exist. It is separate from mergeWorkBudget, and starts when the first
// such check runs, so a repo full of deleted pull request branches cannot use
// up the time that open branches need.
const commitWorkBudget = 2 * time.Second

// pushedCommitRegex accepts a full commit hash or the abbreviated one `git
// push` prints, which is what history import records. Only hex reaches git.
var pushedCommitRegex = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

const squashLogLimit = "120"

const (
	squashLookback  = 2 * 24 * time.Hour
	squashLookahead = 7 * 24 * time.Hour
)

// RepoMerges is one workspace's default branch and which refs are merged
// into it, from a pair of `git for-each-ref` calls plus patch equivalence
// for squash and rebase landings that do not create ancestry.
type RepoMerges struct {
	Default    string
	workspace  string
	mergedInto string
	refs       map[string]struct{}
	merged     map[string]struct{}
	landed     map[string]bool
	patchIDs   map[string]struct{}
	patchSince time.Time
	patchUntil time.Time
	workUntil  time.Time
	// commitUntil is commitLanded's deadline, set by its first call, and
	// commitCap is the caller's limit on it (see LimitCommitChecks).
	commitUntil time.Time
	commitCap   time.Time
}

// LimitCommitChecks makes StatusAt's commit checks stop by deadline, if that
// comes before their own commitWorkBudget.
func (r *RepoMerges) LimitCommitChecks(deadline time.Time) {
	r.commitCap = deadline
}

// InspectMerges reads merge ancestry for workspace. Missing git, a missing
// checkout, or any command failure yields an empty result, so Status returns
// "" (unknown) for every branch.
func InspectMerges(workspace string) *RepoMerges {
	empty := &RepoMerges{refs: map[string]struct{}{}, merged: map[string]struct{}{}}
	if workspace == "" || findGitDir(workspace) == "" {
		return empty
	}
	defaultBranch := resolveDefaultBranch(workspace)
	if defaultBranch == "" {
		return empty
	}
	mergedInto := defaultRef(workspace, defaultBranch)
	refs, err := refShortNames(workspace, false, mergedInto)
	if err != nil {
		return empty
	}
	merged, err := refShortNames(workspace, true, mergedInto)
	if err != nil {
		return empty
	}
	return &RepoMerges{
		Default:    defaultBranch,
		workspace:  workspace,
		mergedInto: mergedInto,
		refs:       refs,
		merged:     merged,
		workUntil:  time.Now().Add(mergeWorkBudget),
	}
}

// Status reports default, merged, open, or closed against the workspace's
// current default branch. Empty means git could not tell (no checkout).
// Merged includes squash and rebase landings that `for-each-ref --merged`
// does not see because those commits are not ancestors of the default branch.
func (r *RepoMerges) Status(branch string) string {
	if r == nil || r.Default == "" || branch == "" {
		return ""
	}
	if branch == r.Default {
		return MergeDefault
	}
	if r.mergedIntoDefault(branch) {
		return MergeMerged
	}
	if hasRef(r.refs, branch) {
		eq, known := r.equivalentOnDefault(branch)
		if !known {
			return ""
		}
		if eq {
			return MergeMerged
		}
		return MergeOpen
	}
	if shaRegex.MatchString(branch) {
		// Detached HEAD is recorded as a short SHA, not a ref, so it is
		// unknown rather than a deleted branch.
		return ""
	}
	return MergeClosed
}

// StatusAt is Status for a branch whose last pushed commit is known. GitHub
// deletes a pull request's branch once it merges, and a pruning fetch then
// drops the remote-tracking ref too, so Status reads such a branch as closed.
// When head names a commit still in the object store, by its full hash or an
// unambiguous abbreviation, and it landed on the default branch, by ancestry
// or as an equivalent patch, the branch is merged. An empty or malformed head,
// or a check past commitWorkBudget, leaves Status unchanged. A check that a
// failing git command cut short is unknown, because git could not tell.
//
// A closed branch costs Status no git call, so a caller checking many
// branches should call Status for all of them first and StatusAt for the
// closed ones after, which keeps the open branches' checks inside
// mergeWorkBudget.
func (r *RepoMerges) StatusAt(branch, head string) string {
	status := r.Status(branch)
	if status != MergeClosed || !pushedCommitRegex.MatchString(head) {
		return status
	}
	landed, known := r.commitLanded(head)
	switch {
	case known && landed:
		return MergeMerged
	case known || past(r.commitUntil):
		return MergeClosed
	default:
		return ""
	}
}

// commitLanded reports whether commit is on the default branch. A commit git
// cannot find, from a clone other than this workspace or one gc removed, or an
// abbreviation that names several, is not landed: that is the closed branch
// Status reported. Every git call stops at commitUntil, and one that git did
// not answer, because it ran out of time or failed to start, leaves the
// result unknown.
//
// A commit on the default branch's own first-parent history did not land
// with the branch: the branch was pushed before it had commits of its own.
// That reads as closed, and so does a branch fast-forwarded into the default
// branch, which pull request merges on GitHub never do.
func (r *RepoMerges) commitLanded(head string) (landed bool, known bool) {
	key := "\x00" + head
	if v, ok := r.landed[key]; ok {
		return v, true
	}
	if r.commitUntil.IsZero() {
		r.commitUntil = time.Now().Add(commitWorkBudget)
		if !r.commitCap.IsZero() && r.commitCap.Before(r.commitUntil) {
			r.commitUntil = r.commitCap
		}
	}
	if r.landed == nil {
		r.landed = map[string]bool{}
	}
	settle := func(v bool) (bool, bool) {
		r.landed[key] = v
		return v, true
	}
	out, err := gitOutputBy(r.commitUntil, r.workspace, "rev-parse", "--verify", "--quiet", head+"^{commit}")
	commit := strings.TrimSpace(out)
	switch {
	case gitAnswered(err) || (err == nil && commit == ""):
		return settle(false)
	case err != nil:
		return false, false
	}
	base, err := gitOutputBy(r.commitUntil, r.workspace, "merge-base", r.mergedInto, commit)
	switch {
	case gitAnswered(err):
		return settle(false)
	case err != nil:
		return false, false
	}
	if strings.TrimSpace(base) == commit {
		own, ok := r.firstParentOfDefault(commit)
		if !ok {
			return false, false
		}
		return settle(!own)
	}
	if r.cherryLanded(commit, r.commitUntil) {
		return settle(true)
	}
	ok, done := r.squashPatchLanded(commit, r.commitUntil)
	if !done {
		return false, false
	}
	return settle(ok)
}

// firstParentOfDefault reports whether commit, an ancestor of the default
// branch, lies on its first-parent history rather than arriving through a
// merge. Walking the default branch's first parents back toward commit, the
// oldest step that descends from commit has commit as its first parent only
// in the first case.
func (r *RepoMerges) firstParentOfDefault(commit string) (onHistory bool, ok bool) {
	out, err := gitOutputBy(r.commitUntil, r.workspace,
		"rev-list", "--first-parent", "--ancestry-path", "--reverse", commit+".."+r.mergedInto)
	if err != nil {
		return false, false
	}
	oldest, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if oldest == "" {
		// commit is the default branch's tip.
		return true, true
	}
	parent, err := gitOutputBy(r.commitUntil, r.workspace, "rev-parse", "--verify", "--quiet", oldest+"^1")
	if err != nil {
		return false, false
	}
	return strings.TrimSpace(parent) == commit, true
}

// equivalentOnDefault reports whether branch has already landed on the default
// branch without being an ancestor. Single-commit squash and rebase landings
// show up in `git cherry` as '-' lines. GitHub-style squash of several commits
// does not, so those compare the combined `A...B` patch-id to first-parent
// commits on the default branch around the branch tip.
func (r *RepoMerges) equivalentOnDefault(branch string) (landed bool, known bool) {
	if v, ok := r.landed[branch]; ok {
		return v, true
	}
	if r.workspace == "" || r.mergedInto == "" {
		return false, true
	}
	if r.overBudget() {
		return false, false
	}
	if r.landed == nil {
		r.landed = map[string]bool{}
	}
	ref := branch
	if _, ok := r.refs[branch]; !ok {
		ref = "origin/" + branch
	}
	if r.cherryLanded(ref, r.workUntil) {
		r.landed[branch] = true
		return true, true
	}
	ok, done := r.squashPatchLanded(ref, r.workUntil)
	if !done {
		return false, false
	}
	r.landed[branch] = ok
	return ok, true
}

func (r *RepoMerges) cherryLanded(ref string, deadline time.Time) bool {
	out, err := gitOutputBy(deadline, r.workspace, "cherry", r.mergedInto, ref)
	if err != nil {
		return false
	}
	saw := false
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		saw = true
		if strings.HasPrefix(line, "+") {
			return false
		}
	}
	return saw
}

func (r *RepoMerges) squashPatchLanded(ref string, deadline time.Time) (landed bool, done bool) {
	if past(deadline) {
		return false, false
	}
	ids, err := gitPatchIDsBy(deadline, r.workspace, "diff", r.mergedInto+"..."+ref)
	if err != nil || len(ids) != 1 {
		return false, err == nil
	}
	if past(deadline) {
		return false, false
	}
	tipRaw, err := gitOutputBy(deadline, r.workspace, "log", "-1", "--format=%ct", ref)
	if err != nil {
		return false, true
	}
	tipSec, err := strconv.ParseInt(strings.TrimSpace(tipRaw), 10, 64)
	if err != nil || tipSec <= 0 {
		return false, true
	}
	if past(deadline) {
		return false, false
	}
	tip := time.Unix(tipSec, 0)
	if !r.loadMainPatchIDs(tip.Add(-squashLookback), tip.Add(squashLookahead), deadline) {
		return false, false
	}
	_, ok := r.patchIDs[ids[0]]
	return ok, true
}

func (r *RepoMerges) loadMainPatchIDs(since, until, deadline time.Time) bool {
	if r.patchIDs == nil {
		r.patchIDs = map[string]struct{}{}
	} else if !r.patchSince.IsZero() && !since.Before(r.patchSince) && !until.After(r.patchUntil) {
		return true
	}
	if past(deadline) {
		return false
	}
	if !r.patchSince.IsZero() && since.After(r.patchSince) {
		since = r.patchSince
	}
	if !r.patchUntil.IsZero() && until.Before(r.patchUntil) {
		until = r.patchUntil
	}
	ids, err := gitPatchIDsBy(deadline, r.workspace,
		"log", "--first-parent", "-p", "--reverse", "-n", squashLogLimit,
		"--since="+since.Format(time.RFC3339),
		"--until="+until.Format(time.RFC3339),
		r.mergedInto,
	)
	if err != nil {
		return false
	}
	for _, id := range ids {
		r.patchIDs[id] = struct{}{}
	}
	r.patchSince = since
	r.patchUntil = until
	return true
}

func (r *RepoMerges) overBudget() bool {
	return past(r.workUntil)
}

// past reports whether deadline is set and has passed.
func past(deadline time.Time) bool {
	return !deadline.IsZero() && time.Now().After(deadline)
}

// mergedIntoDefault prefers the local branch. After a PR lands, origin/feat
// often stays an ancestor of default while local feat keeps new commits;
// those sessions are open, not merged.
func (r *RepoMerges) mergedIntoDefault(branch string) bool {
	if _, ok := r.merged[branch]; ok {
		return true
	}
	if _, local := r.refs[branch]; local {
		return false
	}
	_, ok := r.merged["origin/"+branch]
	return ok
}

func hasRef(set map[string]struct{}, branch string) bool {
	if _, ok := set[branch]; ok {
		return true
	}
	_, ok := set["origin/"+branch]
	return ok
}

func resolveDefaultBranch(workspace string) string {
	out, err := gitOutput(workspace, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err == nil {
		name := strings.TrimSpace(out)
		name = strings.TrimPrefix(name, "origin/")
		if name != "" && name != "HEAD" {
			return name
		}
	}
	for _, name := range []string{"main", "master", "trunk"} {
		if _, err := gitOutput(workspace, "rev-parse", "--verify", "--quiet", "refs/heads/"+name); err == nil {
			return name
		}
	}
	return ""
}

func defaultRef(workspace, defaultBranch string) string {
	remote := "refs/remotes/origin/" + defaultBranch
	if _, err := gitOutput(workspace, "rev-parse", "--verify", "--quiet", remote); err == nil {
		return remote
	}
	return "refs/heads/" + defaultBranch
}

func refShortNames(workspace string, mergedOnly bool, mergedInto string) (map[string]struct{}, error) {
	args := []string{"for-each-ref", "--format=%(refname:short)"}
	if mergedOnly {
		args = append(args, "--merged", mergedInto)
	}
	args = append(args, "refs/heads", "refs/remotes/origin")
	out, err := gitOutput(workspace, args...)
	if err != nil {
		return nil, err
	}
	names := map[string]struct{}{}
	for line := range strings.SplitSeq(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" || name == "HEAD" || name == "origin" || name == "origin/HEAD" {
			continue
		}
		names[name] = struct{}{}
	}
	return names, nil
}

// gitPatchIDsBy pipes a git command into `git patch-id --stable`, within 4s
// or by deadline when that is sooner.
func gitPatchIDsBy(deadline time.Time, workspace string, gitArgs ...string) ([]string, error) {
	ctx, cancel := gitContext(deadline, 4*time.Second)
	defer cancel()
	gitCmd := exec.CommandContext(ctx, "git", append([]string{"-C", workspace}, gitArgs...)...)
	gitCmd.Env = append(gitCmd.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	gitCmd.Stderr = nil
	stdout, err := gitCmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	idCmd := exec.CommandContext(ctx, "git", "patch-id", "--stable")
	idCmd.Env = gitCmd.Env
	idCmd.Stdin = stdout
	idCmd.Stderr = nil
	var out bytes.Buffer
	idCmd.Stdout = &out
	if err := gitCmd.Start(); err != nil {
		return nil, err
	}
	if err := idCmd.Start(); err != nil {
		_ = gitCmd.Wait()
		return nil, err
	}
	if err := gitCmd.Wait(); err != nil {
		_ = idCmd.Wait()
		return nil, err
	}
	if err := idCmd.Wait(); err != nil {
		return nil, err
	}
	var ids []string
	for line := range strings.SplitSeq(out.String(), "\n") {
		id, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func gitOutput(workspace string, args ...string) (string, error) {
	return gitOutputBy(time.Time{}, workspace, args...)
}

// gitOutputBy runs git within gitTimeout, or by deadline when that is sooner.
func gitOutputBy(deadline time.Time, workspace string, args ...string) (string, error) {
	ctx, cancel := gitContext(deadline, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", workspace}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = nil
	err := cmd.Run()
	return stdout.String(), err
}

// gitContext times one git call out after limit, or at deadline when that is
// sooner. A deadline already past cancels the call before it starts.
func gitContext(deadline time.Time, limit time.Duration) (context.Context, context.CancelFunc) {
	end := time.Now().Add(limit)
	if !deadline.IsZero() && deadline.Before(end) {
		end = deadline
	}
	return context.WithDeadline(context.Background(), end)
}

// gitAnswered reports whether err is git's own failing exit status, such as a
// commit it could not find, rather than a call that timed out, was killed, or
// never started.
func gitAnswered(err error) bool {
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	return ok && exitErr.ExitCode() > 0
}
