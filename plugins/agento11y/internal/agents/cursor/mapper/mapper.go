// Package mapper turns the on-disk Fragment + Session + StopPayload into a
// agento11y Generation suitable for emission via the Go SDK. Every content
// field it exports — conversation title, user prompt, assistant text,
// thinking, tool arguments, tool results and the stop error — goes through
// internal/redact first. The mapper is the only redaction boundary for the generation
// export: the emit client sets no GenerationSanitizer, so nothing downstream
// scrubs. Tool spans take a separate path and are redacted in hook/emit.go.
package mapper

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/tags"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/timeutil"
)

var errCursorStop = errors.New("cursor_stop_error")

// AgentName is the default value reported as `agent_name` on every emitted
// generation. AGENTO11Y_AGENT_NAME overrides it per run through
// Inputs.AgentName. It was "cursor" until Cursor was renamed Grok Build;
// setting AGENTO11Y_AGENT_NAME=cursor keeps the old name.
const AgentName = "grok-build"

// StopStatus is the normalized stop reason ("completed" / "aborted" / "error").
type StopStatus string

const (
	StopStatusCompleted StopStatus = "completed"
	StopStatusAborted   StopStatus = "aborted"
	StopStatusError     StopStatus = "error"
)

// StopInput carries the fields handleStop / sessionEnd extract from Cursor's
// stop payload and pass into the mapper. The fragment may also carry a
// pendingStopStatus (set by handleStop on flush failure) that sessionEnd
// passes through here.
type StopInput struct {
	Status string
	// Error is the raw `error` field from Cursor's payload (string OR
	// {message, code}). Forwarded verbatim — extractCallError parses it.
	Error []byte
}

// Inputs collects everything mapFragment needs.
type Inputs struct {
	Fragment       *fragment.Fragment
	Session        *fragment.Session
	Stop           *StopInput
	ContentCapture agento11y.ContentCaptureMode
	UserIDOverride string
	// SkipPromptRedaction exports the user prompt without redaction. The zero
	// value redacts; envconfig.ResolveRedactInput owns the policy.
	SkipPromptRedaction bool
	// AgentName overrides the exported agent identity. Blank means "grok-build".
	AgentName string
	// AgentVersion overrides the version the session reports when non-empty,
	// so AGENTO11Y_AGENT_VERSION applies to Cursor as it does to the other
	// plugins. The history importer leaves it blank, as it does AgentName.
	AgentVersion string
	Now          time.Time
}

// agent is the agent name for this generation: the caller's override, or the
// product name when none was given.
func (in Inputs) agent() string {
	if n := strings.TrimSpace(in.AgentName); n != "" {
		return n
	}
	return AgentName
}

// Mapped is the mapper's output: the start seed, the full Generation for the
// recorder's SetResult, and the resolved stop status / call error.
type Mapped struct {
	Start      agento11y.GenerationStart
	Generation agento11y.Generation
	StopStatus StopStatus
	CallError  error
}

// MapFragment builds the agento11y Generation for a finished turn.
func MapFragment(in Inputs) Mapped {
	frag := in.Fragment
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}

	completedAt := timeutil.ParseTimestamp(frag.LastEventAt, now)
	startedAt := timeutil.ParseTimestamp(frag.StartedAt, completedAt)

	// SDK validation requires provider and name. Cursor Grok SKUs are rewritten
	// onto the catalog id (x-ai/grok-4.5) so Agent Observability can price
	// the turn; the composer slug stays on response_model.
	provider, modelName, responseModel := resolveModel(frag)
	model := agento11y.ModelRef{Provider: provider, Name: modelName}

	stopStatus := resolveStopStatus(in.Stop)

	red := redact.New()

	var workspaceRoot string
	if in.Session != nil && len(in.Session.WorkspaceRoots) > 0 {
		workspaceRoot = in.Session.WorkspaceRoots[0]
	}
	var cursorVersion, userEmail string
	var isBackgroundAgent bool
	if in.Session != nil {
		cursorVersion = in.Session.CursorVersion
		userEmail = in.Session.UserEmail
		isBackgroundAgent = in.Session.IsBackgroundAgent
	}
	title := conversationTitle(in.Session, frag)

	if in.AgentVersion != "" {
		cursorVersion = in.AgentVersion
	}

	tagMap := tags.Build(tags.BuiltinInputs{
		// The hook payload carries no CLI-versus-IDE marker, so the product
		// name is the entrypoint, as Codex hardcodes "codex". Background
		// agents are already their own tag.
		Entrypoint:        AgentName,
		WorkspaceRoot:     workspaceRoot,
		Cwd:               firstToolCwd(frag.Tools),
		GitBranch:         gitbranch.Resolve(workspaceRoot),
		IsBackgroundAgent: isBackgroundAgent,
		ContentCapture:    in.ContentCapture,
	})

	if frag.Pushes != "" {
		if tagMap == nil {
			tagMap = map[string]string{}
		}
		tagMap[autotag.KeyPushes] = frag.Pushes
	}

	uid := resolveUserID(in.UserIDOverride, userEmail)

	toolDefs := buildToolDefinitions(frag.Tools)

	var thinkingEnabled *bool
	if frag.ThinkingPresent {
		v := true
		thinkingEnabled = &v
	}

	start := agento11y.GenerationStart{
		ID:                frag.GenerationID,
		ConversationID:    frag.ConversationID,
		ConversationTitle: title,
		UserID:            uid,
		AgentName:         in.agent(),
		AgentVersion:      cursorVersion,
		EffectiveVersion:  cursorVersion,
		Mode:              agento11y.GenerationModeSync,
		OperationName:     "generateText",
		Model:             model,
		Tools:             toolDefs,
		ThinkingEnabled:   thinkingEnabled,
		Tags:              tagMap,
		StartedAt:         startedAt,
		ContentCapture:    in.ContentCapture,
	}
	// Stop stores the compaction the turn follows on the fragment, so stop
	// and the sessionEnd sweep export the same edge.
	if len(frag.ParentGenerationIDs) > 0 {
		start.ParentGenerationIDs = slices.Clone(frag.ParentGenerationIDs)
	}

	input, output := buildMessages(frag, in.ContentCapture, red, in.SkipPromptRedaction)

	gen := agento11y.Generation{
		ID:                frag.GenerationID,
		ConversationID:    frag.ConversationID,
		ConversationTitle: title,
		UserID:            uid,
		AgentName:         in.agent(),
		AgentVersion:      cursorVersion,
		EffectiveVersion:  cursorVersion,
		Mode:              agento11y.GenerationModeSync,
		OperationName:     "generateText",
		Model:             model,
		ResponseModel:     responseModel,
		Input:             input,
		Output:            output,
		Tools:             toolDefs,
		ThinkingEnabled:   thinkingEnabled,
		Usage:             mapTokenUsage(frag.TokenUsage),
		StopReason:        string(stopStatus),
		StartedAt:         startedAt,
		CompletedAt:       completedAt,
		Tags:              tagMap,
	}
	if len(frag.ParentGenerationIDs) > 0 {
		gen.ParentGenerationIDs = slices.Clone(frag.ParentGenerationIDs)
	}

	mapped := Mapped{
		Start:      start,
		Generation: gen,
		StopStatus: stopStatus,
	}
	if stopStatus == StopStatusError {
		mapped.CallError = extractCallError(in.Stop, red)
	}
	return mapped
}

// resolveModel picks the provider and catalog model name for a Cursor turn.
// SDK validation requires both to be non-empty. Cursor's generic provider
// string "cursor" is treated as unset so a recognisable model (Grok, Claude)
// still infers its vendor; that is what the model-card catalog keys prices
// under. The composer slug is returned separately as responseModel.
func resolveModel(frag *fragment.Fragment) (provider, catalogName, responseModel string) {
	responseModel = strings.TrimSpace(frag.Model)
	if responseModel == "" {
		responseModel = "unknown"
	}
	catalogName = canonicalizeCursorModel(responseModel)

	inferred := mapperutil.InferProvider(catalogName)
	if inferred == "" {
		inferred = mapperutil.InferProvider(responseModel)
	}

	provider = strings.TrimSpace(frag.Provider)
	if provider == "" || strings.EqualFold(provider, "cursor") {
		if inferred != "" {
			provider = inferred
		} else if provider == "" {
			provider = "cursor"
		}
	}
	return provider, catalogName, responseModel
}

// cursorEffortSuffixes are thinking/speed tiers Cursor appends to model
// slugs (`cursor-grok-4.6-high-fast`, `gpt-6.2-sol-medium`,
// `gemini-4-neon-high`). Longest overlapping suffixes first: "-xhigh-fast"
// must precede "-high-fast" (otherwise xhigh-fast strips to grok-*-x) and
// "-high-fast" must precede "-high". Bare "-fast" is omitted: vendors ship
// models named grok-*-fast and claude-*-fast.
var cursorEffortSuffixes = []string{
	"-xhigh-fast",
	"-extra-high-fast",
	"-high-fast",
	"-low-fast",
	"-medium-fast",
	"-extra-high",
	"-xhigh",
	"-high",
	"-medium",
	"-low",
}

// canonicalizeCursorModel maps a Cursor composer slug onto the catalog name
// Agent Observability prices against: grok-4.5 from cursor-grok-4.5-high-fast,
// gpt-6.2-sol from gpt-6.2-sol-medium, gemini-4-neon from gemini-4-neon-high.
// Only hosted Grok SKUs carry the "cursor-" prefix. The effort tier is kept
// when what precedes it has no version digit, because catalog ids such as
// mistral-medium end in a tier word.
func canonicalizeCursorModel(name string) string {
	trimmed := strings.TrimSpace(name)
	lower := strings.ToLower(trimmed)
	const cursorPrefix = "cursor-"
	if strings.HasPrefix(lower, cursorPrefix) && strings.Contains(lower[len(cursorPrefix):], "grok") {
		trimmed = trimmed[len(cursorPrefix):]
		lower = lower[len(cursorPrefix):]
	}
	for _, suffix := range cursorEffortSuffixes {
		if !strings.HasSuffix(lower, suffix) {
			continue
		}
		if base := trimmed[:len(trimmed)-len(suffix)]; strings.ContainsAny(base, "0123456789") {
			return base
		}
		break
	}
	return trimmed
}

// conversationTitle is the human-readable list label for this turn. The
// session's first-prompt stamp wins so later turns keep the same name. When
// that stamp is missing (sessionStart never ran, or beforeSubmit skipped
// because Cursor had no generation_id yet), the fragment's user prompt is
// the same string. With neither, the conversation id is still a stable
// label instead of an empty title the local viewer replaces with a UUID.
func conversationTitle(session *fragment.Session, frag *fragment.Fragment) string {
	raw := ""
	if session != nil {
		raw = session.ConversationTitle
	}
	if strings.TrimSpace(raw) == "" && frag != nil {
		raw = frag.UserPrompt
	}
	if t := fragment.SessionTitle(raw); t != "" {
		return t
	}
	if frag != nil {
		return frag.ConversationID
	}
	return ""
}

// resolveStopStatus normalizes Cursor's stop.status to the subset agento11y uses.
// Unknown values (and missing payloads) → "completed" so we never silently
// drop a turn.
func resolveStopStatus(stop *StopInput) StopStatus {
	if stop == nil {
		return StopStatusCompleted
	}
	switch strings.ToLower(strings.TrimSpace(stop.Status)) {
	case "aborted", "cancelled", "canceled":
		return StopStatusAborted
	case "error", "failed":
		return StopStatusError
	default:
		// "", "completed", "success", "ok", or any unrecognized value.
		return StopStatusCompleted
	}
}

// extractCallError reads Cursor's `error` field (string or {message, code})
// from the StopInput. Returns errCursorStop when nothing parseable is
// available.
//
// The message reaches the export as `generation.call_error` and as the span
// status, so it is redacted here. Tier 1 only: an error message is prose,
// and the SDK's own sanitizer applies the same tier to call_error.
func extractCallError(stop *StopInput, red *redact.Redactor) error {
	if stop == nil || len(stop.Error) == 0 {
		return errCursorStop
	}
	var asString string
	if err := json.Unmarshal(stop.Error, &asString); err == nil && asString != "" {
		return errors.New(red.ErrorText(asString))
	}
	var asObj struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(stop.Error, &asObj); err == nil && asObj.Message != "" {
		return errors.New(red.ErrorText(asObj.Message))
	}
	return errCursorStop
}

// resolveUserID picks the user id for emitted generations: SIGIL_USER_ID
// override wins, falling back to the payload's user_email. Whitespace-only
// values are treated as unset. The session email is the payload's user_email,
// or the app's signed-in account when a headless payload sends none.
func resolveUserID(override, payloadEmail string) string {
	if v := strings.TrimSpace(override); v != "" {
		return v
	}
	return strings.TrimSpace(payloadEmail)
}

func firstToolCwd(tools []fragment.ToolRecord) string {
	for i := range tools {
		if tools[i].Cwd != "" {
			return tools[i].Cwd
		}
	}
	return ""
}

// buildToolDefinitions deduplicates tool names across the fragment and emits
// a sorted slice for stable output (tests, log diffing, dashboards).
func buildToolDefinitions(tools []fragment.ToolRecord) []agento11y.ToolDefinition {
	names := make([]string, len(tools))
	for i := range tools {
		names[i] = tools[i].ToolName
	}
	return mapperutil.SortedToolDefinitions(names)
}

func buildMessages(frag *fragment.Fragment, mode agento11y.ContentCaptureMode, red *redact.Redactor, skipPromptRedaction bool) (input, output []agento11y.Message) {
	// Normalize so the rest of this function only deals with the three real
	// content-gating modes. envconfig.ResolveContentMode does this at the
	// config layer too, but mappers re-apply it for callers (including tests)
	// that build Inputs directly. NormalizePayloadContentMode also collapses
	// FullWithMetadataSpans to Full because the two modes differ only in OTel
	// span exposure; the gRPC payload buildMessages produces is identical.
	mode = mapperutil.NormalizePayloadContentMode(mode)

	if mode != agento11y.ContentCaptureModeMetadataOnly && strings.TrimSpace(frag.UserPrompt) != "" {
		prompt := frag.UserPrompt
		if !skipPromptRedaction {
			prompt = red.Prompt(prompt)
		}
		input = append(input, agento11y.Message{
			Role: agento11y.RoleUser,
			Parts: []agento11y.Part{
				agento11y.TextPart(prompt),
			},
		})
	}

	// Thinking blocks, in arrival order, ahead of the tool calls and text
	// they led to. The hook stores them only in the modes that keep text.
	if mode != agento11y.ContentCaptureModeMetadataOnly && len(frag.Thinking) > 0 {
		var parts []agento11y.Part
		for _, seg := range frag.Thinking {
			if strings.TrimSpace(seg.Text) == "" {
				continue
			}
			parts = append(parts, agento11y.ThinkingPart(mapperutil.BoundText(red.Thinking(seg.Text), mapperutil.MaxThinkingBytes)))
		}
		if len(parts) > 0 {
			output = append(output, agento11y.Message{Role: agento11y.RoleAssistant, Parts: parts})
		}
	}

	// Tool calls + results, interleaved per agento11y's convention:
	// assistant → tool_call, then a tool message → tool_result.
	for i := range frag.Tools {
		t := &frag.Tools[i]
		if t.ToolName == "" {
			continue
		}
		assistantParts := []agento11y.Part{
			{
				Kind: agento11y.PartKindToolCall,
				ToolCall: &agento11y.ToolCall{
					ID:   t.ToolUseID,
					Name: t.ToolName,
					InputJSON: func() []byte {
						if mode == agento11y.ContentCaptureModeFull {
							return mapperutil.BoundJSON(red.ToolPayloadJSON(t.ToolInput), mapperutil.MaxToolInputBytes)
						}
						return nil
					}(),
				},
			},
		}
		output = append(output, agento11y.Message{
			Role:  agento11y.RoleAssistant,
			Parts: assistantParts,
		})

		// no_tool_content keeps the tool_result skeleton (so consumers see the
		// call completed) but strips content. metadata_only drops the result
		// message entirely. full sends content as-is.
		switch mode {
		case agento11y.ContentCaptureModeFull:
			input = append(input, agento11y.Message{
				Role: agento11y.RoleTool,
				Parts: []agento11y.Part{
					{
						Kind: agento11y.PartKindToolResult,
						ToolResult: &agento11y.ToolResult{
							ToolCallID:  t.ToolUseID,
							Name:        t.ToolName,
							ContentJSON: mapperutil.BoundJSON(red.ToolPayloadJSON(t.ToolOutput), mapperutil.MaxToolResultBytes),
							IsError:     t.Status == "error",
						},
					},
				},
			})
		case agento11y.ContentCaptureModeNoToolContent:
			input = append(input, agento11y.Message{
				Role: agento11y.RoleTool,
				Parts: []agento11y.Part{
					{
						Kind: agento11y.PartKindToolResult,
						ToolResult: &agento11y.ToolResult{
							ToolCallID: t.ToolUseID,
							Name:       t.ToolName,
							IsError:    t.Status == "error",
						},
					},
				},
			})
		case agento11y.ContentCaptureModeMetadataOnly:
			// Drop the tool_result entirely.
		default:
			// Default and FullWithMetadataSpans are normalized away above.
		}
	}

	// Assistant text. Concatenate segments in arrival order. Dropped in
	// metadata-only mode.
	if mode != agento11y.ContentCaptureModeMetadataOnly && len(frag.Assistant) > 0 {
		var b strings.Builder
		for _, seg := range frag.Assistant {
			b.WriteString(seg.Text)
		}
		text := b.String()
		if strings.TrimSpace(text) != "" {
			output = append(output, agento11y.Message{
				Role:  agento11y.RoleAssistant,
				Parts: []agento11y.Part{agento11y.TextPart(red.AssistantText(text))},
			})
		}
	}

	return input, output
}

func mapTokenUsage(t *fragment.TokenCounts) agento11y.TokenUsage {
	if t == nil {
		return agento11y.TokenUsage{}
	}
	var u agento11y.TokenUsage
	if t.InputTokens != nil {
		u.InputTokens = *t.InputTokens
	}
	if t.OutputTokens != nil {
		u.OutputTokens = *t.OutputTokens
	}
	if t.CacheReadTokens != nil {
		u.CacheReadInputTokens = *t.CacheReadTokens
	}
	if t.CacheWriteTokens != nil {
		u.CacheWriteInputTokens = *t.CacheWriteTokens
	}
	if u.InputTokens != 0 || u.OutputTokens != 0 {
		u.TotalTokens = u.InputTokens + u.OutputTokens
	}
	return u
}
