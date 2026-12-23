package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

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
	// StartSource records "clear" from SessionStart. StartSourceExported
	// ensures only the session's first generation carries it.
	StartSource         string `json:"start_source,omitempty"`
	StartSourceExported bool   `json:"start_source_exported,omitempty"`
}

// CompactionProgress survives eviction from the shared recent-ID list.
type CompactionProgress struct {
	End     int64 `json:"end"`
	Pending bool  `json:"pending,omitempty"`
}

// Store scopes session checkpoints to one agent's state directory. The zero
// value keeps the claude-code layout; adapters sharing this pipeline (qoder)
// pass their own name so checkpoints never cross between hosts.
type Store struct{ DirName string }

func (s Store) dir() string {
	name := s.DirName
	if name == "" {
		name = "claude-code"
	}
	return filepath.Join(xdg.AppStateRoot(), name)
}

// SanitizeSessionID delegates to xdg.SafeComponent so session-ID-derived
// filenames are scrubbed and hash-suffixed consistently across agents.
func SanitizeSessionID(id string) string {
	return xdg.SafeComponent(id)
}

func (s Store) path(sessionID string) string {
	return filepath.Join(s.dir(), SanitizeSessionID(sessionID)+".state")
}

func dir() string {
	return Store{}.dir()
}

func path(sessionID string) string {
	return Store{}.path(sessionID)
}

// Load reads the persisted state for a session.
// Returns zero-value Session if the file doesn't exist or is corrupt.
func Load(sessionID string) Session {
	return Store{}.Load(sessionID)
}

// Save atomically writes session state to disk.
func Save(sessionID string, s Session) error {
	return Store{}.Save(sessionID, s)
}

func (s Store) Load(sessionID string) Session {
	data, err := os.ReadFile(s.path(sessionID))
	if err != nil {
		return Session{}
	}

	var sess Session
	if err := json.Unmarshal(data, &sess); err != nil {
		fmt.Fprintln(os.Stderr, "agento11y: corrupt state file, resetting:", err)
		return Session{}
	}

	return sess
}

func (s Store) Save(sessionID string, sess Session) error {
	d := s.dir()
	if err := os.MkdirAll(d, 0o755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	data, err := json.Marshal(sess)
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}

	tmp := s.path(sessionID) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write temp state: %w", err)
	}

	if err := os.Rename(tmp, s.path(sessionID)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename state: %w", err)
	}

	return nil
}
