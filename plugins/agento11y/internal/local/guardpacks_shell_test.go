package local

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStockShellPolicies(t *testing.T) {
	for _, tc := range []struct {
		pack, command  string
		deny, fallback bool
	}{
		{packDestructive, `echo "rm -rf ./src"`, false, false},
		{packDestructive, `echo "$(rm -rf ./src)"`, true, false},
		{packDestructive, `bash -c 'rm -rf ./src'`, true, false},
		{packDestructive, "cat <<'EOF'\nrm -rf ./src\nEOF", false, false},
		{packDestructive, "cat <<EOF\n$(rm -rf ./src)\nEOF", true, false},
		{packDestructive, "bash <<'EOF'\nrm -rf ./src\nEOF", true, false},
		{packDestructive, `rm -r -f ./src`, true, false},
		{packDestructive, `rm -- -rf`, false, false},
		// Incomplete analysis does not deny by itself. The lexer fallback does not
		// interpret these quoted payloads or secondary Bash evaluation contexts.
		{packDestructive, "echo 'rm -rf ./src'\r", false, true},
		{packDestructive, "echo 'rm -rf ./src'\x00", false, true},
		{packDestructive, `echo "rm -rf ./src`, false, true},
		{packDestructive, `python -c 'print("rm -rf ./src")'`, false, true},
		{packDestructive, `x='$(rm -rf ./src)'; echo "${x@P}"`, false, true},
		{packDestructive, `[[ 'a[$(rm -rf ./src)]' -eq 0 ]]`, false, true},
		{packDestructive, `[[ 0 -lt 'a[$(rm -rf ./src)]' ]]`, false, true},
		{packDestructive, `a=(); [[ -v 'a[$(rm -rf ./src)]' ]]`, false, true},
		{packDestructive, `declare -a 'a[$(rm -rf ./src)]=0'`, false, true},
		{packDestructive, `declare -a 'a=($(rm -rf ./src))'`, false, true},
		{packDestructive, `declare -a a='($(rm -rf ./src))'`, false, true},
		{packDestructive, `readonly -a 'a=($(rm -rf ./src))'`, false, true},
		{packDestructive, `ref='a[$(rm -rf ./src)]'; echo "${!ref}"`, false, true},
		{packDestructive, `git -c core.sshCommand='rm -rf ./src #' ls-remote ssh://example/repo`, false, true},
		{packDestructive, `git -ccore.sshCommand='rm -rf ./src #' ls-remote ssh://example/repo`, false, true},
		{packDestructive, `GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.sshCommand GIT_CONFIG_VALUE_0='rm -rf ./src #' git ls-remote ssh://example/repo`, false, true},
		{packDestructive, `git -c web.browser=test -c 'browser.test.cmd=rm -rf ./src #' web--browse /tmp/example`, false, true},
		{packDestructive, `git --exec-path -c 'core.sshCommand=rm -rf ./src #' status`, false, false},
		{packDestructive, `x='a[$(rm -rf ./src)]'; a[x]=0`, false, true},
		{packDestructive, `a=(); x='a[$(rm -rf ./src)]'; for (( i=x; i<0; i++ )); do :; done`, false, true},
		{packDestructive, `declare -i x='a[$(rm -rf ./src)]'`, false, true},
		{packDestructive, `typeset -i x='a[$(rm -rf ./src)]'`, false, true},
		{packDestructive, `printf -v 'a[$(rm -rf ./src)]' %s x`, false, true},
		{packDestructive, `printf '%s' 'a[$(rm -rf ./src)]'`, false, false},
		{packDestructive, `[[ 'a[$(rm -rf ./src)]' == literal ]]`, false, false},
		{packGit, `echo "git reset --hard"`, false, false},
		{packGit, `git reset --hard`, true, false},
		{packGit, "bash <<'END'; echo done\ngit reset --hard\nEND\n", true, false},
		{packGit, "cat <<END; echo done\n$(git reset --hard)\nEND\n", true, false},
		{packGit, "cat <<'END'; echo done\n$(git reset --hard)\nEND\n", false, false},
		{packGit, `bash -n <<< 'git reset --hard'`, false, false},
		{packGit, `bash -n -c 'git branch -df old'`, false, false},
		{packGit, `bash -n +n -c 'git branch -df old'`, true, false},
		{packGit, `bash -n <<< "$(git reset --hard)"`, true, false},
		{packGit, "bash -n <<END; echo done\n$(git reset --hard)\nEND\n", true, false},
		{packGit, `git clean -n -f`, false, false},
		{packGit, `git clean -e -n -f`, true, false},
		{packGit, `git clean -n -f --no-dry-run`, true, false},
		{packGit, `git clean --dry-run --force --no-dry-run`, true, false},
		{packGit, `git clean --no-dry-run -f -n`, false, false},
		{packGit, `git clean -nf --no-dry-r`, false, true},
		{packGit, `HOME=--no-dry-run; git clean -nf "$HOME"`, false, true},
		{packGit, `HOME=--no-dry-run; git clean -nf -- "$HOME"`, false, false},
		{packGit, `pattern=; git clean -e $pattern -n -f`, true, true},
		{packGit, `pattern=; git clean --exclude $pattern --dry-run --force`, true, true},
		{packGit, `git clean -e "$pattern" -n -f`, true, true},
		{packGit, `dir='. reset --hard'; git -C $dir HEAD`, false, true},
		{packGit, `git --git-dir "$dir" reset --hard`, true, true},
		{packGit, `git -C ./repo push --force`, true, false},
		{packGit, `git push --force-with-lease`, false, false},
		{packGit, `git push -o --force`, false, false},
		{packGit, `git restore file.go`, true, false},
		{packGit, `git restore --staged file.go`, false, false},
		{packGit, `git restore --staged --worktree file.go`, true, false},
		{packGit, `git restore --pathspec-from-file=-`, true, false},
		{packGit, `git checkout .`, true, false},
		{packGit, `git checkout './*'`, true, false},
		{packGit, `git checkout -f feature`, true, false},
		{packGit, `git checkout feature`, false, false},
		{packGit, `git checkout file.go`, false, false},
		{packGit, `git switch --discard-changes feature`, true, false},
		{packGit, `git switch -f feature`, true, false},
		{packGit, `git switch feature`, false, false},
		{packGit, `git stash -m drop`, false, false},
		{packGit, `git stash -- clear`, false, false},
		{packGit, `git stash drop`, true, false},
		{packGit, `git stash clear`, true, false},
		{packGit, `git branch --delete --force old`, true, false},
		{packGit, `git branch -d -f old`, true, false},
		{packGit, `git branch -df old`, true, false},
		{packGit, `git branch --delete old`, false, false},
		{packGit, `git branch --force old`, false, false},
		{packGit, `git branch --delete --format --force`, false, false},
		{packGit, `git branch --delete -- --force`, false, false},
		{packGit, `git push origin +HEAD:main`, true, false},
		{packGit, `git push origin HEAD:main`, false, false},
		{packGit, `git push --force-if-includes origin HEAD:main`, false, false},
		{packPermissions, `chmod -R 755 /`, true, false},
		{packPermissions, `chmod -R 755 /.`, true, false},
		{packPermissions, `chown -R root '/.'`, true, false},
		{packPermissions, `chmod -R 755 /./project`, false, false},
		{packPermissions, `chmod -RH 755 "$HOME"`, true, true},
		{packPermissions, `chmod -R -x "$HOME"`, true, true},
		{packPermissions, `chmod -R -- -x "$HOME"`, true, false},
		{packPermissions, `chmod -R -w /`, true, false},
		{packPermissions, `chmod -R -wx /tmp/project`, false, false},
		{packPermissions, `chmod --reference=/tmp/file -R /`, true, false},
		{packPermissions, `chmod -R 755 /tmp; echo /`, false, false},
		{packPermissions, `chmod 0777 /`, true, false},
		{packPermissions, `chmod 000777 /`, true, false},
		{packPermissions, `chmod 0777 "$HOME"`, true, true},
		{packPermissions, `chmod -- 0777 "$HOME"`, true, false},
		{packPermissions, `chmod 0777 '$HOME'`, false, false},
		{packPermissions, `chmod 0777 /tmp/project`, false, false},
		{packPermissions, `chmod 0755 /`, false, false},
		{packPermissions, `chmod --reference=0777 /`, false, false},
		{packPermissions, `chmod 777 "$HOME"`, true, true},
		{packPermissions, `chmod -- 777 "$HOME"`, true, false},
		{packPermissions, `chmod -R 755 '$HOME'`, false, false},
		{packDisk, `dd if=/dev/zero of=/dev/sda`, true, false},
		{packDisk, `dd if=/dev/zero of=/tmp/image; echo of=/dev/sda`, false, false},
		{packDisk, `fdisk -l /dev/sda`, false, false},
		{packDisk, `fdisk /dev/sda`, true, false},
		{packDisk, `parted -l`, false, false},
		{packDisk, `parted /dev/sda print`, false, false},
		{packDisk, `parted /dev/sda`, true, false},
		{packDisk, `parted -s /dev/sda mklabel gpt`, true, false},
		{packDisk, `dd if=/dev/zero of=/dev/null`, false, false},
		{packDisk, `dd if=/dev/zero of=/dev/stdout`, false, false},
		{packDisk, `dd if=/dev/zero of=/dev/nvme0n1`, true, false},
		{packDisk, `dd if=/dev/zero of=/dev/disk2`, true, false},
		{packDisk, `fdisk --output -l /dev/sda`, true, false},
		{packDisk, `mkfs.ext4 /dev/sda`, true, false},
		{packDisk, `echo wipefs`, false, false},
		{packGit, `sh -c "git \$'reset' --hard"`, true, true},
		{packDestructive, `sh -c "rm \$'-rf' /"`, true, true},
		{packDestructive, `git bisect run rm -rf ./src`, true, true},
		{packDestructive, `git submodule foreach rm -rf .`, true, true},
		{packDestructive, `git rm -rf ./src`, true, true},
		{packPermissions, `chmod -R / -w`, true, false},
		{packPermissions, `chmod -R /. -x,ugo+rwx`, true, false},
		{packDisk, `coproc dd if=/dev/zero of=/dev/sda`, true, true},
		{packDestructive, `dash -c 'true &>/dev/null rm -rf ./src'`, true, true},
		{packDestructive, `./echo rm -rf ./src`, true, true},
		{packGit, `./true git reset --hard`, true, true},
		{packPermissions, `chmod --s 777 /`, true, true},
		{packPermissions, `chmod 777 / -w`, true, false},
	} {
		t.Run(tc.pack+"/"+tc.command, func(t *testing.T) {
			rule, err := packRule(tc.pack)
			require.NoError(t, err)
			data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
			require.NoError(t, err)
			engine := NewGuardsEngineFromContents("test.toml", data, nil)
			require.Empty(t, engine.Status().Errors)
			input, err := json.Marshal(map[string]string{"command": tc.command})
			require.NoError(t, err)
			resp, _, err := engine.EvaluateWithShellMetadata(context.Background(), packRequest("Bash", string(input)), []guardeval.ShellMetadata{{Dialect: "bash"}})
			require.NoError(t, err)
			assert.Equal(t, tc.deny, resp.Action == agento11y.HookActionDeny)
			require.Len(t, resp.Evaluations, 1)
			assert.Equal(t, tc.fallback, strings.Contains(resp.Evaluations[0].Explanation, "Bash parsing incomplete"), resp.Evaluations[0].Explanation)

			req := packRequest("Bash", string(input))
			unverified, _, err := engine.EvaluateWithShellMetadata(t.Context(), req, nil)
			require.NoError(t, err)
			legacy, _, err := guardeval.NewEngineFromContents("test.toml", data, nil).EvaluateWithTransform(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, legacy, unverified, "a call without metadata keeps the regex result")
		})
	}
}

func TestStockShellRecognition(t *testing.T) {
	// The lexer regex denies separate -n and -f; the parsed policy recognizes the dry run.
	const input = `{"command":"git clean -n -f"}`
	rule, err := packRule(packGit)
	require.NoError(t, err)
	data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
	require.NoError(t, err)
	on, off := true, false
	for _, tc := range []struct {
		name  string
		edit  func(*guardeval.Rule)
		toml  string
		stock bool
	}{
		{"unchanged", nil, "", true},
		{"enabled", func(r *guardeval.Rule) { r.Enabled = &on }, "", true},
		{"disabled", func(r *guardeval.Rule) { r.Enabled = &off }, "", true},
		{"empty match", func(r *guardeval.Rule) { r.Match = map[string]any{} }, "", true},
		{"match", func(r *guardeval.Rule) { r.Match = map[string]any{"agent_name": "*"} }, "", false},
		// EncodeRules trims the phase, and the engine reads it trimmed too.
		{"phase whitespace", func(r *guardeval.Rule) { r.Phase = " postflight " }, "", true},
		{"phase case", func(r *guardeval.Rule) { r.Phase = "Postflight" }, "", false},
		{"priority", func(r *guardeval.Rule) { r.Priority++ }, "", false},
		{"action case", func(r *guardeval.Rule) { r.ActionOnFail = "DENY" }, "", false},
		{"patterns", func(r *guardeval.Rule) {
			r.Evaluators = []guardeval.EvaluatorSpec{{Kind: "regex", Config: map[string]any{"target": "shell_command", "reject": true, "patterns": []any{`git\s+clean`}}}}
		}, "", false},
		{"top-level metadata", nil, "note = 'custom'\n", false},
		// The engine ignores unknown evaluator keys, so the rule is still the stock pack.
		{"evaluator metadata", nil, "[[rules.evaluators]]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edited := rule
			if tc.edit != nil {
				tc.edit(&edited)
			}
			saved, err := guardeval.EncodeRules([]guardeval.Rule{edited})
			require.NoError(t, err)
			switch {
			case strings.HasPrefix(tc.toml, "[["):
				saved = append(saved, []byte("note = 'custom'\n")...)
			case tc.toml != "":
				saved = []byte(strings.Replace(string(saved), "[[rules]]\n", "[[rules]]\n"+tc.toml, 1))
			}
			raw, err := guardeval.ParseRules(saved)
			require.NoError(t, err)
			decoded, errs := guardeval.DecodeRules(raw)
			require.Empty(t, errs)
			require.Len(t, decoded, 1)
			assert.Equal(t, tc.stock, classifyStockShellPolicy(decoded[0]) == guardeval.ShellPolicyGit)
			engine := NewGuardsEngineFromContents("saved", saved, nil)
			require.Empty(t, engine.Status().Errors)
			resp, _, err := engine.EvaluateWithShellMetadata(t.Context(), packRequest("Bash", input), []guardeval.ShellMetadata{{Dialect: "bash"}})
			require.NoError(t, err)
			if tc.name == "disabled" {
				assert.Empty(t, resp.Evaluations)
				return
			}
			assert.Equal(t, !tc.stock, resp.Action == agento11y.HookActionDeny, "Bash parsing only for the stock pack")
		})
	}
	for _, tc := range []struct {
		name     string
		engine   *guardeval.Engine
		metadata []guardeval.ShellMetadata
		deny     bool
	}{
		{"production", NewGuardsEngineFromContents("test", data, nil), []guardeval.ShellMetadata{{Dialect: "bash"}}, false},
		{"generic", guardeval.NewEngineFromContents("test", data, nil), []guardeval.ShellMetadata{{Dialect: "bash"}}, true},
		{"no metadata", NewGuardsEngineFromContents("test", data, nil), nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, _, err := tc.engine.EvaluateWithShellMetadata(context.Background(), packRequest("Bash", input), tc.metadata)
			require.NoError(t, err)
			assert.Equal(t, tc.deny, resp.Action == agento11y.HookActionDeny)
		})
	}
	for _, kind := range []string{"shell_policy", "shell_command"} {
		t.Run("unsupported kind/"+kind, func(t *testing.T) {
			invalid := strings.Replace(string(data), `kind = "regex"`, `kind = "`+kind+`"`, 1)
			engine := NewGuardsEngineFromContents("invalid", []byte(invalid), nil)
			require.Len(t, engine.Status().Errors, 1)
			assert.Contains(t, engine.Status().Errors[0], "not supported locally")
			assert.Zero(t, engine.Status().Enforcing)
		})
	}
}

func TestStockShellConcurrentRequests(t *testing.T) {
	rule, err := packRule(packDestructive)
	require.NoError(t, err)
	data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
	require.NoError(t, err)
	engine := NewGuardsEngineFromContents("test", data, nil)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			command := `echo "rm -rf ./src"`
			want := agento11y.HookActionAllow
			if i%2 == 0 {
				command = `rm -rf ./src`
				want = agento11y.HookActionDeny
			}
			input, err := json.Marshal(map[string]string{"command": command})
			assert.NoError(t, err)
			resp, _, err := engine.EvaluateWithShellMetadata(context.Background(), packRequest("Bash", string(input)), []guardeval.ShellMetadata{{Dialect: "bash"}})
			assert.NoError(t, err)
			assert.Equal(t, want, resp.Action)
		})
	}
	wg.Wait()
}
