package local

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"log"
	"reflect"
	"sync"

	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
)

// Captured by EncodeRules over catalogPacks/packRule at afa354d469c04da1cb233eb8c418535a1dab985e.
// Keep this snapshot separate from the current catalog for exact-match upgrades.
//
//go:embed testdata/guardpacks/afa354d4.toml
var legacyGuardPacks []byte

// Captured the same way at plugins/agento11y/v0.48.0 (the packs of v0.47.0 and
// v0.48.0) and v0.52.0 (v0.49.0 to v0.52.0). afa354d4 holds the packs of
// v0.45.0 and v0.46.0. A pack rule saved by any of these releases and never
// edited is upgraded to the current pack.
var (
	//go:embed testdata/guardpacks/v0.48.0.toml
	releasedGuardPacksV048 []byte
	//go:embed testdata/guardpacks/v0.52.0.toml
	releasedGuardPacksV052 []byte

	releasedGuardPacks = [][]byte{legacyGuardPacks, releasedGuardPacksV048, releasedGuardPacksV052}
)

// NewGuardsEngineFromContents upgrades unchanged legacy packs in memory before compilation
// and gives unchanged stock shell packs Bash parsing.
// It does not read or write path; path only identifies file diagnostics.
func NewGuardsEngineFromContents(path string, data []byte, logger *log.Logger) *guardeval.Engine {
	raw, err := guardeval.ParseRules(data)
	if err != nil {
		return guardeval.NewEngineFromContents(path, data, logger)
	}
	return guardeval.NewRulesEngine(upgradeLegacyPackRules(raw), logger, classifyStockShellPolicy)
}

func refreshStoredPackRule(rule guardeval.Rule) (guardeval.Rule, error) {
	// EncodeRules includes metadata that json.Marshal omits from Rule.extra.
	data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
	if err != nil {
		return rule, err
	}
	raw, err := guardeval.ParseRules(data)
	if err != nil {
		return rule, err
	}
	updated := upgradeLegacyPackRules(raw)
	if bytes.Equal(raw[0], updated[0]) {
		return rule, nil
	}
	rules, errs := guardeval.DecodeRules(updated)
	if len(errs) > 0 {
		return rule, errors.Join(errs...)
	}
	return rules[0], nil
}

// The engine compares raw fields because decoding a Rule can drop unknown fields
// inside typed tables. Replay receives decoded Rules, including private metadata.
type releasedPackDefinition struct {
	fields map[string]any
	rule   guardeval.Rule
}

var releasedPackDefinitions = sync.OnceValue(func() map[string][]releasedPackDefinition {
	byID := make(map[string][]releasedPackDefinition)
	for _, snapshot := range releasedGuardPacks {
		rules, err := guardeval.ParseRules(snapshot)
		if err != nil {
			return nil
		}
		for _, item := range rules {
			var def releasedPackDefinition
			if json.Unmarshal(item, &def.fields) != nil || json.Unmarshal(item, &def.rule) != nil {
				return nil
			}
			id := def.rule.RuleID
			byID[id] = append(byID[id], def)
		}
	}
	return byID
})

func isReleasedPackRule(rule guardeval.Rule) bool {
	for _, previous := range releasedPackDefinitions()[rule.RuleID] {
		if reflect.DeepEqual(rule, previous.rule) {
			return true
		}
	}
	return false
}

func upgradeLegacyPackRules(raw []json.RawMessage) []json.RawMessage {
	legacy := releasedPackDefinitions()
	out := append([]json.RawMessage(nil), raw...)
	for i, item := range raw {
		var fields map[string]any
		if json.Unmarshal(item, &fields) != nil {
			continue
		}
		enabled, present := fields["enabled"]
		if present {
			if _, valid := enabled.(bool); !valid {
				continue
			}
		}
		delete(fields, "enabled")
		id, _ := fields["rule_id"].(string)
		for _, previous := range legacy[id] {
			if !reflect.DeepEqual(fields, previous.fields) {
				continue
			}
			pack, ok := packIDFromRule(id)
			if !ok {
				continue
			}
			rule, err := packRule(pack)
			if err != nil {
				continue
			}
			if present {
				value := enabled.(bool)
				rule.Enabled = &value
			}
			updated, err := json.Marshal(rule)
			if err == nil {
				out[i] = updated
			}
			break
		}
	}
	return out
}
