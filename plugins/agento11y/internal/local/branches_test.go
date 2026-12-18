package local

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCheckout makes a directory gitbranch.Repo reads as owner/name, from a
// hand-written .git directory, so the test needs no git binary.
func fakeCheckout(t *testing.T, repo string) string {
	t.Helper()
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	require.NoError(t, os.Mkdir(gitDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	config := "[remote \"origin\"]\n\turl = git@github.com:" + repo + ".git\n"
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "config"), []byte(config), 0o644))
	return dir
}

func TestConversationMetricsBranchesFollowPushes(t *testing.T) {
	app := fakeCheckout(t, "acme/app")
	deploy := fakeCheckout(t, "acme/deploy")
	gone := filepath.Join(t.TempDir(), "deleted-clone")
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)

	s := newStorage(t)
	write := func(conv, at string, input int64, tags map[string]string) {
		t.Helper()
		writeGen(t, s, conv, conv+"-g", agento11y.Generation{
			AgentName: "claude-code",
			Model:     agento11y.ModelRef{Name: "m"},
			StartedAt: mustParse(t, at),
			Usage:     agento11y.TokenUsage{InputTokens: input},
			Tags:      tags,
		}, at)
	}
	// Started on main in app, then pushed a branch of deploy with git -C.
	write("pushed-elsewhere", "2026-12-01T10:00:00Z", 10, map[string]string{
		"cwd": app, "git.branch": "main", "repo": "acme/app",
		"git.pushes": "acme/deploy:feat/rollout@" + sha1,
	})
	// Worked on the same branch in deploy without pushing.
	write("same-branch", "2026-12-01T11:00:00Z", 5, map[string]string{
		"cwd": deploy, "git.branch": "feat/rollout",
	})
	// Never pushed, so it keeps its working directory's row.
	write("on-main", "2026-12-01T12:00:00Z", 7, map[string]string{
		"cwd": app, "git.branch": "main",
	})
	// Pushed two branches from a clone that is gone now.
	write("two-pushes", "2026-12-01T13:00:00Z", 9, map[string]string{
		"cwd": gone, "git.branch": "main",
		"git.pushes": "acme/app:fix-a@ acme/deploy:feat/rollout@" + sha2,
	})

	_, matched, aggregate, err := s.ConversationMetrics(context.Background(), ConversationListOptions{})
	require.NoError(t, err)
	require.Equal(t, 4, matched)

	type row struct {
		Name, Repo, Workspace, Head string
		Sessions                    int
		FreshInput                  int64
	}
	var got []row
	for _, b := range aggregate.BranchRows {
		got = append(got, row{b.Name, b.Repo, b.Workspace, b.Head, b.Sessions, b.TokenBuckets.FreshInput})
	}
	assert.Equal(t, []row{
		// The two-pushes session splits its 9 tokens 5/4 in push order.
		{"feat/rollout", "acme/deploy", deploy, sha2, 3, 10 + 5 + 4},
		{"fix-a", "acme/app", app, "", 1, 5},
		{"main", "", app, "", 1, 7},
	}, got)

	var sessions int
	var tokens int64
	for _, b := range aggregate.BranchRows {
		sessions += b.Sessions
		tokens += b.TokenBuckets.total()
	}
	assert.Equal(t, aggregate.TokenBuckets.total(), tokens, "split usage still adds up to the overview")
	assert.Equal(t, 5, sessions, "a session that pushed two branches counts on both")
}

func TestBranchRowsFollowOnlyThePeriodsPushes(t *testing.T) {
	s := newStorage(t)
	day := func(d int) string { return fmt.Sprintf("2026-12-%02dT10:00:00Z", d) }
	gen := func(id, at string, tags map[string]string) {
		t.Helper()
		writeGen(t, s, "long", id, agento11y.Generation{
			AgentName: "claude-code", Model: agento11y.ModelRef{Name: "m"},
			StartedAt: mustParse(t, at), Usage: agento11y.TokenUsage{InputTokens: 10}, Tags: tags,
		}, at)
	}
	// Pushed feat/a three days ago, then worked today without pushing.
	gen("g1", day(1), map[string]string{"cwd": "/src/app", "git.branch": "main", "git.pushes": "acme/app:feat/a@"})
	gen("g2", day(4), map[string]string{"cwd": "/src/app", "git.branch": "main"})

	_, _, today, err := s.ConversationMetrics(context.Background(), ConversationListOptions{Since: mustParse(t, day(4))})
	require.NoError(t, err)
	require.Len(t, today.BranchRows, 1)
	assert.Equal(t, "main", today.BranchRows[0].Name, "today's usage stays off the branch pushed days ago")
	assert.Empty(t, today.BranchRows[0].Repo)

	_, _, lifetime, err := s.ConversationMetrics(context.Background(), ConversationListOptions{})
	require.NoError(t, err)
	require.Len(t, lifetime.BranchRows, 1)
	assert.Equal(t, "feat/a", lifetime.BranchRows[0].Name)

	branch, repo := "feat/a", "acme/app"
	_, matched, _, err := s.ConversationMetrics(context.Background(), ConversationListOptions{
		Since: mustParse(t, day(4)), Branch: &branch, Repo: &repo,
	})
	require.NoError(t, err)
	assert.Zero(t, matched, "the pushed row's drill-down for today is empty too")
}

func TestAggregateBranchesWithoutPushesKeepsWorkspaceRows(t *testing.T) {
	app := fakeCheckout(t, "acme/app")
	worktree := fakeCheckout(t, "acme/app")
	got := aggregateBranches([]ConversationSummary{
		{Workspace: app, Branch: "feat"},
		{Workspace: worktree, Branch: "feat"},
	}, nil)
	require.Len(t, got, 2, "two checkouts on one branch stay apart until a push names it")
	for _, row := range got {
		assert.Empty(t, row.Repo)
	}
}

func TestAggregateBranchesReadsCheckoutsOnlyAfterAPush(t *testing.T) {
	app := fakeCheckout(t, "acme/app")
	var reads int
	restore := workspaceRepo
	workspaceRepo = func(workspace string) string {
		reads++
		return restore(workspace)
	}
	t.Cleanup(func() { workspaceRepo = restore })

	aggregateBranches([]ConversationSummary{{Workspace: app, Branch: "feat"}}, nil)
	assert.Zero(t, reads, "no session pushed, so no checkout is read")

	aggregateBranches([]ConversationSummary{
		{Workspace: app, Branch: "feat"},
		{Workspace: app, Branch: "main", pushes: []sessionPush{{Ref: gitbranch.Ref{Repo: "acme/app", Branch: "feat"}}}},
	}, nil)
	assert.Equal(t, 1, reads, "each workspace is read once per aggregate")
}

func TestAggregateBranchesJoinsPushWhenRepoTagIsExplicit(t *testing.T) {
	app := fakeCheckout(t, "acme/app")
	got := aggregateBranches([]ConversationSummary{
		// An AGENTO11Y_TAGS repo=frontend replaced the repo tag the checkout
		// would have given.
		{Workspace: app, Branch: "feat", repo: "frontend"},
		{Workspace: app, Branch: "main", pushes: []sessionPush{{Ref: gitbranch.Ref{Repo: "acme/app", Branch: "feat"}}}},
	}, nil)
	require.Len(t, got, 1)
	assert.Equal(t, "acme/app", got[0].Repo)
	assert.Equal(t, 2, got[0].Sessions)
}

func TestAddPushes(t *testing.T) {
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	t1 := mustParse(t, "2026-12-01T10:00:00Z")
	t2 := t1.Add(time.Hour)
	t3 := t2.Add(time.Hour)
	push := func(repo, branch, sha string, at time.Time) sessionPush {
		return sessionPush{Ref: gitbranch.Ref{Repo: repo, Branch: branch, SHA: sha}, At: at}
	}

	var refs []sessionPush
	refs = addPushes(refs, "o/a:feat@"+sha1+" o/a:other@", t1)
	refs = addPushes(refs, "o/a:feat@ not-a-ref o/b:feat@"+sha2, t2)
	refs = addPushes(refs, "o/a:other@"+sha2+" o/a:feat@"+sha2, t3)
	assert.Equal(t, []sessionPush{
		push("o/a", "feat", sha2, t3),
		push("o/a", "other", sha2, t3),
		push("o/b", "feat", sha2, t2),
	}, refs)

	assert.Equal(t, []sessionPush{push("o/a", "feat", "", t2)},
		addPushes(addPushes(nil, "o/a:feat@"+sha1, t1), "o/a:feat@", t2),
		"a later push without a commit clears the earlier one, which can be the branch point")
	assert.Equal(t, []sessionPush{push("o/a", "feat", sha1, t2)},
		addPushes(addPushes(nil, "o/a:feat@"+sha1, t2), "o/a:feat@", t1),
		"an earlier push without a commit, read later, keeps the newer commit")
	assert.Equal(t, []sessionPush{push("o/a", "feat", sha2, t2)},
		addPushes(addPushes(nil, "o/a:feat@"+sha2, t2), "o/a:feat@"+sha1, t1),
		"an earlier push read later does not replace the latest commit")
}

func TestAggregateBranchesHeadIsTheLatestPush(t *testing.T) {
	older := strings.Repeat("1", 40)
	newer := strings.Repeat("2", 40)
	pushedAt := mustParse(t, "2026-12-01T10:00:00Z")
	got := aggregateBranches([]ConversationSummary{
		// Pushed the first commit, then kept working long after.
		{Branch: "main", LastActivity: pushedAt.Add(5 * time.Hour), pushes: []sessionPush{
			{Ref: gitbranch.Ref{Repo: "acme/app", Branch: "feat", SHA: older}, At: pushedAt},
		}},
		// Pushed the final commit, and finished first.
		{Branch: "main", LastActivity: pushedAt.Add(2 * time.Hour), pushes: []sessionPush{
			{Ref: gitbranch.Ref{Repo: "acme/app", Branch: "feat", SHA: newer}, At: pushedAt.Add(time.Hour)},
		}},
	}, nil)
	require.Len(t, got, 1)
	assert.Equal(t, newer, got[0].Head)
}

// TestBranchRowFilterMatchesAggregateRows opens every row aggregateBranches
// makes and checks that its drill-down selects exactly the sessions it counts.
func TestAggregateBranchesLatestPushWithoutCommitClearsHead(t *testing.T) {
	pushedAt := mustParse(t, "2026-12-01T10:00:00Z")
	got := aggregateBranches([]ConversationSummary{
		// Pushed the branch point right after creating the branch.
		{Branch: "main", pushes: []sessionPush{
			{Ref: gitbranch.Ref{Repo: "acme/app", Branch: "feat", SHA: strings.Repeat("1", 40)}, At: pushedAt},
		}},
		// Pushed the work later, in the background, so no commit is known.
		{Branch: "main", pushes: []sessionPush{
			{Ref: gitbranch.Ref{Repo: "acme/app", Branch: "feat"}, At: pushedAt.Add(time.Hour)},
		}},
		// Joined the row without pushing.
		{Branch: "feat", repo: "acme/app"},
	}, nil)
	require.Len(t, got, 1)
	assert.Equal(t, 3, got[0].Sessions)
	assert.Empty(t, got[0].Head, "the branch point is not what the pull request merged")
}

func TestAddPushesKeepsPushOrderWithinATag(t *testing.T) {
	first := strings.Repeat("f", 40)
	second := strings.Repeat("1", 40)
	at := mustParse(t, "2026-12-01T10:00:00Z")
	refs := addPushes(nil, "acme/app:feat@"+first+" acme/app:feat@"+second, at)
	require.Len(t, refs, 1)
	assert.Equal(t, second, refs[0].SHA, "the turn's later push wins, though its hash sorts lower")

	refs = addPushes(nil, "acme/app:feat@"+first+" acme/app:feat@", at)
	require.Len(t, refs, 1)
	assert.Empty(t, refs[0].SHA, "a later push in the turn without a commit clears the earlier one")

	refs = addPushes(addPushes(nil, "acme/app:feat@"+second, at), "acme/app:feat@"+first+" acme/app:feat@"+second, at)
	require.Len(t, refs, 1)
	assert.Equal(t, second, refs[0].SHA, "another record at the same time still keeps its tag's order")
}

func TestEqualPushTimesKeepACommitWhateverTheOrder(t *testing.T) {
	sha := strings.Repeat("1", 40)
	at := mustParse(t, "2026-12-01T10:00:00Z")
	with := sessionPush{Ref: gitbranch.Ref{Repo: "acme/app", Branch: "feat", SHA: sha}, At: at}
	without := sessionPush{Ref: gitbranch.Ref{Repo: "acme/app", Branch: "feat"}, At: at}

	for name, values := range map[string][2]string{
		"commit first":    {with.String(), without.String()},
		"no commit first": {without.String(), with.String()},
	} {
		refs := addPushes(addPushes(nil, values[0], at), values[1], at)
		require.Len(t, refs, 1, name)
		assert.Equal(t, sha, refs[0].SHA, name)
	}
	for name, order := range map[string][]sessionPush{
		"commit first":    {with, without},
		"no commit first": {without, with},
	} {
		var rows []ConversationSummary
		for _, p := range order {
			rows = append(rows, ConversationSummary{Branch: "main", pushes: []sessionPush{p}})
		}
		got := aggregateBranches(rows, nil)
		require.Len(t, got, 1, name)
		assert.Equal(t, sha, got[0].Head, name)
	}
}

func TestToolCallOnlySummaryHasNoPushes(t *testing.T) {
	entry := &fileSummary{summary: ConversationSummary{
		Branch: "main",
		pushes: []sessionPush{{Ref: gitbranch.Ref{Repo: "acme/app", Branch: "feat"}}},
	}}
	assert.Empty(t, toolCallOnlySummary(entry, toolMatch{}).pushes,
		"a session with no generation in the period made no push in it")
}

// TestBranchDrilldownFollowsTheToolScope keeps a push from a session the tool
// filter leaves out from moving another session to a pushed row.
func TestBranchDrilldownFollowsTheToolScope(t *testing.T) {
	s := newStorage(t)
	at := mustParse(t, "2026-08-21T10:00:00Z")
	writeGen(t, s, "bash-user", "g1", agento11y.Generation{
		AgentName: "claude-code", StartedAt: at, Usage: agento11y.TokenUsage{InputTokens: 10},
		Tags: map[string]string{"cwd": "/src/app", "git.branch": "feat", "repo": "acme/app"},
		Output: []agento11y.Message{{Role: agento11y.RoleAssistant, Parts: []agento11y.Part{{
			Kind: agento11y.PartKindToolCall, ToolCall: &agento11y.ToolCall{ID: "c1", Name: "Bash"},
		}}}},
	}, at.Format(time.RFC3339Nano))
	writeGen(t, s, "pusher", "g2", agento11y.Generation{
		AgentName: "claude-code", StartedAt: at.Add(time.Minute), Usage: agento11y.TokenUsage{InputTokens: 20},
		Tags: map[string]string{"cwd": "/src/app", "git.branch": "main", "git.pushes": "acme/app:feat@"},
	}, at.Add(time.Minute).Format(time.RFC3339Nano))

	bash, branch, workspace := "Bash", "feat", "/src/app"
	scope := ConversationListOptions{Since: at.Add(-time.Hour), Before: at.Add(time.Hour), Tool: &bash, Exact: true}
	_, _, aggregate, err := s.ConversationMetrics(context.Background(), scope)
	require.NoError(t, err)
	require.Len(t, aggregate.BranchRows, 1)
	assert.Empty(t, aggregate.BranchRows[0].Repo, "only the Bash session is counted, and it pushed nothing")
	assert.Equal(t, workspace, aggregate.BranchRows[0].Workspace)

	drill := scope
	drill.Branch, drill.Workspace = &branch, &workspace
	rows, matched, _, err := s.ConversationMetrics(context.Background(), drill)
	require.NoError(t, err)
	assert.Equal(t, 1, matched)
	assert.Equal(t, []string{"bash-user"}, summaryIDs(rows))
	listed, _, err := s.ListConversations(context.Background(), drill)
	require.NoError(t, err)
	assert.Equal(t, []string{"bash-user"}, summaryIDs(listed))
}

func TestBranchRowFilterMatchesAggregateRows(t *testing.T) {
	app := fakeCheckout(t, "acme/app")
	deploy := fakeCheckout(t, "acme/deploy")
	gone := filepath.Join(t.TempDir(), "gone")
	push := func(repo, branch string) []sessionPush {
		return []sessionPush{{Ref: gitbranch.Ref{Repo: repo, Branch: branch}}}
	}
	sessions := map[string]ConversationSummary{
		"pusher":  {Workspace: app, Branch: "main", pushes: push("acme/deploy", "feat")},
		"joiner":  {Workspace: deploy, Branch: "feat"},
		"tagged":  {Workspace: gone, Branch: "feat", repo: "acme/deploy"},
		"on-main": {Workspace: app, Branch: "main"},
		"other":   {Workspace: app, Branch: "feat"},
		// An explicit repo tag X on a checkout of acme/app, with both X and
		// acme/app pushed on its branch: it counts toward X only.
		"explicit":   {Workspace: app, Branch: "b", repo: "acme/x"},
		"pushes-x":   {Workspace: app, Branch: "main", pushes: push("acme/x", "b")},
		"pushes-app": {Workspace: app, Branch: "main", pushes: push("acme/app", "b")},
		// Two sessions in a deleted workspace: the tagged one joins the push,
		// the untagged one keeps the workspace row.
		"stale-tagged": {Workspace: gone, Branch: "c", repo: "acme/app"},
		"stale-bare":   {Workspace: gone, Branch: "c"},
		"pushes-c":     {Workspace: app, Branch: "main", pushes: push("acme/app", "c")},
	}
	var all []ConversationSummary
	for _, sum := range sessions {
		all = append(all, sum)
	}
	pushed := pushedBranches{}
	for _, sum := range all {
		pushed.add(sum)
	}
	repos := workspaceRepos{}
	rows := aggregateBranches(all, repos)
	require.NotEmpty(t, rows)
	opened := map[string][]string{}
	for _, row := range rows {
		f := branchRowFilter{branch: &row.Name, repo: row.Repo, pushed: pushed, repos: repos}
		var names []string
		for name, sum := range sessions {
			// A workspace row's workspace is filtered next to the branch.
			if f.matches(sum) && (row.Repo != "" || sum.Workspace == row.Workspace) {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		assert.Len(t, names, row.Sessions, "row %s %s %s opens %v", row.Repo, row.Workspace, row.Name, names)
		key := row.Repo + "|" + row.Name
		if row.Repo == "" {
			key = row.Workspace + "|" + row.Name
		}
		opened[key] = names
	}
	assert.Equal(t, []string{"joiner", "pusher", "tagged"}, opened["acme/deploy|feat"])
	assert.Equal(t, []string{"explicit", "pushes-x"}, opened["acme/x|b"])
	assert.Equal(t, []string{"pushes-app"}, opened["acme/app|b"], "the explicit tag keeps the session off its origin's row")
	assert.Equal(t, []string{"pushes-c", "stale-tagged"}, opened["acme/app|c"])
	assert.Equal(t, []string{"stale-bare"}, opened[gone+"|c"], "the session that joined a push is not on its workspace row")
	assert.Equal(t, []string{"on-main"}, opened[app+"|main"], "sessions that pushed elsewhere are not on their workspace row")

	anyBranch := branchRowFilter{pushed: pushed, repos: repos}
	for name, sum := range sessions {
		assert.True(t, anyBranch.matches(sum), "without a branch, %s matches", name)
	}
}

func TestCommitCheckOrderGroupsWorkspaces(t *testing.T) {
	head := strings.Repeat("1", 40)
	states := map[string]*gitbranch.RepoMerges{"/a": {}, "/b": {}}
	rows := []BranchAggregate{
		{Workspace: "/a", Name: "a1", Head: head, MergeStatus: gitbranch.MergeClosed},
		{Workspace: "/b", Name: "b1", Head: head, MergeStatus: gitbranch.MergeClosed},
		{Workspace: "/a", Name: "a-open", Head: head, MergeStatus: gitbranch.MergeOpen},
		{Workspace: "/a", Name: "a2", Head: head, MergeStatus: gitbranch.MergeClosed},
		{Workspace: "/b", Name: "b-no-head", MergeStatus: gitbranch.MergeClosed},
		{Workspace: "/c", Name: "c-uninspected", Head: head, MergeStatus: gitbranch.MergeClosed},
		{Workspace: "/b", Name: "b2", Head: head, MergeStatus: gitbranch.MergeClosed},
	}
	var got []string
	for _, i := range commitCheckOrder(rows, states) {
		got = append(got, rows[i].Name)
	}
	assert.Equal(t, []string{"a1", "a2", "b1", "b2"}, got)
}

func TestSplitUsageKeepsTotalsAndModelsTogether(t *testing.T) {
	row := ConversationSummary{
		TokenBuckets: TokenBuckets{FreshInput: 22, Output: 7},
		TokenBucketsByModel: map[string]TokenBuckets{
			"a": {FreshInput: 11, Output: 4},
			"b": {FreshInput: 11, Output: 3},
		},
	}
	totals, byModel := splitUsage(row, 3)
	var sum TokenBuckets
	for i, total := range totals {
		var models TokenBuckets
		for _, parts := range byModel {
			models = models.plus(parts[i])
		}
		assert.Equal(t, models, total, "part %d's total is the sum of its models", i)
		sum = sum.plus(total)
	}
	assert.Equal(t, row.TokenBuckets, sum)

	totals, byModel = splitUsage(ConversationSummary{TokenBuckets: TokenBuckets{Output: 5}}, 2)
	assert.Nil(t, byModel)
	assert.Equal(t, int64(5), totals[0].Output+totals[1].Output)
}
