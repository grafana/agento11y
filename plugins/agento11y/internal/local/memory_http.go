package local

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
)

const memoryAPI = "/api/v1/memories"

// Two 8 KiB text fields can each grow sixfold as JSON \u escapes.
const memoryBodyLimit = 128 << 10

func (s *Server) memoryRoutes(mux *http.ServeMux) {
	for _, route := range []string{
		"GET " + memoryAPI, "POST " + memoryAPI, "POST " + memoryAPI + ":find", "POST " + memoryAPI + ":scope",
		"POST " + memoryAPI + ":bind", "POST " + memoryAPI + ":call", "POST " + memoryAPI + ":status",
		"PATCH " + memoryAPI + "/{note}", "POST " + memoryAPI + "/{note}", "DELETE " + memoryAPI + "/{note}",
	} {
		mux.HandleFunc(route, s.handleMemory)
	}
}

func (s *Server) handleMemory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var body []byte
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, memoryBodyLimit))
		if err != nil || !mediaTypeAccepted(r.URL.Path, r.Header.Get("Content-Type")) {
			http.Error(w, "invalid memory request", http.StatusBadRequest)
			return
		}
	}
	result, err := s.memoryRequest(r, body)
	if err == nil {
		s.writeJSON(w, http.StatusOK, result)
		return
	}
	switch {
	case errors.Is(err, errMemoryInvalid), errors.Is(err, errMemorySensitive):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, errMemoryConflict), errors.Is(err, errMemoryScope):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, "memory unavailable", http.StatusServiceUnavailable)
	}
}

func (s *Server) memoryRequest(r *http.Request, body []byte) (any, error) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	enabled, autoApprove := s.memorySettings()
	enabled = enabled && s.storage != nil
	if r.URL.Path == memoryAPI+":status" {
		if !strictMemoryJSON(body, &struct{}{}) {
			return nil, errMemoryInvalid
		}
		return map[string]bool{"enabled": enabled}, nil
	}
	if !enabled {
		return nil, errMemoryUnavailable
	}
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	now := s.now()
	file, err := s.loadMemory(now)
	if err != nil {
		return nil, err
	}
	switch r.URL.Path {
	case memoryAPI + ":bind":
		var b memorytools.Binding
		if !strictMemoryJSON(body, &b) {
			return nil, errMemoryInvalid
		}
		id, err := s.memory.bind(now, b, file.Pending)
		return map[string]string{"id": id}, err
	case memoryAPI + ":scope":
		var req memoryOriginRequest
		if !strictMemoryJSON(body, &req) {
			return nil, errMemoryInvalid
		}
		_, dir, err := s.memoryOrigin(req, now)
		return map[string]string{"directory": dir}, err
	case memoryAPI + ":call":
		var req memorytools.Request
		if !strictMemoryJSON(body, &req) {
			return nil, errMemoryInvalid
		}
		text, err := s.memoryTool(now, file, req, autoApprove)
		return map[string]string{"text": text}, err
	case memoryAPI + ":find":
		var req struct {
			Error     string `json:"error"`
			Directory string `json:"directory"`
		}
		if !strictMemoryJSON(body, &req) {
			return nil, errMemoryInvalid
		}
		if err := memoryQuery(req.Error); err != nil {
			return nil, err
		}
		dir, err := memoryDirectory(req.Directory)
		if err != nil {
			return nil, errMemoryInvalid
		}
		matches, terms, searched := matchMemories(file.Notes, dir, req.Error)
		return map[string]any{"matches": matches, "terms": terms, "searched": searched, "directory": dir}, nil
	case memoryAPI:
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			pending := 0
			for _, n := range file.Notes {
				if n.Status == "pending" {
					pending++
				}
			}
			return map[string]any{"notes": file.Notes, "path": s.storage.Path(memoryFilename), "pending": pending, "saved": len(file.Notes) - pending}, nil
		}
		var req struct {
			Problem string `json:"problem"`
			Fix     string `json:"fix"`
			memoryOriginRequest
			Directory string `json:"directory"`
		}
		if !strictMemoryJSON(body, &req) {
			return nil, errMemoryInvalid
		}
		if err := memoryText(req.Problem, req.Fix); err != nil {
			return nil, err
		}
		source, dir, err := s.memoryOrigin(req.memoryOriginRequest, now)
		if err != nil {
			return nil, err
		}
		if dir != req.Directory {
			return nil, errMemoryScope
		}
		n, err := file.add(now, source, dir, req.Problem, req.Fix, false)
		if err != nil {
			return nil, err
		}
		return n, s.writeMemory(file)
	default:
		if err := file.apply(now, r, body); err != nil {
			return nil, err
		}
		return struct{}{}, s.writeMemory(file)
	}
}

func (f *memoryFile) apply(now time.Time, r *http.Request, body []byte) error {
	id, action, split := strings.Cut(r.PathValue("note"), ":")
	if r.Method == http.MethodPatch && !split {
		var req struct {
			Revision int    `json:"revision"`
			Problem  string `json:"problem"`
			Fix      string `json:"fix"`
		}
		if !strictMemoryJSON(body, &req) {
			return errMemoryInvalid
		}
		return f.change(now, id, "edit", req.Revision, req.Problem, req.Fix)
	}
	if r.Method == http.MethodDelete && !split {
		action = "delete"
	} else if r.Method != http.MethodPost || (action != "approve" && action != "dismiss" && action != "renew") {
		return errMemoryInvalid
	}
	var req struct {
		Revision int `json:"revision"`
	}
	if !strictMemoryJSON(body, &req) {
		return errMemoryInvalid
	}
	return f.change(now, id, action, req.Revision, "", "")
}

// Number each fix and name the problem it solved, so the agent can tell
// one multiline fix from several fixes and pick the one that applies.
func memoryFindResponse(matches []memoryNote) string {
	var b strings.Builder
	if len(matches) == 1 {
		b.WriteString("1 saved fix matched. Check it before you use it.")
	} else {
		fmt.Fprintf(&b, "%d saved fixes matched. Each one is a separate fix. Check a fix before you use it.", len(matches))
	}
	for i, n := range matches {
		fmt.Fprintf(&b, "\n\n## Fix %d of %d\nProblem:\n%s\n\nFix:\n%s", i+1, len(matches), n.Problem, n.Fix)
	}
	return b.String()
}

func (s *Server) memoryTool(now time.Time, file *memoryFile, req memorytools.Request, autoApprove bool) (string, error) {
	key, binding, err := s.memory.consume(now, req)
	if err != nil {
		return "", err
	}
	source := memorySource{Agent: key.host, Conversation: key.session, Call: key.call, At: now}
	e := memoryEvidence{Host: key.host, Session: key.session, Call: key.call, Agent: binding.agent, At: now, Tool: req.Tool}
	var response string
	if req.Tool == memorytools.Propose {
		before := len(file.Notes)
		n, err := file.add(now, source, binding.directory, binding.input["problem"], binding.input["fix"], true)
		if err != nil {
			return "", err
		}
		if len(file.Notes) == before {
			return "Already recorded.", nil
		}
		e.IDs = []string{n.ID}
		if autoApprove {
			n.approve(now)
			n.AutoApproved = true
			response = "Fix approved automatically."
		} else {
			response = "Fix pending review."
		}
	} else {
		matches, _, _ := matchMemories(file.Notes, binding.directory, binding.input["error"])
		if len(matches) == 0 {
			return "No matching fix.", nil
		}
		e.Versions = map[string]string{}
		for _, n := range matches {
			e.IDs = append(e.IDs, n.ID)
			e.Versions[n.ID] = n.version()
		}
		response = memoryFindResponse(matches)
		e.Digest = memoryDigest(response)
	}
	file.Pending = append(file.Pending, e)
	if err := s.writeMemory(file); err != nil {
		return "", err
	}
	return response, nil
}
