package local

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/require"
)

// shellCorpus holds everyday shell commands, blocked commands behind
// wrappers, and quoting tricks, each with the shell packs that deny it (want)
// and the packs v0.52 denied it with (release). A change to what the packs
// deny shows up in review as a change to this file. Set UPDATE_GOLDENS=1 to
// rewrite want; release stays as v0.52 judged it. A command v0.52 denied that
// the packs now allow fails the test unless its intended note says why, which
// UPDATE_GOLDENS never writes. Differences between Bash parsing and regex
// matching require an explicit parsed_allow or parsed_deny entry.
const shellCorpus = "testdata/shell-corpus.jsonl"

type shellCorpusCase struct {
	Command  string   `json:"command"`
	Source   string   `json:"source"`
	Release  []string `json:"release,omitempty"`
	Want     []string `json:"want,omitempty"`
	Intended string   `json:"intended,omitempty"`
	// ParsedAllow lists packs whose regex denies the command and whose Bash
	// parsing is meant to allow it, such as a quoted mention.
	ParsedAllow []string `json:"parsed_allow,omitempty"`
	ParsedDeny  []string `json:"parsed_deny,omitempty"`
}

func TestShellPackCorpus(t *testing.T) {
	ids := []string{packGit, packDestructive, packPermissions, packDisk, packFiles}
	engines := make([]*guardeval.Engine, len(ids))
	stockEngines := make([]*guardeval.Engine, len(ids))
	for i, id := range ids {
		rule, err := packRule(id)
		require.NoError(t, err)
		data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
		require.NoError(t, err)
		engines[i] = guardeval.NewEngineFromContents("guards.toml", data, nil)
		stockEngines[i] = NewGuardsEngineFromContents("guards.toml", data, nil)
		require.Empty(t, engines[i].Status().Errors)
		require.Empty(t, stockEngines[i].Status().Errors)
	}
	data, err := os.ReadFile(shellCorpus)
	require.NoError(t, err)
	update := os.Getenv("UPDATE_GOLDENS") == "1"
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	changed := 0
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
		var c shellCorpusCase
		require.NoError(t, json.Unmarshal(line, &c))
		input, err := json.Marshal(map[string]string{"command": c.Command})
		require.NoError(t, err)
		var got, parsedAllow, parsedDeny []string
		for i, id := range ids {
			req := packRequest("Bash", string(input))
			legacy := engines[i].Evaluate(req)
			stock := stockEngines[i].Evaluate(req)
			require.Equal(t, legacy, stock, "%s without shell metadata: %q", id, c.Command)
			parsed, _, err := stockEngines[i].EvaluateWithShellMetadata(t.Context(), req, []guardeval.ShellMetadata{{Dialect: "bash"}})
			require.NoError(t, err)
			if legacy.Action == agento11y.HookActionDeny {
				got = append(got, id)
				if parsed.Action != agento11y.HookActionDeny {
					parsedAllow = append(parsedAllow, id)
				}
			} else if parsed.Action == agento11y.HookActionDeny {
				parsedDeny = append(parsedDeny, id)
			}
		}
		if !slices.Equal(parsedAllow, c.ParsedAllow) {
			t.Errorf("%q: Bash parsing allows %v that regex denies, want parsed_allow %v", c.Command, parsedAllow, c.ParsedAllow)
		}
		if !slices.Equal(parsedDeny, c.ParsedDeny) {
			t.Errorf("%q: Bash parsing denies %v that regex allows, want parsed_deny %v", c.Command, parsedDeny, c.ParsedDeny)
		}
		for _, id := range c.Release {
			if !slices.Contains(got, id) && c.Intended == "" {
				t.Errorf("%q: v0.52's %s pack denied it and it is now allowed; add an intended note", c.Command, id)
			}
		}
		if !slices.Equal(got, c.Want) {
			if changed++; !update && changed <= 20 {
				t.Errorf("%q: denied by %v, want %v", c.Command, got, c.Want)
			}
		}
		c.Want = got
		require.NoError(t, enc.Encode(c))
	}
	if update {
		require.NoError(t, os.WriteFile(shellCorpus, out.Bytes(), 0o644))
		return
	}
	require.Zero(t, changed, "verdicts changed; run with UPDATE_GOLDENS=1 and review the diff")
}
