package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/filelock"
	"github.com/grafana/agento11y/plugins/agento11y/internal/xdg"
)

// Session holds the persisted state for a single session.
type Session struct {
	Tools  ToolState `json:"tools,omitzero"`
	Offset int64     `json:"offset"`
	// Title is the first prompt the user typed, the fallback when Claude Code
	// has written no title of its own.
	Title string `json:"title,omitempty"`
	// AITitle and CustomTitle are the newest titles Claude Code wrote for the
	// session: the one it generates, and the name the user gave it.
	AITitle     string `json:"ai_title,omitempty"`
	CustomTitle string `json:"custom_title,omitempty"`
	// Model is captured from SessionStart so tool hooks can include model context
	// when calling agento11y guards (PreToolUse events do not include model fields).
	Model string `json:"model,omitempty"`
	// SubagentOffsets is the byte offset already exported from each sibling
	// subagent transcript, keyed by [subagent.FileKey]. Background agents keep
	// writing after the first tool_result, so a later Stop must resume here
	// instead of treating the file as done.
	SubagentOffsets map[string]int64 `json:"subagent_offsets,omitempty"`
	// SubagentParents and SubagentNames remember the spawning generation and
	// agent suffix for a child run across hook invocations, so a nested
	// subagent whose parent turn was exported earlier still links correctly.
	SubagentParents map[string]string `json:"subagent_parents,omitempty"`
	SubagentNames   map[string]string `json:"subagent_names,omitempty"`
	// MetricsRecorded keys the generations and tool executions whose metrics
	// an earlier hook delivered before its export failed. That hook kept its
	// offset, so the next one sends them again, without metrics. Cleared once
	// an export succeeds.
	MetricsRecorded []string `json:"metrics_recorded,omitempty"`
	// LastGenerationID and LastModel describe the newest main-thread turn
	// exported, so a compaction that opens the next read can name the turn it
	// followed and the model that summarised it.
	LastGenerationID string `json:"last_generation_id,omitempty"`
	LastModel        string `json:"last_model,omitempty"`
	LastAgentName    string `json:"last_agent_name,omitempty"`
	// Compaction progress can run ahead of Offset on SessionEnd.
	Compaction          CompactionProgress            `json:"compaction,omitzero"`
	SubagentCompactions map[string]CompactionProgress `json:"subagent_compactions,omitempty"`
	// ExportedCompactions lists the generation ids of compactions already
	// exported, from the session transcript and its subagents. A
	// compaction after the last turn is exported at SessionEnd without moving
	// the offset past it, so a resumed session reads it again.
	ExportedCompactions []string `json:"exported_compactions,omitempty"`
	// SubagentLastGenerations and SubagentLastModels are LastGenerationID and
	// LastModel per subagent transcript, keyed like SubagentOffsets, so a
	// compaction inside a subagent links to that subagent's turn before it.
	SubagentLastGenerations map[string]string `json:"subagent_last_generations,omitempty"`
	SubagentLastModels      map[string]string `json:"subagent_last_models,omitempty"`
	SubagentLastAgents      map[string]string `json:"subagent_last_agents,omitempty"`
	// StartSource is the SessionStart source when it says how the session came
	// to be ("clear"), and PreviousSessionID the session the user cleared,
	// when the hook could tell. StartSourceExported is set once a generation
	// carried them, so only the session's first one does.
	StartSource         string `json:"start_source,omitempty"`
	PreviousSessionID   string `json:"previous_session_id,omitempty"`
	StartSourceExported bool   `json:"start_source_exported,omitempty"`
}

// CompactionProgress survives eviction from the shared recent-ID list.
type CompactionProgress struct {
	End     int64 `json:"end"`
	Pending bool  `json:"pending,omitempty"`
}

func dir() string {
	return filepath.Join(xdg.AppStateRoot(), "claude-code")
}

// SanitizeSessionID delegates to xdg.SafeComponent so session-ID-derived
// filenames are scrubbed and hash-suffixed consistently across agents.
func SanitizeSessionID(id string) string {
	return xdg.SafeComponent(id)
}

func path(sessionID string) string {
	return filepath.Join(dir(), SanitizeSessionID(sessionID)+".state")
}

// Load reads the persisted state for a session.
// Returns zero-value Session if the file doesn't exist or is corrupt.
func Load(sessionID string) Session {
	data, err := os.ReadFile(path(sessionID))
	if err != nil {
		return Session{}
	}

	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		fmt.Fprintln(os.Stderr, "agento11y: corrupt state file, resetting:", err)
		return Session{}
	}

	return s
}

// Save atomically writes session state to disk.
func Save(sessionID string, s Session) error {
	d := dir()
	if err := os.MkdirAll(d, 0o755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}

	tmp := path(sessionID) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write temp state: %w", err)
	}

	if err := os.Rename(tmp, path(sessionID)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename state: %w", err)
	}

	return nil
}

// clearLinkWindow bounds how long a /clear marker stays valid. Claude Code
// runs the old session's SessionEnd and the new session's SessionStart back to
// back, so anything older belongs to another clear.
const clearLinkWindow = 10 * time.Second

type clearMarker struct {
	SessionID string    `json:"session_id"`
	At        time.Time `json:"at"`
}

func clearMarkerPath(projectDir string) string {
	return filepath.Join(dir(), "clear-"+xdg.SafeComponent(projectDir)+".json")
}

// clearLockWait bounds how long a hook waits for another hook that holds the
// marker lock. The lock is held only to read, write or remove one small file.
const clearLockWait = 2 * time.Second

// lockClearMarker takes the lock that serialises the marker for projectDir.
// Writing, claiming and removing the marker all happen under it: renaming one
// file from several processes at once is not a safe claim on Windows, where
// every rename can fail while another process holds the file open.
func lockClearMarker(projectDir string) (*filelock.Lock, error) {
	ctx, cancel := context.WithTimeout(context.Background(), clearLockWait)
	defer cancel()
	return filelock.AcquireContext(ctx, clearMarkerPath(projectDir)+".lock")
}

// NoteCleared records that sessionID ended with /clear. projectDir is the
// directory of its transcript, which the session that replaces it shares.
func NoteCleared(projectDir, sessionID string, at time.Time) error {
	if projectDir == "" || sessionID == "" {
		return nil
	}
	if err := os.MkdirAll(dir(), 0o755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	data, err := json.Marshal(clearMarker{SessionID: sessionID, At: at})
	if err != nil {
		return err
	}
	lock, err := lockClearMarker(projectDir)
	if err != nil {
		return fmt.Errorf("lock clear marker: %w", err)
	}
	defer lock.Release()
	return os.WriteFile(clearMarkerPath(projectDir), data, 0o600)
}

// TakeCleared returns the session that a /clear in projectDir ended within
// the link window, and removes the marker so one clear links one session. It
// returns "" when there is none, it is too old, or it names sessionID itself.
// Two sessions clearing in the same project within the window can still
// cross, which is why the result is metadata and never a parent edge.
func TakeCleared(projectDir, sessionID string, now time.Time) string {
	if projectDir == "" {
		return ""
	}
	p := clearMarkerPath(projectDir)
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		// The common SessionStart: no /clear happened, so skip the lock.
		return ""
	}
	// Read and remove under the lock, so sessions starting at once cannot
	// both take the same clear.
	lock, err := lockClearMarker(projectDir)
	if err != nil {
		return ""
	}
	defer lock.Release()
	data, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	if err := os.Remove(p); err != nil {
		return ""
	}
	var m clearMarker
	if json.Unmarshal(data, &m) != nil || m.SessionID == "" || m.SessionID == sessionID {
		return ""
	}
	if age := now.Sub(m.At); age < 0 || age > clearLinkWindow {
		return ""
	}
	return m.SessionID
}
