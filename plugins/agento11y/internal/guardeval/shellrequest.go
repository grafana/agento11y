package guardeval

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/grafana/agento11y/go/agento11y"
)

// ShellMetadata attests the dialect of the final command after host rewrites.
// Hosts must supply it separately from model-controlled arguments.
// Indices address the original output message and part, not caller-controlled call IDs.
type ShellMetadata struct {
	MessageIndex int    `json:"message_index"`
	PartIndex    int    `json:"part_index"`
	Dialect      string `json:"dialect"`
}

type shellCallPosition struct{ message, part int }

type shellRequestCache struct {
	ctx      context.Context
	metadata map[shellCallPosition]string
	results  map[shellCallPosition]shellAnalysis
}

func newShellRequestCache(ctx context.Context, metadata []ShellMetadata) *shellRequestCache {
	cache := &shellRequestCache{ctx: ctx, metadata: make(map[shellCallPosition]string), results: make(map[shellCallPosition]shellAnalysis)}
	for _, item := range metadata {
		position := shellCallPosition{item.MessageIndex, item.PartIndex}
		if _, duplicate := cache.metadata[position]; duplicate {
			cache.metadata[position] = ""
		} else {
			cache.metadata[position] = item.Dialect
		}
	}
	return cache
}

// parses reports whether Bash parsing applies to a call: the host attested
// bash for its position and the tool is named Bash.
func (c *shellRequestCache) parses(position shellCallPosition, tc *agento11y.ToolCall) bool {
	return c.metadata[position] == "bash" && (tc.Name == "Bash" || tc.Name == "bash")
}

func (c *shellRequestCache) analysis(position shellCallPosition, tc *agento11y.ToolCall) shellAnalysis {
	if result, found := c.results[position]; found {
		return result
	}
	result := shellAnalysis{incomplete: "unsupported shell input shape"}
	var input map[string]json.RawMessage
	var source *string
	if json.Unmarshal(tc.InputJSON, &input) == nil && json.Unmarshal(input["command"], &source) == nil && source != nil && strings.TrimSpace(*source) != "" {
		result = analyzeShell(c.ctx, *source)
	}
	c.results[position] = result
	return result
}

// shellPolicyEvaluator runs a stock pack's regex rule with Bash parsing. A
// call without attested Bash keeps the regex result. An attested call is judged
// by the policy alone when the analysis completes; otherwise the regex also
// runs and either can deny.
type shellPolicyEvaluator struct {
	profile  ShellPolicyProfile
	fallback *regexEvaluator
}

// Keep evaluation diagnostics compatible with the saved regex rules.
func (e *shellPolicyEvaluator) kind() string { return e.fallback.kind() }

func (e *shellPolicyEvaluator) evaluate(in agento11y.HookInput, cache *shellRequestCache, evidence *ReplayEvidence) (ran, passed bool, explanation string) {
	if !e.parsesAny(in, cache) {
		return e.fallback.evaluate(in, cache, evidence)
	}
	passed = true
	var reasons []string
	note := func(reason string) {
		if reason != "" && !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}
	for mi, message := range in.Output {
		for pi, part := range message.Parts {
			if cache.ctx.Err() != nil {
				return ran, false, "shell analysis canceled"
			}
			if part.ToolCall == nil || !e.fallback.shell.matchesTool(part.ToolCall.Name) {
				continue
			}
			position := shellCallPosition{mi, pi}
			parsed := cache.parses(position, part.ToolCall)
			denied, incomplete := false, ""
			if parsed {
				denied, incomplete = checkShellPolicy(e.profile, cache.analysis(position, part.ToolCall))
				if denied {
					note(fmt.Sprintf("Bash parsing matched the %s policy", e.profile))
				}
			}
			if !parsed || incomplete != "" {
				call := agento11y.HookInput{Output: []agento11y.Message{{Parts: []agento11y.Part{part}}}}
				fallbackRan, fallbackPassed, detail := e.fallback.evaluate(call, cache, evidence)
				if !fallbackRan && !denied {
					continue
				}
				denied = denied || (fallbackRan && !fallbackPassed)
				if parsed {
					reason := "Bash parsing incomplete (" + incomplete + "); used regex matching"
					if detail != "" {
						reason += "; " + detail
					}
					detail = reason
				}
				note(detail)
			}
			ran = true
			if denied {
				passed = false
			}
		}
	}
	return ran, passed, strings.Join(reasons, "; ")
}

func (e *shellPolicyEvaluator) parsesAny(in agento11y.HookInput, cache *shellRequestCache) bool {
	for mi, message := range in.Output {
		for pi, part := range message.Parts {
			if part.ToolCall != nil && cache.parses(shellCallPosition{mi, pi}, part.ToolCall) {
				return true
			}
		}
	}
	return false
}
