package autotag

import (
	"log"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
)

// KeyPushes is the per-generation tag that lists the branches a generation's
// tool calls pushed, as space-separated `owner/name:branch@sha` values, with
// nothing after the `@` when the commit is unknown (see gitbranch.Ref). Agent Observability pairs each repository with its branch
// to find the session's pull requests, whichever checkout the push ran in.
//
// It is never a client tag. Client tags become metric labels, and a commit
// per value would make every push a new series.
const KeyPushes = "git.pushes"

// MaxPushes caps the values one generation carries. Most generations push at
// most a few branches, so the cap only bounds a runaway loop.
const MaxPushes = 20

// PushesEnabled reports whether a session reports KeyPushes. The values name
// repositories and branches, so they need the same opt-in as the repo and
// branch client tags: AGENTO11Y_AUTO_CODING_AGENT_TAGS on, and the names
// allowlist, when set, keeping both repo and branch.
//
// Hooks must not write to stderr, so pass the adapter logger (nil stays
// silent); Select documents what gets logged.
func PushesEnabled(look envconfig.Lookup, logger *log.Logger) bool {
	sel := Select(look, logger)
	return sel.Enabled[envconfig.AutoTagRepo] && sel.Enabled[envconfig.AutoTagBranch]
}

// AppendPushes adds refs to a KeyPushes value and returns the new value. A
// value already present is not repeated, and only the newest MaxPushes values
// are kept, because the latest push is the one a pull request shows. A ref
// that would not split back into its parts is left out (see packable).
func AppendPushes(value string, refs []gitbranch.Ref) string {
	values := strings.Fields(value)
	seen := make(map[string]bool, len(values)+len(refs))
	for _, v := range values {
		seen[v] = true
	}
	for _, ref := range refs {
		v := ref.String()
		if seen[v] || !packable(ref) {
			continue
		}
		seen[v] = true
		values = append(values, v)
	}
	if len(values) > MaxPushes {
		values = values[len(values)-MaxPushes:]
	}
	return strings.Join(values, " ")
}

// packable reports whether ref's value splits back into its parts: the repo
// before the first `:`, the branch up to the last `@`, and the commit after
// it. A branch cannot contain `:` and a commit cannot contain `@`, so only a
// repo with a `:` or a value with whitespace fails.
func packable(ref gitbranch.Ref) bool {
	return !strings.ContainsFunc(ref.String(), isSpace) && !strings.Contains(ref.Repo, ":")
}

func isSpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r'
}
