package local

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func TestAggregateBranchesWithoutPushesKeepsWorkspaceRows(t *testing.T) {
	app := fakeCheckout(t, "acme/app")
	worktree := fakeCheckout(t, "acme/app")
	got := aggregateBranches([]ConversationSummary{
		{Workspace: app, Branch: "feat"},
		{Workspace: worktree, Branch: "feat"},
	})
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

	aggregateBranches([]ConversationSummary{{Workspace: app, Branch: "feat"}})
	assert.Zero(t, reads, "no session pushed, so no checkout is read")

	aggregateBranches([]ConversationSummary{
		{Workspace: app, Branch: "feat"},
		{Workspace: app, Branch: "main", pushes: []gitbranch.Ref{{Repo: "acme/app", Branch: "feat"}}},
	})
	assert.Equal(t, 1, reads, "each workspace is read once per aggregate")
}

func TestAggregateBranchesJoinsPushWhenRepoTagIsExplicit(t *testing.T) {
	app := fakeCheckout(t, "acme/app")
	got := aggregateBranches([]ConversationSummary{
		// An AGENTO11Y_TAGS repo=frontend replaced the repo tag the checkout
		// would have given.
		{Workspace: app, Branch: "feat", repo: "frontend"},
		{Workspace: app, Branch: "main", pushes: []gitbranch.Ref{{Repo: "acme/app", Branch: "feat"}}},
	})
	require.Len(t, got, 1)
	assert.Equal(t, "acme/app", got[0].Repo)
	assert.Equal(t, 2, got[0].Sessions)
}

func TestAddPushes(t *testing.T) {
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	var refs []gitbranch.Ref
	refs = addPushes(refs, "o/a:feat@"+sha1+" o/a:other@")
	refs = addPushes(refs, "o/a:feat@ not-a-ref o/b:feat@"+sha2)
	refs = addPushes(refs, "o/a:other@"+sha2+" o/a:feat@"+sha2)
	assert.Equal(t, []gitbranch.Ref{
		{Repo: "o/a", Branch: "feat", SHA: sha2},
		{Repo: "o/a", Branch: "other", SHA: sha2},
		{Repo: "o/b", Branch: "feat", SHA: sha2},
	}, refs)
	assert.Equal(t, []gitbranch.Ref{{Repo: "o/a", Branch: "feat", SHA: sha1}},
		addPushes(addPushes(nil, "o/a:feat@"+sha1), "o/a:feat@"),
		"a push without a commit keeps the one an earlier push confirmed")
}

func TestTokenBucketsShare(t *testing.T) {
	b := TokenBuckets{FreshInput: 10, CacheRead: 1, CacheWrite: 2, Output: 7, Reasoning: 0}
	var sum TokenBuckets
	for i := range 3 {
		sum = sum.plus(b.share(i, 3))
	}
	assert.Equal(t, b, sum)
	assert.Equal(t, TokenBuckets{FreshInput: 4, CacheRead: 1, CacheWrite: 1, Output: 3}, b.share(0, 3))
	assert.Equal(t, TokenBuckets{FreshInput: 3, Output: 2}, b.share(2, 3))
	assert.Equal(t, b, b.share(0, 1))
}
