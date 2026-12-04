package tags

import (
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
)

func TestBuild(t *testing.T) {
	cases := []struct {
		name  string
		in    BuiltinInputs
		check func(t *testing.T, got map[string]string)
	}{
		{
			name: "git branch and explicit cwd populated",
			in: BuiltinInputs{
				WorkspaceRoot:  "/ws",
				Cwd:            "/real-cwd",
				GitBranch:      "main",
				ContentCapture: agento11y.ContentCaptureModeFull,
			},
			check: func(t *testing.T, got map[string]string) {
				if got["git.branch"] != "main" {
					t.Errorf("git.branch = %q; want main", got["git.branch"])
				}
				if got["cwd"] != "/real-cwd" {
					t.Errorf("cwd = %q; want /real-cwd", got["cwd"])
				}
			},
		},
		{
			name: "cwd falls back to workspace root",
			in:   BuiltinInputs{WorkspaceRoot: "/ws", ContentCapture: agento11y.ContentCaptureModeFull},
			check: func(t *testing.T, got map[string]string) {
				if got["cwd"] != "/ws" {
					t.Errorf("cwd should fall back to workspace root; got %q", got["cwd"])
				}
			},
		},
		{
			name: "no inputs returns nil",
			in:   BuiltinInputs{},
			check: func(t *testing.T, got map[string]string) {
				if got != nil {
					t.Errorf("Build with no inputs must return nil; got %v", got)
				}
			},
		},
		{
			name: "subagent set when background",
			in:   BuiltinInputs{IsBackgroundAgent: true, WorkspaceRoot: "/ws"},
			check: func(t *testing.T, got map[string]string) {
				if got["subagent"] != "true" {
					t.Errorf("subagent should be set; got %q", got["subagent"])
				}
			},
		},
		{
			name: "subagent absent when not background",
			in:   BuiltinInputs{WorkspaceRoot: "/ws"},
			check: func(t *testing.T, got map[string]string) {
				if _, ok := got["subagent"]; ok {
					t.Errorf("subagent should be absent for non-background agent")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, Build(tc.in))
		})
	}
}

// TestBuild_WorkingDirectoryFollowsCaptureMode pins that tags for a
// metadata_only export, the unset mode included, leave out the working
// directory, whose absolute path usually holds the OS account name.
func TestBuild_WorkingDirectoryFollowsCaptureMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode agento11y.ContentCaptureMode
		want bool
	}{
		{"full", agento11y.ContentCaptureModeFull, true},
		{"no_tool_content", agento11y.ContentCaptureModeNoToolContent, true},
		{"metadata_only", agento11y.ContentCaptureModeMetadataOnly, false},
		{"default", agento11y.ContentCaptureModeDefault, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, in := range []BuiltinInputs{
				{Cwd: "/Users/robin.example/src/nordwind", GitBranch: "main", Entrypoint: "cursor", ContentCapture: tc.mode},
				{WorkspaceRoot: "/Users/robin.example/src/nordwind", GitBranch: "main", Entrypoint: "cursor", ContentCapture: tc.mode},
			} {
				got := Build(in)
				if _, present := got["cwd"]; present != tc.want {
					t.Errorf("cwd present = %v, want %v (%v)", present, tc.want, got)
				}
				if got["git.branch"] != "main" || got["entrypoint"] != "cursor" {
					t.Errorf("other built-in tags changed: %v", got)
				}
			}
		})
	}
}
