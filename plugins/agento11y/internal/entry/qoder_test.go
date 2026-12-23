package entry

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/execpath"
)

func TestQoderInstallAndUninstallDispatch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	old := execpath.Executable
	execpath.Executable = func() (string, error) { return "/usr/local/bin/agento11y", nil }
	t.Cleanup(func() { execpath.Executable = old })
	settings := filepath.Join(home, ".qoder", "settings.json")
	install := func() agentInstallResult {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := withExit(t, func() { run([]string{"qoder", "install", "--json"}, strings.NewReader(""), &stdout, &stderr) }); code != nil {
			t.Fatalf("exit %v: %s", *code, stderr.String())
		}
		var receipt agentInstallResult
		if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil {
			t.Fatalf("%v: %s %s", err, stdout.String(), stderr.String())
		}
		return receipt
	}
	t.Setenv("PATH", t.TempDir())
	if got := install(); got.Agent != "qoder" || got.Status != "missing_host" {
		t.Fatalf("receipt without Qoder %+v", got)
	}
	if err := os.MkdirAll(filepath.Join(home, ".qoder"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := install(); got.Status != "installed" {
		t.Fatalf("bad install receipt %+v", got)
	}
	raw, err := os.ReadFile(settings)
	if err != nil || !strings.Contains(string(raw), "agento11y qoder hook") {
		t.Fatalf("hooks not installed: %v %s", err, raw)
	}
	if got := install(); got.Status != "already_installed" {
		t.Fatalf("bad re-install receipt %+v", got)
	}
	var stdout, stderr bytes.Buffer
	withExit(t, func() { run([]string{"qoder", "uninstall"}, strings.NewReader(""), &stdout, &stderr) })
	if _, err := os.Stat(settings); !os.IsNotExist(err) {
		t.Fatalf("uninstall left the empty settings shell: %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatal(stderr.String())
	}
}

func TestQoderHookDispatch(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	home := t.TempDir()
	stateHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	var stdout, stderr bytes.Buffer
	sessionStart := `{"hook_event_name":"SessionStart","session_id":"qo-s1","transcript_path":"/tmp/qo.jsonl","model":"mode-abc","source":"startup"}`
	withExit(t, func() { run([]string{"qoder", "hook"}, strings.NewReader(sessionStart), &stdout, &stderr) })
	if stdout.Len() != 0 {
		t.Fatalf("SessionStart wrote %q", stdout.String())
	}
	states, err := filepath.Glob(filepath.Join(stateHome, "agento11y", "qoder", "*.state"))
	if err != nil || len(states) != 1 {
		t.Fatalf("qoder state files = %v (%v), want one", states, err)
	}
	raw, err := os.ReadFile(states[0])
	if err != nil || !strings.Contains(string(raw), "mode-abc") {
		t.Fatalf("state missing model: %v %s", err, raw)
	}
	if _, err := os.Stat(filepath.Join(stateHome, "agento11y", "claude-code")); !os.IsNotExist(err) {
		t.Fatalf("qoder hook touched claude-code state: %v", err)
	}

	t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
	t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", "false")
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{"tool guard deny", `{"hook_event_name":"PreToolUse","session_id":"qo-s1","transcript_path":"/tmp/qo.jsonl","tool_name":"Bash","tool_input":{"command":"echo hi"},"tool_use_id":"tu1"}`, `"permissionDecision":"deny"`},
		{"prompt guard block", `{"hook_event_name":"UserPromptSubmit","session_id":"qo-s1","transcript_path":"/tmp/qo.jsonl","prompt":"hello"}`, `"decision":"block"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			withExit(t, func() { run([]string{"qoder", "hook"}, strings.NewReader(tc.input), &stdout, &stderr) })
			if !strings.Contains(stdout.String(), tc.want) {
				t.Fatalf("stdout %q, want %q (stderr %q)", stdout.String(), tc.want, stderr.String())
			}
		})
	}
}