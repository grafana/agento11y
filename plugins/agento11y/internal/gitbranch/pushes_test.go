package gitbranch

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const (
	headSHA  = "8f0063b6a1c3e5d7f9b1a3c5e7d9f1b3a5c7e9d1"
	staleSHA = "55c2c04f0a2b4c6d8e0f1a3b5c7d9e1f3a5b7c9d"
)

// pushCheckout writes a checkout whose branch was just pushed: HEAD on
// branch, origin at remoteURL, and the remote-tracking ref equal to the
// branch. extraConfig is appended to the config.
func pushCheckout(t *testing.T, branch, remoteURL, extraConfig string) string {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, ".git/HEAD"), "ref: refs/heads/"+branch+"\n")
	writeFile(t, filepath.Join(root, ".git/config"), gitConfig(remoteURL)+extraConfig)
	writeFile(t, filepath.Join(root, ".git/refs/heads", branch), headSHA+"\n")
	writeFile(t, filepath.Join(root, ".git/refs/remotes/origin", branch), headSHA+"\n")
	return root
}

func TestPushedRefs(t *testing.T) {
	setHome(t, "/home/agent")

	t.Run("cwd checkout", func(t *testing.T) {
		dir := pushCheckout(t, "feat/x", "git@github.com:grafana/sigil.git", "")
		want := []Ref{{Repo: "grafana/sigil", Branch: "feat/x", SHA: headSHA}}
		assertRefs(t, PushedRefs(dir, "git push -q -u origin feat/x 2>&1 | tail -3"), want)
	})

	t.Run("cd into another checkout", func(t *testing.T) {
		other := pushCheckout(t, "main", "https://github.com/grafana/deployment_tools.git", "")
		cmd := "cd " + sh(other) + " && git add -A && git commit -qm x && git push -q"
		want := []Ref{{Repo: "grafana/deployment_tools", Branch: "main", SHA: headSHA}}
		assertRefs(t, PushedRefs(t.TempDir(), cmd), want)
	})

	t.Run("stale tracking ref", func(t *testing.T) {
		dir := pushCheckout(t, "main", "git@github.com:grafana/sigil.git", "")
		writeFile(t, filepath.Join(dir, ".git/refs/remotes/origin/main"), staleSHA+"\n")
		assertRefs(t, PushedRefs(dir, "git push"), nil)
	})

	t.Run("no push in command", func(t *testing.T) {
		dir := pushCheckout(t, "main", "git@github.com:grafana/sigil.git", "")
		assertRefs(t, PushedRefs(dir, "git status && git log -1"), nil)
	})

	t.Run("detached head", func(t *testing.T) {
		dir := pushCheckout(t, "main", "git@github.com:grafana/sigil.git", "")
		writeFile(t, filepath.Join(dir, ".git/HEAD"), headSHA+"\n")
		// No branch to push without a refspec; HEAD:main names one.
		assertRefs(t, PushedRefs(dir, "git push"), nil)
		want := []Ref{{Repo: "grafana/sigil", Branch: "main", SHA: headSHA}}
		assertRefs(t, PushedRefs(dir, "git push origin HEAD:main"), want)
	})

	t.Run("packed refs", func(t *testing.T) {
		dir := pushCheckout(t, "main", "git@github.com:grafana/sigil.git", "")
		for _, ref := range []string{"heads/main", "remotes/origin/main"} {
			if err := os.Remove(filepath.Join(dir, ".git/refs", ref)); err != nil {
				t.Fatal(err)
			}
		}
		writeFile(t, filepath.Join(dir, ".git/packed-refs"), "# pack-refs with: peeled fully-peeled sorted\n"+
			headSHA+" refs/heads/main\n"+headSHA+" refs/remotes/origin/main\n")
		want := []Ref{{Repo: "grafana/sigil", Branch: "main", SHA: headSHA}}
		assertRefs(t, PushedRefs(dir, "git push"), want)
	})

	t.Run("push remote and upstream name", func(t *testing.T) {
		dir := pushCheckout(t, "local", "git@github.com:grafana/sigil.git",
			"[remote \"fork\"]\n\turl = git@github.com:someone/sigil.git\n"+
				"[branch \"local\"]\n\tremote = fork\n\tmerge = refs/heads/remote-name\n")
		writeFile(t, filepath.Join(dir, ".git/refs/remotes/fork/remote-name"), headSHA+"\n")
		want := []Ref{{Repo: "someone/sigil", Branch: "remote-name", SHA: headSHA}}
		assertRefs(t, PushedRefs(dir, "git push"), want)
	})

	t.Run("pushurl wins over url", func(t *testing.T) {
		dir := pushCheckout(t, "main", "https://github.com/grafana/read-only.git",
			"[remote \"origin\"]\n\tpushurl = git@github.com:grafana/writable.git\n")
		want := []Ref{{Repo: "grafana/writable", Branch: "main", SHA: headSHA}}
		assertRefs(t, PushedRefs(dir, "git push"), want)
	})

	t.Run("missing directory does not walk up to an ancestor checkout", func(t *testing.T) {
		// The parent was just pushed, but `git -C <missing>` fails, so the
		// command pushed nothing.
		parent := pushCheckout(t, "main", "git@github.com:grafana/parent.git", "")
		missing := filepath.Join(parent, "no", "such", "dir")
		assertRefs(t, PushedRefs(parent, "git -C "+sh(missing)+" push -q"), nil)
		assertRefs(t, PushedRefs(parent, "cd "+sh(missing)+" && git push -q"), nil)
	})

	t.Run("existing subdirectory resolves to its checkout", func(t *testing.T) {
		dir := pushCheckout(t, "main", "git@github.com:grafana/sigil.git", "")
		sub := filepath.Join(dir, "apps", "plugin")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		want := []Ref{{Repo: "grafana/sigil", Branch: "main", SHA: headSHA}}
		assertRefs(t, PushedRefs(dir, "cd apps/plugin && git push -q"), want)
	})

	t.Run("local remote is not a hosted repository", func(t *testing.T) {
		dir := pushCheckout(t, "main", "/srv/git/sigil.git", "")
		assertRefs(t, PushedRefs(dir, "git push"), nil)
	})

	t.Run("linked worktree", func(t *testing.T) {
		main := pushCheckout(t, "main", "git@github.com:grafana/sigil.git", "")
		writeFile(t, filepath.Join(main, ".git/refs/heads/feat"), headSHA+"\n")
		writeFile(t, filepath.Join(main, ".git/refs/remotes/origin/feat"), headSHA+"\n")
		wt := t.TempDir()
		gitDir := filepath.Join(main, ".git/worktrees/feat")
		writeFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/feat\n")
		writeFile(t, filepath.Join(gitDir, "commondir"), "../..\n")
		writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+gitDir+"\n")
		want := []Ref{{Repo: "grafana/sigil", Branch: "feat", SHA: headSHA}}
		assertRefs(t, PushedRefs("/", "git -C "+sh(wt)+" push -q"), want)
	})

	t.Run("two checkouts in one command", func(t *testing.T) {
		a := pushCheckout(t, "a", "git@github.com:grafana/one.git", "")
		b := pushCheckout(t, "b", "git@github.com:grafana/two.git", "")
		cmd := "for r in x; do :; done; git -C " + sh(a) + " push -q; (cd " + sh(b) + " && git push -q)"
		want := []Ref{
			{Repo: "grafana/one", Branch: "a", SHA: headSHA},
			{Repo: "grafana/two", Branch: "b", SHA: headSHA},
		}
		assertRefs(t, PushedRefs("", cmd), want)
	})
}

// TestPushedRefsRefspecs checks that the refspec, not the checked out branch,
// decides what a push reports. main is in sync with origin in every case, so
// reading the checked out branch would report it each time.
func TestPushedRefsRefspecs(t *testing.T) {
	const otherSHA = "1111111111111111111111111111111111111111"
	dir := pushCheckout(t, "main", "git@github.com:grafana/sigil.git", "[remote \"fork\"]\n\turl = git@github.com:someone/sigil.git\n")
	writeFile(t, filepath.Join(dir, ".git/refs/heads/feat"), otherSHA+"\n")
	writeFile(t, filepath.Join(dir, ".git/refs/remotes/origin/feat"), otherSHA+"\n")
	writeFile(t, filepath.Join(dir, ".git/refs/remotes/origin/renamed"), headSHA+"\n")
	writeFile(t, filepath.Join(dir, ".git/refs/remotes/fork/main"), headSHA+"\n")
	main := Ref{Repo: "grafana/sigil", Branch: "main", SHA: headSHA}
	feat := Ref{Repo: "grafana/sigil", Branch: "feat", SHA: otherSHA}
	cases := []struct {
		command string
		want    []Ref
	}{
		{"git push", []Ref{main}},
		{"git push -u origin main", []Ref{main}},
		{"git push origin HEAD", []Ref{main}},
		{"git push -f origin +main", []Ref{main}},
		{"git push origin feat", []Ref{feat}},
		{"git push origin refs/heads/feat:refs/heads/feat", []Ref{feat}},
		{"git push origin main feat", []Ref{main, feat}},
		{"git push origin HEAD:renamed", []Ref{{Repo: "grafana/sigil", Branch: "renamed", SHA: headSHA}}},
		{"git push fork", []Ref{{Repo: "someone/sigil", Branch: "main", SHA: headSHA}}},
		{"git push --repo=fork", []Ref{{Repo: "someone/sigil", Branch: "main", SHA: headSHA}}},
		{"git push -o ci.skip origin feat", []Ref{feat}},
		{"git push -omerge_request.target=main origin feat", []Ref{feat}},
		{"git push -uo ci.skip origin feat", []Ref{feat}},
		{"git push --push-option=ci.skip origin feat", []Ref{feat}},
		{"git push --help", nil},
		{"git push -h", nil},
		{"git push origin ../../../x", nil},
		{"git push origin main:../x", nil},
		{"git push origin main:refs/heads/../x", nil},
		{"git push ../origin main", nil},
		{"git push origin .hidden", nil},
		{"git push origin main.lock", nil},
		{"git push origin 'a~1'", nil},
		{"git push origin --delete old", nil},
		{"git push -d origin old", nil},
		{"git push origin :old", nil},
		{"git push --tags", nil},
		{"git push origin v1.0.0", nil},
		{"git push origin refs/tags/v1.0.0", nil},
		{"git push --all origin", nil},
		{"git push --mirror", nil},
		{"git push -n origin main", nil},
		{"git push -nu origin main", nil},
		{"git push --dry-run", nil},
		{"git push origin 'refs/heads/*:refs/heads/*'", nil},
		{"git push https://github.com/grafana/sigil.git main", nil},
		{"git push origin x-$UNSET", nil},
		{`git push -q origin "$(git branch --show-current)" 2>&1 | tail -3`, []Ref{main}},
		{"git push -u origin $(git rev-parse --abbrev-ref HEAD) >/dev/null", []Ref{main}},
		{"git push origin `git symbolic-ref --short HEAD` 2> /dev/null", []Ref{main}},
		{"git push origin $(git rev-parse --show-toplevel)", nil},
		{"git push origin missing", nil},
		{"git push --repo=origin main", []Ref{main}},
		{"git push --repo fork main", []Ref{{Repo: "someone/sigil", Branch: "main", SHA: headSHA}}},
		{"git push --prune origin main", []Ref{main}},
		{"git push -q origin main &", []Ref{{Repo: "grafana/sigil", Branch: "main"}}},
		{"git push -q origin main 2>&1 | tail -1", []Ref{main}},
		{"git push -q origin main &>/dev/null", []Ref{main}},
		{"git push -q origin main && echo pushed &", []Ref{{Repo: "grafana/sigil", Branch: "main"}}},
		{"git push -q origin main | tail -1 &", []Ref{{Repo: "grafana/sigil", Branch: "main"}}},
		{"(git push -q origin main; echo done) &", []Ref{{Repo: "grafana/sigil", Branch: "main"}}},
		{"sleep 1 & git push -q origin main", []Ref{main}},
		{"git push -q origin main |& tail -1", []Ref{main}},
		{"(sleep 1 &); git push -q origin main", []Ref{main}},
		{"git push -q origin main &&\n  echo pushed &", []Ref{{Repo: "grafana/sigil", Branch: "main"}}},
		{"git push -q origin main |\n  tail -1 &", []Ref{{Repo: "grafana/sigil", Branch: "main"}}},
		{"git push -q origin main\nsleep 1 &", []Ref{main}},
	}
	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			assertRefs(t, PushedRefs(dir, tc.command), tc.want)
		})
	}
}

// TestPushedRefsRefspecTargetsSameName checks that an explicit refspec
// without :dst updates the remote branch of the same name, while a bare push
// follows the upstream's name.
func TestPushedRefsRefspecTargetsSameName(t *testing.T) {
	dir := pushCheckout(t, "local", "git@github.com:grafana/sigil.git",
		"[branch \"local\"]\n\tremote = origin\n\tmerge = refs/heads/upstream-name\n")
	writeFile(t, filepath.Join(dir, ".git/refs/remotes/origin/upstream-name"), headSHA+"\n")
	upstream := []Ref{{Repo: "grafana/sigil", Branch: "upstream-name", SHA: headSHA}}
	same := []Ref{{Repo: "grafana/sigil", Branch: "local", SHA: headSHA}}
	assertRefs(t, PushedRefs(dir, "git push"), upstream)
	assertRefs(t, PushedRefs(dir, "git push origin HEAD"), same)
	assertRefs(t, PushedRefs(dir, "git push -u origin local"), same)
	assertRefs(t, PushedRefs(dir, "git push origin HEAD:upstream-name"), upstream)

	// With only the upstream in sync, a same-name push is not confirmed.
	if err := os.Remove(filepath.Join(dir, ".git/refs/remotes/origin/local")); err != nil {
		t.Fatal(err)
	}
	assertRefs(t, PushedRefs(dir, "git push origin HEAD"), nil)
}

// TestPushedRefsBranchSubstitutionInShellDir checks that a current-branch
// substitution names the branch of the shell's directory, where the shell
// expands it, not of the directory `git -C` pushes from.
func TestPushedRefsBranchSubstitutionInShellDir(t *testing.T) {
	shell := pushCheckout(t, "shell-branch", "git@github.com:grafana/one.git", "")
	other := pushCheckout(t, "other-branch", "git@github.com:grafana/two.git", "")
	writeFile(t, filepath.Join(other, ".git/refs/heads/shell-branch"), headSHA+"\n")
	writeFile(t, filepath.Join(other, ".git/refs/remotes/origin/shell-branch"), headSHA+"\n")
	cmd := `git -C ` + sh(other) + ` push origin "$(git branch --show-current)"`
	want := []Ref{{Repo: "grafana/two", Branch: "shell-branch", SHA: headSHA}}
	assertRefs(t, PushedRefs(shell, cmd), want)

	// In its own directory the substitution is the pushed branch.
	want = []Ref{{Repo: "grafana/two", Branch: "other-branch", SHA: headSHA}}
	assertRefs(t, PushedRefs(other, `git push origin "$(git branch --show-current)"`), want)

	// An unknown shell directory leaves the branch unknown.
	assertRefs(t, PushedRefs("", cmd), nil)

	// So does a missing one, rather than the branch of a checkout above it.
	missing := filepath.Join(shell, "no", "such", "dir")
	assertRefs(t, PushedRefs(missing, cmd), nil)
}

// TestPushedRefsAfterRealPush checks the file reads against what git itself
// leaves behind after `git push -q`, for a plain checkout and a worktree.
func TestPushedRefsAfterRealPush(t *testing.T) {
	requireGit(t)
	remote := t.TempDir()
	gitRun(t, remote, "init", "--bare", "--initial-branch=main")
	dir := initRepo(t)
	// insteadOf keeps a hosted URL in the config while pushing to the bare
	// repository on disk.
	gitRun(t, dir, "remote", "add", "origin", "https://github.com/fixture/repo.git")
	gitRun(t, dir, "config", "url."+remote+".insteadOf", "https://github.com/fixture/repo.git")

	gitRun(t, dir, "push", "-q", "-u", "origin", "main")
	want := []Ref{{Repo: "fixture/repo", Branch: "main", SHA: gitOut(t, dir, "rev-parse", "HEAD")}}
	assertRefs(t, PushedRefs(dir, "git push -q -u origin main"), want)

	gitRun(t, dir, "commit", "-q", "--allow-empty", "-m", "unpushed")
	assertRefs(t, PushedRefs(dir, "git push -q"), nil)

	gitRun(t, dir, "pack-refs", "--all")
	gitRun(t, dir, "push", "-q")
	want = []Ref{{Repo: "fixture/repo", Branch: "main", SHA: gitOut(t, dir, "rev-parse", "HEAD")}}
	assertRefs(t, PushedRefs(dir, "git push -q"), want)

	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, dir, "worktree", "add", "-q", "-b", "feat", wt)
	gitRun(t, wt, "commit", "-q", "--allow-empty", "-m", "feat")
	gitRun(t, wt, "push", "-q", "origin", "HEAD")
	want = []Ref{{Repo: "fixture/repo", Branch: "feat", SHA: gitOut(t, wt, "rev-parse", "HEAD")}}
	assertRefs(t, PushedRefs(t.TempDir(), "cd "+sh(wt)+" && git push -q origin HEAD"), want)
}

func TestPushedRefsOrOutput(t *testing.T) {
	setHome(t, "/home/agent")
	a := pushCheckout(t, "main", "git@github.com:grafana/one.git", "")
	b := pushCheckout(t, "feat", "git@github.com:grafana/two.git", "")
	// b moved on after its push, so only the output names it.
	writeFile(t, filepath.Join(b, ".git/refs/heads/feat"), staleSHA+"\n")
	cmd := "git -C " + sh(a) + " push && git -C " + sh(b) + " push"
	output := "To https://github.com/grafana/one.git\n   aaaa111..8f0063b  main -> main\n" +
		"To https://github.com/grafana/two.git\n   aaaa111..bbbb222  feat -> feat\n"
	want := []Ref{
		{Repo: "grafana/one", Branch: "main", SHA: headSHA},
		{Repo: "grafana/two", Branch: "feat", SHA: "bbbb222"},
	}
	assertRefs(t, PushedRefsOrOutput("/", cmd, output), want)
	assertRefs(t, PushedRefsOrOutput("/", "git status", ""), nil)
	// A dry run prints the same lines without pushing.
	assertRefs(t, PushedRefsOrOutput("/", "git -C "+sh(b)+" push --dry-run", output), nil)
}

func TestPushOutputRefs(t *testing.T) {
	output := "To https://github.com/grafana/one.git\n   aaaa111..bbbb222  feat -> feat\n"
	want := []Ref{{Repo: "grafana/one", Branch: "feat", SHA: "bbbb222"}}
	cases := []struct {
		name, command string
		want          []Ref
	}{
		{"push", "git push origin feat", want},
		{"directory the parser cannot follow", `cd "$(mktemp -d)" && git push`, want},
		{"git -C an unknown directory", `git -C "$DIR" push`, want},
		{"refspec the parser cannot follow", `git push origin "$SHA:refs/heads/feat"`, want},
		{"another repository", "git --git-dir=/x/.git push", want},
		{"env GIT_DIR", "env GIT_DIR=/x/.git git push", want},
		{"bash -c", `bash -c "git push origin feat"`, want},
		{"sh -lc", `sh -lc 'cd /x && git push'`, want},
		{"bash -o pipefail -c", `bash -o pipefail -c 'git push 2>&1 | tail -2'`, want},
		{"eval", `eval git push origin feat`, want},
		{"dry run inside bash -c", `bash -c 'git push -n origin feat'`, nil},
		{"bash -c that runs no push", `bash -c 'cat push.log'`, nil},
		{"argument that could expand to a flag", "git push -u origin $FLAGS", nil},
		{"eval sees a dry run in a variable", `F=--dry-run; eval 'git push $F origin feat'`, nil},
		{"eval sees this shell's variables", `R=origin; eval 'git push $R feat'`, want},
		{"bash -c does not see this shell's variables", `F=-n bash -c 'git push $F origin feat'`, nil},
		{"bash -c positional arguments", `bash -c 'git push "$@"' _ -n origin feat`, nil},
		{"literal dash before an expansion", `git push -$F origin feat`, nil},
		{"long option from an expansion", `git push --$F origin feat`, nil},
		{"dry run with a computed value", `git push --dry-run=$F origin feat`, nil},
		{"push option with a computed value", `git push --push-option=$OPT origin feat`, want},
		{"-o with a computed value", `git push -o$OPT origin feat`, want},
		{"short cluster before an expansion", `git push -u$F origin feat`, nil},
		{"exported remote", `export R=origin; git push $R feat`, want},
		{"declared remote", `declare R=origin; git push $R feat`, want},
		{"remote exported in a subshell stays there", `(export R=origin); git push $R feat`, nil},
		{"unset remote", `R=origin; unset R; git push $R feat`, nil},
		{"export run through env sets nothing", `env X=1 export R=origin; git push $R feat`, nil},
		{"dry run", "git push --dry-run origin feat", nil},
		{"short dry run", "git push -n origin feat", nil},
		{"dry run in a cluster", "git push -nu origin feat", nil},
		{"dry run from a variable", "F=--dry-run; git push $F origin feat", nil},
		{"dry run next to a push", "git push origin a && git push -n origin feat", nil},
		{"-o value is not a flag", "git push -o ci.skip -u origin feat", want},
		{"-o attached value is not a flag", "git push -onotify=no origin feat", want},
		{"push option value is not a flag", "git push --push-option -n origin feat", want},
		{"no git push", "cat push.log", nil},
		{"push is not the subcommand", "git log --grep push", nil},
		{"echoed", "echo git push", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertRefs(t, PushOutputRefs(tc.command, output), tc.want)
		})
	}
}

func TestPushDirs(t *testing.T) {
	setHome(t, osPath("/home/agent"))
	cases := []struct {
		name, cwd, command string
		want               []string
	}{
		{"plain push", "/repo", "git push", []string{"/repo"}},
		{"no push", "/repo", "git status; ls", nil},
		{"relative cwd is unknown", "repo", "git push", nil},
		{"absolute cd", "/repo", "cd /other && git push -q", []string{"/other"}},
		{"relative cd", "/work/a", "cd ../b && git push", []string{"/work/b"}},
		{"home cd", "/repo", "cd ~/src/x && git push", []string{"/home/agent/src/x"}},
		{"bare cd goes home", "/repo", "cd; git push", []string{"/home/agent"}},
		{"git -C absolute", "/repo", "git -C /other push", []string{"/other"}},
		{"git -C relative and repeated", "/work", "git -C a -C b push", []string{"/work/a/b"}},
		{"global options before push", "/repo", "git -c core.pager=cat --no-pager push", []string{"/repo"}},
		{"push is a git subcommand", "/repo", "git log --grep push", nil},
		{"not git", "/repo", "echo git push", nil},
		{"wrappers", "/repo", "timeout 180 git push && env -u X FOO=1 git -C /b push", []string{"/repo", "/b"}},
		{"env assignment in front", "/repo", "GIT_TERMINAL_PROMPT=0 git push", []string{"/repo"}},
		{"nice without niceness", "/repo", "nice git push", []string{"/repo"}},
		{"inside a loop", "/repo", "for b in a c; do git push -q -u origin x-$b; done", []string{"/repo"}},
		{"inside a branch", "/repo", "if true; then git -C /b push; fi", []string{"/b"}},
		{"variable", "/repo", "S=/tmp/work; cd \"$S/deploy\" && git push", []string{"/tmp/work/deploy"}},
		{"braced variable", "/repo", "S=/tmp/x\ngit -C ${S} push", []string{"/tmp/x"}},
		{"assignment in front does not persist", "/repo", "S=/tmp/x true; cd $S && git push", nil},
		{"unknown variable", "/repo", "cd $UNSET && git push", nil},
		{"command substitution", "/repo", "cd $(git rev-parse --show-toplevel) && git push", nil},
		{"backticks", "/repo", "cd `pwd` && git push", nil},
		{"cd dash", "/repo", "cd - && git push", nil},
		{"absolute -C after unknown cd", "/repo", "cd $X; git -C /abs push", []string{"/abs"}},
		{"subshell restores cwd", "/repo", "(cd /other && git push) && git push", []string{"/other", "/repo"}},
		{"pushd", "/repo", "pushd /other >/dev/null && git push && popd", []string{"/other"}},
		{"popd returns to the previous directory", "/repo", "pushd /other && popd && git push", []string{"/repo"}},
		{"nested pushd", "/repo", "pushd /a; pushd /b; popd; git push", []string{"/a"}},
		{"popd with an empty stack", "/repo", "popd; git push", nil},
		{"bare pushd swaps", "/repo", "pushd /a; pushd; git push", nil},
		{"subshell restores the pushd stack", "/repo", "pushd /a; (pushd /b); popd; git push", []string{"/repo"}},
		{"subshell restores an emptied pushd stack", "/repo", "pushd /a; (popd); popd; git push", []string{"/repo"}},
		{"env -C", "/repo", "env -C /other git push -q", []string{"/other"}},
		{"env --chdir and a relative git -C", "/work", "env --chdir=a FOO=1 git -C b push", []string{"/work/a/b"}},
		{"env -C with an unknown directory", "/repo", "env -C $X git push", nil},
		{"env -S is not followed", "/repo", "env -S 'git push' true", nil},
		{"--git-dir", "/repo", "git --git-dir=/other/.git push", nil},
		{"--git-dir with a separate value", "/repo", "git --git-dir /other/.git push", nil},
		{"GIT_DIR in front", "/repo", "GIT_DIR=/other/.git git push", nil},
		{"GIT_DIR in front reaches one command", "/repo", "GIT_DIR=/other/.git git fetch; git push", []string{"/repo"}},
		{"env GIT_DIR", "/repo", "env GIT_DIR=/other/.git git push", nil},
		{"exported GIT_DIR", "/repo", "export GIT_DIR=/other/.git; git push", nil},
		{"exported unknown GIT_DIR", "/repo", "export GIT_DIR=$X; git push", nil},
		{"unset GIT_DIR", "/repo", "export GIT_DIR=/other/.git; unset GIT_DIR; git push", []string{"/repo"}},
		{"GIT_DIR exported in a subshell", "/repo", "(export GIT_DIR=/other/.git; git push); git push", []string{"/repo"}},
		{"unexported GIT_DIR", "/repo", "GIT_DIR=/other/.git; git push", []string{"/repo"}},
		{"GIT_DIR exported after it is set", "/repo", "GIT_DIR=/other/.git; export GIT_DIR; git push", nil},
		{"declare -x GIT_DIR", "/repo", "declare -x GIT_DIR=/other/.git; git push", nil},
		{"typeset -gx GIT_DIR", "/repo", "typeset -gx GIT_DIR=/other/.git; git push", nil},
		{"local -x GIT_DIR", "/repo", "local -x GIT_DIR=/other/.git; git push", nil},
		{"declare without -x does not export", "/repo", "declare GIT_DIR=/other/.git; git push", []string{"/repo"}},
		{"export -n removes the export", "/repo", "export GIT_DIR=/other/.git; export -n GIT_DIR; git push", []string{"/repo"}},
		{"declare +x removes the export", "/repo", "declare -x GIT_DIR=/other/.git; declare +x GIT_DIR; git push", []string{"/repo"}},
		{"env runs cd as a program", "/repo", "env GIT_DIR=/other/.git cd /other; git push", []string{"/repo"}},
		{"env assignment does not change the shell", "/repo", "env FOO=1 cd /other && git push", []string{"/repo"}},
		{"timeout runs cd as a program", "/repo", "timeout 5 cd /other; git push", []string{"/repo"}},
		{"command runs the cd builtin", "/repo", "command cd /other && git push", []string{"/other"}},
		{"export options end at the first name", "/repo", "export GIT_DIR=/other/.git -n; git push", nil},
		{"declare value is not an option", "/repo", "declare -x GIT_DIR=/other/.git NOTE=+x; git push", nil},
		{"exported variable", "/repo", "export S=/tmp/x; cd $S && git push", []string{"/tmp/x"}},
		{"variable set in a subshell stays there", "/repo", "(S=/tmp/x); cd $S && git push", nil},
		{"variable exported in a subshell stays there", "/repo", "(export S=/tmp/x); cd $S && git push", nil},
		{"unset variable", "/repo", "S=/tmp/x; unset S; cd $S && git push", nil},
		{"unset -f keeps the variable", "/repo", "S=/tmp/x; unset -f S; cd $S && git push", []string{"/tmp/x"}},
		{"unset -f keeps GIT_DIR exported", "/repo", "export GIT_DIR=/other/.git; unset -f GIT_DIR; git push", nil},
		{"unset of an unknown name forgets variables", "/repo", "S=/tmp/x; unset $V; cd $S && git push", nil},
		{"arithmetic is no subshell", "/repo", "S=/tmp/x; (( n = 1 )); cd $S && git push", []string{"/tmp/x"}},
		{"arithmetic for loop", "/repo", "S=/tmp/x; for (( i = 0; i < 2; i++ )); do cd $S && git push; done", []string{"/tmp/x"}},
		{"single quotes", "/repo", "cd '/with space' && git push", []string{"/with space"}},
		{"escaped space", "/repo", `cd /with\ space && git push`, []string{"/with space"}},
		{"line continuation", "/repo", "git \\\n  push", []string{"/repo"}},
		{"comment", "/repo", "# git push\ngit status", nil},
		{"duplicates", "/repo", "git push; git push", []string{"/repo"}},
		{"redirect with ampersand", "/repo", "git push -q 2>&1 | grep -v remote", []string{"/repo"}},
		{"background push", "/repo", "git push -q & wait", []string{"/repo"}},
		{
			"heredoc body with apostrophe",
			"/repo",
			"git commit -q -F - <<'EOF'\nfix: don't drop the ref\n\ncd /nowhere\nEOF\ncd /other && git push -q",
			[]string{"/other"},
		},
		{
			"indented heredoc",
			"/repo",
			"cat <<-EOF > msg\n\tit's here\n\tEOF\ngit push",
			[]string{"/repo"},
		},
		{"here-string is not a heredoc", "/repo", "cat <<< 'x'\ngit push", []string{"/repo"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cwd, command := osPath(tc.cwd), osPath(tc.command)
			var want []string
			for _, w := range tc.want {
				want = append(want, filepath.FromSlash(osPath(w)))
			}
			got := pushDirs(cwd, command)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("pushDirs(%q, %q) = %q, want %q", cwd, command, got, want)
			}
		})
	}
}

func TestParsePushOutput(t *testing.T) {
	cases := []struct {
		name, output string
		want         []Ref
	}{
		{
			name: "fast-forward from HEAD",
			output: "To https://github.com/grafana/stack-state-service.git\n" +
				"   55c2c04f..8f0063b6  HEAD -> ivana/agento11y-datasource-provisioning\n",
			want: []Ref{{Repo: "grafana/stack-state-service", Branch: "ivana/agento11y-datasource-provisioning", SHA: "8f0063b6"}},
		},
		{
			name: "new branch with remote chatter",
			output: "remote: \nremote: Create a pull request for 'feat' on GitHub by visiting:\n" +
				"remote:      https://github.com/grafana/agento11y/pull/new/feat\nremote: \n" +
				"To https://github.com/grafana/agento11y.git\n * [new branch]          feat -> feat\n" +
				"branch 'feat' set up to track 'origin/feat'.\n",
			want: []Ref{{Repo: "grafana/agento11y", Branch: "feat"}},
		},
		{
			name:   "forced update over ssh",
			output: "To github.com:grafana/sigil.git\r\n + 1a2b3c4...5d6e7f8 feat -> feat (forced update)\r\n",
			want:   []Ref{{Repo: "grafana/sigil", Branch: "feat", SHA: "5d6e7f8"}},
		},
		{
			name: "rejected and deleted refs and tags",
			output: "To https://github.com/grafana/sigil.git\n" +
				" ! [rejected]        main -> main (fetch first)\n" +
				" ! [remote rejected] x -> x (protected branch hook declined)\n" +
				" - [deleted]         old\n" +
				" * [new tag]         v1.0.0 -> v1.0.0\n" +
				"   aaaa111..bbbb222  refs/heads/keep -> refs/heads/keep\n" +
				"error: failed to push some refs to 'https://github.com/grafana/sigil.git'\n",
			want: []Ref{{Repo: "grafana/sigil", Branch: "keep", SHA: "bbbb222"}},
		},
		{
			name: "two remotes",
			output: "To https://github.com/grafana/one.git\n   aaaa111..bbbb222  main -> main\n" +
				"To https://github.com/grafana/two.git\n * [new branch]      x -> y\n",
			want: []Ref{{Repo: "grafana/one", Branch: "main", SHA: "bbbb222"}, {Repo: "grafana/two", Branch: "y"}},
		},
		{
			name: "porcelain",
			output: "To https://github.com/grafana/sigil.git\n" +
				"*\trefs/heads/feat:refs/heads/feat\t[new branch]\n" +
				" \trefs/heads/main:refs/heads/main\taaaa111..bbbb222\n" +
				"!\trefs/heads/x:refs/heads/x\t[rejected] (non-fast-forward)\nDone\n",
			want: []Ref{{Repo: "grafana/sigil", Branch: "feat"}, {Repo: "grafana/sigil", Branch: "main", SHA: "bbbb222"}},
		},
		{
			name:   "local remote",
			output: "To /srv/git/sigil.git\n   aaaa111..bbbb222  main -> main\n",
		},
		{
			name:   "ref line without a remote",
			output: "   aaaa111..bbbb222  main -> main\n",
		},
		{
			name:   "quiet push prints nothing",
			output: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertRefs(t, ParsePushOutput(tc.output), tc.want)
		})
	}
}

func TestReadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	writeFile(t, path, "# comment\n[Remote \"Origin\"]\n\tURL = \"git@github.com:org/repo.git\" ; note\n"+
		"[remote]\n\tpushDefault = fork\n[branch.Feat]\n\tremote = origin\n[core]\n\tbare\n")
	got := readConfig(path)
	want := map[string]string{
		"remote.Origin.url":  "git@github.com:org/repo.git",
		"remote.pushdefault": "fork",
		"branch.feat.remote": "origin",
		"core.bare":          "true",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("readConfig = %v, want %v", got, want)
	}
}

func TestRefString(t *testing.T) {
	if got := (Ref{Repo: "o/n", Branch: "b/c", SHA: "abc"}).String(); got != "o/n:b/c@abc" {
		t.Fatalf("String with SHA = %q", got)
	}
	if got := (Ref{Repo: "o/n", Branch: "b"}).String(); got != "o/n:b@" {
		t.Fatalf("String without SHA = %q", got)
	}
}

func TestParseRef(t *testing.T) {
	cases := []struct {
		value string
		want  Ref
		ok    bool
	}{
		{"o/n:b/c@abc", Ref{Repo: "o/n", Branch: "b/c", SHA: "abc"}, true},
		{"o/n:b@", Ref{Repo: "o/n", Branch: "b"}, true},
		{"o/n:dependabot/npm_and_yarn/@types/node-20@", Ref{Repo: "o/n", Branch: "dependabot/npm_and_yarn/@types/node-20"}, true},
		{"o/n:@types/x@abc", Ref{Repo: "o/n", Branch: "@types/x", SHA: "abc"}, true},
		{"o/n:b", Ref{}, false},
		{"o/n:@abc", Ref{}, false},
		{":b@abc", Ref{}, false},
		{"b@abc", Ref{}, false},
		{"", Ref{}, false},
	}
	for _, tc := range cases {
		got, ok := ParseRef(tc.value)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseRef(%q) = %+v, %v; want %+v, %v", tc.value, got, ok, tc.want, tc.ok)
		}
		if ok && got.String() != tc.value {
			t.Errorf("ParseRef(%q).String() = %q", tc.value, got.String())
		}
	}
}

// pushDirs lists the directories of the pushes in command.
func pushDirs(cwd, command string) []string {
	var dirs []string
	for _, push := range pushCommands(cwd, command) {
		if !slices.Contains(dirs, push.dir) {
			dirs = append(dirs, push.dir)
		}
	}
	return dirs
}

// sh renders a filesystem path for a shell command. Windows agents run Git
// Bash, where an unquoted backslash is an escape, so paths use forward
// slashes there; filepath still reads `C:/...` as absolute.
func sh(path string) string {
	return filepath.ToSlash(path)
}

// posixAbsRe matches a POSIX absolute path at the start of a word.
var posixAbsRe = regexp.MustCompile(`(^|[\s'"=(])/`)

// osPath gives the POSIX absolute paths in a TestPushDirs case a drive on
// Windows, where `/repo` is not absolute, so the same cases run everywhere.
func osPath(s string) string {
	if runtime.GOOS != "windows" {
		return s
	}
	return posixAbsRe.ReplaceAllString(s, "${1}C:/")
}

func assertRefs(t *testing.T, got, want []Ref) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("refs = %+v, want %+v", got, want)
	}
}

func setHome(t *testing.T, home string) {
	t.Helper()
	restore := userHomeDir
	userHomeDir = func() (string, error) { return home, nil }
	t.Cleanup(func() { userHomeDir = restore })
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}
