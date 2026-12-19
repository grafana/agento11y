package guardeval

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/grafana/agento11y/go/agento11y"
)

// Deterministic guard evaluation for --local mode. regex is the one kind that
// runs here, entirely in-process, so the daemon enforces it offline. The kinds
// it does not run (llm_judge, prompt_guard, heuristic, json_schema) are
// accepted but skipped, so an imported Cloud ruleset stays loadable and those
// rules never fire. Any other kind is an error: a typo like "regexp" would
// otherwise compile to nothing and leave the rule inert while the UI reports it
// as a cloud-only rule.
//
// Pass semantics: a rule's action_on_fail fires when an evaluator does NOT pass
// (passed == false). For a regex evaluator with reject:true (the common
// "block on match" case) a match means passed == false, so the rule denies.

const (
	evaluatorKindRegex = "regex"
	// The kinds parsed and never run locally. The first three need a model. The
	// fourth, json_schema, needs a subject that is a JSON document, and no local
	// target produces one: every target flattens to labelled text, and the
	// tool-call form ("[tool_call] name {…}") never parses. Running it would
	// deny every call it matched, on a rule whose author expected it to check a
	// structured answer. Cloud evaluates it against what it holds.
	evaluatorKindHeuristic   = "heuristic"
	evaluatorKindLLMJudge    = "llm_judge"
	evaluatorKindPromptGuard = "prompt_guard"
	evaluatorKindJSONSchema  = "json_schema"

	evalTargetResponse     = "response"
	evalTargetInput        = "input"
	evalTargetSystemPrompt = "system_prompt"
	// evalTargetToolArguments evaluates one decoded JSON argument document per
	// proposed tool call. It preserves the labelled tool-call prefix, so rules
	// can combine a tool identity with argument content without JSON escapes
	// hiding the value they inspect.
	evalTargetToolArguments = "tool_arguments"
	// evalTargetShellCommand evaluates the decoded command line of a shell tool
	// call instead of the flattened, JSON-escaped tool call text. See shell.go.
	evalTargetShellCommand = "shell_command"
)

// compiledEvaluator is a ready-to-run inline evaluator. The shell cache holds
// per-request Bash parsing state; regex evaluators ignore it. Evidence is nil
// outside replay.
type compiledEvaluator interface {
	kind() string
	evaluate(agento11y.HookInput, *shellRequestCache, *ReplayEvidence) (ran, passed bool, explanation string)
}

type regexEvaluator struct {
	target string
	// shell is the shell_command projection config (tool names and command
	// keys). Only the shell_command target reads it.
	shell   shellConfig
	regexes []*regexp.Regexp
	reject  bool
}

func (*regexEvaluator) kind() string { return evaluatorKindRegex }

// compileEvaluator compiles one inline evaluator spec. regex yields a runnable
// evaluator; the Cloud kinds return (nil, nil) so the loader keeps the rule but
// never runs them. A malformed regex config or an unrecognised kind returns an
// error, which the PUT validation surfaces as a 400 and the loader reports as a
// skipped rule.
func compileEvaluator(spec EvaluatorSpec) (compiledEvaluator, error) {
	kind := strings.ToLower(strings.TrimSpace(spec.Kind))
	switch kind {
	case evaluatorKindRegex:
		target, shell, err := parseTargetAndShell(spec.Config)
		if err != nil {
			return nil, err
		}
		patterns := extractRegexPatterns(spec.Config)
		if len(patterns) == 0 {
			return nil, fmt.Errorf("regex evaluator requires pattern or patterns")
		}
		res := make([]*regexp.Regexp, 0, len(patterns))
		for _, p := range patterns {
			re, err := regexp.Compile(p)
			if err != nil {
				return nil, fmt.Errorf("regex evaluator pattern %q: %w", p, err)
			}
			res = append(res, re)
		}
		reject, err := cfgBool(spec.Config, "reject", false)
		if err != nil {
			return nil, err
		}
		return &regexEvaluator{
			target:  target,
			shell:   shell,
			regexes: res,
			reject:  reject,
		}, nil
	case evaluatorKindHeuristic, evaluatorKindLLMJudge, evaluatorKindPromptGuard, evaluatorKindJSONSchema:
		// Kept so a Cloud ruleset round-trips, never run.
		return nil, nil
	case "":
		return nil, fmt.Errorf("evaluator kind is required")
	default:
		return nil, fmt.Errorf("evaluator kind %q is not supported locally (runs locally: regex; accepted but never run: heuristic, llm_judge, prompt_guard, json_schema)", kind)
	}
}

// evaluate runs the patterns against the original input. ran is false when
// the evaluator has nothing to judge, which the caller records as no evaluation
// at all. passed and explanation are the outcome and the text for the deny
// reason.
//
// Every subject is matched on its own. The tool_arguments target contributes
// one subject per tool call, and shell_command several per call (the command,
// its unquoted form, and each simple command in it, as written and from its
// name on), so a pattern cannot match
// text formed by joining two calls; every other target contributes exactly one.
// Several subjects still give one verdict: the evaluator answers on whether any
// subject matched.
func (ce *regexEvaluator) evaluate(in agento11y.HookInput, _ *shellRequestCache, evidence *ReplayEvidence) (ran, passed bool, explanation string) {
	if ce.target == evalTargetShellCommand && shellCommandTooLong(in, ce.shell, evidence) {
		// Too long to read safely, so no pattern can clear it.
		return true, false, "shell command is too long to judge"
	}
	subjects := subjectsFor(ce.target, in, ce.shell)
	if len(subjects) == 0 {
		// shell_command and tool_arguments can project nothing. A rule written
		// about those subjects has no opinion on a request with no matching calls,
		// so it must not fail here: a required-pattern rule would otherwise deny
		// every unrelated request.
		return false, true, ""
	}
	if evidence != nil && (ce.target == evalTargetInput || ce.target == evalTargetSystemPrompt) && strings.TrimSpace(subjects[0]) == "" {
		evidence.Indeterminate = true
	}

	matched := false
	for _, subject := range subjects {
		if matchesAnyRegex(ce.regexes, subject) {
			matched = true
			break
		}
	}
	passed = matched
	if ce.reject {
		passed = !matched
	}
	if !passed {
		// With reject the failure is a match; without it the failure is the absence
		// of a required match. The text lands in the deny reason and in the
		// recorded telemetry, so it must say which happened.
		if ce.reject {
			explanation = "matched a blocked pattern"
		} else {
			explanation = "did not match a required pattern"
		}
	}
	return true, passed, explanation
}

func matchesAnyRegex(regexes []*regexp.Regexp, subject string) bool {
	for _, re := range regexes {
		if re.MatchString(subject) {
			return true
		}
	}
	return false
}

// flatten renders messages to a single string for matching. A tool call renders
// as "[tool_call] name input_json" so a regex can match the tool name and
// arguments; text parts are trimmed; thinking and tool results are skipped. The
// exact string here is the contract a regex is written against, so it must stay
// stable.
func flatten(messages []agento11y.Message) string {
	if len(messages) == 0 {
		return ""
	}
	parts := make([]string, 0, len(messages))
	for _, m := range messages {
		for i := range m.Parts {
			if f := flattenPart(m.Parts[i]); f != "" {
				parts = append(parts, f)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func flattenPart(p agento11y.Part) string {
	parts := make([]string, 0, 2)
	if text := strings.TrimSpace(p.Text); text != "" {
		parts = append(parts, text)
	}
	if p.ToolCall != nil {
		name := strings.TrimSpace(p.ToolCall.Name)
		input := strings.TrimSpace(string(p.ToolCall.InputJSON))
		tool := "[tool_call]"
		if name != "" {
			tool += " " + name
		}
		if input != "" {
			tool += " " + input
		}
		parts = append(parts, tool)
	}
	return strings.Join(parts, "\n")
}

// parseEvalTarget validates the target; empty defaults to "response". The
// comparison is case-insensitive, like kind, phase, and action_on_fail: a
// hand-written "Shell_Command" would otherwise fail to compile and take the
// whole rule out of enforcement.
func parseEvalTarget(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return evalTargetResponse, nil
	}
	switch trimmed {
	case evalTargetResponse, evalTargetInput, evalTargetSystemPrompt, evalTargetToolArguments, evalTargetShellCommand:
		return trimmed, nil
	default:
		// The message quotes what was written, not the lowercased form, so it
		// names the text to go and change.
		return "", fmt.Errorf("target %q is invalid; must be one of: response, input, system_prompt, tool_arguments, shell_command", strings.TrimSpace(raw))
	}
}

func parseTargetAndShell(config map[string]any) (string, shellConfig, error) {
	target, err := parseEvalTarget(cfgString(config, "target", ""))
	if err != nil {
		return "", shellConfig{}, err
	}
	shell, err := parseShellConfig(config)
	if err != nil {
		return "", shellConfig{}, err
	}
	return target, shell, nil
}

// subjectsFor returns the subjects an evaluator judges for the given target. It
// computes only the target it returns: the shell_command and tool_arguments
// projections decode JSON per tool call, and flattening a long message history
// is not free either. tool_arguments yields one subject per tool call, and
// shell_command several (the command, its unquoted form, and each simple
// command in it), or none when the call runs no command; every other target
// yields exactly one.
func subjectsFor(target string, in agento11y.HookInput, shell shellConfig) []string {
	switch target {
	case evalTargetShellCommand:
		return shellCommands(in, shell)
	case evalTargetToolArguments:
		return toolArguments(in.Output)
	case evalTargetInput:
		return []string{flatten(in.Messages)}
	case evalTargetSystemPrompt:
		return []string{in.SystemPrompt}
	default:
		return []string{flatten(in.Output)}
	}
}

// toolArguments renders one stable, decoded tool-call subject per output call.
// A malformed JSON argument is kept as written so a rule can still match a
// literal payload rather than silently losing coverage.
func toolArguments(messages []agento11y.Message) []string {
	subjects := make([]string, 0)
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.ToolCall == nil {
				continue
			}
			name := strings.TrimSpace(part.ToolCall.Name)
			// Use the same canonicalization as tool-qualified policy matches.
			// Besides decoding JSON escapes, it preserves large JSON numbers and
			// leaves <, >, and & readable instead of HTML-escaping them.
			input := toolArgsForMatch(part.ToolCall.InputJSON)
			subject := "[tool_call]"
			if name != "" {
				subject += " " + name
			}
			if input != "" {
				subject += " " + input
			}
			subjects = append(subjects, subject)
		}
	}
	return subjects
}

func cfgString(config map[string]any, key, def string) string {
	if config == nil {
		return def
	}
	if v, ok := config[key].(string); ok {
		return v
	}
	return def
}

func cfgBool(config map[string]any, key string, def bool) (bool, error) {
	raw, present := config[key]
	if !present {
		return def, nil
	}
	if v, ok := raw.(bool); ok {
		return v, nil
	}
	return false, fmt.Errorf("%s must be a boolean", key)
}

// extractRegexPatterns reads a single "pattern" string or a "patterns" array of
// strings from the evaluator config.
func extractRegexPatterns(config map[string]any) []string {
	if config == nil {
		return nil
	}
	if pattern, ok := config["pattern"].(string); ok && strings.TrimSpace(pattern) != "" {
		return []string{strings.TrimSpace(pattern)}
	}
	switch typed := config["patterns"].(type) {
	case []any:
		out := make([]string, 0, len(typed))
		for _, v := range typed {
			if s, ok := v.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	}
	return nil
}
