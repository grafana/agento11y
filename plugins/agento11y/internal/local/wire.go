package local

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
)

const metadataKeyConversationTitle = "agento11y.conversation.title"

// protoInt64 accepts both proto-JSON int64 strings and ordinary JSON
// numbers. The local store can then read either the HTTP wire shape or
// test fixtures written in the SDK's Go JSON shape.
type protoInt64 int64

func (n *protoInt64) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*n = 0
		return nil
	}
	if strings.HasPrefix(s, "\"") {
		var quoted string
		if err := json.Unmarshal(data, &quoted); err != nil {
			return err
		}
		if strings.TrimSpace(quoted) == "" {
			*n = 0
			return nil
		}
		v, err := strconv.ParseInt(quoted, 10, 64)
		if err != nil {
			return err
		}
		*n = protoInt64(v)
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	*n = protoInt64(v)
	return nil
}

func (n protoInt64) int64() int64 { return int64(n) }

// protoTokenInputSemantics accepts every shape a stored record can carry for
// TokenUsage.input_semantics: the proto-JSON enum name
// ("TOKEN_INPUT_SEMANTICS_INCLUSIVE"), the enum number as a JSON number, and
// the number quoted as a string. A record written before the marker existed
// carries no such field, and the value stays unspecified, which sends the
// reader to the provider-name heuristic in disjointTokenUsage.
type protoTokenInputSemantics agento11y.TokenInputSemantics

const (
	protoTokenInputSemanticsUnspecifiedName = "TOKEN_INPUT_SEMANTICS_UNSPECIFIED"
	protoTokenInputSemanticsInclusiveName   = "TOKEN_INPUT_SEMANTICS_INCLUSIVE"
)

func (s *protoTokenInputSemantics) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if text == "" || text == "null" {
		*s = 0
		return nil
	}
	if strings.HasPrefix(text, "\"") {
		var quoted string
		if err := json.Unmarshal(data, &quoted); err != nil {
			return err
		}
		text = strings.TrimSpace(quoted)
	}
	switch strings.ToUpper(text) {
	case "", protoTokenInputSemanticsUnspecifiedName:
		*s = protoTokenInputSemantics(agento11y.TokenInputSemanticsUnspecified)
		return nil
	case protoTokenInputSemanticsInclusiveName:
		*s = protoTokenInputSemantics(agento11y.TokenInputSemanticsInclusive)
		return nil
	}
	v, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		// A newer exporter can write an enum name this build does not know.
		// Treat that name as unspecified, the same state a record without the
		// field is in, rather than drop the whole line: the reader falls back
		// to the provider heuristic instead of losing the generation.
		*s = protoTokenInputSemantics(agento11y.TokenInputSemanticsUnspecified)
		return nil
	}
	*s = protoTokenInputSemantics(v)
	return nil
}

func (s protoTokenInputSemantics) semantics() agento11y.TokenInputSemantics {
	return agento11y.TokenInputSemantics(s)
}

type storedUsage struct {
	InputTokens           protoInt64 `json:"input_tokens,omitempty"`
	OutputTokens          protoInt64 `json:"output_tokens,omitempty"`
	TotalTokens           protoInt64 `json:"total_tokens,omitempty"`
	CacheReadInputTokens  protoInt64 `json:"cache_read_input_tokens,omitempty"`
	CacheWriteInputTokens protoInt64 `json:"cache_write_input_tokens,omitempty"`
	ReasoningTokens       protoInt64 `json:"reasoning_tokens,omitempty"`
	// InputSemantics marks what InputTokens covers. An exporter sets the
	// marker when it identified the provider payload shape. Without the
	// marker the reader cannot tell an OTel-inclusive input count (both
	// cache buckets already inside input) from a provider-raw additive
	// count, and would count cache reads twice.
	InputSemantics protoTokenInputSemantics `json:"input_semantics,omitempty"`
}

func (u storedUsage) toSDK() agento11y.TokenUsage {
	return agento11y.TokenUsage{
		InputTokens:           u.InputTokens.int64(),
		OutputTokens:          u.OutputTokens.int64(),
		TotalTokens:           u.TotalTokens.int64(),
		CacheReadInputTokens:  u.CacheReadInputTokens.int64(),
		CacheWriteInputTokens: u.CacheWriteInputTokens.int64(),
		ReasoningTokens:       u.ReasoningTokens.int64(),
		InputSemantics:        u.InputSemantics.semantics(),
	}
}

// storedSkill mirrors the per-generation skill entries the SDK/plugin
// attaches under the generation's `skills` field. Skills are loaded on
// demand, so unlike tools they are not derivable from the message
// content and must be read straight off the stored generation.
type storedSkill struct {
	Name        string `json:"name,omitempty"`
	ID          string `json:"id,omitempty"`
	Description string `json:"description,omitempty"`
	Version     string `json:"version,omitempty"`
	Definition  string `json:"definition,omitempty"`
	Source      string `json:"source,omitempty"`
}

// storedGeneration is a stored generation with everything the detail view
// and search read. It embeds summaryGeneration, so the two projections
// cannot drift on a shared field's JSON tag or Go type: encoding/json
// inlines an untagged embedded struct, and Go promotes its methods.
type storedGeneration struct {
	summaryGeneration
	ConversationID string          `json:"conversation_id,omitempty"`
	Input          []storedMessage `json:"input,omitempty"`
	Output         []storedMessage `json:"output,omitempty"`
	StopReason     string          `json:"stop_reason,omitempty"`
	Skills         []storedSkill   `json:"skills,omitempty"`
	// ParentGenerationIDs links a subagent's generations to the generation
	// that spawned them, so the viewer can reconstruct the subagent tree.
	// Only the full projection decodes it. The Go side copies the values to
	// the detail view without reading them.
	ParentGenerationIDs []string `json:"parent_generation_ids,omitempty"`
	ThinkingEnabled     bool     `json:"thinking_enabled,omitempty"`
}

// skillViews returns the generation's skills as display-ready views,
// deduped by name in first-seen order and dropping blank names. The
// mapper already dedupes, but a generation can be re-exported from a
// different source, so the viewer must not assume it.
func (g storedGeneration) skillViews() []SkillView {
	if len(g.Skills) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	out := make([]SkillView, 0, len(g.Skills))
	for _, s := range g.Skills {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, SkillView{
			Name:        name,
			ID:          s.ID,
			Description: s.Description,
			Version:     s.Version,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// summaryRecord is one JSONL line decoded down to the fields the list and
// metrics endpoints read. Its message projection omits text and tool content.
type summaryRecord struct {
	ReceivedAt     string            `json:"received_at"`
	GenerationID   string            `json:"generation_id"`
	ConversationID string            `json:"conversation_id"`
	Generation     summaryGeneration `json:"generation"`
}

type summaryRecordWithoutTools struct {
	ReceivedAt     string                `json:"received_at"`
	GenerationID   string                `json:"generation_id"`
	ConversationID string                `json:"conversation_id"`
	Generation     summaryGenerationCore `json:"generation"`
}

func (r summaryRecord) generationID() string {
	if strings.TrimSpace(r.GenerationID) != "" {
		return r.GenerationID
	}
	if strings.TrimSpace(r.Generation.ID) != "" {
		return r.Generation.ID
	}
	return ""
}

// summaryGenerationCore excludes messages so malformed message data can
// fall back without dropping the generation summary.
type summaryGenerationCore struct {
	ID                string             `json:"id,omitempty"`
	ConversationTitle string             `json:"conversation_title,omitempty"`
	AgentName         string             `json:"agent_name,omitempty"`
	Model             agento11y.ModelRef `json:"model,omitzero"`
	ResponseModel     string             `json:"response_model,omitempty"`
	Usage             storedUsage        `json:"usage,omitzero"`
	StartedAt         time.Time          `json:"started_at,omitzero"`
	CompletedAt       time.Time          `json:"completed_at,omitzero"`
	Metadata          map[string]any     `json:"metadata,omitempty"`
	CallError         string             `json:"call_error,omitempty"`
	Tags              map[string]string  `json:"tags,omitempty"`
}

type summaryGeneration struct {
	summaryGenerationCore
	ToolInput  []toolProbeMessage `json:"input,omitempty"`
	ToolOutput []toolProbeMessage `json:"output,omitempty"`
}

type toolProbeMessage struct {
	Parts []toolProbePart `json:"parts"`
}

type toolProbePart struct {
	ToolCall   *toolProbeCall   `json:"tool_call,omitempty"`
	ToolResult *toolProbeResult `json:"tool_result,omitempty"`
}

type toolProbeCall struct {
	ID    string   `json:"id,omitempty"`
	Name  string   `json:"name"`
	Paths []string `json:"-"`
}

// UnmarshalJSON keeps the call id and name, and the file paths the call
// named. The input body itself is not retained: summary reads run for every
// analytics request, and tool inputs hold file contents.
func (c *toolProbeCall) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		InputJSON json.RawMessage `json:"input_json"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	c.ID = raw.ID
	c.Name = raw.Name
	c.Paths = filePathsFromToolInput(raw.Name, raw.InputJSON)
	return nil
}

type toolProbeResult struct {
	ToolCallID string `json:"tool_call_id,omitempty"`
	Name       string `json:"name,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
}

// title is the conversation title a generation carries: the explicit field
// first, then the metadata key the SDK writes. storedGeneration promotes
// this method, so the list and the detail view read the same rule.
func (g summaryGenerationCore) title() string {
	if strings.TrimSpace(g.ConversationTitle) != "" {
		return g.ConversationTitle
	}
	if g.Metadata == nil {
		return ""
	}
	if title, ok := g.Metadata[metadataKeyConversationTitle].(string); ok {
		return title
	}
	return ""
}

// modelName prefers the model the provider answered with over the model the
// request asked for.
func (g summaryGenerationCore) modelName() string {
	if g.ResponseModel != "" {
		return g.ResponseModel
	}
	return g.Model.Name
}

func (g storedGeneration) inputMessages() []agento11y.Message {
	return storedMessagesToSDK(g.Input)
}

func (g storedGeneration) outputMessages() []agento11y.Message {
	return storedMessagesToSDK(g.Output)
}

type storedMessage struct {
	Role  string       `json:"role"`
	Name  string       `json:"name,omitempty"`
	Parts []storedPart `json:"parts"`
}

func storedMessagesToSDK(in []storedMessage) []agento11y.Message {
	if len(in) == 0 {
		return nil
	}
	out := make([]agento11y.Message, 0, len(in))
	for _, m := range in {
		msg := agento11y.Message{Role: storedRoleToSDK(m.Role), Name: m.Name}
		if len(m.Parts) > 0 {
			msg.Parts = make([]agento11y.Part, 0, len(m.Parts))
			for _, p := range m.Parts {
				part, ok := p.toSDK()
				if ok {
					msg.Parts = append(msg.Parts, part)
				}
			}
		}
		out = append(out, msg)
	}
	return out
}

func storedRoleToSDK(role string) agento11y.Role {
	switch role {
	case string(agento11y.RoleUser), "MESSAGE_ROLE_USER":
		return agento11y.RoleUser
	case string(agento11y.RoleAssistant), "MESSAGE_ROLE_ASSISTANT":
		return agento11y.RoleAssistant
	case string(agento11y.RoleTool), "MESSAGE_ROLE_TOOL":
		return agento11y.RoleTool
	default:
		return ""
	}
}

type storedPart struct {
	Kind       agento11y.PartKind     `json:"kind,omitempty"`
	Text       *string                `json:"text,omitempty"`
	Thinking   *string                `json:"thinking,omitempty"`
	ToolCall   *storedToolCall        `json:"tool_call,omitempty"`
	ToolResult *storedToolResult      `json:"tool_result,omitempty"`
	Media      *agento11y.Media       `json:"media,omitempty"`
	Metadata   agento11y.PartMetadata `json:"metadata,omitzero"`
}

func (p storedPart) toSDK() (agento11y.Part, bool) {
	part := agento11y.Part{Kind: p.Kind, Metadata: p.Metadata}
	switch {
	case p.Kind == agento11y.PartKindText || p.Text != nil:
		part.Kind = agento11y.PartKindText
		if p.Text != nil {
			part.Text = *p.Text
		}
	case p.Kind == agento11y.PartKindThinking || p.Thinking != nil:
		part.Kind = agento11y.PartKindThinking
		if p.Thinking != nil {
			part.Thinking = *p.Thinking
		}
	case p.Kind == agento11y.PartKindToolCall || p.ToolCall != nil:
		if p.ToolCall == nil {
			return agento11y.Part{}, false
		}
		part.Kind = agento11y.PartKindToolCall
		part.ToolCall = p.ToolCall.toSDK()
	case p.Kind == agento11y.PartKindToolResult || p.ToolResult != nil:
		if p.ToolResult == nil {
			return agento11y.Part{}, false
		}
		part.Kind = agento11y.PartKindToolResult
		part.ToolResult = p.ToolResult.toSDK()
	case p.Kind == agento11y.PartKindMedia || p.Media != nil:
		if p.Media == nil {
			return agento11y.Part{}, false
		}
		part.Kind = agento11y.PartKindMedia
		media := *p.Media
		part.Media = &media
	default:
		return agento11y.Part{}, false
	}
	return part, true
}

type storedToolCall struct {
	ID        string        `json:"id,omitempty"`
	Name      string        `json:"name"`
	InputJSON storedRawJSON `json:"input_json,omitempty"`
}

func (c storedToolCall) toSDK() *agento11y.ToolCall {
	return &agento11y.ToolCall{ID: c.ID, Name: c.Name, InputJSON: c.InputJSON.raw()}
}

type storedToolResult struct {
	ToolCallID  string        `json:"tool_call_id,omitempty"`
	Name        string        `json:"name,omitempty"`
	IsError     bool          `json:"is_error,omitempty"`
	Content     string        `json:"content,omitempty"`
	ContentJSON storedRawJSON `json:"content_json,omitempty"`
}

func (r storedToolResult) toSDK() *agento11y.ToolResult {
	return &agento11y.ToolResult{
		ToolCallID:  r.ToolCallID,
		Name:        r.Name,
		IsError:     r.IsError,
		Content:     r.Content,
		ContentJSON: r.ContentJSON.raw(),
	}
}

type storedRawJSON []byte

func (r *storedRawJSON) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		*r = nil
		return nil
	}
	if data[0] == '"' {
		var encoded string
		if err := json.Unmarshal(data, &encoded); err != nil {
			return err
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err == nil && json.Valid(decoded) {
			*r = append((*r)[:0], decoded...)
			return nil
		}
	}
	*r = append((*r)[:0], data...)
	return nil
}

func (r storedRawJSON) raw() json.RawMessage {
	if len(r) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), r...)
}
