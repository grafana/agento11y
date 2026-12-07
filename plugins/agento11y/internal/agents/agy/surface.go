package agy

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/agy/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/xdg"
)

// desktopNamespace keeps desktop state and generation IDs apart from the
// CLI's. Both clients report generations as agy.
const desktopNamespace = "agy-desktop"

type surface string

const (
	cliSurface     surface = "cli"
	desktopSurface surface = "desktop"
	ideSurface     surface = "ide"
)

// eventSurface identifies the local client from the data paths supplied by
// Antigravity. The app also fires workspace hooks, even in a CLI workspace.
func eventSurface(paths ...string) surface {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	root := filepath.Join(home, ".gemini")
	for _, path := range paths {
		path = expandHome(path, home)
		if !filepath.IsAbs(path) {
			continue
		}
		relative, ok := underRoot(root, path)
		if !ok {
			continue
		}
		client, rest, _ := strings.Cut(relative, string(filepath.Separator))
		if !strings.HasPrefix(rest, "brain"+string(filepath.Separator)) {
			continue
		}
		switch client {
		case "antigravity":
			return desktopSurface
		case "antigravity-cli":
			return cliSurface
		case "antigravity-ide":
			return ideSurface
		}
	}
	return ""
}

// expandHome replaces a leading ~/ with home. Antigravity can report data
// paths in that form.
func expandHome(path, home string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return filepath.Join(home, rest)
	}
	return path
}

// underRoot returns path relative to root when path is inside it. When the
// plain comparison fails, it compares again with symlinks resolved, because
// ~/.gemini or the home directory can be a link (dotfile managers, network
// homes) while Antigravity reports the resolved path, or the reverse. The
// claudeevals trace reader checks containment the same way.
func underRoot(root, path string) (string, bool) {
	if relative, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(relative) {
		return relative, true
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	relative, err := filepath.Rel(resolvedRoot, resolveExisting(path))
	if err != nil || !filepath.IsLocal(relative) {
		return "", false
	}
	return relative, true
}

// resolveExisting resolves symlinks in the longest existing prefix of path,
// as the Claude Code hook does for tool paths, so a transcript that is not
// written yet still resolves.
func resolveExisting(path string) string {
	prefix, suffix := filepath.Clean(path), ""
	for {
		if resolved, err := filepath.EvalSymlinks(prefix); err == nil {
			return filepath.Join(resolved, suffix)
		}
		parent := filepath.Dir(prefix)
		if parent == prefix {
			return filepath.Clean(path)
		}
		suffix = filepath.Join(filepath.Base(prefix), suffix)
		prefix = parent
	}
}

func (e hookEvent) statePath() string {
	if e.surface == desktopSurface {
		return filepath.Join(xdg.AppStateRoot(), desktopNamespace, xdg.SafeComponent(e.Conversation)+".json")
	}
	return transcript.StatePath(e.Conversation)
}

func (e hookEvent) generationID(index int) string {
	if e.surface == desktopSurface {
		return mapperutil.DeterministicID(desktopNamespace, e.Conversation, strconv.Itoa(index))
	}
	return transcript.GenerationID(e.Conversation, index)
}
