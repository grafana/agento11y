package local

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"
)

const replayScanTimeout = time.Minute

var errReplayBusy = errors.New("Another replay scan is running. Wait for it to finish and try again.")

type replayLimits struct {
	Calls     int   `json:"calls"`
	ReadBytes int64 `json:"readBytes"`
}

type replayScopeResponse struct {
	Preparing        bool                      `json:"preparing"`
	PreparationError string                    `json:"preparationError,omitempty"`
	Limits           replayLimits              `json:"limits"`
	Scope            replayScope               `json:"scope"`
	Coverage         replayCoverage            `json:"coverage"`
	Revision         string                    `json:"revision"`
	Enabled          bool                      `json:"enabled"`
	Packs            []guardPack               `json:"packs"`
	Commands         map[string][]guardCommand `json:"commands"`
}

type replayRunResponse struct {
	*replayRun
	Page replayPage `json:"page"`
}

type replayRequest struct {
	Op       string      `json:"op"`
	Scope    replayScope `json:"scope"`
	Revision string      `json:"revision"`
	Draft    guardDraft  `json:"draft"`
	RunID    string      `json:"runId"`
	Search   string      `json:"search"`
	Filter   string      `json:"filter"`
	Cursor   string      `json:"cursor"`
	Key      string      `json:"key"`
}

func parseReplayRequest(body []byte) (replayRequest, error) {
	var req replayRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil {
		return req, errReplayRequest
	}
	// Reject duplicate keys and implicit false values before interpreting edits.
	value, err := generationSpanJSON(string(body), "replay")
	obj, ok := value.(generationSpanJSONObject)
	if err != nil || !ok {
		return req, errReplayRequest
	}
	var fields []string
	switch req.Op {
	case "scope":
		fields = []string{"scope"}
		if req.Scope.Days == 0 {
			scope, _ := obj.values["scope"].(generationSpanJSONObject)
			if _, present := scope.values["days"]; present {
				return req, errReplayRequest
			}
			req.Scope.Days = 30
		}
	case "run":
		fields = []string{"scope", "revision", "draft"}
		draft, _ := obj.values["draft"].(generationSpanJSONObject)
		if req.Revision == "" || req.Scope.Before.IsZero() || draft.values["enabled"] == nil {
			return req, errReplayRequest
		}
		edits, _ := draft.values["edits"].(generationSpanJSONObject)
		for id := range req.Draft.Edits {
			edit, _ := edits.values[id].(generationSpanJSONObject)
			if edit.values["enabled"] == nil {
				return req, errReplayRequest
			}
		}
	case "page":
		fields = []string{"runId", "search", "filter", "cursor"}
	case "detail":
		fields = []string{"runId", "key"}
		if req.Key == "" {
			return req, errReplayRequest
		}
	default:
		return req, errReplayRequest
	}
	for key, v := range obj.values {
		if v == nil || (key != "op" && !slices.Contains(fields, key)) {
			return req, errReplayRequest
		}
	}
	return req, nil
}

func (s *Server) handleGuardReplay(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	body, ok := s.readHookSizedBody(w, r)
	if !ok {
		return
	}
	req, err := parseReplayRequest(body)
	if err != nil {
		writeReplayError(w, err)
		return
	}
	out, err := s.replayResponse(r.Context(), req)
	if err != nil {
		writeReplayError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

func writeReplayError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, errReplayBusy):
		status = http.StatusTooManyRequests
	case errors.Is(err, errReplayExpired):
		status = http.StatusGone
	case errors.Is(err, errReplayConflict), errors.Is(err, errGuardSnapshot), errors.Is(err, errGuardLoss):
		status = http.StatusConflict
	case errors.Is(err, errReplayPreparing), errors.Is(err, errReplayDiskSpace), errors.Is(err, errReplayBackfill):
		status = http.StatusServiceUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "Guard Replay exceeded the one-minute deadline. Choose a narrower scope.", http.StatusUnprocessableEntity)
		return
	case errors.Is(err, errReplayCalls), errors.Is(err, errReplayRead), errors.Is(err, errReplayResult):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, context.Canceled):
		http.Error(w, "Replay canceled.", http.StatusRequestTimeout)
		return
	case errors.Is(err, errReplayScope), errors.Is(err, errGuardEdit), errors.Is(err, errReplayRequest):
	default:
		http.Error(w, "Cannot read local history. Check Security and try again.", http.StatusInternalServerError)
		return
	}
	http.Error(w, err.Error(), status)
}

func (s *Server) replayResponse(parent context.Context, req replayRequest) (any, error) {
	now := s.now()
	if req.Op == "page" || req.Op == "detail" {
		if req.RunID == "" {
			return nil, errReplayRequest
		}
		run := s.replays.get(req.RunID, now)
		if run == nil {
			return nil, errReplayExpired
		}
		if req.Op == "page" {
			return run.page(req.Search, req.Filter, req.Cursor)
		}
		return run.detail(req.Key)
	}
	if !s.replays.scan.TryLock() {
		return nil, errReplayBusy
	}
	defer s.replays.scan.Unlock()
	ctx, cancel := context.WithTimeout(parent, replayScanTimeout)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	started := time.Now()
	scope := req.Scope
	if scope.Before.IsZero() {
		scope.Before = now
	}
	if scope.Before.After(now) || scope.Before.Year() < 1970 {
		return nil, errReplayScope
	}
	scope.Before = scope.Before.UTC()
	if scope.Projects == nil {
		scope.Projects = []string{}
	}
	if scope.Agents == nil {
		scope.Agents = []string{}
	}
	slices.Sort(scope.Projects)
	slices.Sort(scope.Agents)
	snap, err := s.guardSnapshot()
	if err != nil {
		return nil, err
	}
	if req.Op == "scope" {
		if len(NewGuardsEngineFromContents("", snap.data, replayLogger).Status().Errors) != 0 {
			return nil, errGuardSnapshot
		}
		coverage, err := s.storage.replayScope(ctx, scope)
		if err != nil {
			return nil, err
		}
		out := replayScopeResponse{
			Scope: scope, Coverage: coverage, Preparing: coverage.preparing,
			Limits:   replayLimits{Calls: maxReplayCalls, ReadBytes: maxReplayReadBytes},
			Revision: snap.revision, Enabled: snap.enabled, Packs: packsFromRules(snap.rules), Commands: map[string][]guardCommand{},
		}
		if coverage.preparationErr != nil {
			out.PreparationError = coverage.preparationErr.Error()
		}
		for _, p := range out.Packs {
			if commands := guardCommands(p.ID); len(commands) > 0 {
				out.Commands[p.ID] = commands
			}
		}
		return out, nil
	}
	if snap.revision != req.Revision {
		return nil, errReplayConflict
	}
	proposal, err := snap.buildProposal(req.Draft)
	if err != nil {
		return nil, err
	}
	comparison, err := s.storage.compareReplay(ctx, scope, snap, proposal)
	if err != nil {
		return nil, err
	}
	run := &replayRun{replayComparison: comparison, RunID: rand.Text(), Revision: snap.revision, Scope: scope, Review: proposal.review, Elapsed: time.Since(started).Milliseconds()}
	page, err := run.page("", "", "")
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.replays.put(run, s.now()); err != nil {
		return nil, err
	}
	return replayRunResponse{run, page}, nil
}
