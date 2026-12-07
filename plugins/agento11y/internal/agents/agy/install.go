// Package agy captures Google Antigravity CLI and desktop sessions. The CLI
// hooks live in each workspace and the desktop hooks in the personal config.
package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agentinstall"
	"github.com/grafana/agento11y/plugins/agento11y/internal/execpath"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
	"github.com/grafana/agento11y/plugins/agento11y/internal/launcher"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
)

const (
	group        = "agento11y"
	desktopGroup = "agento11y-desktop"
)

type hookTarget struct {
	path    string
	group   string
	command string
	guards  bool
}

func workspaceTarget() hookTarget {
	return hookTarget{path: hooksPath(), group: group, command: "agy hook", guards: true}
}

func desktopTarget() (hookTarget, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return hookTarget{}, fmt.Errorf("resolve Antigravity home: %w", err)
	}
	return hookTarget{path: filepath.Join(home, ".gemini", "config", "hooks.json"), group: desktopGroup, command: DesktopAgent + " hook"}, nil
}

func hooksPath() string { return filepath.Join(".agents", "hooks.json") }

type commandHook struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

type hookGroup struct {
	PreInvocation []commandHook `json:"PreInvocation,omitempty"`
	PreToolUse    []toolMatcher `json:"PreToolUse,omitempty"`
	Stop          []commandHook `json:"Stop"`
	PostToolUse   []toolMatcher `json:"PostToolUse"`
}
type toolMatcher struct {
	Matcher string        `json:"matcher"`
	Hooks   []commandHook `json:"hooks"`
}

func (target hookTarget) desired() (hookGroup, error) {
	command, err := execpath.HookCommand(target.command)
	handlers := func(cmd string) []commandHook { return []commandHook{{Type: "command", Command: cmd, Timeout: 30}} }
	tools := func(cmd string) []toolMatcher { return []toolMatcher{{Matcher: ".*", Hooks: handlers(cmd)}} }
	result := hookGroup{Stop: handlers(command), PostToolUse: tools(command)}
	if target.guards {
		result.PreInvocation = handlers(command + " PreInvocation")
		result.PreToolUse = tools(command + " PreToolUse")
	}
	return result, err
}

// owned recognises a group this integration wrote, for any binary path and
// with or without the guard hooks, and refuses a group someone has edited.
func (target hookTarget) owned(raw json.RawMessage) bool {
	var got hookGroup
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&got) != nil {
		return false
	}
	ours := func(hooks []commandHook, suffix string) bool {
		return len(hooks) == 1 && hooks[0].Type == "command" && hooks[0].Timeout == 30 && ourCommand(hooks[0].Command, suffix)
	}
	tools := func(m []toolMatcher, suffix string) bool {
		return len(m) == 1 && m[0].Matcher == ".*" && ours(m[0].Hooks, suffix)
	}
	if !ours(got.Stop, target.command) || !tools(got.PostToolUse, target.command) {
		return false
	}
	if got.PreInvocation == nil && got.PreToolUse == nil {
		return true // installed before guards were added
	}
	return target.guards && ours(got.PreInvocation, target.command+" PreInvocation") && tools(got.PreToolUse, target.command+" PreToolUse")
}

// ourCommand accepts "<binary> <suffix>" when the binary is one path, bare or
// quoted as execpath.Quote quotes it, that names agento11y or sigil.
func ourCommand(command, suffix string) bool {
	bin, ok := strings.CutSuffix(command, " "+suffix)
	if !ok || bin == "" {
		return false
	}
	if len(bin) >= 2 && bin[0] == '\'' && bin[len(bin)-1] == '\'' {
		inner := bin[1 : len(bin)-1]
		if strings.Contains(strings.ReplaceAll(inner, `'\''`, ""), "'") {
			return false
		}
		bin = strings.ReplaceAll(inner, `'\''`, "'")
	} else if strings.ContainsAny(bin, " \t'\";&|$`<>()") {
		return false
	}
	name := strings.TrimSuffix(filepath.Base(bin), ".exe")
	return name == "agento11y" || name == "sigil"
}

func matches(raw json.RawMessage, want hookGroup) bool {
	var got hookGroup
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(&got) == nil && reflect.DeepEqual(got, want)
}

func (target hookTarget) update(remove bool) (bool, error) {
	path := target.path
	want, err := target.desired()
	if err != nil {
		return false, err
	}
	if remove {
		// Uninstalling from a workspace without hooks must not create .agents.
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
	}
	changed := false
	err = fragmentstore.WithFileLock(path, func() error {
		groups, _, err := fragmentstore.ReadJSON[map[string]json.RawMessage](path)
		if err != nil {
			return err
		}
		if groups == nil {
			groups = &map[string]json.RawMessage{}
		} else if *groups == nil {
			return fmt.Errorf("expected hook groups in %s", path)
		}
		raw, exists := (*groups)[target.group]
		if exists {
			current := matches(raw, want)
			if !current && !target.owned(raw) {
				return fmt.Errorf("customised %s group in %s", target.group, path)
			}
			if !remove && current {
				return nil
			}
		} else if remove {
			return nil
		}
		if remove {
			delete(*groups, target.group)
		} else {
			encoded, err := json.Marshal(want)
			if err != nil {
				return err
			}
			(*groups)[target.group] = encoded
		}
		if err := fragmentstore.WriteJSON(path, groups); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}

// ErrDesktopNotFound means the Antigravity desktop app has no data directory
// for this user. Managed setup can treat it as a skipped agent, as it does
// for the ChatGPT desktop app.
var ErrDesktopNotFound = errors.New("Antigravity desktop app data not found")

func init() {
	agentinstall.Register(agentinstall.Spec{
		Name:          DesktopAgent,
		Install:       func(context.Context, io.Writer, *log.Logger) (bool, error) { return InstallDesktop() },
		IsMissingHost: func(err error) bool { return errors.Is(err, ErrDesktopNotFound) },
	})
}

// Install configures the CLI hooks in the current workspace.
func Install() (bool, error) { return workspaceTarget().update(false) }

// Uninstall removes the CLI hooks from the current workspace.
func Uninstall() error { _, err := workspaceTarget().update(true); return err }

// InstallDesktop configures the desktop app's personal hooks. It needs the
// app's data directory, which the app creates when it first runs.
func InstallDesktop() (bool, error) {
	desktop, err := desktopTarget()
	if err != nil {
		return false, err
	}
	data := filepath.Join(filepath.Dir(filepath.Dir(desktop.path)), "antigravity")
	if info, err := os.Stat(data); err != nil || !info.IsDir() {
		return false, fmt.Errorf("%w at %s; open the app once, then run this again", ErrDesktopNotFound, data)
	}
	return desktop.update(false)
}

// UninstallDesktop removes the desktop app's personal hooks.
func UninstallDesktop() error {
	desktop, err := desktopTarget()
	if err != nil {
		return err
	}
	_, err = desktop.update(true)
	return err
}

func Status(context.Context) (bool, string, error) {
	return workspaceTarget().status()
}

func DesktopStatus(context.Context) (bool, string, error) {
	desktop, err := desktopTarget()
	if err != nil {
		return false, "", err
	}
	return desktop.status()
}

func (target hookTarget) status() (bool, string, error) {
	groups, _, err := fragmentstore.ReadJSON[map[string]json.RawMessage](target.path)
	if err != nil || groups == nil {
		return false, "", err
	}
	want, err := target.desired()
	if err != nil {
		return false, "", err
	}
	return matches((*groups)[target.group], want), "", nil
}

// lookPath and execFn are test seams, as in the Kiro launcher.
var (
	lookPath                   = exec.LookPath
	execFn   launcher.ExecFunc = launcher.DefaultExec
)

// Launch installs the workspace CLI hooks and starts agy. A failed install
// does not stop the session: like the shared launcher used by Claude Code
// and Codex, it reports the failure and runs agy without capture.
func Launch(_ context.Context, args []string, env *local.LaunchEnv, _ io.Reader, _, stderr io.Writer, logger *log.Logger, _ string) error {
	bin, err := lookPath("agy")
	if err != nil {
		return err
	}
	if _, err := Install(); err != nil {
		if logger != nil {
			logger.Printf("install agy hooks: %v", err)
		}
		fmt.Fprintf(stderr,
			"agento11y: install of agento11y hooks for agy failed: %v\n"+
				"agento11y: continuing without agento11y capture. To retry manually:\n"+
				"          agento11y agy install\n", err)
	}
	return launcher.Exec(execFn, bin, "agy", args, local.Environ(env))
}
