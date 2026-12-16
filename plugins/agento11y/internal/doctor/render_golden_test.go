package doctor

// TestRenderHumanGolden snapshots the whole rendered report for representative
// states, so a change to any line the reader sees shows up as a diff. The
// other render tests assert on fragments, which cannot catch a wrong prefix or
// a misaligned column.
//
// Sections whose collector is pure (conversations, analytics) are built by
// calling it, so the fixtures carry the messages doctor really writes. The
// config section is hand-built because collectConfig reads the process
// environment and the filesystem; its message strings are copied from
// collectConfig.
//
// Golden files live in testdata/render/<scenario>.golden.txt. Set
// UPDATE_GOLDENS=1 to reseed them, matching the harness in
// internal/entry/golden_integration_test.go.

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
)

func TestRenderHumanGolden(t *testing.T) {
	tests := []struct {
		name   string
		report *Report
	}{
		{name: "healthy", report: goldenHealthyReport()},
		{name: "minimal", report: goldenMinimalReport()},
		{name: "broken", report: goldenBrokenReport()},
		{name: "probed", report: goldenProbedReport()},
		{name: "redirected", report: goldenRedirectedReport()},
		{name: "broken-config", report: brokenConfigReport()},
		{name: "otel", report: goldenOTelReport()},
		{name: "forwarding-extra-only", report: goldenExtraOnlyForwardingReport()},
		{name: "forwarding-unavailable", report: goldenUnavailableForwardingReport()},
		{name: "forwarding-failures", report: goldenFailingForwardingReport()},
		{name: "local-history-gaps", report: goldenLocalHistoryGapsReport()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			renderHuman(&buf, tc.report, false)
			assertGoldenText(t, filepath.Join("testdata", "render", tc.name+".golden.txt"), buf.String())
			assertOneTrailerPerRow(t, buf.String())
		})
	}
}

// kvRow matches a rendered key/value row and captures the value. The key class
// admits the space in "local guard checks" and the hyphen in "auto-update";
// without the hyphen that row is silently skipped. Section titles, messages and
// the summary are not rows, and their parentheses are part of the prose rather
// than a renderer-added trailer.
var kvRow = regexp.MustCompile(`^ {2}([a-z][a-z -]*):\s+(.*)$`)

// rowLine matches every indented line that is not a section message. Section
// titles, the summary and the probe hint start at column 0. A row this matches
// but kvRow does not is a row the grammar check would skip, which is how a
// hyphen in "auto-update" once excluded that row from the check.
var rowLine = regexp.MustCompile(`^ {2}[^!\s]`)

// assertOneTrailerPerRow enforces the row grammar on a whole report: a row is a
// value plus at most one parenthesized trailer. Two groups mean a fault and a
// provenance note are competing for the same slot, which is the shape this
// renderer is built to avoid.
func assertOneTrailerPerRow(t *testing.T, report string) {
	t.Helper()
	for line := range strings.SplitSeq(report, "\n") {
		m := kvRow.FindStringSubmatch(line)
		if m == nil {
			if rowLine.MatchString(line) {
				t.Errorf("kvRow does not match row %q, so the grammar check skips it", line)
			}
			continue
		}
		if strings.Count(m[2], "(") > 1 {
			t.Errorf("row %q has more than one parenthesized group: %q", m[1], m[2])
		}
		if strings.Contains(m[2], ") (") {
			t.Errorf("row %q has adjacent parenthesized groups: %q", m[1], m[2])
		}
	}
}

// goldenHealthyReport includes the daemon's forwarding snapshot and the
// primary Cloud pipelines. Its runtime rows exercise the widest column.
func goldenHealthyReport() *Report {
	osEnv := map[string]string{
		"AGENTO11Y_PROTOCOL":                    "http",
		"AGENTO11Y_ENDPOINT":                    "https://sigil.example",
		"AGENTO11Y_AUTH_TENANT_ID":              "12345",
		"AGENTO11Y_AUTH_TOKEN":                  "glc_secret",
		"AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example/otlp",
	}
	conversations := collectConversations(osEnv, nil)
	return &Report{
		Binary:          BinarySection{Version: "v0.22.0"},
		LocalForwarding: goldenForwardingSection(),
		Conversations:   conversations,
		Analytics:       collectAnalytics(osEnv, nil, conversations.configured()),
		Config: ConfigSection{
			GenerationProtocol: resolveFamily("PROTOCOL", osEnv, nil).envValue(),
			Path:               "/home/u/.config/agento11y/config.env", Exists: true,
			ContentCaptureMode: "full",
			ContentModeKey:     "AGENTO11Y_CONTENT_CAPTURE_MODE", ContentModeSource: sourceConfig,
			RedactInput:   true,
			GuardsEnabled: true, GuardsTimeoutMs: 1500, GuardsFailOpen: true,
			GuardsKey: "AGENTO11Y_GUARDS_ENABLED", GuardsSource: sourceConfig,
			GuardsFile: "/home/u/.config/agento11y/guards.toml",
			Tags:       map[string]string{"team": "assistant", "env": "prod"},
			TagsKey:    "AGENTO11Y_TAGS",
			TagsSource: sourceConfig,
			// The opt-in switch, fully resolved: this is the row a user reads to
			// see which strings become metric labels.
			AutoTagNames:       []string{"user", "repo"},
			AutoTags:           map[string]string{"user": "alice@example.com", "repo": "grafana/agento11y"},
			AutoTagsKey:        "AGENTO11Y_AUTO_CODING_AGENT_TAGS",
			AutoTagsSource:     sourceConfig,
			AutoTagNamesKey:    "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES",
			AutoTagNamesSource: sourceConfig,
			LocalForward:       envValue{Set: true, Value: "true", Source: sourceEnv, Key: "AGENTO11Y_LOCAL_FORWARD"},
			LocalHookForward:   HookForwardSection{Enabled: true},
			Health:             HealthOK,
		},
		Agents: []AgentStatus{
			{Name: "claude", OnPath: true, Install: InstallStateInstalled, Version: "0.3.0", Health: HealthOK},
			{Name: "codex", OnPath: false, Install: InstallStateUnknown, Health: HealthSkipped},
			{Name: "grok-build", OnPath: true, HookBased: true, Version: "v0.22.0", Note: "hook-based; formerly Cursor", Health: HealthOK},
		},
	}
}

func goldenOTelReport() *Report {
	r := goldenMinimalReport()
	env := map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:9000/otlp",
		"AGENTO11Y_AUTH_TENANT_ID":    "12345",
		"AGENTO11Y_OTEL_AUTH_TOKEN":   "glc_secret",
	}
	r.Conversations = collectConversations(env, nil)
	r.Conversations.Probe = &ProbeResult{URL: "http://127.0.0.1:9000/otlp/v1/traces", StatusCode: 200, OK: true}
	r.Conversations.LocalCapability = &ProbeResult{OK: true}
	r.Conversations.Messages = append(r.Conversations.Messages, "OTLP transport/authentication verified; generation storage is not verified")
	r.HTTPAPIs = collectHTTPAPIs(env, nil)
	r.Analytics = collectAnalytics(env, nil, true)
	r.Analytics.Probe = &AnalyticsProbe{
		Metrics: &ProbeResult{URL: "http://127.0.0.1:9000/otlp/v1/metrics", StatusCode: 200, OK: true},
		Traces:  r.Conversations.Probe,
	}
	r.Config.GenerationProtocol = resolveFamily("PROTOCOL", env, nil).envValue()
	r.Agents = []AgentStatus{{Name: "pi", OnPath: true, Install: InstallStateInstalled, Health: HealthOK}, {Name: "opencode", OnPath: true, Install: InstallStateInstalled, Health: HealthOK}}
	diagnoseIndependentPlugins(r)
	return r
}

// goldenMinimalReport explicitly selects HTTP but has no configured targets or
// running daemon. Its shorter keys keep the column width tied to rendered rows
// rather than a constant.
func goldenMinimalReport() *Report {
	env := map[string]string{"AGENTO11Y_PROTOCOL": "http"}
	return &Report{
		Binary: BinarySection{Version: "v0.22.0"},
		LocalForwarding: &LocalForwardingSection{
			Path: "/home/u/.config/agento11y/forwarding.toml", Health: HealthOK,
			Delivery: "not_checked", DeliveryError: "local daemon unavailable",
			Destinations: []local.ForwardDestinationInfo{},
		},
		Conversations: collectConversations(env, nil),
		Analytics:     collectAnalytics(nil, nil, false),
		Config: ConfigSection{
			Path:               "/home/u/.config/agento11y/config.env",
			GenerationProtocol: resolveFamily("PROTOCOL", env, nil).envValue(),
			// The daemon's answer with LOCAL_FORWARD unset. The line itself is
			// suppressed, which is what this fixture pins.
			LocalHookForward: HookForwardSection{Reason: local.HookForwardReason(false, false, "", "", "")},
			// Nothing is configured, so both shared settings report the built-in
			// value rather than a choice the user made.
			ContentCaptureMode: "metadata_only",
			RedactInput:        true,
			GuardsTimeoutMs:    1500, GuardsFailOpen: true,
			GuardsFile: "/home/u/.config/agento11y/guards.toml",
			Health:     HealthOK,
		},
		Agents: []AgentStatus{
			{Name: "claude", OnPath: false, Install: InstallStateNotInstalled, Health: HealthWarn},
		},
	}
}

// goldenBrokenReport is the support case: a malformed endpoint, no OTLP
// endpoint, a config that fell back, a local mode value the launcher ignores,
// and agents whose state is neither plain "installed" nor plain "missing".
func goldenBrokenReport() *Report {
	conversations := collectConversations(
		map[string]string{"AGENTO11Y_PROTOCOL": "http", "AGENTO11Y_ENDPOINT": "not a url ://"},
		map[string]string{"AGENTO11Y_AUTH_TENANT_ID": "12345", "SIGIL_AUTH_TOKEN": "glc_secret"},
	)
	return &Report{
		Binary: BinarySection{Version: "dev"},
		LocalForwarding: &LocalForwardingSection{
			Path: "/home/u/.config/agento11y/forwarding.toml", Health: HealthWarn,
			Error: "forwarding.toml is invalid", Delivery: "not_checked", DeliveryError: "local daemon unavailable",
			Destinations: []local.ForwardDestinationInfo{},
		},
		Conversations: conversations,
		Analytics:     collectAnalytics(nil, nil, conversations.configured()),
		Config: ConfigSection{
			Path: "/home/u/.config/agento11y/config.env", Exists: true,
			GenerationProtocol: envValue{Set: true, Value: "http", Key: "AGENTO11Y_PROTOCOL", Source: sourceEnv},
			// The mode came from a value envconfig rejected, so the row credits the
			// built-in default and the message names the variable to fix.
			ContentCaptureMode: "metadata_only", ContentModeFellBack: true,
			// A rejected opt-out: redaction stays on, and the message names the
			// variable to fix.
			RedactInput: true, RedactInputFellBack: true,
			// GUARDS_ENABLED is valid and off, under the legacy spelling the row has to
			// name. The timeout is the value that fell back.
			GuardsEnabled: false, GuardsTimeoutMs: 1500, GuardsFailOpen: true, GuardsFellBack: true,
			GuardsKey: "SIGIL_GUARDS_ENABLED", GuardsSource: sourceEnv,
			GuardsFile: "/home/u/.config/agento11y/guards.toml",
			// The launcher ignores this value, so the row reports the state in force.
			Local:        envValue{Set: true, Value: "enabled", Source: sourceEnv, Key: "AGENTO11Y_LOCAL"},
			LocalInvalid: true,
			LocalForward: envValue{Set: true, Value: "true", Source: sourceConfig, Key: "AGENTO11Y_LOCAL_FORWARD"},
			// Forwarding is on but guards are off, so nothing is chained.
			LocalHookForward: HookForwardSection{Reason: local.HookForwardReason(true, false, "", "", "")},
			DisallowedKeys:   []string{"AWS_SECRET"},
			// The switch is on, but one name is misspelled, one is overridden by an
			// explicit tag, and one found no git checkout. Only `user` reaches the
			// client, so the row shows one value for three enabled names.
			Tags:               map[string]string{"repo": "monorepo"},
			TagsKey:            "AGENTO11Y_TAGS",
			TagsSource:         sourceConfig,
			AutoTagNames:       []string{"user", "repo", "branch"},
			AutoTags:           map[string]string{"user": "alex"},
			AutoTagUnresolved:  []string{"branch"},
			AutoTagShadowed:    []string{"repo"},
			AutoTagUnknown:     []string{"team"},
			AutoTagsKey:        "AGENTO11Y_AUTO_CODING_AGENT_TAGS",
			AutoTagsSource:     sourceConfig,
			AutoTagNamesKey:    "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES",
			AutoTagNamesSource: sourceConfig,
			Health:             HealthWarn,
			Messages: []string{
				"config.env has keys agento11y ignores: AWS_SECRET",
				"the AGENTO11Y_CONTENT_CAPTURE_MODE value is invalid; using metadata_only",
				"the REDACT_INPUT_MESSAGES value is invalid; prompt redaction stays on",
				"the AGENTO11Y_GUARDS_TIMEOUT_MS value is invalid; guards use the default",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES has unsupported names team; supported: user, repo, branch, all",
				"these auto tags resolved no value in this directory and are left off: branch",
				"these auto tags are also set in AGENTO11Y_TAGS, which wins: repo",
				"the AGENTO11Y_LOCAL value is not a boolean; local mode stays off",
			},
		},
		Agents: []AgentStatus{
			// The probe errored: the line says the state is unknown instead of
			// asserting "not configured" and "unknown" at once.
			{Name: "copilot", OnPath: false, Install: InstallStateUnknown, notInstalledLabel: "not configured", Note: "hook-based; stat /home/u/.copilot/hooks/agento11y.json: operation not permitted", Health: HealthWarn},
			{Name: "pi", OnPath: true, Install: InstallStateNotInstalled, Health: HealthWarn},
			// Installed through config with no CLI on PATH: the qualifier and the note
			// share one trailer after the version.
			{Name: "opencode", OnPath: false, Install: InstallStateInstalled, Version: "next", Note: "npm spec pinned", Health: HealthOK},
		},
		AutoUpdate:         envValue{Set: true, Value: "false", Source: sourceConfig, Key: "AGENTO11Y_AUTO_UPDATE"},
		AutoUpdateDisabled: true,
	}
}

// goldenProbedReport is a run whose probes all answered: every probe line is
// present and the config-only hint is suppressed.
func goldenProbedReport() *Report {
	r := goldenHealthyReport()
	// A transport error: nothing answered, so the row has no status and the cause
	// survives only on the message line.
	r.Conversations.Probe = &ProbeResult{URL: "https://sigil.example/api/v1/generations:export", Message: `Post "https://sigil.example/api/v1/generations:export": dial tcp 10.0.0.1:443: connect: connection refused`}
	r.Conversations.Health = HealthError
	r.Conversations.Messages = []string{"could not reach the conversations endpoint: " + describeProbe(r.Conversations.Probe)}
	r.Analytics.Probe = &AnalyticsProbe{
		Metrics: &ProbeResult{URL: "https://otlp.example/otlp/v1/metrics", StatusCode: 200, OK: true},
		Traces:  &ProbeResult{URL: "https://otlp.example/otlp/v1/traces", StatusCode: 403, Message: "the token is likely missing the metrics:write/traces:write scope"},
	}
	r.Analytics.Health = HealthError
	r.Analytics.Messages = otlpAuthMessages(r.Analytics.Probe)
	return r
}

// goldenRedirectedReport is the reported support case: the endpoint answers the
// export POST with a redirect to a login page, so conversations are broken even
// though the endpoint resolves and responds.
func goldenRedirectedReport() *Report {
	r := goldenHealthyReport()
	r.Conversations.Probe = &ProbeResult{
		URL:        "https://sigil.example/api/v1/generations:export",
		StatusCode: 302,
		Message:    "redirected to /login",
	}
	r.Conversations.Health = HealthError
	r.Conversations.Messages = []string{
		"the conversations endpoint redirected the export request (" + describeProbe(r.Conversations.Probe) +
			"), so AGENTO11Y_ENDPOINT is not an Agent Observability API URL. " + apiURLHint,
	}
	r.Analytics.Probe = &AnalyticsProbe{
		Metrics: &ProbeResult{URL: "https://otlp.example/otlp/v1/metrics", StatusCode: 200, OK: true},
		Traces:  &ProbeResult{URL: "https://otlp.example/otlp/v1/traces", StatusCode: 200, OK: true},
	}
	return r
}

func goldenForwardingSection() *LocalForwardingSection {
	primary := local.ForwardDestinationInfo{Name: "primary", Endpoint: "https://sigil.example/api/v1/generations:export", OTLPEndpoint: "https://otlp.example/otlp", HTTPGenerations: true, OTLP: true}
	return &LocalForwardingSection{
		Path: "/home/u/.config/agento11y/forwarding.toml", Health: HealthOK,
		Delivery: "available", Destinations: []local.ForwardDestinationInfo{primary},
		ForwardStatus: &ForwardStatus{
			Enabled: true, Mode: "full", Generations: true, OTLP: true, Hooks: true,
			Destinations: []ForwardDestinationStatus{{ForwardDestinationInfo: primary, Revision: 1}},
		},
	}
}

func goldenExtraOnlyForwardingReport() *Report {
	r := goldenMinimalReport()
	extra := local.ForwardDestinationInfo{Name: "archive", OTLPEndpoint: "https://collector.example.test/otlp", OTLP: true}
	r.LocalForwarding.Destinations = []local.ForwardDestinationInfo{extra}
	r.LocalForwarding.Delivery, r.LocalForwarding.DeliveryError = "available", ""
	r.LocalForwarding.ForwardStatus = &ForwardStatus{
		Enabled: true, Mode: "metadata_only", Generations: true, OTLP: true,
		Destinations: []ForwardDestinationStatus{{ForwardDestinationInfo: extra, Revision: 2}},
	}
	return r
}

func goldenUnavailableForwardingReport() *Report {
	r := goldenHealthyReport()
	r.LocalForwarding.ForwardStatus = nil
	r.LocalForwarding.Health = HealthWarn
	r.LocalForwarding.Delivery = "unavailable"
	r.LocalForwarding.DeliveryError = "daemon delivery status is unavailable; update the daemon or retry doctor"
	return r
}

func goldenFailingForwardingReport() *Report {
	r := goldenHealthyReport()
	st := liveForwardStatus()
	r.LocalForwarding.Health = HealthWarn
	r.LocalForwarding.ForwardStatus = &st
	r.LocalForwarding.Destinations = nil
	for _, destination := range st.Destinations {
		r.LocalForwarding.Destinations = append(r.LocalForwarding.Destinations, destination.ForwardDestinationInfo)
	}
	return r
}

// assertGoldenText compares got against the file at path, or rewrites the file
// when UPDATE_GOLDENS=1.
// goldenLocalHistoryGapsReport is a machine whose local mode was turned off in
// config.env while Claude Code's plugin is missing too, so both causes print.
func goldenLocalHistoryGapsReport() *Report {
	r := goldenMinimalReport()
	fileEnv := map[string]string{"AGENTO11Y_LOCAL": "false"}
	r.Config.Local = resolveFamily("LOCAL", nil, fileEnv).envValue()
	r.LocalHistory = localHistorySection(history.GapReport{
		Since: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
		Gaps: []history.AgentGap{
			{Agent: history.AgentClaudeCode, Sessions: 3, Newest: time.Date(2026, 12, 15, 11, 24, 30, 0, time.UTC)},
			{Agent: history.AgentCodex, Sessions: 1, Newest: time.Date(2026, 12, 14, 9, 5, 0, 0, time.UTC)},
		},
	}, nil, r.Config, r.Agents)
	return r
}

func assertGoldenText(t *testing.T, path, got string) {
	t.Helper()
	if os.Getenv("UPDATE_GOLDENS") == "1" {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatalf("write golden %s: %v", path, err)
		}
		t.Logf("UPDATE_GOLDENS=1: wrote %s", path)
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden %s (run with UPDATE_GOLDENS=1 to seed): %v", path, err)
	}
	if string(want) != got {
		t.Fatalf("golden mismatch for %s\nwant:\n%s\ngot:\n%s", path, want, got)
	}
}
