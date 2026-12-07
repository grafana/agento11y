// Package agy captures Google Antigravity CLI and desktop sessions.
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

// Install configures workspace CLI hooks and the desktop app's personal hooks.
func Install() (bool, error) {
	desktop, err := desktopTarget()
	if err != nil {
		return false, err
	}
	workspaceChanged, err := workspaceTarget().update(false)
	if err != nil {
		return false, err
	}
	desktopChanged, err := desktop.update(false)
	return workspaceChanged || desktopChanged, err
}

func Uninstall() error {
	_, workspaceErr := workspaceTarget().update(true)
	desktop, err := desktopTarget()
	if err != nil {
		return errors.Join(workspaceErr, err)
	}
	_, desktopErr := desktop.update(true)
	return errors.Join(workspaceErr, desktopErr)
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

func Launch(_ context.Context, args []string, env *local.LaunchEnv, _ io.Reader, _, _ io.Writer, _ *log.Logger, _ string) error {
	bin, err := exec.LookPath("agy")
	if err != nil {
		return err
	}
	if _, err := Install(); err != nil {
		return err
	}
	return launcher.Exec(launcher.DefaultExec, bin, "agy", args, local.Environ(env))
}
