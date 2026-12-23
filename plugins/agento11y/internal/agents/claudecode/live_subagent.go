package claudecode

import (
	"encoding/json"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/subagent"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
)

type liveSubagentRead struct {
	path       string
	raw        []transcript.Line
	readPos    int64
	unreadTail bool
	// compactions are the subagent's own compaction boundaries in the read.
	// Claude Code compacts a subagent's context on its own and logs it in the
	// subagent transcript.
	compactions []transcript.Compaction
}

// liveSubagentFiles lists sibling subagent transcripts of the session file the
// hook received. A hook that already points at a subagent file still walks the
// parent session's subagents/ tree so nested children are found.
func liveSubagentFiles(sessionPath string, logger *log.Logger) ([]string, error) {
	files, err := subagent.Files(subagentSessionPath(sessionPath))
	if err != nil {
		return nil, err
	}
	if len(files) > 0 && logger != nil {
		logger.Printf("found %d subagent transcripts", len(files))
	}
	return files, nil
}

// subagentSessionPath maps a per-subagent transcript back to the session
// JSONL that sits beside the subagents/ directory.
func subagentSessionPath(path string) string {
	if !subagent.IsTranscript(path) {
		return path
	}
	slash := filepath.ToSlash(path)
	sessionDir, _, ok := strings.Cut(slash, "/subagents/")
	if !ok {
		return path
	}
	sessionDir = filepath.FromSlash(sessionDir)
	return filepath.Join(filepath.Dir(sessionDir), filepath.Base(sessionDir)+".jsonl")
}

// All reads finish before mapping or export. On Stop, an unreadable child must not
// cost its parent checkpoint and the only recoverable generation span context.
func readLiveSubagentFiles(files []string, parent string, st *state.Session, normalize func([]transcript.Line), logger *log.Logger) ([]liveSubagentRead, error) {
	queue := slices.Clone(files)
	slices.SortFunc(queue, func(a, b string) int {
		return strings.Count(a, string(filepath.Separator)) - strings.Count(b, string(filepath.Separator))
	})
	seen := map[string]bool{toolPath(parent): true}
	var reads []liveSubagentRead
	var readErr error
	for _, path := range queue {
		canonical := toolPath(path)
		if seen[canonical] {
			continue
		}
		seen[canonical] = true
		offset := toolReadOffset(st, path, st.SubagentOffsets[subagent.FileKey(path)])
		raw, pos, titles, err := readLiveComplete(path, offset)
		if err == nil && normalize != nil {
			normalize(raw)
		}
		var size int64
		if err == nil {
			var info os.FileInfo
			info, err = os.Stat(path)
			if err == nil {
				size = info.Size()
			}
		}
		if err != nil {
			if logger != nil {
				logger.Printf("read subagent transcript %s: %v", path, err)
			}
			readErr = err
			continue
		}
		reads = append(reads, liveSubagentRead{path: path, raw: raw, readPos: pos, unreadTail: size > pos, compactions: titles.Compactions})
	}
	return reads, readErr
}

// spawnedSubagentReads keeps the subagent transcripts whose spawning parent
// turn has been mapped, so their first generation can link to it. The hook
// uses it while parent turns remain for a later chunk: a subagent mapped
// before its spawn is exported unlinked, and its offset moves past the
// generation that needed the link.
func spawnedSubagentReads(reads []liveSubagentRead, st *state.Session) []liveSubagentRead {
	var out []liveSubagentRead
	for _, item := range reads {
		if st.SubagentParents[subagent.FileKey(item.path)] != "" {
			out = append(out, item)
		}
	}
	return out
}

// parentTurnIDs lists the generation IDs of the session transcript's own
// assistant lines in raw. Sidechain copies of a subagent that has its own
// transcript are left out, as the parent mapping leaves them out.
func parentTurnIDs(raw []transcript.Line, files []string, path string) []string {
	var ids []string
	for _, line := range subagent.DropCoveredSidechain(raw, files, path) {
		if line.Type == "assistant" {
			ids = append(ids, mapper.GenerationID(line))
		}
	}
	return ids
}

// liveSubagentGens incrementally maps sibling and nested subagent transcripts
// and attaches new turns to the parent session. Each file resumes from the
// byte offset stored in st so a background agent that keeps writing after its
// first tool_result is not snapshotted once and then ignored.
func liveSubagentGens(input *hookInput, parentRaw, parentLines []transcript.Line, parentGens []agento11y.Generation, files []string, reads []liveSubagentRead, st *state.Session, opts mapper.Options, r *redact.Redactor, logger *log.Logger) ([]agento11y.Generation, [][]*state.PendingTool) {
	if len(reads) == 0 {
		return nil, nil
	}
	if st.SubagentOffsets == nil {
		st.SubagentOffsets = map[string]int64{}
	}
	sessionEnd := strings.TrimSpace(input.HookEventName) == "SessionEnd"
	blockingDone := subagent.CompletedKeys(blockingToolLines(st, input.TranscriptPath, uncoveredToolLines(parentRaw, files, input.TranscriptPath)), files)
	maps.Copy(blockingDone, st.Tools.CompletedChildren)
	for _, item := range reads {
		for key, done := range subagent.CompletedKeys(blockingToolLines(st, item.path, uncoveredToolLines(item.raw, files, item.path)), files) {
			if done {
				blockingDone[key] = true
			}
		}
	}
	st.Tools.CompletedChildren = blockingDone
	ids := subagent.NewIDs()
	// Every parent turn of the read, not only the chunk mapped now. A parent
	// turn in a later chunk is exported after this subagent, and the first
	// write of an ID wins, so taking its ID here would lose that turn.
	ids.Reserve(parentTurnIDs(parentRaw, files, input.TranscriptPath))
	ids.Observe(parentGens)
	mapped := []subagent.Transcript{{Path: input.TranscriptPath, Lines: parentLines, Gens: parentGens}}
	sources := []map[int]transcript.Line{nil}
	for _, item := range reads {
		key := subagent.FileKey(item.path)
		raw := afterOffset(item.raw, st.SubagentOffsets[key])
		var lines []transcript.Line
		var next int64
		wholeFile := false
		// Completion cannot finalize a prefix while a later fragment is still
		// unread: that fragment may reuse the prefix's generation ID.
		if (sessionEnd || blockingDone[key]) && !item.unreadTail {
			lines = mapper.CoalesceSession(raw)
			next = item.readPos
			wholeFile = true
			delete(st.Tools.CompletedChildren, key)
		} else {
			lines, next = mapper.CoalesceGrowing(raw)
			if next == 0 {
				// No complete turn yet. SessionEnd still sends the read's
				// compactions; the offset stays where it was.
				if !sessionEnd || len(item.compactions) == 0 {
					continue
				}
				next = st.SubagentOffsets[key]
			}
		}
		lines = uncoveredToolLines(lines, files, item.path)
		subSt := *st
		// The subagent's compactions are filtered and linked against its own
		// transcript: its exported offset, its last turn and model.
		subSt.Offset = st.SubagentOffsets[key]
		subSt.Compaction = st.SubagentCompactions[key]
		subSt.LastGenerationID = st.SubagentLastGenerations[key]
		subSt.LastModel = st.SubagentLastModels[key]
		subSt.LastAgentName = st.SubagentLastAgents[key]
		subSt.ExportedCompactions = slices.Clone(st.ExportedCompactions)
		subOpts := opts
		subOpts.Titles = transcript.Titles{Compactions: subagent.DropCoveredCompactions(item.compactions, files, item.path)}
		subOpts.Subagent = true
		// When the whole file is consumed the offset moves to its end, so a
		// compaction after its last turn has no later read either.
		subOpts.TrailingCompactions = wholeFile
		subOpts.CompactionsBefore = next
		if sessionEnd && !wholeFile {
			// SessionEnd is the last read even when the file ends in a
			// half-written line, so its compactions go out now, but only up to
			// the first turn the read still holds: a compaction after that
			// turn waits with it, so the two keep their order on a resumed
			// read. ExportedCompactions keeps that read from sending one twice.
			subOpts.CompactionsBefore = firstHeldTurn(raw, next)
			if finished, end := interruptedPrefix(raw, next, subOpts.CompactionsBefore, subOpts.Titles.Compactions); end > next {
				lines, next = uncoveredToolLines(finished, files, item.path), end
			}
		}
		subOpts.GenerationSources = map[int]transcript.Line{}
		subOpts.SuppressSyntheticSubagentToolCallIDs = subagent.SyntheticToolCallIDs(lines, subagent.RefsForFiles(files))
		mapper.RestoreLastTurn(item.path, &subSt, subOpts)
		gens, _ := mapper.Process(lines, &subSt, subOpts, r)
		st.ExportedCompactions = subSt.ExportedCompactions
		if subSt.Compaction.End > 0 {
			if st.SubagentCompactions == nil {
				st.SubagentCompactions = map[string]state.CompactionProgress{}
			}
			st.SubagentCompactions[key] = subSt.Compaction
		}
		// Remember the last turn under the ID it is exported with: Unique may
		// rename it, and a compaction in the next hook links to that ID.
		last := lastGenerationIndex(gens, subSt.LastGenerationID)
		ids.Unique(gens)
		lastID := subSt.LastGenerationID
		if last >= 0 {
			lastID = gens[last].ID
		}
		rememberSubagentTurn(st, key, lastID, subSt.LastModel, subSt.LastAgentName)
		mapped = append(mapped, subagent.Transcript{Path: item.path, Lines: lines, Gens: gens})
		sources = append(sources, subOpts.GenerationSources)
		st.SubagentOffsets[key] = next
		if logger != nil {
			logger.Printf("mapped %d generations from subagent transcript %s", len(gens), item.path)
		}
	}
	base := strings.TrimSpace(opts.AgentName)
	if base == "" {
		base = AgentName
	}
	for i, p := range mapped[1:] {
		rememberMappedToolChildren(st, p.Path, sources[i+1], p.Gens, base)
	}
	parents := subagent.ParentMap(nil, subagent.RefsForFiles(files)).WithFallback(st.SubagentParents, st.SubagentNames)
	var out []agento11y.Generation
	var associated [][]*state.PendingTool
	for i, p := range mapped[1:] {
		subagent.Finalize(p.Path, p.Gens, parents, input.SessionID, base)
		associated = append(associated, associateTools(st, p.Path, sources[i+1], p.Gens)...)
		out = append(out, p.Gens...)
	}
	rememberToolChildren(st, base)
	return out, associated
}

// A later whole-file read would export an interrupted assistant without
// a stop reason. Finish it before its compaction now, leaving any following
// prompt or result for the resume. Include results when inferring tool_use.
func interruptedPrefix(raw []transcript.Line, next, held int64, cs []transcript.Compaction) ([]transcript.Line, int64) {
	for _, c := range slices.Backward(cs) {
		if c.Boundary.StartOffset >= held {
			continue
		}
		if c.Boundary.StartOffset <= next {
			break
		}
		end := 0
		for end < len(raw) && raw[end].StartOffset < c.Boundary.StartOffset {
			end++
		}
		finished := mapper.CoalesceSession(raw[:end])
		for i, l := range slices.Backward(finished) {
			if l.Type == "assistant" && l.EndOffset > next {
				return finished[:i+1], l.EndOffset
			}
		}
		break
	}
	return nil, next
}

// firstHeldTurn returns the offset of the first assistant line at or after
// next that the read still holds as a turn being written, or math.MaxInt64
// when there is none. Compactions before it may go out at SessionEnd.
//
// An assistant line counts only when no new exchange follows it. An answer
// the user interrupted keeps no stop reason forever, but Claude Code writes
// the interrupt marker after it, so a prompt or the marker means that answer
// is over. A plain tool result does not: Claude Code often writes a tool call
// without a stop reason, its result follows, and the model goes on in a later
// assistant line, which the read waits for. An interrupted tool call gets a
// tool result carrying the marker. The compact summary and local-command
// records are bookkeeping around a compaction and do not count. A held
// prompt does not count either: an automatic compaction lands between the
// prompt and its answer, and the answer links to the compaction anyway.
//
// The result is never 0, which Process reads as no limit; a held line at the
// start of the file holds every compaction after it either way.
func firstHeldTurn(raw []transcript.Line, next int64) int64 {
	held := int64(math.MaxInt64)
	for _, line := range raw {
		if line.StartOffset < next {
			continue
		}
		switch line.Type {
		case "assistant":
			if held == math.MaxInt64 {
				held = max(line.StartOffset, 1)
			}
		case "user":
			if endsExchange(line) {
				held = math.MaxInt64
			}
		}
	}
	return held
}

func isInterruptMarker(text string) bool {
	switch strings.TrimSpace(text) {
	case "[Request interrupted by user]", "[Request interrupted by user for tool use]":
		return true
	}
	return false
}

// endsExchange reports whether a user line ends the assistant turn before it:
// a prompt, or the marker Claude Code writes when the user interrupts, also
// inside a tool result. A plain tool result and compaction or local-command
// bookkeeping do not.
func endsExchange(line transcript.Line) bool {
	if line.IsCompactSummary || line.IsMeta {
		return false
	}
	var msg transcript.UserMessage
	if json.Unmarshal(line.Message, &msg) != nil {
		return true
	}
	text, blocks, err := transcript.ParseUserContent(msg.Content)
	if err != nil {
		return true
	}
	if localCommandRecord(text, blocks) || strings.HasPrefix(text, "<command-name>") {
		return false
	}
	if strings.TrimSpace(text) != "" {
		return true
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				return true
			}
		case "tool_result":
			// The marker is the whole result Claude Code writes for an
			// interrupted tool call; a result that only quotes it is not one.
			if isInterruptMarker(b.Content()) {
				return true
			}
		}
	}
	return false
}

// lastGenerationIndex returns the index of the last generation with id, or -1.
// The last match is the turn that ended the read: a request ID can repeat
// within one subagent transcript, and Unique renames the repeat.
func lastGenerationIndex(gens []agento11y.Generation, id string) int {
	for i, gen := range slices.Backward(gens) {
		if gen.ID == id {
			return i
		}
	}
	return -1
}

// rememberSubagentTurn keeps a subagent transcript's newest turn and model for
// the next hook, when one of its compactions may open the read.
func rememberSubagentTurn(st *state.Session, key, genID, model, agent string) {
	if genID == "" {
		return
	}
	if st.SubagentLastGenerations == nil {
		st.SubagentLastGenerations = map[string]string{}
	}
	if st.SubagentLastModels == nil {
		st.SubagentLastModels = map[string]string{}
	}
	if st.SubagentLastAgents == nil {
		st.SubagentLastAgents = map[string]string{}
	}
	st.SubagentLastGenerations[key] = genID
	if model != "" {
		st.SubagentLastModels[key] = model
	}
	if agent != "" {
		st.SubagentLastAgents[key] = agent
	}
}
