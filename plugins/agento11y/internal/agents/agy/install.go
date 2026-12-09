// Package agy captures Google Antigravity CLI and desktop sessions through
// one hook group in the global Antigravity configuration.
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

const group = "agento11y"

// HookAgent is the internal hook entry point used by the global hook group.
const HookAgent = "antigravity"

const hookCommand = HookAgent + " hook"

func globalHooksPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve Antigravity home: %w", err)
	}
	return filepath.Join(home, ".gemini", "config", "hooks.json"), nil
}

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

func desiredHooks() (hookGroup, error) {
	command, err := execpath.HookCommand(hookCommand)
	handlers := func(cmd string) []commandHook { return []commandHook{{Type: "command", Command: cmd, Timeout: 30}} }
	tools := func(cmd string) []toolMatcher { return []toolMatcher{{Matcher: ".*", Hooks: handlers(cmd)}} }
	return hookGroup{
		Stop:          handlers(command),
		PostToolUse:   tools(command),
		PreInvocation: handlers(command + " PreInvocation"),
		PreToolUse:    tools(command + " PreToolUse"),
	}, err
}

// ownsHooks recognises the global hook group for any previous binary path
// and refuses a group someone has edited.
func ownsHooks(raw json.RawMessage) bool {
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
	return ours(got.Stop, hookCommand) && tools(got.PostToolUse, hookCommand) &&
		ours(got.PreInvocation, hookCommand+" PreInvocation") && tools(got.PreToolUse, hookCommand+" PreToolUse")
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

func updateHooks(path string, remove bool) (bool, error) {
	want, err := desiredHooks()
	if err != nil {
		return false, err
	}
	if remove {
		// Uninstalling without a hook file must not create one.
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
		raw, exists := (*groups)[group]
		if exists {
			current := matches(raw, want)
			if !current && !ownsHooks(raw) {
				return fmt.Errorf("customised %s group in %s", group, path)
			}
			if !remove && current {
				return nil
			}
		} else if remove {
			return nil
		}
		if remove {
			delete(*groups, group)
		} else {
			encoded, err := json.Marshal(want)
			if err != nil {
				return err
			}
			(*groups)[group] = encoded
		}
		if err := fragmentstore.WriteJSON(path, groups); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}

// ErrHostNotFound means neither Antigravity client is set up for this user.
// Managed setup can treat it as a skipped agent, as it does for a missing
// Claude Code CLI.
var ErrHostNotFound = errors.New("Antigravity not found")

func init() {
	agentinstall.Register(agentinstall.Spec{
		Name:          "agy",
		Install:       func(context.Context, io.Writer, *log.Logger) (bool, error) { return Install() },
		IsMissingHost: func(err error) bool { return errors.Is(err, ErrHostNotFound) },
	})
}

// Install writes the global hook group for the CLI and desktop app.
func Install() (bool, error) {
	path, err := globalHooksPath()
	if err != nil {
		return false, err
	}
	if !hostPresent(filepath.Dir(filepath.Dir(path))) {
		return false, fmt.Errorf("%w: install the agy CLI or open the desktop app once, then run this again", ErrHostNotFound)
	}
	return updateHooks(path, false)
}

// Uninstall removes the global hook group.
func Uninstall() error {
	path, err := globalHooksPath()
	if err != nil {
		return err
	}
	_, err = updateHooks(path, true)
	return err
}

// hostPresent reports whether the agy CLI is on PATH or either client has
// created its data directory under gemini.
func hostPresent(gemini string) bool {
	if _, err := lookPath("agy"); err == nil {
		return true
	}
	for _, dir := range []string{"antigravity", "antigravity-cli"} {
		if info, err := os.Stat(filepath.Join(gemini, dir)); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

// Status reports whether the global hook group is current.
func Status(context.Context) (bool, string, error) {
	path, err := globalHooksPath()
	if err != nil {
		return false, "", err
	}
	groups, _, err := fragmentstore.ReadJSON[map[string]json.RawMessage](path)
	if err != nil || groups == nil {
		return false, "", err
	}
	want, err := desiredHooks()
	if err != nil {
		return false, "", err
	}
	return matches((*groups)[group], want), "", nil
}

// lookPath and execFn are test seams, as in the Kiro launcher.
var (
	lookPath                   = exec.LookPath
	execFn   launcher.ExecFunc = launcher.DefaultExec
)

// Launch installs the global hook group and starts agy. A failed install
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
