package local

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
)

const (
	replayAllowed  = "allowed"
	replayBlocked  = "blocked"
	replayRedacted = "redacted"
	replayUnknown  = "unknown"
	maxReplayBytes = 32 << 20
)

type replayDecision struct {
	Outcome    string   `json:"outcome"`
	Rule       string   `json:"rule,omitempty"`
	Transforms []string `json:"transforms,omitempty"`
}

type replayRow struct {
	Key           string          `json:"key"`
	At            time.Time       `json:"at"`
	Tool          string          `json:"tool"`
	Title         string          `json:"title"`
	Agent         string          `json:"agent"`
	Project       string          `json:"project"`
	Conversation  string          `json:"conversation,omitempty"`
	Generation    string          `json:"generation,omitempty"`
	RecordVersion string          `json:"record_version,omitempty"`
	Ordinal       int             `json:"ordinal"`
	Current       replayDecision  `json:"current"`
	Proposed      replayDecision  `json:"proposed"`
	Guard         string          `json:"guard"`
	Command       string          `json:"command,omitempty"`
	Explanation   string          `json:"explanation"`
	Attempt       []replaySegment `json:"attempt"`
}

type replayFrequency struct {
	Calls    int `json:"calls"`
	Sessions int `json:"sessions"`
}

type replayStats struct {
	Current     map[string]int             `json:"current"`
	Proposed    map[string]int             `json:"proposed"`
	Changed     replayFrequency            `json:"changed"`
	Transitions map[string]int             `json:"transitions"`
	Guards      map[string]replayFrequency `json:"guards"`
	Commands    map[string]replayFrequency `json:"commands"`
	Gaps        map[string]int             `json:"gaps"`
}

type replayComparison struct {
	Stats    replayStats    `json:"stats"`
	Coverage replayCoverage `json:"coverage"`
	Inputs   string         `json:"inputs"`
	rows     []replayRow
	rowBytes int
}

type replayMatcher struct {
	pack     string
	command  guardCommand
	patterns []*regexp.Regexp
}

var replayMatchers = func() []replayMatcher {
	var groups []replayMatcher
	for _, pack := range catalogPacks() {
		for _, command := range guardCommands(pack.ID) {
			group := replayMatcher{pack: pack.ID, command: command}
			for _, pattern := range command.Patterns {
				group.patterns = append(group.patterns, regexp.MustCompile(pattern))
			}
			groups = append(groups, group)
		}
	}
	return groups
}()

func (m replayMatcher) match(subjects []string) (string, []int) {
	for _, subject := range subjects {
		for _, pattern := range m.patterns {
			if loc := pattern.FindStringIndex(subject); loc != nil {
				return subject, loc
			}
		}
	}
	return "", nil
}

// Both policies share labels. The keys can contain sensitive IDs, so only cache the values.
type replayRuleLabels map[string]string

func (labels replayRuleLabels) label(id string) string {
	if label := labels[id]; id == "" || label != "" {
		return label
	}
	if safe := replayIdentifier(id); safe != "" {
		// The compiler trims IDs. Do not retain the untrimmed configuration string.
		labels[id] = strings.Clone(safe)
	} else {
		labels[id] = "Custom rule " + replayDigest("rule", id)[:16]
	}
	return labels[id]
}

func replayEvaluate(ctx context.Context, engine *guardeval.Engine, enabled bool, req agento11y.HookEvaluateRequest, labels replayRuleLabels) (replayDecision, error) {
	d := replayDecision{Outcome: replayAllowed}
	if !enabled {
		return d, nil
	}
	var evidence guardeval.ReplayEvidence
	resp, _, err := engine.EvaluateWithTransform(guardeval.WithReplayEvidence(ctx, &evidence), req)
	if err != nil {
		return d, err
	}
	d.Rule = labels.label(resp.RuleID)
	d.Transforms = evidence.Transforms
	for i, rule := range d.Transforms {
		d.Transforms[i] = labels.label(rule)
	}
	switch {
	case evidence.Indeterminate:
		d.Outcome = replayUnknown
	case resp.Action == agento11y.HookActionDeny:
		d.Outcome = replayBlocked
	case resp.Action != agento11y.HookActionAllow:
		d.Outcome = replayUnknown
	case resp.TransformedInput != nil:
		d.Outcome = replayRedacted
	}
	return d, nil
}

// Only the stock secrets pack uses the same patterns as the preview redactor.
func (d replayDecision) sensitive(packs map[string]guardPack) bool {
	if d.Rule == packRuleID(packPHIEgress) {
		return true
	}
	secrets := packs[packSecrets]
	for _, id := range d.Transforms {
		if id != packRuleID(packSecrets) || !secrets.Enabled || secrets.ReadOnly {
			return true
		}
	}
	return false
}

func (d replayDecision) primary() string {
	if d.Outcome == replayRedacted && len(d.Transforms) > 0 {
		return d.Transforms[0]
	}
	return d.Rule
}

// A command can match even when a higher-priority rule decided the call. Only
// attribute the decision to a command present in the deciding configuration.
func (r *replayRow) explain(packs map[string]guardPack, subjects []string, session string, counts replayCounts) (string, int, int) {
	id, _ := packIDFromRule(r.Guard)
	pack := packs[id]
	r.Explanation = "A custom local rule changed the decision. Check guards.toml for its conditions."
	if pack.Enabled && !pack.ReadOnly {
		r.Explanation = pack.Description
	}
	var subject string
	var start, end int
	for _, group := range replayMatchers {
		text, loc := group.match(subjects)
		if loc == nil {
			continue
		}
		counts.add(group.pack+":"+group.command.ID, session)
		if r.Command != "" || group.pack != id || !pack.Enabled || pack.ReadOnly || slices.Contains(pack.Excluded, group.command.ID) {
			continue
		}
		r.Command, r.Explanation = group.command.ID, group.command.Explanation
		subject, start, end = text, loc[0], loc[1]
	}
	return subject, start, end
}

type replayCounts map[string]map[string]int

func (counts replayCounts) add(key, session string) {
	if counts[key] == nil {
		counts[key] = make(map[string]int)
	}
	counts[key][session]++
}

func (counts replayCounts) frequencies() map[string]replayFrequency {
	out := make(map[string]replayFrequency, len(counts))
	for key, sessions := range counts {
		f := replayFrequency{Sessions: len(sessions)}
		for _, calls := range sessions {
			f.Calls += calls
		}
		out[key] = f
	}
	return out
}

func replayPacks(rules []guardeval.Rule) map[string]guardPack {
	out := make(map[string]guardPack)
	for _, pack := range packsFromRules(rules) {
		out[pack.ID] = pack
	}
	return out
}

func replayTotals() map[string]int {
	return map[string]int{replayAllowed: 0, replayBlocked: 0, replayRedacted: 0, replayUnknown: 0}
}

// Apply checks the same inputs without evaluating the engines or retaining a second set of rows.
func (s *Storage) replayInputs(ctx context.Context, scope replayScope, visit func(replayOccurrence, string) error) (replayCoverage, string, error) {
	var fingerprints []string
	anonymous := make(map[[2]string]int)
	coverage, err := s.scanReplay(ctx, scope, func(call replayOccurrence) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// JSONL line numbers can differ from SQLite rowids. Only identical
		// records without a generation ID need a copy number.
		var copyNumber int
		if call.Generation == "" {
			id := [2]string{call.Conversation, call.RecordVersion}
			if call.Ordinal == 0 {
				anonymous[id]++
			}
			copyNumber = anonymous[id]
		}
		key := replayDigest(call.Conversation, call.Generation, call.RecordVersion, copyNumber, call.Ordinal)
		if call.Invalid != "" {
			fingerprints = append(fingerprints, replayDigest(key, call.At, call.Invalid))
		} else {
			req := call.Request
			tc := req.Input.Output[0].Parts[0].ToolCall
			fingerprints = append(fingerprints, replayDigest(key, call.At, call.Project, req.Context, tc.ID, tc.Name, []byte(tc.InputJSON)))
		}
		if visit == nil {
			return nil
		}
		return visit(call, key)
	})
	if err != nil {
		return replayCoverage{}, "", err
	}
	slices.Sort(fingerprints)
	return coverage, replayDigest(scope, fingerprints, coverage.Unreadable, coverage.Unplaced), ctx.Err()
}

func (s *Storage) compareReplay(ctx context.Context, scope replayScope, snap guardSnapshot, p *guardProposal) (*replayComparison, error) {
	result := &replayComparison{}
	stats := &result.Stats
	stats.Current, stats.Proposed = replayTotals(), replayTotals()
	stats.Transitions, stats.Gaps = make(map[string]int), make(map[string]int)
	commands, guards := replayCounts{}, replayCounts{}
	labels := replayRuleLabels{}
	changed := make(map[string]bool)
	current, proposed := replayPacks(snap.rules), replayPacks(p.rules)
	coverage, inputs, err := s.replayInputs(ctx, scope, func(call replayOccurrence, key string) error {
		if call.Invalid != "" {
			stats.Gaps[call.Invalid]++
			stats.Current[replayUnknown]++
			stats.Proposed[replayUnknown]++
			return nil
		}
		req := call.Request
		tc := req.Input.Output[0].Parts[0].ToolCall
		a, err := replayEvaluate(ctx, p.current, p.currentEnabled, req, labels)
		if err != nil {
			return err
		}
		b, err := replayEvaluate(ctx, p.proposed, p.review.Enabled, req, labels)
		if err != nil {
			return err
		}
		if a.Outcome == replayUnknown || b.Outcome == replayUnknown {
			stats.Gaps["Missing rule context or incomplete evaluation"]++
			a.Outcome, b.Outcome = replayUnknown, replayUnknown
		}
		stats.Current[a.Outcome]++
		stats.Proposed[b.Outcome]++
		row := replayRow{Key: key, Current: a, Proposed: b, Guard: b.primary()}
		packs := proposed
		if b.Outcome == replayAllowed {
			row.Guard, packs = a.primary(), current
		}
		subjects := guardeval.ReplayShellSubjects(req.Input)
		subject, start, end := row.explain(packs, subjects, call.Conversation, commands)
		if a.Outcome == b.Outcome {
			return nil
		}
		stats.Transitions[a.Outcome+":"+b.Outcome]++
		guards.add(row.Guard, call.Conversation)
		changed[call.Conversation] = true
		row.At, row.Ordinal, row.RecordVersion = call.At, call.Ordinal, call.RecordVersion
		row.Tool, row.Agent = replayText(tc.Name), replayText(call.Agent)
		row.Project, row.Title = replayText(call.Project), replayText(call.Title)
		row.Conversation, row.Generation = replayIdentifier(call.Conversation), replayIdentifier(call.Generation)
		if !a.sensitive(current) && !b.sensitive(proposed) {
			row.Attempt = replayAttempt(tc.InputJSON, len(subjects) > 0, subject, start, end)
		}
		return result.addRow(row)
	})
	if err != nil {
		return nil, err
	}
	result.Inputs = inputs
	result.Coverage = coverage
	stats.Changed = replayFrequency{Calls: len(result.rows), Sessions: len(changed)}
	stats.Guards, stats.Commands = guards.frequencies(), commands.frequencies()
	slices.SortFunc(result.rows, func(a, b replayRow) int {
		if cmp := b.At.Compare(a.At); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Key, b.Key)
	})
	return result, nil
}
