package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
)

// historyRunHistory is how many finished import runs the daemon keeps. Run
// state is presentation only: the durable record of what was imported is the
// agent's ledger for the local store, so a rerun after a restart resumes from
// it rather than from this list.
const historyRunHistory = 10

// Import run states. A run is terminal in every state but pending and running.
const (
	importStatusPending   = "pending"
	importStatusRunning   = "running"
	importStatusCompleted = "completed"
	importStatusFailed    = "failed"
	importStatusCancelled = "cancelled"
)

// ImportRun is one import run as the viewer sees it. Warnings contain source
// identities and failure reasons, never session content.
//
// A run covers one agent or several. Agent names the agent of a single-agent
// run and is empty for a run over several. The counters are totals across the
// run, Agents breaks them down per agent, and CurrentAgent names the agent
// being imported while the run is running.
type ImportRun struct {
	RunID        string           `json:"run_id"`
	Agent        string           `json:"agent"`
	Agents       []ImportAgentRun `json:"agents,omitempty"`
	CurrentAgent string           `json:"current_agent,omitempty"`
	Status       string           `json:"status"`
	Discovered   int              `json:"discovered"`
	Selected     int              `json:"selected"`
	Sessions     int              `json:"sessions"`
	Imported     int              `json:"imported"`
	Skipped      int              `json:"skipped"`
	Failed       int              `json:"failed"`
	Missing      int              `json:"missing"`
	StartedAt    string           `json:"started_at"`
	FinishedAt   string           `json:"finished_at,omitempty"`
	Error        string           `json:"error,omitempty"`
	Warnings     []string         `json:"warnings,omitempty"`
}

// ImportAgentRun is one agent's share of an import run.
type ImportAgentRun struct {
	Agent       string `json:"agent"`
	DisplayName string `json:"display_name"`
	Selected    int    `json:"selected"`
	Sessions    int    `json:"sessions"`
	Imported    int    `json:"imported"`
	Skipped     int    `json:"skipped"`
	Failed      int    `json:"failed"`
}

func (r ImportRun) snapshot() ImportRun {
	r.Agents = slices.Clone(r.Agents)
	r.Warnings = slices.Clone(r.Warnings)
	return r
}

// agentRun returns the run's entry for agent, or nil when the run does not
// cover it.
func (r *ImportRun) agentRun(agent history.AgentID) *ImportAgentRun {
	for i := range r.Agents {
		if r.Agents[i].Agent == string(agent) {
			return &r.Agents[i]
		}
	}
	return nil
}

func (r ImportRun) terminal() bool {
	switch r.Status {
	case importStatusCompleted, importStatusFailed, importStatusCancelled:
		return true
	default:
		return false
	}
}

// importRun is the server-side run: the public state plus its cancel function.
type importRun struct {
	state  ImportRun
	cancel context.CancelFunc
}

// SetLocalEndpoint records the address this daemon listens on, which an import
// exports to. Serve calls it once the listener has a port. Without it the
// import endpoints report that the daemon cannot reach itself rather than
// guessing a port.
func (s *Server) SetLocalEndpoint(endpoint string) {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	s.localEndpoint = endpoint
}

func (s *Server) historyEndpoint() string {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	return s.localEndpoint
}

// handleHistoryAgents lists the agents with a registered importer. The CLI, the
// API, and the viewer all read the same registry, so adding an importer needs
// no edit here or in the frontend.
func (s *Server) handleHistoryAgents(w http.ResponseWriter, _ *http.Request) {
	specs := history.Specs()
	agents := make([]map[string]any, 0, len(specs))
	for _, spec := range specs {
		aliases := spec.Aliases
		if aliases == nil {
			aliases = []string{}
		}
		agents = append(agents, map[string]any{
			"id":           string(spec.ID),
			"display_name": spec.DisplayName,
			"aliases":      aliases,
		})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"agents": agents})
}

// historyOffer is the per-agent import offer. It is derived from metadata-only
// discovery, so rendering the banner never reads session content.
type historyOffer struct {
	Agent       string `json:"agent"`
	DisplayName string `json:"display_name"`
	Sessions    int    `json:"sessions"`
	Turns       int    `json:"turns"`
	ApproxTurns bool   `json:"approx_turns"`
	Show        bool   `json:"show"`
}

// handleHistoryOffer reports, per agent, whether importable history exists and
// whether the offer has already been answered.
func (s *Server) handleHistoryOffer(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	offers := make([]historyOffer, 0, len(history.Specs()))
	for _, spec := range history.Specs() {
		offer := historyOffer{Agent: string(spec.ID), DisplayName: spec.DisplayName}
		show, err := history.ShouldOfferPrompt(spec.ID)
		if err != nil {
			s.logger.Printf("local: history offer state %s: %v", spec.ID, err)
		}
		if show {
			plan, err := history.BuildPlan(ctx, history.PlanOptions{
				Agent:  spec.ID,
				Filter: defaultHistoryFilter(s.now()),
			})
			if err != nil {
				s.logger.Printf("local: history offer plan %s: %v", spec.ID, err)
			} else {
				offer.Sessions = len(plan.Sessions)
				for _, sess := range plan.Sessions {
					offer.Turns += sess.TurnCount
					offer.ApproxTurns = offer.ApproxTurns || sess.ApproxTurns
				}
			}
		}
		offer.Show = show && offer.Sessions > 0
		offers = append(offers, offer)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"offers": offers})
}

// historyGapJSON is one agent's recent sessions the store never captured.
type historyGapJSON struct {
	Agent       string `json:"agent"`
	DisplayName string `json:"display_name"`
	Sessions    int    `json:"sessions"`
	NewestAt    string `json:"newest_at"`
}

// handleHistoryGaps reports, per agent, the recent sessions on disk that this
// store has no turns for, which means live capture missed them. It reads
// session metadata only, like the offer, and keeps no state; the viewer
// remembers a dismissal in the browser. local_mode says whether config.env, or
// failing that the daemon's environment, turns local mode on, off, or leaves
// it unset, because a local mode that is not on is the usual reason for a gap.
func (s *Server) handleHistoryGaps(w http.ResponseWriter, r *http.Request) {
	report, err := s.storage.historyGaps(r.Context(), s.now())
	if err != nil {
		s.logger.Printf("local: history gaps: %v", err)
		http.Error(w, "history gaps: "+err.Error(), http.StatusInternalServerError)
		return
	}
	for _, warning := range report.Warnings {
		s.logger.Printf("local: history gaps: %s", warning)
	}
	gaps := make([]historyGapJSON, 0, len(report.Gaps))
	for _, gap := range report.Gaps {
		spec, _ := history.Spec(gap.Agent)
		gaps = append(gaps, historyGapJSON{
			Agent:       string(gap.Agent),
			DisplayName: spec.DisplayName,
			Sessions:    gap.Sessions,
			NewestAt:    formatHistoryTime(gap.Newest),
		})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"since":      formatHistoryTime(report.Since),
		"local_mode": s.localModeSetting(),
		"gaps":       gaps,
	})
}

// localModeSetting reads LOCAL and reports it as "on", "off", or "unset". It
// reads config.env on each call, so an edit made while the daemon runs shows
// up at once, and falls back to the daemon's environment. Hooks resolve the
// other way round, a shell export before config.env, but the daemon cannot
// tell the two apart: `agento11y local` merges config.env into its environment
// at startup. A shell export that disagrees with the file is reported as the
// file says; doctor, which sees the shell, names it.
func (s *Server) localModeSetting() string {
	value, ok := "", false
	if s.configPath != "" {
		value, _, ok = envconfig.LookupMap(dotenv.LoadDotenv(s.configPath, s.logger), "LOCAL")
	}
	if !ok {
		value, _, ok = s.lookupEnv("LOCAL")
	}
	switch {
	case !ok:
		return "unset"
	case envconfig.ParseBool(value):
		return "on"
	default:
		return "off"
	}
}

// handleHistoryDismiss records that the user does not want the import offer.
// An empty agent dismisses every registered one. The banner's single "not now"
// sends that form.
func (s *Server) handleHistoryDismiss(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Agent string `json:"agent"`
	}
	if err := decodeHistoryBody(r, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	agents := history.AgentIDs()
	if strings.TrimSpace(body.Agent) != "" {
		agent, ok := history.Resolve(body.Agent)
		if !ok {
			http.Error(w, "unknown agent "+strconv.Quote(body.Agent), http.StatusBadRequest)
			return
		}
		agents = []history.AgentID{agent}
	}
	for _, agent := range agents {
		if err := history.MarkPrompt(agent, history.PromptSkipped); err != nil {
			http.Error(w, "record dismissal: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"dismissed": true})
}

// historySessionJSON is one discovered session in an API response. It mirrors
// history.SessionPreview and, like it, carries no prompt or response text.
type historySessionJSON struct {
	Agent          string `json:"agent"`
	SessionID      string `json:"session_id"`
	Title          string `json:"title"`
	Workspace      string `json:"workspace"`
	SourcePath     string `json:"source_path"`
	TurnCount      int    `json:"turn_count"`
	ApproxTurns    bool   `json:"approx_turns"`
	SizeBytes      int64  `json:"size_bytes"`
	StartedAt      string `json:"started_at,omitempty"`
	LastActivityAt string `json:"last_activity_at,omitempty"`
	Active         bool   `json:"active"`
}

func historySessionsJSON(sessions []history.SessionPreview) []historySessionJSON {
	out := make([]historySessionJSON, 0, len(sessions))
	for _, s := range sessions {
		out = append(out, historySessionJSON{
			Agent:          string(s.Agent),
			SessionID:      s.SessionID,
			Title:          s.Title,
			Workspace:      s.Workspace,
			SourcePath:     s.SourcePath,
			TurnCount:      s.TurnCount,
			ApproxTurns:    s.ApproxTurns,
			SizeBytes:      s.SizeBytes,
			StartedAt:      formatHistoryTime(s.StartedAt),
			LastActivityAt: formatHistoryTime(s.LastActivityAt),
			Active:         s.Active,
		})
	}
	return out
}

func formatHistoryTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// historyPlanAgent is one agent's share of a plan. Warnings are that agent's
// discovery warnings, so an agent whose sources could not be read is told
// apart from one that has no history.
type historyPlanAgent struct {
	Agent       string   `json:"agent"`
	DisplayName string   `json:"display_name"`
	Sessions    int      `json:"sessions"`
	Turns       int      `json:"turns"`
	ApproxTurns bool     `json:"approx_turns"`
	Warnings    []string `json:"warnings"`
}

// handleHistoryPlan runs metadata-only discovery and returns what an import
// would cover. It reads no prompt, response, thinking, or tool text.
//
// Without an agent it plans every registered agent. Sessions then lists them
// all, most recent first, and Agents breaks the counts down per agent, with an
// entry for each agent even when it found nothing.
func (s *Server) handleHistoryPlan(w http.ResponseWriter, r *http.Request) {
	agents, ok := s.historyAgentsParam(w, r.URL.Query().Get("agent"), nil)
	if !ok {
		return
	}
	filter, ok := s.historyFilterFromQuery(w, r)
	if !ok {
		return
	}
	plans, err := s.buildHistoryPlans(r.Context(), agents, filter)
	if err != nil {
		s.logger.Printf("local: history plan %v: %v", agents, err)
		http.Error(w, "history plan: "+err.Error(), http.StatusInternalServerError)
		return
	}
	sessions := make([]history.SessionPreview, 0)
	skipped := make([]map[string]any, 0)
	warnings := make([]string, 0)
	summaries := make([]historyPlanAgent, 0, len(plans))
	for _, plan := range plans {
		spec, _ := history.Spec(plan.Agent)
		summary := historyPlanAgent{
			Agent:       string(plan.Agent),
			DisplayName: spec.DisplayName,
			Sessions:    len(plan.Sessions),
			Warnings:    append([]string{}, plan.Warnings...),
		}
		for _, sess := range plan.Sessions {
			summary.Turns += sess.TurnCount
			summary.ApproxTurns = summary.ApproxTurns || sess.ApproxTurns
		}
		summaries = append(summaries, summary)
		sessions = append(sessions, plan.Sessions...)
		for _, sk := range plan.Skipped {
			skipped = append(skipped, map[string]any{
				"agent":      string(plan.Agent),
				"session_id": sk.Session.SessionID,
				"reason":     string(sk.Reason),
			})
		}
		warnings = append(warnings, plan.Warnings...)
	}
	// Each plan is already most recent first; keep that order across agents.
	slices.SortStableFunc(sessions, func(a, b history.SessionPreview) int {
		return b.LastActivityAt.Compare(a.LastActivityAt)
	})
	agent := ""
	if len(agents) == 1 {
		agent = string(agents[0])
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"agent":    agent,
		"agents":   summaries,
		"since":    formatHistoryTime(filter.Since),
		"until":    formatHistoryTime(filter.Until),
		"sessions": historySessionsJSON(sessions),
		"skipped":  skipped,
		"warnings": warnings,
	})
}

// buildHistoryPlans plans the given agents. A single agent keeps its discovery
// error, which the caller reports as such. Over several agents, one agent's
// failure is a warning on its plan, so a broken source does not hide the
// others.
func (s *Server) buildHistoryPlans(ctx context.Context, agents []history.AgentID, filter history.Filter) ([]history.ImportPlan, error) {
	if len(agents) == 1 {
		plan, err := history.BuildPlan(ctx, history.PlanOptions{Agent: agents[0], Filter: filter})
		if err != nil {
			return nil, err
		}
		return []history.ImportPlan{plan}, nil
	}
	return history.BuildPlans(ctx, agents, filter)
}

// historyImportRequest is the body of POST /api/v1/history:import.
//
// SourcePaths names the sources the user picked. They are matched against a
// fresh discovery result rather than read directly: a plan can be minutes old,
// and a path from it must not become a file the daemon reads on request.
//
// Agent names one agent and Agents several. With neither, the run covers every
// registered agent.
//
// Missed leaves out the sessions this store already holds turns for, so an
// import of what live capture missed does not store a captured session twice.
type historyImportRequest struct {
	Agent       string   `json:"agent"`
	Agents      []string `json:"agents"`
	SourcePaths []string `json:"source_paths"`
	Since       string   `json:"since"`
	Until       string   `json:"until"`
	Workspace   string   `json:"workspace"`
	MaxSessions int      `json:"max_sessions"`
	MaxTurns    int      `json:"max_turns"`
	Force       bool     `json:"force"`
	Missed      bool     `json:"missed"`
}

func (s *Server) handleHistoryImport(w http.ResponseWriter, r *http.Request) {
	var body historyImportRequest
	if err := decodeHistoryBody(r, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	agents, ok := s.historyAgentsParam(w, body.Agent, body.Agents)
	if !ok {
		return
	}
	endpoint := s.historyEndpoint()
	if endpoint == "" {
		http.Error(w, "this daemon does not know its own address, so it cannot import", http.StatusServiceUnavailable)
		return
	}

	filter := defaultHistoryFilter(s.now())
	var err error
	if filter.Since, err = parseHistoryTime(body.Since, filter.Since); err != nil {
		http.Error(w, "invalid since: "+err.Error(), http.StatusBadRequest)
		return
	}
	if filter.Until, err = parseHistoryTime(body.Until, time.Time{}); err != nil {
		http.Error(w, "invalid until: "+err.Error(), http.StatusBadRequest)
		return
	}
	filter.Workspace = strings.TrimSpace(body.Workspace)
	filter.MaxSessions = body.MaxSessions
	filter.MaxTurns = body.MaxTurns
	if body.Missed {
		filter.Captured = s.storage.HasConversation
	}

	run := ImportRun{
		RunID:     uuid.NewString(),
		Status:    importStatusPending,
		StartedAt: s.now().Format(time.RFC3339Nano),
	}
	if len(agents) == 1 {
		run.Agent = string(agents[0])
	}
	for _, agent := range agents {
		spec, _ := history.Spec(agent)
		run.Agents = append(run.Agents, ImportAgentRun{Agent: string(agent), DisplayName: spec.DisplayName})
	}
	ctx, cancel := context.WithCancel(s.ctx)

	// The daemon imports into itself. history.NewTargetExporter recognises the
	// loopback endpoint and gives the import full content plus the forward
	// marker, so the backfill is stored here and never relayed to Grafana
	// Cloud.
	target := history.Target{
		Endpoint:     endpoint,
		OTLPEndpoint: endpoint + "/otlp",
		Headers:      map[string]string{history.ForwardMarkerHeader: "1"},
		Lookup:       s.lookupEnv,
		Getenv:       s.getenv,
	}
	if err := s.startImportRun(run, cancel, func() {
		s.runImportFn(ctx, cancel, run.RunID, agents, filter, body.SourcePaths, body.Force, target)
	}); err != nil {
		cancel()
		code := http.StatusConflict
		if errors.Is(err, errImportsClosed) {
			code = http.StatusServiceUnavailable
		}
		http.Error(w, err.Error(), code)
		return
	}

	s.writeJSON(w, http.StatusAccepted, map[string]any{"run_id": run.RunID, "status": run.Status})
}

var (
	errImportRunning = errors.New("an import is already running")
	errImportsClosed = errors.New("the receiver is shutting down")
)

// startImportRun registers a run and starts start for it if no run is active.
// It returns errImportRunning when one already is, and the handler turns that
// into HTTP 409 rather than letting two runs write the same ledger. After
// waitImports it returns errImportsClosed.
func (s *Server) startImportRun(run ImportRun, cancel context.CancelFunc, start func()) error {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	if s.importsClosed {
		return errImportsClosed
	}
	if s.activeImport != "" {
		return errImportRunning
	}
	s.activeImport = run.RunID
	s.importRuns = append(s.importRuns, &importRun{state: run.snapshot(), cancel: cancel})
	if len(s.importRuns) > historyRunHistory {
		s.importRuns = s.importRuns[len(s.importRuns)-historyRunHistory:]
	}
	s.imports.Go(start)
	return nil
}

// updateImportRun applies mutate to a run and publishes the new state over the
// existing SSE hub.
func (s *Server) updateImportRun(runID string, mutate func(*ImportRun)) {
	if updated, ok := s.applyImportRun(runID, mutate); ok {
		s.hub.broadcast(changeEvent{Import: &updated})
	}
}

// applyImportRun applies mutate to a run under the lock and returns the new
// state without publishing it. A run that has reached a terminal state frees
// the single import slot.
func (s *Server) applyImportRun(runID string, mutate func(*ImportRun)) (ImportRun, bool) {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	for _, run := range s.importRuns {
		if run.state.RunID != runID {
			continue
		}
		mutate(&run.state)
		if run.state.terminal() && s.activeImport == runID {
			s.activeImport = ""
		}
		return run.state.snapshot(), true
	}
	return ImportRun{}, false
}

// importProgressInterval is how often per-turn progress reaches the SSE hub. A
// large import exports hundreds of thousands of turns, and one frame per turn
// would fan out to every open viewer for a counter that only has to look live.
// Run state itself is updated on every turn, so the status endpoint stays
// exact.
const importProgressInterval = 250 * time.Millisecond

func (s *Server) importRunState(runID string) (ImportRun, bool) {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	for _, run := range s.importRuns {
		if run.state.RunID == runID {
			return run.state.snapshot(), true
		}
	}
	return ImportRun{}, false
}

type importRunner func(ctx context.Context, cancel context.CancelFunc, runID string, agents []history.AgentID, filter history.Filter, sourcePaths []string, force bool, target history.Target)

// runImport executes one import off the request goroutine. The handler has
// already returned a run ID, so every outcome is reported through run state and
// SSE rather than through an HTTP status.
//
// The agents are imported one after another through one exporter, each into
// its own ledger. A failed export stops the whole run, as it would stop the
// next agent's export too.
func (s *Server) runImport(
	ctx context.Context,
	cancel context.CancelFunc,
	runID string,
	agents []history.AgentID,
	filter history.Filter,
	sourcePaths []string,
	force bool,
	target history.Target,
) {
	defer cancel()

	finish := func(status, message string) {
		s.updateImportRun(runID, func(run *ImportRun) {
			run.Status = status
			run.Error = message
			run.CurrentAgent = ""
			run.FinishedAt = s.now().Format(time.RFC3339Nano)
		})
	}

	s.updateImportRun(runID, func(run *ImportRun) { run.Status = importStatusRunning })

	// Discovery runs again here rather than trusting the request. The plan the
	// user acted on can be minutes old, and a source path from it must be
	// something discovery still finds, not a path the daemon opens on request.
	plans, err := s.buildHistoryPlans(ctx, agents, filter)
	if err != nil {
		s.terminateImport(ctx, runID, finish, err)
		return
	}
	var discovered []history.SessionPreview
	var warnings []string
	for _, plan := range plans {
		discovered = append(discovered, plan.Sessions...)
		warnings = append(warnings, plan.Warnings...)
	}
	selected, missing := selectHistorySessions(discovered, sourcePaths)
	if missing > 0 {
		warnings = append(warnings, fmt.Sprintf("%d selected sources are no longer available or eligible for import", missing))
	}
	byAgent := make(map[history.AgentID][]history.SessionPreview, len(plans))
	for _, sess := range selected {
		byAgent[sess.Agent] = append(byAgent[sess.Agent], sess)
	}
	s.updateImportRun(runID, func(run *ImportRun) {
		run.Discovered = len(discovered)
		run.Selected = len(selected)
		run.Missing = missing
		run.Warnings = slices.Clone(warnings)
		for i := range run.Agents {
			run.Agents[i].Selected = len(byAgent[history.AgentID(run.Agents[i].Agent)])
		}
	})
	for _, warning := range warnings {
		s.logger.Printf("local: history import %s: %s", runID, warning)
	}
	if err := ctx.Err(); err != nil {
		s.terminateImport(ctx, runID, finish, err)
		return
	}
	if len(selected) == 0 {
		if len(warnings) > 0 {
			finish(importStatusFailed, "no sessions selected; sources are unavailable or ineligible (see warnings)")
		} else {
			finish(importStatusCompleted, "")
		}
		return
	}

	exporter, cleanup, err := history.NewTargetExporter(ctx, target, s.logger)
	if err != nil {
		s.terminateImport(ctx, runID, finish, err)
		return
	}
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()
		if err := cleanup(shutdownCtx); err != nil {
			s.logger.Printf("local: shut down import exporter: %v", err)
		}
	}()

	// done holds the totals of the agents already imported. Each agent's
	// progress is reported on top of it, so the run's counters keep rising
	// across agents rather than restarting at each one.
	var done history.Progress
	lastPublished := time.Time{}
	for _, plan := range plans {
		sessions := byAgent[plan.Agent]
		if len(sessions) == 0 {
			continue
		}
		agent := plan.Agent
		s.updateImportRun(runID, func(run *ImportRun) { run.CurrentAgent = string(agent) })
		base := done
		finished := 0
		result, err := history.RunImport(ctx, history.ImportOptions{
			Agent:      agent,
			Filter:     filter,
			Sessions:   sessions,
			Collisions: plan.Collisions,
			Force:      force,
			Target:     exporter.Target,
			Exporter:   exporter,
			OnProgress: func(p history.Progress) {
				finished = p.Sessions
				updated, ok := s.applyImportRun(runID, func(run *ImportRun) {
					run.Sessions = base.Sessions + p.Sessions
					run.Imported = base.Imported + p.Imported
					run.Skipped = base.Skipped + p.Skipped
					run.Failed = base.Failed + p.Failed
					if a := run.agentRun(agent); a != nil {
						a.Sessions, a.Imported, a.Skipped, a.Failed = p.Sessions, p.Imported, p.Skipped, p.Failed
					}
				})
				now := s.now()
				if !ok || now.Sub(lastPublished) < importProgressInterval {
					return
				}
				lastPublished = now
				s.hub.broadcast(changeEvent{Import: &updated})
			},
		})
		// Sessions stays at the count the progress callback reported, which is
		// the number of sessions the run finished. result.Sessions is the
		// number it selected, and a cancelled run must keep its partial
		// counters.
		done.Sessions += finished
		done.Imported += result.Imported
		done.Skipped += result.Skipped
		done.Failed += result.Failed
		s.updateImportRun(runID, func(run *ImportRun) {
			run.Imported = done.Imported
			run.Skipped = done.Skipped
			run.Failed = done.Failed
			if a := run.agentRun(agent); a != nil {
				a.Imported, a.Skipped, a.Failed = result.Imported, result.Skipped, result.Failed
			}
			run.Warnings = append(run.Warnings, result.Warnings...)
		})
		for _, warning := range result.Warnings {
			s.logger.Printf("local: history import %s: %s", runID, warning)
		}
		if err != nil {
			s.terminateImport(ctx, runID, finish, err)
			return
		}
		// An import answers an agent's offer, whether it exported turns or
		// found them all already imported. One whose every turn failed does
		// not, so the banner comes back for a retry.
		if result.Failed > 0 && result.Imported == 0 {
			continue
		}
		if err := history.MarkPrompt(agent, history.PromptImported); err != nil {
			s.logger.Printf("local: record import prompt state %s: %v", agent, err)
		}
	}
	if done.Failed > 0 && done.Imported == 0 {
		// Nothing was imported. Reporting that as completed would hide the
		// failure.
		finish(importStatusFailed, fmt.Sprintf("every turn failed to export (%d)", done.Failed))
		return
	}
	finish(importStatusCompleted, "")
}

// terminateImport ends a run as cancelled or failed. A cancelled run keeps its
// partial counters: the ledger recorded every turn already exported, so a rerun
// resumes rather than repeating them.
func (s *Server) terminateImport(ctx context.Context, runID string, finish func(status, message string), err error) {
	if errors.Is(err, context.Canceled) || ctx.Err() != nil {
		finish(importStatusCancelled, "")
		return
	}
	s.logger.Printf("local: history import %s: %v", runID, err)
	finish(importStatusFailed, err.Error())
}

// selectHistorySessions keeps the freshly discovered sessions the request asked
// for and reports how many of its paths are gone. An empty request means every
// discovered session.
func selectHistorySessions(discovered []history.SessionPreview, sourcePaths []string) ([]history.SessionPreview, int) {
	if len(sourcePaths) == 0 {
		return discovered, 0
	}
	want := make(map[string]bool, len(sourcePaths))
	for _, p := range sourcePaths {
		if p = strings.TrimSpace(p); p != "" {
			want[p] = true
		}
	}
	selected := make([]history.SessionPreview, 0, len(discovered))
	seen := make(map[string]bool, len(want))
	for _, sess := range discovered {
		if want[sess.SourcePath] {
			selected = append(selected, sess)
			seen[sess.SourcePath] = true
		}
	}
	return selected, len(want) - len(seen)
}

func (s *Server) handleHistoryRunStatus(w http.ResponseWriter, r *http.Request) {
	run, ok := s.importRunState(r.PathValue("runID"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.writeJSON(w, http.StatusOK, run)
}

// handleHistoryRunCancel stops an active run at the next turn boundary.
// Cancelling a finished run is not an error: the caller wanted it stopped, and
// it is.
//
// The route matches the whole last path segment, so the runID and the action
// are split here: only "<runID>:cancel" is an action this endpoint serves.
func (s *Server) handleHistoryRunCancel(w http.ResponseWriter, r *http.Request) {
	runID, action, ok := strings.Cut(r.PathValue("runAction"), ":")
	if !ok || action != "cancel" {
		http.NotFound(w, r)
		return
	}
	s.importMu.Lock()
	var cancel context.CancelFunc
	var state ImportRun
	found := false
	for _, run := range s.importRuns {
		if run.state.RunID != runID {
			continue
		}
		found = true
		state = run.state
		cancel = run.cancel
		break
	}
	s.importMu.Unlock()
	if !found {
		http.NotFound(w, r)
		return
	}
	if !state.terminal() && cancel != nil {
		cancel()
	}
	s.writeJSON(w, http.StatusAccepted, map[string]any{"run_id": runID, "status": state.Status})
}

// defaultHistoryFilter is the viewer's starting selection: the previous 90 days,
// skipping sessions an agent may still be writing.
func defaultHistoryFilter(now time.Time) history.Filter {
	f := history.NewFilter()
	f.Since = now.Add(-history.DefaultSinceWindow)
	return f
}

// historyAgentsParam resolves the agents a request names: one, several, or,
// with neither, every registered agent. Duplicates collapse, so an agent
// named twice is imported once.
func (s *Server) historyAgentsParam(w http.ResponseWriter, one string, several []string) ([]history.AgentID, bool) {
	raw := several
	if strings.TrimSpace(one) != "" {
		raw = []string{one}
	}
	if len(raw) == 0 {
		return history.AgentIDs(), true
	}
	agents := make([]history.AgentID, 0, len(raw))
	for _, name := range raw {
		agent, ok := history.Resolve(name)
		if !ok {
			http.Error(w, "unknown agent "+strconv.Quote(name), http.StatusBadRequest)
			return nil, false
		}
		if !slices.Contains(agents, agent) {
			agents = append(agents, agent)
		}
	}
	return agents, true
}

func (s *Server) historyFilterFromQuery(w http.ResponseWriter, r *http.Request) (history.Filter, bool) {
	q := r.URL.Query()
	filter := defaultHistoryFilter(s.now())
	var err error
	if filter.Since, err = parseHistoryTime(q.Get("since"), filter.Since); err != nil {
		http.Error(w, "invalid since: "+err.Error(), http.StatusBadRequest)
		return filter, false
	}
	if filter.Until, err = parseHistoryTime(q.Get("until"), time.Time{}); err != nil {
		http.Error(w, "invalid until: "+err.Error(), http.StatusBadRequest)
		return filter, false
	}
	filter.Workspace = strings.TrimSpace(q.Get("workspace"))
	if raw := strings.TrimSpace(q.Get("max_sessions")); raw != "" {
		n, convErr := strconv.Atoi(raw)
		if convErr != nil || n < 0 {
			http.Error(w, "invalid max_sessions: want a non-negative number", http.StatusBadRequest)
			return filter, false
		}
		filter.MaxSessions = n
	}
	return filter, true
}

// parseHistoryTime accepts an RFC3339 timestamp or an empty string, which
// yields fallback.
func parseHistoryTime(raw string, fallback time.Time) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, errors.New("want an RFC 3339 timestamp")
	}
	return t, nil
}

// decodeHistoryBody reads a small JSON body. An empty body is valid and leaves
// the target at its zero value, so a dismissal with no fields still works.
func decodeHistoryBody(r *http.Request, target any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxHookBodyBytes))
	if err := dec.Decode(target); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("decode body: %w", err)
	}
	return nil
}
