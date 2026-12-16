package doctor

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
)

// LocalHistorySection reports recent sessions on disk that the local store
// never captured. Live capture stores every turn it sees, so such a session
// means capture stopped: local mode is off, a hook is missing, or the turns
// went to another store. It is advisory and never fails doctor.
type LocalHistorySection struct {
	Since    string       `json:"since"`
	Health   Health       `json:"status"`
	Gaps     []HistoryGap `json:"gaps"`
	Messages []string     `json:"messages,omitempty"`
}

// HistoryGap is one agent's missed sessions. ImportCommand stores them from
// their files with the existing one-time import.
type HistoryGap struct {
	Agent         string `json:"agent"`
	DisplayName   string `json:"display_name"`
	Sessions      int    `json:"sessions"`
	NewestAt      string `json:"newest_at"`
	Cause         string `json:"cause,omitempty"`
	ImportCommand string `json:"import_command"`
}

// historyGapTimeout bounds the scan. Discovery stats every session file and
// previews only the ones written in the window, which takes well under a
// second on a machine with thousands of sessions; the bound keeps a slow disk
// from stalling the rest of the report.
const historyGapTimeout = 10 * time.Second

// findHistoryGaps is the test seam for the scan. used is false when the local
// store holds no conversation, that is when this machine has never captured
// locally and there is nothing for a gap to be missing from.
var findHistoryGaps = func(ctx context.Context, now time.Time) (report history.GapReport, used bool, err error) {
	dir := local.StateDir()
	store, err := local.OpenStorageReadOnly(dir)
	if err != nil || !store.HasConversations() {
		return history.GapReport{}, false, err
	}
	report, err = local.FindHistoryGaps(ctx, dir, now)
	return report, true, err
}

// historyAgentProbes maps an importer to the doctor agent rows whose install
// state decides whether its live capture can run. Codex sessions come from
// the CLI or the desktop app, so either row counts.
var historyAgentProbes = map[history.AgentID][]string{
	history.AgentAgy:        {"agy"},
	history.AgentClaudeCode: {"claude"},
	history.AgentCodex:      {"codex", "chatgpt"},
	history.AgentGrokBuild:  {"grok-build"},
	history.AgentOpenCode:   {"opencode"},
	history.AgentPi:         {"pi"},
}

func collectLocalHistory(ctx context.Context, r *Report) *LocalHistorySection {
	if !receiverSupported() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, historyGapTimeout)
	defer cancel()
	report, used, err := findHistoryGaps(ctx, time.Now())
	if !used && err == nil {
		return nil
	}
	return localHistorySection(report, err, r.Config, r.Agents)
}

// localHistorySection turns a gap report into the section. It says why
// capture may have stopped as plainly as the config and the agent rows allow:
// local mode off is a cause for every agent, a missing hook for one.
func localHistorySection(report history.GapReport, err error, config ConfigSection, agents []AgentStatus) *LocalHistorySection {
	sec := &LocalHistorySection{Health: HealthOK, Gaps: []HistoryGap{}}
	if !report.Since.IsZero() {
		sec.Since = report.Since.UTC().Format(time.RFC3339)
	}
	if err != nil {
		sec.Health = HealthWarn
		sec.Messages = append(sec.Messages, "could not check local history: "+err.Error())
		return sec
	}
	if len(report.Gaps) == 0 {
		return sec
	}
	sec.Health = HealthWarn
	days := int(history.DefaultGapWindow / (24 * time.Hour))
	for _, gap := range report.Gaps {
		spec, _ := history.Spec(gap.Agent)
		sec.Gaps = append(sec.Gaps, HistoryGap{
			Agent:         string(gap.Agent),
			DisplayName:   spec.DisplayName,
			Sessions:      gap.Sessions,
			NewestAt:      gap.Newest.UTC().Format(time.RFC3339),
			Cause:         missingCaptureCause(gap.Agent, agents),
			ImportCommand: fmt.Sprintf("agento11y history import %s --missed --since %dd", gap.Agent, days),
		})
	}
	sec.Messages = append(sec.Messages, localModeCause(config))
	return sec
}

// localModeCause names the setting that sends sessions past the local store,
// or says the setting is not the cause.
func localModeCause(config ConfigSection) string {
	v := config.Local
	switch {
	case config.LocalInvalid:
		return fmt.Sprintf("local mode is off: %s in %s is not a boolean, so new sessions are not stored locally", v.Key, sourceLabel(v.Source))
	case !v.Set:
		return "local mode is not set, so only sessions started with --local are stored locally; set AGENTO11Y_LOCAL=true in config.env to store every session"
	case !envconfig.ParseBool(v.Value):
		return fmt.Sprintf("local mode is off (%s=%s in %s), so new sessions are not stored locally", v.Key, v.Value, sourceLabel(v.Source))
	default:
		return "local mode is on; the missed sessions may have run without the hooks, or sent their turns to another daemon or state directory"
	}
}

// missingCaptureCause names an agent whose hook or plugin doctor found not
// installed. It stays empty when doctor cannot tell, rather than guessing.
func missingCaptureCause(agent history.AgentID, agents []AgentStatus) string {
	names := historyAgentProbes[agent]
	var rows []AgentStatus
	for _, a := range agents {
		if slices.Contains(names, a.Name) {
			rows = append(rows, a)
		}
	}
	if len(rows) == 0 {
		return ""
	}
	for _, a := range rows {
		if a.Install != InstallStateNotInstalled {
			return ""
		}
	}
	if rows[0].notInstalledLabel != "" {
		return rows[0].Name + " hooks not configured"
	}
	return rows[0].Name + " plugin not installed"
}
