package hook

import (
	"bytes"
	"log"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
)

func thought(generationID, text string) Payload {
	return Payload{
		HookEventName:  "afterAgentThought",
		ConversationID: "conv",
		GenerationID:   generationID,
		Timestamp:      "2026-04-28T12:00:00Z",
		Text:           text,
	}
}

// Thinking text is gated like assistant text: never on disk in
// metadata_only / default, kept in full / no_tool_content. The presence flag
// is metadata and is set in every mode.
func TestAfterAgentThought_GatesTextByMode(t *testing.T) {
	cases := []struct {
		mode     agento11y.ContentCaptureMode
		wantText bool
	}{
		{agento11y.ContentCaptureModeMetadataOnly, false},
		{agento11y.ContentCaptureModeDefault, false},
		{agento11y.ContentCaptureModeFull, true},
		{agento11y.ContentCaptureModeNoToolContent, true},
	}
	for _, tc := range cases {
		t.Run(tc.mode.String(), func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			logger := log.New(&bytes.Buffer{}, "", 0)

			AfterAgentThought(thought("gen-1-ab12", "weigh both readings"), config.Config{ContentCapture: tc.mode}, logger)

			got := fragment.LoadTolerant("conv", "gen", logger)
			if got == nil {
				t.Fatal("fragment not written under the turn id")
			}
			if !got.ThinkingPresent {
				t.Error("ThinkingPresent = false; want true")
			}
			if tc.wantText {
				if len(got.Thinking) != 1 || got.Thinking[0].Text != "weigh both readings" {
					t.Errorf("Thinking = %+v; want one block", got.Thinking)
				}
			} else if len(got.Thinking) != 0 {
				t.Errorf("thinking text leaked into fragment in %s mode: %+v", tc.mode, got.Thinking)
			}
		})
	}
}

// Cursor can fire one block under both the step id and the bare turn id, in
// either order, and a resend can carry a longer text. Each block is kept
// once, in arrival order.
func TestAfterAgentThought_DedupesResends(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(&bytes.Buffer{}, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

	for _, p := range []Payload{
		thought("gen", "read the config"),
		thought("gen-1-ab12", "read the config"),
		thought("gen-2-cd34", "then check the loader"),
		thought("gen", "then check the loader and its tests"),
		thought("gen", "then check the loader"),
		thought("gen", "  "),
	} {
		AfterAgentThought(p, cfg, logger)
	}

	got := fragment.LoadTolerant("conv", "gen", logger)
	if got == nil {
		t.Fatal("fragment not written")
	}
	want := []string{"read the config", "then check the loader and its tests"}
	if len(got.Thinking) != len(want) {
		t.Fatalf("Thinking = %+v; want %d blocks", got.Thinking, len(want))
	}
	for i, text := range want {
		if got.Thinking[i].Text != text {
			t.Errorf("Thinking[%d] = %q; want %q", i, got.Thinking[i].Text, text)
		}
	}
}
