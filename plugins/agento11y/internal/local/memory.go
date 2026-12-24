package local

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
)

const memoryLifetime = 90 * 24 * time.Hour

var (
	errMemoryInvalid     = errors.New("invalid memory request")
	errMemoryConflict    = errors.New("memory changed or expired")
	errMemorySensitive   = errors.New(memorytools.SensitiveError)
	errMemoryUnavailable = errors.New("memory unavailable")
)

type memorySource struct {
	Agent        string    `json:"agent"`
	Conversation string    `json:"conversation_id"`
	Generation   string    `json:"generation_id,omitempty"`
	Call         string    `json:"tool_call_id"`
	At           time.Time `json:"at"`
	// Earlier marks a retrieval of text that an edit has since replaced.
	Earlier bool `json:"earlier_version,omitempty"`
}

type memoryNote struct {
	ID           string `json:"id"`
	Revision     int    `json:"revision"`
	Status       string `json:"status"`
	Content      string `json:"content"`
	Problem      string `json:"problem,omitempty"`
	Fix          string `json:"fix,omitempty"`
	Worktrees    bool   `json:"worktrees"`
	project      string
	Directory    string         `json:"directory"`
	Kind         string         `json:"kind"`
	Source       memorySource   `json:"source"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
	ApprovedAt   time.Time      `json:"approved_at,omitzero"`
	AutoApproved bool           `json:"auto_approved,omitempty"`
	ExpiresAt    time.Time      `json:"expires_at"`
	Retrievals   []memorySource `json:"retrievals,omitempty"`
}

type memoryStore struct {
	mu              sync.Mutex
	store           *sqlStore
	bindings        map[memoryKey]memoryBinding
	pendingSessions map[string]bool
}

func strictMemoryJSON(data []byte, dst any) bool {
	if !utf8.Valid(data) || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		return false
	}
	// encoding/json otherwise accepts duplicate or case-folded identity fields.
	dec = json.NewDecoder(bytes.NewReader(data))
	return uniqueMemoryFields(dec)
}

func uniqueMemoryFields(dec *json.Decoder) bool {
	token, err := dec.Token()
	if err != nil || token == nil {
		return false
	}
	if token != json.Delim('{') && token != json.Delim('[') {
		return true
	}
	seen := map[string]bool{}
	for dec.More() {
		if token == json.Delim('{') {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] || strings.ToLower(name) != name {
				return false
			}
			seen[name] = true
		}
		if !uniqueMemoryFields(dec) {
			return false
		}
	}
	_, err = dec.Token()
	return err == nil
}

// memoryQuery checks text that is matched and dropped, never stored.
func memoryQuery(v string) error {
	if strings.TrimSpace(v) == "" || len(v) > memorytools.MaxText || strings.ContainsRune(v, 0) {
		return errMemoryInvalid
	}
	return nil
}

func memoryText(values ...string) error {
	for _, v := range values {
		if err := memoryQuery(v); err != nil {
			return err
		}
		if memorytools.Sensitive(v) {
			return errMemorySensitive
		}
	}
	return nil
}

// Keep the two original fields for older viewers and their delivery receipts.
// A single-field note occupies the problem column with no fix.
func (n *memoryNote) loadText(problem, fix string) {
	n.Content = problem
	if fix != "" {
		n.Problem, n.Fix = problem, fix
		n.Content += "\n\n" + fix
	}
}

func (n memoryNote) fields() (string, string) {
	if n.Fix == "" {
		return n.Content, ""
	}
	return n.Problem, n.Fix
}

func (n memoryNote) valid() bool {
	problem, fix := n.fields()
	if n.ID == "" || n.Revision < 1 || !filepath.IsAbs(n.Directory) || filepath.Clean(n.Directory) != n.Directory ||
		n.CreatedAt.IsZero() || n.UpdatedAt.IsZero() || n.ExpiresAt.IsZero() ||
		!validConversationID(n.Source.Conversation) || n.Source.Call == "" || n.Source.Agent == "" ||
		memoryText(problem, n.Directory) != nil || (fix != "" && memoryText(fix) != nil) {
		return false
	}
	if n.AutoApproved && (n.Kind != "agent_proposal" || n.Status != "saved") {
		return false
	}
	if n.Kind != "agent_proposal" && (n.Kind != "manual_save" || n.Source.Generation == "" || n.Status != "saved") {
		return false
	}
	return n.Status == "saved" && !n.ApprovedAt.IsZero() || n.Status == "pending" && n.ApprovedAt.IsZero()
}

func (s *Server) pruneMemory() {
	m := &s.memory
	m.mu.Lock()
	defer m.mu.Unlock()
	now := s.now()
	m.pruneRequests(now)
	if s.storage.sql == nil || s.storage.readOnly {
		return
	}
	sessions := map[string]bool{}
	err := s.storage.sql.memoryTransaction(context.Background(), now, false, func(tx memoryTx) error {
		if m.store == nil {
			if _, err := tx.Exec(memorySchema); err != nil {
				return err
			}
		}
		if err := tx.prune(); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT DISTINCT session FROM memory_pending`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var session string
			if err := rows.Scan(&session); err != nil {
				return err
			}
			sessions[session] = true
		}
		return rows.Err()
	})
	if err != nil {
		s.logger.Print("local: cannot initialize or clean up Memory")
		return
	}
	m.store, m.pendingSessions = s.storage.sql, sessions
}

func (s *Server) scheduleMemoryCleanup() {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.pruneMemory()
		}
	}
}

// version identifies the text an agent receives. Approval and renewal
// change the revision but not the text.
func (n memoryNote) version() string {
	problem, fix := n.fields()
	return memoryDigest(problem + "\x00" + fix)
}

func (n *memoryNote) approve(now time.Time) {
	n.Status, n.ApprovedAt, n.ExpiresAt = "saved", now, now.Add(memoryLifetime)
}
