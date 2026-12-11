package local

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
)

const (
	defaultHistorySyncInterval  = time.Hour
	minHistorySyncInterval      = 5 * time.Minute
	maxHistorySyncInterval      = 30 * 24 * time.Hour
	disabledConfigCheckInterval = time.Minute
	firstSyncLookbackWindow     = 7 * 24 * time.Hour
	steadySyncMinLookbackWindow = 24 * time.Hour
	steadySyncOverlapWindow     = time.Hour

	historySyncEnabledKey  = "AGENTO11Y_HISTORY_SYNC_ENABLED"
	historySyncIntervalKey = "AGENTO11Y_HISTORY_SYNC_INTERVAL"
	historySyncAgentsKey   = "AGENTO11Y_HISTORY_SYNC_AGENTS"
	historySyncStateFile   = "history-sync-state.json"
)

type historySyncPersistedState struct {
	LastSuccessAt string `json:"last_success_at,omitempty"`
}

// HistorySyncConfig holds the persisted opt-in auto-collect settings from
// config.env.
type HistorySyncConfig struct {
	Enabled  bool   `json:"enabled"`
	Interval string `json:"interval"`
	Agents   string `json:"agents"`
}

type parsedHistorySyncConfig struct {
	Config      HistorySyncConfig
	Interval    time.Duration
	Agents      []history.AgentID
	NormAgents  string
	ReadErr     error
	IntervalErr error
	AgentsErr   error
}

func (c parsedHistorySyncConfig) valid() bool {
	return c.ReadErr == nil && c.IntervalErr == nil && c.AgentsErr == nil && len(c.Agents) > 0
}

// historySyncPutRequest accepts partial or full updates on PUT
// /api/v1/history/sync; omitted fields preserve their current values in
// config.env, while explicit null, blank, or unknown fields are rejected.
type historySyncPutRequest struct {
	Enabled  json.RawMessage `json:"enabled"`
	Interval json.RawMessage `json:"interval"`
	Agents   json.RawMessage `json:"agents"`
}

// HistorySyncStatus is returned by GET /api/v1/history/sync and PUT
// /api/v1/history/sync so the viewer (and CLI) can inspect and update
// scheduled ingestion state.
type HistorySyncStatus struct {
	Enabled        bool     `json:"enabled"`
	Interval       string   `json:"interval"`
	Agents         string   `json:"agents"`
	ResolvedAgents []string `json:"resolved_agents"`
	LastRunAt      string   `json:"last_run_at,omitempty"`
	NextRunAt      string   `json:"next_run_at,omitempty"`
	LastStatus     string   `json:"last_status,omitempty"`
	LastError      string   `json:"last_error,omitempty"`
}

type historySyncState struct {
	mu                 sync.Mutex
	statePath          string
	reloadCh           chan struct{}
	started            bool
	runSeq             uint64
	terminalSeq        uint64
	lastRunAt          time.Time
	lastSuccessAt      time.Time
	firstRunAnchor     time.Time
	nextRunAt          time.Time
	lastStatus         string
	lastError          string
	configPollInterval time.Duration
	// discoverOptsFn lets tests inject isolated roots/clock for discovery.
	discoverOptsFn func(history.AgentID, time.Time) history.DiscoverOptions
}

func historySyncStatePath(storage *Storage) string {
	if storage == nil || storage.dir == "" {
		return ""
	}
	return filepath.Join(storage.dir, historySyncStateFile)
}

func loadLastSuccessAt(statePath string) (time.Time, error) {
	if statePath == "" {
		return time.Time{}, nil
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	var persisted historySyncPersistedState
	if err := json.Unmarshal(raw, &persisted); err != nil {
		return time.Time{}, fmt.Errorf("decode %s: %w", statePath, err)
	}
	if persisted.LastSuccessAt == "" {
		return time.Time{}, nil
	}
	ts, err := time.Parse(time.RFC3339Nano, persisted.LastSuccessAt)
	if err != nil {
		ts, err = time.Parse(time.RFC3339, persisted.LastSuccessAt)
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("parse last_success_at in %s: %w", statePath, err)
	}
	return ts.UTC(), nil
}

func newHistorySyncState(statePath string, logger *log.Logger) *historySyncState {
	st := &historySyncState{
		statePath: statePath,
		reloadCh:  make(chan struct{}, 1),
	}
	if statePath == "" {
		return st
	}
	lastSuccess, err := loadLastSuccessAt(statePath)
	if err != nil {
		if logger != nil {
			logger.Printf("local: load history sync state %s: %v (falling back to default lookback)", statePath, err)
		}
		return st
	}
	st.lastSuccessAt = lastSuccess
	return st
}

func (s *Server) persistLastSuccessAt(at time.Time) error {
	if s.historySync == nil || s.historySync.statePath == "" || at.IsZero() {
		return nil
	}
	payload, err := json.Marshal(historySyncPersistedState{
		LastSuccessAt: at.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.historySync.statePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.logger.Printf("local: create history sync state dir: %v", err)
		return err
	}
	if err := writeFileAtomic(dir, filepath.Base(s.historySync.statePath), payload); err != nil {
		s.logger.Printf("local: write history sync state: %v", err)
		return err
	}
	return nil
}

func parseHistorySyncConfig(env map[string]string) parsedHistorySyncConfig {
	fam := func(suffix string) string {
		v, _, _ := envconfig.LookupMap(env, suffix)
		return strings.TrimSpace(v)
	}
	enabled := envconfig.ParseBoolDefault(fam("HISTORY_SYNC_ENABLED"), false)
	rawInterval := fam("HISTORY_SYNC_INTERVAL")
	intervalDur, intervalErr := parseSyncInterval(rawInterval)
	intervalOut := intervalDur.String()
	if intervalErr != nil {
		intervalOut = rawInterval
	}
	agentsRaw := fam("HISTORY_SYNC_AGENTS")
	if agentsRaw == "" {
		agentsRaw = "all"
	}
	agents, normAgents, agentsErr := resolveSyncAgents(agentsRaw)
	return parsedHistorySyncConfig{
		Config: HistorySyncConfig{
			Enabled:  enabled,
			Interval: intervalOut,
			Agents:   agentsRaw,
		},
		Interval:    intervalDur,
		Agents:      agents,
		NormAgents:  normAgents,
		IntervalErr: intervalErr,
		AgentsErr:   agentsErr,
	}
}

func parseSyncInterval(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultHistorySyncInterval, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid interval %q: use a Go duration such as 15m, 1h, or 6h", raw)
	}
	if d < minHistorySyncInterval {
		return 0, fmt.Errorf("interval %s is too short: minimum is %s", d, minHistorySyncInterval)
	}
	if d > maxHistorySyncInterval {
		return 0, fmt.Errorf("interval %s is too long: maximum is %s", d, maxHistorySyncInterval)
	}
	return d, nil
}

func resolveSyncAgents(raw string) ([]history.AgentID, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		return history.AgentIDs(), "all", nil
	}
	var out []history.AgentID
	var canonical []string
	hasAll := false
	for part := range strings.SplitSeq(trimmed, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if strings.EqualFold(name, "all") {
			hasAll = true
			continue
		}
		agent, ok := history.Resolve(name)
		if !ok {
			return nil, "", fmt.Errorf("unknown agent %q", name)
		}
		if !slices.Contains(out, agent) {
			out = append(out, agent)
			canonical = append(canonical, string(agent))
		}
	}
	if hasAll {
		return history.AgentIDs(), "all", nil
	}
	if len(out) == 0 {
		return nil, "", fmt.Errorf("invalid history sync agents %q: specify \"all\" or at least one agent ID", raw)
	}
	return out, strings.Join(canonical, ","), nil
}

// historySyncLookback computes the discovery window for a scheduled tick.
// The first successful sync looks back 7 days. Steady-state ticks always cover
// at least 24h (or 4x interval) and widen to cover elapsed time since the last
// successful tick plus a 1h overlap for sessions deferred while active, capped
// at history.DefaultSinceWindow (90d).
func historySyncLookback(now, lastSuccess time.Time, interval time.Duration) time.Duration {
	if lastSuccess.IsZero() {
		return firstSyncLookbackWindow
	}
	if lastSuccess.After(now) {
		return history.DefaultSinceWindow
	}
	lookback := max(steadySyncMinLookbackWindow, interval*4)
	if elapsed := now.Sub(lastSuccess); elapsed > 0 {
		lookback = max(lookback, elapsed+steadySyncOverlapWindow)
	}
	return min(lookback, history.DefaultSinceWindow)
}

// agentSupportsLiveOverlap reports whether agent emits shared generation IDs
// between live hooks and history imports so overlapping turns deduplicate
// natively without skipping live-captured conversations.
func agentSupportsLiveOverlap(agent history.AgentID) bool {
	return agent == history.AgentAgy
}

func (s *Server) readHistorySyncConfig() parsedHistorySyncConfig {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	return s.readHistorySyncConfigLocked()
}

func (s *Server) readHistorySyncConfigLocked() parsedHistorySyncConfig {
	if s.configPath == "" {
		return parseHistorySyncConfig(nil)
	}
	env, readErr := dotenv.ReadDotenv(s.configPath, s.logger)
	parsed := parseHistorySyncConfig(env)
	parsed.ReadErr = readErr
	return parsed
}

func (s *Server) notifyHistorySyncReload() {
	if s.historySync == nil {
		return
	}
	select {
	case s.historySync.reloadCh <- struct{}{}:
	default:
	}
}

func joinErrors(parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" && !slices.Contains(nonEmpty, p) {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, "; ")
}

func (s *Server) historySyncStatus() HistorySyncStatus {
	parsed := s.readHistorySyncConfig()
	resolved := make([]string, 0, len(parsed.Agents))
	for _, a := range parsed.Agents {
		resolved = append(resolved, string(a))
	}
	displayAgents := parsed.NormAgents
	if parsed.AgentsErr != nil {
		displayAgents = parsed.Config.Agents
	}
	status := HistorySyncStatus{
		Enabled:        parsed.Config.Enabled,
		Interval:       parsed.Config.Interval,
		Agents:         displayAgents,
		ResolvedAgents: resolved,
	}
	var runtimeErr string
	if s.historySync != nil {
		s.historySync.mu.Lock()
		if !s.historySync.lastRunAt.IsZero() {
			status.LastRunAt = s.historySync.lastRunAt.UTC().Format(time.RFC3339)
		}
		if parsed.Config.Enabled && parsed.valid() && !s.historySync.nextRunAt.IsZero() {
			status.NextRunAt = s.historySync.nextRunAt.UTC().Format(time.RFC3339)
		}
		status.LastStatus = s.historySync.lastStatus
		runtimeErr = s.historySync.lastError
		s.historySync.mu.Unlock()
	}
	var cfgErrStr, intervalErrStr, agentsErrStr string
	if parsed.ReadErr != nil {
		cfgErrStr = fmt.Sprintf("read config: %v", parsed.ReadErr)
	}
	if parsed.IntervalErr != nil {
		intervalErrStr = fmt.Sprintf("invalid %s: %v", historySyncIntervalKey, parsed.IntervalErr)
	}
	if parsed.AgentsErr != nil {
		agentsErrStr = fmt.Sprintf("invalid %s: %v", historySyncAgentsKey, parsed.AgentsErr)
	}
	status.LastError = joinErrors(cfgErrStr, intervalErrStr, agentsErrStr, runtimeErr)
	return status
}

func (s *Server) handleGetHistorySync(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, s.historySyncStatus())
}

func decodeRequiredBool(raw json.RawMessage, field string) (bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false, fmt.Errorf("field %q must be a boolean", field)
	}
	var v bool
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return false, fmt.Errorf("field %q must be a boolean", field)
	}
	return v, nil
}

func decodeNonEmptyString(raw json.RawMessage, field string) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", fmt.Errorf("field %q must be a non-empty string", field)
	}
	var v string
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return "", fmt.Errorf("field %q must be a string", field)
	}
	if strings.TrimSpace(v) == "" {
		return "", fmt.Errorf("field %q must not be empty", field)
	}
	return v, nil
}

func (s *Server) handlePutHistorySync(w http.ResponseWriter, r *http.Request) {
	if s.configPath == "" {
		http.Error(w, "config persistence disabled", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxHookBodyBytes+1))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(body) > maxHookBodyBytes {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		http.Error(w, "request body must be a JSON object with at least one of enabled, interval, or agents", http.StatusBadRequest)
		return
	}
	var req historySyncPutRequest
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "decode body: "+err.Error(), http.StatusBadRequest)
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		http.Error(w, "decode body: unexpected trailing data", http.StatusBadRequest)
		return
	}

	updates := map[string]string{}
	if len(req.Enabled) > 0 {
		v, err := decodeRequiredBool(req.Enabled, "enabled")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if v {
			updates[historySyncEnabledKey] = "true"
		} else {
			updates[historySyncEnabledKey] = "false"
		}
	}
	if len(req.Interval) > 0 {
		rawInterval, err := decodeNonEmptyString(req.Interval, "interval")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		dur, err := parseSyncInterval(rawInterval)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		updates[historySyncIntervalKey] = dur.String()
	}
	if len(req.Agents) > 0 {
		rawAgents, err := decodeNonEmptyString(req.Agents, "agents")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, normAgents, err := resolveSyncAgents(rawAgents)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		updates[historySyncAgentsKey] = normAgents
	}
	if len(updates) == 0 {
		http.Error(w, "request body must specify at least one of enabled, interval, or agents", http.StatusBadRequest)
		return
	}

	s.configMu.Lock()
	writeErr := dotenv.UpdateDotenv(s.configPath, func(stored map[string]string) map[string]string {
		return envconfig.UpdateExistingLegacyAliases(stored, updates)
	}, s.logger)
	s.configMu.Unlock()
	if writeErr != nil {
		s.logger.Printf("local: write history sync config: %v", writeErr)
		http.Error(w, "write config: "+writeErr.Error(), http.StatusInternalServerError)
		return
	}
	if s.historySync != nil {
		s.historySync.mu.Lock()
		if s.historySync.lastStatus == "error" {
			s.historySync.lastError = ""
		}
		s.historySync.mu.Unlock()
	}
	s.notifyHistorySyncReload()
	s.writeJSON(w, http.StatusOK, s.historySyncStatus())
}

// StartHistorySync starts the opt-in background auto-collect loop. It is safe
// to call once when the daemon begins serving; Close cancels it and
// waitBackground waits for it to exit cleanly.
func (s *Server) StartHistorySync() {
	if s.historySync == nil || s.storage == nil {
		return
	}
	s.historySync.mu.Lock()
	if s.historySync.started {
		s.historySync.mu.Unlock()
		return
	}
	s.historySync.started = true
	s.historySync.mu.Unlock()

	s.background.Go(func() {
		s.runHistorySyncLoop()
	})
}

// historySyncNextDelay computes how long the scheduler loop waits before its
// next tick. On a brand-new install (no prior run or persisted success) it
// waits one full interval. After a daemon restart with a persisted
// lastSuccessAt, it waits only the remaining portion of the interval -- or 0
// to run an immediate catch-up tick when the daemon was offline for at least
// one full interval. Using max(lastSuccess, lastRun) prevents tight retry
// loops when a tick fails or starts an asynchronous import.
func historySyncNextDelay(now, lastSuccess, lastRun time.Time, interval time.Duration) time.Duration {
	anchor := lastSuccess
	if lastRun.After(anchor) {
		anchor = lastRun
	}
	if anchor.IsZero() {
		return interval
	}
	elapsed := now.Sub(anchor)
	if elapsed < 0 {
		return interval
	}
	if elapsed >= interval {
		return 0
	}
	return interval - elapsed
}

func (s *Server) runHistorySyncLoop() {
	for {
		parsed := s.readHistorySyncConfig()
		s.historySync.mu.Lock()
		pollInterval := s.historySync.configPollInterval
		if pollInterval <= 0 {
			pollInterval = disabledConfigCheckInterval
		}
		s.historySync.mu.Unlock()

		if !parsed.Config.Enabled || !parsed.valid() {
			s.historySync.mu.Lock()
			s.historySync.nextRunAt = time.Time{}
			s.historySync.firstRunAnchor = time.Time{}
			s.historySync.mu.Unlock()
			timer := time.NewTimer(pollInterval)
			select {
			case <-s.ctx.Done():
				timer.Stop()
				return
			case <-s.historySync.reloadCh:
				timer.Stop()
				continue
			case <-timer.C:
				continue
			}
		}

		now := s.now()
		s.historySync.mu.Lock()
		lastRun := s.historySync.lastRunAt
		if s.historySync.lastSuccessAt.IsZero() && lastRun.IsZero() {
			if s.historySync.firstRunAnchor.IsZero() {
				s.historySync.firstRunAnchor = now
			}
			lastRun = s.historySync.firstRunAnchor
		}
		delay := historySyncNextDelay(now, s.historySync.lastSuccessAt, lastRun, parsed.Interval)
		s.historySync.nextRunAt = now.Add(delay)
		s.historySync.mu.Unlock()

		// Wake at most every pollInterval even while enabled so external edits
		// to config.env (e.g. shortening cadence) take effect promptly.
		wait := delay
		runOnWake := true
		if wait > pollInterval {
			wait = pollInterval
			runOnWake = false
		}
		timer := time.NewTimer(wait)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-s.historySync.reloadCh:
			timer.Stop()
			continue
		case <-timer.C:
			if runOnWake {
				s.runScheduledHistoryTick(s.ctx)
			}
		}
	}
}

// sessionHasLiveConversation checks whether any effective conversation ID for
// sess already holds live-captured generations in the local store. Linked
// subagent files (such as Codex subagent rollouts) expose their parent session
// via ParentSessionID so they are checked against the parent conversation
// rather than an empty child file.
func (s *Server) sessionHasLiveConversation(ctx context.Context, sess history.SessionPreview) (bool, error) {
	convID := sess.ConversationID
	if convID == "" {
		convID = sess.SessionID
	}
	if convID != "" {
		live, err := s.storage.HasLiveConversation(ctx, convID)
		if err != nil || live {
			return live, err
		}
	}
	if sess.ParentSessionID != "" && sess.ParentSessionID != convID {
		return s.storage.HasLiveConversation(ctx, sess.ParentSessionID)
	}
	return false, nil
}

type scheduledDiscoveryResult struct {
	plans           []history.ImportPlan
	discoveredTotal int
	firstWarning    string
	firstErr        string
}

func (s *Server) discoverScheduledPlans(
	ctx context.Context,
	agents []history.AgentID,
	filter history.Filter,
	discoverFn func(history.AgentID, time.Time) history.DiscoverOptions,
) (scheduledDiscoveryResult, bool) {
	var res scheduledDiscoveryResult
	for _, agent := range agents {
		if ctx.Err() != nil {
			return res, false
		}
		discOpts := history.DiscoverOptions{Now: s.now}
		if discoverFn != nil {
			discOpts = discoverFn(agent, filter.Since)
		}
		plan, err := history.BuildPlan(ctx, history.PlanOptions{
			Agent:    agent,
			Filter:   filter,
			Discover: discOpts,
		})
		if err != nil {
			if ctx.Err() != nil {
				return res, false
			}
			s.logger.Printf("local: history sync discover %s: %v", agent, err)
			if res.firstErr == "" {
				res.firstErr = fmt.Sprintf("discover %s: %v", agent, err)
			}
			continue
		}
		if len(plan.Warnings) > 0 && res.firstWarning == "" {
			res.firstWarning = fmt.Sprintf("discover %s: %s", agent, plan.Warnings[0])
		}
		res.discoveredTotal += len(plan.Sessions)

		var kept []history.SessionPreview
		for _, sess := range plan.Sessions {
			if !agentSupportsLiveOverlap(agent) {
				live, liveErr := s.sessionHasLiveConversation(ctx, sess)
				if liveErr != nil {
					if ctx.Err() != nil {
						return res, false
					}
					s.logger.Printf("local: history sync live check %s (%s): %v", agent, sess.SessionID, liveErr)
					if res.firstErr == "" {
						res.firstErr = fmt.Sprintf("live check %s: %v", agent, liveErr)
					}
					continue
				}
				if live {
					continue
				}
			}
			kept = append(kept, sess)
		}
		if len(kept) > 0 {
			res.plans = append(res.plans, history.ImportPlan{
				Agent:      plan.Agent,
				Sessions:   kept,
				Warnings:   plan.Warnings,
				Collisions: plan.Collisions,
			})
		}
	}
	return res, ctx.Err() == nil
}

func configErrorMessage(c parsedHistorySyncConfig) string {
	switch {
	case c.ReadErr != nil:
		return fmt.Sprintf("read config: %v", c.ReadErr)
	case c.IntervalErr != nil:
		return fmt.Sprintf("invalid sync interval: %v", c.IntervalErr)
	case c.AgentsErr != nil || len(c.Agents) == 0:
		return fmt.Sprintf("invalid sync agents: %v", c.AgentsErr)
	default:
		return ""
	}
}

// runScheduledHistoryTick discovers sessions via standard history.BuildPlan,
// skips live-captured conversations on providers without shared generation IDs
// (best-effort pre-import guard), re-checks config, and dispatches one
// local-only import run carrying the selected previews via startImportRun.
func (s *Server) runScheduledHistoryTick(ctx context.Context) {
	if s.storage == nil {
		return
	}
	parsed := s.readHistorySyncConfig()
	if parsed.ReadErr != nil {
		s.recordHistorySyncOutcome("error", configErrorMessage(parsed), false)
		return
	}
	if !parsed.Config.Enabled {
		return
	}
	if !parsed.valid() {
		s.recordHistorySyncOutcome("error", configErrorMessage(parsed), false)
		return
	}
	endpoint := s.historyEndpoint()
	if endpoint == "" {
		return
	}

	now := s.now()
	s.historySync.mu.Lock()
	lastSuccess := s.historySync.lastSuccessAt
	discoverFn := s.historySync.discoverOptsFn
	s.historySync.mu.Unlock()

	filter := history.NewFilter()
	filter.Since = now.Add(-historySyncLookback(now, lastSuccess, parsed.Interval))

	disc, ok := s.discoverScheduledPlans(ctx, parsed.Agents, filter, discoverFn)
	if !ok {
		return
	}

	attemptSeq := s.nextHistorySyncSeq()
	outcomeStatus, outcomeErr, advanceSuccess, started := s.dispatchScheduledImport(now, filter, disc, endpoint, attemptSeq)
	if started {
		s.recordHistorySyncStarted(attemptSeq)
		return
	}
	if outcomeStatus != "" {
		s.recordHistorySyncOutcome(outcomeStatus, outcomeErr, advanceSuccess)
	}
}

func (s *Server) dispatchScheduledImport(
	now time.Time,
	filter history.Filter,
	disc scheduledDiscoveryResult,
	endpoint string,
	attemptSeq uint64,
) (outcomeStatus, outcomeErr string, advanceSuccess, started bool) {
	// Hold configMu across the final config read and startImportRun so a
	// concurrent disable PUT cannot return success before registration.
	// Lock order: configMu -> importMu.
	s.configMu.Lock()
	defer s.configMu.Unlock()

	latest := s.readHistorySyncConfigLocked()
	if latest.ReadErr != nil {
		return "error", configErrorMessage(latest), false, false
	}
	if !latest.Config.Enabled {
		return "", "", false, false
	}
	if !latest.valid() {
		return "error", configErrorMessage(latest), false, false
	}

	var selectedPlans []history.ImportPlan
	totalSelected := 0
	for _, plan := range disc.plans {
		if slices.Contains(latest.Agents, plan.Agent) {
			selectedPlans = append(selectedPlans, plan)
			totalSelected += len(plan.Sessions)
		}
	}
	if totalSelected == 0 {
		if disc.firstErr != "" {
			return "error", disc.firstErr, false, false
		}
		return "idle", disc.firstWarning, disc.firstWarning == "", false
	}

	run := ImportRun{
		RunID:     uuid.NewString(),
		Status:    importStatusPending,
		StartedAt: s.now().Format(time.RFC3339Nano),
	}
	if len(selectedPlans) == 1 {
		run.Agent = string(selectedPlans[0].Agent)
	}
	for _, plan := range selectedPlans {
		spec, _ := history.Spec(plan.Agent)
		run.Agents = append(run.Agents, ImportAgentRun{Agent: string(plan.Agent), DisplayName: spec.DisplayName})
	}
	runCtx, cancel := context.WithCancel(s.ctx)
	target := history.Target{
		Endpoint:     endpoint,
		OTLPEndpoint: endpoint + "/otlp",
		Headers:      map[string]string{history.ForwardMarkerHeader: "1"},
		Lookup:       s.lookupEnv,
		Getenv:       s.getenv,
	}

	startErr := s.startImportRun(run, cancel, func() {
		s.runPlannedImportFn(runCtx, cancel, run.RunID, selectedPlans, disc.discoveredTotal, filter, false, target)
		s.finishScheduledHistoryRun(attemptSeq, run.RunID, now, disc.firstWarning, disc.firstErr)
	})
	if startErr != nil {
		cancel()
		if errors.Is(startErr, errImportsClosed) {
			return "", "", false, false
		}
		if errors.Is(startErr, errImportRunning) {
			return "skipped_busy", "", false, false
		}
		return "error", startErr.Error(), false, false
	}
	return "", "", false, true
}

func (s *Server) finishScheduledHistoryRun(attemptSeq uint64, runID string, tickTime time.Time, firstWarning, firstErr string) {
	final, ok := s.importRunState(runID)
	if !ok {
		return
	}
	var importWarn string
	if len(final.Warnings) > 0 {
		importWarn = final.Warnings[len(final.Warnings)-1]
	}
	combinedWarning := joinErrors(firstWarning, importWarn)
	switch final.Status {
	case importStatusCompleted:
		if final.Failed > 0 {
			msg := joinErrors(fmt.Sprintf("%d turn(s) failed during scheduled import", final.Failed), final.Error, importWarn)
			s.recordHistorySyncTerminal(attemptSeq, "error", msg)
		} else if firstErr != "" {
			s.recordHistorySyncTerminal(attemptSeq, "error", joinErrors(firstErr, importWarn))
		} else if combinedWarning != "" {
			s.recordHistorySyncTerminal(attemptSeq, "completed", combinedWarning)
		} else {
			s.recordHistorySyncSuccess(attemptSeq, tickTime, "")
		}
	case importStatusFailed:
		s.recordHistorySyncTerminal(attemptSeq, "error", joinErrors(final.Error, importWarn))
	default:
		s.recordHistorySyncTerminal(attemptSeq, final.Status, joinErrors(final.Error, importWarn))
	}
}

func (s *Server) nextHistorySyncSeq() uint64 {
	s.historySync.mu.Lock()
	defer s.historySync.mu.Unlock()
	s.historySync.runSeq++
	return s.historySync.runSeq
}

func (s *Server) recordHistorySyncStarted(attemptSeq uint64) {
	s.historySync.mu.Lock()
	defer s.historySync.mu.Unlock()
	if attemptSeq != s.historySync.runSeq || s.historySync.terminalSeq >= attemptSeq {
		return
	}
	s.historySync.lastRunAt = s.now()
	s.historySync.lastStatus = "started"
	s.historySync.lastError = ""
}

func (s *Server) recordHistorySyncOutcome(status, errMsg string, advanceSuccess bool) {
	if s.historySync == nil {
		return
	}
	at := s.now()
	shouldPersist := false
	s.historySync.mu.Lock()
	s.historySync.runSeq++
	s.historySync.lastRunAt = at
	if advanceSuccess && !at.Equal(s.historySync.lastSuccessAt) {
		s.historySync.lastSuccessAt = at
		shouldPersist = true
	}
	s.historySync.lastStatus = status
	s.historySync.lastError = errMsg
	s.historySync.mu.Unlock()
	if shouldPersist {
		if err := s.persistLastSuccessAt(at); err != nil {
			s.historySync.mu.Lock()
			s.historySync.lastError = joinErrors(s.historySync.lastError, "persist sync state: "+err.Error())
			s.historySync.mu.Unlock()
		}
	}
}

func (s *Server) recordHistorySyncSuccess(attemptSeq uint64, at time.Time, warning string) {
	if s.historySync == nil {
		return
	}
	now := s.now()
	shouldPersist := false
	s.historySync.mu.Lock()
	if at.After(s.historySync.lastSuccessAt) || s.historySync.lastSuccessAt.After(now) {
		s.historySync.lastSuccessAt = at
		shouldPersist = true
	}
	if attemptSeq == s.historySync.runSeq {
		if attemptSeq > s.historySync.terminalSeq {
			s.historySync.terminalSeq = attemptSeq
		}
		if s.historySync.lastRunAt.Before(now) {
			s.historySync.lastRunAt = now
		}
		s.historySync.lastStatus = "completed"
		s.historySync.lastError = warning
	}
	s.historySync.mu.Unlock()
	if shouldPersist {
		if err := s.persistLastSuccessAt(at); err != nil {
			s.historySync.mu.Lock()
			if attemptSeq == s.historySync.runSeq {
				s.historySync.lastError = joinErrors(s.historySync.lastError, "persist sync state: "+err.Error())
			}
			s.historySync.mu.Unlock()
		}
	}
}

func (s *Server) recordHistorySyncTerminal(attemptSeq uint64, status, errMsg string) {
	if s.historySync == nil {
		return
	}
	s.historySync.mu.Lock()
	defer s.historySync.mu.Unlock()
	if attemptSeq != s.historySync.runSeq {
		return
	}
	if attemptSeq > s.historySync.terminalSeq {
		s.historySync.terminalSeq = attemptSeq
	}
	if now := s.now(); s.historySync.lastRunAt.Before(now) {
		s.historySync.lastRunAt = now
	}
	s.historySync.lastStatus = status
	s.historySync.lastError = errMsg
}
