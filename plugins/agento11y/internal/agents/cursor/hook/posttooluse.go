package hook

import (
	"encoding/json"
	"log"
	"strings"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
)

// PostToolUse appends a ToolRecord to the fragment. The same handler covers
// both the success event (postToolUse) and the failure event
// (postToolUseFailure) — pass isFailure=true for the latter so the resulting
// record gets `status="error"` and the extracted error message.
//
// Tool input/output and the failure message are dropped at fragment-write
// time when the active content-capture mode isn't `full`. We never persist
// bytes we don't intend to export.
func PostToolUse(p Payload, cfg config.Config, logger *log.Logger, isFailure bool) {
	if p.ConversationID == "" || p.GenerationID == "" {
		label := "postToolUse"
		if isFailure {
			label = "postToolUseFailure"
		}
		logger.Printf("%s: missing conversation_id or generation_id", label)
		return
	}
	ts := p.ResolvedTimestamp()
	status := p.Status
	var errorMsg string
	if isFailure {
		status = "error"
		errorMsg = errorMessageForMode(p.Error, cfg.ContentCapture)
	}

	rec := fragment.ToolRecord{
		ToolName:     stringOr(p.ToolName, "unknown"),
		ToolUseID:    p.ToolUseID,
		DurationMs:   p.Duration,
		Cwd:          p.Cwd,
		Status:       status,
		CompletedAt:  ts,
		ErrorMessage: errorMsg,
	}
	// Persist input/output bytes only when full mode is active. Anything else
	// would be silently dropped at emit time, but writing to disk first would
	// leak content into the buffered fragment file (mode 0600 still — but
	// avoidable disk-residency is avoidable disk-residency).
	if cfg.ContentCapture == agento11y.ContentCaptureModeFull {
		rec.ToolInput = p.ToolInput
		rec.ToolOutput = p.ToolOutput
	}

	pushes := pushedRefs(p, logger)
	err := fragment.Update(p.ConversationID, p.GenerationID, logger, func(f *fragment.Fragment) bool {
		fragment.Touch(f, ts)
		f.Tools = append(f.Tools, rec)
		f.Pushes = autotag.AppendPushes(f.Pushes, pushes)
		return true
	})
	if err != nil {
		label := "postToolUse"
		if isFailure {
			label = "postToolUseFailure"
		}
		logger.Printf("%s: save: %v", label, err)
		return
	}
}

// pushedRefs reports the branches a Shell call pushed, from the cwd in its
// input. Without one, the shell may be anywhere an earlier call left it, so
// only an absolute `cd` in the command or the push output can name the
// checkout; reading the workspace root instead could report its branch for a
// push from another clone. It returns nil without the repo and branch opt-in.
func pushedRefs(p Payload, logger *log.Logger) []gitbranch.Ref {
	if p.ToolName != "Shell" {
		return nil
	}
	var input struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd"`
	}
	if json.Unmarshal(p.ToolInput, &input) != nil || !strings.Contains(input.Command, "push") {
		return nil
	}
	if !autotag.PushesEnabled(nil, logger) {
		return nil
	}
	output, running := shellOutput(p.ToolOutput)
	refs := gitbranch.PushedRefsOrOutput(input.Cwd, input.Command, output)
	if running {
		// The call went to the background, so the read may come before the
		// commit it pushes.
		for i := range refs {
			refs[i].SHA = ""
		}
	}
	return refs
}

// shellOutput reads a Shell tool_output: a JSON string holding
// {"output","exitCode"} once the command exits, or {"shell_id","pid"} when it
// went to the background. running is true for the second.
func shellOutput(raw json.RawMessage) (output string, running bool) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		raw = json.RawMessage(text)
	}
	var out struct {
		Output   string `json:"output"`
		ExitCode *int   `json:"exitCode"`
		ShellID  *int64 `json:"shell_id"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return "", false
	}
	return out.Output, out.ShellID != nil && out.ExitCode == nil
}

// errorMessageForMode returns the redacted tool failure message in `full` mode
// and "" in every other mode, so the span falls back to the generic "tool
// returned error". The message is tool content, and it is the one content field
// the SDK forwards to the span status and error event under no_tool_content.
// codex and copilot gate and redact the same field the same way.
func errorMessageForMode(raw json.RawMessage, mode agento11y.ContentCaptureMode) string {
	if mode != agento11y.ContentCaptureModeFull {
		return ""
	}
	return redact.New().Redact(extractToolError(raw))
}

// extractToolError parses the polymorphic `error` field into a single string.
// Accepts either a JSON string ("oops") or an object ({"message": "...",
// "code": "..."}). Returns "" when nothing parseable is available.
func extractToolError(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil && asString != "" {
		return asString
	}
	var asObj struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &asObj); err == nil {
		return asObj.Message
	}
	return ""
}

func stringOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
