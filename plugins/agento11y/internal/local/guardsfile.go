package local

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
)

func (s *Server) localGuardsStatus() localGuardsStatus {
	engine := s.localEngine()
	return localGuardsStatus{
		Posture: engine.Status().Posture(displayConfigPath(s.guards.RulesPath)),
		Enabled: guardsEnvEnabled(s.configPath, s.logger),
	}
}

// localEngine returns the compiled ruleset for the current guards.toml
// contents. Missing files compile to an empty ruleset and are cached as such.
// Other read errors are not cached, so a later request retries.
func (s *Server) localEngine() *guardeval.Engine {
	path := s.guards.RulesPath
	var data []byte
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			if !os.IsNotExist(err) {
				return guardeval.NewEngine(s.guards)
			}
		} else {
			data = b
		}
	}
	sum := sha256.Sum256(data)
	s.guardsMu.Lock()
	defer s.guardsMu.Unlock()
	if s.guardsEngine != nil && s.guardsDigest == sum {
		return s.guardsEngine
	}
	engine := NewGuardsEngineFromContents(path, data, s.guards.Logger)
	s.guardsEngine = engine
	s.guardsDigest = sum
	return engine
}

// guardsEnvEnabled reports whether config.env enables guards. It reads the file
// rather than os.Getenv because the daemon froze its own GUARDS_ENABLED at
// launch, and the "Enable guards" button writes config.env. ParseSettings gives
// the same AGENTO11Y_-then-SIGIL_ resolution the Settings page uses.
func guardsEnvEnabled(configEnvPath string, logger *log.Logger) bool {
	return ParseSettings(dotenv.LoadDotenv(configEnvPath, logger)).Guards != guardsOff
}

type guardsFileResponse struct {
	Path      string           `json:"path,omitempty"`
	Exists    bool             `json:"exists"`
	Enabled   bool             `json:"enabled"`
	Errors    []string         `json:"errors,omitempty"`
	Enforcing int              `json:"enforcing"`
	Packs     []guardPack      `json:"packs"`
	Rules     []guardeval.Rule `json:"rules"`
}

type guardsFileRequest struct {
	Enabled *bool           `json:"enabled"`
	Packs   map[string]bool `json:"packs"`
	Replay  json.RawMessage `json:"replay,omitempty"`
}

type replayConfirmations struct {
	EnableMaster  bool `json:"enableMaster"`
	ExistingRules bool `json:"existingRules"`
	NewForwarding bool `json:"newForwarding"`
	PromptChange  bool `json:"promptChange"`
}

type replayApply struct {
	RunID         string              `json:"runId"`
	Revision      string              `json:"revision"`
	Fingerprint   string              `json:"fingerprint"`
	Enforce       bool                `json:"enforce"`
	Confirmations replayConfirmations `json:"confirmations"`
}

func (s *Server) handleGetGuards(w http.ResponseWriter, _ *http.Request) {
	s.writeGuardsResponse(w)
}

func (s *Server) handlePutGuards(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxHookBodyBytes+1))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(body) > maxHookBodyBytes {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	var req guardsFileRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "decode body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Replay != nil {
		w.Header().Set("Cache-Control", "no-store")
		// Even null switch fields are invalid here. Older daemons only understand switches.
		value, err := generationSpanJSON(string(body), "apply")
		obj, ok := value.(generationSpanJSONObject)
		var apply replayApply
		dec := json.NewDecoder(bytes.NewReader(req.Replay))
		dec.DisallowUnknownFields()
		if err != nil || !ok || len(obj.values) != 1 || obj.values["replay"] == nil || dec.Decode(&apply) != nil || !apply.Enforce || apply.RunID == "" {
			writeReplayError(w, errReplayRequest)
			return
		}
		s.applyGuardReplay(w, r, apply)
		return
	}
	if req.Enabled == nil && len(req.Packs) == 0 {
		http.Error(w, "enabled or packs is required", http.StatusBadRequest)
		return
	}
	// Turning the master switch off also turns every catalog pack off so a
	// later re-enable does not silently start enforcing the previous set.
	disableGuards := req.Enabled != nil && !*req.Enabled
	if disableGuards {
		if req.Packs == nil {
			req.Packs = make(map[string]bool, len(catalogPacks()))
		}
		for _, p := range catalogPacks() {
			req.Packs[p.ID] = false
		}
	}
	if req.Enabled != nil && s.configPath == "" {
		http.Error(w, "config persistence disabled", http.StatusServiceUnavailable)
		return
	}
	if len(req.Packs) > 0 && s.guards.RulesPath == "" {
		http.Error(w, "guards persistence disabled", http.StatusServiceUnavailable)
		return
	}
	// Config handlers acquire configMu before reading the guards cache.
	// Use the same order and keep each PUT's files and response together.
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.guardsMu.Lock()
	defer s.guardsMu.Unlock()

	// Write packs before the enabled flag. If both are in the request and the
	// toml write fails, leaving GUARDS_ENABLED already flipped would disable
	// (or enable) hooks against a file that still has the old packs.
	var next []guardeval.Rule
	var nextData []byte
	wrotePacks := false
	if len(req.Packs) > 0 {
		rules, _, _, errs, err := readGuardRules(s.guards.RulesPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if len(errs) > 0 {
			// Disable is the escape hatch from a broken file. Skip the pack
			// rewrite so GUARDS_ENABLED can still flip off.
			if !disableGuards {
				http.Error(w, "guards.toml is invalid; fix it before changing packs: "+strings.Join(errs, "; "), http.StatusBadRequest)
				return
			}
		} else {
			next, err = applyPackUpdates(rules, req.Packs)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			nextData, err = guardeval.EncodeRules(next)
			if err != nil {
				http.Error(w, "encode guards: "+err.Error(), http.StatusInternalServerError)
				return
			}
			if err := s.writeGuardRulesLocked(next); err != nil {
				s.logger.Printf("local: write guards: %v", err)
				http.Error(w, "write guards: "+err.Error(), http.StatusInternalServerError)
				return
			}
			wrotePacks = true
		}
	}
	if req.Enabled != nil {
		if err := s.writeGuardsEnabledLocked(*req.Enabled); err != nil {
			s.logger.Printf("local: write guards enabled: %v", err)
			http.Error(w, "write config: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if wrotePacks {
		s.writeGuardsPutOKLocked(w, next, nextData)
		return
	}
	// After GUARDS_ENABLED has been written, never fail the response on a
	// broken guards.toml: the UI treats a non-OK PUT as "switch unchanged".
	s.writeGuardsResponseLocked(w)
}

func (s *Server) applyGuardReplay(w http.ResponseWriter, r *http.Request, req replayApply) {
	run := s.replays.get(req.RunID, s.now())
	if run == nil {
		writeReplayError(w, errReplayExpired)
		return
	}
	review := run.Review
	if run.Revision != req.Revision || review.Fingerprint != req.Fingerprint {
		writeReplayError(w, errReplayConflict)
		return
	}
	if !review.Enabled || (!review.EnableMaster && len(review.Edits) == 0) || run.Coverage.Calls <= run.Stats.Proposed[replayUnknown] {
		http.Error(w, "Replay a change with at least one evaluable call before applying it.", http.StatusBadRequest)
		return
	}
	required := replayConfirmations{
		EnableMaster:  review.EnableMaster,
		ExistingRules: review.ExistingRules > 0,
		NewForwarding: review.NewForwarding,
		PromptChange:  review.PromptChange,
	}
	if req.Confirmations != required {
		http.Error(w, "Confirm the changes shown in the review before applying them.", http.StatusBadRequest)
		return
	}
	if (review.EnableMaster && s.configPath == "") || (len(review.Edits) > 0 && s.guards.RulesPath == "") {
		http.Error(w, "Saving local guards is disabled.", http.StatusServiceUnavailable)
		return
	}
	if !s.replays.scan.TryLock() {
		writeReplayError(w, errReplayBusy)
		return
	}
	defer s.replays.scan.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), replayScanTimeout)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	_, inputs, err := s.storage.replayInputs(ctx, run.Scope, nil)
	if err != nil && !errors.Is(err, errReplayScope) {
		writeReplayError(w, err)
		return
	}
	if err != nil || inputs != run.Inputs {
		http.Error(w, "Recorded calls changed. Run replay again before applying the draft.", http.StatusConflict)
		return
	}

	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.guardsMu.Lock()
	defer s.guardsMu.Unlock()
	snap, err := s.guardSnapshotLocked()
	if err != nil || snap.revision != run.Revision {
		writeReplayError(w, errReplayConflict)
		return
	}
	proposal, err := snap.buildProposal(review.guardDraft)
	if err != nil || proposal.review.Fingerprint != req.Fingerprint {
		writeReplayError(w, errReplayConflict)
		return
	}
	if err := ctx.Err(); err != nil {
		writeReplayError(w, err)
		return
	}
	// Consume the run before either write. Restoring an older config must not revive it.
	if !s.replays.consume(run) {
		writeReplayError(w, errReplayExpired)
		return
	}
	if len(review.Edits) > 0 {
		if err := s.writeGuardRulesLocked(proposal.rules); err != nil {
			http.Error(w, "Could not save guards.toml. Enablement did not change. Check Security before replaying.", http.StatusInternalServerError)
			return
		}
	}
	if review.EnableMaster {
		if err := s.writeGuardsEnabledLocked(true); err != nil {
			message := "Could not enable guards in config.env. Check Security before replaying."
			if len(review.Edits) > 0 {
				message = "Partial save: guards.toml was saved, but guards are still off in config.env. Check both files before replaying."
			}
			http.Error(w, message, http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *replayRuns) consume(run *replayRun) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, entry := range c.entries {
		if entry.run == run {
			c.remove(i)
			return true
		}
	}
	return false
}

func (s *Server) writeGuardRulesLocked(rules []guardeval.Rule) error {
	if err := guardeval.WriteRules(s.guards.RulesPath, rules); err != nil {
		return err
	}
	s.guardsEngine = nil
	s.guardsDigest = [sha256.Size]byte{}
	return nil
}

func (s *Server) writeGuardsEnabledLocked(enabled bool) error {
	return dotenv.UpdateDotenv(s.configPath, func(stored map[string]string) map[string]string {
		return envconfig.UpdateExistingLegacyAliases(stored, map[string]string{
			"AGENTO11Y_GUARDS_ENABLED": strconv.FormatBool(enabled),
		})
	}, s.logger)
}

func (s *Server) writeGuardsResponse(w http.ResponseWriter) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.guardsMu.Lock()
	defer s.guardsMu.Unlock()
	s.writeGuardsResponseLocked(w)
}

func (s *Server) writeGuardsResponseLocked(w http.ResponseWriter) {
	path := s.guards.RulesPath
	rules, data, exists, decodeErrs, err := readGuardRules(path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	engine := NewGuardsEngineFromContents(path, data, s.guards.Logger)
	if rules == nil {
		rules = []guardeval.Rule{}
	}
	errors := engine.Status().Errors
	if len(errors) == 0 && len(decodeErrs) > 0 {
		errors = decodeErrs
	}
	s.writeJSON(w, http.StatusOK, guardsFileResponse{
		Path:      displayConfigPath(path),
		Exists:    exists,
		Enabled:   guardsEnvEnabled(s.configPath, s.logger),
		Errors:    errors,
		Enforcing: engine.Status().Enforcing,
		Packs:     packsFromRules(rules),
		Rules:     rules,
	})
}

// writeGuardsPutOKLocked answers a successful pack write from the ruleset that
// just landed, so a follow-up read error cannot turn a completed mutation into
// HTTP 500.
func (s *Server) writeGuardsPutOKLocked(w http.ResponseWriter, rules []guardeval.Rule, data []byte) {
	path := s.guards.RulesPath
	if rules == nil {
		rules = []guardeval.Rule{}
	}
	engine := NewGuardsEngineFromContents(path, data, s.guards.Logger)
	s.writeJSON(w, http.StatusOK, guardsFileResponse{
		Path:      displayConfigPath(path),
		Exists:    true,
		Enabled:   guardsEnvEnabled(s.configPath, s.logger),
		Errors:    engine.Status().Errors,
		Enforcing: engine.Status().Enforcing,
		Packs:     packsFromRules(rules),
		Rules:     rules,
	})
}

// readGuardRules loads the on-disk ruleset. A missing file is empty, not an
// error. A parse or decode fault is reported in errs with a nil error so GET
// can still render the page; PUT must refuse to write when errs is non-empty,
// or it would rebuild the file from the rules that decoded and drop the rest.
func readGuardRules(path string) (rules []guardeval.Rule, data []byte, exists bool, errs []string, err error) {
	if path == "" {
		return nil, nil, false, nil, nil
	}
	data, err = os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, false, nil, nil
		}
		return nil, nil, false, nil, err
	}
	raw, err := guardeval.ParseRules(data)
	if err != nil {
		return nil, data, true, []string{err.Error()}, nil
	}
	decoded, decodeErrs := guardeval.DecodeRules(raw)
	for _, e := range decodeErrs {
		errs = append(errs, e.Error())
	}
	return decoded, data, true, errs, nil
}
