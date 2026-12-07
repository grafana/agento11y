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

// DesktopAgent is the hook entry point. Both clients report generations as agy.
const DesktopAgent = "agy-desktop"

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
	for _, path := range paths {
		if strings.HasPrefix(path, "~/") {
			path = filepath.Join(home, path[2:])
		}
		if !filepath.IsAbs(path) {
			continue
		}
		relative, err := filepath.Rel(filepath.Join(home, ".gemini"), path)
		if err != nil {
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

func (e hookEvent) statePath() string {
	if e.surface == desktopSurface {
		return filepath.Join(xdg.AppStateRoot(), DesktopAgent, xdg.SafeComponent(e.Conversation)+".json")
	}
	return transcript.StatePath(e.Conversation)
}

func (e hookEvent) generationID(index int) string {
	if e.surface == desktopSurface {
		return mapperutil.DeterministicID(DesktopAgent, e.Conversation, strconv.Itoa(index))
	}
	return transcript.GenerationID(e.Conversation, index)
}
