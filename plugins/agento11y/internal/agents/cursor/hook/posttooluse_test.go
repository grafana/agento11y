package hook

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
)

// In metadata_only / no_tool_content mode tool input/output gets stripped at
// emit time, so the handler must drop the bytes before they hit disk —
// otherwise a fragment file (mode 0600 still, but on-disk) would carry
// content the user opted out of capturing.
func TestPostToolUse_DropsContentInMetadataOnly(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(&bytes.Buffer{}, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}

	PostToolUse(Payload{
		HookEventName:  "postToolUse",
		ConversationID: "conv",
		GenerationID:   "gen",
		Timestamp:      "2026-04-28T12:00:00Z",
		ToolName:       "Read",
		ToolUseID:      "t1",
		ToolInput:      json.RawMessage(`{"path":"/etc/secrets"}`),
		ToolOutput:     json.RawMessage(`"big secret content"`),
		Status:         "completed",
	}, cfg, logger, false)

	got := fragment.LoadTolerant("conv", "gen", logger)
	if got == nil || len(got.Tools) != 1 {
		t.Fatalf("expected 1 tool record; got %+v", got)
	}
	tool := got.Tools[0]
	if len(tool.ToolInput) > 0 {
		t.Errorf("ToolInput leaked into fragment in metadata_only mode: %s", tool.ToolInput)
	}
	if len(tool.ToolOutput) > 0 {
		t.Errorf("ToolOutput leaked into fragment in metadata_only mode: %s", tool.ToolOutput)
	}
	if tool.ToolName != "Read" {
		t.Errorf("ToolName = %q; want Read", tool.ToolName)
	}
	if tool.Status != "completed" {
		t.Errorf("Status = %q; want completed", tool.Status)
	}
}

func TestPostToolUse_KeepsContentInFullMode(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(&bytes.Buffer{}, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}

	PostToolUse(Payload{
		HookEventName:  "postToolUse",
		ConversationID: "conv",
		GenerationID:   "gen",
		ToolName:       "Read",
		ToolUseID:      "t1",
		ToolInput:      json.RawMessage(`{"path":"x"}`),
		ToolOutput:     json.RawMessage(`"contents"`),
	}, cfg, logger, false)

	got := fragment.LoadTolerant("conv", "gen", logger)
	if got == nil || len(got.Tools) != 1 {
		t.Fatalf("expected 1 tool record; got %+v", got)
	}
	tool := got.Tools[0]
	if string(tool.ToolInput) != `{"path":"x"}` {
		t.Errorf("ToolInput = %s; want {\"path\":\"x\"}", tool.ToolInput)
	}
	if string(tool.ToolOutput) != `"contents"` {
		t.Errorf("ToolOutput = %s; want \"contents\"", tool.ToolOutput)
	}
}

// The failure message is the one content field the SDK still forwards to the
// span status and error event under no_tool_content, so it is gated on `full`
// mode and redacted here rather than at emit.
func TestPostToolUseFailure_RecordsErrorStatusAndMessage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(&bytes.Buffer{}, "", 0)

	cases := []struct {
		name     string
		mode     agento11y.ContentCaptureMode
		errorRaw json.RawMessage
		want     string
	}{
		{"string error", agento11y.ContentCaptureModeFull, json.RawMessage(`"boom"`), "boom"},
		{"object with message", agento11y.ContentCaptureModeFull, json.RawMessage(`{"message":"timeout","code":"E1"}`), "timeout"},
		{"empty error", agento11y.ContentCaptureModeFull, json.RawMessage(``), ""},
		{"object without message", agento11y.ContentCaptureModeFull, json.RawMessage(`{"code":"E1"}`), ""},
		{
			"redacts tier 1 token",
			agento11y.ContentCaptureModeFull,
			json.RawMessage(`"deploy.sh exited 1: authenticated with glc_abcdefghijklmnopqrstuvwxyz"`),
			"deploy.sh exited 1: authenticated with [REDACTED:grafana-cloud-token]",
		},
		{
			"redacts tier 2 env assignment",
			agento11y.ContentCaptureModeFull,
			json.RawMessage(`{"message":"env dump: API_KEY=kR7fQ2wLmZ9xTb4vNc1JhY6s"}`),
			"env dump: API_KEY=[REDACTED:env-secret-value]",
		},
		{"dropped in no_tool_content", agento11y.ContentCaptureModeNoToolContent, json.RawMessage(`"boom"`), ""},
		{"dropped in metadata_only", agento11y.ContentCaptureModeMetadataOnly, json.RawMessage(`"boom"`), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			PostToolUse(Payload{
				HookEventName:  "postToolUseFailure",
				ConversationID: "conv",
				GenerationID:   "gen",
				ToolName:       "Bash",
				Error:          tc.errorRaw,
			}, config.Config{ContentCapture: tc.mode}, logger, true)

			got := fragment.LoadTolerant("conv", "gen", logger)
			if got == nil || len(got.Tools) != 1 {
				t.Fatalf("expected 1 tool record; got %+v", got)
			}
			tool := got.Tools[0]
			if tool.Status != "error" {
				t.Errorf("Status = %q; want error", tool.Status)
			}
			if tool.ErrorMessage != tc.want {
				t.Errorf("ErrorMessage = %q; want %q", tool.ErrorMessage, tc.want)
			}
		})
	}
}

func TestPostToolUse_MissingIDsSilent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)
	cfg := config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
	PostToolUse(Payload{HookEventName: "postToolUse"}, cfg, logger, false)
	if !bytes.Contains(buf.Bytes(), []byte("missing")) {
		t.Errorf("expected 'missing' log; got %q", buf.String())
	}
}

// TestPostToolUse_RecordsPushes runs postToolUse for Shell calls that pushed,
// in the default metadata_only mode, and checks the fragment keeps the pushed
// branch only with repo and branch tagging on, drops the commit of a call that
// went to the background, and never reads the workspace root for a call
// without a cwd.
func TestPostToolUse_RecordsPushes(t *testing.T) {
	const sha = "8f0063b6a1c3e5d7f9b1a3c5e7d9f1b3a5c7e9d1"
	finished, err := json.Marshal(`{"output":"","exitCode":0}`)
	if err != nil {
		t.Fatal(err)
	}
	background, err := json.Marshal(`{"shell_id":7,"pid":42}`)
	if err != nil {
		t.Fatal(err)
	}
	pushOutput, err := json.Marshal(`{"output":"To https://github.com/fixture/other.git\n   a24c433d..db64c0ac  HEAD -> fix\n","exitCode":0}`)
	if err != nil {
		t.Fatal(err)
	}
	on := map[string]string{"AGENTO11Y_AUTO_CODING_AGENT_TAGS": "true"}
	tests := []struct {
		name     string
		env      map[string]string
		tool     string
		inputCwd bool
		output   json.RawMessage
		want     string
	}{
		{name: "tagging off", tool: "Shell", output: finished},
		{name: "input cwd", env: on, tool: "Shell", inputCwd: true, output: finished, want: "fixture/deploy:feat@" + sha},
		{name: "no cwd", env: on, tool: "Shell", output: finished},
		{name: "background", env: on, tool: "Shell", inputCwd: true, output: background, want: "fixture/deploy:feat@"},
		{name: "push output only", env: on, tool: "Shell", output: pushOutput, want: "fixture/other:fix@db64c0ac"},
		{name: "not a shell call", env: on, tool: "Write", inputCwd: true, output: finished},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			checkout := filepath.Join(dir, "deploy")
			for path, content := range map[string]string{
				".git/HEAD":                     "ref: refs/heads/feat\n",
				".git/config":                   "[remote \"origin\"]\n\turl = git@github.com:fixture/deploy.git\n",
				".git/refs/heads/feat":          sha + "\n",
				".git/refs/remotes/origin/feat": sha + "\n",
			} {
				full := filepath.Join(checkout, filepath.FromSlash(path))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
			envconfig.PinAliasEnvBlank(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			input := map[string]string{"command": "git push origin HEAD", "cwd": ""}
			if tt.inputCwd {
				input["cwd"] = checkout
			}
			rawInput, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			logger := log.New(&bytes.Buffer{}, "", 0)

			PostToolUse(Payload{
				HookEventName:  "postToolUse",
				ConversationID: "conv",
				GenerationID:   "gen",
				WorkspaceRoots: []string{checkout},
				ToolName:       tt.tool,
				ToolUseID:      "tu_1",
				ToolInput:      rawInput,
				ToolOutput:     tt.output,
			}, config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}, logger, false)

			got := fragment.LoadTolerant("conv", "gen", logger)
			if got == nil {
				t.Fatal("no fragment")
			}
			if got.Pushes != tt.want {
				t.Fatalf("Pushes = %q; want %q", got.Pushes, tt.want)
			}
		})
	}
}
