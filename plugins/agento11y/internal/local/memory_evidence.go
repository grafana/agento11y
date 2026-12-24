package local

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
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
	id, turn, directory, tool, project string
	agent, digest                      string
	input                              map[string]string
	expires                            time.Time
}

// Stop can retry after the receiver restarts. Only the IDs and delivery
// evidence survive a restart, never the hook's authorization or arguments.
type memoryEvidence struct {
	RowID                                 int64
	Host, Session, Agent, Call, Tool      string
	At                                    time.Time
	Note, Version, Digest                 string
	Generation, Conversation, ExportAgent string
	Delivered                             bool
}

func validMemoryDigest(digest string) bool {
	_, err := hex.DecodeString(digest)
	return len(digest) == 2*sha256.Size && err == nil
}

func (m *memoryStore) clearBindings() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.bindings)
}

func (m *memoryStore) pruneRequests(now time.Time) {
	maps.DeleteFunc(m.bindings, func(_ memoryKey, b memoryBinding) bool { return !now.Before(b.expires) })
}

func (m *memoryStore) bind(tx memoryTx, b memorytools.Binding) (string, error) {
	now := tx.now
	var input map[string]string
	if !b.Valid() || !validConversationID(b.Session) || !strictMemoryJSON(b.Input, &input) ||
		!memorytools.ValidFields(b.Tool, input) {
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
	var pending bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM memory_pending p JOIN memory_note n ON n.id=p.note
		WHERE p.session=? AND p.host=? AND p.call=? AND p.at>? AND n.expires_at>?)`,
		b.Session, b.Host, b.Call, now.Add(-memoryLifetime), now).Scan(&pending); err != nil {
		return "", err
	}
	if pending {
		return "", errMemoryInvalid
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
		project: memoryProject(dir), agent: b.Agent, digest: b.OriginalDigest, expires: now.Add(5 * time.Minute)}
	return id, nil
}

func (m *memoryStore) consume(now time.Time, req memorytools.Request) (memoryKey, memoryBinding, error) {
	key := memoryKey{"codex", req.Session, req.Call}
	if req.ID != "" {
		if req.Session != "" || req.Call != "" || req.Turn != "" {
			return memoryKey{}, memoryBinding{}, errMemoryInvalid
		}
		for k, b := range m.bindings {
			if (k.host == "claude-code" || k.host == "pi") && b.id == req.ID {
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
	if err != nil || dir != b.directory || b.tool != req.Tool || !matches || b.project != memoryProject(dir) {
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

// Pi exports the result with the call. A later generation can repeat the result in its input.
func (g storedGeneration) outputResult(call string) *storedToolResult {
	var result *storedToolResult
	for _, msg := range g.Output {
		for _, part := range msg.Parts {
			if tr := part.ToolResult; tr != nil && tr.ToolCallID == call {
				if result != nil {
					return nil
				}
				result = tr
			}
		}
	}
	return result
}

func (s *Server) memoryOrigin(ctx context.Context, req memoryOriginRequest, now time.Time) (memorySource, string, error) {
	if !validConversationID(req.Conversation) || req.Generation == "" || req.Call == "" {
		return memorySource{}, "", errMemoryInvalid
	}
	var agent, cwd string
	var imported bool
	// A history import can repeat a live call ID under a different generation.
	calls := map[bool]int{}
	result := map[bool]bool{}
	v, err := s.storage.beginRead(ctx)
	if err != nil {
		return memorySource{}, "", err
	}
	defer v.close()
	_, err = v.scanDetail(ctx, req.Conversation, func(r scannedGenerationRecord) {
		g := r.gen
		if g.ConversationID != req.Conversation {
			return
		}
		for _, msg := range g.Output {
			for _, part := range msg.Parts {
				if tc := part.ToolCall; tc != nil && tc.ID == req.Call {
					calls[g.imported()]++
					if g.ID == req.Generation {
						agent, cwd, imported = g.AgentName, g.Tags["cwd"], g.imported()
						if calls[imported] == 1 && g.outputResult(req.Call) != nil {
							result[imported] = true
						}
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

func (e memoryEvidence) search() bool {
	return e.Tool == memorytools.Search || e.Tool == memorytools.Find
}

func (e *memoryEvidence) observe(g storedGeneration) (changed, discard bool) {
	if !e.matches(g) {
		return false, false
	}
	name := memorytools.Prefix + e.Tool
	if e.Host == "pi" {
		name = "agento11y_" + e.Tool
	}
	for _, msg := range g.Output {
		for _, part := range msg.Parts {
			tc := part.ToolCall
			if tc == nil || tc.ID != e.Call {
				continue
			}
			if tc.Name != name || (e.Generation != "" && e.Generation != g.ID) || (e.Host == "pi" && changed) {
				return true, true
			}
			e.Generation, e.Conversation, e.ExportAgent = g.ID, g.ConversationID, g.AgentName
			changed = true
		}
	}
	if e.Host == "pi" {
		if changed && e.search() {
			tr := g.outputResult(e.Call)
			// The JS SDK encodes an absent bytes field as content_json: "".
			e.Delivered = tr != nil && (tr.Name == "" || tr.Name == name) && !tr.IsError &&
				(len(tr.ContentJSON) == 0 || string(tr.ContentJSON) == `""`) && memoryDigest(tr.Content) == e.Digest
		}
		return changed, false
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

func (s *Server) reconcileMemory(records []pendingGeneration) {
	m := &s.memory
	m.mu.Lock()
	defer m.mu.Unlock()
	var sessions map[string][]storedGeneration
	for _, rec := range records {
		session := rec.record.ConversationID
		if rec.childSession != "" {
			session = rec.childSession
		}
		if !m.pendingSessions[session] {
			continue
		}
		var g storedGeneration
		if json.Unmarshal(rec.record.Generation, &g) != nil || g.imported() {
			continue
		}
		if sessions == nil {
			sessions = make(map[string][]storedGeneration)
		}
		sessions[session] = append(sessions[session], g)
	}
	for session, generations := range sessions {
		var remaining bool
		err := m.store.memoryTransaction(context.Background(), s.now(), false, func(tx memoryTx) error {
			if err := tx.prune(); err != nil {
				return err
			}
			pending, err := tx.pending(session)
			if err != nil {
				return err
			}
			for _, e := range pending {
				var changed, discard bool
				for _, g := range generations {
					update, drop := e.observe(g)
					changed = changed || update
					if drop {
						discard = true
						break
					}
				}
				if changed {
					if err := tx.recordEvidence(e, discard); err != nil {
						return err
					}
				}
			}
			return tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM memory_pending WHERE session=?)`, session).Scan(&remaining)
		})
		if err != nil {
			s.logger.Print("local: cannot save memory delivery evidence")
		} else if !remaining {
			delete(m.pendingSessions, session)
		}
	}
}

func (tx memoryTx) pending(session string) ([]memoryEvidence, error) {
	rows, err := tx.Query(`SELECT rowid, note, host, call, agent, tool, at, digest, version, generation, conversation, export_agent, delivered FROM memory_pending WHERE session=?`, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []memoryEvidence
	for rows.Next() {
		e := memoryEvidence{Session: session}
		if err := rows.Scan(&e.RowID, &e.Note, &e.Host, &e.Call, &e.Agent, &e.Tool, &e.At, &e.Digest, &e.Version, &e.Generation, &e.Conversation, &e.ExportAgent, &e.Delivered); err != nil {
			return nil, err
		}
		pending = append(pending, e)
	}
	return pending, rows.Err()
}

func (tx memoryTx) recordEvidence(e memoryEvidence, discard bool) error {
	if !discard {
		if e.Generation == "" || e.search() && !e.Delivered {
			_, err := tx.Exec(`UPDATE memory_pending SET generation=?, conversation=?, export_agent=?, delivered=? WHERE rowid=?`, e.Generation, e.Conversation, e.ExportAgent, e.Delivered, e.RowID)
			return err
		}
		if e.Tool == memorytools.Propose || e.Tool == memorytools.Save {
			if _, err := tx.Exec(`UPDATE memory_note SET agent=?, conversation=?, generation=? WHERE id=?`, e.ExportAgent, e.Conversation, e.Generation, e.Note); err != nil {
				return err
			}
		} else {
			n, err := tx.note(e.Note)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO memory_retrieval(note,agent,conversation,generation,call,at,earlier) VALUES(?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
				e.Note, e.ExportAgent, e.Conversation, e.Generation, e.Call, e.At, n.version() != e.Version); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec(`DELETE FROM memory_pending WHERE rowid=?`, e.RowID)
	return err
}
