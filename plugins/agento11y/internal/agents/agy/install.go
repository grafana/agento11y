// Package agy captures Google Antigravity CLI sessions through workspace hooks.
package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os/exec"
	"path/filepath"
	"reflect"

	"github.com/grafana/agento11y/plugins/agento11y/internal/execpath"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
	"github.com/grafana/agento11y/plugins/agento11y/internal/launcher"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
)

const group = "agento11y"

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

func desired() (hookGroup, error) {
	command, err := execpath.HookCommand("agy hook")
	handlers := func(cmd string) []commandHook { return []commandHook{{Type: "command", Command: cmd, Timeout: 30}} }
	tools := func(cmd string) []toolMatcher { return []toolMatcher{{Matcher: ".*", Hooks: handlers(cmd)}} }
	return hookGroup{
		PreInvocation: handlers(command + " PreInvocation"), PreToolUse: tools(command + " PreToolUse"),
		Stop: handlers(command), PostToolUse: tools(command),
	}, err
}

func matches(raw json.RawMessage, want hookGroup) bool {
	var got hookGroup
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(&got) == nil && reflect.DeepEqual(got, want)
}

func update(remove bool) (bool, error) {
	path := hooksPath()
	want, err := desired()
	if err != nil {
		return false, err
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
			legacy := want
			legacy.PreInvocation = nil
			legacy.PreToolUse = nil
			current := matches(raw, want)
			if !current && !matches(raw, legacy) {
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

func Install() (bool, error) { return update(false) }
func Uninstall() error       { _, err := update(true); return err }
func Status(context.Context) (bool, string, error) {
	groups, _, err := fragmentstore.ReadJSON[map[string]json.RawMessage](hooksPath())
	if err != nil || groups == nil {
		return false, "", err
	}
	want, err := desired()
	if err != nil {
		return false, "", err
	}
	return matches((*groups)[group], want), "", nil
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
