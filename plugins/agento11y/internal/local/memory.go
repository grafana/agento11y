package local

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
)

const (
	memoryFilename = "memory.json"
	memoryLifetime = 90 * 24 * time.Hour
)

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
	ID           string         `json:"id"`
	Revision     int            `json:"revision"`
	Status       string         `json:"status"`
	Problem      string         `json:"problem"`
	Fix          string         `json:"fix"`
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

type memoryFile struct {
	Version int              `json:"version"`
	Notes   []memoryNote     `json:"notes"`
	Pending []memoryEvidence `json:"pending,omitempty"`
}

type memoryStore struct {
	mu              sync.Mutex
	bindings        map[memoryKey]memoryBinding
	pendingSessions map[string]bool
}

func (m *memoryStore) indexPending(pending []memoryEvidence) {
	m.pendingSessions = make(map[string]bool, len(pending))
	for _, e := range pending {
		m.pendingSessions[e.Session] = true
	}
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

func (n memoryNote) valid() bool {
	if n.ID == "" || n.Revision < 1 || !filepath.IsAbs(n.Directory) || filepath.Clean(n.Directory) != n.Directory ||
		n.CreatedAt.IsZero() || n.UpdatedAt.IsZero() || n.ExpiresAt.IsZero() ||
		!validConversationID(n.Source.Conversation) || n.Source.Call == "" || n.Source.Agent == "" ||
		memoryText(n.Problem, n.Fix, n.Directory) != nil {
		return false
	}
	for _, r := range n.Retrievals {
		if r.Generation == "" || r.Call == "" || !validConversationID(r.Conversation) || r.Agent == "" || r.At.IsZero() {
			return false
		}
	}
	if n.AutoApproved && (n.Kind != "agent_proposal" || n.Status != "saved") {
		return false
	}
	if n.Kind != "agent_proposal" && (n.Kind != "manual_save" || n.Source.Generation == "" || n.Status != "saved") {
		return false
	}
	return n.Status == "saved" && !n.ApprovedAt.IsZero() || n.Status == "pending" && n.ApprovedAt.IsZero() && len(n.Retrievals) == 0
}

// The daemon owns the store. Hold memory.mu across each read, revision check and rename.
func (s *Server) loadMemory(now time.Time) (*memoryFile, error) {
	data, err := readShared(s.storage.Path(memoryFilename))
	if errors.Is(err, os.ErrNotExist) {
		s.memory.pendingSessions = nil
		return &memoryFile{Version: 1, Notes: []memoryNote{}}, nil
	}
	var file memoryFile
	if err != nil || !strictMemoryJSON(data, &file) || file.Version != 1 || file.Notes == nil {
		return nil, errMemoryUnavailable
	}
	seen := map[string]bool{}
	for _, n := range file.Notes {
		if !n.valid() || seen[n.ID] {
			return nil, errMemoryUnavailable
		}
		seen[n.ID] = true
	}
	for _, e := range file.Pending {
		if !e.valid() {
			return nil, errMemoryUnavailable
		}
	}
	s.memory.indexPending(file.Pending)
	before := len(file.Notes)
	file.Notes = slices.DeleteFunc(file.Notes, func(n memoryNote) bool { return !now.Before(n.ExpiresAt) })
	if len(file.Notes) != before || slices.ContainsFunc(file.Pending, func(e memoryEvidence) bool { return now.Sub(e.At) >= memoryLifetime }) {
		if err := s.writeMemory(&file); err != nil {
			return nil, err
		}
	}
	return &file, nil
}

func (s *Server) writeMemory(file *memoryFile) error {
	if len(file.Pending) > 0 {
		live := map[string]bool{}
		for _, n := range file.Notes {
			live[n.ID] = true
		}
		now := s.now()
		for i := range file.Pending {
			e := &file.Pending[i]
			e.IDs = slices.DeleteFunc(e.IDs, func(id string) bool { return !live[id] })
		}
		file.Pending = slices.DeleteFunc(file.Pending, func(e memoryEvidence) bool {
			return now.Sub(e.At) >= memoryLifetime || len(e.IDs) == 0
		})
	}
	data, err := json.Marshal(file)
	if err != nil || writeFileAtomic(s.storage.Dir(), memoryFilename, data) != nil {
		return errMemoryUnavailable
	}
	s.memory.indexPending(file.Pending)
	return nil
}

func (s *Server) pruneMemory() {
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	now := s.now()
	s.memory.pruneRequests(now)
	if _, err := s.loadMemory(now); err != nil {
		s.logger.Print("local: cannot clean up memory.json")
	}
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

func (f *memoryFile) add(now time.Time, source memorySource, dir, problem, fix string, proposal bool) (*memoryNote, error) {
	problem, fix = strings.TrimSpace(problem), strings.TrimSpace(fix)
	if err := memoryText(problem, fix, dir, source.Agent, source.Conversation, source.Call); err != nil {
		return nil, err
	}
	if proposal {
		for i, n := range f.Notes {
			if n.Directory == dir && n.Problem == problem && n.Fix == fix {
				return &f.Notes[i], nil
			}
		}
	}
	n := memoryNote{ID: uuid.NewString(), Revision: 1, Directory: dir, Problem: problem, Fix: fix,
		Kind: "agent_proposal", Status: "pending", Source: source, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(memoryLifetime)}
	if !proposal {
		n.Kind = "manual_save"
		n.approve(now)
	}
	f.Notes = append(f.Notes, n)
	return &f.Notes[len(f.Notes)-1], nil
}

// version identifies the text an agent receives. Approval and renewal
// change the revision but not the text.
func (n memoryNote) version() string {
	return memoryDigest(n.Problem + "\x00" + n.Fix)
}

func (n *memoryNote) approve(now time.Time) {
	n.Status, n.ApprovedAt, n.ExpiresAt = "saved", now, now.Add(memoryLifetime)
}

func (f *memoryFile) change(now time.Time, id, action string, revision int, problem, fix string) error {
	i := slices.IndexFunc(f.Notes, func(n memoryNote) bool { return n.ID == id })
	if i < 0 || f.Notes[i].Revision != revision {
		return errMemoryConflict
	}
	n := &f.Notes[i]
	switch {
	case action == "edit":
		if err := memoryText(problem, fix); err != nil {
			return err
		}
		before := n.version()
		n.Problem, n.Fix = strings.TrimSpace(problem), strings.TrimSpace(fix)
		if n.version() != before {
			for i := range n.Retrievals {
				n.Retrievals[i].Earlier = true
			}
		}
	case action == "approve" && n.Status == "pending":
		if dir, err := memoryDirectory(n.Directory); err != nil || dir != n.Directory {
			return errMemoryScope
		}
		n.approve(now)
	case action == "renew" && n.Status == "saved":
		n.ExpiresAt = now.Add(memoryLifetime)
	case action == "dismiss" && n.Status == "pending", action == "delete" && n.Status == "saved":
		f.Notes = slices.Delete(f.Notes, i, i+1)
		return nil
	default:
		return errMemoryInvalid
	}
	n.Revision++
	n.UpdatedAt = now
	return nil
}
