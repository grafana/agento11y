package local

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/require"
)

const replayForwardConfig = `AGENTO11Y_LOCAL_FORWARD=true
AGENTO11Y_ENDPOINT=https://example.com
AGENTO11Y_AUTH_TENANT_ID=42
AGENTO11Y_AUTH_TOKEN=example
`

func forcePushID(t *testing.T) string {
	t.Helper()
	for _, group := range guardCommands(packGit) {
		if slices.Contains(group.Patterns, gitPatterns[1]) {
			return group.ID
		}
	}
	t.Fatal("missing force push group")
	return ""
}

func TestGuardProposal(t *testing.T) {
	s, path, env := newGuardsServer(t)
	t.Cleanup(s.Close)
	require.NoError(t, os.WriteFile(env, []byte("AGENTO11Y_GUARDS_ENABLED=true\n"), 0600))
	stock, err := packRule(packGit)
	require.NoError(t, err)
	data, err := guardeval.EncodeRules([]guardeval.Rule{stock})
	require.NoError(t, err)
	data = append(data, []byte(`
[[rules]]
rule_id = "other"
priority = 9999
short_circuit = true
tool_filter.blocked_names = ["Bash"]
[[rules]]
rule_id = "pack.future"
enabled = false
priority = 0
match.tags.project = "example"
selector = {team = "platform", accuracy = 1, updated = "2026-12-16T12:00:00Z"}
`)...)
	require.NoError(t, os.WriteFile(path, data, 0600))
	live := s.localEngine()
	snap, err := s.guardSnapshot()
	require.NoError(t, err)
	draft := guardDraft{Enabled: true, Edits: map[string]guardEdit{packGit: {Enabled: true, Excluded: []string{forcePushID(t)}}}}
	proposal, err := snap.buildProposal(draft)
	require.NoError(t, err)
	req := packRequest("Bash", `{"command":"git push --force"}`)
	for engine, want := range map[*guardeval.Engine]string{proposal.current: "pack.git", proposal.proposed: "other"} {
		resp, _, err := engine.EvaluateWithTransform(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, want, resp.RuleID)
		require.Equal(t, "deny", string(resp.Action))
	}
	require.Same(t, live, s.localEngine())
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, got)
	require.NoError(t, os.WriteFile(path, proposal.data, 0600))
	variant, err := s.guardSnapshot()
	require.NoError(t, err)
	require.NotEqual(t, snap.revision, variant.revision)
	draft.Edits[packGit] = guardEdit{Enabled: true}
	restored, err := variant.buildProposal(draft)
	require.NoError(t, err)
	want, err := guardeval.EncodeRules(snap.rules)
	require.NoError(t, err)
	require.Equal(t, string(want), string(restored.data))
	for _, tc := range []struct {
		name, source string
		want         error
	}{
		{"disabled", "[[rules]]\nrule_id='pack.git'\nenabled=false\n", errGuardEdit},
		{"hand edited", "[[rules]]\nrule_id='pack.git'\ntool_filter.blocked_names=['Write']\n", errGuardEdit},
		{"empty list", "rules=[]\n", nil},
		{"top level settings", "version=1\n", errGuardLoss},
		{"duplicate match key", "[[rules]]\nrule_id='mine'\nmatch.tags.team='one'\nmatch.'tags.team'='two'\n", errGuardLoss},
		{"timestamp to string", "[[rules]]\nrule_id='mine'\nupdated=2026-12-16T12:00:00Z\n", errGuardLoss},
		{"float to integer", "[[rules]]\nrule_id='mine'\nselector.accuracy=1.0\n", errGuardLoss},
		{"unknown nested fields", "[[rules]]\nrule_id='mine'\ntool_filter.blocked_names=['Write']\ntool_filter.future=true\n", errGuardLoss},
		{"invalid regex", "[[rules]]\nrule_id='mine'\n[[rules.evaluators]]\nkind='regex'\nconfig.patterns=['[']\n", errGuardSnapshot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte(tc.source), 0600))
			base, err := s.guardSnapshot()
			require.NoError(t, err)
			_, err = base.buildProposal(draft)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestGuardProposalPreservesReleasedPackEligibility(t *testing.T) {
	s, path, _ := newGuardsServer(t)
	t.Cleanup(s.Close)
	raw, err := guardeval.ParseRules(legacyGuardPacks)
	require.NoError(t, err)
	rules, errs := guardeval.DecodeRules(raw)
	require.Empty(t, errs)
	git := slices.IndexFunc(rules, func(r guardeval.Rule) bool { return r.RuleID == "pack.git" })
	require.NotEqual(t, -1, git)
	data, err := guardeval.EncodeRules([]guardeval.Rule{rules[git]})
	require.NoError(t, err)
	draft := guardDraft{Enabled: true, Edits: map[string]guardEdit{packDisk: {Enabled: true}}}
	req := packRequest("Bash", `{"command":"git restore src/main.go"}`)
	for _, tc := range []struct {
		name, phase, action string
		want                error
	}{
		{"released", `phase = "postflight"`, "deny", nil},
		{"missing phase", "", "allow", errGuardLoss},
		{"empty phase with explicit enablement", "enabled = true\nphase = ''", "allow", errGuardLoss},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := strings.Replace(string(data), `phase = "postflight"`, tc.phase, 1)
			require.NoError(t, os.WriteFile(path, []byte(source), 0600))
			snap, err := s.guardSnapshot()
			require.NoError(t, err)
			require.Equal(t, tc.action, string(s.localEngine().Evaluate(req).Action))
			proposal, err := snap.buildProposal(draft)
			require.ErrorIs(t, err, tc.want)
			if err == nil {
				require.Equal(t, tc.action, string(proposal.proposed.Evaluate(req).Action))
			}
		})
	}
}

func TestGuardProposalForwarding(t *testing.T) {
	s, _, env := newGuardsServer(t)
	t.Cleanup(s.Close)
	snap, err := s.guardSnapshot()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(env, []byte(replayForwardConfig), 0600))
	next, err := s.guardSnapshot()
	require.NoError(t, err)
	require.NotEqual(t, snap.revision, next.revision)
	proposal, err := next.buildProposal(guardDraft{Enabled: true})
	require.NoError(t, err)
	require.True(t, proposal.review.EnableMaster)
	require.True(t, proposal.review.NewForwarding)

	require.NoError(t, os.WriteFile(env, []byte(replayForwardConfig+"AGENTO11Y_GUARDS_ENABLED=true\n"), 0600))
	enabled, err := s.guardSnapshot()
	require.NoError(t, err)
	proposal, err = enabled.buildProposal(guardDraft{Enabled: true, Edits: map[string]guardEdit{packDisk: {Enabled: true}}})
	require.NoError(t, err)
	require.True(t, proposal.review.Forwarding)
	require.False(t, proposal.review.NewForwarding)
}
