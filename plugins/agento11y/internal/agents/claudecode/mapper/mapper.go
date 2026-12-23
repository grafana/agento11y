package mapper

import (
	"cmp"
	"encoding/json"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/cwdtag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/timeutil"
)

const (
	agentName       = "claude-code"
	maxToolInputLen = mapperutil.MaxToolInputBytes
	maxThinkingLen  = mapperutil.MaxThinkingBytes
	// maxTitleLen caps the conversation title.
	maxTitleLen = 100
)

// Options controls how transcript lines are mapped to generations.
type Options struct {
	SessionID string            // authoritative session ID from the hook input
	Logger    *log.Logger       // debug logger (nil = silent)
	ExtraTags map[string]string // user-supplied tags merged into every generation; built-in keys always win
	// AgentName overrides the exported agent identity. Blank means
	// "claude-code". The history importer leaves it blank on purpose: a
	// backfill cannot reconstruct a past per-run override, and
	// claudeFinalizeSubagentGens matches generations against the product name.
	AgentName string
	// AgentVersion overrides the version the transcript reports when non-empty,
	// so AGENTO11Y_AGENT_VERSION applies to Claude Code as it does to the other
	// plugins. The history importer leaves it blank for the same reason it
	// leaves AgentName blank: a backfill cannot reconstruct a past override.
	AgentVersion string
	// Provider maps a transcript model name to the exported model provider.
	// nil means "anthropic" for every model.
	Provider func(model string) string
	// SkipPromptRedaction exports the user prompt without redaction. The zero
	// value redacts; envconfig.ResolveRedactInput owns the policy.
	SkipPromptRedaction bool
	// SuppressSyntheticSubagentToolCallIDs skips the summary-only generation
	// for an Agent tool result whose full subagent transcript is mapped
	// separately. Live capture sets it when sibling subagent files exist, and
	// leaves it nil when the parent transcript is the only record of the run.
	SuppressSyntheticSubagentToolCallIDs map[string]bool
	// Titles are the title lines the transcript read returned. Process records
	// them in the session state, where a newer one replaces an older one, so
	// the session follows a rename.
	Titles transcript.Titles
	// TitleDropped says the export drops the conversation title, as
	// metadata_only does, so Process titles every generation with the session
	// ID instead of redacting a title no one sees. The zero value redacts.
	TitleDropped bool
	// ContentCapture is the mode the generations are exported with. Process
	// reads it only to leave out the working-directory tag under
	// metadata_only, the unset default included (package cwdtag); the SDK
	// strips the content. The history importer maps at full capture and lets
	// its exporter decide.
	ContentCapture agento11y.ContentCaptureMode
	// GenerationSources optionally records the assistant source line at each
	// output position. Synthetic generations have no entry. Positions, unlike
	// generation IDs, distinguish separate turns that reuse a request ID.
	GenerationSources map[int]transcript.Line
	// PushedRefs, when set, reports the branches a Bash call pushed, from
	// the directory the call ran in, its command and its output. The output
	// is empty when the call's result is not in this batch. Process adds the
	// branches to the generation that made the call, under
	// autotag.KeyPushes. Live capture reads the checkouts; an import can only
	// parse the output, because the checkouts have moved on. nil adds no tag,
	// which is what a session without the repo and branch opt-in gets.
	PushedRefs func(cwd, command, output string) []gitbranch.Ref
	// TrailingCompactions also maps the compactions after the last line
	// passed in. Live capture holds them back until a turn follows, because
	// the offset only moves past complete turns; SessionEnd and the history
	// importer have no later read and set it.
	TrailingCompactions bool
	// Subagent says the lines are a subagent's own transcript. Compaction
	// parents then follow that transcript's turns rather than the main
	// thread's, and the /clear mark stays off: it belongs on the session's
	// own first turn.
	Subagent bool
	// CompactionsBefore is the end of the read this call covers. A
	// compaction before it goes out even when it lies past the last line
	// passed in, because callers drop lines (covered sidechains, uncovered
	// tool lines) from that read and still move the offset to its end. Zero
	// means the end of the last line.
	CompactionsBefore int64
}

// bashCall is a Bash tool call whose result Process has not seen yet.
type bashCall struct {
	gen          int // index of the generation that made the call
	block        int // position of the call in that generation's message
	cwd, command string
	background   bool // run_in_background: answered before the command ends
	sidechain    bool // in a subagent transcript, which may still be running
}

// agent is the base agent name for every generation this run produces: the
// caller's override, or the product name when none was given.
func (o Options) agent() string {
	if n := strings.TrimSpace(o.AgentName); n != "" {
		return n
	}
	return agentName
}

func (o Options) logf(format string, args ...any) {
	if o.Logger != nil {
		o.Logger.Printf(format, args...)
	}
}

func (o Options) provider(model string) string {
	if o.Provider != nil {
		return o.Provider(model)
	}
	return "anthropic"
}

type resultChain struct {
	sidechain bool
	agentID   string
}

type userContext struct {
	prompt      string
	toolResults []agento11y.Message
	// resultsChain is the chain whose result lines toolResults collects, nil
	// once an assistant line follows. Claude Code writes each result of a
	// parallel tool batch on its own line, and all of them answer the same
	// assistant turn.
	resultsChain *resultChain
	// commandTitle is a slash command seen before the conversation has a
	// title. It becomes the title when the model answers it; a local command
	// such as /model answers itself instead and is dropped.
	commandTitle string
}

// Coalesce merges assistant lines sharing the same RequestID into a single
// line with merged content blocks and the final line's metadata. Fragments of
// one response (same RequestID and Anthropic message id) stay in that group
// when a tool_result from a parallel tool call lands between them; Claude
// Code writes that shape in subagent transcripts, and splitting there would
// export two generations that both carry the full input. A later assistant
// line that only reuses the RequestID, with no message id or a different
// one, is a new turn.
//
// It returns only the safe prefix ending at the last complete assistant turn.
// Trailing prompts, tool results, and incomplete assistant fragments are left
// out so the next hook invocation re-reads them from the unchanged offset.
//
// A group with no terminal stop_reason still counts as complete when one of
// its tool_use blocks has a matching tool_result later in the same batch: the
// tool only ran because the assistant message was finished. Claude Code wrote
// stop_reason null on every assistant line from version 2.0.62 to 2.1.63, and
// still does so in subagent transcripts, so without this rule those turns are
// dropped.
func Coalesce(lines []transcript.Line) ([]transcript.Line, int64) {
	return coalesce(lines, coalesceLive)
}

// CoalesceSession is Coalesce for a session that is no longer being written,
// which is what the history importer reads. Every group is complete, including
// a trailing one with no stop_reason and no answered tool call, so the last
// assistant turn of a session is kept rather than left for a next read that
// will never happen.
func CoalesceSession(lines []transcript.Line) []transcript.Line {
	out, _ := coalesce(lines, coalesceSession)
	return out
}

// CoalesceUnmerged is CoalesceSession without merging fragments of one
// Anthropic message across a tool_result. That is how main numbered turns;
// import tests seed a ledger with it so a rerun after the merge keeps those
// identities.
func CoalesceUnmerged(lines []transcript.Line) []transcript.Line {
	out, _ := coalesce(lines, coalesceUnmerged)
	return out
}

// CoalesceGrowing is Coalesce for a subagent transcript that is still being
// written. A tool_result can land in the middle of one Anthropic message
// before the rest of the response exists. Exporting that prefix would send a
// generation whose ID the finished message later reuses, and the first write
// wins. The group is held (offset left before it) until a later assistant
// line arrives or the caller uses CoalesceSession because the subagent has
// finished.
func CoalesceGrowing(lines []transcript.Line) ([]transcript.Line, int64) {
	return coalesce(lines, coalesceGrowing)
}

type coalesceMode int

const (
	coalesceLive coalesceMode = iota
	coalesceSession
	coalesceGrowing
	coalesceUnmerged
)

func coalesce(lines []transcript.Line, mode coalesceMode) ([]transcript.Line, int64) {
	wholeSession := mode == coalesceSession || mode == coalesceUnmerged
	mergeSameMessage := mode != coalesceUnmerged
	var (
		result         = make([]transcript.Line, 0, len(lines))
		pending        []transcript.Line
		held           []transcript.Line
		legacyGroups   int
		heldBreak      bool
		lastSafeLen    int
		lastSafeOffset int64
		answered       = toolResultIDs(lines)
	)

	markSafe := func(offset int64) {
		lastSafeLen = len(result)
		lastSafeOffset = offset
	}

	appendAssistant := func(line transcript.Line) {
		var msg transcript.AssistantMessage
		err := json.Unmarshal(line.Message, &msg)
		if err != nil {
			return
		}
		if msg.StopReason == "" && !wholeSession {
			return
		}
		if line.LegacyGroups < 1 {
			line.LegacyGroups = 1
		}
		result = append(result, line)
		markSafe(line.EndOffset)
	}

	notePending := func(line transcript.Line) {
		if assistantOutputTokens(line) <= 0 {
			pending = append(pending, line)
			return
		}
		if legacyGroups == 0 || heldBreak {
			legacyGroups++
			heldBreak = false
		}
		pending = append(pending, line)
	}

	flush := func(nextStarted bool) {
		if len(pending) == 0 {
			held = nil
			legacyGroups = 0
			heldBreak = false
			return
		}
		last := pending[len(pending)-1]
		var (
			msg      transcript.AssistantMessage
			merged   transcript.Line
			complete bool
		)
		hasStop := json.Unmarshal(last.Message, &msg) == nil && msg.StopReason != ""
		answeredGroup := groupAnswered(pending, answered)
		switch {
		case hasStop:
			merged = mergeAssistantGroup(pending, "")
			complete = true
		case wholeSession:
			inferred := ""
			if answeredGroup {
				inferred = "tool_use"
			}
			merged = mergeAssistantGroup(pending, inferred)
			complete = true
		case answeredGroup && (mode == coalesceLive || nextStarted):
			merged = mergeAssistantGroup(pending, "tool_use")
			complete = true
		}
		if !complete {
			// Incomplete group, or a growing subagent's open message: excluded,
			// offset not advanced; will be re-read next invocation.
			pending = nil
			held = nil
			legacyGroups = 0
			heldBreak = false
			return
		}
		if legacyGroups < 1 {
			legacyGroups = 1
		}
		merged.LegacyGroups = legacyGroups
		result = append(result, merged)
		result = append(result, held...)
		markSafe(last.EndOffset)
		pending = nil
		held = nil
		legacyGroups = 0
		heldBreak = false
	}

	for i, line := range lines {
		if line.Type == "assistant" {
			if line.RequestID == "" {
				flush(true)
				appendAssistant(line)
				continue
			}
			if len(pending) > 0 && pending[0].RequestID != line.RequestID {
				flush(true)
			}
			notePending(line)
			continue
		}

		if mergeSameMessage && len(pending) > 0 && laterFragmentOfSameResponse(lines[i+1:], pending[0]) {
			// A parallel tool_result (or other user line) landed in the
			// middle of this response; keep gathering fragments.
			held = append(held, line)
			heldBreak = true
			continue
		}
		flush(laterAssistant(lines[i+1:]))
		result = append(result, line)
	}
	flush(false)

	if wholeSession {
		// Nothing is held back: there is no next read to pick up a trailing
		// group, and the trailing user lines carry the tool results the mapper
		// turns into subagent generations.
		return result, lastSafeOffset
	}
	return result[:lastSafeLen], lastSafeOffset
}

// laterFragmentOfSameResponse reports whether rest contains another assistant
// fragment of the same Anthropic message. Request ID reuse alone is not
// enough: Claude Code also continues a later turn under the same request ID
// after a tool_result, and those are two generations.
func laterFragmentOfSameResponse(rest []transcript.Line, pending transcript.Line) bool {
	requestID := pending.RequestID
	messageID := assistantMessageID(pending)
	if requestID == "" || messageID == "" {
		return false
	}
	for _, line := range rest {
		if line.Type == "assistant" && line.RequestID == requestID && assistantMessageID(line) == messageID {
			return true
		}
	}
	return false
}

func assistantMessageID(line transcript.Line) string {
	var msg transcript.AssistantMessage
	if err := json.Unmarshal(line.Message, &msg); err != nil {
		return ""
	}
	return strings.TrimSpace(msg.ID)
}

func assistantOutputTokens(line transcript.Line) int64 {
	var msg transcript.AssistantMessage
	if err := json.Unmarshal(line.Message, &msg); err != nil {
		return 0
	}
	return msg.Usage.OutputTokens
}

func laterAssistant(rest []transcript.Line) bool {
	for _, line := range rest {
		if line.Type == "assistant" {
			return true
		}
	}
	return false
}

// mergeAssistantGroup merges one request's assistant fragments into a single
// line. inferredStopReason fills a missing stop_reason; an empty value leaves
// the field as the source wrote it.
func mergeAssistantGroup(lines []transcript.Line, inferredStopReason string) transcript.Line {
	if len(lines) == 1 {
		if inferredStopReason == "" {
			return lines[0]
		}
		return assistantLineWithStopReason(lines[0], inferredStopReason)
	}
	final := lines[len(lines)-1]

	var allBlocks []transcript.ContentBlock
	for _, l := range lines {
		var msg transcript.AssistantMessage
		if err := json.Unmarshal(l.Message, &msg); err != nil {
			continue
		}
		allBlocks = append(allBlocks, msg.Content...)
	}

	var finalMsg transcript.AssistantMessage
	if err := json.Unmarshal(final.Message, &finalMsg); err != nil {
		return final
	}
	finalMsg.Content = allBlocks
	if finalMsg.StopReason == "" {
		finalMsg.StopReason = inferredStopReason
	}
	merged, err := json.Marshal(finalMsg)
	if err != nil {
		return final
	}
	final.Message = merged
	final.AssistantSources = lines
	return final
}

func assistantLineWithStopReason(line transcript.Line, stopReason string) transcript.Line {
	var msg transcript.AssistantMessage
	if err := json.Unmarshal(line.Message, &msg); err != nil || msg.StopReason != "" {
		return line
	}
	msg.StopReason = stopReason
	merged, err := json.Marshal(msg)
	if err != nil {
		return line
	}
	line.Message = merged
	return line
}

// groupAnswered reports whether an assistant group ended in a tool call the
// batch already answers. answered holds every tool_use ID a tool_result refers
// to; a tool_use ID is unique within a session, so a match means this turn's
// call ran, which it can only do once the assistant message is complete.
func groupAnswered(group []transcript.Line, answered map[string]bool) bool {
	if len(answered) == 0 {
		return false
	}
	for _, line := range group {
		if line.Type != "assistant" {
			continue
		}
		var msg transcript.AssistantMessage
		if err := json.Unmarshal(line.Message, &msg); err != nil || msg.StopReason != "" {
			continue
		}
		for _, block := range msg.Content {
			if block.Type == "tool_use" && answered[block.ID] {
				return true
			}
		}
	}
	return false
}

// toolResultIDs collects every tool_use ID answered by a tool_result in lines.
func toolResultIDs(lines []transcript.Line) map[string]bool {
	ids := map[string]bool{}
	for _, line := range lines {
		if line.Type != "user" || line.IsCompactSummary {
			continue
		}
		var msg transcript.UserMessage
		if err := json.Unmarshal(line.Message, &msg); err != nil {
			continue
		}
		_, blocks, err := transcript.ParseUserContent(msg.Content)
		if err != nil {
			continue
		}
		for _, block := range blocks {
			if block.Type == "tool_result" && block.ToolUseID != "" {
				ids[block.ToolUseID] = true
			}
		}
	}
	return ids
}

// agentCall holds the metadata captured from an Agent tool_use block.
type agentCall struct {
	parentGenID  string               // generation that spawned this call
	parentGen    agento11y.Generation // copy for inheriting fields
	subagentType string               // lowercased subagent_type from tool input; empty falls back to "subagent"
}

// Process walks transcript lines and produces Generation records, plus the
// timestamp of every tool_result line keyed by tool call ID. The caller uses
// those timestamps as the end of each execute_tool span; without them a tool
// span has no width, because a tool call and its result live on separate lines.
// A tool call ID is present in that map only when its result line carried a
// parseable timestamp, so a present key always means a usable end time.
// Process records opts.Titles in st, and updates st.Title with the first
// prompt if discovered.
//
// Claude Code subagents do not produce their own lines in the main transcript —
// the only evidence of their execution is the Agent tool_use (spawn) and the
// matching tool_result (output). Process synthesises a generation for each
// completed Agent call so that the agento11y dependency graph can display the
// DAG.
func Process(lines []transcript.Line, st *state.Session, opts Options, r *redact.Redactor) ([]agento11y.Generation, map[string]time.Time) {
	var (
		gens []agento11y.Generation
		uctx userContext
		// toolResultAt records when each tool call's result arrived.
		toolResultAt = map[string]time.Time{}
		// agentCalls indexes Agent tool_use call IDs to the generation that
		// emitted them, so we can synthesise subagent generations when the
		// matching tool_result arrives.
		agentCalls = make(map[string]agentCall)
		// prevAt holds the timestamp of the previous processed line per chain,
		// keyed by line.IsSidechain. A sidechain line belongs to a subagent turn,
		// so the two chains must not hand each other a request time. Claude Code
		// writes sidechain lines to separate subagent transcripts, so on the
		// current format only the main-chain key is ever set.
		prevAt = map[bool]time.Time{}
		// bashCalls indexes Bash calls that may push, so their results can tag
		// the generation that made them.
		bashCalls = map[string]bashCall{}
		// compactions are placed between the turns by file offset. lastMain
		// and lastModel follow the main thread, so a compaction names the
		// turn it summarised after and the first turn after it names the
		// compaction, also when an earlier run exported the compaction.
		compactions   = newCompactionQueue(opts.Titles.Compactions, st)
		lastMain      = st.LastGenerationID
		lastModel     = st.LastModel
		lastAgent     = st.LastAgentName
		pendingParent = pendingCompactionParent(st)
	)
	noteTitles(st, opts.Titles)

	emitCompactions := func(cs []transcript.Compaction) {
		for _, c := range cs {
			model := lastModel
			if model == "" {
				model = st.Model
			}
			parent := lastMain
			if parent == compactionGenerationID(c.Boundary) {
				// The state can still name this compaction as the last
				// generation after its id left the capped exported list; it
				// is never its own parent.
				parent = ""
			}
			gen := compactionGeneration(c, opts, r, parent, model)
			// A subagent's boundary line names no subagent type, so it takes
			// the name of the subagent's turns rather than whatever the
			// spawn call said.
			if opts.Subagent && lastAgent != "" {
				gen.AgentName = lastAgent
			}
			gens = append(gens, gen)
			st.Compaction.End = c.Boundary.EndOffset
			st.ExportedCompactions = rememberCompaction(st.ExportedCompactions, gen.ID)
			lastMain = gen.ID
			pendingParent = gen.ID
		}
	}

	for _, line := range lines {
		emitCompactions(compactions.before(line.StartOffset))
		switch line.Type {
		case "user":
			results := processUserLine(line, &uctx, st, r, opts, toolResultAt)
			tagPushes(gens, line, results, bashCalls, opts)
			// Synthesise subagent generations from Agent tool results.
			gens = append(gens, synthesiseSubagentGens(line, results, agentCalls, opts)...)

		case "assistant":
			uctx.resultsChain = nil
			if st.Title == "" && uctx.commandTitle != "" {
				st.Title = uctx.commandTitle
			}
			if gen, ok := processAssistantLine(line, &uctx, st, opts, r, prevAt[line.IsSidechain]); ok {
				// Index Agent tool calls from this generation's output.
				for _, msg := range gen.Output {
					for _, part := range msg.Parts {
						if part.ToolCall != nil && part.ToolCall.Name == "Agent" {
							var parsed struct {
								SubagentType string `json:"subagent_type"`
							}
							_ = json.Unmarshal(part.ToolCall.InputJSON, &parsed)
							agentCalls[part.ToolCall.ID] = agentCall{
								parentGenID:  gen.ID,
								parentGen:    gen,
								subagentType: strings.ToLower(parsed.SubagentType),
							}
						}
					}
				}
				if opts.Subagent || !line.IsSidechain {
					if pendingParent != "" && len(gen.ParentGenerationIDs) == 0 {
						gen.ParentGenerationIDs = []string{pendingParent}
					}
					pendingParent = ""
					lastMain = gen.ID
					lastModel = gen.Model.Name
					lastAgent = gen.AgentName
				}
				if opts.GenerationSources != nil {
					opts.GenerationSources[len(gens)] = line
				}
				if opts.PushedRefs != nil {
					noteBashCalls(line, len(gens), bashCalls)
				}
				gens = append(gens, gen)
			}
		}

		// Advance the cursor only after the line is handled: an assistant line
		// must not seed its own start, or every window collapses to zero.
		if at := timeutil.ParseTimestamp(line.Timestamp, time.Time{}); !at.IsZero() {
			prevAt[line.IsSidechain] = at
		}
	}

	if opts.TrailingCompactions {
		emitCompactions(compactions.rest())
	} else if opts.CompactionsBefore > 0 {
		emitCompactions(compactions.before(opts.CompactionsBefore))
	} else if len(lines) > 0 {
		emitCompactions(compactions.before(lines[len(lines)-1].EndOffset))
	}
	st.LastGenerationID = lastMain
	st.LastModel = lastModel
	st.LastAgentName = lastAgent
	st.Compaction.Pending = pendingParent != ""
	if len(gens) > 0 && !opts.Subagent {
		noteStartSource(&gens[0], st)
	}

	title := opts.SessionID
	if !opts.TitleDropped {
		title = conversationTitle(st, opts.SessionID, r)
	}
	for i := range gens {
		gens[i].ConversationTitle = title
	}
	tagUnansweredPushes(gens, bashCalls, opts)

	return gens, toolResultAt
}

// noteBashCalls records the Bash calls in an assistant line whose command
// mentions a push. line.CWD is the shell's directory when the call was made:
// Claude Code updates it as the shell changes directory.
func noteBashCalls(line transcript.Line, gen int, calls map[string]bashCall) {
	var msg transcript.AssistantMessage
	if err := json.Unmarshal(line.Message, &msg); err != nil {
		return
	}
	for i, block := range msg.Content {
		if block.Type != "tool_use" || block.Name != "Bash" || block.ID == "" {
			continue
		}
		var input struct {
			Command         string `json:"command"`
			RunInBackground bool   `json:"run_in_background"`
		}
		if json.Unmarshal(block.Input, &input) != nil || !strings.Contains(input.Command, "push") {
			continue
		}
		calls[block.ID] = bashCall{
			gen: gen, block: i, cwd: line.CWD, command: input.Command,
			background: input.RunInBackground, sidechain: line.IsSidechain,
		}
	}
}

// tagPushes adds the branches each answered Bash call pushed to the
// generation that made it.
func tagPushes(gens []agento11y.Generation, line transcript.Line, results []agento11y.Message, calls map[string]bashCall, opts Options) {
	if opts.PushedRefs == nil || len(calls) == 0 {
		return
	}
	for _, msg := range results {
		for _, part := range msg.Parts {
			if part.ToolResult == nil {
				continue
			}
			call, ok := calls[part.ToolResult.ToolCallID]
			if !ok {
				continue
			}
			delete(calls, part.ToolResult.ToolCallID)
			refs := opts.PushedRefs(call.cwd, call.command, part.ToolResult.Content)
			// A call answered from the background, whether it asked to run
			// there or Claude Code moved it there, can still be pushing.
			if call.background || line.ToolUseResult.BackgroundTaskID != "" {
				refs = withoutSHA(refs)
			}
			addPushes(&gens[call.gen], refs)
		}
	}
}

// tagUnansweredPushes resolves the calls whose result is not in this batch.
// Claude Code can fire Stop before the turn's last lines reach the
// transcript, and the coalescer then holds the trailing tool result back for
// the next batch, after this batch has exported the call's generation, so
// waiting for the result would drop the push.
//
// A call in a subagent transcript may still be running, because a background
// subagent can outlive the turn; so can a background call, which is answered
// before its command ends. The checkout is still read, so a finished push is
// not lost, but such a read can come before the command's own commit, when
// the branch may already equal its remote-tracking ref at an older commit.
// Those refs keep the repository and branch and drop the commit. A branch only
// counts once its remote-tracking ref matches, so an unfinished push is missed
// rather than reported wrong. An importer's callback reads only the output, so
// it finds nothing here.
func tagUnansweredPushes(gens []agento11y.Generation, calls map[string]bashCall, opts Options) {
	if opts.PushedRefs == nil {
		return
	}
	pending := slices.SortedFunc(maps.Values(calls), func(a, b bashCall) int {
		return cmp.Or(cmp.Compare(a.gen, b.gen), cmp.Compare(a.block, b.block))
	})
	clear(calls)
	for _, call := range pending {
		refs := opts.PushedRefs(call.cwd, call.command, "")
		if call.background || call.sidechain {
			refs = withoutSHA(refs)
		}
		addPushes(&gens[call.gen], refs)
	}
}

// withoutSHA drops the commits from refs read while their push may still have
// been running.
func withoutSHA(refs []gitbranch.Ref) []gitbranch.Ref {
	out := make([]gitbranch.Ref, len(refs))
	for i, ref := range refs {
		ref.SHA = ""
		out[i] = ref
	}
	return out
}

func addPushes(gen *agento11y.Generation, refs []gitbranch.Ref) {
	if len(refs) == 0 {
		return
	}
	if gen.Tags == nil {
		gen.Tags = map[string]string{}
	}
	gen.Tags[autotag.KeyPushes] = autotag.AppendPushes(gen.Tags[autotag.KeyPushes], refs)
}

// clampSpanStart returns the start of a generation window whose end is fixed at
// completedAt. derivedStart comes from another transcript line, so it is used
// only when it is present and not after completedAt; anything else collapses the
// window to completedAt. Transcript timestamps are optional and not strictly
// monotonic, and a window that inverts reaches the trace store as the unsigned
// wrap of a negative duration instead of a latency.
func clampSpanStart(derivedStart, completedAt time.Time) time.Time {
	if derivedStart.IsZero() || derivedStart.After(completedAt) {
		return completedAt
	}
	return derivedStart
}

// noteTitles records the title lines a transcript read returned. A newer title
// replaces an older one, so the session follows a rename.
func noteTitles(st *state.Session, t transcript.Titles) {
	if t.AI != "" {
		st.AITitle = t.AI
	}
	if t.Custom != "" {
		st.CustomTitle = t.Custom
	}
}

// conversationTitle returns the session title, truncated: the name the user
// gave the session, else the title Claude Code generated for it, else the
// first prompt the user typed. These are the names Claude Code itself lists
// the session under. Falls back to the session ID when none is available (e.g.
// transcript with no user lines processed yet).
//
// The title is redacted before it is cut, because a secret the cut splits no
// longer matches its pattern and its first part would be exported. History
// import passes no redactor, leaving content to its Sanitizer, which only ever
// sees the title already cut; the title is redacted here as the Sanitizer
// redacts. Live capture in metadata_only passes none either, but sets
// Options.TitleDropped, so this is not called.
func conversationTitle(st *state.Session, sessionID string, r *redact.Redactor) string {
	if st == nil {
		return sessionID
	}
	raw := cmp.Or(st.CustomTitle, st.AITitle, st.Title)
	var t string
	if r != nil {
		t = redact.CutTitle(strings.TrimSpace(r.Title(strings.TrimSpace(raw))), maxTitleLen)
	} else {
		t = redact.RedactTitle(raw, maxTitleLen)
	}
	if t == "" {
		return sessionID
	}
	return t
}

// noteTitle records the conversation title from the first user text that is a
// prompt the user typed. Claude Code writes other user text into the
// transcript too, and none of it makes a title:
//
//   - meta lines: the caveat in front of a local command, and the expanded
//     body of a slash command or skill;
//   - sidechain lines: a subagent's prompts, the first of which is the task it
//     was given, not what the session is about;
//   - a slash command's record (<command-name>…). It is held as a candidate,
//     because a command the model answers, such as /doctor or a skill, is what
//     the conversation is about. A local command such as /model writes its
//     <local-command-stdout> next and the candidate is dropped;
//   - the context block the IDE extensions send ahead of the typed prompt,
//     naming the open file (<ide_opened_file>) or selection (<ide_selection>).
func noteTitle(line transcript.Line, text string, uctx *userContext, st *state.Session) {
	if st.Title != "" || line.IsMeta || line.IsSidechain {
		return
	}
	t := strings.TrimSpace(text)
	switch {
	case t == "":
		// A whitespace-only block; taking it would block every later prompt.
	case strings.HasPrefix(t, "<local-command-"):
		uctx.commandTitle = ""
	case strings.HasPrefix(t, "<command-name>"), strings.HasPrefix(t, "<command-message>"):
		uctx.commandTitle = slashCommandTitle(t)
	case strings.HasPrefix(t, "<ide_"):
		// IDE context; the typed prompt follows in the next block.
	default:
		st.Title = text
	}
}

// slashCommandTitle renders a slash command record as the user typed it, for
// example "/model opus" from <command-name>/model</command-name> and
// <command-args>opus</command-args>.
func slashCommandTitle(record string) string {
	name := transcript.TagText(record, "command-name")
	if args := transcript.TagText(record, "command-args"); name != "" && args != "" {
		return name + " " + args
	}
	return name
}

// synthesiseSubagentGens creates a generation for each Agent tool result in
// the user line, using the Agent tool_use input for metadata (model,
// description) and the tool_result content as output.
func synthesiseSubagentGens(line transcript.Line, results []agento11y.Message, calls map[string]agentCall, opts Options) []agento11y.Generation {
	var gens []agento11y.Generation
	for _, msg := range results {
		for _, part := range msg.Parts {
			if part.ToolResult == nil {
				continue
			}
			ac, ok := calls[part.ToolResult.ToolCallID]
			if !ok {
				continue
			}
			if opts.SuppressSyntheticSubagentToolCallIDs[part.ToolResult.ToolCallID] {
				continue
			}

			completedAt := timeutil.ParseTimestamp(line.Timestamp, time.Time{})

			// The subagent ran between the spawning turn's completion and the
			// tool_result that carries its output.
			startedAt := clampSpanStart(ac.parentGen.CompletedAt, completedAt)

			suffix := ac.subagentType
			if suffix == "" {
				suffix = "subagent"
			}

			gen := agento11y.Generation{
				ID:                  subagentGenID(opts.SessionID, part.ToolResult.ToolCallID),
				ConversationID:      opts.SessionID,
				ConversationTitle:   opts.SessionID,
				ParentGenerationIDs: []string{ac.parentGenID},
				AgentName:           opts.agent() + "/" + suffix,
				AgentVersion:        ac.parentGen.AgentVersion,
				EffectiveVersion:    ac.parentGen.EffectiveVersion,
				Mode:                agento11y.GenerationModeSync,
				OperationName:       "generateText",
				Model:               ac.parentGen.Model,
				StopReason:          "end_turn",
				StartedAt:           startedAt,
				CompletedAt:         completedAt,
				Tags:                buildTags(line, true, opts.ExtraTags, opts.ContentCapture),
			}

			// Use the tool result content as the output.
			outputText := part.ToolResult.Content
			if outputText != "" {
				gen.Output = []agento11y.Message{{
					Role:  agento11y.RoleAssistant,
					Parts: []agento11y.Part{{Kind: agento11y.PartKindText, Text: outputText}},
				}}
			}

			gens = append(gens, gen)
		}
	}
	return gens
}

// subagentGenID produces a deterministic generation ID for a synthesised
// subagent generation, namespaced by session and the Agent tool call ID.
func subagentGenID(sessionID, toolCallID string) string {
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte(sessionID+":subagent:"+toolCallID)).String()
}

// processUserLine folds one user line into uctx: a plain prompt, or the tool
// results that answer the previous assistant turn. Every tool result with a
// parseable line timestamp also records it in toolResultAt, so the caller can
// give the execute_tool span a real end time. It returns the line's own tool
// results.
func processUserLine(line transcript.Line, uctx *userContext, st *state.Session, r *redact.Redactor, opts Options, toolResultAt map[string]time.Time) []agento11y.Message {
	// The compact summary is Claude Code's own text, exported as the
	// compaction's output. As a prompt it would replace what the user typed
	// just before an auto-compaction and count as a prompt they never sent.
	if line.IsCompactSummary {
		return nil
	}

	var msg transcript.UserMessage
	if err := json.Unmarshal(line.Message, &msg); err != nil {
		opts.logf("unmarshal user message: %v", err)
		return nil
	}

	text, blocks, err := transcript.ParseUserContent(msg.Content)
	if err != nil {
		opts.logf("parse user content: %v", err)
		return nil
	}

	if text != "" {
		uctx.prompt = text
		uctx.toolResults = nil
		noteTitle(line, text, uctx, st)
		return nil
	}

	// Every tool_result block on this line shares the line's timestamp.
	resultAt := timeutil.ParseTimestamp(line.Timestamp, time.Time{})

	var toolParts []agento11y.Part
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			uctx.prompt = b.Text
			uctx.toolResults = nil
			noteTitle(line, b.Text, uctx, st)
		}
		if b.Type == "tool_result" {
			if b.ToolUseID != "" && !resultAt.IsZero() {
				toolResultAt[b.ToolUseID] = resultAt
			}
			// A tool result has no cap in the transcript; on export it shares
			// the bound every mapper applies, so one large result cannot push
			// the generation past the SDK's payload limit.
			content := ToolResultContent(b, r)
			toolParts = append(toolParts, agento11y.Part{
				Kind: agento11y.PartKindToolResult,
				ToolResult: &agento11y.ToolResult{
					ToolCallID: b.ToolUseID,
					Content:    content,
					IsError:    b.IsError,
				},
			})
		}
	}
	if len(toolParts) == 0 {
		return nil
	}
	chain := resultChain{sidechain: line.IsSidechain, agentID: line.AgentID}
	parts := toolParts
	if uctx.resultsChain != nil && *uctx.resultsChain == chain && len(uctx.toolResults) > 0 {
		parts = slices.Concat(uctx.toolResults[0].Parts, toolParts)
	}
	uctx.toolResults = []agento11y.Message{{
		Role:  agento11y.RoleTool,
		Parts: parts,
	}}
	uctx.resultsChain = &chain
	return []agento11y.Message{{Role: agento11y.RoleTool, Parts: toolParts}}
}

// processAssistantLine maps one coalesced assistant line to a generation.
// requestAt is the timestamp of the previous line on the same chain, zero when
// the batch opens on an assistant line.
func processAssistantLine(line transcript.Line, uctx *userContext, _ *state.Session, opts Options, r *redact.Redactor, requestAt time.Time) (agento11y.Generation, bool) {
	var msg transcript.AssistantMessage
	if err := json.Unmarshal(line.Message, &msg); err != nil {
		opts.logf("unmarshal assistant message: %v", err)
		return agento11y.Generation{}, false
	}

	// Zero-token assistant lines are Claude Code's client-side socket-error
	// recovery markers ("API Error: The socket connection was closed..."),
	// not real LLM turns.
	if msg.Usage.OutputTokens <= 0 {
		return agento11y.Generation{}, false
	}

	isSidechain := line.IsSidechain

	completedAt := timeutil.ParseTimestamp(line.Timestamp, time.Time{})

	// The transcript records no request-start time. The previous line on this
	// chain (the user prompt, or the tool_result that unblocked the turn) is the
	// closest real one.
	startedAt := clampSpanStart(requestAt, completedAt)

	// Anthropic reports input_tokens exclusive of both cache buckets. The OTel
	// GenAI Anthropic page requires gen_ai.usage.input_tokens to cover both
	// buckets as well, which is the inclusive contract the SDK emits.
	inputTokens := msg.Usage.InputTokens + msg.Usage.CacheReadInputTokens + msg.Usage.CacheCreationInputTokens
	usage := agento11y.TokenUsage{
		InputTokens:           inputTokens,
		OutputTokens:          msg.Usage.OutputTokens,
		TotalTokens:           inputTokens + msg.Usage.OutputTokens,
		CacheReadInputTokens:  msg.Usage.CacheReadInputTokens,
		CacheWriteInputTokens: msg.Usage.CacheCreationInputTokens,
		InputSemantics:        agento11y.TokenInputSemanticsInclusive,
	}

	gen := agento11y.Generation{
		ID:                generationID(line),
		ConversationID:    opts.SessionID,
		ConversationTitle: opts.SessionID,
		AgentName:         lineAgentName(line, opts.agent()),
		AgentVersion:      opts.version(line),
		EffectiveVersion:  opts.version(line),
		Mode:              agento11y.GenerationModeSync,
		OperationName:     "generateText",
		Model: agento11y.ModelRef{
			Provider: opts.provider(msg.Model),
			Name:     msg.Model,
		},
		ResponseID:    strings.TrimSpace(line.RequestID),
		ResponseModel: msg.Model,
		Usage:         usage,
		StopReason:    msg.StopReason,
		StartedAt:     startedAt,
		CompletedAt:   completedAt,
		Tags:          buildTags(line, isSidechain, opts.ExtraTags, opts.ContentCapture),
	}

	toolNames := map[string]bool{}
	hasThinking := false

	for _, block := range msg.Content {
		switch block.Type {
		case "tool_use":
			toolNames[block.Name] = true
		case "thinking":
			hasThinking = true
		}
	}

	if len(toolNames) > 0 {
		gen.Tools = buildToolDefs(toolNames)
	}

	if hasThinking {
		gen.ThinkingEnabled = new(true)
	}

	gen.Input = buildInput(uctx, r, opts.SkipPromptRedaction)
	gen.Output = buildOutput(msg.Content, r)

	return gen, true
}

func buildTags(line transcript.Line, subagent bool, extras map[string]string, mode agento11y.ContentCaptureMode) map[string]string {
	if line.GitBranch == "" && line.CWD == "" && line.Entrypoint == "" && !subagent && len(extras) == 0 {
		return nil
	}
	tags := make(map[string]string, 4+len(extras))
	// Extras go in first; built-ins written below overwrite any collisions
	// so user-supplied keys can never shadow git.branch/cwd/entrypoint/subagent.
	maps.Copy(tags, extras)
	if line.GitBranch != "" {
		tags["git.branch"] = line.GitBranch
	}
	cwdtag.Set(tags, line.CWD, mode)
	if line.Entrypoint != "" {
		tags["entrypoint"] = line.Entrypoint
	}
	if subagent {
		tags["subagent"] = "true"
	}
	if len(tags) == 0 {
		return nil
	}
	return tags
}

// lineAgentName names the agent that produced a turn. base is the resolved
// agent name for the run. A sidechain line ran inside a subagent, so its type
// is appended ("claude-code/general-purpose") and the turn is attributable to
// that subagent rather than the main thread.
func lineAgentName(line transcript.Line, base string) string {
	if !line.IsSidechain {
		return base
	}
	suffix := strings.ToLower(strings.TrimSpace(line.AttributionAgent))
	if suffix == "" {
		return base
	}
	return base + "/" + suffix
}

func buildToolDefs(names map[string]bool) []agento11y.ToolDefinition {
	keys := make([]string, 0, len(names))
	for name := range names {
		keys = append(keys, name)
	}
	return mapperutil.SortedToolDefinitions(keys)
}

func buildInput(uctx *userContext, r *redact.Redactor, skipPromptRedaction bool) []agento11y.Message {
	if len(uctx.toolResults) > 0 {
		return uctx.toolResults
	}
	if uctx.prompt == "" {
		return nil
	}
	text := uctx.prompt
	if r != nil && !skipPromptRedaction {
		text = r.Prompt(text)
	}
	return []agento11y.Message{{
		Role: agento11y.RoleUser,
		Parts: []agento11y.Part{{
			Kind: agento11y.PartKindText,
			Text: text,
		}},
	}}
}

func buildOutput(blocks []transcript.ContentBlock, r *redact.Redactor) []agento11y.Message {
	var parts []agento11y.Part

	for _, block := range blocks {
		switch block.Type {
		case "text":
			text := block.Text
			if r != nil {
				text = r.AssistantText(text)
			}
			parts = append(parts, agento11y.Part{
				Kind: agento11y.PartKindText,
				Text: text,
			})

		case "thinking":
			// A block with no reasoning text exports nothing;
			// ThinkingEnabled still records that the model thought.
			if strings.TrimSpace(block.Thinking) == "" {
				continue
			}
			text := block.Thinking
			if r != nil {
				text = r.Thinking(text)
			}
			parts = append(parts, agento11y.Part{
				Kind:     agento11y.PartKindThinking,
				Thinking: mapperutil.BoundText(text, maxThinkingLen),
			})

		case "tool_use":
			inputJSON := ToolInputJSON(block, r)
			parts = append(parts, agento11y.Part{
				Kind: agento11y.PartKindToolCall,
				ToolCall: &agento11y.ToolCall{
					ID:        block.ID,
					Name:      block.Name,
					InputJSON: inputJSON,
				},
			})
		}
	}

	if len(parts) == 0 {
		return nil
	}

	return []agento11y.Message{{
		Role:  agento11y.RoleAssistant,
		Parts: parts,
	}}
}

// ToolInputJSON shares generation redaction and size limits with delayed tool spans.
// Truncation changes JSON objects and arrays into JSON strings.
func ToolInputJSON(block transcript.ContentBlock, r *redact.Redactor) json.RawMessage {
	return truncateJSON(block, maxToolInputLen, r)
}

// ToolResultContent shares generation redaction and size limits with delayed tool spans.
func ToolResultContent(block transcript.UserContentBlock, r *redact.Redactor) string {
	content := block.Content()
	if r != nil {
		content = r.ToolPayload(content)
	}
	return mapperutil.BoundText(content, mapperutil.MaxToolResultBytes)
}

// truncateJSON redacts and truncates tool input JSON. When truncation occurs,
// the result is wrapped as a JSON string (type changes from the original
// object/array to string).
//
// Redaction is full strength, like every other plugin's tool arguments. It used
// to be tier 1 only, on the grounds that tier 2 would mangle the JSON; it does
// not, because the tier 2 key/value patterns keep the key and the quotes and
// rewrite only the value.
func truncateJSON(block transcript.ContentBlock, maxLen int, r *redact.Redactor) json.RawMessage {
	raw := block.Input
	if len(raw) == 0 {
		return raw
	}

	if r != nil {
		raw = r.ToolPayloadJSON(raw)
	}
	if len(raw) > maxLen && (block.Name == "Agent" || block.Name == "Task") {
		raw = backgroundFlagFirst(raw)
	}
	return mapperutil.BoundJSON(raw, maxLen)
}

// A long prompt can push run_in_background past the cut. The viewer needs
// the flag to distinguish a parent waiting for a child from two agents working.
func backgroundFlagFirst(raw json.RawMessage) json.RawMessage {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil || len(args) < 2 {
		return raw
	}
	flag := string(args["run_in_background"])
	if flag != "true" && flag != "false" {
		return raw
	}
	delete(args, "run_in_background")
	rest, err := json.Marshal(args)
	if err != nil {
		return raw
	}
	return append([]byte(`{"run_in_background":`+flag+`,`), rest[1:]...)
}

// GenerationID is the ID the mapper gives the generation of an assistant line,
// so a caller can reserve the IDs of turns it has not mapped yet.
func GenerationID(line transcript.Line) string {
	return generationID(line)
}

// generationID produces a deterministic UUID v5 from transcript data.
// Uses RequestID when available (shared across streaming fragments),
// falling back to UUID for backward compatibility.
func generationID(line transcript.Line) string {
	key := line.RequestID
	if key == "" {
		key = line.UUID
	}
	name := line.SessionID + ":" + key
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte(name)).String()
}

// version returns the exported agent version: the override when one was
// given, otherwise the version the transcript line reports.
func (opts Options) version(line transcript.Line) string {
	if opts.AgentVersion != "" {
		return opts.AgentVersion
	}
	return line.Version
}
