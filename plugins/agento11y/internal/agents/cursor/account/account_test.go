package account

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/chatstore"
)

// writeStore writes a global state store with the given ItemTable rows, in the
// app's schema.
func writeStore(t *testing.T, rows map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.vscdb")
	db, err := sql.Open("sqlite", chatstore.URI(path))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	for key, value := range rows {
		if _, err := db.Exec(`INSERT INTO ItemTable (key, value) VALUES (?, ?)`, key, value); err != nil {
			t.Fatalf("insert %s: %v", key, err)
		}
	}
	return path
}

func TestEmailFromStore(t *testing.T) {
	tests := []struct {
		name string
		path func(t *testing.T) string
		want string
	}{
		{
			name: "signed-in account",
			path: func(t *testing.T) string {
				return writeStore(t, map[string]string{
					"cursorAuth/cachedEmail":          " seat@example.com ",
					"cursorAuth/stripeMembershipType": "enterprise",
				})
			},
			want: "seat@example.com",
		},
		{
			name: "signed out",
			path: func(t *testing.T) string {
				return writeStore(t, map[string]string{"cursorAuth/stripeMembershipType": "free"})
			},
		},
		{
			name: "no store",
			path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "state.vscdb") },
		},
		{
			name: "not a state store",
			path: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "state.vscdb")
				db, err := sql.Open("sqlite", chatstore.URI(path))
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				defer func() { _ = db.Close() }()
				if _, err := db.Exec(`CREATE TABLE other (key TEXT)`); err != nil {
					t.Fatalf("create: %v", err)
				}
				return path
			},
		},
		{
			name: "no path",
			path: func(*testing.T) string { return "" },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := emailFromStore(tc.path(t)); got != tc.want {
				t.Errorf("emailFromStore() = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestStatePathUnderConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("AppData", filepath.Join(home, "AppData", "Roaming"))
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("UserConfigDir: %v", err)
	}
	want := filepath.Join(dir, "Cursor", "User", "globalStorage", "state.vscdb")
	if got := StatePath(); got != want {
		t.Errorf("StatePath() = %q; want %q", got, want)
	}
}
