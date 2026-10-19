package local

import (
	"bytes"

	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
)

// stockShellProfiles names the stock packs that Bash parsing can judge.
var stockShellProfiles = map[string]guardeval.ShellPolicyProfile{
	packGit:         guardeval.ShellPolicyGit,
	packDestructive: guardeval.ShellPolicyDestructive,
	packPermissions: guardeval.ShellPolicyPermissions,
	packDisk:        guardeval.ShellPolicyDisk,
}

// classifyStockShellPolicy gives Bash parsing only to a rule that encodes the
// same as the current stock pack, ignoring enabled. Any other edit, including
// an extra top-level key, keeps the rule on regex matching.
func classifyStockShellPolicy(rule guardeval.Rule) guardeval.ShellPolicyProfile {
	pack, ok := packIDFromRule(rule.RuleID)
	profile := stockShellProfiles[pack]
	if !ok || profile == "" {
		return ""
	}
	stock, err := packRule(pack)
	if err != nil {
		return ""
	}
	rule.Enabled, stock.Enabled = nil, nil
	got, err := guardeval.EncodeRules([]guardeval.Rule{rule})
	if err != nil {
		return ""
	}
	want, err := guardeval.EncodeRules([]guardeval.Rule{stock})
	if err != nil || !bytes.Equal(got, want) {
		return ""
	}
	return profile
}
