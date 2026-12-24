// Package claudecode implements the Claude Code agent adapter for the
// consolidated agento11y binary. The dispatcher in cmd/agento11y routes
// `agento11y claude-code hook` here.
package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/skilldetect"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/subagent"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/userid"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/guard"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/emit"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
	"github.com/grafana/agento11y/plugins/agento11y/internal/otel"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/useragent"
	"go.opentelemetry.io/otel/trace"
)

// Version is overridden via -ldflags at build time. The dispatcher prints it
// for --version and passes it through here as the agent version. We accept
// it as a package var so tests can override it freely.
var Version = "dev"

// AgentName is the default agent identity this adapter reports. Stable across
// versions so dashboards survive renames. AGENTO11Y_AGENT_NAME overrides it per
// run; see envconfig.ResolveAgentName.
const AgentName = "claude-code"

func exportConfig(endpoint, tenantID, authToken string) agento11y.GenerationExportConfig {
	return agento11y.GenerationExportConfig{
		Protocol: agento11y.GenerationExportProtocolHTTP,
		Endpoint: emit.ExportEndpointFor(endpoint),
		Headers:  map[string]string{"User-Agent": useragent.For("claude-code")},
		Auth: agento11y.AuthConfig{
			Mode:          agento11y.ExportAuthModeBasic,
			BasicUser:     tenantID,
			BasicPassword: authToken,
			TenantID:      tenantID,
		},
	}
}

// otelInstrumentationName is the OTel instrumentation scope name attached
// to every span and metric this agent emits. Renamed from "sigil-cc" when
// the three agent plugins consolidated into one binary; dashboards that
// previously filtered on "sigil-cc" need to update to "agento11y.claude-code".
const otelInstrumentationName = "agento11y.claude-code"

// transcriptSettleInterval is the poll spacing used while waiting for Claude
// Code to finish flushing a turn to the transcript (see readTranscriptSettled).
const transcriptSettleInterval = 100 * time.Millisecond

// transcriptSettleWindow bounds how long readTranscriptSettled re-reads the
// transcript waiting for the final assistant turn to land on disk. It is a var
// so tests can zero it out and skip the wait. See readTranscriptSettled for why
// the wait exists.
var transcriptSettleWindow = 2 * time.Second

type hookInput struct {
	HookEventName  string          `json:"hook_event_name"`
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	Cwd            string          `json:"cwd,omitempty"`
	Model          string          `json:"model,omitempty"`
	ToolName       string          `json:"tool_name,omitempty"`
	ToolInput      json.RawMessage `json:"tool_input,omitempty"`
	ToolUseID      string          `json:"tool_use_id,omitempty"`
	Prompt         string          `json:"prompt,omitempty"`
	// Source is how SessionStart says the session began (startup, resume,
	// clear, compact).
	Source string `json:"source,omitempty"`
}

// Hook reads a single Claude Code hook payload from stdin, processes it, and
// optionally writes a decision response to stdout. Returns an error only on
// payload-shaped failures the dispatcher should log — runtime telemetry
// errors are logged internally because hooks must never crash the agent.
func Hook(ctx context.Context, stdin io.Reader, stdout io.Writer, logger *log.Logger) error {
	input, err := parseHookInput(stdin)
	if input != nil && input.SessionID != "" && strings.TrimSpace(input.HookEventName) == "SessionEnd" {
		defer discardSessionTools(input.SessionID, logger)
	}
	if err != nil {
		logger.Printf("stdin: %v", err)
		return nil
	}
	logger.Printf("event=%s session=%s transcript=%s", input.HookEventName, input.SessionID, input.TranscriptPath)

	st := state.Load(input.SessionID)

	// One name for both branches below: the guard request and the exported
	// generations have to agree, otherwise a rule scoped to a per-run name
	// never matches the generations that run produces. The binary runs once per
	// hook event, so the name is resolved per invocation and a session that
	// changes the variable mid-run splits across two names.
	resolvedAgentName := envconfig.ResolveAgentName(AgentName)

	// Route lightweight events that do not need real agento11y credentials first.
	// SessionStart only updates local state; PreToolUse calls into the shared
	// guard helper which manages its own credentials, timeouts, and
	// fail-open/closed behaviour. Routing these before the missing-creds
	// gate below means strict guard mode can still deny when SIGIL_* env
	// vars are absent.
	switch strings.TrimSpace(input.HookEventName) {
	case "SessionStart":
		st.Model = strings.TrimSpace(input.Model)
		if input.Source == "clear" && st.StartSource == "" {
			st.StartSource = input.Source
		}
		if err := state.Save(input.SessionID, st); err != nil {
			logger.Printf("save state: %v", err)
		}
		return nil
	case "PreToolUse":
		guardCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		handlePreToolUse(guardCtx, stdout, input, st, resolvedAgentName, logger)
		return nil
	case "UserPromptSubmit":
		guardCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		handleUserPromptSubmit(guardCtx, stdout, input, st, resolvedAgentName, logger)
		return nil
	case "", "Stop", "SessionEnd":
		// Fall through to transcript export below.
	default:
		return nil
	}

	protocol, err := envconfig.ResolveGenerationTransport()
	if err != nil {
		logger.Printf("not exporting: %v", err)
		return nil
	}

	endpoint := envconfig.Getenv("ENDPOINT")
	tenantID := envconfig.Getenv("AUTH_TENANT_ID")
	authToken := envconfig.Getenv("AUTH_TOKEN")

	// A local-mode endpoint never needs real Cloud credentials. The
	// launcher injects placeholders, but a user running the hook
	// directly (e.g. for testing) might leave them empty — fill in
	// stand-ins so the SDK proceeds.
	tenantID, authToken = envconfig.LocalAuthPlaceholders(endpoint, tenantID, authToken)

	missing := envconfig.MissingEnvVars(
		[]string{"AGENTO11Y_ENDPOINT", "AGENTO11Y_AUTH_TENANT_ID", "AGENTO11Y_AUTH_TOKEN"},
		map[string]string{
			"AGENTO11Y_ENDPOINT":       endpoint,
			"AGENTO11Y_AUTH_TENANT_ID": tenantID,
			"AGENTO11Y_AUTH_TOKEN":     authToken,
		},
	)
	if protocol == agento11y.GenerationExportProtocolHTTP && len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "agento11y claude-code: not exporting: missing %s\n", strings.Join(missing, ", "))
		logger.Printf("not exporting: missing %s", strings.Join(missing, ", "))
		return nil
	}

	extraTags := envconfig.ParseExtraTags(envconfig.Getenv("TAGS"))
	userID := userid.Resolve()
	contentMode := envconfig.ResolveContentMode(logger)
	skipPromptRedaction := !envconfig.ResolveRedactInput(logger)

	hookCtx, cancel := context.WithTimeout(ctx, hookExportTimeout)
	defer cancel()
	hookCtx = agento11y.WithUserID(hookCtx, userID)

	otelProviders, err := otel.SetupWithOptions(hookCtx, input.SessionID, otel.Options{GenerationProtocol: protocol})
	if err != nil {
		fmt.Fprintf(os.Stderr, "agento11y claude-code: otel setup failed: %v\n", err)
		logger.Printf("otel setup: %v", err)
		if protocol == agento11y.GenerationExportProtocolOTel {
			return nil
		}
	} else if otelProviders != nil {
		logger.Printf("otel: endpoint=%s", otel.EndpointFromEnv())
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = otelProviders.Shutdown(cleanupCtx)
	}()

	subFiles, err := liveSubagentFiles(input.TranscriptPath, logger)
	if err != nil {
		logger.Printf("list subagent transcripts: %v", err)
		return nil
	}
	initToolState(&st, input.TranscriptPath, subFiles)
	stop := strings.TrimSpace(input.HookEventName) == "Stop"
	sessionEnd := strings.TrimSpace(input.HookEventName) == "SessionEnd"
	readFrom := toolReadOffset(&st, input.TranscriptPath, st.Offset)
	raw, readPos, titles, err := readLiveSettled(hookCtx, input.TranscriptPath, readFrom, st.Offset, stop, logger)
	if err != nil {
		return nil
	}
	// Read every required file before changing checkpoints or exporting parents.
	// SessionEnd has no later retry, so export readable files despite child failures.
	reads, err := readLiveSubagentFiles(subFiles, input.TranscriptPath, &st, logger)
	if err != nil && strings.TrimSpace(input.HookEventName) != "SessionEnd" {
		return nil
	}
	observeTools(&st, input.TranscriptPath, raw, readPos, subFiles)
	for _, item := range reads {
		observeTools(&st, item.path, item.raw, item.readPos, subFiles)
	}
	resolvePendingToolChildren(&st, subFiles)
	var r *redact.Redactor
	if contentMode != agento11y.ContentCaptureModeMetadataOnly {
		r = redact.New()
	}

	opts := mapper.Options{
		SessionID:           input.SessionID,
		Titles:              titles,
		Logger:              logger,
		ExtraTags:           extraTags,
		AgentName:           resolvedAgentName,
		AgentVersion:        envconfig.ResolveAgentVersion(""),
		SkipPromptRedaction: skipPromptRedaction,
		TitleDropped:        contentMode == agento11y.ContentCaptureModeMetadataOnly,
		ContentCapture:      contentMode,
	}
	if autotag.PushesEnabled(nil, logger) {
		// The Stop hook runs at the end of the turn, right after the turn's
		// pushes, so the checkouts still show them.
		opts.PushedRefs = gitbranch.PushedRefsOrOutput
	}

	cfg := agento11y.Config{
		GenerationExport: exportConfig(endpoint, tenantID, authToken),
		// Client tags, so AGENTO11Y_AUTO_CODING_AGENT_TAGS values reach OTel
		// metrics as well as the export. Resolved here rather than at launch so a
		// session the user starts with plain `claude` gets them too.
		Tags: autotag.FromEnv(autotag.Inputs{Cwd: input.Cwd, UserID: userID}, logger),
	}

	if otelProviders != nil {
		cfg.Tracer = otelProviders.Tracer(otelInstrumentationName)
		cfg.Meter = otelProviders.Meter(otelInstrumentationName)
	}

	cfg.ContentCapture = contentMode
	if err := emit.ConfigureGenerationTransport(&cfg, otelProviders, protocol); err != nil {
		logger.Printf("client setup: %v", err)
		return nil
	}
	client := agento11y.NewClient(cfg)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = client.Shutdown(cleanupCtx)
	}()
	clients := newRecordClients(client, cfg, st.MetricsRecorded)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		clients.shutdownQuiet(cleanupCtx)
	}()
	// An export failure keeps the offset, so the next hook sends these records
	// again. Remember the ones whose metrics were delivered, so that hook does
	// not count them a second time.
	exportFailed := func() {
		if otelProviders == nil {
			return // no OTLP endpoint, so no metrics were recorded
		}
		// Send what is still pending. If that fails, an earlier periodic
		// export may still have delivered some records.
		_ = otelProviders.FlushMetrics()
		rememberRecordedMetrics(input.SessionID, clients.keys(otelProviders.MetricsDeliveredAt()), logger)
	}
	t0 := time.Now()
	var exported int

	// Export the unexported transcript one chunk at a time, saving the offset
	// after each, until it is done or half the hook's budget is spent. A long
	// prompt fits in one hook; a backlog too big for one continues on the next.
	for {
		unexported := afterOffset(raw, st.Offset)
		lines, safeOffset, partial := coalesceChunk(unexported, maxTurnsPerHook)
		rawCount := len(unexported)
		parentReady := rawCount > 0 && safeOffset > st.Offset
		switch {
		case parentReady:
			logger.Printf("read %d raw lines", rawCount)
			logger.Printf("coalesced to %d lines, safe offset=%d", len(lines), safeOffset)
		case rawCount > 0:
			logger.Printf("read %d raw lines", rawCount)
			logger.Printf("no completed assistant turn yet; keeping offset=%d", st.Offset)
			lines = nil
		default:
			// Parent already exported; background and nested subagent files may
			// still have new turns (or SessionEnd still has a trailing turn).
			logger.Printf("no new parent turns; checking subagent transcripts")
			lines = nil
		}

		chunkOpts := opts
		chunkOpts.GenerationSources = map[int]transcript.Line{}
		chunkOpts.CompactionsBefore = chunkCompactionsBefore(raw, safeOffset, st.Offset, sessionEnd && !partial)
		var parentGens []agento11y.Generation
		if mapsChunk(parentReady, sessionEnd, titles) {
			chunkOpts.Titles.Compactions = subagent.DropCoveredCompactions(titles.Compactions, subFiles, input.TranscriptPath)
			lines = subagent.DropCoveredSidechain(lines, subFiles, input.TranscriptPath)
			chunkOpts.SuppressSyntheticSubagentToolCallIDs = subagent.SyntheticToolCallIDs(lines, subagent.RefsForFiles(subFiles))
			mapper.RestoreLastTurn(input.TranscriptPath, &st, chunkOpts)
			parentGens, _ = mapper.Process(lines, &st, chunkOpts, r)
		}
		parents := associateTools(&st, input.TranscriptPath, chunkOpts.GenerationSources, parentGens)
		rememberToolChildren(&st, resolvedAgentName)
		chunkReads := reads
		if partial {
			// A subagent whose spawning turn is still in a later chunk has no
			// parent generation to link to yet, and the first write wins.
			chunkReads = spawnedSubagentReads(reads, &st)
		}
		subGens, subParents := liveSubagentGens(input, raw, lines, parentGens, subFiles, chunkReads, &st, chunkOpts, r, logger)
		parents = append(parents, subParents...)
		gens := make([]agento11y.Generation, 0, len(parentGens)+len(subGens))
		gens = append(gens, parentGens...)
		gens = append(gens, subGens...)

		logger.Printf("produced %d generations", len(gens))

		var failedParents []*state.PendingTool
		for i, gen := range gens {
			var parentContext trace.SpanContext
			recordClient, recorded := clients.forRecord(generationRecordKey(gen.ID))
			err := emit.Record(hookCtx, recordClient, generationStart(gen), gen, nil, func(genCtx context.Context) {
				parentContext = trace.SpanContextFromContext(genCtx)
			})
			// The recorder records metrics when it ends, even when it then fails.
			recorded()
			if err != nil {
				logger.Printf("enqueue: %v", err)
				if protocol == agento11y.GenerationExportProtocolOTel {
					// The offset is kept, so a later hook retries this
					// generation and its slash candidates can still
					// resolve — unless the session is ending, when
					// pending tools are discarded and held REPL spans
					// must emit now. State is not saved on this return,
					// so a resumed session could report the load again
					// on the slash span; that beats losing it when the
					// session never resumes.
					if sessionEnd {
						releaseHeldREPLMarks(&st)
					}
					emitPendingTools(hookCtx, clients, &st, contentMode, r)
					exportFailed()
					return nil
				}
				// HTTP moves on: the offset advances past this
				// generation without a retry, so slash candidates
				// parented on it are dropped below when a REPL span
				// they hold can emit and carry the load now.
				failedParents = append(failedParents, parents[i]...)
				continue
			}
			// Record invokes the callback before validation. Failed records must not
			// make their pending tools ready, even if a span context was captured.
			captureToolParent(parents[i], parentContext)
		}
		dropFailedSlashCandidates(&st, failedParents)
		emitPendingTools(hookCtx, clients, &st, contentMode, r)

		if err := clients.flush(hookCtx); err != nil {
			logger.Printf("flush: %v", err)
			exportFailed()
			return nil
		}
		exported += len(gens)

		more := partial && nextChunkAllowed(hookCtx)
		if parentReady {
			st.Offset = safeOffset
		}
		// Every record sent again in this chunk is now exported. Keys for
		// turns still unexported stay: an earlier hook delivered their metrics
		// and a later hook may be the one that sends them.
		if partial {
			st.MetricsRecorded = withoutKeys(st.MetricsRecorded, clients.takeSent())
		} else {
			st.MetricsRecorded = nil
		}
		pruneToolSpawns(&st, input.TranscriptPath)
		if sessionEnd && !more {
			// Final chunk, whether the backlog is done or the budget
			// ran out with some left: no later hook can resolve a
			// held REPL mark, so release it and emit the span with
			// its skill before clearing the pending tools. Doing
			// this after the flush means the state saved below has
			// the tool cursor past the candidate's lines, so a
			// resumed session does not recreate it. Tool spans and
			// their metrics go out through the OTel ForceFlush after
			// the loop, so no second generation flush is needed.
			releaseHeldREPLMarks(&st)
			emitPendingTools(hookCtx, clients, &st, contentMode, r)
			st.Tools.Pending = nil
			st.Tools.Spawns = nil
			st.Tools.CompletedChildren = nil
			// SubagentLastGenerations, SubagentLastModels and SubagentLastAgents
			// stay, like SubagentOffsets: a resumed session can read on in a
			// subagent transcript, and a compaction there links to its last turn.
		}
		// Save before the OTel flush, and after every chunk. The generations
		// are exported, so a slow trace or metric flush, the process being
		// killed, or a later chunk failing must not cost the checkpoint: the
		// next hook would send this chunk again and its fresh meter would
		// count the chunk's tokens a second time.
		if err := state.Save(input.SessionID, st); err != nil {
			logger.Printf("save state: %v", err)
		}
		if !more {
			if partial {
				logger.Printf("backlog: exported through offset=%d of %d, the next hook continues", st.Offset, readPos)
			}
			break
		}
	}
	if otelProviders != nil {
		if err := otelProviders.ForceFlush(); err != nil {
			logger.Printf("otel flush: %v", err)
		}
	}
	logger.Printf("done: %d generations in %s", exported, time.Since(t0))
	return nil
}

// Reload persisted state: failed reads and mapping may mutate working checkpoints.
// A shallow snapshot would share maps and save those uncommitted changes.
func discardSessionTools(sessionID string, logger *log.Logger) {
	persisted := state.Load(sessionID)
	if len(persisted.Tools.Pending) == 0 && len(persisted.Tools.Spawns) == 0 && len(persisted.Tools.CompletedChildren) == 0 {
		return
	}
	persisted.Tools.Pending = nil
	persisted.Tools.Spawns = nil
	persisted.Tools.CompletedChildren = nil
	if err := state.Save(sessionID, persisted); err != nil {
		logger.Printf("discard session tools: %v", err)
	}
}

// handlePreToolUse writes a deny envelope for blocked calls. A transform
// writes allow+updatedInput only for tools other than Memory. A plain allow
// stays silent. The shared guard helper owns transport, credentials, failure
// policy and local-endpoint placeholders for Claude Code, Codex and Copilot.
func handlePreToolUse(ctx context.Context, stdout io.Writer, input *hookInput, st state.Session, agentName string, logger *log.Logger) {
	res := guard.EvaluateToolCall(ctx, envconfig.ResolveGuards(logger), guard.ToolCallInput{
		AgentName:      agentName,
		AgentVersion:   Version,
		ConversationID: input.SessionID,
		ModelProvider:  "anthropic",
		ModelName:      strings.TrimSpace(st.Model),
		ToolName:       strings.TrimSpace(input.ToolName),
		ToolCallID:     strings.TrimSpace(input.ToolUseID),
		ToolInputJSON:  input.ToolInput,
	}, logger)
	if res.Blocked() {
		guard.WriteHookSpecificOutputDeny(stdout, res.Reason)
		return
	}
	switch memorytools.Bind(ctx, stdout, memorytools.Binding{
		Host: "claude-code", Agent: agentName, Session: input.SessionID, Call: input.ToolUseID,
		Directory: input.Cwd, Tool: input.ToolName, Input: input.ToolInput,
	}, res.UpdatedInputJSON) {
	case memorytools.Bound:
		return
	case memorytools.BindFailed:
		if len(res.UpdatedInputJSON) > 0 {
			_ = json.NewEncoder(stdout).Encode(map[string]any{"hookSpecificOutput": map[string]any{
				"hookEventName": "PreToolUse", "updatedInput": res.UpdatedInputJSON,
			}})
		}
	case memorytools.NotMemory:
		if len(res.UpdatedInputJSON) > 0 {
			guard.WriteHookSpecificOutputUpdatedInput(stdout, res.UpdatedInputJSON)
		}
	}
}

// handleUserPromptSubmit writes a block response when a preflight guard denies
// the prompt or fails closed. Claude Code shows the reason and stops the turn.
//
// Prompt capture still happens from the transcript at Stop.
func handleUserPromptSubmit(ctx context.Context, stdout io.Writer, input *hookInput, st state.Session, agentName string, logger *log.Logger) {
	res := guard.EvaluatePrompt(ctx, envconfig.ResolveGuards(logger), guard.PromptInput{
		AgentName:      agentName,
		AgentVersion:   Version,
		ConversationID: input.SessionID,
		ModelProvider:  "anthropic",
		ModelName:      strings.TrimSpace(st.Model),
		Prompt:         input.Prompt,
	}, logger)
	if res.Blocked() {
		guard.WritePromptBlock(stdout, res.Reason)
	}
}

// readTranscriptSettled reads transcript lines from offset and coalesces them
// into complete assistant turns, briefly re-reading to dodge a flush race.
//
// Claude Code fires the Stop hook before the closing assistant turn (and its
// preceding tool_result) is reliably flushed to the JSONL transcript. A single
// read therefore often misses the last turn of a session: the hook coalesces
// only through the prior tool-use turn, advances the offset there, and exits.
// Because export happens solely on Stop/SessionEnd, no later event re-reads the
// turn once it lands, so the final message is lost forever.
//
// To close the race we re-read until the tail no longer looks like an
// assistant turn that is still landing (see tailNeedsSettle) or
// transcriptSettleWindow elapses. The common case (the turn is already fully
// flushed when Stop fires) settles on the first read and adds no latency; only
// a trailing tool_result, a partial assistant line, or a lone prompt awaiting
// its first assistant reply triggers the bounded wait.
//
// A Stop means the turn is over, so on Stop the read also waits until the last
// complete assistant turn ended the turn. Without CLAUDE_CODE_EAGER_FLUSH, a
// headless `claude -p` run fires Stop before its transcript writes land: the
// file may not exist yet, or may end at the turn that called a tool, and the
// SessionEnd that would catch up is cancelled when -p exits.
//
// Returns the coalesced lines, the safe offset, and the raw line count so the
// caller can distinguish "nothing to read" from "read but nothing complete",
// and the title lines Claude Code wrote in the range.
func readTranscriptSettled(ctx context.Context, path string, offset int64, stop bool, logger *log.Logger) ([]transcript.Line, int64, int, transcript.Titles) {
	raw, _, titles, err := readLiveSettled(ctx, path, offset, offset, stop, logger)
	if err != nil {
		return nil, 0, 0, transcript.Titles{}
	}
	lines, safe := mapper.Coalesce(raw)
	return lines, safe, len(raw), titles
}

// mapsChunk reports whether a chunk's parent lines go through the mapper:
// when they hold a whole turn, and at SessionEnd also for compactions alone,
// since a /compact right before /exit has no turn after it.
func mapsChunk(parentReady, sessionEnd bool, titles transcript.Titles) bool {
	return parentReady || sessionEnd && len(titles.Compactions) > 0
}

// chunkCompactionsBefore is the offset before which one export chunk sends
// compactions. Covered sidechain lines are dropped from the chunk, yet the
// offset moves to safeOffset, so compactions up to it go out now; later ones
// wait for the chunk that holds the turns around them.
//
// lastRead is the last chunk of SessionEnd, the session's last read: a
// /compact right before /exit or /clear has no later turn to carry it out. A
// compaction behind a turn the read still holds waits with that turn, so the
// two keep their order. The read can start before the saved offset to replay
// lines for a tracked tool; turns there were exported already and are not
// held.
func chunkCompactionsBefore(raw []transcript.Line, safeOffset, offset int64, lastRead bool) int64 {
	if lastRead {
		return firstHeldTurn(raw, max(safeOffset, offset))
	}
	return safeOffset
}

// hookExportTimeout bounds one Stop or SessionEnd export: reading the
// transcript, mapping it, and sending the generations. It is a var so tests
// can shorten it.
var hookExportTimeout = 10 * time.Second

// maxTurnsPerHook bounds how many assistant turns of the session transcript
// one chunk exports. A session whose offset fell far behind (one that runs for
// weeks, or an older binary that never saved its checkpoint) can hold
// thousands of turns. Exporting all of them at once can overflow the SDK queue
// or run out the hook's 10 s budget before the export finishes, so the offset
// never advances and every Stop sends the same backlog again. The hook exports
// bounded chunks and saves the offset after each, so a chunk that finishes is
// never sent again. It is a var so tests can shrink it.
var maxTurnsPerHook = 200

// nextChunkAllowed reports whether the hook starts another chunk: only while
// at least half its budget is left, so the chunk can finish and save before
// the deadline. It is a var so tests can export one chunk per hook.
var nextChunkAllowed = func(hookCtx context.Context) bool {
	deadline, ok := hookCtx.Deadline()
	return !ok || time.Until(deadline) > hookExportTimeout/2
}

// coalesceChunk is mapper.Coalesce over at most maxTurns assistant turns of
// raw. The cut falls just before an assistant line that starts a new request,
// so every fragment and tool_result of the last kept turn is inside the chunk
// and Coalesce picks the safe offset as it does for a whole read. If the chunk
// holds no complete turn (a tool_result far behind its call), it doubles until
// one completes or the chunk is all of raw. partial reports that turns after
// the returned offset were left for a later hook.
func coalesceChunk(raw []transcript.Line, maxTurns int) (lines []transcript.Line, safeOffset int64, partial bool) {
	for n := max(maxTurns, 1); ; n *= 2 {
		cut := turnChunkEnd(raw, n)
		if cut == len(raw) {
			lines, safeOffset = mapper.Coalesce(raw)
			return lines, safeOffset, false
		}
		if lines, safeOffset = mapper.Coalesce(raw[:cut]); safeOffset > 0 {
			return lines, safeOffset, true
		}
	}
}

// turnChunkEnd returns the index of the assistant line that starts turn
// maxTurns+1 of raw, or len(raw) when raw has no more turns than that. Lines
// sharing a request ID count as one turn.
func turnChunkEnd(raw []transcript.Line, maxTurns int) int {
	var (
		turns   int
		request string
	)
	for i, line := range raw {
		if line.Type != "assistant" {
			continue
		}
		if line.RequestID == "" || line.RequestID != request {
			turns++
			if turns > maxTurns {
				return i
			}
		}
		request = line.RequestID
	}
	return len(raw)
}

// A test seam for transient I/O faults. Each accepted batch feeds both consumers.
var readLiveComplete = transcript.ReadCompleteWithTitles

func readLiveSettled(ctx context.Context, path string, offset, generationOffset int64, stop bool, logger *log.Logger) ([]transcript.Line, int64, transcript.Titles, error) {
	deadline := time.Now().Add(transcriptSettleWindow)
	for {
		raw, pos, titles, err := readLiveComplete(path, offset)
		if err != nil && (!stop || !errors.Is(err, fs.ErrNotExist)) {
			logger.Printf("read transcript: %v", err)
			return nil, offset, transcript.Titles{}, err
		}

		mappingRaw := afterOffset(raw, generationOffset)
		coalesced, safeOffset := mapper.Coalesce(mappingRaw)

		// Settle unless the tail is an assistant turn Claude Code is still
		// flushing. An empty read (redundant Stop/SessionEnd after a prior
		// export) has nothing to wait for, and tailNeedsSettle decides the rest.
		settled := len(mappingRaw) == 0 || !tailNeedsSettle(mappingRaw[len(mappingRaw)-1], safeOffset)
		if stop {
			settled = settled && endsTurn(coalesced)
		} else if settled && len(mappingRaw) > 1 && mappingRaw[len(mappingRaw)-1].EndOffset > safeOffset {
			// A local command needs no reply, but it can follow an assistant
			// turn still being flushed. Wait only for that turn.
			settled = firstHeldTurn(mappingRaw, safeOffset) == math.MaxInt64
		}
		if settled || !time.Now().Before(deadline) {
			if err != nil {
				logger.Printf("read transcript: %v", err)
			}
			return raw, pos, titles, err
		}

		timer := time.NewTimer(transcriptSettleInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return raw, pos, titles, err
		case <-timer.C:
		}
	}
}

// endsTurn reports whether the last coalesced line is an assistant turn that
// ended the turn rather than stopping to call a tool.
func endsTurn(lines []transcript.Line) bool {
	if len(lines) == 0 || lines[len(lines)-1].Type != "assistant" {
		return false
	}
	var msg transcript.AssistantMessage
	return json.Unmarshal(lines[len(lines)-1].Message, &msg) == nil && msg.StopReason != "tool_use"
}

// tailNeedsSettle reports whether the last raw transcript line indicates an
// assistant turn that Claude Code is still flushing, so re-reading may recover
// it. safeOffset is the end of the last complete assistant turn (from Coalesce).
//
//   - Tail is the last complete assistant turn (EndOffset == safeOffset): fully
//     landed, nothing to wait for.
//   - Tail is an assistant line that did not coalesce (no terminal stop_reason):
//     a partial/streaming turn still landing — wait.
//   - Tail is a tool_result: the assistant called a tool and will emit a follow
//     -up turn that has not landed yet — wait (this is the diagnosed bug).
//   - Tail is a plain user prompt: the start of a turn. Wait only when no
//     completed assistant turn has landed in this batch (safeOffset == 0) — that
//     is the symmetric race for a tool-free final turn whose assistant reply is
//     still flushing. When a completed turn precedes the prompt (safeOffset > 0)
//     the prompt belongs to a *future* turn, so the current event already has
//     all it needs and must not block on it.
func tailNeedsSettle(last transcript.Line, safeOffset int64) bool {
	if last.EndOffset == safeOffset || last.IsCompactSummary {
		return false
	}
	if last.Type == "assistant" {
		return true
	}

	var msg transcript.UserMessage
	if err := json.Unmarshal(last.Message, &msg); err != nil {
		// Unknown shape: be conservative and wait rather than risk dropping
		// an assistant turn that is mid-flush behind it.
		return true
	}
	text, blocks, err := transcript.ParseUserContent(msg.Content)
	if err == nil {
		if isInterruptMarker(text) {
			return false
		}
		for _, b := range blocks {
			if b.Type == "tool_result" {
				return len(blocks) != 1 || !isInterruptMarker(b.Content())
			}
			if len(blocks) == 1 && b.Type == "text" && isInterruptMarker(b.Text) {
				return false
			}
		}
	}
	// Local commands (/compact, /exit, /clear) and compact summaries get no
	// answer from the model, so there is nothing to wait for. Waiting here
	// would spend SessionEnd's short hook budget after /compact then /exit,
	// and the compaction it is about to export would be cut off.
	if localCommandRecord(text, blocks) {
		return false
	}
	return safeOffset == 0
}

// localCommandRecord reports whether a user line is the output or caveat
// Claude Code writes around a local command, or the command line of one of
// the local commands that end or reset a session's context: /compact, /clear
// and /exit run in Claude Code and get no answer from the model. Other slash
// commands, skills among them, go to the model and are not local.
func localCommandRecord(text string, blocks []transcript.UserContentBlock) bool {
	name, _ := skilldetect.SlashCommandInBlocks(text, blocks)
	switch name {
	case "compact", "clear", "exit":
		return true
	}
	isOutput := func(s string) bool {
		s = strings.TrimSpace(s)
		return strings.HasPrefix(s, "<local-command-stdout>") || strings.HasPrefix(s, "<local-command-stderr>") || strings.HasPrefix(s, "<local-command-caveat>")
	}
	if isOutput(text) {
		return true
	}
	return slices.ContainsFunc(blocks, func(b transcript.UserContentBlock) bool {
		return b.Type == "text" && isOutput(b.Text)
	})
}

func parseHookInput(r io.Reader) (*hookInput, error) {
	data, err := io.ReadAll(r)
	if err != nil || len(data) == 0 {
		return nil, fmt.Errorf("empty stdin")
	}

	var input hookInput
	if err := json.Unmarshal(data, &input); err != nil {
		return nil, err
	}

	input.SessionID = strings.TrimSpace(input.SessionID)
	input.TranscriptPath = strings.TrimSpace(input.TranscriptPath)
	if input.SessionID == "" || input.TranscriptPath == "" {
		// SessionEnd cleanup still needs the session ID when the transcript path is missing.
		return &input, fmt.Errorf("missing session_id or transcript_path")
	}

	return &input, nil
}

// generationStart projects a mapped generation onto the span seed the SDK
// needs to open the generation span.
//
// StartedAt has to travel with it. When it is zero the SDK stamps the span
// start with time.Now(), while End stamps the span end with the transcript's
// CompletedAt. The hook runs after the turn finished, so the window inverts and
// a trace store renders the unsigned wrap of a negative duration: 2^64
// nanoseconds, or 213504 days.
func generationStart(gen agento11y.Generation) agento11y.GenerationStart {
	return agento11y.GenerationStart{
		ID:                  gen.ID,
		ConversationID:      gen.ConversationID,
		ConversationTitle:   gen.ConversationTitle,
		AgentName:           gen.AgentName,
		AgentVersion:        gen.AgentVersion,
		Mode:                gen.Mode,
		OperationName:       gen.OperationName,
		Model:               gen.Model,
		ParentGenerationIDs: gen.ParentGenerationIDs,
		Tags:                gen.Tags,
		Metadata:            gen.Metadata,
		StartedAt:           gen.StartedAt,
	}
}
