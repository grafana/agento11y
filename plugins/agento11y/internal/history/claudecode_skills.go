package history

import (
	"encoding/json"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/skilldetect"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/skillidentity"
)

// claudeToolKey identifies one tool call within a transcript file. A sidechain
// line inside the parent transcript belongs to its subagent's scope, as in the
// live hook's toolScope.
type claudeToolKey struct {
	sessionID, scope, id string
}

func claudeToolScope(line transcript.Line) string {
	if line.IsSidechain {
		return "sidechain:" + line.AgentID
	}
	return ""
}

type claudeToolResult struct {
	at      time.Time
	isError bool
}

// claudeSkillLoads finds the skills each generation loaded, by the rules the
// live hook applies (internal/agents/claudecode/tools.go): a native Skill
// tool_use answered by a tool_result, or a slash command whose expansion is a
// SKILL.md body or whose answer Claude Code attributes to the same skill. The
// load belongs to the generation that made the call, or for a slash command
// to the first generation after the expansion. A call without both timestamps
// is dropped, as live capture drops it.
//
// lines is the raw transcript without the sidechain lines a subagent
// transcript of their own covers, as the live hook's uncoveredToolLines reads
// it. Coalescing runs before those lines are dropped, so a kept generation can
// still carry a covered line among its sources; that call is the subagent
// transcript's to report. sources maps each generation position to its
// coalesced assistant line, as mapper.Options.GenerationSources records it.
func claudeSkillLoads(lines []transcript.Line, gens []agento11y.Generation, sources map[int]transcript.Line) [][]SkillLoad {
	out := make([][]SkillLoad, len(gens))
	results := claudeToolResults(lines)
	kept := make(map[int64]bool, len(lines))
	for _, line := range lines {
		kept[line.StartOffset] = true
	}
	seen := map[claudeToolKey]bool{}
	for i, gen := range gens {
		line, ok := sources[i]
		if !ok {
			continue
		}
		calls := map[string]bool{}
		for _, msg := range gen.Output {
			for _, part := range msg.Parts {
				if part.ToolCall != nil && part.ToolCall.Name == "Skill" {
					calls[part.ToolCall.ID] = true
				}
			}
		}
		if len(calls) == 0 {
			continue
		}
		raw := line.AssistantSources
		if len(raw) == 0 {
			raw = []transcript.Line{line}
		}
		for _, source := range raw {
			if !kept[source.StartOffset] {
				continue
			}
			var msg transcript.AssistantMessage
			if json.Unmarshal(source.Message, &msg) != nil {
				continue
			}
			callAt, _ := time.Parse(time.RFC3339Nano, source.Timestamp)
			for _, block := range msg.Content {
				if block.Type != "tool_use" || !calls[block.ID] {
					continue
				}
				key := claudeToolKey{source.SessionID, claudeToolScope(source), block.ID}
				if seen[key] {
					continue
				}
				seen[key] = true
				skill, ok := skilldetect.Detect(block.Name, block.Input)
				result, answered := results[key]
				if !ok || !answered || callAt.IsZero() || result.at.IsZero() {
					continue
				}
				out[i] = append(out[i], claudeSkillLoad(block.ID, skill, callAt, result.at, result.isError))
			}
		}
	}
	claudeSlashSkillLoads(lines, sources, out)
	return out
}

// claudeToolResults indexes every tool_result by its call. A repeated result
// keeps the first arrival time and fails when any copy failed.
func claudeToolResults(lines []transcript.Line) map[claudeToolKey]claudeToolResult {
	out := map[claudeToolKey]claudeToolResult{}
	for _, line := range lines {
		if line.Type != "user" {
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
		at, _ := time.Parse(time.RFC3339Nano, line.Timestamp)
		for _, block := range blocks {
			if block.Type != "tool_result" || block.ToolUseID == "" {
				continue
			}
			key := claudeToolKey{line.SessionID, claudeToolScope(line), block.ToolUseID}
			if prev, ok := out[key]; ok {
				prev.isError = prev.isError || block.IsError
				out[key] = prev
				continue
			}
			out[key] = claudeToolResult{at: at, isError: block.IsError}
		}
	}
	return out
}

type claudeSlashCandidate struct {
	key       claudeToolKey
	uuid      string
	skill     string
	callAt    time.Time
	callEnd   int64
	expanded  bool
	resultAt  time.Time
	resultEnd int64
	skillBody bool
}

// claudeSlashSkillLoads adds the skills the user invoked as slash commands.
// Claude Code writes no Skill tool_use for them: the command record stands in
// for the call and its expanded meta child for the result. The expansion is
// the record's direct child, so any other line in the same scope means the
// command never expanded, as a local command such as /model does not.
func claudeSlashSkillLoads(lines []transcript.Line, sources map[int]transcript.Line, out [][]SkillLoad) {
	var cands []*claudeSlashCandidate
	// byUUID holds the candidates still waiting for their expansion.
	byUUID := map[claudeToolKey]*claudeSlashCandidate{}
	recorded := map[claudeToolKey]bool{}
	for _, line := range lines {
		scope := claudeToolScope(line)
		for uuid, c := range byUUID {
			if c.key.sessionID != line.SessionID || c.key.scope != scope || line.StartOffset < c.callEnd {
				continue
			}
			if line.IsMeta && line.ParentUUID == c.uuid {
				continue
			}
			delete(byUUID, uuid)
		}
		if line.Type != "user" || line.IsSidechain {
			continue
		}
		var msg transcript.UserMessage
		if json.Unmarshal(line.Message, &msg) != nil {
			continue
		}
		text, blocks, err := transcript.ParseUserContent(msg.Content)
		if err != nil {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, line.Timestamp)
		if line.IsMeta {
			key := claudeToolKey{line.SessionID, scope, line.ParentUUID}
			if c := byUUID[key]; line.ParentUUID != "" && c != nil {
				c.expanded = true
				c.resultAt, c.resultEnd = at, line.EndOffset
				c.skillBody = skilldetect.SkillBody(text, blocks)
				delete(byUUID, key)
			}
			continue
		}
		skill, ok := skilldetect.SlashCommandInBlocks(text, blocks)
		key := claudeToolKey{line.SessionID, scope, line.UUID}
		if !ok || line.UUID == "" || recorded[key] {
			continue
		}
		recorded[key] = true
		c := &claudeSlashCandidate{
			key: claudeToolKey{line.SessionID, scope, skilldetect.SlashCommandIDPrefix + line.UUID}, uuid: line.UUID,
			skill: skill, callAt: at, callEnd: line.EndOffset,
		}
		byUUID[key] = c
		cands = append(cands, c)
	}

	for _, c := range cands {
		if !c.expanded || c.callAt.IsZero() || c.resultAt.IsZero() {
			continue
		}
		first := -1
		var firstAt int64
		for i := range out {
			line, ok := sources[i]
			if !ok {
				continue
			}
			start := line.StartOffset
			if len(line.AssistantSources) > 0 {
				start = line.AssistantSources[0].StartOffset
			}
			if line.SessionID != c.key.sessionID || claudeToolScope(line) != c.key.scope || start < c.resultEnd || (first >= 0 && start >= firstAt) {
				continue
			}
			first, firstAt = i, start
		}
		if first < 0 {
			continue
		}
		attributed, ok := skillidentity.Validate(sources[first].AttributionSkill)
		if !c.skillBody && (!ok || attributed != c.skill) {
			continue
		}
		out[first] = append(out[first], claudeSkillLoad(c.key.id, c.skill, c.callAt, c.resultAt, false))
	}
}

// claudeSkillLoad times a load from the call to its result. The interval
// includes approval time; a result stamped before its call gives a zero-width
// load at the call, as the live hook's toolSpanWindow does.
func claudeSkillLoad(callID, skill string, callAt, resultAt time.Time, failed bool) SkillLoad {
	if resultAt.Before(callAt) {
		resultAt = callAt
	}
	return SkillLoad{
		ToolName: "Skill", CallID: callID, SkillName: skill,
		StartedAt: callAt, CompletedAt: resultAt, Failed: failed,
	}
}
