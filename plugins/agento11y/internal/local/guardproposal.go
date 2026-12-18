package local

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/pelletier/go-toml/v2"
)

var (
	errGuardSnapshot = errors.New("Cannot read or compile the local guards. Check Security and the local configuration files.")
	errGuardEdit     = errors.New("Invalid pack or command selection. Check the draft and replay again.")
	errGuardLoss     = errors.New("Saving these rules would discard settings. Edit guards.toml directly.")
	replayLogger     = log.New(io.Discard, "", 0)
	replayKey        = rand.Text()
)

// Fingerprints can cover credentials and unmasked inputs. Keep them opaque outside this daemon.
func replayDigest(values ...any) string {
	h := hmac.New(sha256.New, []byte(replayKey))
	enc := json.NewEncoder(h)
	for _, v := range values {
		if err := enc.Encode(v); err != nil {
			panic(err)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

type guardSnapshot struct {
	data                  []byte
	rules                 []guardeval.Rule
	revision              string
	enabled, wouldForward bool
}

type guardEdit struct {
	Enabled  bool     `json:"enabled"`
	Excluded []string `json:"excluded,omitempty"`
}

type guardDraft struct {
	Enabled bool                 `json:"enabled"`
	Edits   map[string]guardEdit `json:"edits"`
}

type guardReview struct {
	guardDraft
	Fingerprint   string `json:"fingerprint"`
	EnableMaster  bool   `json:"enableMaster"`
	Forwarding    bool   `json:"forwarding"`
	NewForwarding bool   `json:"newForwarding"`
	PromptChange  bool   `json:"promptChange"`
	ExistingRules int    `json:"existingRules"`
}

type guardProposal struct {
	current, proposed *guardeval.Engine
	currentEnabled    bool
	rules             []guardeval.Rule
	data              []byte
	review            guardReview
}

func (s *Server) guardSnapshot() (guardSnapshot, error) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.guardsMu.Lock()
	defer s.guardsMu.Unlock()
	return s.guardSnapshotLocked()
}

func (s *Server) guardSnapshotLocked() (guardSnapshot, error) {
	var snap guardSnapshot
	file, err := dotenv.ReadDotenv(s.configPath, nil)
	if err != nil {
		return snap, errGuardSnapshot
	}
	rules, data, exists, errs, err := readGuardRules(s.guards.RulesPath)
	if err != nil || len(errs) != 0 {
		return snap, errGuardSnapshot
	}
	reader := envReader{file: file}
	future := maps.Clone(file)
	future["AGENTO11Y_GUARDS_ENABLED"] = "true"
	snap.enabled = ParseSettings(file).Guards != guardsOff
	snap.wouldForward = resolveForwardConfig(replayLogger, envReader{file: future}).hookURL != ""
	snap.data, snap.rules = data, rules
	var posture []string
	for _, key := range []string{"LOCAL_FORWARD", "ENDPOINT", "AUTH_TENANT_ID", "AUTH_TOKEN", "GUARDS_ENABLED", "GUARDS_FAIL_OPEN", "GUARDS_TIMEOUT_MS"} {
		value, _ := reader.family(key)
		posture = append(posture, value)
	}
	snap.revision = replayDigest(guardCommandCatalogVersion, exists, data, snap.enabled, posture)
	return snap, nil
}

// ParseRules treats match.tags.team and match."tags.team" as the same key.
// Keep the TOML types and reject collisions instead of dropping one value.
func flattenReplayMatch(dst map[string]any, prefix string, table map[string]any) bool {
	for name, value := range table {
		key := prefix + name
		if nested, ok := value.(map[string]any); ok {
			if !flattenReplayMatch(dst, key+".", nested) {
				return false
			}
			continue
		}
		if _, exists := dst[key]; exists {
			return false
		}
		dst[key] = value
	}
	return len(table) != 0
}

// Compare TOML values because ParseRules converts timestamps to strings and 1.0 to 1.
func guardRewriteSafe(snap guardSnapshot) bool {
	encoded, err := guardeval.EncodeRules(snap.rules)
	if err != nil {
		return false
	}
	var before, after map[string]any
	if toml.Unmarshal(snap.data, &before) != nil || toml.Unmarshal(encoded, &after) != nil {
		return false
	}
	rules, ok := before["rules"].([]any)
	if len(rules) != len(snap.rules) {
		return false
	}
	if ok && len(rules) == 0 {
		delete(before, "rules")
	}
	for i, item := range rules {
		fields, ok := item.(map[string]any)
		if !ok {
			return false
		}
		if match, ok := fields["match"].(map[string]any); ok {
			flat := make(map[string]any, len(match))
			if !flattenReplayMatch(flat, "", match) {
				return false
			}
			fields["match"] = flat
		}
		// The engine upgrades a released pack only when every field matches.
		// Adding a default phase can make a hand-edited rule match again.
		rule := snap.rules[i]
		rule.Enabled = nil
		if rule.Phase == "" {
			rule.Phase = "postflight"
		}
		if isReleasedPackRule(rule) {
			continue
		}
		if fields["phase"] == nil || fields["phase"] == "" {
			fields["phase"] = "postflight"
		}
		if fields["priority"] == int64(0) {
			delete(fields, "priority")
		}
	}
	return maps.EqualFunc(before, after, reflect.DeepEqual)
}

func (snap guardSnapshot) buildProposal(draft guardDraft) (*guardProposal, error) {
	if !draft.Enabled && (snap.enabled || len(draft.Edits) != 0) {
		return nil, errGuardEdit
	}
	p := &guardProposal{currentEnabled: snap.enabled, data: snap.data, rules: snap.rules}
	p.current = NewGuardsEngineFromContents("", snap.data, replayLogger)
	if len(p.current.Status().Errors) != 0 {
		return nil, errGuardSnapshot
	}
	review := guardReview{
		guardDraft:   guardDraft{Enabled: draft.Enabled, Edits: make(map[string]guardEdit)},
		EnableMaster: !snap.enabled && draft.Enabled,
		Forwarding:   draft.Enabled && snap.wouldForward,
	}
	review.NewForwarding = review.EnableMaster && review.Forwarding
	packs := packsFromRules(snap.rules)
	replacements := make(map[string]guardeval.Rule)
	for id, edit := range draft.Edits {
		idx := slices.IndexFunc(packs, func(pack guardPack) bool { return pack.ID == id })
		if idx < 0 || packs[idx].ReadOnly || (!edit.Enabled && len(edit.Excluded) > 0) {
			return nil, errGuardEdit
		}
		pack := packs[idx]
		if edit.Enabled {
			edit.Excluded = slices.Clone(edit.Excluded)
			slices.Sort(edit.Excluded)
			rule, err := selectedPackRule(id, edit.Excluded)
			if err != nil {
				return nil, errGuardEdit
			}
			if rule.RuleID == "" {
				edit = guardEdit{}
			} else {
				replacements[id] = rule
			}
		}
		if pack.Enabled != edit.Enabled || !slices.Equal(pack.Excluded, edit.Excluded) {
			review.Edits[id] = edit
		}
	}
	if len(review.Edits) != 0 {
		if !guardRewriteSafe(snap) {
			return nil, errGuardLoss
		}
		p.rules = make([]guardeval.Rule, 0, len(snap.rules)+len(review.Edits))
		for _, rule := range snap.rules {
			id, _ := packIDFromRule(rule.RuleID)
			if edit, ok := review.Edits[id]; ok {
				if !edit.Enabled {
					continue
				}
				rule = replacements[id]
			}
			p.rules = append(p.rules, rule)
		}
		for _, pack := range packs {
			if !pack.Enabled && review.Edits[pack.ID].Enabled {
				p.rules = append(p.rules, replacements[pack.ID])
			}
		}
		var err error
		p.data, err = guardeval.EncodeRules(p.rules)
		if err != nil {
			return nil, errGuardLoss
		}
	}
	p.proposed = NewGuardsEngineFromContents("", p.data, replayLogger)
	if len(p.proposed.Status().Errors) != 0 {
		return nil, errGuardSnapshot
	}
	_, review.PromptChange = review.Edits[packHighRiskPromptTriage]
	if review.EnableMaster {
		for _, r := range p.rules {
			if r.Enabled != nil && !*r.Enabled {
				continue
			}
			if strings.ToLower(strings.TrimSpace(r.Phase)) == "preflight" {
				review.PromptChange = true
			}
			id, _ := packIDFromRule(r.RuleID)
			if _, edited := review.Edits[id]; !edited {
				review.ExistingRules++
			}
		}
	}
	review.Fingerprint = replayDigest(snap.revision, review, p.data)
	p.review = review
	return p, nil
}
