package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/chatstore"
)

// Grok Build keeps each session in a SQLite store at
// ~/.grok/agent-host-daemon/sessions/<uuid>/session.sqlite, beside the
// projects directory its transcripts live in. Transcripts record no model, but
// the store keeps one on every assistant message, as
// content[].providerOptions.cursor.modelName. Sessions Grok Build migrated
// from Cursor were given a store too, so a transcript still read from
// ~/.cursor finds its model there as well.
//
// Grok Build publishes no schema for the store. The shapes below were
// recovered from current builds: a cursorDiskKV table of content-addressed
// JSON message blobs, written with ON CONFLICT REPLACE, so rowid order is the
// order they were last written in.

const (
	grokDaemonDir       = ".grok/agent-host-daemon"
	grokSessionsDir     = "sessions"
	grokSessionStore    = "session.sqlite"
	grokModelNameMarker = `"modelName"`
	grokSystemMarker    = `"systemPromptFingerprint"`
	// grokModelScanLimit bounds how many of the newest model-bearing blobs are
	// decoded before giving up on a store that names no model.
	grokModelScanLimit = 32
)

// grokSessionStorePath is the Grok Build session store for a transcript, or ""
// when the transcript is under neither projects directory.
func grokSessionStorePath(transcriptPath, sessionID string) string {
	if sessionID == "" {
		return ""
	}
	slash := filepath.ToSlash(transcriptPath)
	for _, marker := range []string{grokProjectsMarker, cursorProjectsMarker} {
		if home, _, ok := strings.Cut(slash, marker); ok {
			return filepath.Join(filepath.FromSlash(home), filepath.FromSlash(grokDaemonDir), grokSessionsDir, sessionID, grokSessionStore)
		}
	}
	return ""
}

// grokSessionModel returns the model of the session's newest assistant message
// that names one, else the model its newest system prompt was built for, else
// "". The model is the session's, not each turn's, as the Cursor store's
// lastUsedModel was. A store that is missing or unreadable names no model: the
// transcript still imports, marked MissingModel.
func grokSessionModel(ctx context.Context, path string) string {
	if path == "" {
		return ""
	}
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	// mode=ro needs the WAL index and creates it when it is missing, which a
	// read-only home or a sandbox refuses. immutable=1 opens without it but
	// ignores the WAL, so it is only the fallback; see [chatstore.Open].
	for _, params := range []string{"?mode=ro", "?mode=ro&immutable=1"} {
		model, err := readGrokSessionModel(ctx, chatstore.URI(path)+params)
		if err == nil {
			return model
		}
	}
	return ""
}

func readGrokSessionModel(ctx context.Context, uri string) (string, error) {
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return "", err
	}
	defer db.Close()
	model, err := scanGrokBlobs(ctx, db, grokModelNameMarker, grokAssistantModel)
	if err != nil || model != "" {
		return model, err
	}
	return scanGrokBlobs(ctx, db, grokSystemMarker, grokSystemPromptModel)
}

// scanGrokBlobs decodes the newest blobs holding marker, newest first, and
// returns the first model pick finds.
func scanGrokBlobs(ctx context.Context, db *sql.DB, marker string, pick func(grokMessage) string) (string, error) {
	rows, err := db.QueryContext(ctx,
		`select value from cursorDiskKV where instr(cast(value as text), ?) > 0 order by rowid desc limit ?`,
		marker, grokModelScanLimit)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return "", err
		}
		var msg grokMessage
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		if model := pick(msg); model != "" {
			return model, nil
		}
	}
	return "", rows.Err()
}

type grokMessage struct {
	Role            string              `json:"role"`
	Content         json.RawMessage     `json:"content"`
	ProviderOptions grokProviderOptions `json:"providerOptions"`
}

type grokProviderOptions struct {
	Cursor struct {
		ModelName               string `json:"modelName"`
		SystemPromptFingerprint struct {
			Model string `json:"model"`
		} `json:"systemPromptFingerprint"`
	} `json:"cursor"`
}

// grokAssistantModel is the model on the last content part of an assistant
// message that names one. A system message's content is a string, which
// decodes to no parts.
func grokAssistantModel(msg grokMessage) string {
	if msg.Role != "assistant" {
		return ""
	}
	var parts []struct {
		ProviderOptions grokProviderOptions `json:"providerOptions"`
	}
	if json.Unmarshal(msg.Content, &parts) != nil {
		return ""
	}
	for _, part := range slices.Backward(parts) {
		if model := strings.TrimSpace(part.ProviderOptions.Cursor.ModelName); model != "" {
			return model
		}
	}
	return ""
}

func grokSystemPromptModel(msg grokMessage) string {
	if msg.Role != "system" {
		return ""
	}
	return strings.TrimSpace(msg.ProviderOptions.Cursor.SystemPromptFingerprint.Model)
}
