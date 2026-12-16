package local

import (
	"os"
	"slices"
	"sort"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
)

// sessionPush is one branch a session pushed, and At is the time of the
// generation whose push gave it its commit.
type sessionPush struct {
	gitbranch.Ref
	At time.Time
}

// branchTarget is one branch row a session counts toward. A row keyed by repo
// came from a push, or joined one; any other row is keyed by workspace.
type branchTarget struct {
	repo      string
	workspace string
	name      string
	head      string
	headAt    time.Time
}

func (t branchTarget) key() string {
	if t.repo != "" {
		return "r\x00" + t.repo + "\x00" + t.name
	}
	return "w\x00" + t.workspace + "\x00" + t.name
}

// aggregateBranches groups sessions by the branches they worked on, for the
// Branches and Merge status cards.
//
// The session's own git.branch tag is read from its working directory when it
// starts, which misses a branch it created later, and a push from another
// checkout, a worktree or a clone. So a session that pushed counts toward each
// branch its git.pushes tag names, by repo and branch, instead of toward its
// working directory's branch. A session that pushed nothing joins a pushed row
// when its own repo and branch match it, and otherwise keeps its (workspace,
// branch) row.
//
// A session that pushed several branches counts once on each, and its tokens
// and duration are split evenly between them, so the rows still add up to the
// overview totals.
//
// Matching a session to a pushed row reads each workspace's checkout from
// disk. That runs on the metrics request, so it only happens when some
// session in the result pushed; otherwise every row keeps its workspace key.
func aggregateBranches(rows []ConversationSummary) []BranchAggregate {
	repos := workspaceRepos{}
	pushed := map[[2]string]bool{}
	checkouts := map[string]ConversationSummary{}
	for _, row := range rows {
		for _, ref := range row.pushes {
			pushed[[2]string{ref.Repo, ref.Branch}] = true
		}
	}
	if len(pushed) > 0 {
		for _, row := range rows {
			repo := repos.live(row.Workspace)
			if repo == "" {
				continue
			}
			if current, ok := checkouts[repo]; !ok || row.LastActivity.After(current.LastActivity) {
				checkouts[repo] = row
			}
		}
	}

	branches := map[string]*BranchAggregate{}
	headAt := map[string]time.Time{}
	for _, row := range rows {
		targets := sessionBranches(row, pushed, repos)
		var duration float64
		if !row.StartedAt.IsZero() && !row.LastActivity.IsZero() && !row.LastActivity.Before(row.StartedAt) {
			duration = row.LastActivity.Sub(row.StartedAt).Seconds()
		}
		for i, target := range targets {
			key := target.key()
			branch := branches[key]
			if branch == nil {
				branch = &BranchAggregate{
					Name:                target.name,
					Repo:                target.repo,
					Workspace:           target.workspace,
					TokenBucketsByModel: map[string]TokenBuckets{},
				}
				if target.repo != "" {
					branch.Workspace = checkouts[target.repo].Workspace
				}
				branches[key] = branch
			}
			branch.Sessions++
			branch.TokenBuckets = branch.TokenBuckets.plus(row.TokenBuckets.share(i, len(targets)))
			for model, buckets := range row.TokenBucketsByModel {
				branch.TokenBucketsByModel[model] = branch.TokenBucketsByModel[model].plus(buckets.share(i, len(targets)))
			}
			branch.DurationSeconds += duration / float64(len(targets))
			if row.LastActivity.After(branch.LastActivity) {
				branch.LastActivity = row.LastActivity
			}
			// The row's head is its latest push across sessions, not the push
			// of its most recently active session.
			if target.head != "" && (branch.Head == "" || !target.headAt.Before(headAt[key])) {
				branch.Head = target.head
				headAt[key] = target.headAt
			}
		}
	}

	out := make([]BranchAggregate, 0, len(branches))
	for _, branch := range branches {
		out = append(out, *branch)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastActivity.Equal(out[j].LastActivity) {
			return out[i].LastActivity.After(out[j].LastActivity)
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Repo != out[j].Repo {
			return out[i].Repo < out[j].Repo
		}
		return out[i].Workspace < out[j].Workspace
	})
	return out
}

// sessionBranches lists the rows one session counts toward: every branch it
// pushed, else its own branch, keyed by repo when some session pushed that
// repo and branch.
//
// The session's repo is its recorded repo tag or its checkout's origin. Both
// are tried because each can miss: an explicit AGENTO11Y_TAGS repo replaces
// the tag gitbranch.Repo would have written, which git.pushes still uses, and
// a checkout deleted since the session has no origin to read.
func sessionBranches(row ConversationSummary, pushed map[[2]string]bool, repos workspaceRepos) []branchTarget {
	if len(row.pushes) > 0 {
		targets := make([]branchTarget, len(row.pushes))
		for i, ref := range row.pushes {
			targets[i] = branchTarget{repo: ref.Repo, name: ref.Branch, head: ref.SHA, headAt: ref.At}
		}
		return targets
	}
	if len(pushed) > 0 {
		if row.repo != "" && pushed[[2]string{row.repo, row.Branch}] {
			return []branchTarget{{repo: row.repo, name: row.Branch}}
		}
		if repo := repos.live(row.Workspace); repo != "" && pushed[[2]string{repo, row.Branch}] {
			return []branchTarget{{repo: repo, name: row.Branch}}
		}
	}
	return []branchTarget{{workspace: row.Workspace, name: row.Branch}}
}

// branchRowFilter selects the sessions aggregateBranches counts toward one
// branch row, so a branch row opens the sessions it counts.
//
// A pushed row, named by repo and branch, holds the sessions that pushed that
// branch and the sessions that pushed nothing whose repo and recorded branch
// match it. A workspace row, named by branch alone (the workspace is filtered
// separately), holds the sessions that pushed nothing on that branch.
type branchRowFilter struct {
	branch *string
	repo   string
	repos  workspaceRepos
}

// newBranchRowFilter ignores a repo without a branch, and an empty repo,
// which no pushed row has.
func newBranchRowFilter(branch, repo *string) branchRowFilter {
	f := branchRowFilter{branch: branch, repos: workspaceRepos{}}
	if branch != nil && repo != nil {
		f.repo = *repo
	}
	return f
}

func (f branchRowFilter) matches(sum ConversationSummary) bool {
	if f.branch == nil {
		return true
	}
	branch := *f.branch
	if f.repo == "" {
		return len(sum.pushes) == 0 && sum.Branch == branch
	}
	if len(sum.pushes) > 0 {
		return slices.ContainsFunc(sum.pushes, func(p sessionPush) bool {
			return p.Repo == f.repo && p.Branch == branch
		})
	}
	return sum.Branch == branch && (sum.repo == f.repo || f.repos.live(sum.Workspace) == f.repo)
}

// workspaceRepos caches gitbranch.Repo per workspace for one aggregate. A
// workspace that no longer exists has no repo: gitbranch would walk up from it
// to whatever checkout holds its parent directory.
type workspaceRepos map[string]string

// workspaceRepo is a test seam for gitbranch.Repo.
var workspaceRepo = gitbranch.Repo

func (c workspaceRepos) live(workspace string) string {
	if workspace == "" {
		return ""
	}
	if repo, ok := c[workspace]; ok {
		return repo
	}
	var repo string
	if info, err := os.Stat(workspace); err == nil && info.IsDir() {
		repo = workspaceRepo(workspace)
	}
	c[workspace] = repo
	return repo
}

// share returns part i of b split into n parts. The parts differ by at most
// one token per bucket and add up to b.
func (b TokenBuckets) share(i, n int) TokenBuckets {
	if n <= 1 {
		return b
	}
	part := func(v int64) int64 {
		q, r := v/int64(n), v%int64(n)
		if int64(i) < r {
			q++
		}
		return q
	}
	return TokenBuckets{
		FreshInput: part(b.FreshInput),
		CacheRead:  part(b.CacheRead),
		CacheWrite: part(b.CacheWrite),
		Output:     part(b.Output),
		Reasoning:  part(b.Reasoning),
	}
}
