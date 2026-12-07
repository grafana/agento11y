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

func TestAgyInstallAndUninstallDispatch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	old := execpath.Executable
	execpath.Executable = func() (string, error) { return "/opt/homebrew/bin/agento11y", nil }
	t.Cleanup(func() { execpath.Executable = old })
	var stdout, stderr bytes.Buffer
	withExit(t, func() { run([]string{"agy", "install", "--json"}, strings.NewReader(""), &stdout, &stderr) })
	var receipt agentInstallResult
	if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil {
		t.Fatalf("%v: %s %s", err, stdout.String(), stderr.String())
	}
	if receipt.Agent != "agy" || receipt.Status != "installed" {
		t.Fatalf("bad install receipt %+v", receipt)
	}
	raw, err := os.ReadFile(filepath.Join(".agents", "hooks.json"))
	if err != nil || !strings.Contains(string(raw), "agento11y agy hook PreToolUse") {
		t.Fatalf("hooks not installed: %v %s", err, raw)
	}
	withExit(t, func() { run([]string{"agy", "uninstall"}, strings.NewReader(""), &stdout, &stderr) })
	raw, err = os.ReadFile(filepath.Join(".agents", "hooks.json"))
	if err != nil || strings.Contains(string(raw), "agento11y") {
		t.Fatalf("hooks not removed: %v %s", err, raw)
	}
	if stderr.Len() != 0 {
		t.Fatal(stderr.String())
	}
}

func TestAgyHookDispatch(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
	t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", "false")
	for _, tc := range []struct {
		name  string
		args  []string
		input string
		want  string
	}{
		{"tool guard", []string{"agy", "hook", "PreToolUse"}, `{"hookEventName":"PreToolUse","toolCall":{"name":"read_file"}}`, `"decision":"deny"`},
		{"prompt guard", []string{"agy", "hook", "PreInvocation"}, `{"hookEventName":"PreInvocation","lastUserInput":"hello"}`, `"terminationBehavior":"terminate"`},
		{"capture", []string{"agy", "hook"}, `{"hookEventName":"Stop","conversationId":"c"}`, "{}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			withExit(t, func() { run(tc.args, strings.NewReader(tc.input), &stdout, &stderr) })
			if !strings.Contains(stdout.String(), tc.want) {
				t.Fatalf("stdout %q, want %q (stderr %q)", stdout.String(), tc.want, stderr.String())
			}
			if tc.name == "capture" && stdout.String() != tc.want {
				t.Fatalf("capture wrote %q", stdout.String())
			}
		})
	}
}
