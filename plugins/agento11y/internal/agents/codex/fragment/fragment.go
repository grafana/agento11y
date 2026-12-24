package fragment

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/codexlog"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
)

const DefaultStaleAge = 24 * time.Hour

type ToolRecord struct {
	MetricsDelivered bool            `json:"metricsDelivered,omitempty"`
	ToolName         string          `json:"toolName"`
	ToolUseID        string          `json:"toolUseId,omitempty"`
	ToolInput        json.RawMessage `json:"toolInput,omitempty"`
	ToolResponse     json.RawMessage `json:"toolResponse,omitempty"`
	Status           string          `json:"status,omitempty"`
	ErrorMessage     string          `json:"errorMessage,omitempty"`
	Cwd              string          `json:"cwd,omitempty"`
	StartedAt        string          `json:"startedAt,omitempty"`
	CompletedAt      string          `json:"completedAt,omitempty"`
	DurationMs       *float64        `json:"durationMs,omitempty"`
}

type Session struct {
	SessionID         string `json:"sessionId"`
	Cwd               string `json:"cwd,omitempty"`
	Source            string `json:"source,omitempty"`
	Model             string `json:"model,omitempty"`
	TranscriptPath    string `json:"transcriptPath,omitempty"`
	ConversationTitle string `json:"conversationTitle,omitempty"`
	StartedAt         string `json:"startedAt,omitempty"`
	LastEventAt       string `json:"lastEventAt,omitempty"`
	// CreatedAt is when this state was created, by whichever hook came first.
	// StartedAt is only set by SessionStart, which a thread whose state was
	// cleaned up or unreadable does not get again before its next turn.
	CreatedAt string `json:"createdAt,omitempty"`
	// A Stop hook can continue the same turn. Preserve its original parent,
	// including an empty one, even if the continuation compacts again.
	LastExportedTurn           string `json:"lastExportedTurn,omitempty"`
	LastTurnCompactionParentID string `json:"lastTurnCompactionParentId,omitempty"`
	// PendingStartSource is the SessionStart source still to be stamped on
	// the session's first exported turn. Only "clear" is kept: Codex starts a
	// new session for /clear, and nothing else in the new session says so.
	// It stays until a second turn is exported, so a Stop hook continuing
	// the first turn exports it with the source again.
	PendingStartSource string `json:"pendingStartSource,omitempty"`
	// Compactions holds what the PostCompact hook reported, by turn id. An
	// entry is dropped once the turn has no compaction left to export.
	Compactions map[string]CompactionHook `json:"compactions,omitempty"`
	// ExportedCompactions are the keys of the compactions already exported,
	// so a later Stop does not send them again, newest last and at most
	// MaxExportedCompactions. The scan offset already keeps a Stop from
	// rereading old compactions; the keys only guard a rescan from the start.
	ExportedCompactions []string `json:"exportedCompactions,omitempty"`
	// LastCompactionLine covers older keys evicted from ExportedCompactions
	// when a moved rollout is scanned from the beginning.
	LastCompactionLine int `json:"lastCompactionLine,omitempty"`
	// CompactionScan is how far Stop has read the rollout for compactions,
	// so the next Stop reads only what was written since.
	CompactionScan *codexlog.CompactionScan `json:"compactionScan,omitempty"`
	// ReadyCompactions were found by a Stop and wait for a flushed export.
	ReadyCompactions     []codexlog.Compaction `json:"readyCompactions,omitempty"`
	DeliveredCompactions map[string]bool       `json:"deliveredCompactions,omitempty"`
}

// MaxExportedCompactions caps Session.ExportedCompactions, as Copilot does.
const MaxExportedCompactions = 256

// CompactionHook is what one PostCompact hook reported for a turn.
type CompactionHook struct {
	// A later Stop can run under a different capture mode.
	OmitSummary bool   `json:"omitSummary,omitempty"`
	Trigger     string `json:"trigger,omitempty"`
	Model       string `json:"model,omitempty"`
}

// MaxTitleLen caps a conversation title in bytes, matching the history importer.
const MaxTitleLen = 100

// Bound redaction work in the blocking userPromptSubmit hook, as Cursor does.
// shortcut: secrets longer than 64 KiB may be split; history redacts the full prompt.
const titleRedactBytes = 64 << 10

// SessionTitle redacts a prompt, collapses whitespace, and cuts its title.
func SessionTitle(prompt string) string {
	head := strings.TrimSpace(prompt)
	if len(head) > titleRedactBytes {
		head = redact.CutTitle(head, titleRedactBytes)
	}
	if head == "" {
		return ""
	}
	redacted := redact.New().Redact(head)
	collapsed := strings.Join(strings.Fields(redacted), " ")
	return redact.RedactTitle(collapsed, MaxTitleLen)
}

type SubagentLink struct {
	ChildSessionID     string `json:"childSessionId"`
	ParentSessionID    string `json:"parentSessionId,omitempty"`
	ParentTurnID       string `json:"parentTurnId,omitempty"`
	ParentGenerationID string `json:"parentGenerationId,omitempty"`
	SpawnCallID        string `json:"spawnCallId,omitempty"`
	AgentRole          string `json:"agentRole,omitempty"`
	AgentNickname      string `json:"agentNickname,omitempty"`
	AgentDepth         int    `json:"agentDepth,omitempty"`
	Source             string `json:"source,omitempty"`
	LastResolvedAt     string `json:"lastResolvedAt,omitempty"`
}

type Fragment struct {
	SessionID            string       `json:"sessionId"`
	TurnID               string       `json:"turnId"`
	Cwd                  string       `json:"cwd,omitempty"`
	Source               string       `json:"source,omitempty"`
	Model                string       `json:"model,omitempty"`
	Prompt               string       `json:"prompt,omitempty"`
	ConversationTitle    string       `json:"conversationTitle,omitempty"`
	TranscriptPath       string       `json:"transcriptPath,omitempty"`
	LastAssistantMessage string       `json:"lastAssistantMessage,omitempty"`
	Tools                []ToolRecord `json:"tools,omitempty"`
	// Pushes is the autotag.KeyPushes value for the branches this turn's
	// shell commands pushed. PostToolUse works it out as each command ends,
	// because metadata_only drops the commands and their output before Stop.
	Pushes         string `json:"pushes,omitempty"`
	StopHookActive bool   `json:"stopHookActive,omitempty"`
	// SessionStartSource is set on the first turn of a session started by
	// /clear; see Session.PendingStartSource.
	SessionStartSource string `json:"sessionStartSource,omitempty"`
	StartedAt          string `json:"startedAt,omitempty"`
	CompletedAt        string `json:"completedAt,omitempty"`
	LastEventAt        string `json:"lastEventAt,omitempty"`
	// PendingRetry is set when a Stop attempt completed the read-side work
	// (mapping, etc.) but failed to export via agento11y. The next Stop event for
	// the same session sweeps these and tries again so a transient ingest
	// hiccup doesn't silently lose a turn after the 24h cleanup.
	PendingRetry  bool   `json:"pendingRetry,omitempty"`
	RetryParentID string `json:"retryParentId,omitempty"`
	// The rollout may be unavailable when the hook retries the export.
	RetryUsage agento11y.TokenUsage `json:"retryUsage,omitzero"`
}

func Touch(f *Fragment, ts string) {
	if ts == "" {
		return
	}
	if f.StartedAt == "" {
		f.StartedAt = ts
	}
	f.LastEventAt = ts
}

func TouchSession(s *Session, ts string) {
	if ts == "" {
		return
	}
	if s.StartedAt == "" {
		s.StartedAt = ts
	}
	s.LastEventAt = ts
}

func LoadSessionTolerant(sessionID string, logger *log.Logger) *Session {
	path := SessionFilePath(sessionID)
	s, corrupt, err := fragmentstore.ReadJSON[Session](path)
	if err != nil {
		fragmentstore.LogLoadErr(logger, "session ", path, corrupt, err)
		return nil
	}
	if s == nil {
		return nil
	}
	s.SessionID = sessionID
	return s
}

func SaveSession(s *Session) error {
	return fragmentstore.WriteJSON(SessionFilePath(s.SessionID), s)
}

func UpdateSession(sessionID string, logger *log.Logger, mutate func(s *Session) bool) error {
	return fragmentstore.WithFileLock(SessionFilePath(sessionID), func() error {
		s := LoadSessionTolerant(sessionID, logger)
		if s == nil {
			s = &Session{SessionID: sessionID, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
		}
		if !mutate(s) {
			return nil
		}
		s.SessionID = sessionID
		return SaveSession(s)
	})
}

func LoadSubagentLinkTolerant(childSessionID string, logger *log.Logger) *SubagentLink {
	path := SubagentLinkFilePath(childSessionID)
	link, corrupt, err := fragmentstore.ReadJSON[SubagentLink](path)
	if err != nil {
		fragmentstore.LogLoadErr(logger, "subagent link ", path, corrupt, err)
		return nil
	}
	if link == nil {
		return nil
	}
	link.ChildSessionID = childSessionID
	return link
}

func SaveSubagentLink(link *SubagentLink) error {
	return fragmentstore.WriteJSON(SubagentLinkFilePath(link.ChildSessionID), link)
}

func UpdateSubagentLink(childSessionID string, logger *log.Logger, mutate func(link *SubagentLink) bool) error {
	return fragmentstore.WithFileLock(SubagentLinkFilePath(childSessionID), func() error {
		link := LoadSubagentLinkTolerant(childSessionID, logger)
		if link == nil {
			link = &SubagentLink{ChildSessionID: childSessionID}
		}
		if !mutate(link) {
			return nil
		}
		link.ChildSessionID = childSessionID
		return SaveSubagentLink(link)
	})
}

func DeleteSubagentLink(childSessionID string) error {
	return fragmentstore.WithFileLock(SubagentLinkFilePath(childSessionID), func() error {
		err := os.Remove(SubagentLinkFilePath(childSessionID))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}

func LoadTolerant(sessionID, turnID string, logger *log.Logger) *Fragment {
	path := FragmentFilePath(sessionID, turnID)
	f, corrupt, err := fragmentstore.ReadJSON[Fragment](path)
	if err != nil {
		fragmentstore.LogLoadErr(logger, "", path, corrupt, err)
		return nil
	}
	if f == nil {
		return nil
	}
	f.SessionID = sessionID
	f.TurnID = turnID
	return f
}

func Save(f *Fragment) error {
	return fragmentstore.WriteJSON(FragmentFilePath(f.SessionID, f.TurnID), f)
}

func Delete(sessionID, turnID string) error {
	return fragmentstore.WithFileLock(FragmentFilePath(sessionID, turnID), func() error {
		err := os.Remove(FragmentFilePath(sessionID, turnID))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}

func Update(sessionID, turnID string, logger *log.Logger, mutate func(f *Fragment) bool) error {
	return fragmentstore.WithFileLock(FragmentFilePath(sessionID, turnID), func() error {
		f := LoadTolerant(sessionID, turnID, logger)
		if f == nil {
			f = &Fragment{SessionID: sessionID, TurnID: turnID}
		}
		if !mutate(f) {
			return nil
		}
		f.SessionID = sessionID
		f.TurnID = turnID
		return Save(f)
	})
}

func UpdateExisting(sessionID, turnID string, logger *log.Logger, mutate func(*Fragment) bool) error {
	return fragmentstore.WithFileLock(FragmentFilePath(sessionID, turnID), func() error {
		f := LoadTolerant(sessionID, turnID, logger)
		if f == nil || !mutate(f) {
			return nil
		}
		return Save(f)
	})
}

func MarkToolsDelivered(snapshot *Fragment, tools []int, logger *log.Logger) error {
	return UpdateExisting(snapshot.SessionID, snapshot.TurnID, logger, func(f *Fragment) bool {
		if !f.PendingRetry {
			return false
		}
		// PostToolUse only appends. Tool IDs alone need not be unique or present.
		for _, i := range tools {
			if i < len(f.Tools) && f.Tools[i].ToolUseID == snapshot.Tools[i].ToolUseID && f.Tools[i].ToolName == snapshot.Tools[i].ToolName {
				f.Tools[i].MetricsDelivered = true
			}
		}
		return true
	})
}

func MarkCompactionsDelivered(sessionID string, keys map[string]bool, logger *log.Logger) error {
	return UpdateSession(sessionID, logger, func(s *Session) bool {
		changed := false
		for _, c := range s.ReadyCompactions {
			key := c.Key()
			if keys[key] && !s.DeliveredCompactions[key] {
				if s.DeliveredCompactions == nil {
					s.DeliveredCompactions = map[string]bool{}
				}
				s.DeliveredCompactions[key] = true
				changed = true
			}
		}
		return changed
	})
}

// ListTurnFiles returns the absolute paths of every turn fragment JSON on
// disk for a session. Lock files and non-JSON entries are skipped. Returns
// an empty slice if the session has no turns dir or it can't be read.
func ListTurnFiles(sessionID string, logger *log.Logger) []string {
	dir := TurnsDir(sessionID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && logger != nil {
			logger.Printf("fragment: list turns %s: %v", dir, err)
		}
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		out = append(out, filepath.Join(dir, e.Name()))
	}
	return out
}

// LoadFile reads a fragment from an explicit file path. Used by the retry
// sweep which enumerates the turns directory directly.
func LoadFile(path string, logger *log.Logger) *Fragment {
	f, corrupt, err := fragmentstore.ReadJSON[Fragment](path)
	if err != nil {
		fragmentstore.LogLoadErr(logger, "", path, corrupt, err)
		return nil
	}
	return f
}

// DeleteFile removes a fragment file by absolute path.
func DeleteFile(path string) error {
	return fragmentstore.WithFileLock(path, func() error {
		err := os.Remove(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}

func CleanupStale(maxAge time.Duration, now time.Time, logger *log.Logger) {
	CleanupStaleExcept(maxAge, now, logger, "", "")
}

func CleanupStaleExcept(maxAge time.Duration, now time.Time, logger *log.Logger, sessionID, turnID string) {
	if maxAge <= 0 {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	root := StateRoot()
	cutoff := now.Add(-maxAge)
	turnSkipPath := ""
	if sessionID != "" && turnID != "" {
		turnSkipPath = FragmentFilePath(sessionID, turnID)
	}
	sessionSkipPath := ""
	if sessionID != "" {
		sessionSkipPath = SessionFilePath(sessionID)
	}
	if err := fragmentstore.CleanupStaleDir(filepath.Join(root, "turns"), cutoff, logger, turnSkipPath); err != nil && logger != nil {
		logger.Printf("fragment: cleanup turns: %v", err)
	}
	if err := fragmentstore.CleanupStaleDir(filepath.Join(root, "sessions"), cutoff, logger, sessionSkipPath); err != nil && logger != nil {
		logger.Printf("fragment: cleanup sessions: %v", err)
	}
	subagentSkipPath := ""
	if sessionID != "" {
		subagentSkipPath = SubagentLinkFilePath(sessionID)
	}
	if err := fragmentstore.CleanupStaleDir(filepath.Join(root, "subagents"), cutoff, logger, subagentSkipPath); err != nil && logger != nil {
		logger.Printf("fragment: cleanup subagents: %v", err)
	}
}
