package agy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEventSurface(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	real := filepath.Join(base, "dotfiles", "gemini")
	require.NoError(t, os.MkdirAll(home, 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(real, "antigravity", "brain", "c"), 0o700))
	// ~/.gemini is a link, as dotfile managers such as GNU Stow make it.
	require.NoError(t, os.Symlink(real, filepath.Join(home, ".gemini")))
	alias := filepath.Join(base, "alias")
	require.NoError(t, os.Symlink(home, alias))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	for _, tc := range []struct {
		name, path string
		want       surface
	}{
		{"desktop", filepath.Join(home, ".gemini", "antigravity", "brain", "c", "t.jsonl"), desktopSurface},
		{"cli", filepath.Join(home, ".gemini", "antigravity-cli", "brain", "c"), cliSurface},
		{"ide", filepath.Join(home, ".gemini", "antigravity-ide", "brain", "c"), ideSurface},
		{"tilde", "~/.gemini/antigravity/brain/c", desktopSurface},
		{"resolved link target", filepath.Join(real, "antigravity", "brain", "c", "t.jsonl"), desktopSurface},
		{"home reached through a link", filepath.Join(alias, ".gemini", "antigravity-cli", "brain", "c"), cliSurface},
		{"not under brain", filepath.Join(home, ".gemini", "antigravity", "config"), ""},
		{"outside the data directory", filepath.Join(base, "antigravity", "brain", "c"), ""},
		{"relative", filepath.Join(".gemini", "antigravity", "brain", "c"), ""},
		{"escapes with dot-dot", filepath.Join(home, ".gemini", "..", "antigravity", "brain", "c"), ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, eventSurface(tc.path))
		})
	}
}
