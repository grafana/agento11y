// Package account reads the email of the account signed in to the Grok Build
// app.
//
// Headless sessions, which the app's agent host runs for the CLI and for
// clients such as T3 Code, send hook payloads with an empty user_email. The
// agent host signs in with the app's account, an enterprise seat included, and
// the app caches that account's email in its global state store, so the email
// there names the user those sessions belong to.
//
// Any failure resolves to "": telemetry is best-effort, and hooks must not
// write to stderr.
package account

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/chatstore"

	// The pure-Go driver, as chatstore uses: the release binary builds with
	// CGO_ENABLED=0.
	_ "modernc.org/sqlite"
)

// emailKey is the ItemTable row holding the signed-in account's email.
const emailKey = "cursorAuth/cachedEmail"

// readTimeout bounds the lookup. The app writes the store while it runs, and a
// hook must not wait on its lock.
const readTimeout = 500 * time.Millisecond

// Email returns the email of the account signed in to the Grok Build app, or
// "" when the app is not installed, nobody is signed in, or the store cannot be
// read.
func Email() string {
	return emailFromStore(StatePath())
}

// StatePath is the app's global state store: Cursor/User/globalStorage under
// the OS config directory. The app kept its Cursor data directory through the
// rename.
func StatePath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "Cursor", "User", "globalStorage", "state.vscdb")
}

func emailFromStore(path string) string {
	if path == "" {
		return ""
	}
	// A missing store is the common case on machines without the app; skip the
	// driver for it.
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	db, err := sql.Open("sqlite", chatstore.URI(path)+"?mode=ro&_pragma=busy_timeout(200)")
	if err != nil {
		return ""
	}
	defer func() { _ = db.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
	defer cancel()
	var email string
	if err := db.QueryRowContext(ctx, `select value from ItemTable where key = ?`, emailKey).Scan(&email); err != nil {
		return ""
	}
	return strings.TrimSpace(email)
}
