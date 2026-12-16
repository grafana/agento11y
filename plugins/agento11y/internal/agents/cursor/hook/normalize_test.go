package hook

import (
	"io"
	"log"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
)

const (
	normalizeConv = "f649b48d-0000-4000-8000-000000000001"
	normalizeTurn = "55551a17-0000-4000-8000-000000000001"
)

func TestNormalizeDropsHeadlessPlaceholder(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	got := Normalize(Payload{
		HookEventName: "beforeSubmitPrompt",
		Model:         "headless",
		ModelID:       "headless",
		CursorVersion: "headless",
	}, logger)
	if got.Model != "" || got.ModelID != "" || got.CursorVersion != "" {
		t.Fatalf("placeholder kept: %+v", got)
	}
	got = Normalize(Payload{HookEventName: "stop", Model: "grok-4.7", CursorVersion: "3.33.38"}, logger)
	if got.Model != "grok-4.7" || got.CursorVersion != "3.33.38" {
		t.Fatalf("real values changed: %+v", got)
	}
}

// Grok Build sends tool hooks with the conversation ID as their
// generation_id. They belong to the turn beforeSubmitPrompt opened.
func TestNormalizeMovesConversationScopedToolHooksOntoTheOpenTurn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	capturePrompt(Payload{
		HookEventName:  "beforeSubmitPrompt",
		ConversationID: normalizeConv,
		GenerationID:   normalizeTurn,
		Prompt:         "read README.md",
	}, config.Config{}, logger)

	for _, event := range []string{"preToolUse", "postToolUse", "postToolUseFailure"} {
		got := Normalize(Payload{HookEventName: event, ConversationID: normalizeConv, GenerationID: normalizeConv}, logger)
		if got.GenerationID != normalizeTurn {
			t.Errorf("%s generation_id = %q, want the open turn %q", event, got.GenerationID, normalizeTurn)
		}
	}

	// A hook that already names its turn, and a hook that is not a tool hook,
	// keep the ID they were sent with.
	other := "8bf66c61-0000-4000-8000-000000000002"
	if got := Normalize(Payload{HookEventName: "postToolUse", ConversationID: normalizeConv, GenerationID: other}, logger); got.GenerationID != other {
		t.Errorf("tool hook with its own turn moved to %q", got.GenerationID)
	}
	if got := Normalize(Payload{HookEventName: "afterAgentResponse", ConversationID: normalizeConv, GenerationID: normalizeConv}, logger); got.GenerationID != normalizeConv {
		t.Errorf("non-tool hook moved to %q", got.GenerationID)
	}
}

func TestNormalizeKeepsConversationScopedToolHookWithoutAnOpenTurn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	got := Normalize(Payload{HookEventName: "postToolUse", ConversationID: normalizeConv, GenerationID: normalizeConv}, logger)
	if got.GenerationID != normalizeConv {
		t.Fatalf("generation_id = %q, want it unchanged with no session", got.GenerationID)
	}
}

func TestStopClosesOnlyItsOwnTurn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// HTTP without credentials makes stop drop the turn instead of exporting it.
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	logger := log.New(io.Discard, "", 0)
	recordSession(Payload{ConversationID: normalizeConv, GenerationID: normalizeTurn}, logger)

	// A late stop for an earlier turn must not close the open one.
	closeTurn(normalizeConv, "earlier-turn", logger)
	if s := fragment.LoadSession(normalizeConv, logger); s == nil || s.OpenGenerationID != normalizeTurn {
		t.Fatalf("session = %+v, want the open turn kept", s)
	}

	Stop(Payload{HookEventName: "stop", ConversationID: normalizeConv, GenerationID: normalizeTurn}, config.Config{}, logger)
	if s := fragment.LoadSession(normalizeConv, logger); s == nil || s.OpenGenerationID != "" {
		t.Fatalf("session = %+v, want no open turn after its stop", s)
	}
}

// sessionStart can land after beforeSubmitPrompt; it must keep the open turn.
func TestSessionStartKeepsTheOpenTurn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	recordSession(Payload{ConversationID: normalizeConv, GenerationID: normalizeTurn}, logger)
	SessionStart(Payload{HookEventName: "sessionStart", ConversationID: normalizeConv, WorkspaceRoots: []string{"/repo"}}, logger)
	if s := fragment.LoadSession(normalizeConv, logger); s == nil || s.OpenGenerationID != normalizeTurn {
		t.Fatalf("session = %+v, want the open turn kept", s)
	}
}

// sessionEnd sweeps every fragment, so a tool hook that lands after it must not
// reopen the swept turn.
func TestSessionEndClearsTheOpenTurn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// HTTP without credentials makes sessionEnd drop the fragments.
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	logger := log.New(io.Discard, "", 0)
	capturePrompt(Payload{
		HookEventName:  "beforeSubmitPrompt",
		ConversationID: normalizeConv,
		GenerationID:   normalizeTurn,
		Prompt:         "read README.md",
	}, config.Config{}, logger)

	SessionEnd(Payload{HookEventName: "sessionEnd", ConversationID: normalizeConv}, config.Config{}, logger)
	if s := fragment.LoadSession(normalizeConv, logger); s == nil || s.OpenGenerationID != "" {
		t.Fatalf("session = %+v, want it kept without an open turn", s)
	}
	got := Normalize(Payload{HookEventName: "postToolUse", ConversationID: normalizeConv, GenerationID: normalizeConv}, logger)
	if got.GenerationID != normalizeConv {
		t.Fatalf("generation_id = %q, want it unchanged after sessionEnd", got.GenerationID)
	}
}
