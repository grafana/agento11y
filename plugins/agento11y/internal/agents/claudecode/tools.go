package claudecode

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/mapper"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/skilldetect"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/subagent"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/skillidentity"
	"go.opentelemetry.io/otel/trace"
)

const toolStateVersion = 1

func toolPath(path string) string {
	path, _ = filepath.Abs(path)
	prefix, suffix := path, ""
	for {
		if resolved, err := filepath.EvalSymlinks(prefix); err == nil {
			return filepath.Join(resolved, suffix)
		}
		parent := filepath.Dir(prefix)
		if parent == prefix {
			return filepath.Clean(path)
		}
		suffix = filepath.Join(filepath.Base(prefix), suffix)
		prefix = parent
	}
}

func toolScope(path string, line transcript.Line) string {
	path = toolPath(path)
	if line.IsSidechain && (!subagent.IsTranscript(path) || line.AgentID != "" && line.AgentID != subagent.AgentIDFromPath(path)) {
		return path + "#sidechain:" + line.AgentID
	}
	return path
}

func toolKey(session, scope, id string) string {
	b, _ := json.Marshal([]string{session, scope, id})
	return string(b)
}

func initToolState(st *state.Session, parent string, children []string) {
	legacy := st.Tools.Version != toolStateVersion
	if legacy {
		st.Tools = state.ToolState{
			Version:       toolStateVersion,
			Offsets:       map[string]int64{toolPath(parent): st.Offset},
			LegacyOffsets: maps.Clone(st.SubagentOffsets),
		}
	}
	if st.Tools.Offsets == nil {
		st.Tools.Offsets = map[string]int64{}
	}
	if st.Tools.LegacySpawnOffsets == nil {
		st.Tools.LegacySpawnOffsets = map[string]int64{}
	}
	if legacy && st.Offset > 0 {
		st.Tools.LegacySpawnOffsets[toolPath(parent)] = st.Tools.Offsets[toolPath(parent)]
	}
	// Map membership distinguishes an initialized zero from a newly discovered file.
	for _, path := range append([]string{parent}, children...) {
		key := toolPath(path)
		if _, ok := st.Tools.Offsets[key]; !ok {
			if key == toolPath(parent) {
				st.Tools.Offsets[key] = st.Offset
			} else {
				st.Tools.Offsets[key] = st.Tools.LegacyOffsets[subagent.FileKey(path)]
				if st.Tools.Offsets[key] > 0 {
					st.Tools.LegacySpawnOffsets[key] = st.Tools.Offsets[key]
				}
			}
		}
	}
	if st.Tools.Pending == nil {
		st.Tools.Pending = map[string]*state.PendingTool{}
	}
	if st.Tools.Attributions == nil {
		st.Tools.Attributions = map[string]string{}
	}
	if st.Tools.Spawns == nil {
		st.Tools.Spawns = map[string]*state.ToolSpawn{}
	}
}

func toolReadOffset(st *state.Session, path string, generationOffset int64) int64 {
	path = toolPath(path)
	if _, pending := st.Tools.LegacySpawnOffsets[path]; pending {
		return 0
	}
	return min(generationOffset, st.Tools.Offsets[path])
}

// Legacy checkpoints can precede a background acknowledgement. Recover only
// spawn classification from history, not tool observations or payloads.
func observeLegacyToolSpawns(st *state.Session, path string, raw []transcript.Line, offset int64, files []string) {
	for _, line := range uncoveredToolLines(raw, files, path) {
		if line.StartOffset >= offset || line.IsCompactSummary {
			continue
		}
		scope := toolScope(path, line)
		switch line.Type {
		case "assistant":
			var msg transcript.AssistantMessage
			if json.Unmarshal(line.Message, &msg) != nil {
				continue
			}
			for _, block := range msg.Content {
				if block.Type != "tool_use" || block.Name != "Agent" || block.ID == "" {
					continue
				}
				var input struct {
					Background bool `json:"run_in_background"`
				}
				_ = json.Unmarshal(block.Input, &input)
				st.Tools.Spawns[toolKey(line.SessionID, scope, block.ID)] = &state.ToolSpawn{Path: path, Background: input.Background}
			}
		case "user":
			var msg transcript.UserMessage
			if json.Unmarshal(line.Message, &msg) != nil {
				continue
			}
			_, blocks, _ := transcript.ParseUserContent(msg.Content)
			for _, block := range blocks {
				if block.Type != "tool_result" {
					continue
				}
				if spawn := st.Tools.Spawns[toolKey(line.SessionID, scope, block.ToolUseID)]; spawn != nil {
					spawn.ResultEnd = line.EndOffset
				}
			}
		}
	}
}

func afterOffset(lines []transcript.Line, offset int64) []transcript.Line {
	out := make([]transcript.Line, 0, len(lines))
	for _, line := range lines {
		if line.StartOffset >= offset {
			out = append(out, line)
		}
	}
	return out
}

func uncoveredToolLines(lines []transcript.Line, files []string, path string) []transcript.Line {
	paths := make([]string, len(files))
	for i, file := range files {
		paths[i] = toolPath(file)
	}
	return subagent.DropCoveredSidechain(lines, paths, toolPath(path))
}

// observeTools consumes the accepted read also used by the mapper. Its cursor
// can pass an unfinished assistant turn without advancing the generation cursor.
func observeTools(st *state.Session, path string, raw []transcript.Line, pos int64, files []string) {
	path = toolPath(path)
	if offset, ok := st.Tools.LegacySpawnOffsets[path]; ok {
		observeLegacyToolSpawns(st, path, raw, offset, files)
		delete(st.Tools.LegacySpawnOffsets, path)
	}
	lines := uncoveredToolLines(afterOffset(raw, st.Tools.Offsets[path]), files, path)
	// Scan for unexpanded slash candidates only while one can exist.
	openSlash := hasOpenSlashSkill(st)
	for _, line := range lines {
		// Model-written summaries can quote slash commands and results.
		if line.IsCompactSummary {
			continue
		}
		scope := toolScope(path, line)
		if openSlash {
			dropUnexpandedSlashSkills(st, path, scope, line)
			openSlash = hasOpenSlashSkill(st)
		}
		at, _ := time.Parse(time.RFC3339Nano, line.Timestamp)
		source := state.ToolSource{Start: line.StartOffset, End: line.EndOffset, At: at}
		pending := func(id string) *state.PendingTool {
			key := toolKey(line.SessionID, scope, id)
			p := st.Tools.Pending[key]
			if p == nil {
				p = &state.PendingTool{SessionID: line.SessionID, Scope: scope, Path: path, ID: id}
				st.Tools.Pending[key] = p
			}
			return p
		}
		switch line.Type {
		case "assistant":
			var msg transcript.AssistantMessage
			if json.Unmarshal(line.Message, &msg) != nil {
				continue
			}
			for _, block := range msg.Content {
				if block.Type != "tool_use" || block.ID == "" {
					continue
				}
				p := pending(block.ID)
				skill, _ := skilldetect.Detect(block.Name, block.Input)
				if p.Call != nil {
					if p.Name != block.Name || p.SkillName != skill {
						p.Ambiguous = true
					}
					continue
				}
				p.Name = block.Name
				p.SkillName = skill
				p.Call = &source
				if block.Name == "Agent" {
					var input struct {
						Background bool `json:"run_in_background"`
					}
					_ = json.Unmarshal(block.Input, &input)
					st.Tools.Spawns[toolKey(line.SessionID, scope, block.ID)] = &state.ToolSpawn{Path: path, Background: input.Background}
				}
			}
			markREPLSkillLoad(st, path, scope, line)
		case "user":
			var msg transcript.UserMessage
			if json.Unmarshal(line.Message, &msg) != nil {
				continue
			}
			text, blocks, err := transcript.ParseUserContent(msg.Content)
			if err != nil {
				continue
			}
			forgetAttributionAtPrompt(st, scope, line, blocks)
			if observeSlashSkill(st, path, scope, line, text, blocks, source) {
				openSlash = true
			}
			for _, block := range blocks {
				if block.Type != "tool_result" || block.ToolUseID == "" {
					continue
				}
				p := pending(block.ToolUseID)
				if p.Result == nil {
					p.Result = &state.ToolResult{ToolSource: source, IsError: block.IsError}
					if p.Name == "Agent" {
						// Directory-only acknowledgements can identify a known child too.
						p.Result.ChildIDs = toolResultChildIDs(block, files)
					}
				} else {
					p.Result.IsError = p.Result.IsError || block.IsError
				}
				if spawn := st.Tools.Spawns[toolKey(line.SessionID, scope, block.ToolUseID)]; spawn != nil {
					spawn.ResultEnd = line.EndOffset
				}
			}
		}
	}
	st.Tools.Offsets[path] = pos
}

// hasOpenSlashSkill reports whether a slash candidate still waits for its
// expansion, so the per-line drop scan runs only while one exists.
func hasOpenSlashSkill(st *state.Session) bool {
	for _, p := range st.Tools.Pending {
		if p.Slash && p.Result == nil {
			return true
		}
	}
	return false
}

// dropUnexpandedSlashSkills forgets slash candidates that the line proves were
// never expanded: the expansion is written as the record's direct child, so any
// other line in the same scope ends the wait. Local commands such as /model
// leave a candidate behind that this removes.
func dropUnexpandedSlashSkills(st *state.Session, path, scope string, line transcript.Line) {
	for key, p := range st.Tools.Pending {
		if !p.Slash || p.Result != nil || p.Path != path || p.SessionID != line.SessionID || p.Scope != scope || p.Call == nil || line.StartOffset < p.Call.End {
			continue
		}
		if line.IsMeta && skilldetect.SlashCommandIDPrefix+line.ParentUUID == p.ID {
			continue
		}
		delete(st.Tools.Pending, key)
		relinkPreemptedMarks(st, key, p)
	}
}

// observeSlashSkill records a skill the user invoked as a slash command. Claude
// Code pastes the skill body into the prompt instead of calling the Skill tool,
// so the command record stands in for the call and its expanded meta child for
// the result. associateSlashSkills confirms and parents it. It reports whether
// it created a candidate that now waits for its expansion.
func observeSlashSkill(st *state.Session, path, scope string, line transcript.Line, text string, blocks []transcript.UserContentBlock, source state.ToolSource) bool {
	if line.IsSidechain {
		return false
	}
	if line.IsMeta {
		key := toolKey(line.SessionID, scope, skilldetect.SlashCommandIDPrefix+line.ParentUUID)
		if p := st.Tools.Pending[key]; line.ParentUUID != "" && p != nil && p.Slash && p.Result == nil {
			p.Result = &state.ToolResult{ToolSource: source}
			p.SkillBody = skilldetect.SkillBody(text, blocks)
		}
		return false
	}
	skill, ok := skilldetect.SlashCommandInBlocks(text, blocks)
	if !ok || line.UUID == "" {
		return false
	}
	id := skilldetect.SlashCommandIDPrefix + line.UUID
	key := toolKey(line.SessionID, scope, id)
	if st.Tools.Pending[key] != nil {
		return false
	}
	st.Tools.Pending[key] = &state.PendingTool{
		SessionID: line.SessionID, Scope: scope, Path: path, ID: id,
		Name: "Skill", SkillName: skill, Call: &source, Slash: true,
	}
	return true
}

// forgetAttributionAtPrompt resets the stored attribution at a turn
// boundary: a user line that is a genuine new prompt — not a tool_result
// line and not a line Claude Code wrote itself (IsMeta) — starts a new
// turn, and attribution belongs to a turn. Without the reset, the stored
// value could never be cleared (a line with no attributionSkill must not
// clear it; see markREPLSkillLoad), so a skill loaded in one turn would
// suppress the report of the same skill loaded again in a later turn.
// Claude Code's own API-error and interrupt notices are assistant lines,
// never user lines, so they cannot trigger this reset.
func forgetAttributionAtPrompt(st *state.Session, scope string, line transcript.Line, blocks []transcript.UserContentBlock) {
	if line.IsMeta {
		return
	}
	for _, block := range blocks {
		if block.Type == "tool_result" {
			return
		}
	}
	delete(st.Tools.Attributions, toolKey(line.SessionID, scope, ""))
}

// relinkPreemptedMarks moves a REPL mark linked to a dropped slash
// candidate onto the next candidate that could still account for the same
// load, or clears the link when none remains. The mark itself stands
// either way: the dropped candidate never accounted for the load. Without
// the re-link, a second slash candidate confirmed later would report the
// load a second time while the REPL span kept it too. The next candidate
// follows the same rule as the original link: same session, scope, path
// and skill name, with its expansion after the REPL call's result (or no
// result yet), nearest first — and its command record must precede the
// attribution line that made the mark, so a command from a later prompt
// (a separate load) never takes the link. A candidate already confirmed
// accounts for the load now, so the mark is withdrawn at once instead of
// linked to it. Confirmed means ready: a candidate whose parent is set
// but not ready can still be dropped, so the mark links to it instead
// and only stands down once it confirms or drops.
func relinkPreemptedMarks(st *state.Session, droppedKey string, dropped *state.PendingTool) {
	for _, k := range slices.Sorted(maps.Keys(st.Tools.Pending)) {
		other := st.Tools.Pending[k]
		if other.Name != "REPL" || other.PreemptedBy != droppedKey || other.Result == nil {
			continue
		}
		best := ""
		var bestEnd int64
		bestHasEnd := false
		for _, ck := range slices.Sorted(maps.Keys(st.Tools.Pending)) {
			cand := st.Tools.Pending[ck]
			if ck == droppedKey || !cand.Slash || cand.SkillName != other.AttributedSkill ||
				cand.SessionID != dropped.SessionID || cand.Scope != dropped.Scope || cand.Path != dropped.Path {
				continue
			}
			if cand.Result != nil && cand.Result.End <= other.Result.End {
				continue
			}
			// Only a candidate whose command record precedes the
			// attribution line that made the mark can be the load the
			// mark refers to: a command from a later prompt is a
			// separate load.
			if cand.Call == nil || other.AttributedAt != 0 && cand.Call.Start >= other.AttributedAt {
				continue
			}
			if best == "" || cand.Result != nil && (!bestHasEnd || cand.Result.End < bestEnd) {
				best = ck
				bestEnd, bestHasEnd = 0, false
				if cand.Result != nil {
					bestEnd, bestHasEnd = cand.Result.End, true
				}
			}
		}
		// A candidate already confirmed accounts for the load now: the
		// mark stands down at once instead of waiting for a
		// confirmation that already ran. Parent.ID alone is not
		// confirmation: it is set when the candidate is associated,
		// before its span is ready, and an unready candidate can
		// still be dropped. Only a ready candidate is past dropping,
		// so only then does the mark stand down; otherwise the mark
		// links to it and survives until it confirms or drops.
		if best != "" {
			if cand := st.Tools.Pending[best]; cand != nil && cand.Parent.ID != "" && cand.Parent.Ready {
				other.AttributedSkill = ""
				other.PreemptedBy = ""
				continue
			}
		}
		other.PreemptedBy = best
	}
}

// markREPLSkillLoad records a skill load that happened inside a REPL script.
// When Claude Code exposes the model's tools through the single REPL tool, a
// load is a tools.Skill call inside a script, so the transcript holds no Skill
// tool_use: the only record is attributionSkill appearing on the assistant
// lines after the REPL result. When that attribution changes to a new valid
// name, an unmarked REPL call whose result precedes the line is the load, and
// its own span carries the skill name. A call whose own script loads the
// skill beats a newer call that does not — parallel REPL calls in one turn
// all finish before the attributed line, so recency alone can pick the wrong
// one — and recency breaks the remaining ties. A name a native Skill call
// already accounts for is left to that call, so one load is never reported
// twice. A slash candidate does not defer the mark: it is unconfirmed until
// associateSlashSkills parents it, and a candidate dropped there would
// otherwise leave the load unreported with the stored attribution blocking
// any later mark. The mark records the candidate it pre-empted, and when
// that candidate's parent is Ready the linked mark is withdrawn by
// withdrawReadyLinkedMarks before emission; when it is dropped the mark is
// re-linked to the next candidate that could still account for the load.
// While the linked candidate is still unready the REPL span is held from
// emission entirely, so it cannot report the load before the candidate
// resolves and then have the candidate report it again. A candidate
// holding the mark whose parent generation's HTTP record failed is
// dropped instead when the held span can emit, so it carries the skill
// rather than being discarded; one still unready when the session ends
// is dropped at SessionEnd either way. A script
// that loads two skills changes the attribution twice for one call:
// that call already carries the first skill and its span cannot carry
// the second, but the second change must not mark another call whose
// script does not load it.
// The link goes only to a candidate whose expansion came after this REPL
// call's result (or has no result yet): a candidate from an earlier turn
// is a separate load and keeps the mark. The same after-the-REPL rule
// applies to a native Skill call deferring the mark.
func markREPLSkillLoad(st *state.Session, path, scope string, line transcript.Line) {
	// A line with no attributionSkill carries no signal, and it must not
	// clear the stored value: Claude Code writes assistant lines of its
	// own, such as API-error and interrupt notices, and if one reset the
	// value, the next line repeating the current skill would look like a
	// fresh load and mark an unrelated REPL call. The transcript type
	// cannot tell an absent field from an empty one, so empty is absent.
	if line.AttributionSkill == "" {
		return
	}
	if st.Tools.Attributions == nil {
		st.Tools.Attributions = map[string]string{}
	}
	key := toolKey(line.SessionID, scope, "")
	if line.AttributionSkill == st.Tools.Attributions[key] {
		return
	}
	st.Tools.Attributions[key] = line.AttributionSkill
	name, ok := skillidentity.Validate(line.AttributionSkill)
	if !ok {
		return
	}
	var candidate *state.PendingTool
	candidateLoads := false
	markedLoads := false
	var markedLoadsStart int64
	var native *state.PendingTool
	var slashKeys []string
	var slashCands []*state.PendingTool
	// Sorted keys keep the pick deterministic: when two calls tie, the
	// first key wins, never Go's map iteration order.
	for _, k := range slices.Sorted(maps.Keys(st.Tools.Pending)) {
		p := st.Tools.Pending[k]
		if p.SessionID != line.SessionID || p.Scope != scope || p.Path != path || p.Call == nil {
			continue
		}
		if p.Name == "Skill" && p.SkillName == name {
			if p.Slash {
				slashKeys = append(slashKeys, k)
				slashCands = append(slashCands, p)
			} else if native == nil || native.Result != nil && (p.Result == nil || p.Result.End > native.Result.End) {
				native = p
			}
			continue
		}
		if p.Name != "REPL" || p.Result == nil || p.Result.End > line.StartOffset {
			continue
		}
		loads := replCallLoadsSkill(p, name)
		if p.AttributedSkill != "" {
			// Already marked: this call's span carries an earlier skill
			// and cannot take this one, but if its script loads this
			// skill too, the load is this call's second skill, not a
			// different call's.
			if loads && (!markedLoads || p.Call.Start > markedLoadsStart) {
				markedLoads = true
				markedLoadsStart = p.Call.Start
			}
			continue
		}
		if candidate == nil || loads && !candidateLoads ||
			loads == candidateLoads && p.Call.Start > candidate.Call.Start {
			candidate, candidateLoads = p, loads
		}
	}
	if candidate == nil {
		return
	}
	// A native Skill call accounts for this load only when it ran after
	// the REPL call it would pre-empt: a call from an earlier turn is a
	// separate load and must not block this one. A call still waiting for
	// its result has no end yet, so it defers as before.
	if native != nil && (native.Result == nil || native.Result.End > candidate.Result.End) {
		return
	}
	// A marked call whose script loads this skill accounts for the change
	// as its second skill: marking a call whose script does not load it
	// would attribute the load to the wrong span. An unmarked call whose
	// script does load it still wins above, as a load of its own, and so
	// does one that ran after the marked call: a later turn can reload
	// the same skill through a script that does not name it textually,
	// and the recency pick is the only evidence for that load.
	if !candidateLoads && markedLoads && markedLoadsStart >= candidate.Call.Start {
		return
	}
	candidate.AttributedSkill = name
	candidate.AttributedAt = line.StartOffset
	// Link the mark to the slash candidate it pre-empted, if any: only a
	// candidate whose expansion came after this REPL call's result can be
	// the load this attribution refers to. A candidate from an earlier
	// turn is a separate load. A candidate with no result yet has its
	// expansion still to come, so it counts too. The nearest such
	// candidate wins; with none, the mark stands on its own.
	best := -1
	for i, p := range slashCands {
		if p.Result != nil && p.Result.End <= candidate.Result.End {
			continue
		}
		if best < 0 {
			best = i
			continue
		}
		b := slashCands[best]
		if b.Result == nil && p.Result != nil {
			best = i
		} else if p.Result != nil && b.Result != nil && p.Result.End < b.Result.End {
			best = i
		}
	}
	if best >= 0 {
		candidate.PreemptedBy = slashKeys[best]
	}
}

// replCallLoadsSkill reports whether a REPL call's own script loads the
// named skill, re-reading the call from the transcript the way toolContent
// does: pending records keep source ranges, never payloads.
func replCallLoadsSkill(p *state.PendingTool, name string) bool {
	line, err := readToolSource(p.Path, *p.Call)
	if err != nil || line.Type != "assistant" || !toolSourceMatches(p, line, p.Call.At) {
		return false
	}
	var msg transcript.AssistantMessage
	if json.Unmarshal(line.Message, &msg) != nil {
		return false
	}
	for _, block := range msg.Content {
		if block.Type == "tool_use" && block.ID == p.ID && block.Name == "REPL" {
			return skilldetect.ScriptLoad(block.Input, name)
		}
	}
	return false
}

// toolParentFor copies the generation fields a tool span inherits.
func toolParentFor(gen agento11y.Generation) state.ToolParent {
	return state.ToolParent{
		ID:             gen.ID,
		ConversationID: gen.ConversationID,
		AgentName:      gen.AgentName,
		AgentVersion:   gen.AgentVersion,
		Model:          gen.Model.Name,
		Provider:       gen.Model.Provider,
	}
}

// associateSlashSkills parents each expanded slash skill on the first
// generation that follows its expansion: the turn that has the skill in its
// context. The load counts when the expansion was a SKILL.md body or when
// Claude Code attributes that turn to the same skill; that keeps attempts
// whose answer was interrupted, like a native Skill call that failed. A plain
// prompt command that Claude Code does not treat as this skill is dropped.
func associateSlashSkills(st *state.Session, path string, sources map[int]transcript.Line, gens []agento11y.Generation, out [][]*state.PendingTool) {
	path = toolPath(path)
	type candidate struct {
		index int
		start int64
	}
	var cands []candidate
	for i := range gens {
		line, ok := sources[i]
		if !ok {
			continue
		}
		start := line.StartOffset
		if len(line.AssistantSources) > 0 {
			start = line.AssistantSources[0].StartOffset
		}
		cands = append(cands, candidate{i, start})
	}
	if len(cands) == 0 {
		return
	}
	scopes := map[int]string{}
	for _, key := range slices.Sorted(maps.Keys(st.Tools.Pending)) {
		p := st.Tools.Pending[key]
		if !p.Slash || p.Result == nil || p.Parent.Ready || p.Path != path {
			continue
		}
		first := -1
		var firstAt int64
		for _, c := range cands {
			line := sources[c.index]
			if line.SessionID != p.SessionID || c.start < p.Result.End || (first >= 0 && c.start >= firstAt) {
				continue
			}
			scope, ok := scopes[c.index]
			if !ok {
				scope = toolScope(path, line)
				scopes[c.index] = scope
			}
			if scope != p.Scope {
				continue
			}
			first, firstAt = c.index, c.start
		}
		if first < 0 {
			continue
		}
		attributed, ok := skillidentity.Validate(sources[first].AttributionSkill)
		if !p.SkillBody && (!ok || attributed != p.SkillName) {
			delete(st.Tools.Pending, key)
			relinkPreemptedMarks(st, key, p)
			continue
		}
		p.Parent = toolParentFor(gens[first])
		out[first] = append(out[first], p)
		// The slash call now accounts for this load, but the REPL mark
		// linked to it stands down only later, in
		// withdrawReadyLinkedMarks before emission, once the
		// candidate's parent is Ready. Withdrawing here would lose the
		// skill if the generation's record then fails and the
		// candidate is dropped in a later run.
	}
}

// withdrawReadyLinkedMarks stands down REPL marks whose linked slash
// candidate is past dropping: its parent generation recorded, so the
// slash span will report the load and the REPL span must not. A mark
// linked to a candidate whose parent is only set, not ready, stays:
// that candidate can still be dropped, and a failed record leaves the
// mark linked so the drop that follows for HTTP, or the retry for OTel,
// resolves it instead of losing the skill.
// emitPendingTools calls this first, after the record loop has set
// Parent.Ready on the recorded generations, so the withdrawal cannot be
// defeated by the order spans happen to emit in.
func withdrawReadyLinkedMarks(st *state.Session) {
	for _, other := range st.Tools.Pending {
		if other.PreemptedBy == "" {
			continue
		}
		cand := st.Tools.Pending[other.PreemptedBy]
		if cand != nil && cand.Parent.Ready {
			other.AttributedSkill = ""
			other.PreemptedBy = ""
		}
	}
}

// dropSlashCandidate forgets a slash candidate that can never confirm and
// re-links any REPL mark it held, so the mark stands (or moves to the next
// candidate) instead of holding the REPL span for a resolution that will
// not come.
func dropSlashCandidate(st *state.Session, key string) {
	p := st.Tools.Pending[key]
	if p == nil || !p.Slash {
		return
	}
	delete(st.Tools.Pending, key)
	relinkPreemptedMarks(st, key, p)
}

// dropFailedSlashCandidates drops the slash candidates parented on a
// generation whose HTTP record failed, when a REPL span they hold can
// emit and carry the load. The
// offset advances past that generation without a retry. The candidate
// could still be parented on a later generation, but that would credit
// the load to the wrong turn and hold the completed REPL span meanwhile
// — until SessionEnd discarded it, if no later turn came. Dropping the
// candidate lets the REPL span carry the load now. A candidate holding
// no mark, or only marks on REPL spans that cannot emit, stays: a later
// generation can still parent it and its span is the only record of
// that load. The OTel path keeps the offset and
// retries the generation itself, so it must not call this.
func dropFailedSlashCandidates(st *state.Session, parents []*state.PendingTool) {
	if len(parents) == 0 {
		return
	}
	// Dropping one candidate can re-link a mark onto a second candidate
	// parented on the same failed generation, so repeat until no held
	// candidate remains among the failed parents. Each pass drops at
	// least one candidate.
	for {
		// Only drop a candidate when at least one REPL span it
		// holds can emit in the pass that follows; dropping it
		// when none can would lose the load entirely. A REPL
		// span that cannot emit by now never will (its parent
		// failed or is ambiguous, or its timestamps are zero),
		// so a candidate held only by such spans stays, like an
		// unmarked one, for a later generation to parent.
		carried := map[string]bool{}
		for _, p := range st.Tools.Pending {
			if p.PreemptedBy != "" && toolCanEmit(p) {
				carried[p.PreemptedBy] = true
			}
		}
		key := ""
		for _, k := range slices.Sorted(maps.Keys(st.Tools.Pending)) {
			p := st.Tools.Pending[k]
			if carried[k] && p.Slash && !p.Parent.Ready && slices.Contains(parents, p) {
				key = k
				break
			}
		}
		if key == "" {
			return
		}
		dropSlashCandidate(st, key)
	}
}

// releaseHeldREPLMarks drops every unready slash candidate still holding
// a REPL span. Call it only when no later hook can resolve the candidate
// — the final SessionEnd chunk — so the held span emits with its skill
// instead of being discarded with the pending tools SessionEnd clears.
// Once the caller saves state, the tool cursor is past the candidate's
// lines, so a resumed session does not recreate it and report the load
// a second time.
// Re-linking can move a mark onto another unready candidate, so this
// repeats until no mark is held; each pass drops at least one candidate.
func releaseHeldREPLMarks(st *state.Session) {
	for {
		key := ""
		for _, k := range slices.Sorted(maps.Keys(st.Tools.Pending)) {
			p := st.Tools.Pending[k]
			if p.PreemptedBy == "" {
				continue
			}
			cand := st.Tools.Pending[p.PreemptedBy]
			if cand == nil || cand.Parent.Ready {
				continue
			}
			if !cand.Slash {
				// A link only ever points at a slash candidate; clear
				// a corrupt one rather than holding the span forever.
				p.PreemptedBy = ""
				continue
			}
			key = p.PreemptedBy
			break
		}
		if key == "" {
			return
		}
		dropSlashCandidate(st, key)
	}
}

func toolResultChildIDs(block transcript.UserContentBlock, files []string) []string {
	content, _ := json.Marshal([]transcript.UserContentBlock{block})
	message, _ := json.Marshal(transcript.UserMessage{Content: content})
	return slices.Sorted(maps.Keys(subagent.CompletedKeys([]transcript.Line{{Type: "user", Message: message}}, files)))
}

func resolvePendingToolChildren(st *state.Session, files []string) {
	for key, p := range st.Tools.Pending {
		if p.Name != "Agent" || p.Result == nil || len(p.Result.ChildIDs) > 0 {
			continue
		}
		line, err := readToolSource(p.Path, p.Result.ToolSource)
		if err != nil || line.Type != "user" || !toolSourceMatches(p, line, p.Result.At) {
			continue
		}
		var msg transcript.UserMessage
		if json.Unmarshal(line.Message, &msg) != nil {
			continue
		}
		_, blocks, err := transcript.ParseUserContent(msg.Content)
		if err != nil {
			continue
		}
		for _, block := range blocks {
			if block.Type == "tool_result" && block.ToolUseID == p.ID {
				p.Result.ChildIDs = toolResultChildIDs(block, files)
				break
			}
		}
		if spawn := st.Tools.Spawns[key]; spawn != nil && !spawn.Background && p.Emitted && len(p.Result.ChildIDs) > 0 {
			if st.Tools.CompletedChildren == nil {
				st.Tools.CompletedChildren = map[string]bool{}
			}
			for _, id := range p.Result.ChildIDs {
				st.Tools.CompletedChildren[id] = true
			}
		}
	}
}

func blockingToolLines(st *state.Session, path string, lines []transcript.Line) []transcript.Line {
	out := make([]transcript.Line, 0, len(lines))
	for _, line := range lines {
		if line.Type == "user" {
			var msg transcript.UserMessage
			if json.Unmarshal(line.Message, &msg) == nil {
				_, blocks, err := transcript.ParseUserContent(msg.Content)
				if err == nil && len(blocks) > 0 {
					kept := make([]transcript.UserContentBlock, 0, len(blocks))
					for _, block := range blocks {
						spawn := st.Tools.Spawns[toolKey(line.SessionID, toolScope(path, line), block.ToolUseID)]
						if block.Type == "tool_result" && spawn != nil && spawn.Background {
							continue
						}
						kept = append(kept, block)
					}
					msg.Content, _ = json.Marshal(kept)
					line.Message, _ = json.Marshal(msg)
				}
			}
		}
		out = append(out, line)
	}
	return out
}

// Output position, source interval, and scope identify the lifecycle. Generation
// IDs alone are not unique when Claude reuses an assistant request ID.
func eachToolAssociation(st *state.Session, path string, sources map[int]transcript.Line, gens []agento11y.Generation, visit func(int, *state.PendingTool, *agento11y.ToolCall)) {
	for i, gen := range gens {
		line, ok := sources[i]
		if !ok {
			continue
		}
		rawSources := line.AssistantSources
		if len(rawSources) == 0 {
			rawSources = []transcript.Line{line}
		}
		type callKey struct{ id, name string }
		callSources := map[callKey][]transcript.Line{}
		for _, source := range rawSources {
			var msg transcript.AssistantMessage
			if json.Unmarshal(source.Message, &msg) != nil {
				continue
			}
			for _, block := range msg.Content {
				if block.Type == "tool_use" {
					key := callKey{block.ID, block.Name}
					callSources[key] = append(callSources[key], source)
				}
			}
		}
		seen := map[string]bool{}
		for _, msg := range gen.Output {
			for _, part := range msg.Parts {
				if part.ToolCall == nil {
					continue
				}
				call := callKey{part.ToolCall.ID, part.ToolCall.Name}
				queue := callSources[call]
				if len(queue) == 0 {
					continue
				}
				source := queue[0]
				callSources[call] = queue[1:]
				key := toolKey(source.SessionID, toolScope(path, source), part.ToolCall.ID)
				p := st.Tools.Pending[key]
				if seen[key] || p == nil || p.Call == nil || p.Name != part.ToolCall.Name || p.Call.Start != source.StartOffset || p.Call.End != source.EndOffset || p.Parent.Ready {
					continue
				}
				seen[key] = true
				visit(i, p, part.ToolCall)
			}
		}
	}
}

func spawnAgentName(call *agento11y.ToolCall) string {
	// Use mapped arguments so subagent names respect generation redaction and size limits.
	var input struct {
		Type string `json:"subagent_type"`
	}
	_ = json.Unmarshal(call.InputJSON, &input)
	name := strings.ToLower(strings.TrimSpace(input.Type))
	if name == "" {
		return "subagent"
	}
	return name
}

func associateTools(st *state.Session, path string, sources map[int]transcript.Line, gens []agento11y.Generation) [][]*state.PendingTool {
	out := make([][]*state.PendingTool, len(gens))
	eachToolAssociation(st, path, sources, gens, func(i int, p *state.PendingTool, call *agento11y.ToolCall) {
		gen := gens[i]
		p.Parent = toolParentFor(gen)
		if spawn := st.Tools.Spawns[toolKey(p.SessionID, p.Scope, p.ID)]; spawn != nil {
			spawn.AgentName = spawnAgentName(call)
		}
		out[i] = append(out[i], p)
	})
	associateSlashSkills(st, path, sources, gens, out)
	return out
}

// Resolve child links before Finalize, without assigning tool parent metadata.
// Unlike ParentMap's legacy index, this lookup also distinguishes sidechains.
func rememberMappedToolChildren(st *state.Session, path string, sources map[int]transcript.Line, gens []agento11y.Generation, base string) {
	eachToolAssociation(st, path, sources, gens, func(i int, p *state.PendingTool, call *agento11y.ToolCall) {
		if call.Name != "Agent" || p.Result == nil {
			return
		}
		rememberChildIDs(st, p.Result.ChildIDs, gens[i].ID, base, spawnAgentName(call))
	})
}

func rememberChildIDs(st *state.Session, ids []string, parent, base, suffix string) {
	if len(ids) == 0 {
		return
	}
	if st.SubagentParents == nil {
		st.SubagentParents = map[string]string{}
	}
	if st.SubagentNames == nil {
		st.SubagentNames = map[string]string{}
	}
	if base == "" {
		base = AgentName
	}
	base = strings.SplitN(base, "/", 2)[0]
	for _, id := range ids {
		st.SubagentParents[id] = parent
		st.SubagentNames[id] = base + "/" + suffix
	}
}

func rememberToolChildren(st *state.Session, base string) {
	for key, p := range st.Tools.Pending {
		spawn := st.Tools.Spawns[key]
		if spawn == nil || p.Result == nil || len(p.Result.ChildIDs) == 0 || p.Parent.ID == "" {
			continue
		}
		rememberChildIDs(st, p.Result.ChildIDs, p.Parent.ID, base, spawn.AgentName)
		if p.Emitted {
			delete(st.Tools.Pending, key)
		}
	}
	if len(st.SubagentParents) == 0 {
		st.SubagentParents = nil
	}
	if len(st.SubagentNames) == 0 {
		st.SubagentNames = nil
	}
}

func captureToolParent(parents []*state.PendingTool, sc trace.SpanContext) {
	for _, p := range parents {
		p.Parent.Ready = true
		if !sc.IsValid() {
			continue
		}
		p.Parent.TraceID = sc.TraceID().String()
		p.Parent.SpanID = sc.SpanID().String()
		p.Parent.Flags = byte(sc.TraceFlags())
		p.Parent.TraceState = sc.TraceState().String()
		p.Parent.Remote = sc.IsRemote()
	}
}

func toolParentContext(ctx context.Context, parent state.ToolParent) context.Context {
	tid, _ := trace.TraceIDFromHex(parent.TraceID)
	sid, _ := trace.SpanIDFromHex(parent.SpanID)
	ts, _ := trace.ParseTraceState(parent.TraceState)
	// An invalid stored context must not inherit an unrelated hook span.
	return trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.TraceFlags(parent.Flags),
		TraceState: ts,
		Remote:     parent.Remote,
	}))
}

func readToolSource(path string, source state.ToolSource) (transcript.Line, error) {
	var line transcript.Line
	length := source.End - source.Start
	if source.Start < 0 || length <= 0 || length > 10*1024*1024 {
		return line, fmt.Errorf("invalid tool source range")
	}
	f, err := os.Open(path)
	if err != nil {
		return line, err
	}
	defer func() { _ = f.Close() }()
	raw := make([]byte, int(length))
	if _, err = f.ReadAt(raw, source.Start); err != nil {
		return line, err
	}
	err = json.Unmarshal(raw, &line)
	return line, err
}

func toolSourceMatches(p *state.PendingTool, line transcript.Line, at time.Time) bool {
	observed, err := time.Parse(time.RFC3339Nano, line.Timestamp)
	return err == nil && observed.Equal(at) && line.SessionID == p.SessionID && toolScope(p.Path, line) == p.Scope
}

func toolContent(p *state.PendingTool, r *redact.Redactor) (string, string) {
	var args, result string
	if line, err := readToolSource(p.Path, *p.Call); err == nil && line.Type == "assistant" && toolSourceMatches(p, line, p.Call.At) {
		var msg transcript.AssistantMessage
		if json.Unmarshal(line.Message, &msg) == nil {
			for _, block := range msg.Content {
				skill, _ := skilldetect.Detect(block.Name, block.Input)
				if block.Type == "tool_use" && block.ID == p.ID && block.Name == p.Name && skill == p.SkillName {
					args = string(mapper.ToolInputJSON(block, r))
					break
				}
			}
		}
	}
	if line, err := readToolSource(p.Path, p.Result.ToolSource); err == nil && line.Type == "user" && toolSourceMatches(p, line, p.Result.At) {
		var msg transcript.UserMessage
		if json.Unmarshal(line.Message, &msg) == nil {
			_, blocks, _ := transcript.ParseUserContent(msg.Content)
			for _, block := range blocks {
				if block.Type == "tool_result" && block.ToolUseID == p.ID && block.IsError == p.Result.IsError {
					result = mapper.ToolResultContent(block, r)
					break
				}
			}
		}
	}
	return args, result
}

// The interval includes approval time. Missing timestamps are rejected before
// this function; reversed, present timestamps retain the zero-clamp policy.
func toolSpanWindow(callAt, resultAt time.Time) (time.Time, time.Time) {
	if resultAt.Before(callAt) {
		return callAt, callAt
	}
	return callAt, resultAt
}

// toolCanEmit reports whether emitPendingTools would emit p now,
// ignoring any PreemptedBy hold.
func toolCanEmit(p *state.PendingTool) bool {
	return !p.Emitted && p.Call != nil && p.Result != nil && p.Parent.ID != "" &&
		p.Parent.Ready && !p.Ambiguous && !p.Call.At.IsZero() && !p.Result.At.IsZero()
}

func emitPendingTools(ctx context.Context, clients *recordClients, st *state.Session, mode agento11y.ContentCaptureMode, r *redact.Redactor) {
	// Stand down marks whose slash candidate confirmed before any span
	// emits: a candidate that emits first in key order is deleted, and a
	// linked REPL record checked only when its own turn came would find
	// no candidate and report the load a second time.
	withdrawReadyLinkedMarks(st)
	// Stable order also makes adjacent tools deterministic for local consumers.
	for _, key := range slices.Sorted(maps.Keys(st.Tools.Pending)) {
		p := st.Tools.Pending[key]
		if !toolCanEmit(p) {
			continue
		}
		if p.PreemptedBy != "" {
			if cand := st.Tools.Pending[p.PreemptedBy]; cand != nil && !cand.Parent.Ready {
				// The linked slash candidate has not resolved:
				// emitting now would delete this record with the
				// skill on it, and a candidate that later confirms
				// would report the same load again, because
				// withdrawReadyLinkedMarks could no longer clear
				// the mark. Hold the span until the candidate
				// confirms or drops.
				continue
			}
		}
		startAt, endAt := toolSpanWindow(p.Call.At, p.Result.At)
		start := agento11y.ToolExecutionStart{
			ToolName:        p.Name,
			ToolCallID:      p.ID,
			ToolType:        "function",
			ConversationID:  p.Parent.ConversationID,
			AgentName:       p.Parent.AgentName,
			AgentVersion:    p.Parent.AgentVersion,
			RequestModel:    p.Parent.Model,
			RequestProvider: p.Parent.Provider,
			StartedAt:       startAt,
		}
		if p.Name == "Skill" && p.SkillName != "" {
			start.ExecutionKind = agento11y.ToolExecutionKindLoadSkill
			start.SkillName = p.SkillName
		} else if p.AttributedSkill != "" {
			// A REPL script that loaded a skill: the load counts on the
			// REPL call's own span, which keeps the REPL tool name.
			start.ExecutionKind = agento11y.ToolExecutionKindLoadSkill
			start.SkillName = p.AttributedSkill
		}
		end := agento11y.ToolExecutionEnd{CompletedAt: endAt}
		if mode != agento11y.ContentCaptureModeMetadataOnly {
			args, result := toolContent(p, r)
			if args != "" {
				end.Arguments = args
			}
			if result != "" {
				end.Result = result
			}
		}
		client, recorded := clients.forRecord(toolRecordKey(key))
		_, rec := client.StartToolExecution(toolParentContext(ctx, p.Parent), start)
		if p.Result.IsError {
			rec.SetExecError(fmt.Errorf("tool returned error"))
		}
		rec.SetResult(end)
		rec.End()
		recorded()
		if p.Name == "Agent" && len(p.Result.ChildIDs) == 0 {
			p.Emitted = true
			continue
		}
		delete(st.Tools.Pending, key)
	}
}

func pruneToolSpawns(st *state.Session, parent string) {
	for key, spawn := range st.Tools.Spawns {
		if pending := st.Tools.Pending[key]; pending != nil && pending.Emitted {
			continue
		}
		offset := st.Offset
		if toolPath(spawn.Path) != toolPath(parent) {
			offset = st.SubagentOffsets[subagent.FileKey(spawn.Path)]
		}
		if spawn.ResultEnd > 0 && offset >= spawn.ResultEnd {
			delete(st.Tools.Spawns, key)
		}
	}
}
