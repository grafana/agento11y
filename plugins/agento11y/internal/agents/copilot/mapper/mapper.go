package mapper

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/cwdtag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/timeutil"
)

var errGitHubCopilot = errors.New("copilot_error")

// AgentName is the default agent identity this adapter reports. It is also the
// last-resort model provider, used when Copilot reports none and none can be
// inferred from the model name. AGENTO11Y_AGENT_NAME overrides the identity per
// run through Inputs.AgentName; the provider is a product fact and never moves.
const AgentName = "copilot"

type Inputs struct {
	Fragment *fragment.Fragment
	Session  *fragment.Session
	// SkipPromptRedaction exports the user prompt without redaction. The zero
	// value redacts; envconfig.ResolveRedactInput owns the policy.
	SkipPromptRedaction bool
	ContentCapture      agento11y.ContentCaptureMode
	UserIDOverride      string
	// AgentName overrides the exported agent identity. Blank means "copilot".
	AgentName string
	// ParentGenerationIDs links the turn to the compaction it follows, when
	// one completed before the turn started.
	ParentGenerationIDs []string
	Now                 time.Time
}

// agent is the agent name for this generation: the caller's override, or the
// product name when none was given.
func (in Inputs) agent() string {
	if n := strings.TrimSpace(in.AgentName); n != "" {
		return n
	}
	return AgentName
}

type Mapped struct {
	Start      agento11y.GenerationStart
	Generation agento11y.Generation
	CallError  error
}

func Map(in Inputs) Mapped {
	frag := in.Fragment
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	startMode := mapperutil.NormalizeStartContentMode(in.ContentCapture)
	payloadMode := mapperutil.NormalizePayloadContentMode(in.ContentCapture)
	completedAt := timeutil.ParseTimestamp(frag.CompletedAt, timeutil.ParseTimestamp(frag.LastEventAt, now))
	startedAt := timeutil.ParseTimestamp(frag.StartedAt, completedAt)

	model := agento11y.ModelRef{
		Provider: strings.TrimSpace(frag.Provider),
		Name:     strings.TrimSpace(frag.Model),
	}
	providerReported := model.Provider != ""
	providerInferred := false
	if model.Provider == "" {
		if inferred := inferProvider(model.Name); inferred != "" {
			model.Provider = inferred
			providerInferred = true
		}
	}
	metadata := map[string]any{
		"copilot.assistant_text_available": strings.TrimSpace(frag.AssistantText) != "",
		"copilot.turn_id":                  frag.TurnID,
		"copilot.tool_count":               len(frag.Tools),
		"copilot.error_count":              len(frag.Errors),
		"copilot.subagent_count":           len(frag.Subagents),
		"copilot.model_reported":           model.Name != "",
		"copilot.provider_reported":        providerReported,
		"copilot.transcript_path_present":  strings.TrimSpace(frag.TranscriptPath) != "",
	}
	if model.Provider == "" {
		// The product, not the session: an agent-name override must not rewrite
		// the provider a dashboard groups models by.
		model.Provider = AgentName
	}
	if model.Name == "" {
		model.Name = "unknown"
	}
	if providerInferred {
		metadata["copilot.provider_inferred"] = true
	}
	if frag.AgentVersion != "" {
		metadata["copilot.agent_version"] = frag.AgentVersion
	}
	if frag.ReasoningEffort != "" {
		metadata["copilot.reasoning_effort"] = frag.ReasoningEffort
	}
	if frag.NativeTurnID != "" {
		metadata["copilot.native_turn_id"] = frag.NativeTurnID
	}
	if frag.InteractionID != "" {
		metadata["copilot.interaction_id"] = frag.InteractionID
	}
	if frag.RequestID != "" {
		metadata["copilot.request_id"] = frag.RequestID
	}
	if frag.MessageID != "" {
		metadata["copilot.message_id"] = frag.MessageID
	}
	if frag.StopReason != "" {
		metadata["copilot.stop_reason"] = frag.StopReason
	}
	if surface := frag.Surface; surface != "" {
		metadata["copilot.hook_surface"] = surface
	} else if in.Session != nil && in.Session.Surface != "" {
		metadata["copilot.hook_surface"] = in.Session.Surface
	}
	if in.Session != nil {
		if in.Session.Source != "" {
			metadata["copilot.session_source"] = in.Session.Source
		}
		if in.Session.TranscriptPath != "" {
			metadata["copilot.session_transcript_path_present"] = true
		}
	}

	fatalError, callErr := mapCallError(frag.Errors)
	if fatalError != nil {
		metadata["error.type"] = fatalError.Name
		metadata["error.category"] = fatalError.Context
	}
	if len(frag.Errors) > 0 {
		metadata["copilot.errors"] = buildErrorMetadata(frag.Errors)
	}
	if len(frag.Subagents) > 0 {
		metadata["copilot.subagents"] = buildSubagentMetadata(frag.Subagents)
	}

	tools := buildToolDefinitions(frag.Tools)
	tags := buildTags(frag, in.Session, in.ContentCapture)
	input, output := buildMessages(frag, payloadMode, in.SkipPromptRedaction)
	stopReason := strings.TrimSpace(frag.StopReason)
	if stopReason == "" {
		stopReason = "completed"
	}
	if callErr != nil {
		stopReason = "error"
	}

	start := agento11y.GenerationStart{
		ID:             GenerationID(frag.SessionID, frag.TurnID),
		ConversationID: frag.SessionID,
		UserID:         strings.TrimSpace(in.UserIDOverride),
		AgentName:      in.agent(),
		AgentVersion:   strings.TrimSpace(frag.AgentVersion),
		Mode:           agento11y.GenerationModeSync,
		OperationName:  "generateText",
		Model:          model,
		Tools:          tools,
		Tags:           mapperutil.Clone(tags),
		Metadata:       mapperutil.Clone(metadata),
		StartedAt:      startedAt,
		ContentCapture: startMode,

		ParentGenerationIDs: slices.Clone(in.ParentGenerationIDs),
	}

	gen := agento11y.Generation{
		ID:             GenerationID(frag.SessionID, frag.TurnID),
		ConversationID: frag.SessionID,
		UserID:         strings.TrimSpace(in.UserIDOverride),
		AgentName:      in.agent(),
		AgentVersion:   strings.TrimSpace(frag.AgentVersion),
		Mode:           agento11y.GenerationModeSync,
		OperationName:  "generateText",
		Model:          model,
		ResponseID:     strings.TrimSpace(frag.RequestID),
		ResponseModel:  model.Name,
		Input:          input,
		Output:         output,
		Tools:          tools,
		Usage: agento11y.TokenUsage{
			InputTokens:           derefInt64(frag.TokenUsage.InputTokens),
			OutputTokens:          derefInt64(frag.TokenUsage.OutputTokens),
			CacheReadInputTokens:  derefInt64(frag.TokenUsage.CacheReadInputTokens),
			CacheWriteInputTokens: derefInt64(frag.TokenUsage.CacheWriteInputTokens),
			ReasoningTokens:       derefInt64(frag.TokenUsage.ReasoningTokens),
			TotalTokens:           derefInt64(frag.TokenUsage.InputTokens) + derefInt64(frag.TokenUsage.OutputTokens),
		},
		StopReason:  stopReason,
		StartedAt:   startedAt,
		CompletedAt: completedAt,
		Tags:        mapperutil.Clone(tags),
		Metadata:    mapperutil.Clone(metadata),

		ParentGenerationIDs: slices.Clone(in.ParentGenerationIDs),
	}

	return Mapped{Start: start, Generation: gen, CallError: callErr}
}

func buildTags(frag *fragment.Fragment, session *fragment.Session, mode agento11y.ContentCaptureMode) map[string]string {
	tags := map[string]string{
		"entrypoint": "copilot",
	}
	cwd := frag.Cwd
	if cwd == "" && session != nil {
		cwd = session.Cwd
	}
	cwdtag.Set(tags, cwd, mode)
	if branch := gitbranch.Resolve(cwd); branch != "" {
		tags["git.branch"] = branch
	}
	if frag.Source != "" {
		tags["hook.source"] = frag.Source
	} else if session != nil && session.Source != "" {
		tags["hook.source"] = session.Source
	}
	if frag.Surface != "" {
		tags["hook.surface"] = frag.Surface
	} else if session != nil && session.Surface != "" {
		tags["hook.surface"] = session.Surface
	}
	if len(frag.Subagents) > 0 {
		tags["copilot.subagent_activity"] = "true"
	}
	return tags
}

func buildErrorMetadata(errors []fragment.ErrorRecord) []map[string]any {
	out := make([]map[string]any, 0, len(errors))
	for _, item := range errors {
		out = append(out, map[string]any{
			"context":     item.Context,
			"name":        item.Name,
			"recoverable": item.Recoverable,
			"timestamp":   item.Timestamp,
		})
	}
	return out
}

func buildSubagentMetadata(subagents []fragment.SubagentRecord) []map[string]any {
	out := make([]map[string]any, 0, len(subagents))
	for _, item := range subagents {
		out = append(out, map[string]any{
			"agent_name":              item.AgentName,
			"agent_display_name":      item.AgentDisplayName,
			"started_at":              item.StartedAt,
			"completed_at":            item.CompletedAt,
			"stop_reason":             item.StopReason,
			"transcript_path_present": strings.TrimSpace(item.TranscriptPath) != "",
		})
	}
	return out
}

func mapCallError(records []fragment.ErrorRecord) (*fragment.ErrorRecord, error) {
	for _, v := range slices.Backward(records) {
		item := v
		if item.Recoverable || item.Context == "tool_execution" {
			continue
		}
		msg := strings.TrimSpace(item.Message)
		if msg == "" {
			msg = strings.TrimSpace(item.Name)
		}
		if msg == "" {
			msg = errGitHubCopilot.Error()
		}
		return &item, errors.New(msg)
	}
	return nil, nil
}

func derefInt64(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func buildMessages(frag *fragment.Fragment, mode agento11y.ContentCaptureMode, skipPromptRedaction bool) (input, output []agento11y.Message) {
	mode = mapperutil.NormalizePayloadContentMode(mode)
	red := redact.New()
	if mode != agento11y.ContentCaptureModeMetadataOnly {
		prompt := strings.TrimSpace(frag.Prompt)
		if prompt == "" {
			prompt = strings.TrimSpace(frag.InitialPrompt)
		}
		if prompt != "" {
			if !skipPromptRedaction {
				prompt = red.Prompt(prompt)
			}
			input = append(input, agento11y.UserTextMessage(prompt))
		}
	}

	for i := range frag.Tools {
		t := &frag.Tools[i]
		if t.ToolName == "" {
			continue
		}
		call := agento11y.ToolCall{ID: t.ToolUseID, Name: t.ToolName}
		if mode == agento11y.ContentCaptureModeFull && len(t.ToolInput) > 0 {
			call.InputJSON = red.ToolPayloadJSON(t.ToolInput)
		}
		output = append(output, agento11y.Message{Role: agento11y.RoleAssistant, Parts: []agento11y.Part{agento11y.ToolCallPart(call)}})
		if mode == agento11y.ContentCaptureModeMetadataOnly {
			continue
		}
		result := agento11y.ToolResult{ToolCallID: t.ToolUseID, Name: t.ToolName, IsError: t.Status == "error"}
		if mode == agento11y.ContentCaptureModeFull {
			if len(t.ToolResponse) > 0 {
				result.ContentJSON = red.ToolPayloadJSON(t.ToolResponse)
			} else if t.ErrorMessage != "" {
				result.Content = red.ToolPayload(t.ErrorMessage)
			}
		}
		input = append(input, agento11y.Message{Role: agento11y.RoleTool, Parts: []agento11y.Part{agento11y.ToolResultPart(result)}})
	}
	if mode != agento11y.ContentCaptureModeMetadataOnly {
		if assistantText := strings.TrimSpace(frag.AssistantText); assistantText != "" {
			output = append(output, agento11y.AssistantTextMessage(red.AssistantText(assistantText)))
		}
	}
	return input, output
}

func buildToolDefinitions(tools []fragment.ToolRecord) []agento11y.ToolDefinition {
	names := make([]string, len(tools))
	for i := range tools {
		names[i] = tools[i].ToolName
	}
	return mapperutil.SortedToolDefinitions(names)
}

func GenerationID(sessionID, turnID string) string {
	return mapperutil.DeterministicID("copilot", sessionID, turnID)
}

// inferProvider is intentionally stricter than mapperutil.InferProvider: it
// requires hyphenated prefixes ("gpt-", "claude-", "gemini-") and trims
// whitespace, so unknown providers fall through to the "copilot" fallback
// rather than being guessed from a loose substring match. Keep it local.
func inferProvider(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	switch {
	case model == "":
		return ""
	case strings.HasPrefix(model, "gpt-"), strings.HasPrefix(model, "o1"), strings.HasPrefix(model, "o3"), strings.HasPrefix(model, "o4"):
		return "openai"
	case strings.HasPrefix(model, "claude-"):
		return "anthropic"
	case strings.HasPrefix(model, "gemini-"):
		return "gemini"
	default:
		return ""
	}
}
