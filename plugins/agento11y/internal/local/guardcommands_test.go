package local

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGuardCommands(t *testing.T) {
	examples := map[string]map[string][]string{
		packGit: {
			"reset-hard":     {"git reset HEAD --hard"},
			"force-push":     {"git push --force", "git push -f origin main"},
			"push-ref":       {"git push origin +main"},
			"clean-force":    {"git clean -fd"},
			"checkout-path":  {"git checkout -- file"},
			"checkout-tree":  {"git checkout ."},
			"checkout-force": {"git checkout -f main"},
			"switch-force":   {"git switch -f main"},
			"restore":        {"git restore file", "git restore -S -W file", "git restore -W -S file", "git restore -SW file"},
			"stash-delete":   {"git stash drop", "git stash clear"},
			"branch-delete":  {"git branch -D old"},
		},
		packDestructive: {
			"rm-recursive-force": {"rm -rf build", "rm -fr build", "rm -f -r build", "rm --recursive --force build"},
		},
		packPermissions: {
			"chmod-recursive": {"chmod -R 755 /", "chmod --recursive 755 ~"},
			"chown-recursive": {"chown -R me $HOME"},
			"chmod-777":       {"chmod 777 ~"},
		},
		packDisk: {
			"dd-device": {"dd of=/dev/sda"},
			"mkfs":      {"mkfs /dev/sda", "mkfs.ext4 /dev/sda"},
			"wipefs":    {"wipefs /dev/sda"},
			"fdisk":     {"fdisk /dev/sda"},
			"parted":    {"parted /dev/sda", "parted /dev/sda mklabel gpt"},
		},
	}
	for _, pack := range catalogPacks() {
		t.Run(pack.ID, func(t *testing.T) {
			commands := guardCommands(pack.ID)
			require.Len(t, commands, len(examples[pack.ID]))
			var ids []string
			for _, command := range commands {
				require.Contains(t, examples[pack.ID], command.ID)
				require.NotContains(t, ids, command.ID)
				ids = append(ids, command.ID)
				require.NotEmpty(t, command.Label)
				require.NotEmpty(t, command.Explanation)
				require.NotEmpty(t, command.Patterns)
				payload, err := json.Marshal(command)
				require.NoError(t, err)
				var fields map[string]string
				require.NoError(t, json.Unmarshal(payload, &fields))
				assert.Equal(t, map[string]string{"id": command.ID, "label": command.Label, "explanation": command.Explanation}, fields)
			}
			stock, err := packRule(pack.ID)
			require.NoError(t, err)
			unmodified, err := selectedPackRule(pack.ID, nil)
			require.NoError(t, err)
			require.Equal(t, stock, unmodified)
			excluded, managed := managedPackRule(stock)
			require.True(t, managed)
			require.Nil(t, excluded)
			if len(commands) == 0 {
				_, err := selectedPackRule(pack.ID, []string{"force-push"})
				require.Error(t, err)
				return
			}
			off, err := selectedPackRule(pack.ID, ids)
			require.NoError(t, err)
			require.Zero(t, off)
			checkGuardCommandExamples(t, stock, examples[pack.ID], "")
			for _, skip := range ids {
				rule, err := selectedPackRule(pack.ID, []string{skip})
				require.NoError(t, err)
				checkGuardCommandExamples(t, rule, examples[pack.ID], skip)
			}
		})
	}
}

func checkGuardCommandExamples(t *testing.T, rule guardeval.Rule, examples map[string][]string, skip string) {
	t.Helper()
	var rules []guardeval.Rule
	if rule.RuleID != "" {
		rules = []guardeval.Rule{rule}
	}
	data, err := guardeval.EncodeRules(rules)
	require.NoError(t, err)
	engine := NewGuardsEngineFromContents("guards.toml", data, nil)
	require.Empty(t, engine.Status().Errors)
	for id, inputs := range examples {
		want := agento11y.HookActionDeny
		if id == skip {
			want = agento11y.HookActionAllow
		}
		for _, input := range inputs {
			args, err := json.Marshal(map[string]string{"command": input})
			require.NoError(t, err)
			assert.Equal(t, want, engine.Evaluate(packRequest("Bash", string(args))).Action, "excluded %q: %s", skip, input)
		}
	}
}

func TestSelectedPackRuleInvalid(t *testing.T) {
	for _, tc := range []struct {
		id       string
		excluded []string
	}{
		{"unknown", nil},
		{packGit, []string{""}},
		{packGit, []string{"force-push", "force-push"}},
		{packGit, []string{"force-push", "mkfs"}},
		{packDestructive, []string{"unknown"}},
	} {
		rule, err := selectedPackRule(tc.id, tc.excluded)
		require.Error(t, err, "%s: %v", tc.id, tc.excluded)
		require.Zero(t, rule)
	}
}

func TestManagedPackRuleRoundTrip(t *testing.T) {
	ids := []string{"restore", "force-push"}
	variant, err := selectedPackRule(packGit, ids)
	require.NoError(t, err)
	assert.Equal(t, []string{"restore", "force-push"}, ids)
	slices.Sort(ids)
	data, err := guardeval.EncodeRules([]guardeval.Rule{variant})
	require.NoError(t, err)
	raw, err := guardeval.ParseRules(data)
	require.NoError(t, err)
	rules, errs := guardeval.DecodeRules(raw)
	require.Empty(t, errs)
	require.Equal(t, []guardeval.Rule{variant}, rules)
	excluded, managed := managedPackRule(rules[0])
	require.True(t, managed)
	assert.Equal(t, ids, excluded)
	engine := guardeval.NewEngineFromContents("guards.toml", data, nil)
	require.Empty(t, engine.Status().Errors)
	assert.Equal(t, agento11y.HookActionAllow, engine.Evaluate(packRequest("Bash", `{"command":"git push -f"}`)).Action)
	assert.Equal(t, agento11y.HookActionDeny, engine.Evaluate(packRequest("Bash", `{"command":"git push +main"}`)).Action)

	updated, err := applyPackUpdates(rules, map[string]bool{packFiles: true})
	require.NoError(t, err)
	require.Equal(t, []guardeval.Rule{filesPackRule(), variant}, updated)
	removed, err := applyPackUpdates(updated, map[string]bool{packGit: false})
	require.NoError(t, err)
	restored, err := applyPackUpdates(removed, map[string]bool{packGit: true})
	require.NoError(t, err)
	stock, err := packRule(packGit)
	require.NoError(t, err)
	assert.Equal(t, []guardeval.Rule{filesPackRule(), stock}, restored)
}

func TestManagedPackRuleRejectsChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"no version", func(c map[string]any) { delete(c, "pack_version") }},
		{"unknown version", func(c map[string]any) { c["pack_version"] = "unknown" }},
		{"no choices", func(c map[string]any) { delete(c, "excluded_commands") }},
		{"invalid type", func(c map[string]any) { c["excluded_commands"] = []any{true} }},
		{"unknown", func(c map[string]any) { c["excluded_commands"] = []any{"unknown"} }},
		{"duplicate", func(c map[string]any) { c["excluded_commands"] = []any{"force-push", "force-push"} }},
		{"different choice", func(c map[string]any) { c["excluded_commands"] = []any{"push-ref"} }},
		{"edited patterns", func(c map[string]any) { c["patterns"].([]any)[0] = "other" }},
		{"extra metadata", func(c map[string]any) { c["custom"] = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule, err := selectedPackRule(packGit, []string{"force-push"})
			require.NoError(t, err)
			tc.change(rule.Evaluators[0].Config)
			excluded, managed := managedPackRule(rule)
			assert.False(t, managed)
			assert.Nil(t, excluded)
		})
	}
}

func TestManagedReleasedPacks(t *testing.T) {
	for _, snapshot := range releasedGuardPacks {
		raw, err := guardeval.ParseRules(snapshot)
		require.NoError(t, err)
		rules, errs := guardeval.DecodeRules(raw)
		require.Empty(t, errs)
		for _, rule := range rules {
			for _, enabled := range []*bool{nil, new(true), new(false)} {
				rule.Enabled = enabled
				excluded, managed := managedPackRule(rule)
				assert.Equal(t, enabled == nil || *enabled, managed, rule.RuleID)
				assert.Nil(t, excluded)
			}
			rule.Enabled = nil
			rule.Priority++
			_, managed := managedPackRule(rule)
			assert.False(t, managed, rule.RuleID)
		}
	}
}

func TestPacksFromRulesReplay(t *testing.T) {
	stock, err := packRule(packGit)
	require.NoError(t, err)
	variant, err := selectedPackRule(packGit, []string{"force-push"})
	require.NoError(t, err)
	variant.Enabled = new(true)
	disabled := variant
	disabled.Enabled = new(false)
	edited := stock
	edited.Match = map[string]any{"agent_name": "codex"}
	padded := stock
	padded.RuleID = " pack.git "
	data, err := json.Marshal(struct {
		guardeval.Rule
		ShortCircuit bool `json:"short_circuit"`
	}{variant, true})
	require.NoError(t, err)
	var metadata guardeval.Rule
	require.NoError(t, json.Unmarshal(data, &metadata))
	for _, tc := range []struct {
		name              string
		rules             []guardeval.Rule
		enabled, readOnly bool
		excluded          []string
	}{
		{"absent", nil, false, false, nil},
		{"stock", []guardeval.Rule{stock}, true, false, nil},
		{"selection", []guardeval.Rule{variant}, true, false, []string{"force-push"}},
		{"disabled", []guardeval.Rule{disabled}, false, true, nil},
		{"edited", []guardeval.Rule{edited}, true, true, nil},
		{"metadata", []guardeval.Rule{metadata}, true, true, nil},
		{"padded", []guardeval.Rule{padded}, true, true, nil},
		{"duplicate", []guardeval.Rule{variant, variant}, true, true, nil},
		{"disabled first", []guardeval.Rule{disabled, variant}, true, true, nil},
		{"disabled last", []guardeval.Rule{variant, disabled}, true, true, nil},
		{"both disabled", []guardeval.Rule{disabled, disabled}, false, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packs := packsFromRules(tc.rules)
			for i, want := range catalogPacks() {
				if want.ID == packGit {
					want.Enabled, want.ReadOnly, want.Excluded = tc.enabled, tc.readOnly, tc.excluded
				}
				assert.Equal(t, want, packs[i])
			}
		})
	}
}
