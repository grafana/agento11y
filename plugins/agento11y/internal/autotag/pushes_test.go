package autotag

import (
	"fmt"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
)

func TestPushesEnabled(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"switch unset", nil, false},
		{"switch off", map[string]string{envconfig.AutoTagsSuffix: "false"}, false},
		{"switch on", map[string]string{envconfig.AutoTagsSuffix: "true"}, true},
		{"all names", map[string]string{envconfig.AutoTagsSuffix: "true", envconfig.AutoTagNamesSuffix: "all"}, true},
		{"repo and branch", map[string]string{envconfig.AutoTagsSuffix: "1", envconfig.AutoTagNamesSuffix: "branch, repo"}, true},
		{"repo only", map[string]string{envconfig.AutoTagsSuffix: "true", envconfig.AutoTagNamesSuffix: "repo"}, false},
		{"user only", map[string]string{envconfig.AutoTagsSuffix: "true", envconfig.AutoTagNamesSuffix: "user"}, false},
		{"names without switch", map[string]string{envconfig.AutoTagNamesSuffix: "repo,branch"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PushesEnabled(lookupFrom(tc.env), nil); got != tc.want {
				t.Fatalf("PushesEnabled = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAppendPushes(t *testing.T) {
	a := gitbranch.Ref{Repo: "grafana/sigil", Branch: "feat", SHA: "abc123"}
	b := gitbranch.Ref{Repo: "grafana/deployment_tools", Branch: "main"}

	if got := AppendPushes("", nil); got != "" {
		t.Fatalf("empty = %q", got)
	}
	got := AppendPushes("", []gitbranch.Ref{a, b, a})
	if want := "grafana/sigil:feat@abc123 grafana/deployment_tools:main@"; got != want {
		t.Fatalf("first append = %q, want %q", got, want)
	}
	got = AppendPushes(got, []gitbranch.Ref{b, {Repo: "grafana/sigil", Branch: "feat", SHA: "def456"}})
	if want := "grafana/sigil:feat@abc123 grafana/deployment_tools:main@ grafana/sigil:feat@def456"; got != want {
		t.Fatalf("second append = %q, want %q", got, want)
	}
	if got := AppendPushes("", []gitbranch.Ref{{Repo: "o/has space", Branch: "b"}}); got != "" {
		t.Fatalf("whitespace ref kept: %q", got)
	}
	if got := AppendPushes("", []gitbranch.Ref{{Repo: "o:n/x", Branch: "b"}}); got != "" {
		t.Fatalf("repo with a colon kept: %q", got)
	}
	// A value always carries its `@`, so a branch with one still splits at
	// the last `@`.
	got = AppendPushes("", []gitbranch.Ref{
		{Repo: "o/n", Branch: "dependabot/npm_and_yarn/@types/node-20"},
		{Repo: "o/n", Branch: "fix@abc1234"},
		{Repo: "o/n", Branch: "user@feature", SHA: "abc123"},
	})
	if want := "o/n:dependabot/npm_and_yarn/@types/node-20@ o/n:fix@abc1234@ o/n:user@feature@abc123"; got != want {
		t.Fatalf("branches with @ = %q, want %q", got, want)
	}

	var refs []gitbranch.Ref
	for i := range MaxPushes + 5 {
		refs = append(refs, gitbranch.Ref{Repo: "o/n", Branch: fmt.Sprintf("b%d", i)})
	}
	values := strings.Fields(AppendPushes("", refs))
	if len(values) != MaxPushes || values[0] != "o/n:b5@" || values[MaxPushes-1] != fmt.Sprintf("o/n:b%d@", MaxPushes+4) {
		t.Fatalf("cap kept %d values from %q to %q, want the newest %d", len(values), values[0], values[len(values)-1], MaxPushes)
	}
}
