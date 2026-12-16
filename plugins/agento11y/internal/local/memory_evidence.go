package local

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
)

var errMemoryScope = errors.New("memory directory changed")

// A turn ID can disambiguate a Codex request, but the transcript only has
// the session and tool call IDs. Reject collisions even across turns.
type memoryKey struct{ host, session, call string }

type memoryBinding struct {
	id, turn, directory, tool string
	agent, digest             string
	input                     map[string]string
	expires                   time.Time
}

// Stop can retry after the receiver restarts. Only the IDs and delivery
// evidence survive a restart, never the hook's authorization or arguments.
type memoryEvidence struct {
	Host         string    `json:"host"`
	Session      string    `json:"session"`
	Agent        string    `json:"agent"`
	Call         string    `json:"call"`
	Tool         string    `json:"tool"`
	At           time.Time `json:"at"`
	IDs          []string  `json:"ids"`
	Digest       string    `json:"digest,omitempty"`
	Generation   string    `json:"generation,omitempty"`
	Conversation string    `json:"conversation,omitempty"`
	ExportAgent  string    `json:"export_agent,omitempty"`
	Delivered    bool      `json:"delivered,omitempty"`
	// Versions holds the text digest of each fix a lookup returned. After an
	// edit, the retrieval is of an earlier version, even before the export.
	Versions map[string]string `json:"versions,omitempty"`
}

func validMemoryDigest(digest string) bool {
	_, err := hex.DecodeString(digest)
	return len(digest) == 2*sha256.Size && err == nil
}

func (e memoryEvidence) valid() bool {
	return (e.Host == "codex" || e.Host == "claude-code") && validConversationID(e.Session) &&
		e.Agent != "" && e.Call != "" && !e.At.IsZero() && len(e.IDs) > 0 &&
		(e.Tool == memorytools.Propose || e.Tool == memorytools.Find && validMemoryDigest(e.Digest))
}

func (m *memoryStore) clearBindings() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.bindings)
}

func (m *memoryStore) pruneRequests(now time.Time) {
	maps.DeleteFunc(m.bindings, func(_ memoryKey, b memoryBinding) bool { return !now.Before(b.expires) })
}

func (m *memoryStore) bind(now time.Time, b memorytools.Binding, pending []memoryEvidence) (string, error) {
	var input map[string]string
	if !b.Valid() || !validConversationID(b.Session) || !strictMemoryJSON(b.Input, &input) ||
		!((b.Tool == memorytools.Find && len(input) == 1 && input["error"] != "") ||
			(b.Tool == memorytools.Propose && len(input) == 2 && input["problem"] != "" && input["fix"] != "")) {
		return "", errMemoryInvalid
	}
	if b.OriginalDigest != "" && (b.Host != "codex" || !validMemoryDigest(b.OriginalDigest)) {
		return "", errMemoryInvalid
	}
	key := memoryKey{b.Host, b.Session, b.Call}
	m.pruneRequests(now)
	if m.bindings == nil {
		m.bindings = map[memoryKey]memoryBinding{}
	}
	if previous, ok := m.bindings[key]; ok {
		// Neither binding is safe to consume after a duplicate hook.
		m.bindings[key] = memoryBinding{expires: previous.expires}
		return "", errMemoryInvalid
	}
	for _, e := range pending {
		if e.Host == b.Host && e.Session == b.Session && e.Call == b.Call {
			return "", errMemoryInvalid
		}
	}
	dir, err := memoryDirectory(b.Directory)
	if err != nil || len(m.bindings) >= 1024 {
		return "", errMemoryInvalid
	}
	if b.Agent == "" {
		b.Agent = b.Host
	}
	if err := memoryText(dir, b.Session, b.Call, b.Agent); err != nil {
		return "", err
	}
	for _, v := range input {
		if err := memoryText(v); err != nil {
			return "", err
		}
	}
	id := uuid.NewString()
	m.bindings[key] = memoryBinding{id: id, turn: b.Turn, directory: dir, tool: b.Tool, input: input,
		agent: b.Agent, digest: b.OriginalDigest, expires: now.Add(5 * time.Minute)}
	return id, nil
}

func (m *memoryStore) consume(now time.Time, req memorytools.Request) (memoryKey, memoryBinding, error) {
	key := memoryKey{"codex", req.Session, req.Call}
	if req.ID != "" {
		if req.Session != "" || req.Call != "" || req.Turn != "" {
			return memoryKey{}, memoryBinding{}, errMemoryInvalid
		}
		for k, b := range m.bindings {
			if k.host == "claude-code" && b.id == req.ID {
				key = k
				break
			}
		}
	}
	b, ok := m.bindings[key]
	if !ok || b.id == "" || b.turn != req.Turn || !now.Before(b.expires) {
		return memoryKey{}, memoryBinding{}, errMemoryInvalid
	}
	m.bindings[key] = memoryBinding{expires: b.expires}
	dir, err := memoryDirectory(b.directory)
	matches := maps.Equal(b.input, req.Input)
	if b.digest != "" {
		matches = memorytools.InputDigest(req.Input) == b.digest
	}
	if err != nil || dir != b.directory || b.tool != req.Tool || !matches {
		return memoryKey{}, memoryBinding{}, errMemoryInvalid
	}
	return key, b, nil
}

type memoryOriginRequest struct {
	Conversation string `json:"conversation_id"`
	Generation   string `json:"generation_id"`
	Call         string `json:"tool_call_id"`
}

func (g storedGeneration) imported() bool { return g.Metadata[history.MetaBackfill] == true }

func (s *Server) memoryOrigin(req memoryOriginRequest, now time.Time) (memorySource, string, error) {
	if !validConversationID(req.Conversation) || req.Generation == "" || req.Call == "" {
		return memorySource{}, "", errMemoryInvalid
	}
	var agent, cwd string
	var imported bool
	// A history import can repeat a live call ID under a different generation.
	calls := map[bool]int{}
	result := map[bool]bool{}
	path := s.storage.Path(filepath.Join(ConversationsDir, req.Conversation+".jsonl"))
	_, err := scanLatestGenerationRecords(path, func(g storedGeneration, _ string) {
		if g.ConversationID != req.Conversation {
			return
		}
		for _, msg := range g.Output {
			for _, part := range msg.Parts {
				if tc := part.ToolCall; tc != nil && tc.ID == req.Call {
					calls[g.imported()]++
					if g.ID == req.Generation {
						agent, cwd, imported = g.AgentName, g.Tags["cwd"], g.imported()
					}
				}
			}
		}
		for _, msg := range g.Input {
			for _, part := range msg.Parts {
				if tr := part.ToolResult; tr != nil && tr.ToolCallID == req.Call {
					result[g.imported()] = true
				}
			}
		}
	})
	dir, dirErr := memoryDirectory(cwd)
	if err != nil || dirErr != nil || calls[imported] != 1 || !result[imported] || agent == "" {
		return memorySource{}, "", errMemoryInvalid
	}
	return memorySource{Agent: agent, Conversation: req.Conversation, Generation: req.Generation, Call: req.Call, At: now}, dir, nil
}

func memoryDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func memoryDelivered(tr *storedToolResult, digest string) bool {
	if tr.IsError {
		return false
	}
	text := tr.Content
	if data := tr.ContentJSON.raw(); len(data) > 0 {
		var envelope struct {
			Content []struct{ Type, Text string } `json:"content"`
			IsError bool                          `json:"isError"`
		}
		if json.Unmarshal(data, &envelope) != nil || envelope.IsError || len(envelope.Content) != 1 || envelope.Content[0].Type != "text" {
			return false
		}
		text = envelope.Content[0].Text
	}
	return strings.TrimSpace(text) != "" && memoryDigest(text) == digest
}

func (e memoryEvidence) matches(g storedGeneration) bool {
	if g.ID == "" || !validConversationID(g.ConversationID) || g.imported() {
		return false
	}
	if e.Conversation != "" && (e.Conversation != g.ConversationID || e.ExportAgent != g.AgentName) {
		return false
	}
	if child, ok := g.Metadata["codex.child_session_id"]; ok {
		if parent, ok := g.Metadata["codex.parent_session_id"]; ok && g.ConversationID != e.Session && parent != g.ConversationID {
			return false
		}
		return e.Host == "codex" && child == e.Session && g.AgentName == e.Agent+"/subagent"
	}
	if entry := g.Tags["entrypoint"]; entry != "" && (entry == "codex") != (e.Host == "codex") {
		return false
	}
	return g.ConversationID == e.Session && (g.AgentName == e.Agent || e.Host == "claude-code" && strings.HasPrefix(g.AgentName, e.Agent+"/"))
}

func (e *memoryEvidence) observe(g storedGeneration) (changed, discard bool) {
	if !e.matches(g) {
		return false, false
	}
	for _, msg := range g.Output {
		for _, part := range msg.Parts {
			tc := part.ToolCall
			if tc == nil || tc.ID != e.Call {
				continue
			}
			if tc.Name != memorytools.Prefix+e.Tool || e.Generation != "" && e.Generation != g.ID {
				return true, true
			}
			e.Generation, e.Conversation, e.ExportAgent = g.ID, g.ConversationID, g.AgentName
			changed = true
		}
	}
	for _, msg := range g.Input {
		for _, part := range msg.Parts {
			if tr := part.ToolResult; tr != nil && tr.ToolCallID == e.Call && memoryDelivered(tr, e.Digest) {
				e.Conversation, e.ExportAgent = g.ConversationID, g.AgentName
				e.Delivered, changed = true, true
			}
		}
	}
	return changed, false
}

func (s *Server) reconcileMemory(records []generationRecord) {
	m := &s.memory
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pendingSessions) == 0 {
		return
	}
	var file *memoryFile
	changed := false
	for _, rec := range records {
		var g storedGeneration
		if json.Unmarshal(rec.Generation, &g) != nil {
			continue
		}
		child, _ := g.Metadata["codex.child_session_id"].(string)
		if !m.pendingSessions[g.ConversationID] && !m.pendingSessions[child] {
			continue
		}
		if file == nil {
			var err error
			file, err = s.loadMemory(s.now())
			if err != nil {
				return
			}
		}
		for i := range file.Pending {
			e := &file.Pending[i]
			update, discard := e.observe(g)
			changed = changed || update
			if discard {
				e.IDs = nil
			}
		}
	}
	if file == nil || !changed {
		return
	}
	file.Pending = slices.DeleteFunc(file.Pending, func(e memoryEvidence) bool {
		if e.Generation == "" || e.Tool == memorytools.Find && !e.Delivered {
			return false
		}
		source := memorySource{Agent: e.ExportAgent, Conversation: e.Conversation, Generation: e.Generation, Call: e.Call, At: e.At}
		for i := range file.Notes {
			n := &file.Notes[i]
			if !slices.Contains(e.IDs, n.ID) {
				continue
			}
			if e.Tool == memorytools.Propose {
				n.Source = source
			} else if !slices.ContainsFunc(n.Retrievals, func(r memorySource) bool {
				return r.Conversation == source.Conversation && r.Generation == source.Generation && r.Call == source.Call
			}) {
				retrieval := source
				retrieval.Earlier = e.Versions[n.ID] != n.version()
				n.Retrievals = append(n.Retrievals, retrieval)
			}
		}
		return true
	})
	if s.writeMemory(file) != nil {
		s.logger.Print("local: cannot save memory delivery evidence")
	}
}
