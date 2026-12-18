// Package fragment is the on-disk per-generation accumulator. Each Cursor
// hook invocation is a fresh process, so per-turn state is kept on disk
// between events.
//
// We don't lock the fragment file. Cursor's hook runtime appears to dispatch
// events serially per conversation/generation in practice (the official
// shell-script examples and ecosystem plugins use plain `>> file` appends
// without coordination). If that assumption ever breaks, the failure mode is
// a lost append on a streaming chunk or a tool record — recoverable for
// telemetry, not correctness-critical.
package fragment

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
)

// ToolRecord captures one tool invocation observed via postToolUse(Failure).
//
// ToolInput and ToolOutput are stored only when the active content-capture
// mode is `full` — otherwise the hook handler drops them before the fragment
// is saved, so we never persist bytes we don't intend to export.
type ToolRecord struct {
	ToolName     string          `json:"toolName"`
	ToolUseID    string          `json:"toolUseId,omitempty"`
	ToolInput    json.RawMessage `json:"toolInput,omitempty"`
	ToolOutput   json.RawMessage `json:"toolOutput,omitempty"`
	DurationMs   *float64        `json:"durationMs,omitempty"`
	Cwd          string          `json:"cwd,omitempty"`
	Status       string          `json:"status,omitempty"`
	CompletedAt  string          `json:"completedAt,omitempty"`
	ErrorMessage string          `json:"errorMessage,omitempty"`
}

// AssistantSegment is one chunk of assistant response text, in arrival order.
type AssistantSegment struct {
	Text      string `json:"text"`
	Timestamp string `json:"timestamp,omitempty"`
}

// ThinkingSegment is one completed thinking block from afterAgentThought, in
// arrival order. It is stored only in the content modes that keep assistant
// text.
type ThinkingSegment struct {
	Text      string `json:"text"`
	Timestamp string `json:"timestamp,omitempty"`
}

// TokenCounts are observed in afterAgentResponse and stop. Stop's counts
// reflect the full turn (including cache + tool rounds) and overwrite any
// earlier afterAgentResponse counts.
type TokenCounts struct {
	InputTokens      *int64 `json:"inputTokens,omitempty"`
	OutputTokens     *int64 `json:"outputTokens,omitempty"`
	CacheReadTokens  *int64 `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens *int64 `json:"cacheWriteTokens,omitempty"`
}

// Fragment is the per-generation accumulator written to disk.
type Fragment struct {
	ConversationID  string             `json:"conversationId"`
	GenerationID    string             `json:"generationId"`
	Assistant       []AssistantSegment `json:"assistant,omitempty"`
	Tools           []ToolRecord       `json:"tools,omitempty"`
	UserPrompt      string             `json:"userPrompt,omitempty"`
	TokenUsage      *TokenCounts       `json:"tokenUsage,omitempty"`
	ThinkingPresent bool               `json:"thinkingPresent,omitempty"`
	Thinking        []ThinkingSegment  `json:"thinking,omitempty"`
	StartedAt       string             `json:"startedAt,omitempty"`
	LastEventAt     string             `json:"lastEventAt,omitempty"`
	Model           string             `json:"model,omitempty"`
	Provider        string             `json:"provider,omitempty"`
	// Pushes is the autotag.KeyPushes value for the branches this turn's
	// Shell calls pushed. postToolUse works it out as each call ends, because
	// tool input and output are kept only in full mode.
	Pushes string `json:"pushes,omitempty"`

	// PendingStop is set by handleStop before it tries to emit. If emission
	// fails the fragment stays on disk with this set so sessionEnd can replay
	// with the original status instead of "aborted". Absent → stop never ran.
	PendingStop *PendingStop `json:"pendingStop,omitempty"`
	// ParentGenerationIDs is the compaction this turn follows. Stop decides
	// it and stores it here before it exports, so a turn the sessionEnd sweep
	// exports after a failed stop keeps the same edge.
	ParentGenerationIDs []string `json:"parentGenerationIds,omitempty"`
	// MetricsRecorded is set when a hook delivered this generation's metrics
	// but failed to export the generation. The sessionEnd retry then sends it
	// without metrics, so the turn is counted once.
	MetricsRecorded bool `json:"metricsRecorded,omitempty"`
}

// PendingStop pairs the stop event's status and error so they always move
// together. The empty Status string encodes "stop was seen but status was
// unspecified" (distinct from a nil PendingStop, which means stop never ran).
type PendingStop struct {
	Status string          `json:"status"`
	Error  json.RawMessage `json:"error,omitempty"`
}

// Session captures the metadata recorded at sessionStart time.
type Session struct {
	ConversationID    string   `json:"conversationId"`
	WorkspaceRoots    []string `json:"workspaceRoots,omitempty"`
	UserEmail         string   `json:"userEmail,omitempty"`
	CursorVersion     string   `json:"cursorVersion,omitempty"`
	IsBackgroundAgent bool     `json:"isBackgroundAgent,omitempty"`
	ConversationTitle string   `json:"conversationTitle,omitempty"`
	StartedAt         string   `json:"startedAt,omitempty"`

	// LastGenerationID, LastModel and LastProvider describe the last finished
	// turn: one stop exported or saved for the sessionEnd retry, or one the
	// sweep exports. preCompact cannot tell whether its own generation_id has
	// finished yet, so the compaction takes its parent from here, and its
	// model too when the payload names none.
	LastGenerationID string `json:"lastGenerationId,omitempty"`
	LastModel        string `json:"lastModel,omitempty"`
	LastProvider     string `json:"lastProvider,omitempty"`
	// LastTurnAt is that turn's last event time. A turn the sessionEnd sweep
	// exports late must not replace a newer turn stop already finished.
	LastTurnAt string `json:"lastTurnAt,omitempty"`
	// PendingCompaction is the compaction preCompact exported that no turn
	// has claimed yet. The next turn to reach stop claims it as its parent,
	// so the graph reads turn, compaction, turn. A second compaction before
	// that takes the first as its parent and replaces it here, so the chain
	// reads turn, compaction, compaction, turn.
	PendingCompaction *PendingCompaction `json:"pendingCompaction,omitempty"`
	// HandledCompactions are the latest compactions preCompact saved, oldest
	// first. A preCompact Cursor delivers again for one of them is already
	// exported or waits for the sweep, so it is skipped: exporting it again
	// would count it twice, and a parent worked out from the session as it is
	// now could change its edge or let a turn claim it a second time.
	HandledCompactions []string `json:"handledCompactions,omitempty"`
	// CompactionClaims are the latest compactions turns claimed, oldest
	// first. A claim moves the compaction here from PendingCompaction in one
	// session write, so no second turn can claim it, and a turn whose
	// fragment save failed finds its parent here when it is retried.
	CompactionClaims []CompactionClaim `json:"compactionClaims,omitempty"`
	// OpenGenerationID is the turn beforeSubmitPrompt opened and stop has not
	// closed yet. Grok Build sends tool hooks with the conversation ID as their
	// generation_id; see hook.Normalize.
	OpenGenerationID string `json:"openGenerationId,omitempty"`
}

// PendingCompaction is a compaction no turn has claimed yet, and what decides
// which turn may claim it.
type PendingCompaction struct {
	ID string `json:"id"`
	// RootTurnID is the turn the chain of unclaimed compactions follows. That
	// turn never claims it, which would close a cycle.
	RootTurnID string `json:"rootTurnId,omitempty"`
	// OpenTurnID is the turn in progress when it happened, if any. Only that
	// turn or one that did not start before At may claim it.
	OpenTurnID string `json:"openTurnId,omitempty"`
	// At is the preCompact event time.
	At string `json:"at,omitempty"`
}

// CompactionClaim is one turn's claim on the compaction it follows.
type CompactionClaim struct {
	TurnID       string `json:"turnId"`
	CompactionID string `json:"compactionId"`
}

// MaxCompactionClaims caps Session.CompactionClaims. A claim matters only
// until its turn is exported, by stop or by the next sessionEnd.
const MaxCompactionClaims = 64

// ClaimedCompaction returns the compaction turnID claimed, or "".
func (s *Session) ClaimedCompaction(turnID string) string {
	if s == nil {
		return ""
	}
	for _, c := range s.CompactionClaims {
		if c.TurnID == turnID {
			return c.CompactionID
		}
	}
	return ""
}

// MaxHandledCompactions caps Session.HandledCompactions. Cursor delivers a
// preCompact again soon, if at all, and an id is about 32 bytes, so the cap
// covers far more compactions than a conversation has in practice for under
// 10 KB of session.
const MaxHandledCompactions = 256

// HandledCompaction reports whether preCompact already saved compaction id.
func (s *Session) HandledCompaction(id string) bool {
	return s != nil && slices.Contains(s.HandledCompactions, id)
}

// MaxSessionTitleLen caps a conversation title in bytes.
const MaxSessionTitleLen = 100

// SessionTitle is the title a session takes from its first typed prompt: the
// prompt with secrets redacted, cut to MaxSessionTitleLen bytes on a rune
// boundary, and trimmed. Redaction runs before the cut, because a secret the
// cut splits no longer matches its pattern and its first part would be
// exported. Live capture stamps it at beforeSubmitPrompt. The history importer
// redacts tier 2 too before the same cut, as its Sanitizer does, so its title
// comes through here unchanged when the mapper titles each turn.
func SessionTitle(prompt string) string {
	head := strings.TrimSpace(prompt)
	if len(head) > titleRedactBytes {
		head = redact.CutTitle(head, titleRedactBytes)
	}
	title := redact.New().Title(head)
	return strings.TrimSpace(redact.CutTitle(title, MaxSessionTitleLen))
}

// titleRedactBytes bounds how much of a prompt SessionTitle redacts. Cursor
// holds the prompt until beforeSubmitPrompt returns, which also holds the
// session lock, and redaction costs about a third of a second per MB. A secret
// that starts in the title and ends past the bound, such as a private key over
// 64 KiB, keeps its start in a live title. The history importer, which no one
// waits on, redacts the whole prompt.
const titleRedactBytes = 64 << 10

// Touch keeps the per-hook timestamps in sync. First arrival wins for
// StartedAt; last arrival wins for LastEventAt.
func Touch(f *Fragment, ts string) {
	if ts == "" {
		return
	}
	if f.StartedAt == "" {
		f.StartedAt = ts
	}
	f.LastEventAt = ts
}

// LoadTolerant reads the fragment from disk. Missing files return nil; corrupt
// JSON is logged and treated as missing. The corrupt file stays on disk so
// sessionEnd can quarantine it rather than the data being silently destroyed.
func LoadTolerant(conversationID, generationID string, logger *log.Logger) *Fragment {
	path := FragmentFilePath(conversationID, generationID)
	f, corrupt, err := fragmentstore.ReadJSON[Fragment](path)
	if err != nil {
		fragmentstore.LogLoadErr(logger, "", path, corrupt, err)
		return nil
	}
	if f == nil {
		return nil
	}
	// Reassert IDs from the path in case the on-disk file was tampered with.
	f.ConversationID = conversationID
	f.GenerationID = generationID
	return f
}

// Save writes the fragment atomically. Mode 0600 — fragments may carry
// prompts and tool I/O between hook invocations.
func Save(f *Fragment) error {
	return fragmentstore.WriteJSON(FragmentFilePath(f.ConversationID, f.GenerationID), f)
}

// Delete removes the fragment file. ENOENT is not an error.
func Delete(conversationID, generationID string) error {
	err := os.Remove(FragmentFilePath(conversationID, generationID))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Quarantine renames a corrupt fragment to `<path>.corrupt-<pid>` so the data
// isn't silently destroyed during sessionEnd's sweep.
func Quarantine(conversationID, generationID string) error {
	src := FragmentFilePath(conversationID, generationID)
	dst := fmt.Sprintf("%s.corrupt-%d", src, os.Getpid())
	if err := os.Rename(src, dst); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("fragment: quarantine: %w", err)
	}
	return nil
}

// LoadSession reads session metadata. Returns nil when missing; corrupt files
// are logged and treated as missing.
func LoadSession(conversationID string, logger *log.Logger) *Session {
	path := SessionFilePath(conversationID)
	s, corrupt, err := fragmentstore.ReadJSON[Session](path)
	if err != nil {
		fragmentstore.LogLoadErr(logger, "session ", path, corrupt, err)
		return nil
	}
	return s
}

// SaveSession writes session metadata atomically.
func SaveSession(s Session) error {
	return fragmentstore.WriteJSON(SessionFilePath(s.ConversationID), s)
}

// UpdateSession is the canonical session read-modify-write. beforeSubmit can
// stamp a title before sessionStart writes workspace/user fields (and the
// reverse), so the load-mutate-save is serialized with WithFileLock. A
// missing file starts a new Session with ConversationID set.
func UpdateSession(conversationID string, logger *log.Logger, mutate func(s *Session) bool) error {
	return fragmentstore.WithFileLock(SessionFilePath(conversationID), func() error {
		s := LoadSession(conversationID, logger)
		if s == nil {
			s = &Session{ConversationID: conversationID}
		}
		if !mutate(s) {
			return nil
		}
		s.ConversationID = conversationID
		return SaveSession(*s)
	})
}

// Update is the canonical read-modify-write. The mutator returns true when
// the fragment should be saved; false skips the write (used by
// afterAgentThought to avoid rewriting the fragment when ThinkingPresent is
// already set).
//
// A corrupt or unreadable fragment on disk is treated as "start fresh".
func Update(conversationID, generationID string, logger *log.Logger, mutate func(f *Fragment) bool) error {
	f := LoadTolerant(conversationID, generationID, logger)
	if f == nil {
		f = &Fragment{ConversationID: conversationID, GenerationID: generationID}
	}
	if !mutate(f) {
		return nil
	}
	f.ConversationID = conversationID
	f.GenerationID = generationID
	return Save(f)
}

// ListFragmentIDs returns the original generation IDs in a conversation
// directory. Missing directories return nil; other errors are logged and
// return nil.
//
// IDs come from the JSON body, not the filename: FragmentFilePath routes the
// generation ID through xdg.SafeComponent for path-traversal safety, so the
// filename component is not the inverse of the ID. Reading the JSON gives
// callers an ID they can hand back to LoadTolerant/Delete/Quarantine without
// double-encoding.
func ListFragmentIDs(conversationID string, logger *log.Logger) []string {
	dir := ConversationDir(conversationID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if logger != nil {
			logger.Printf("fragment: readdir %s: %v", dir, err)
		}
		return nil
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		if ParseFragmentFilename(e.Name()) == "" {
			continue
		}
		path := filepath.Join(dir, e.Name())
		f, corrupt, err := fragmentstore.ReadJSON[Fragment](path)
		if err != nil {
			fragmentstore.LogLoadErr(logger, "", path, corrupt, err)
			continue
		}
		if f == nil || f.GenerationID == "" {
			continue
		}
		ids = append(ids, f.GenerationID)
	}
	return ids
}

// RemoveFragments deletes every fragment file in the conversation directory,
// quarantined and temporary ones included, and keeps the session file. Cursor
// can reopen a closed chat and continue it under the same conversation_id
// without another sessionStart, so the session has to outlive sessionEnd for
// the reopened turns to keep their workspace, Cursor version and title.
// PruneIdleConversations removes the directory once the conversation goes
// unused. Best effort — sessionEnd uses this once all fragments have been
// emitted.
func RemoveFragments(conversationID string) error {
	dir := ConversationDir(conversationID)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), fragmentPrefix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// IdleConversationAge is how long a conversation directory with no fragment
// left in it is kept after the conversation was last used.
const IdleConversationAge = 30 * 24 * time.Hour

// PruneIdleConversations removes the directories of conversations other than
// keepID that hold no fragment and were last used before cutoff. Every turn
// writes and deletes its fragment in the conversation directory, and so does
// sessionEnd, so the directory's modification time is when the conversation
// was last used. A directory that still holds a fragment or a compaction
// waiting for its export is left for its own sessionEnd to retry. Errors are logged and never stop the sweep.
func PruneIdleConversations(cutoff time.Time, keepID string, logger *log.Logger) {
	root := StateRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && logger != nil {
			logger.Printf("fragment: prune readdir %s: %v", root, err)
		}
		return
	}
	keep := filepath.Base(ConversationDir(keepID))
	for _, e := range entries {
		if !e.IsDir() || e.Name() == keep {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		if holdsFragment(dir) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil && logger != nil {
			logger.Printf("fragment: prune %s: %v", dir, err)
		}
	}
}

// holdsFragment reports whether dir holds a fragment file or a compaction
// whose export is not confirmed, both of which its sessionEnd retries. An
// unreadable directory counts as holding one, so the prune leaves it alone.
func holdsFragment(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true
	}
	for _, e := range entries {
		if ParseFragmentFilename(e.Name()) != "" || isCompactionFilename(e.Name()) {
			return true
		}
	}
	return false
}
