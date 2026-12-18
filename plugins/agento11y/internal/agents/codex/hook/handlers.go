package hook

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/codexlog"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/userid"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/guard"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/otel"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/timeutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/useragent"
)

const (
	// otelInstrumentationName is the OTel instrumentation scope name
	// attached to every span and metric this agent emits. Renamed from
	// "sigil-codex" when the three agent plugins consolidated into one
	// binary; dashboards that previously filtered on "sigil-codex" need to
	// update to "agento11y.codex".
	otelInstrumentationName = "agento11y.codex"
	stopExportTimeout       = 20 * time.Second
)

// compactionScanMaxBytes bounds the rollout bytes one Stop reads for
// compactions. It is far above the 32 MiB live budget, so a Stop nearly always
// reads the unread part to its end, and far below Codex's 30 second Stop
// timeout: 512 MiB parse in about a second on a laptop. A variable so tests
// can lower it.
var compactionScanMaxBytes int64 = 512 * 1024 * 1024

// liveScanOptions is [codexlog.LiveScanOptions]. A variable so tests can lower
// the 32 MiB live byte budget without writing rollouts that large.
var liveScanOptions = codexlog.LiveScanOptions

func SessionStart(p Payload, cfg config.Config, logger *log.Logger) {
	if p.SessionID == "" {
		return
	}
	if err := updateSession(p.SessionID, cfg, logger, func(s *fragment.Session) {
		if p.CWD != "" {
			s.Cwd = p.CWD
		}
		if p.Model != "" {
			s.Model = p.Model
		}
		if p.Source != "" {
			s.Source = p.Source
		}
		if p.Source == "clear" {
			s.PendingStartSource = p.Source
		}
		if p.TranscriptPath != "" {
			s.TranscriptPath = p.TranscriptPath
		}
		fragment.TouchSession(s, eventTime(p))
	}); err != nil {
		logger.Printf("sessionStart: save session: %v", err)
	}
	if p.TurnID == "" {
		recordSubagentLink(p.SessionID, p.TranscriptPath, logger)
		return
	}
	recordSubagentLink(p.SessionID, p.TranscriptPath, logger)
	if err := updateCommon(p, cfg, logger, nil); err != nil {
		logger.Printf("sessionStart: update turn: %v", err)
	}
}

// UserPromptSubmit evaluates preflight guards before capturing the prompt.
// On denial it writes a block response, and Codex stops the turn.
func UserPromptSubmit(ctx context.Context, stdout io.Writer, p Payload, cfg config.Config, logger *log.Logger) {
	res := guard.EvaluatePrompt(ctx, cfg.Guards, guard.PromptInput{
		AgentName:      cfg.Agent(),
		ConversationID: guardConversationID(p.SessionID, logger),
		ModelProvider:  mapperutil.InferProvider(p.Model),
		ModelName:      p.Model,
		Prompt:         p.Prompt,
	}, logger)
	if res.Blocked() {
		guard.WritePromptBlock(stdout, res.Reason)
		return
	}

	capturePrompt(p, cfg, logger)
}

func guardConversationID(sessionID string, logger *log.Logger) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	link := fragment.LoadSubagentLinkTolerant(sessionID, logger)
	if link != nil && strings.TrimSpace(link.ParentSessionID) != "" && strings.TrimSpace(link.ParentGenerationID) != "" {
		return strings.TrimSpace(link.ParentSessionID)
	}
	return sessionID
}

func capturePrompt(p Payload, cfg config.Config, logger *log.Logger) {
	if p.SessionID == "" || p.TurnID == "" {
		logger.Print("userPromptSubmit: missing session_id or turn_id")
		return
	}
	if err := updateSession(p.SessionID, cfg, logger, func(s *fragment.Session) {
		if p.TranscriptPath != "" {
			s.TranscriptPath = p.TranscriptPath
		}
		if !metadataOnly(cfg) && s.ConversationTitle == "" {
			s.ConversationTitle = fragment.SessionTitle(p.Prompt)
		}
	}); err != nil {
		logger.Printf("userPromptSubmit: save session: %v", err)
	}
	if err := updateCommon(p, cfg, logger, func(f *fragment.Fragment) {
		if !metadataOnly(cfg) {
			f.Prompt = p.Prompt
		}
	}); err != nil {
		logger.Printf("userPromptSubmit: %v", err)
	}
}

// PostCompact records the trigger and model Codex reports for a compaction,
// by turn id. The compaction itself is read from the rollout and exported on
// the next Stop: a manual /compact runs as a turn of its own that never gets
// a Stop. The hook writes nothing to stdout, so it never stops the compaction.
func PostCompact(p Payload, cfg config.Config, logger *log.Logger) {
	if p.SessionID == "" || p.TurnID == "" {
		logger.Print("postCompact: missing session_id or turn_id")
		return
	}
	if err := updateSession(p.SessionID, cfg, logger, func(s *fragment.Session) {
		if s.Compactions == nil {
			s.Compactions = map[string]fragment.CompactionHook{}
		}
		s.Compactions[p.TurnID] = fragment.CompactionHook{
			Trigger: p.Trigger, Model: p.Model,
			OmitSummary: metadataOnly(cfg) || s.Compactions[p.TurnID].OmitSummary,
		}
		if p.TranscriptPath != "" {
			s.TranscriptPath = p.TranscriptPath
		}
	}); err != nil {
		logger.Printf("postCompact: save session: %v", err)
	}
}

// PreToolUse writes a deny envelope for blocked calls. A transform writes
// allow+updatedInput only for tools other than Memory. A plain allow stays
// silent. The shared guard package owns transport, credentials, failure
// policy and the envelope writers for both Claude Code and Codex.
func PreToolUse(ctx context.Context, stdout io.Writer, p Payload, cfg config.Config, logger *log.Logger) {
	res := guard.EvaluateToolCall(ctx, cfg.Guards, guard.ToolCallInput{
		AgentName:      cfg.Agent(),
		ConversationID: guardConversationID(p.SessionID, logger),
		ToolName:       p.ToolName,
		ToolCallID:     p.ToolUseID,
		ToolInputJSON:  p.ToolInput,
		ModelProvider:  mapperutil.InferProvider(p.Model),
		ModelName:      p.Model,
	}, logger)
	if res.Blocked() {
		guard.WriteHookSpecificOutputDeny(stdout, res.Reason)
		return
	}
	if memorytools.Bind(ctx, stdout, memorytools.Binding{
		Host: "codex", Agent: cfg.Agent(), Session: p.SessionID, Call: p.ToolUseID, Turn: p.TurnID,
		Directory: p.CWD, Tool: p.ToolName, Input: p.ToolInput,
	}, res.UpdatedInputJSON) != memorytools.NotMemory {
		return
	}
	if len(res.UpdatedInputJSON) == 0 {
		return
	}
	// Codex rejects Bash and apply_patch updatedInput without a string
	// command field, which would error the tool call instead of running it.
	// A transform that strips command therefore fails open: keep the
	// original arguments.
	if hasStringCommand(p.ToolInput) && !hasStringCommand(res.UpdatedInputJSON) {
		logger.Printf("guard: tool-call transform for %s dropped: transformed arguments missing string command field", p.ToolUseID)
		return
	}
	guard.WriteHookSpecificOutputUpdatedInput(stdout, res.UpdatedInputJSON)
}

func hasStringCommand(raw json.RawMessage) bool {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false
	}
	_, ok := obj["command"].(string)
	return ok
}

func PostToolUse(p Payload, cfg config.Config, logger *log.Logger) {
	if p.SessionID == "" || p.TurnID == "" {
		logger.Print("postToolUse: missing session_id or turn_id")
		return
	}
	resp := p.ToolResponse
	if len(resp) == 0 {
		resp = p.ToolOutput
	}
	pushes := pushedRefs(p, resp, logger)
	if err := updateCommon(p, cfg, logger, func(f *fragment.Fragment) {
		f.Pushes = autotag.AppendPushes(f.Pushes, pushes)
		status := normalizeStatus(p, resp)
		errMsg := errorMessageForMode(p.Error, cfg.ContentCapture)
		if cfg.ContentCapture != agento11y.ContentCaptureModeFull {
			p.ToolInput = nil
			resp = nil
		}
		duration := p.ToolDurationMs
		if duration == nil {
			duration = p.DurationMs
		}
		f.Tools = append(f.Tools, fragment.ToolRecord{
			ToolName:     p.ToolName,
			ToolUseID:    p.ToolUseID,
			ToolInput:    p.ToolInput,
			ToolResponse: resp,
			Status:       status,
			ErrorMessage: errMsg,
			Cwd:          p.CWD,
			CompletedAt:  eventTime(p),
			DurationMs:   duration,
		})
	}); err != nil {
		logger.Printf("postToolUse: %v", err)
	}
}

// pushedRefs reports the branches a Bash call pushed. Codex fires PostToolUse
// once the command has exited, even when exec_command yielded first and a
// later write_stdin poll saw it finish, and cwd is the call's own workdir, so
// the checkouts already show the push. It returns nil without the repo and
// branch opt-in.
func pushedRefs(p Payload, resp json.RawMessage, logger *log.Logger) []gitbranch.Ref {
	if p.ToolName != "Bash" {
		return nil
	}
	var input struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(p.ToolInput, &input) != nil || !strings.Contains(input.Command, "push") {
		return nil
	}
	if !autotag.PushesEnabled(nil, logger) {
		return nil
	}
	return gitbranch.PushedRefsOrOutput(p.CWD, input.Command, toolOutputText(resp))
}

// toolOutputText is the command output in a Bash tool_response: Codex sends a
// JSON string, and an object's "output" field is read too.
func toolOutputText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var obj struct {
		Output string `json:"output"`
	}
	_ = json.Unmarshal(raw, &obj)
	return obj.Output
}

func Stop(p Payload, cfg config.Config, logger *log.Logger) {
	if p.SessionID == "" || p.TurnID == "" {
		logger.Print("stop: missing session_id or turn_id")
		return
	}
	if err := updateCommon(p, cfg, logger, func(f *fragment.Fragment) {
		f.CompletedAt = eventTime(p)
		f.StopHookActive = p.StopHookActive
		if p.LastAssistantMessage != nil && !metadataOnly(cfg) {
			f.LastAssistantMessage = *p.LastAssistantMessage
		}
	}); err != nil {
		logger.Printf("stop: update: %v", err)
		return
	}
	protocol, err := envconfig.ResolveGenerationTransport()
	if err != nil {
		logger.Printf("stop: generation transport: %v", err)
		markPendingRetry(p.SessionID, p.TurnID, logger)
		return
	}
	if protocol == agento11y.GenerationExportProtocolHTTP {
		envconfig.ApplyLocalAuthPlaceholders()
	}
	if protocol == agento11y.GenerationExportProtocolHTTP && !config.HasCredentials() {
		logger.Print("stop: missing AGENTO11Y_ENDPOINT/AGENTO11Y_AUTH_TENANT_ID; discarding fragment")
		if err := fragment.Delete(p.SessionID, p.TurnID); err != nil {
			logger.Printf("stop: delete fragment: %v", err)
		}
		return
	}
	frag := fragment.LoadTolerant(p.SessionID, p.TurnID, logger)
	if frag == nil {
		logger.Print("stop: no fragment")
		return
	}
	// The deadline starts before the rollout reads, so a long compaction scan
	// comes out of the export's time and the Stop stays inside Codex's
	// 30 second hook timeout.
	ctx, cancel := context.WithTimeout(context.Background(), stopExportTimeout)
	defer cancel()
	subagentLink := resolveSubagentLinkForStop(p, frag, logger)
	tokenSnapshot := tokenSnapshotForStop(p, frag, logger)
	compactions := compactionsForStop(ctx, p, frag, cfg, logger)
	providers := emit.SetupOTel(ctx, p.SessionID, logger)
	if providers != nil {
		defer func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanupCancel()
			if err := providers.Shutdown(cleanupCtx); err != nil {
				logger.Printf("otel: shutdown: %v", err)
			}
		}()
	}
	userID := userid.Resolve()
	client, err := buildClient(cfg, frag.Cwd, userID, providers, logger)
	if err != nil {
		logger.Printf("stop: build client: %v", err)
		markPendingRetry(p.SessionID, p.TurnID, logger)
		return
	}
	clients := map[string]*agento11y.Client{frag.Cwd: client}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		for _, client := range clients {
			_ = client.Shutdown(cleanupCtx)
		}
	}()

	originator := originatorForStop(p, frag, logger)
	// The compactions go first, so the turn links only to one that was sent
	// now or before, never to one that is skipped or failed.
	handledCompactions, linkable := emitCompactions(ctx, client, frag, subagentLink, compactions, cfg, userID, originator, logger)
	parentID := mapper.FollowingCompaction(p.SessionID, p.TurnID, linkable)
	if sess := fragment.LoadSessionTolerant(p.SessionID, logger); sess != nil {
		if sess.LastExportedTurn == "" || sess.LastExportedTurn == p.TurnID {
			// The first turn, also when a Stop hook continues it.
			frag.SessionStartSource = sess.PendingStartSource
		}
		if sess.LastExportedTurn == p.TurnID {
			// Re-export the continued turn with its new answer and tools.
			// A new compaction can be its child, never its new parent.
			parentID = sess.LastTurnCompactionParentID
		}
	}
	mapped := mapper.Map(mapper.Inputs{
		Fragment:            frag,
		SubagentLink:        subagentLink,
		ParentTitle:         parentTitleForLink(subagentLink, logger),
		TokenSnapshot:       tokenSnapshot,
		ContentCapture:      cfg.ContentCapture,
		AgentName:           cfg.Agent(),
		SkipPromptRedaction: cfg.SkipPromptRedaction,
		Originator:          originator,
		UserID:              userID,
		CompactionParentID:  parentID,
	})
	logger.Printf("stop: export id=%s conversation=%s agent=%s model=%s", mapped.Generation.ID, mapped.Generation.ConversationID, mapped.Generation.AgentName, mapped.Generation.Model.Name)
	if err := emitGeneration(ctx, client, frag, mapped, cfg.ContentCapture, logger); err != nil {
		logger.Printf("stop: emit: %v", err)
		markPendingRetry(p.SessionID, p.TurnID, logger)
		return
	}

	// Retry any prior turns flagged for retry on a previous Stop failure.
	// We enqueue them before flushing the clients. Their on-disk fragments
	// are deleted only after their client's Flush succeeds; failed retries
	// stay on disk with PendingRetry set, ready for the next Stop to try again.
	sweptPaths := sweepPendingRetries(ctx, clients, providers, cfg, p.SessionID, p.TurnID, userID, linkable, logger)

	currentFlushed := false
	for cwd, client := range clients {
		if err := client.Flush(ctx); err != nil {
			logger.Printf("stop: agento11y flush: %v", err)
			if cwd == frag.Cwd {
				markPendingRetry(p.SessionID, p.TurnID, logger)
			}
			continue
		}
		for _, path := range sweptPaths[cwd] {
			if err := fragment.DeleteFile(path); err != nil {
				logger.Printf("stop: retry delete %s: %v", path, err)
			}
		}
		if cwd == frag.Cwd {
			currentFlushed = true
		}
	}
	if providers != nil {
		if err := providers.ForceFlush(); err != nil {
			logger.Printf("stop: otel flush: %v", err)
		}
	}
	if !currentFlushed {
		return
	}
	markExported(p.SessionID, p.TurnID, parentID, handledCompactions, cfg, logger)
	if err := fragment.Delete(p.SessionID, p.TurnID); err != nil {
		logger.Printf("stop: delete fragment: %v", err)
		return
	}
	logger.Printf("stop: emitted session=%s turn=%s", p.SessionID, p.TurnID)
}

// markPendingRetry stamps PendingRetry on the on-disk fragment so the next
// successful Stop in the same session will re-emit it. Best-effort: a save
// failure here is logged but doesn't propagate (CleanupStale still bounds
// the file's lifetime).
func markPendingRetry(sessionID, turnID string, logger *log.Logger) {
	err := fragment.Update(sessionID, turnID, logger, func(f *fragment.Fragment) bool {
		if f.PendingRetry {
			return false
		}
		f.PendingRetry = true
		return true
	})
	if err != nil {
		logger.Printf("stop: mark pending retry: %v", err)
	}
}

// sweepPendingRetries enqueues every turn fragment for the session that is
// flagged for retry and returns the paths it enqueued by working directory.
// The caller deletes paths only after their client.Flush succeeds; failed retries keep their
// PendingRetry flag on disk so a later Stop sweeps them again until the 24h
// cleanup expires the file. The current turn (currentTurnID) is skipped
// because the caller emits it inline.
//
// Each swept fragment is mapped with the same subagent-link and
// token-snapshot resolution as the inline path — the fragment carries the
// transcript path and turn id, which is enough for both helpers. Without
// this, retried subagent turns would silently re-export as plain `codex`
// turns with empty token usage.
func sweepPendingRetries(ctx context.Context, clients map[string]*agento11y.Client, providers *otel.Providers, cfg config.Config, sessionID, currentTurnID, userID string, compactions []codexlog.Compaction, logger *log.Logger) map[string][]string {
	currentPath := fragment.FragmentFilePath(sessionID, currentTurnID)
	paths := fragment.ListTurnFiles(sessionID, logger)
	sess := fragment.LoadSessionTolerant(sessionID, logger)
	enqueued := make(map[string][]string)
	for _, path := range paths {
		if path == currentPath {
			continue
		}
		f := fragment.LoadFile(path, logger)
		if f == nil || !f.PendingRetry {
			continue
		}
		client := clients[f.Cwd]
		if client == nil {
			var err error
			client, err = buildClient(cfg, f.Cwd, userID, providers, logger)
			if err != nil {
				logger.Printf("stop: retry build client: %v", err)
				continue
			}
			clients[f.Cwd] = client
		}
		retryPayload := Payload{
			SessionID:      f.SessionID,
			TurnID:         f.TurnID,
			TranscriptPath: f.TranscriptPath,
		}
		subagentLink := resolveSubagentLinkForStop(retryPayload, f, logger)
		tokenSnapshot := tokenSnapshotForStop(retryPayload, f, logger)
		parentID := mapper.FollowingCompaction(f.SessionID, f.TurnID, compactions)
		if sess != nil && sess.LastExportedTurn == f.TurnID {
			// A failed Stop hook continuation of a turn already exported:
			// keep the parent it went out with, as Stop does.
			parentID = sess.LastTurnCompactionParentID
		}
		mapped := mapper.Map(mapper.Inputs{
			Fragment:            f,
			SubagentLink:        subagentLink,
			ParentTitle:         parentTitleForLink(subagentLink, logger),
			TokenSnapshot:       tokenSnapshot,
			ContentCapture:      cfg.ContentCapture,
			SkipPromptRedaction: cfg.SkipPromptRedaction,
			// The name comes from this invocation, not from the turn the
			// fragment was written in. A name changed between turns
			// re-stamps a retried turn with the current one.
			AgentName:          cfg.Agent(),
			UserID:             userID,
			Originator:         originatorForStop(retryPayload, f, logger),
			CompactionParentID: parentID,
		})
		logger.Printf("stop: retry id=%s session=%s turn=%s", mapped.Generation.ID, f.SessionID, f.TurnID)
		if err := emitGeneration(ctx, client, f, mapped, cfg.ContentCapture, logger); err != nil {
			logger.Printf("stop: retry emit session=%s turn=%s: %v", f.SessionID, f.TurnID, err)
			continue
		}
		enqueued[f.Cwd] = append(enqueued[f.Cwd], path)
	}
	return enqueued
}

func tokenSnapshotForStop(p Payload, frag *fragment.Fragment, logger *log.Logger) *codexlog.TokenSnapshot {
	path := firstNonEmpty(frag.TranscriptPath, p.TranscriptPath)
	if path == "" || p.TurnID == "" {
		return nil
	}
	snapshot, ok, err := codexlog.ReadTokenUsageForTurn(path, p.TurnID, liveScanOptions())
	if err != nil {
		logger.Printf("token usage: read %s: %v", path, err)
		return nil
	}
	if !ok {
		logger.Printf("token usage: no attributable snapshot for turn=%s", p.TurnID)
		return nil
	}
	return &snapshot
}

// compactionsForStop returns the session's compactions that are settled but
// not exported yet. It reads only the rollout lines written since the last
// Stop, from the scan state kept in the session, and saves the new state
// before anything is exported: a Stop that fails later keeps the compactions
// it found in ReadyCompactions for the next one. Stop exports them and links
// the turn to the compaction it follows.
//
// The scan reads up to compactionScanMaxBytes, past the live byte budget,
// because the turn being stopped can only get its parent edge now: a
// compaction left for a later Stop is exported there without its next turn
// linking to it. Only a scan that starts over, after the session state was
// lost or on the first Stop of a plugin upgrade, has much to read. Past the
// cap the scan stops, the turn is exported without that edge, and the saved
// position lets the next Stop carry on from there.
func compactionsForStop(ctx context.Context, p Payload, frag *fragment.Fragment, cfg config.Config, logger *log.Logger) []codexlog.Compaction {
	return scanSessionCompactions(ctx, p.SessionID, firstNonEmpty(frag.TranscriptPath, p.TranscriptPath), cfg, compactionScanMaxBytes, p.TurnID, logger)
}

// scanSessionCompactions saves progress and returns compactions ready to
// export. An empty turnID indicates SessionEnd, which also settles pending
// compactions once the scanner catches up with the writer.
func scanSessionCompactions(ctx context.Context, sessionID, path string, cfg config.Config, maxBytes int64, turnID string, logger *log.Logger) []codexlog.Compaction {
	if path == "" {
		return nil
	}
	var scan codexlog.CompactionScan
	var ready []codexlog.Compaction
	sess := fragment.LoadSessionTolerant(sessionID, logger)
	if sess != nil {
		if sess.CompactionScan != nil {
			scan = *sess.CompactionScan
		}
		ready = sess.ReadyCompactions
	}
	opts := liveScanOptions()
	opts.MaxBytes = maxBytes
	found, next, err := codexlog.ScanCompactionsContext(ctx, path, scan, opts)
	if err != nil {
		logger.Printf("compaction: read %s: %v", path, err)
		return ready
	}
	if turnID != "" && next.AtEnd {
		found = append(found, next.StopTurn(turnID)...)
	} else if turnID == "" && next.AtEnd {
		var settled []codexlog.Compaction
		settled, next = codexlog.SettleCompactions(next)
		found = append(found, settled...)
	}
	for _, c := range found {
		// A path change can replay more history than the key cache holds.
		// Only filter rescanned lines, never the pending retry queue.
		if sess != nil && c.Line <= sess.LastCompactionLine && !slices.Contains(sess.ExportedCompactions, c.Key()) {
			continue
		}
		ready = append(ready, c)
	}
	if err := updateSession(sessionID, cfg, logger, func(s *fragment.Session) {
		s.TranscriptPath = path
		s.CompactionScan = &next
		s.ReadyCompactions = ready
	}); err != nil {
		logger.Printf("compaction: save scan state: %v", err)
	}
	return ready
}

// sessionEndTimeout bounds the whole SessionEnd hook: the rollout read, the
// export, the flushes and the shutdowns. Codex kills a SessionEnd hook after
// 3 seconds (codex-rs/hooks/src/events/session_end.rs). A variable so tests
// can shorten it.
var sessionEndTimeout = 2 * time.Second

// SessionEnd exports the compactions no later turn will settle, such as a
// /compact right before exit. Codex runs it when a root thread shuts down,
// after flushing the rollout. Read as far as the deadline allows, settling
// pending compactions only at the end of the rollout. A compaction it
// cannot send stays ready for the next Stop of a resumed session.
func SessionEnd(p Payload, cfg config.Config, logger *log.Logger) {
	if p.SessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionEndTimeout)
	defer cancel()
	sess := fragment.LoadSessionTolerant(p.SessionID, logger)
	if sess == nil {
		return
	}
	frag := &fragment.Fragment{SessionID: p.SessionID, Cwd: p.CWD, TranscriptPath: p.TranscriptPath}
	applySessionDefaults(frag, sess)
	// A resumed session can have more than 32 MiB before its first Stop.
	// Reserve half the hook budget for export, flush and shutdown.
	deadline, _ := ctx.Deadline()
	scanCtx, stopScan := context.WithDeadline(ctx, deadline.Add(-sessionEndTimeout/2))
	defer stopScan()
	protocol, err := envconfig.ResolveGenerationTransport()
	if err != nil {
		logger.Printf("sessionEnd: generation transport: %v", err)
		return
	}
	if protocol == agento11y.GenerationExportProtocolHTTP {
		envconfig.ApplyLocalAuthPlaceholders()
		if !config.HasCredentials() {
			return
		}
	}
	compactions := scanSessionCompactions(scanCtx, p.SessionID, frag.TranscriptPath, cfg, 0, "", logger)
	if len(compactions) == 0 {
		return
	}
	providers := emit.SetupOTel(ctx, p.SessionID, logger)
	if providers != nil {
		defer func() {
			if err := providers.Shutdown(ctx); err != nil {
				logger.Printf("otel: shutdown: %v", err)
			}
		}()
	}
	userID := userid.Resolve()
	client, err := buildClient(cfg, frag.Cwd, userID, providers, logger)
	if err != nil {
		logger.Printf("sessionEnd: build client: %v", err)
		return
	}
	defer func() { _ = client.Shutdown(ctx) }()
	link := resolveSubagentLinkForStop(p, frag, logger)
	handled, _ := emitCompactions(ctx, client, frag, link, compactions, cfg, userID, originatorForStop(p, frag, logger), logger)
	if err := client.Flush(ctx); err != nil {
		logger.Printf("sessionEnd: agento11y flush: %v", err)
		return
	}
	// Marked before the OTel flush, which carries only spans and metrics, so
	// a slow collector cannot cost the mark.
	markExported(p.SessionID, "", "", handled, cfg, logger)
	if err := providers.ForceFlushContext(ctx); err != nil {
		logger.Printf("sessionEnd: otel flush: %v", err)
	}
}

// handledCompaction is a ready compaction this Stop dealt with: enqueued on the
// client (sent), or dropped as already exported or older than the session
// state. Both leave ReadyCompactions once the client flushed.
type handledCompaction struct {
	line   int
	key    string
	turnID string
	sent   bool
}

// emitCompactions records one generation per compaction this session has not
// exported yet. A compaction older than the session state is skipped: the
// state is dropped after a day idle or lost when unreadable, and the rollout
// still holds the compactions of its first life, which were exported then or
// predate this plugin. A failed compaction is logged and retried on the next
// Stop; it never costs the turn its export.
//
// It returns the compactions it handled and, in order, the ones a parent edge
// may point to: sent now or exported before. A compaction whose predecessor in
// a chain is not one of them continues from the turn before instead, and one
// whose turn before is never exported has no parent.
func emitCompactions(ctx context.Context, client *agento11y.Client, frag *fragment.Fragment, link *fragment.SubagentLink, compactions []codexlog.Compaction, cfg config.Config, userID, originator string, logger *log.Logger) (handled []handledCompaction, linkable []codexlog.Compaction) {
	if len(compactions) == 0 {
		return nil, nil
	}
	sess := fragment.LoadSessionTolerant(frag.SessionID, logger)
	exported := map[string]bool{}
	var hooks map[string]fragment.CompactionHook
	var since time.Time
	if sess != nil {
		for _, key := range sess.ExportedCompactions {
			exported[key] = true
		}
		hooks = sess.Compactions
		since = stateSince(sess)
	}
	for _, c := range compactions {
		key := c.Key()
		if exported[key] {
			handled = append(handled, handledCompaction{key: key, turnID: c.TurnID})
			linkable = append(linkable, c)
			continue
		}
		// A PostCompact entry means the hook saw the compaction live, even
		// when it recreated a lost state a moment after the record.
		_, hooked := hooks[c.TurnID]
		if olderThan(c.Timestamp, since) && !hooked {
			handled = append(handled, handledCompaction{key: key, turnID: c.TurnID})
			continue
		}
		if c.PreviousKey != "" && !exported[c.PreviousKey] {
			c.PreviousKey = ""
		}
		// An old turn in a newly instrumented thread has no fragment either.
		if c.PreviousKey == "" && c.PreviousTurnID != "" && c.PreviousTurnID != frag.TurnID &&
			(olderThan(c.PreviousTurnAt, since) || !turnExported(frag.SessionID, c.PreviousTurnID, logger)) {
			c.PreviousTurnID = ""
		}
		h := hooks[c.TurnID]
		mode := cfg.ContentCapture
		if h.OmitSummary {
			mode = agento11y.ContentCaptureModeMetadataOnly
		}
		mapped := mapper.MapCompaction(mapper.CompactionInputs{
			Session:        frag,
			SubagentLink:   link,
			ParentTitle:    parentTitleForLink(link, logger),
			Compaction:     c,
			ContentCapture: mode,
			AgentName:      cfg.Agent(),
			UserID:         userID,
			Originator:     originator,
			Trigger:        h.Trigger,
			HookModel:      h.Model,
		})
		logger.Printf("stop: export compaction id=%s turn=%s", mapped.Generation.ID, c.TurnID)
		if err := emit.Record(ctx, client, mapped.Start, mapped.Generation, nil, nil); err != nil {
			logger.Printf("stop: emit compaction: %v", err)
			continue
		}
		exported[key] = true
		handled = append(handled, handledCompaction{line: c.Line, key: key, turnID: c.TurnID, sent: true})
		linkable = append(linkable, c)
	}
	return handled, linkable
}

// A previous turn whose fragment is still present without a pending
// retry got no Stop, as happens when the user interrupts the turn.
func turnExported(sessionID, turnID string, logger *log.Logger) bool {
	f := fragment.LoadTolerant(sessionID, turnID, logger)
	return f == nil || f.PendingRetry
}

// stateSince is when the session state began: the earlier of SessionStart's
// time and the state's creation. A compaction older than that belongs to a
// life of the session whose state is gone, and was exported then or predates
// the plugin.
func stateSince(sess *fragment.Session) time.Time {
	started := timeutil.ParseTimestamp(sess.StartedAt, time.Time{})
	created := timeutil.ParseTimestamp(sess.CreatedAt, time.Time{})
	if started.IsZero() || (!created.IsZero() && created.Before(started)) {
		return created
	}
	return started
}

func olderThan(timestamp string, since time.Time) bool {
	if since.IsZero() {
		return false
	}
	at := timeutil.ParseTimestamp(timestamp, time.Time{})
	return !at.IsZero() && at.Before(since)
}

// markExported records the turn and compactions a flushed Stop sent, takes
// every handled compaction out of ReadyCompactions, and drops the hook entry
// of a handled compaction's turn once no compaction of that turn is ready or
// pending: a turn can compact more than once, and nothing else reads the
// entry.
func markExported(sessionID, turnID, parentID string, handled []handledCompaction, cfg config.Config, logger *log.Logger) {
	if turnID == "" && len(handled) == 0 {
		return
	}
	if err := updateSession(sessionID, cfg, logger, func(s *fragment.Session) {
		if turnID != "" {
			if s.LastExportedTurn != "" && s.LastExportedTurn != turnID {
				// A later turn: the first one's continuations are over.
				s.PendingStartSource = ""
			}
			s.LastExportedTurn = turnID
			s.LastTurnCompactionParentID = parentID
		}
		done := map[string]bool{}
		for _, c := range handled {
			done[c.key] = true
			if c.sent {
				s.LastCompactionLine = max(s.LastCompactionLine, c.line)
				s.ExportedCompactions = append(s.ExportedCompactions, c.key)
			}
		}
		ready := s.ReadyCompactions[:0]
		waiting := map[string]bool{}
		for _, c := range s.ReadyCompactions {
			if !done[c.Key()] {
				ready = append(ready, c)
				waiting[c.TurnID] = true
			}
		}
		if s.CompactionScan != nil {
			for _, c := range s.CompactionScan.Pending {
				waiting[c.TurnID] = true
			}
		}
		for _, c := range handled {
			if !waiting[c.turnID] {
				delete(s.Compactions, c.turnID)
			}
		}
		s.ReadyCompactions = ready
		if n := len(s.ExportedCompactions) - fragment.MaxExportedCompactions; n > 0 {
			s.ExportedCompactions = append([]string(nil), s.ExportedCompactions[n:]...)
		}
	}); err != nil {
		logger.Printf("stop: mark compactions exported: %v", err)
	}
}

// originatorForStop names the client that wrote the rollout, such as
// "Codex Desktop", so desktop turns can be told apart from cli turns. session_meta
// is the rollout's first record, so the scan stops almost at once.
func originatorForStop(p Payload, frag *fragment.Fragment, logger *log.Logger) string {
	path := firstNonEmpty(frag.TranscriptPath, p.TranscriptPath)
	if path == "" {
		return ""
	}
	meta, _, err := codexlog.ReadSessionMeta(path, liveScanOptions())
	if err != nil {
		logger.Printf("originator: read session meta: %v", err)
		return ""
	}
	return meta.Originator
}

func recordSubagentLink(sessionID, transcriptPath string, logger *log.Logger) *fragment.SubagentLink {
	if sessionID == "" || transcriptPath == "" {
		return nil
	}
	meta, ok, err := codexlog.ReadSessionMeta(transcriptPath, liveScanOptions())
	if err != nil {
		logger.Printf("subagent: read session meta: %v", err)
		return nil
	}
	if !ok || meta.ThreadSource != "subagent" || meta.ParentSessionID == "" {
		return nil
	}
	childSessionID := sessionID
	if childSessionID == "" {
		childSessionID = meta.SessionID
	}
	if childSessionID == "" {
		return nil
	}
	if err := fragment.UpdateSubagentLink(childSessionID, logger, func(link *fragment.SubagentLink) bool {
		link.ParentSessionID = meta.ParentSessionID
		if meta.AgentRole != "" {
			link.AgentRole = meta.AgentRole
		}
		if meta.AgentNickname != "" {
			link.AgentNickname = meta.AgentNickname
		}
		if meta.AgentDepth != 0 {
			link.AgentDepth = meta.AgentDepth
		}
		link.Source = "transcript.session_meta"
		return true
	}); err != nil {
		logger.Printf("subagent: save link: %v", err)
		return nil
	}
	return fragment.LoadSubagentLinkTolerant(childSessionID, logger)
}

func resolveSubagentLinkForStop(p Payload, frag *fragment.Fragment, logger *log.Logger) *fragment.SubagentLink {
	link := fragment.LoadSubagentLinkTolerant(p.SessionID, logger)
	if link == nil && frag.TranscriptPath != "" {
		link = recordSubagentLink(p.SessionID, frag.TranscriptPath, logger)
	}
	if link == nil || link.ParentSessionID == "" || link.ParentGenerationID != "" {
		return link
	}

	parentSession := fragment.LoadSessionTolerant(link.ParentSessionID, logger)
	if parentSession == nil || parentSession.TranscriptPath == "" {
		return link
	}

	spawn, ok, err := codexlog.ResolveSpawnLink(parentSession.TranscriptPath, p.SessionID, liveScanOptions(), mapper.GenerationID)
	if err != nil {
		logger.Printf("subagent: resolve spawn link: %v", err)
		return link
	}
	if !ok {
		return link
	}
	parentSessionID := firstNonEmpty(spawn.ParentSessionID, link.ParentSessionID)
	parentGenerationID := spawn.ParentGenerationID
	if parentGenerationID == "" && parentSessionID != "" && spawn.ParentTurnID != "" {
		parentGenerationID = mapper.GenerationID(parentSessionID, spawn.ParentTurnID)
	}
	if err := fragment.UpdateSubagentLink(p.SessionID, logger, func(link *fragment.SubagentLink) bool {
		link.ParentSessionID = parentSessionID
		link.ParentTurnID = spawn.ParentTurnID
		link.ParentGenerationID = parentGenerationID
		link.SpawnCallID = spawn.SpawnCallID
		if spawn.AgentNickname != "" {
			link.AgentNickname = spawn.AgentNickname
		}
		link.LastResolvedAt = eventTime(p)
		return true
	}); err != nil {
		logger.Printf("subagent: update resolved link: %v", err)
		return link
	}
	return fragment.LoadSubagentLinkTolerant(p.SessionID, logger)
}

func parentTitleForLink(link *fragment.SubagentLink, logger *log.Logger) string {
	if link == nil || link.ParentGenerationID == "" {
		return ""
	}
	parent := fragment.LoadSessionTolerant(link.ParentSessionID, logger)
	if parent == nil {
		return ""
	}
	return parent.ConversationTitle
}

func updateCommon(p Payload, cfg config.Config, logger *log.Logger, mutate func(f *fragment.Fragment)) error {
	return fragment.Update(p.SessionID, p.TurnID, logger, func(f *fragment.Fragment) bool {
		applySessionDefaults(f, fragment.LoadSessionTolerant(p.SessionID, logger))
		if metadataOnly(cfg) {
			f.ConversationTitle, f.Prompt, f.LastAssistantMessage = "", "", ""
			for i := range f.Tools {
				f.Tools[i].ToolInput, f.Tools[i].ToolResponse, f.Tools[i].ErrorMessage = nil, nil, ""
			}
		}
		if p.CWD != "" {
			f.Cwd = p.CWD
		}
		if p.Model != "" {
			f.Model = p.Model
		}
		if p.Source != "" {
			f.Source = p.Source
		}
		if p.TranscriptPath != "" {
			f.TranscriptPath = p.TranscriptPath
		}
		fragment.Touch(f, eventTime(p))
		if mutate != nil {
			mutate(f)
		}
		return true
	})
}

func metadataOnly(cfg config.Config) bool {
	return mapperutil.NormalizePayloadContentMode(cfg.ContentCapture) == agento11y.ContentCaptureModeMetadataOnly
}

// A resumed thread can switch from full capture to metadata only. Strip
// content before saving any new state, including on hooks that don't scan.
func updateSession(id string, cfg config.Config, logger *log.Logger, mutate func(*fragment.Session)) error {
	return fragment.UpdateSession(id, logger, func(s *fragment.Session) bool {
		mutate(s)
		omit := metadataOnly(cfg)
		if omit {
			s.ConversationTitle = ""
		}
		clearSummaries := func(cs []codexlog.Compaction) {
			for i := range cs {
				if omit || s.Compactions[cs[i].TurnID].OmitSummary {
					cs[i].Summary = ""
				}
			}
		}
		clearSummaries(s.ReadyCompactions)
		if scan := s.CompactionScan; scan != nil {
			clearSummaries(scan.Pending)
			// Trailing is only used for linking after a resume. A retry
			// already has its own copy in ReadyCompactions.
			if scan.Trailing != nil {
				scan.Trailing.Summary = ""
			}
		}
		return true
	})
}

func applySessionDefaults(f *fragment.Fragment, s *fragment.Session) {
	if s == nil {
		return
	}
	if f.ConversationTitle == "" {
		f.ConversationTitle = s.ConversationTitle
	}
	if f.Cwd == "" {
		f.Cwd = s.Cwd
	}
	if f.Model == "" {
		f.Model = s.Model
	}
	if f.Source == "" {
		f.Source = s.Source
	}
	if f.TranscriptPath == "" {
		f.TranscriptPath = s.TranscriptPath
	}
}

// buildClient configures export auth and tags for a Codex turn.
func buildClient(cfg config.Config, cwd, userID string, providers *otel.Providers, logger *log.Logger) (*agento11y.Client, error) {
	return emit.NewClient(emit.ClientOptions{
		InstrumentationName: otelInstrumentationName,
		ContentCapture:      cfg.ContentCapture,
		Logger:              logger,
		Providers:           providers,
		UserAgent:           useragent.For("codex"),
		Tags:                autotag.FromEnv(autotag.Inputs{Cwd: cwd, UserID: userID}, logger),
		Auth:                exportAuth(),
	})
}

// exportAuth selects tenant auth when no token is configured.
func exportAuth() agento11y.AuthConfig {
	tenant := envconfig.Getenv("AUTH_TENANT_ID")
	token := envconfig.Getenv("AUTH_TOKEN")
	switch strings.ToLower(envconfig.Getenv("AUTH_MODE")) {
	case "tenant":
		return agento11y.AuthConfig{Mode: agento11y.ExportAuthModeTenant, TenantID: tenant}
	case "bearer":
		return agento11y.AuthConfig{Mode: agento11y.ExportAuthModeBearer, BearerToken: token}
	case "none":
		return agento11y.AuthConfig{Mode: agento11y.ExportAuthModeNone}
	}
	if tenant != "" && token != "" {
		return agento11y.AuthConfig{
			Mode:          agento11y.ExportAuthModeBasic,
			TenantID:      tenant,
			BasicUser:     tenant,
			BasicPassword: token,
		}
	}
	if tenant != "" {
		return agento11y.AuthConfig{
			Mode:     agento11y.ExportAuthModeTenant,
			TenantID: tenant,
		}
	}
	return agento11y.AuthConfig{Mode: agento11y.ExportAuthModeNone}
}

func emitGeneration(ctx context.Context, client *agento11y.Client, frag *fragment.Fragment, mapped mapper.Mapped, mode agento11y.ContentCaptureMode, logger *log.Logger) error {
	// codex never promotes a call error, so callErr is always nil here.
	return emit.Record(ctx, client, mapped.Start, mapped.Generation, nil, func(genCtx context.Context) {
		emitToolSpans(genCtx, client, frag, mapped.Generation, mode, logger)
	})
}

func emitToolSpans(ctx context.Context, client *agento11y.Client, frag *fragment.Fragment, gen agento11y.Generation, mode agento11y.ContentCaptureMode, logger *log.Logger) {
	var red *redact.Redactor
	if mode == agento11y.ContentCaptureModeFull {
		red = redact.New()
	}
	for i := range frag.Tools {
		t := &frag.Tools[i]
		if t.ToolName == "" {
			continue
		}
		startedAt, completedAt := emit.ToolSpanWindow(t.CompletedAt, t.DurationMs, gen.CompletedAt)
		_, rec := client.StartToolExecution(ctx, agento11y.ToolExecutionStart{
			ToolName:        t.ToolName,
			ToolCallID:      t.ToolUseID,
			ToolType:        "function",
			ConversationID:  gen.ConversationID,
			AgentName:       gen.AgentName,
			AgentVersion:    gen.AgentVersion,
			RequestModel:    gen.Model.Name,
			RequestProvider: gen.Model.Provider,
			StartedAt:       startedAt,
		})
		end := agento11y.ToolExecutionEnd{CompletedAt: completedAt}
		if len(t.ToolInput) > 0 && red != nil {
			end.Arguments = redactSpanContent(red, t.ToolInput)
		}
		if len(t.ToolResponse) > 0 && red != nil {
			end.Result = redactSpanContent(red, t.ToolResponse)
		}
		if t.Status == "error" {
			rec.SetExecError(emit.ToolError(t.ErrorMessage))
		}
		rec.SetResult(end)
		rec.End()
		if err := rec.Err(); err != nil {
			logger.Printf("tool span: %v", err)
		}
	}
}

func redactSpanContent(red *redact.Redactor, raw json.RawMessage) string {
	if red == nil || len(raw) == 0 {
		return ""
	}
	return red.ToolPayloadText(raw)
}

func normalizeStatus(p Payload, response json.RawMessage) string {
	if status := normalizeStatusString(p.Status); status != "" {
		return status
	}
	if hasErrorEvidence(p.Error) {
		return "error"
	}
	if status := statusFromToolResponse(response); status != "" {
		return status
	}
	return ""
}

func hasErrorEvidence(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var v any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return true
	}
	return !emptyJSONValue(v)
}

func normalizeStatusString(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "error", "failed", "failure":
		return "error"
	case "completed", "complete", "success", "succeeded", "ok":
		return "completed"
	default:
		return ""
	}
}

func statusFromToolResponse(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	return statusFromValue(v)
}

func statusFromValue(v any) string {
	switch x := v.(type) {
	case map[string]any:
		for _, key := range []string{"status", "state"} {
			if status := normalizeStatusString(stringField(x, key)); status != "" {
				return status
			}
		}
		for _, key := range []string{"is_error", "isError"} {
			if b, ok := boolField(x, key); ok {
				if b {
					return "error"
				}
				return "completed"
			}
		}
		if b, ok := boolField(x, "success"); ok {
			if b {
				return "completed"
			}
			return "error"
		}
		for _, key := range []string{"exit_code", "exitCode"} {
			if code, ok := numberField(x, key); ok {
				if code == 0 {
					return "completed"
				}
				return "error"
			}
		}
		if errValue, ok := x["error"]; ok && errValue != nil {
			if emptyJSONValue(errValue) || statusFromValue(errValue) == "completed" {
				return ""
			}
			return "error"
		}
		if metadata, ok := x["metadata"]; ok {
			if status := statusFromValue(metadata); status != "" {
				return status
			}
		}
	case string:
		return normalizeStatusString(x)
	}
	return ""
}

func emptyJSONValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case string:
		return strings.TrimSpace(x) == ""
	case json.Number:
		f, err := x.Float64()
		return err == nil && f == 0
	case float64:
		return x == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

func boolField(m map[string]any, key string) (bool, bool) {
	v, ok := m[key]
	if !ok {
		return false, false
	}
	b, ok := v.(bool)
	return b, ok
}

func numberField(m map[string]any, key string) (float64, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	default:
		return 0, false
	}
}

func errorMessage(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var obj struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Message != "" {
		return obj.Message
	}
	return string(raw)
}

func errorMessageForMode(raw json.RawMessage, mode agento11y.ContentCaptureMode) string {
	if mode != agento11y.ContentCaptureModeFull {
		return ""
	}
	return redact.New().Redact(errorMessage(raw))
}

func eventTime(p Payload) string {
	if p.Timestamp != "" {
		return p.Timestamp
	}
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
