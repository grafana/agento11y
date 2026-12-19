package guardeval

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func replayParity(t *testing.T, req agento11y.HookEvaluateRequest, rules ...Rule) (Response, ReplayEvidence) {
	t.Helper()
	engine := NewRulesEngine(rawRules(t, rules...), nil, nil)
	require.Empty(t, engine.Status().Errors)
	live, transform, err := engine.EvaluateWithTransform(t.Context(), req)
	require.NoError(t, err)
	var evidence ReplayEvidence
	got, replayTransform, err := engine.EvaluateWithTransform(WithReplayEvidence(t.Context(), &evidence), req)
	require.NoError(t, err)
	assert.Equal(t, live, got)
	assert.Equal(t, transform, replayTransform)
	return got, evidence
}

func TestReplayEvidenceTransformOrderAndDecision(t *testing.T) {
	const args = `{"command":"echo synthetic synthetic"}`
	for _, action := range []string{"allow", "deny"} {
		t.Run(action, func(t *testing.T) {
			req := toolCall("Bash", args)
			later := redactRule("after-stop", 50, "final", "late")
			later.Match = map[string]any{"tags.missing": "yes"}
			resp, evidence := replayParity(t, req,
				redactRule("second", 30, "intermediate", "final"),
				redactRule("first", 10, "synthetic", "intermediate"),
				redactRule("no-change", 15, "synthetic", "miss"),
				toolFilterRule("warning", 20, "warn", "Bash"),
				toolFilterRule("decision", 40, action, "Bash(*synthetic*)"),
				later,
			)
			assert.Equal(t, ReplayEvidence{Transforms: []string{"first", "second"}}, evidence)
			assert.Equal(t, "decision", resp.RuleID)
			assert.Equal(t, action, string(resp.Action))
			assert.Equal(t, args, string(req.Input.Output[0].Parts[0].ToolCall.InputJSON))
			if action == "allow" {
				require.NotNil(t, resp.TransformedInput)
				assert.JSONEq(t, `{"command":"echo final final"}`, string(resp.TransformedInput.Output[0].Parts[0].ToolCall.InputJSON))
			} else {
				assert.Nil(t, resp.TransformedInput)
			}
		})
	}
}

func TestReplayEvidenceDroppedRewrite(t *testing.T) {
	resp, evidence := replayParity(t, toolCall("Bash", `{"command":"echo synthetic"}`),
		redactRule("invalid", 1, "synthetic", `"`),
		redactRule("kept", 2, "synthetic", "masked"),
	)
	assert.Equal(t, "kept", resp.RuleID)
	assert.Equal(t, ReplayEvidence{Transforms: []string{"kept"}, Indeterminate: true}, evidence)
}

func TestReplayEvidenceSelectors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		match   map[string]any
		missing bool
	}{
		{"agent name", map[string]any{"agent_name": "codex"}, true},
		{"agent version", map[string]any{"agent_version": "2*"}, true},
		{"model name", map[string]any{"model.name": "gpt*"}, true},
		{"model provider placeholder", map[string]any{"model.provider": "openai"}, true},
		{"missing tag", map[string]any{"tags.team": "api"}, true},
		{"missing value matches wildcard", map[string]any{"tags.team": "*"}, true},
		{"known match and missing selector", map[string]any{"tags.env": "prod", "tags.team": "api"}, true},
		{"known mismatch first", map[string]any{"tags.env": "dev", "tags.team": "api"}, false},
		{"known mismatch last", map[string]any{"agent_name": "codex", "tags.env": "dev"}, false},
		{"known match", map[string]any{"tags.env": "prod"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := toolCall("Read", `{"path":"file"}`)
			req.Context.Model = &agento11y.HookModel{Provider: "unknown"}
			req.Context.Tags = map[string]string{"env": "prod"}
			rule := toolFilterRule("scoped", 10, "deny", "Read")
			rule.Match = tc.match
			_, evidence := replayParity(t, req, rule)
			assert.Equal(t, tc.missing, evidence.Indeterminate)
		})
	}
}

func TestReplayEvidenceMissingSelectorOnlyMattersIfRuleCanAct(t *testing.T) {
	req := toolCall("Bash", `{"command":"git reset --hard"}`)
	req.Context.AgentName = "codex"
	git := replayRegex("git", "shell_command", `git reset --hard`)
	git.Priority = 10
	mixed := toolFilterRule("mixed", 1, "deny", "Write")
	mixed.Evaluators = git.Evaluators
	for _, tc := range []struct {
		name    string
		rule    Rule
		unknown bool
	}{
		{"other tool", toolFilterRule("write", 1, "deny", "Write"), false},
		{"other arguments", toolFilterRule("push", 1, "deny", "Bash(*push*)"), false},
		{"matching exception", toolFilterRule("allow", 1, "allow", "Bash(*reset*)"), true},
		{"warning", toolFilterRule("warn", 1, "warn", "Bash"), false},
		{"other command", replayRegex("push", "shell_command", "git push"), false},
		{"filter misses but evaluator trips", mixed, true},
		{"missing evaluator input", replayRegex("input", "input", "prompt"), true},
		{"no rewrite", redactRule("nothing", 1, "other", "masked"), false},
		{"possible rewrite", redactRule("rewrite", 1, "reset", "masked"), true},
		{"failed rewrite", redactRule("failed", 1, "reset", `"`), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.rule.Match = map[string]any{"agent_version": "2*"}
			resp, evidence := replayParity(t, req, tc.rule, git)
			assert.Equal(t, "git", resp.RuleID)
			assert.Equal(t, tc.unknown, evidence.Indeterminate)
			assert.Empty(t, evidence.Transforms)
		})
	}
}

func TestReplayEvidenceMissingSelectorChecksCurrentRewrite(t *testing.T) {
	req := toolCall("Bash", `{"command":"echo original"}`)
	first := redactRule("first", 1, "original", "masked")
	second := redactRule("second", 2, "original", "hidden")
	second.Match = map[string]any{"agent_version": "2*"}
	_, evidence := replayParity(t, req, first, second)
	assert.Equal(t, ReplayEvidence{Transforms: []string{"first"}}, evidence)
	second.Transform.Patterns[0].Regex = "masked"
	_, evidence = replayParity(t, req, first, second)
	assert.Equal(t, ReplayEvidence{Transforms: []string{"first"}, Indeterminate: true}, evidence)
}

func replayRegex(id, target, pattern string) Rule {
	return Rule{RuleID: id, Evaluators: []EvaluatorSpec{{Kind: "regex", Config: map[string]any{
		"target": target, "pattern": pattern, "reject": true,
	}}}}
}

func TestReplayEvidenceMissingInputs(t *testing.T) {
	shell := replayRegex("shell", "shell_command", "git")
	input := replayRegex("input", "input", "prompt")
	system := replayRegex("system", "system_prompt", "prompt")
	preflight := input
	preflight.Phase = "preflight"
	filtered := input
	filtered.ToolFilter = &ToolFilterConfig{BlockedNames: []string{"Read"}}
	cloud := Rule{RuleID: "cloud", Match: map[string]any{"agent_version": "1"}, Evaluators: []EvaluatorSpec{{Kind: "llm_judge"}}}
	req := toolCall("Read", `{}`)
	withPrompt := req
	withPrompt.Input.Messages = []agento11y.Message{{Parts: []agento11y.Part{{Text: "prompt"}}}}
	withPrompt.Input.SystemPrompt = "system prompt"
	for _, tc := range []struct {
		name    string
		req     agento11y.HookEvaluateRequest
		rule    Rule
		missing bool
	}{
		{"absent input", req, input, true},
		{"absent system prompt", req, system, true},
		{"recorded input", withPrompt, input, false},
		{"recorded system prompt", withPrompt, system, false},
		{"other phase", req, preflight, false},
		{"tool filter decided before prompt check", req, filtered, false},
		{"cloud only", req, cloud, false},
		{"unrelated tool", req, shell, false},
		{"missing command", toolCall("Bash", `{}`), shell, true},
		{"missing tool name", toolCall("", `{}`), shell, true},
		{"missing arguments", toolCall("Bash", ""), shell, true},
		{"null arguments", toolCall("Bash", "null"), shell, true},
		{"partial arguments", toolCall("Bash", `{"command":"git`), shell, true},
		{"at limit", toolCall("Bash", `{"command":"`+strings.Repeat("x", maxShellCommandBytes)+`"}`), shell, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, evidence := replayParity(t, tc.req, tc.rule)
			assert.Equal(t, tc.missing, evidence.Indeterminate)
		})
	}
	t.Run("over limit", func(t *testing.T) {
		long := toolCall("Bash", `{"command":"`+strings.Repeat("x", maxShellCommandBytes+1)+`"}`)
		resp, evidence := replayParity(t, long, shell)
		assert.Equal(t, agento11y.HookActionDeny, resp.Action)
		assert.True(t, evidence.Indeterminate)
		assert.Empty(t, ReplayShellSubjects(long.Input))
	})
}

func TestReplayShellSubjectsIncludeOverlappingCommands(t *testing.T) {
	req := toolCall("LOCAL_SHELL", `{"action":{"command":["bash","-lc","git 'push' -f && git reset --hard"]}}`)
	req.Input.Messages = toolCall("Bash", `{"command":"git clean -f"}`).Input.Output
	push := replayRegex("push", "shell_command", `^git push -f$`)
	reset := replayRegex("reset", "shell_command", `^git reset --hard$`)
	resp, evidence := replayParity(t, req, push, reset)
	assert.False(t, evidence.Indeterminate)
	assert.Equal(t, "push", resp.RuleID)
	resp, _ = replayParity(t, req, reset)
	assert.Equal(t, "reset", resp.RuleID)
	subjects := ReplayShellSubjects(req.Input)
	assert.Equal(t, subjectsFor(evalTargetShellCommand, req.Input, mustShellConfig(t, nil)), subjects)
	assert.Contains(t, subjects, "git push -f")
	assert.Contains(t, subjects, "git reset --hard")
	assert.NotContains(t, subjects, "git clean -f")
}

func TestReplayEvidenceIsPerEvaluation(t *testing.T) {
	engine := NewRulesEngine(rawRules(t, redactRule("rewrite", 1, "input", "masked")), nil, nil)
	for _, name := range []string{"first", "second"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var evidence ReplayEvidence
			ctx := WithReplayEvidence(t.Context(), &evidence)
			_, _, err := engine.EvaluateWithTransform(ctx, toolCall("Read", `{"path":"input"}`))
			require.NoError(t, err)
			require.Equal(t, []string{"rewrite"}, evidence.Transforms)
			_, _, err = engine.EvaluateWithTransform(ctx, toolCall("Read", `{"path":"other"}`))
			require.NoError(t, err)
			assert.Zero(t, evidence)
		})
	}
}

func TestReplayEvidenceCancellation(t *testing.T) {
	for _, raw := range [][]json.RawMessage{nil, rawRules(t, redactRule("rewrite", 1, "input", "masked"))} {
		engine := NewRulesEngine(raw, nil, nil)
		var evidence ReplayEvidence
		ctx, cancel := context.WithCancel(WithReplayEvidence(t.Context(), &evidence))
		cancel()
		resp, transform, err := engine.EvaluateWithTransform(ctx, toolCall("Read", `{"path":"input"}`))
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, resp)
		assert.Nil(t, transform)
		assert.Zero(t, evidence)
	}
}
