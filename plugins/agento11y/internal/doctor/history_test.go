package doctor

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
)

func oneGap(agent history.AgentID) history.GapReport {
	return history.GapReport{
		Since: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
		Gaps:  []history.AgentGap{{Agent: agent, Sessions: 2, Newest: time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)}},
	}
}

func TestLocalHistorySectionNamesTheCause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fileEnv map[string]string
		osEnv   map[string]string
		want    string
	}{
		{
			name:    "off in config.env",
			fileEnv: map[string]string{"AGENTO11Y_LOCAL": "false"},
			want:    "local mode is off (AGENTO11Y_LOCAL=false in config.env), so new sessions are not stored locally",
		},
		{
			name:  "off in the environment",
			osEnv: map[string]string{"SIGIL_LOCAL": "0"},
			want:  "local mode is off (SIGIL_LOCAL=0 in the environment)",
		},
		{name: "unset", want: "local mode is not set, so only sessions started with --local are stored locally"},
		{
			name:    "on",
			fileEnv: map[string]string{"AGENTO11Y_LOCAL": "true"},
			want:    "local mode is on; the missed sessions may have run without the hooks",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := resolveFamily("LOCAL", tc.osEnv, tc.fileEnv)
			sec := localHistorySection(oneGap(history.AgentClaudeCode), nil, ConfigSection{Local: local.envValue()}, nil)
			if sec.Health != HealthWarn {
				t.Errorf("Health = %s, want warn", sec.Health)
			}
			if len(sec.Messages) != 1 || !strings.Contains(sec.Messages[0], tc.want) {
				t.Errorf("Messages = %q, want one containing %q", sec.Messages, tc.want)
			}
		})
	}

	sec := localHistorySection(oneGap(history.AgentClaudeCode), nil,
		ConfigSection{Local: envValue{Set: true, Value: "maybe", Key: "AGENTO11Y_LOCAL", Source: sourceConfig}, LocalInvalid: true}, nil)
	if want := "AGENTO11Y_LOCAL in config.env is not a boolean"; !strings.Contains(sec.Messages[0], want) {
		t.Errorf("invalid LOCAL message = %q, want %q", sec.Messages[0], want)
	}
}

func TestLocalHistorySectionNamesAMissingHook(t *testing.T) {
	for _, tc := range []struct {
		name   string
		agent  history.AgentID
		agents []AgentStatus
		want   string
	}{
		{
			name:   "plugin not installed",
			agent:  history.AgentClaudeCode,
			agents: []AgentStatus{{Name: "claude", Install: InstallStateNotInstalled}},
			want:   "claude plugin not installed",
		},
		{
			name:   "hooks not configured",
			agent:  history.AgentGrokBuild,
			agents: []AgentStatus{{Name: "grok-build", Install: InstallStateNotInstalled, notInstalledLabel: "not configured"}},
			want:   "grok-build hooks not configured",
		},
		{
			name:   "installed",
			agent:  history.AgentClaudeCode,
			agents: []AgentStatus{{Name: "claude", Install: InstallStateInstalled}},
		},
		{
			name:   "unknown",
			agent:  history.AgentClaudeCode,
			agents: []AgentStatus{{Name: "claude", Install: InstallStateUnknown}},
		},
		{
			// Codex sessions also come from the desktop app, so one installed
			// row means capture can run.
			name:  "codex via the desktop app",
			agent: history.AgentCodex,
			agents: []AgentStatus{
				{Name: "codex", Install: InstallStateNotInstalled},
				{Name: "chatgpt", Install: InstallStateInstalled},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sec := localHistorySection(oneGap(tc.agent), nil, ConfigSection{}, tc.agents)
			if len(sec.Gaps) != 1 {
				t.Fatalf("Gaps = %+v, want one", sec.Gaps)
			}
			if got := sec.Gaps[0].Cause; got != tc.want {
				t.Errorf("Cause = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLocalHistorySectionGivesTheImportCommand(t *testing.T) {
	sec := localHistorySection(oneGap(history.AgentGrokBuild), nil, ConfigSection{}, nil)
	gap := sec.Gaps[0]
	if want := "agento11y history import grok-build --missed --since 7d"; gap.ImportCommand != want {
		t.Errorf("ImportCommand = %q, want %q", gap.ImportCommand, want)
	}
	if gap.DisplayName != "Grok Build (formerly Cursor)" || gap.Sessions != 2 || gap.NewestAt != "2026-12-15T11:00:00Z" {
		t.Errorf("gap = %+v", gap)
	}
	if sec.Since != "2026-12-08T12:00:00Z" {
		t.Errorf("Since = %q", sec.Since)
	}
}

func TestLocalHistorySectionWithoutGaps(t *testing.T) {
	sec := localHistorySection(history.GapReport{Since: time.Now()}, nil, ConfigSection{}, nil)
	if sec.Health != HealthOK || len(sec.Gaps) != 0 || len(sec.Messages) != 0 {
		t.Fatalf("section = %+v, want healthy and empty", sec)
	}
	var b reportBody
	writeLocalHistory(&b, palette{}, sec)
	if out := b.flush(palette{}); !strings.Contains(out, "none in the last 7 days") {
		t.Errorf("rendered %q, want the no-gaps line", out)
	}

	failed := localHistorySection(history.GapReport{}, errors.New("context deadline exceeded"), ConfigSection{}, nil)
	if failed.Health != HealthWarn || len(failed.Messages) != 1 || !strings.Contains(failed.Messages[0], "could not check local history") {
		t.Errorf("failed section = %+v", failed)
	}
}

func TestCollectReportsLocalHistory(t *testing.T) {
	isolateEnv(t)
	stubSeams(t)

	r := Collect(context.Background(), Options{}, Params{OSEnv: map[string]string{}})
	if r.LocalHistory != nil {
		t.Errorf("LocalHistory = %+v, want nil when nothing was ever stored locally", r.LocalHistory)
	}

	findHistoryGaps = func(context.Context, time.Time) (history.GapReport, bool, error) {
		return oneGap(history.AgentCodex), true, nil
	}
	r = Collect(context.Background(), Options{}, Params{OSEnv: map[string]string{}})
	if r.LocalHistory == nil || len(r.LocalHistory.Gaps) != 1 || r.LocalHistory.Gaps[0].Agent != "codex" {
		t.Fatalf("LocalHistory = %+v, want the codex gap", r.LocalHistory)
	}
	if code := r.exitCode(); code != 0 {
		t.Errorf("exitCode = %d, want 0: a gap is advisory", code)
	}
	var out bytes.Buffer
	renderHuman(&out, r, false)
	if want := "local history has sessions capture missed; see Local history above"; !strings.Contains(out.String(), want) {
		t.Errorf("summary missing %q:\n%s", want, out.String())
	}

	findHistoryGaps = func(context.Context, time.Time) (history.GapReport, bool, error) {
		return history.GapReport{}, true, context.DeadlineExceeded
	}
	r = Collect(context.Background(), Options{}, Params{OSEnv: map[string]string{}})
	out.Reset()
	renderHuman(&out, r, false)
	if want := "local history could not be checked; see Local history above"; !strings.Contains(out.String(), want) {
		t.Errorf("summary missing %q:\n%s", want, out.String())
	}
	if strings.Contains(out.String(), "capture missed") {
		t.Errorf("a failed scan claimed missed sessions:\n%s", out.String())
	}
}
