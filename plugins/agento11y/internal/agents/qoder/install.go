package qoder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agentinstall"
	"github.com/grafana/agento11y/plugins/agento11y/internal/execpath"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
)

// hookEvents are the settings.json events agento11y wires: Stop and
// SessionEnd export the transcript, PreToolUse and UserPromptSubmit evaluate
// guards, and SessionStart records the model for guard context.
var hookEvents = []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "Stop", "SessionEnd"}

const hookSuffix = "qoder hook"

// Test seams.
var (
	userHomeDir = os.UserHomeDir
	lookPath    = exec.LookPath
)

// ErrHostNotFound means Qoder is not set up for this user. Managed setup can
// treat it as a skipped agent, as it does for a missing Claude Code CLI.
var ErrHostNotFound = errors.New("Qoder not found")

func init() {
	agentinstall.Register(agentinstall.Spec{
		Name:          AgentName,
		Install:       func(context.Context, io.Writer, *log.Logger) (bool, error) { return Install() },
		IsMissingHost: func(err error) bool { return errors.Is(err, ErrHostNotFound) },
	})
}

func settingsPath() (string, error) {
	home, err := userHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir for Qoder settings: %w", err)
	}
	return filepath.Join(home, ".qoder", "settings.json"), nil
}

type commandHook struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

// hookGroup is one element of a settings.json event array. Qoder groups may
// carry a matcher; agento11y's group matches every call and writes none.
type hookGroup struct {
	Matcher string        `json:"matcher,omitempty"`
	Hooks   []commandHook `json:"hooks"`
}

func desiredGroup() (hookGroup, error) {
	cmd, err := execpath.HookCommand(hookSuffix)
	return hookGroup{Hooks: []commandHook{{Type: "command", Command: cmd, Timeout: 30}}}, err
}

// containsOurs reports whether any hook command in the group runs
// `<agento11y|sigil> qoder hook`, regardless of the group's other fields.
func containsOurs(raw json.RawMessage) bool {
	var g hookGroup
	if json.Unmarshal(raw, &g) != nil {
		return false
	}
	for _, h := range g.Hooks {
		if ourCommand(h.Command) {
			return true
		}
	}
	return false
}

// ownsGroup recognises an unmodified agento11y group for any previous binary
// path. A group that runs our command but has been edited fails this check
// and is refused rather than overwritten, as the agy installer does.
func ownsGroup(raw json.RawMessage) bool {
	var g hookGroup
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&g) != nil {
		return false
	}
	return g.Matcher == "" && len(g.Hooks) == 1 &&
		g.Hooks[0].Type == "command" && g.Hooks[0].Timeout == 30 && ourCommand(g.Hooks[0].Command)
}

// ourCommand accepts "<binary> qoder hook" when the binary is one path, bare
// or quoted as execpath.Quote quotes it, that names agento11y or sigil.
func ourCommand(command string) bool {
	bin, ok := strings.CutSuffix(command, " "+hookSuffix)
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

func matchesDesired(raw json.RawMessage, want hookGroup) bool {
	var g hookGroup
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(&g) == nil && reflect.DeepEqual(g, want)
}

// Install merges agento11y's hook groups into ~/.qoder/settings.json. The
// file is shared with other tools, so unknown top-level keys and every group
// agento11y does not own are preserved; its own groups are replaced in place
// so re-runs and binary moves do not double-fire.
func Install() (bool, error) {
	path, err := settingsPath()
	if err != nil {
		return false, err
	}
	if !hostPresent(filepath.Dir(path)) {
		return false, fmt.Errorf("%w: install the Qoder CLI or open the IDE once, then run this again", ErrHostNotFound)
	}
	return updateSettings(path, false)
}

// Uninstall removes agento11y's hook groups, leaving other tools' entries
// intact. A missing file is a no-op; a file left with no keys is removed.
func Uninstall() error {
	path, err := settingsPath()
	if err != nil {
		return err
	}
	_, err = updateSettings(path, true)
	return err
}

// Status reports whether every event agento11y wires has its current hook
// group. Read-only, for `agento11y doctor`.
func Status(context.Context) (bool, string, error) {
	path, err := settingsPath()
	if err != nil {
		return false, "", err
	}
	doc, err := loadSettings(path)
	if err != nil {
		return false, "", err
	}
	want, err := desiredGroup()
	if err != nil {
		return false, "", err
	}
	for _, event := range hookEvents {
		found := false
		for _, raw := range doc.hooks[event] {
			if matchesDesired(raw, want) {
				found = true
				break
			}
		}
		if !found {
			return false, "", nil
		}
	}
	return true, "", nil
}

// hostPresent reports whether the qoder CLI is on PATH or its data directory
// exists.
func hostPresent(qoderDir string) bool {
	if _, err := lookPath(AgentName); err == nil {
		return true
	}
	info, err := os.Stat(qoderDir)
	return err == nil && info.IsDir()
}

func updateSettings(path string, remove bool) (bool, error) {
	want, err := desiredGroup()
	if err != nil {
		return false, err
	}
	if remove {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
	}
	wantRaw, err := json.Marshal(want)
	if err != nil {
		return false, err
	}
	changed := false
	err = fragmentstore.WithFileLock(path, func() error {
		doc, err := loadSettings(path)
		if err != nil {
			return err
		}
		dirty := false
		for _, event := range hookEvents {
			groups := doc.hooks[event]
			out := make([]json.RawMessage, 0, len(groups)+1)
			inserted := false
			for _, raw := range groups {
				if !containsOurs(raw) {
					out = append(out, raw)
					continue
				}
				if !ownsGroup(raw) {
					return fmt.Errorf("customised agento11y hook group for %s in %s", event, path)
				}
				if remove || inserted {
					dirty = true
					continue
				}
				inserted = true
				if matchesDesired(raw, want) {
					out = append(out, raw)
				} else {
					out = append(out, wantRaw)
					dirty = true
				}
			}
			if !remove && !inserted {
				out = append(out, wantRaw)
				dirty = true
			}
			if len(out) == 0 {
				delete(doc.hooks, event)
			} else {
				doc.hooks[event] = out
			}
		}
		// Nothing of ours changed: leave the shared file byte-for-byte alone,
		// even when its formatting differs from what we would render.
		if !dirty {
			return nil
		}
		wrote, err := writeSettings(path, doc)
		if err != nil {
			return err
		}
		changed = wrote
		return nil
	})
	return changed, err
}

// settingsDoc keeps unknown top-level keys as raw JSON with the hooks object
// pulled out into per-event group lists.
type settingsDoc struct {
	top   map[string]json.RawMessage
	hooks map[string][]json.RawMessage
}

func loadSettings(path string) (*settingsDoc, error) {
	doc := &settingsDoc{
		top:   map[string]json.RawMessage{},
		hooks: map[string][]json.RawMessage{},
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return doc, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return doc, nil
	}
	if err := json.Unmarshal(data, &doc.top); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if raw, ok := doc.top["hooks"]; ok {
		if err := json.Unmarshal(raw, &doc.hooks); err != nil {
			return nil, fmt.Errorf("parse hooks in %s: %w", path, err)
		}
		if doc.hooks == nil {
			doc.hooks = map[string][]json.RawMessage{}
		}
	}
	delete(doc.top, "hooks")
	return doc, nil
}

// writeSettings renders doc as indented JSON and atomically writes it,
// skipping the write when the bytes already match. Unlike the cursor
// installer it injects no default keys: settings.json belongs to Qoder and
// other tools. A document left with no keys at all removes the file.
func writeSettings(path string, doc *settingsDoc) (bool, error) {
	top := make(map[string]json.RawMessage, len(doc.top)+1)
	maps.Copy(top, doc.top)
	if len(doc.hooks) > 0 {
		hooks, err := json.Marshal(doc.hooks)
		if err != nil {
			return false, fmt.Errorf("encode Qoder hooks: %w", err)
		}
		top["hooks"] = hooks
	}
	if len(top) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("remove empty %s: %w", path, err)
		}
		return true, nil
	}
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return false, fmt.Errorf("encode Qoder settings: %w", err)
	}
	content := append(out, '\n')
	if existing, readErr := os.ReadFile(path); readErr == nil && bytes.Equal(existing, content) {
		return false, nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, fmt.Errorf("mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "settings.json.tmp-*")
	if err != nil {
		return false, fmt.Errorf("temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		cleanup()
		return false, fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		cleanup()
		return false, fmt.Errorf("chmod temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return false, fmt.Errorf("close temp: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return false, fmt.Errorf("rename to %s: %w", path, err)
	}
	return true, nil
}