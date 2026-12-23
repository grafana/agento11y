package qoder

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/execpath"
)

// installFixture mimics a real shared settings.json: another tool's hook
// groups on two events plus an unknown top-level key.
const installFixture = `{
  "model": "mode-x",
  "hooks": {
    "Stop": [
      {"hooks": [{"type": "command", "command": "other-tool stop", "timeout": 10}]}
    ],
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "other-tool pre", "timeout": 5}]}
    ],
    "Notification": [
      {"hooks": [{"type": "command", "command": "other-tool notify"}]}
    ]
  }
}`

func setupInstall(t *testing.T, bin string) (home, path string) {
	t.Helper()
	home = t.TempDir()
	oldHome, oldLook, oldExec := userHomeDir, lookPath, execpath.Executable
	userHomeDir = func() (string, error) { return home, nil }
	lookPath = func(string) (string, error) { return "", errors.New("not on PATH") }
	execpath.Executable = func() (string, error) { return bin, nil }
	t.Cleanup(func() { userHomeDir, lookPath, execpath.Executable = oldHome, oldLook, oldExec })
	if err := os.MkdirAll(filepath.Join(home, ".qoder"), 0o755); err != nil {
		t.Fatal(err)
	}
	return home, filepath.Join(home, ".qoder", "settings.json")
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestInstallFreshAndIdempotent(t *testing.T) {
	_, path := setupInstall(t, "/usr/local/bin/agento11y")
	changed, err := Install()
	if err != nil || !changed {
		t.Fatalf("fresh install: changed=%v err=%v", changed, err)
	}
	first := readFile(t, path)
	var doc struct {
		Hooks map[string][]hookGroup `json:"hooks"`
	}
	if err := json.Unmarshal(first, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Hooks) != len(hookEvents) {
		t.Fatalf("events = %v, want %v", doc.Hooks, hookEvents)
	}
	for _, event := range hookEvents {
		groups := doc.Hooks[event]
		if len(groups) != 1 || len(groups[0].Hooks) != 1 ||
			groups[0].Hooks[0].Command != "/usr/local/bin/agento11y qoder hook" ||
			groups[0].Hooks[0].Timeout != 30 || groups[0].Matcher != "" {
			t.Fatalf("%s group = %+v", event, groups)
		}
	}
	changed, err = Install()
	if err != nil || changed {
		t.Fatalf("second install: changed=%v err=%v", changed, err)
	}
	if !reflect.DeepEqual(first, readFile(t, path)) {
		t.Fatal("second install rewrote the file")
	}
}

func TestInstallMergesSharedFile(t *testing.T) {
	_, path := setupInstall(t, "/usr/local/bin/agento11y")
	if err := os.WriteFile(path, []byte(installFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(); err != nil {
		t.Fatal(err)
	}
	var before, after map[string]json.RawMessage
	if err := json.Unmarshal([]byte(installFixture), &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(readFile(t, path), &after); err != nil {
		t.Fatal(err)
	}
	if string(before["model"]) != string(after["model"]) {
		t.Fatalf("unknown key changed: %s -> %s", before["model"], after["model"])
	}
	if _, ok := after["version"]; ok {
		t.Fatal("install injected a version key")
	}
	var beforeHooks, afterHooks map[string][]json.RawMessage
	if err := json.Unmarshal(before["hooks"], &beforeHooks); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(after["hooks"], &afterHooks); err != nil {
		t.Fatal(err)
	}
	for event, groups := range beforeHooks {
		kept := afterHooks[event]
		if len(kept) != len(groups)+1 && event != "Notification" {
			t.Fatalf("%s: %d groups, want %d", event, len(kept), len(groups)+1)
		}
		for i, raw := range groups {
			var want, got any
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(kept[i], &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("%s group %d changed: %s -> %s", event, i, raw, kept[i])
			}
		}
	}
}

func TestInstallRefusesCustomisedGroup(t *testing.T) {
	_, path := setupInstall(t, "/usr/local/bin/agento11y")
	modified := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/usr/local/bin/agento11y qoder hook","timeout":60}]}]}}`
	if err := os.WriteFile(path, []byte(modified), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(); err == nil || !strings.Contains(err.Error(), "customised") {
		t.Fatalf("err = %v, want customised-group refusal", err)
	}
	if string(readFile(t, path)) != modified {
		t.Fatal("refused install rewrote the file")
	}
}

func TestInstallUpgradesMovedBinaryInPlace(t *testing.T) {
	_, path := setupInstall(t, "/old/bin/agento11y")
	if _, err := Install(); err != nil {
		t.Fatal(err)
	}
	execpath.Executable = func() (string, error) { return "/new/bin/agento11y", nil }
	changed, err := Install()
	if err != nil || !changed {
		t.Fatalf("upgrade: changed=%v err=%v", changed, err)
	}
	raw := string(readFile(t, path))
	if strings.Contains(raw, "/old/bin/") {
		t.Fatal("old binary path survived the upgrade")
	}
	if n := strings.Count(raw, "qoder hook"); n != len(hookEvents) {
		t.Fatalf("qoder hook appears %d times, want %d (no double-fire)", n, len(hookEvents))
	}
}

func TestUninstall(t *testing.T) {
	_, path := setupInstall(t, "/usr/local/bin/agento11y")
	if err := os.WriteFile(path, []byte(installFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	var after map[string]json.RawMessage
	if err := json.Unmarshal(readFile(t, path), &after); err != nil {
		t.Fatal(err)
	}
	if string(after["model"]) != `"mode-x"` {
		t.Fatalf("unknown key lost: %s", after["model"])
	}
	if strings.Contains(string(after["hooks"]), "agento11y") {
		t.Fatalf("our groups survived: %s", after["hooks"])
	}
	var hooks map[string][]json.RawMessage
	if err := json.Unmarshal(after["hooks"], &hooks); err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 3 {
		t.Fatalf("events = %v, want the other tool's three", hooks)
	}
	// A second uninstall changes nothing, even though the file's formatting
	// now differs from the original fixture's.
	before := readFile(t, path)
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, readFile(t, path)) {
		t.Fatal("no-op uninstall rewrote the file")
	}
}

func TestUninstallEmptyShellAndMissingFile(t *testing.T) {
	_, path := setupInstall(t, "/usr/local/bin/agento11y")
	if err := Uninstall(); err != nil {
		t.Fatal("uninstall without a file must be a no-op")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("uninstall created a file: %v", err)
	}
	if _, err := Install(); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("empty settings shell survived: %v", err)
	}
}

func TestInstallMissingHost(t *testing.T) {
	home, _ := setupInstall(t, "/usr/local/bin/agento11y")
	if err := os.Remove(filepath.Join(home, ".qoder")); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(); !errors.Is(err, ErrHostNotFound) {
		t.Fatalf("err = %v, want ErrHostNotFound", err)
	}
}

func TestStatus(t *testing.T) {
	_, path := setupInstall(t, "/usr/local/bin/agento11y")
	installed, _, err := Status(nil)
	if err != nil || installed {
		t.Fatalf("before install: installed=%v err=%v", installed, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("Status created a file")
	}
	if _, err := Install(); err != nil {
		t.Fatal(err)
	}
	before := readFile(t, path)
	installed, _, err = Status(nil)
	if err != nil || !installed {
		t.Fatalf("after install: installed=%v err=%v", installed, err)
	}
	if !reflect.DeepEqual(before, readFile(t, path)) {
		t.Fatal("Status rewrote the file")
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	installed, _, err = Status(nil)
	if err != nil || installed {
		t.Fatalf("after uninstall: installed=%v err=%v", installed, err)
	}
}