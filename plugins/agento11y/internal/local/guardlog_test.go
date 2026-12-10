package local

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/guard"
)

// guardLogNow pins the day file the hook tests write.
var guardLogNow = time.Date(2026, 12, 9, 10, 38, 12, 345_000_000, time.UTC)

func readGuardRecords(t *testing.T, s *Server) []guardRecord {
	t.Helper()
	var out []guardRecord
	require.NoError(t, s.storage.scanGuardRecords(time.Time{}, time.Time{}, func(rec guardRecord) {
		out = append(out, rec)
	}))
	return out
}

func expiredContext(t *testing.T) func(*http.Request) *http.Request {
	t.Helper()
	return func(r *http.Request) *http.Request {
		ctx, cancel := context.WithDeadline(r.Context(), time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return r.WithContext(ctx)
	}
}

func canceledContext(t *testing.T) func(*http.Request) *http.Request {
	t.Helper()
	return func(r *http.Request) *http.Request {
		ctx, cancel := context.WithCancel(r.Context())
		cancel()
		return r.WithContext(ctx)
	}
}

// redactThenAllowRules is an allow rule that runs after redactSecretRules.
const redactThenAllowRules = `
[[rules]]
rule_id = "allow.bash"
phase = "postflight"
priority = 10
action_on_fail = "allow"
tool_filter.blocked_names = ["Bash"]
`

// relayPairBody is a call whose input_json rewrite redactPairRules drops, so
// the relay cannot be prepared. textPart adds a second, kept redaction.
func relayPairBody(textPart string) string {
	return `{"phase":"postflight","input":{"output":[{"role":"assistant","parts":[` + textPart +
		`{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":` +
		`{"password":"hunter2","command":"curl -H sk-abc123"}}}]}]}}`
}

// TestGuardLog_OneRecordPerVerdict covers every return path of
// handleHookEvaluate: each acted-on verdict writes one record, and the paths
// whose answer nothing acts on write none.
func TestGuardLog_OneRecordPerVerdict(t *testing.T) {
	type want struct {
		outcome, decidedBy, ruleID string
		redactions                 []guardRedaction
	}
	cases := []struct {
		name         string
		relay        bool
		failOpen     bool
		rules        string
		body         string
		headers      map[string]string
		cloudStatus  int
		cloudRespond string
		cloudDelay   time.Duration
		opt          func(*testing.T) func(*http.Request) *http.Request
		wantStatus   int
		want         *want
	}{
		{name: "body_too_large", body: `{"phase":"postflight","input":"` + strings.Repeat("x", maxHookBodyBytes) + `"}`, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "decode_error", body: `{not json`, wantStatus: http.StatusBadRequest},
		{name: "local_caller_abort", rules: blockRmRules, body: hookRmToolCallBody, opt: canceledContext},
		{
			name: "local_error", rules: blockRmRules, body: hookRmToolCallBody, opt: expiredContext,
			want: &want{guardOutcomeFailClosed, guardDecidedNone, guard.EvaluationFailureRuleID, nil},
		},
		{name: "local_deny", rules: blockRmRules, body: hookRmToolCallBody, want: &want{guardOutcomeDeny, guardDecidedLocal, "block.rm", nil}},
		{name: "no_relay_allow", rules: blockRmRules, body: hookToolCallBody, want: &want{guardOutcomeAllow, guardDecidedLocal, "", nil}},
		{
			name: "no_relay_redact", rules: redactSecretRules, body: hookSecretToolCallBody,
			want: &want{guardOutcomeRedact, guardDecidedLocal, "redact.key", []guardRedaction{{RuleID: "redact.key", PatternID: "api_key", Count: 1}}},
		},
		{
			// The allow rule trips after the rewrite, so the record names the
			// rule that rewrote.
			name: "no_relay_redact_then_allow", rules: redactSecretRules + redactThenAllowRules, body: hookSecretToolCallBody,
			want: &want{guardOutcomeRedact, guardDecidedLocal, "redact.key", []guardRedaction{{RuleID: "redact.key", PatternID: "api_key", Count: 1}}},
		},
		{
			name: "relay_prepare_fail_open", relay: true, failOpen: true, rules: redactPairRules, body: relayPairBody(""),
			want: &want{guardOutcomeFailOpen, guardDecidedNone, "", nil},
		},
		{
			name: "relay_prepare_fail_open_keeps_redaction", relay: true, failOpen: true, rules: redactPairRules,
			body: relayPairBody(`{"kind":"text","text":"also sk-abc123"},`),
			want: &want{guardOutcomeFailOpen, guardDecidedNone, "redact.pair", []guardRedaction{{RuleID: "redact.pair", PatternID: "api_key", Count: 1}}},
		},
		{
			name: "relay_prepare_fail_closed", relay: true, rules: redactPairRules, body: relayPairBody(`{"kind":"text","text":"also sk-abc123"},`),
			want: &want{guardOutcomeFailClosed, guardDecidedNone, guard.EvaluationFailureRuleID, nil},
		},
		{
			name: "cloud_deny", relay: true, body: hookToolCallBody, cloudRespond: `{"action":"deny","rule_id":"cloud.r1","reason":"blocked by policy"}`,
			want: &want{guardOutcomeDeny, guardDecidedCloud, "cloud.r1", nil},
		},
		{name: "cloud_allow", relay: true, body: hookToolCallBody, want: &want{guardOutcomeAllow, guardDecidedCloud, "", nil}},
		{
			name: "cloud_allow_keeps_local_redaction", relay: true, rules: redactSecretRules, body: hookSecretToolCallBody,
			want: &want{guardOutcomeRedact, guardDecidedCloud, "redact.key", []guardRedaction{{RuleID: "redact.key", PatternID: "api_key", Count: 1}}},
		},
		{
			name: "cloud_deny_drops_local_redaction", relay: true, rules: redactSecretRules, body: hookSecretToolCallBody,
			cloudRespond: `{"action":"deny","rule_id":"cloud.r1"}`,
			want:         &want{guardOutcomeDeny, guardDecidedCloud, "cloud.r1", nil},
		},
		{name: "cloud_caller_abort", relay: true, failOpen: true, body: hookToolCallBody, cloudDelay: 500 * time.Millisecond, opt: abortDuringCall},
		{
			name: "cloud_fail_open", relay: true, failOpen: true, body: hookToolCallBody, cloudStatus: http.StatusServiceUnavailable,
			want: &want{guardOutcomeFailOpen, guardDecidedNone, "", nil},
		},
		{
			// Fail-open runs the rewritten call, so the record names the rule that
			// rewrote it, not the allow rule that tripped after the rewrite.
			name: "cloud_fail_open_redact_then_allow", relay: true, failOpen: true, rules: redactSecretRules + redactThenAllowRules,
			body: hookSecretToolCallBody, cloudStatus: http.StatusServiceUnavailable,
			want: &want{guardOutcomeFailOpen, guardDecidedNone, "redact.key", []guardRedaction{{RuleID: "redact.key", PatternID: "api_key", Count: 1}}},
		},
		{
			name: "cloud_fail_closed", relay: true, body: hookToolCallBody, cloudStatus: http.StatusServiceUnavailable,
			want: &want{guardOutcomeFailClosed, guardDecidedNone, guard.EvaluationFailureRuleID, nil},
		},
		{
			// No rules, so the local engine finishes on an expired deadline and
			// the Cloud budget is already spent.
			name: "cloud_budget_spent_fail_open", relay: true, failOpen: true, body: hookToolCallBody, opt: expiredContext,
			want: &want{guardOutcomeFailOpen, guardDecidedNone, "", nil},
		},
		{
			name: "cloud_budget_spent_fail_closed", relay: true, body: hookToolCallBody, opt: expiredContext,
			want: &want{guardOutcomeFailClosed, guardDecidedNone, guard.EvaluationFailureRuleID, nil},
		},
		{name: "forwarded_deny", rules: blockRmRules, body: hookRmToolCallBody, headers: map[string]string{ForwardMarkerHeader: "1"}},
		{name: "forwarded_relay_allow", relay: true, body: hookToolCallBody, headers: map[string]string{ForwardMarkerHeader: "1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var s *Server
			var cloud *hookCloud
			if tc.relay {
				cloud = newHookCloud(t)
				if tc.cloudStatus != 0 {
					cloud.status = tc.cloudStatus
				}
				if tc.cloudRespond != "" {
					cloud.respond = tc.cloudRespond
				}
				cloud.delay = tc.cloudDelay
				s, _ = newForwardingTestServer(t, cloud.srv, hookEnv(cloud.srv.URL, map[string]string{
					"AGENTO11Y_GUARDS_FAIL_OPEN": strconv.FormatBool(tc.failOpen),
				}))
			} else {
				s, _, _ = newGuardsServer(t)
			}
			if tc.rules != "" {
				writeGuardsFileFor(t, s, tc.rules)
			}
			s.now = func() time.Time { return guardLogNow }
			var opts []func(*http.Request) *http.Request
			if tc.opt != nil {
				opts = append(opts, tc.opt(t))
			}

			status, _ := postHook(t, s, tc.body, tc.headers, opts...)
			wantStatus := tc.wantStatus
			if wantStatus == 0 {
				wantStatus = http.StatusOK
			}
			require.Equal(t, wantStatus, status)

			records := readGuardRecords(t, s)
			if tc.want == nil {
				assert.Empty(t, records)
				return
			}
			require.Len(t, records, 1)
			rec := records[0]
			assert.Equal(t, guardRecordVersion, rec.V)
			assert.Equal(t, guardLogNow, rec.TS)
			assert.Equal(t, "postflight", rec.Phase)
			assert.Equal(t, tc.want.outcome, rec.Outcome)
			assert.Equal(t, tc.want.decidedBy, rec.DecidedBy)
			assert.Equal(t, tc.want.ruleID, rec.RuleID)
			assert.Equal(t, tc.want.redactions, rec.Redactions)
			assert.Equal(t, []guardToolCall{{ID: "c1", Name: "Bash"}}, rec.ToolCalls)
			assert.FileExists(t, filepath.Join(s.storage.Dir(), GuardsDir, "2026-12-09.jsonl"))
		})
	}
}

func TestGuardLog_DestructivePackDeny(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"destructive":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body := `{"phase":"postflight","context":{"agent_name":"claude-code","agent_version":"2.1.0","conversation_id":"conv-1"},` +
		`"input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"toolu_1","name":"Bash","input_json":{"command":"rm -rf /tmp/x"}}}]}]}}`
	status, out := postHook(t, s, body, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, agento11y.HookActionDeny, out.Action)

	records := readGuardRecords(t, s)
	require.Len(t, records, 1)
	rec := records[0]
	assert.Equal(t, guardOutcomeDeny, rec.Outcome)
	assert.Equal(t, guardDecidedLocal, rec.DecidedBy)
	assert.Equal(t, "pack.destructive", rec.RuleID)
	assert.Equal(t, "claude-code", rec.Agent)
	assert.Equal(t, "2.1.0", rec.AgentVersion)
	assert.Equal(t, "conv-1", rec.ConversationID)
	assert.Equal(t, []guardToolCall{{ID: "toolu_1", Name: "Bash"}}, rec.ToolCalls)
	require.NotEmpty(t, rec.Evaluations)
	assert.Equal(t, "pack.destructive", rec.Evaluations[len(rec.Evaluations)-1].RuleID)

	raw := readGuardFiles(t, s)
	assert.NotContains(t, raw, "rm -rf")
	assert.NotContains(t, raw, out.Reason, "the reason quotes the matched command")
}

// TestGuardLog_SecretNeverStored reads the raw bytes of every guard file: a
// redacted secret, the command around it, and the rewritten input must not
// reach disk.
func TestGuardLog_SecretNeverStored(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"secrets":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	const token = "ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const command = "echo " + token
	body := `{"phase":"postflight","context":{"agent_name":"claude-code"},"input":{"output":[{"role":"assistant",` +
		`"parts":[{"kind":"tool_call","tool_call":{"id":"c1","name":"Bash","input_json":{"command":"` + command + `"}}}]}]}}`
	status, out := postHook(t, s, body, nil)
	require.Equal(t, http.StatusOK, status)
	require.NotNil(t, out.TransformedInput)

	raw := readGuardFiles(t, s)
	assert.NotContains(t, raw, token)
	assert.NotContains(t, raw, "ghp_")
	assert.NotContains(t, raw, "echo")
	assert.NotContains(t, raw, "REDACTED")

	records := readGuardRecords(t, s)
	require.Len(t, records, 1)
	assert.Equal(t, guardOutcomeRedact, records[0].Outcome)
	assert.Equal(t, "pack.secrets", records[0].RuleID)
	assert.Equal(t, []guardRedaction{{RuleID: "pack.secrets", PatternID: "github-pat", Count: 1}}, records[0].Redactions)
}

func readGuardFiles(t *testing.T, s *Server) string {
	t.Helper()
	dir := filepath.Join(s.storage.Dir(), GuardsDir)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	var all strings.Builder
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		require.NoError(t, err)
		all.Write(data)
	}
	return all.String()
}

func TestPruneGuardLog(t *testing.T) {
	storage, err := NewStorage(t.TempDir())
	require.NoError(t, err)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	dir := filepath.Join(storage.Dir(), GuardsDir)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	old := now.AddDate(0, 0, -366).Format(guardDayLayout) + ".jsonl"
	kept := now.AddDate(0, 0, -364).Format(guardDayLayout) + ".jsonl"
	edge := now.AddDate(0, 0, -365).Format(guardDayLayout) + ".jsonl"
	for _, name := range []string{old, kept, edge, "notes.txt", "2020-1-1.jsonl", "2020-01-01.json"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o600))
	}

	storage.PruneGuardLog(now, guardLogRetention)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.ElementsMatch(t, []string{kept, edge, "notes.txt", "2020-1-1.jsonl", "2020-01-01.json"}, names,
		"only a day that ended more than 365 days ago is deleted")
}

func TestPruneGuardLog_NoDirectory(t *testing.T) {
	storage, err := NewStorage(t.TempDir())
	require.NoError(t, err)
	storage.PruneGuardLog(time.Now(), guardLogRetention)
	assert.NoDirExists(t, filepath.Join(storage.Dir(), GuardsDir))
}
