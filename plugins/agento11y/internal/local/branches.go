package local

import (
	"context"
	"os"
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
// repos caches those reads for the request; nil starts an empty cache.
func aggregateBranches(rows []ConversationSummary, repos workspaceRepos) []BranchAggregate {
	if repos == nil {
		repos = workspaceRepos{}
	}
	pushed := pushedBranches{}
	checkouts := map[string]ConversationSummary{}
	for _, row := range rows {
		pushed.add(row)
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
		totals, byModel := splitUsage(row, len(targets))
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
			branch.TokenBuckets = branch.TokenBuckets.plus(totals[i])
			for model, parts := range byModel {
				branch.TokenBucketsByModel[model] = branch.TokenBucketsByModel[model].plus(parts[i])
			}
			branch.DurationSeconds += duration / float64(len(targets))
			if row.LastActivity.After(branch.LastActivity) {
				branch.LastActivity = row.LastActivity
			}
			// The row's head is its latest push across sessions, not the push
			// of its most recently active session. A latest push recorded
			// without a commit leaves the head empty: an earlier commit could
			// be the branch point, and merge status then reads the branch by
			// name. A session that joined the row pushed nothing, so its zero
			// time never wins.
			if !target.headAt.IsZero() && laterPush(target.headAt, target.head, headAt[key], branch.Head) {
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
func sessionBranches(row ConversationSummary, pushed pushedBranches, repos workspaceRepos) []branchTarget {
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

// pushedBranches is the set of repo and branch pairs some session pushed.
// Whether a session that pushed nothing joins a pushed row depends on it.
type pushedBranches map[[2]string]bool

func (p pushedBranches) add(sum ConversationSummary) {
	for _, ref := range sum.pushes {
		p[[2]string{ref.Repo, ref.Branch}] = true
	}
}

// branchRowFilter selects the sessions aggregateBranches counts toward one
// branch row, so a branch row opens the sessions it counts. It places each
// session with sessionBranches over pushed, the pushes of the same scope the
// row was counted in, and keeps it when one of its rows is the requested one.
// A pushed row is named by repo and branch. A workspace row is named by branch
// alone, with the workspace filtered separately.
type branchRowFilter struct {
	branch *string
	repo   string
	pushed pushedBranches
	repos  workspaceRepos
}

func (f branchRowFilter) matches(sum ConversationSummary) bool {
	if f.branch == nil {
		return true
	}
	for _, target := range sessionBranches(sum, f.pushed, f.repos) {
		if target.name == *f.branch && target.repo == f.repo {
			return true
		}
	}
	return false
}

// branchRows builds the branch row filter for opts. With a Branch, it first
// collects the pushes of every session the request would count without it:
// the same workspace, period, facets and tool or skill match. A Repo without
// a Branch, or an empty one, which no pushed row has, names no pushed row.
func (s *Storage) branchRows(ctx context.Context, opts ConversationListOptions, repos workspaceRepos) (branchRowFilter, error) {
	f := branchRowFilter{branch: opts.Branch, pushed: pushedBranches{}, repos: repos}
	if opts.Branch == nil {
		return f, nil
	}
	if opts.Repo != nil {
		f.repo = *opts.Repo
	}
	executions := opts.Tool != nil || opts.Skill != nil
	var toolMatches map[string]toolMatch
	if executions {
		var err error
		if toolMatches, err = s.conversationExecutionMatches(ctx, opts); err != nil {
			return f, err
		}
	}
	files, err := s.conversationFiles()
	if err != nil {
		return f, err
	}
	for _, file := range files {
		// As in ConversationMetrics, a tool sidecar can be newer than its
		// conversation file, so a tool or skill scope reads every file.
		if !opts.Since.IsZero() && !executions && file.modTime.Before(opts.Since) {
			break
		}
		if err := ctx.Err(); err != nil {
			return f, err
		}
		entry, err := s.summaries.get(file)
		if err != nil {
			return f, err
		}
		if !entry.ok || !workspaceMatches(entry.summary.Workspace, opts.Workspace) {
			continue
		}
		var match *toolMatch
		if executions {
			m, ok := toolMatches[file.id]
			if !ok {
				continue
			}
			match = &m
		}
		if !opts.facetsMatch(entry, match) {
			continue
		}
		f.pushed.add(withPeriodPushes(entry, opts.Since, opts.Before))
	}
	return f, nil
}

// withPeriodPushes is the session's lifetime summary with only the pushes its
// generations in [since, before) recorded, the ones that period's usage
// follows.
func withPeriodPushes(entry *fileSummary, since, before time.Time) ConversationSummary {
	sum := entry.summary
	sum.pushes = periodPushes(entry.pushTouches, since, before)
	return sum
}

// periodPushes merges the git.pushes values of the generations in [since,
// before), as addPushes does for the whole session.
func periodPushes(touches []pushTouch, since, before time.Time) []sessionPush {
	var pushes []sessionPush
	for _, touch := range touches {
		if inPeriod(touch.timestamp, since, before) {
			pushes = addPushes(pushes, touch.value, touch.timestamp)
		}
	}
	return pushes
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

// splitUsage splits a session's usage evenly across n branch rows, each
// model on its own, the way language.go splits a session across languages. A
// part's total is the sum of its models, so a row's total tokens and its
// per-model cost always agree. A session without per-model usage splits its
// total.
func splitUsage(row ConversationSummary, n int) ([]TokenBuckets, map[string][]TokenBuckets) {
	weights := make([]int, n)
	for i := range weights {
		weights[i] = 1
	}
	totals := make([]TokenBuckets, n)
	if len(row.TokenBucketsByModel) == 0 {
		return splitBuckets(row.TokenBuckets, weights), nil
	}
	byModel := make(map[string][]TokenBuckets, len(row.TokenBucketsByModel))
	for model, buckets := range row.TokenBucketsByModel {
		parts := splitBuckets(buckets, weights)
		byModel[model] = parts
		for i := range totals {
			totals[i] = totals[i].plus(parts[i])
		}
	}
	return totals, byModel
}
