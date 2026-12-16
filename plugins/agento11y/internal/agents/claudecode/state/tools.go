package state

import "time"

// ToolState stores observation checkpoints separately from generation checkpoints.
// Pending records contain source ranges and structural metadata, never payloads.
type ToolState struct {
	Version            int                     `json:"version,omitempty"`
	Offsets            map[string]int64        `json:"offsets,omitempty"`
	LegacyOffsets      map[string]int64        `json:"legacy_offsets,omitempty"`
	LegacySpawnOffsets map[string]int64        `json:"legacy_spawn_offsets,omitempty"`
	CompletedChildren  map[string]bool         `json:"completed_children,omitempty"`
	Pending            map[string]*PendingTool `json:"pending,omitempty"`
	Spawns             map[string]*ToolSpawn   `json:"spawns,omitempty"`
	// Attributions holds the newest attributionSkill per session and scope,
	// keyed by toolKey(session, scope, ""), so that a change in the value is
	// still a change across separate hook reads of one transcript. A genuine
	// new user prompt forgets the value: attribution belongs to a turn.
	Attributions map[string]string `json:"attributions,omitempty"`
}

type ToolSource struct {
	Start int64     `json:"start"`
	End   int64     `json:"end"`
	At    time.Time `json:"at"`
}

type ToolResult struct {
	ToolSource
	IsError  bool     `json:"is_error,omitempty"`
	ChildIDs []string `json:"child_ids,omitempty"`
}

type ToolParent struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
	AgentName      string `json:"agent_name,omitempty"`
	AgentVersion   string `json:"agent_version,omitempty"`
	Model          string `json:"model,omitempty"`
	Provider       string `json:"provider,omitempty"`
	Ready          bool   `json:"ready,omitempty"`
	TraceID        string `json:"trace_id,omitempty"`
	SpanID         string `json:"span_id,omitempty"`
	Flags          byte   `json:"flags,omitempty"`
	TraceState     string `json:"trace_state,omitempty"`
	Remote         bool   `json:"remote,omitempty"`
}

type PendingTool struct {
	SessionID string      `json:"session_id"`
	Scope     string      `json:"scope"`
	Path      string      `json:"path"`
	ID        string      `json:"id"`
	Name      string      `json:"name,omitempty"`
	SkillName string      `json:"skill_name,omitempty"`
	Call      *ToolSource `json:"call,omitempty"`
	Result    *ToolResult `json:"result,omitempty"`
	Parent    ToolParent  `json:"parent"`
	Ambiguous bool        `json:"ambiguous,omitempty"`
	Emitted   bool        `json:"emitted,omitempty"`
	// Slash marks a skill the user invoked as a slash command. Call is the
	// command record, Result the meta line Claude Code expanded from it, and
	// the parent is the first generation Claude Code attributes to the skill.
	Slash bool `json:"slash,omitempty"`
	// SkillBody records that the expansion was a SKILL.md body, which proves
	// a skill load without waiting for Claude Code's attribution.
	SkillBody bool `json:"skill_body,omitempty"`
	// AttributedSkill is the skill Claude Code attributes the lines after
	// this call to. It is set when the call is a REPL script that loaded the
	// skill from inside the script (tools.Skill) instead of through the
	// Skill tool: no Skill tool_use exists, so the attribution change after
	// the call's result is the only record of the load, and this call's own
	// span carries the skill name.
	AttributedSkill string `json:"attributed_skill,omitempty"`
	// PreemptedBy links a REPL mark to the slash candidate it pre-empted:
	// the pending-tool key of an unconfirmed slash candidate with the same
	// skill name that existed when the mark was made. When that candidate
	// is confirmed, the mark stands down; when it is dropped, the mark
	// stands. While the candidate is unready the REPL span is held from
	// emission, so the load cannot be reported before it resolves; a
	// candidate holding the mark whose parent generation's HTTP record
	// failed, or that is still unready when the session ends, is
	// dropped so the held span emits with its skill. A mark made with
	// no such candidate has no link.
	PreemptedBy string `json:"preempted_by,omitempty"`
	// AttributedAt is the byte offset of the attribution line that made
	// this mark. A slash candidate may only be linked to the mark when
	// its command record precedes this offset: a command from a later
	// prompt is a separate load.
	AttributedAt int64 `json:"attributed_at,omitempty"`
}

// ToolSpawn survives a late acknowledgement until mapping and child association finish.
// This prevents a background acknowledgement from completing a growing child.
type ToolSpawn struct {
	Path       string `json:"path"`
	Background bool   `json:"background,omitempty"`
	AgentName  string `json:"agent_name,omitempty"`
	ResultEnd  int64  `json:"result_end,omitempty"`
}
