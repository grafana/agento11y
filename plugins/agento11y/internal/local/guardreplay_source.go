package local

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
)

const (
	maxReplayCalls     = 250_000
	maxReplayReadBytes = 512 << 20
)

var (
	errReplayPreparing = errors.New("Guard Replay is preparing recorded calls. Try again when preparation finishes.")
	errReplayDiskSpace = errors.New("Low disk space stopped Guard Replay. Free up disk space, run 'agento11y local restart', then reload Guard Replay.")
	errReplayBackfill  = errors.New("Guard Replay couldn't prepare recorded calls. Check server.log, run 'agento11y local restart', then reload Guard Replay.")
	errReplayCalls     = errors.New("Guard Replay call limit exceeded")
	errReplayRead      = errors.New("Guard Replay read limit exceeded")
	errReplayResult    = errors.New("Guard Replay results exceed 32 MiB. Choose a narrower scope.")
	errReplayScope     = errors.New("Check the Guard Replay window, projects and agents.")
	replayShellTool    = regexp.MustCompile(`(?i)^` + shellToolPattern + `$`)
)

type replayScope struct {
	Days     int       `json:"days"`
	Before   time.Time `json:"before"`
	Projects []string  `json:"projects"`
	Agents   []string  `json:"agents"`
}

type replayFacet struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type replayCoverage struct {
	preparing      bool
	preparationErr error
	Calls          int           `json:"calls"`
	Sessions       int           `json:"sessions"`
	Unreadable     int           `json:"unreadable"`
	Unplaced       int           `json:"unplaced"`
	Projects       []replayFacet `json:"projects"`
	Agents         []replayFacet `json:"agents"`
}

type replayOccurrence struct {
	Conversation, Generation, Agent, Project, Title string
	RecordVersion                                   string
	Ordinal, Record                                 int
	At                                              time.Time
	Request                                         agento11y.HookEvaluateRequest
	Invalid                                         string
}

func replayHost(agent string) string {
	host := guardAgentHost(agent)
	if strings.HasPrefix(host, "opencode:") {
		return "opencode"
	}
	return host
}

type replayFacetFilter struct {
	kind     string
	byKey    map[string]replayFacet
	selected map[string]bool
}

func newReplayFacetFilter(kind string, ids []string) replayFacetFilter {
	f := replayFacetFilter{kind: kind, byKey: map[string]replayFacet{}, selected: map[string]bool{}}
	for _, id := range ids {
		f.selected[id] = false
	}
	return f
}

func (f replayFacetFilter) include(raw string) bool {
	key := raw
	if f.kind == "agent" {
		key = replayHost(raw)
	}
	facet, seen := f.byKey[key]
	if !seen || raw != key {
		// A slash can be part of a secret. Mask the complete agent name
		// before taking the host for display, even for an existing group.
		label := replayText(raw)
		if f.kind == "agent" {
			label = replayHost(label)
		}
		label = cmp.Or(label, "Unknown")
		if !seen {
			facet = replayFacet{ID: replayDigest(f.kind, key), Label: label}
		} else if facet.Label != label {
			facet.Label = "[REDACTED]"
		}
		f.byKey[key] = facet
	}
	if len(f.selected) == 0 {
		return true
	}
	if _, ok := f.selected[facet.ID]; ok {
		f.selected[facet.ID] = true
		return true
	}
	return false
}

func (f replayFacetFilter) valid(ids []string) bool {
	if len(f.selected) != len(ids) {
		return false
	}
	for _, seen := range f.selected {
		if !seen {
			return false
		}
	}
	return true
}

func (f replayFacetFilter) facets() []replayFacet {
	out := make([]replayFacet, 0, len(f.byKey))
	for _, facet := range f.byKey {
		out = append(out, facet)
	}
	slices.SortFunc(out, func(a, b replayFacet) int {
		if cmp := strings.Compare(a.Label, b.Label); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

type replaySession struct {
	file           conversationFile
	title, project string
	records        map[int]*periodGeneration
	tx             *sql.Tx
}

func checkReplayFile(file conversationFile) error {
	// The directory listing can predate an append. Do not follow a link or
	// block on a pipe named like a conversation file.
	info, err := os.Lstat(file.path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() < file.size {
		return errReplayScope
	}
	return nil
}

func replayReadLimit(planned int64) error {
	return fmt.Errorf("%w: %d bytes requested, %d allowed. Choose a narrower scope.", errReplayRead, planned, maxReplayReadBytes)
}

func reserveReplayRead(file conversationFile, remaining *int64) error {
	if err := checkReplayFile(file); err != nil {
		return err
	}
	if file.size > *remaining {
		return replayReadLimit(maxReplayReadBytes - *remaining + file.size)
	}
	*remaining -= file.size
	return nil
}

func (s *Storage) replayScope(ctx context.Context, scope replayScope) (replayCoverage, error) {
	return s.walkReplay(ctx, scope, nil)
}

func (s *Storage) scanReplay(ctx context.Context, scope replayScope, visit func(replayOccurrence) error) (replayCoverage, error) {
	if visit == nil {
		visit = func(replayOccurrence) error { return nil }
	}
	return s.walkReplay(ctx, scope, visit)
}

func (s *Storage) walkReplay(ctx context.Context, scope replayScope, visit func(replayOccurrence) error) (replayCoverage, error) {
	if scope.Before.IsZero() || (scope.Days != 7 && scope.Days != 30 && scope.Days != 90) {
		return replayCoverage{}, errReplayScope
	}
	v, err := s.beginRead(ctx)
	if err != nil {
		return replayCoverage{}, err
	}
	defer v.close()
	var coverage replayCoverage
	if v.tx != nil {
		if err := v.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE k='replay_checkpoint')`).Scan(&coverage.preparing); err != nil {
			return replayCoverage{}, err
		}
		if coverage.preparing {
			s.modeMu.RLock()
			failure := s.replayBackfillErr
			s.modeMu.RUnlock()
			switch {
			case errors.Is(failure, errDiskSpace):
				coverage.preparationErr = errReplayDiskSpace
			case failure != nil:
				coverage.preparationErr = errReplayBackfill
			}
		}
	} else if s.migrating.Load() {
		coverage.preparing = true
		if visit == nil {
			coverage.Projects, coverage.Agents = []replayFacet{}, []replayFacet{}
			return coverage, nil
		}
	}
	if coverage.preparing && visit != nil {
		return replayCoverage{}, cmp.Or(coverage.preparationErr, errReplayPreparing)
	}
	files, err := v.queryConversationFiles()
	if err != nil {
		return replayCoverage{}, err
	}
	since := scope.Before.Add(-time.Duration(scope.Days) * 24 * time.Hour)
	projects := newReplayFacetFilter("project", scope.Projects)
	agents := newReplayFacetFilter("agent", scope.Agents)
	var sessions []replaySession
	// A warm count does not read the file. Bound cold summaries and the
	// separate pass over selected conversations independently. A cold SQLite
	// summary reads the stored projection, not the records, so only JSONL
	// summaries take from the cold budget.
	cold := int64(maxReplayReadBytes)
	for _, file := range files {
		var reserve func() error
		if !file.sql {
			reserve = func() error { return reserveReplayRead(file, &cold) }
		}
		entry, err := v.summaryEntryContext(ctx, file, reserve)
		if err != nil {
			return replayCoverage{}, err
		}
		coverage.Unreadable += entry.skipped + entry.unreadableOutputs
		session := replaySession{file: file, title: entry.summary.Title, project: entry.summary.Workspace, tx: v.tx}
		start := coverage.Calls
		for i := range entry.generations {
			if err := ctx.Err(); err != nil {
				return replayCoverage{}, err
			}
			gen := &entry.generations[i]
			if gen.timestamp.IsZero() {
				coverage.Unplaced++
				continue
			}
			if gen.outputCalls == 0 || !inPeriod(gen.timestamp, since, scope.Before) {
				continue
			}
			// Both menus describe the window, even when the other filter excludes a call.
			projectOK := projects.include(cmp.Or(gen.workspace, session.project))
			agentOK := agents.include(gen.agent)
			if !projectOK || !agentOK {
				continue
			}
			coverage.Calls += gen.outputCalls
			if visit != nil && coverage.Calls <= maxReplayCalls {
				if session.records == nil {
					session.records = map[int]*periodGeneration{}
				}
				session.records[gen.record] = gen
			}
		}
		if coverage.Calls > start {
			coverage.Sessions++
		}
		if len(session.records) != 0 {
			sessions = append(sessions, session)
		}
	}
	if !projects.valid(scope.Projects) || !agents.valid(scope.Agents) {
		return replayCoverage{}, errReplayScope
	}
	coverage.Projects, coverage.Agents = projects.facets(), agents.facets()
	if visit != nil && coverage.Calls > maxReplayCalls {
		return replayCoverage{}, fmt.Errorf("%w: %d calls selected, %d allowed. Choose a narrower scope.", errReplayCalls, coverage.Calls, maxReplayCalls)
	}
	var planned int64
	for _, session := range sessions {
		size, err := session.readBytes(ctx)
		if err != nil {
			return replayCoverage{}, err
		}
		planned += size
	}
	if planned > maxReplayReadBytes {
		return replayCoverage{}, replayReadLimit(planned)
	}
	for _, session := range sessions {
		if err := session.scan(ctx, visit); err != nil {
			return replayCoverage{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return replayCoverage{}, err
	}
	return coverage, nil
}

type replayOutput []struct {
	Parts []struct {
		Call *json.RawMessage `json:"tool_call"`
	} `json:"parts"`
}

func (out replayOutput) calls(yield func(json.RawMessage) bool) {
	for _, msg := range out {
		for _, part := range msg.Parts {
			if part.Call != nil && !yield(*part.Call) {
				return
			}
		}
	}
}

func replayOutputCount(line []byte) int {
	var rec struct {
		Generation struct {
			Output replayOutput `json:"output"`
		} `json:"generation"`
	}
	if json.Unmarshal(line, &rec) != nil {
		return -1
	}
	var n int
	for range rec.Generation.Output.calls {
		n++
	}
	return n
}

// Bump the format when replayRecord or its reduction changes. Existing stores
// rebuild these records from the original generation lines.
const replayRecordFormat = "1"

type replayRecord struct {
	GenerationID   string `json:"generation_id"`
	ConversationID string `json:"conversation_id"`
	Generation     struct {
		summaryGenerationCore
		AgentVersion json.RawMessage `json:"agent_version"`
		Output       replayOutput    `json:"output,omitempty"`
	} `json:"generation"`
}

func reduceReplayRecord(line []byte) (*sqlReplayRecord, error) {
	var rec replayRecord
	if json.Unmarshal(line, &rec) != nil {
		return &sqlReplayRecord{digest: sha256.Sum256(line)}, nil
	}
	output := rec.Generation.Output
	rec.Generation.Output = nil
	var data []byte
	for call := range output.calls {
		if data == nil {
			header, err := json.Marshal(rec)
			if err != nil {
				return nil, err
			}
			// Reopen generation and append calls without re-encoding their JSON.
			// Whitespace and escaping count against the hook input size limit.
			data = append(header[:len(header)-2], `,"output":[{"parts":[`...)
		} else {
			data = append(data, ',')
		}
		data = append(data, `{"tool_call":`...)
		data = append(data, call...)
		data = append(data, '}')
	}
	if data == nil {
		return nil, nil
	}
	data = append(data, `]}]}}`...)
	return &sqlReplayRecord{digest: sha256.Sum256(line), size: len(data), data: deflateRaw(data)}, nil
}

func (s replaySession) readBytes(ctx context.Context) (int64, error) {
	if s.tx == nil {
		return s.file.size, checkReplayFile(s.file)
	}
	var total int64
	for batch := range slices.Chunk(slices.Sorted(maps.Keys(s.records)), sqlInBatchSize) {
		where, args := s.sqlSelection(batch)
		var size int64
		var count int
		if err := s.tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(record_bytes),0) FROM replay_record `+where, args...).Scan(&count, &size); err != nil {
			return 0, err
		}
		if count != len(batch) {
			return 0, errReplayScope
		}
		total += size
	}
	return total, nil
}

// A re-export can replace a generation between passes. Both passes must
// read the same JSONL prefix or share the same SQLite transaction.
func (s replaySession) scan(ctx context.Context, visit func(replayOccurrence) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	read := func(record int, line []byte, version string) {
		s.visitRecord(ctx, cancel, record, line, version, visit)
	}
	var err error
	if s.tx != nil {
		ids := slices.Sorted(maps.Keys(s.records))
		for batch := range slices.Chunk(ids, sqlInBatchSize) {
			if err = s.scanSQL(ctx, batch, read); err != nil {
				break
			}
		}
	} else {
		record := -1
		_, err = scanJSONLBytes(ctx, s.file.path, s.file.size, func(line []byte) ([]byte, bool) {
			record++
			return line, s.records[record] != nil
		}, func(line []byte) { read(record, line, recordVersion(line)) })
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err == nil && len(s.records) != 0 {
		return errReplayScope
	}
	return err
}

func (s replaySession) sqlSelection(ids []int) (string, []any) {
	args := make([]any, len(ids)+1)
	args[0] = s.file.id
	for i, id := range ids {
		args[i+1] = id
	}
	return `WHERE conv_id = ? AND rowid IN (` + strings.Repeat("?,", len(ids)-1) + `?)`, args
}

func (s replaySession) scanSQL(ctx context.Context, ids []int, visit func(int, []byte, string)) error {
	where, args := s.sqlSelection(ids)
	query := `SELECT rowid, digest, codec, record FROM replay_record ` + where + ` ORDER BY rowid`
	rows, err := s.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var record int
		var codec string
		var digest, raw []byte
		if err := rows.Scan(&record, &digest, &codec, &raw); err != nil {
			return err
		}
		if raw == nil || len(digest) != sha256.Size {
			return errReplayScope
		}
		line, err := decodeSQLRaw(codec, raw)
		if err != nil {
			return err
		}
		visit(record, line, recordVersionFromDigest(digest))
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s replaySession) visitRecord(ctx context.Context, cancel context.CancelCauseFunc, record int, line []byte, version string, visit func(replayOccurrence) error) {
	var rec replayRecord
	if json.Unmarshal(line, &rec) != nil {
		cancel(errReplayScope)
		return
	}
	gen := s.records[record]
	delete(s.records, record)
	header := summaryRecord{GenerationID: rec.GenerationID}
	header.Generation.ID = rec.Generation.ID
	call := replayOccurrence{
		Conversation: s.file.id, Generation: header.generationID(), Record: record, RecordVersion: version,
		At: gen.timestamp, Agent: gen.agent, Project: cmp.Or(gen.workspace, s.project), Title: s.title,
	}
	host := rec.adapter()
	hook := rec.hookContext(host)
	for raw := range rec.Generation.Output.calls {
		if ctx.Err() != nil {
			return
		}
		call.Request, call.Invalid = replayToolRequest(hook, raw, host)
		if err := visit(call); err != nil {
			cancel(err)
			return
		}
		call.Ordinal++
	}
	if call.Ordinal != gen.outputCalls {
		cancel(errReplayScope)
	}
}

// The entrypoint identifies the adapter even when the user renamed the agent.
func (r replayRecord) adapter() string {
	if r.Generation.Tags["codex.thread_source"] == "subagent" {
		return "codex"
	}
	switch entry := r.Generation.Tags["entrypoint"]; entry {
	case "codex", "cursor", "grok-build", "agy", "copilot", "vibe":
		return entry
	}
	return replayHost(r.Generation.AgentName)
}

func (r replayRecord) hookContext(host string) agento11y.HookContext {
	gen := r.Generation
	hook := agento11y.HookContext{AgentName: gen.AgentName, ConversationID: strings.TrimSpace(r.ConversationID)}
	// The transcript names the child. PreToolUse sends the configured base name.
	switch {
	case gen.Metadata[history.MetaBackfill] == true || replayIncomplete(gen.AgentName):
		// Imports cannot recover a per-run name override.
		hook.AgentName = ""
	case host == "codex" && (gen.Tags["codex.thread_source"] == "subagent" || gen.Tags["subagent"] == "true" || gen.AgentName == "codex/subagent"):
		hook.AgentName = strings.TrimSuffix(gen.AgentName, "/subagent")
	case host == "claude-code" && gen.Tags["subagent"] == "true":
		hook.AgentName = guardAgentHost(gen.AgentName)
	}
	// Claude Code sends the plugin version. Cursor exports a session version
	// that an environment override can replace, but its hook uses the payload.
	switch host {
	case "pi", "opencode", "agy", "antigravity":
		var version string
		if json.Unmarshal(gen.AgentVersion, &version) == nil && !replayIncomplete(version) {
			hook.AgentVersion = version
		}
	}
	// Only live Pi supplies the same tags to both requests.
	if host == "pi" && gen.Metadata[history.MetaBackfill] != true {
		for key, value := range gen.Tags {
			if replayIncomplete(value) {
				delete(gen.Tags, key)
			}
		}
		hook.Tags = gen.Tags
	}
	if gen.Metadata[history.MetaMissingModel] == true {
		return hook
	}
	name, provider := strings.TrimSpace(gen.Model.Name), strings.TrimSpace(gen.Model.Provider)
	switch host {
	case "cursor", "grok-build":
		// Cursor prices the catalog model but sends the composer slug to the hook.
		// An inferred provider cannot distinguish an absent provider from a reported one.
		name = strings.TrimSpace(gen.ResponseModel)
		if provider == "cursor" || provider == mapperutil.InferProvider(gen.Model.Name) || provider == mapperutil.InferProvider(name) {
			provider = ""
		}
	case "codex", "agy", "antigravity":
		provider = mapperutil.InferProvider(name)
	case "copilot":
		// The hook reads the active fragment before transcript enrichment.
		return hook
	}
	if name == "unknown" || replayIncomplete(name) {
		name = ""
	}
	// Some exporters substitute the host when the provider is unknown.
	if provider == "unknown" || provider == host || replayIncomplete(provider) {
		provider = ""
	}
	if name != "" || provider != "" {
		hook.Model = &agento11y.HookModel{Name: name, Provider: provider}
	}
	return hook
}

func replayToolRequest(hook agento11y.HookContext, raw json.RawMessage, host string) (agento11y.HookEvaluateRequest, string) {
	var stored storedToolCall
	if json.Unmarshal(raw, &stored) != nil || strings.TrimSpace(stored.Name) == "" || replayIncomplete(stored.Name) {
		return agento11y.HookEvaluateRequest{}, "Missing or invalid tool name"
	}
	call := stored.toSDK()
	call.ID = strings.TrimSpace(call.ID)
	if len(call.InputJSON) == 0 {
		return agento11y.HookEvaluateRequest{}, "Missing tool input"
	}
	if len(call.InputJSON) > maxHookBodyBytes {
		return agento11y.HookEvaluateRequest{}, "Tool input exceeds the hook size limit"
	}
	// The span decoder rejects duplicate object keys before a JSON map
	// can silently discard one of the recorded values.
	value, err := generationSpanJSON(string(call.InputJSON), "arguments")
	if wrapped, ok := value.(string); ok && host == "copilot" && !replayIncomplete(wrapped) {
		call.InputJSON = json.RawMessage(wrapped)
		value, err = generationSpanJSON(wrapped, "arguments")
	}
	if replayIncomplete(value) {
		return agento11y.HookEvaluateRequest{}, "Masked, rewritten or truncated tool input"
	}
	obj, ok := value.(generationSpanJSONObject)
	if err != nil || !ok {
		return agento11y.HookEvaluateRequest{}, "Malformed or ambiguous tool input"
	}
	// Codex imports use the event type when the shell call has no name.
	if host == "codex" && call.Name == "local_shell_call" {
		if kind, ok := obj.values["type"]; ok && kind != "local_shell_call" {
			return agento11y.HookEvaluateRequest{}, "Unrecognized Codex shell event"
		}
		if nested, present := obj.values["action"]; present {
			action, ok := nested.(generationSpanJSONObject)
			if !ok || action.raw["command"] == nil || (action.raw["type"] != nil && action.values["type"] != "exec") {
				return agento11y.HookEvaluateRequest{}, "Unrecognized Codex shell action"
			}
		} else if obj.raw["command"] == nil {
			return agento11y.HookEvaluateRequest{}, "Missing Codex shell command"
		}
		call.Name = "local_shell"
	}
	if replayShellTool.MatchString(strings.TrimSpace(call.Name)) && !replayShellInput(obj.values) {
		return agento11y.HookEvaluateRequest{}, "Missing or ambiguous shell command"
	}
	if !replayRequiredArguments(host, call.Name, obj.values) {
		return agento11y.HookEvaluateRequest{}, "Missing required tool arguments"
	}
	if (host == "agy" || host == "antigravity") && call.Name == "run_command" && obj.raw["CommandLine"] != nil {
		cmd, ok := obj.values["CommandLine"].(string)
		if !ok || strings.TrimSpace(cmd) == "" || obj.raw["command"] != nil {
			return agento11y.HookEvaluateRequest{}, "Invalid or ambiguous Antigravity command"
		}
		obj.raw["command"] = obj.raw["CommandLine"]
		delete(obj.raw, "CommandLine")
		call.InputJSON, err = json.Marshal(obj.raw)
		if err != nil {
			return agento11y.HookEvaluateRequest{}, "Malformed tool input"
		}
	}
	return agento11y.HookEvaluateRequest{
		Phase:   agento11y.HookPhasePostflight,
		Context: hook,
		Input: agento11y.HookInput{Output: []agento11y.Message{{
			Role:  agento11y.RoleAssistant,
			Parts: []agento11y.Part{agento11y.ToolCallPart(*call)},
		}}},
	}, ""
}

// Pi and OpenCode imports can substitute {} for absent arguments. Tools that
// take no arguments and tools with unknown schemas may legitimately send {}.
func replayRequiredArguments(host, tool string, fields map[string]any) bool {
	hasText := func(keys ...string) bool {
		for _, key := range keys {
			if value, ok := fields[key].(string); ok && strings.TrimSpace(value) != "" {
				return true
			}
		}
		return false
	}
	hasPath := func() bool {
		return hasText("path", "file", "file_path", "filepath", "filePath", "file_name", "filename",
			"target_file", "targetFile", "TargetFile", "AbsolutePath", "absolute_path")
	}
	knownEditor := host == "opencode" || host == "pi" || host == "claude-code"
	switch toolNameKey(tool) {
	case "invalid":
		return host != "opencode"
	case "write":
		_, hasContent := fields["content"].(string)
		return hasPath() && (!knownEditor || hasContent)
	case "edit", "multiedit":
		return hasPath() && (!knownEditor || replayEdits(fields))
	case "read", "read_file", "view_file", "write_file", "create_file", "edit_file", "str_replace_editor":
		return hasPath()
	case "grep", "grep_search", "glob", "find":
		return hasText("pattern", "query", "Query", "regex")
	case "apply_patch":
		return hasText("command", "patch", "input", "patchText", "patch_text")
	case "fetch", "webfetch", "web_fetch":
		return hasText("url")
	case "websearch", "web_search":
		return hasText("query")
	}
	return true
}

func replayEdits(fields map[string]any) bool {
	if _, present := fields["edits"]; !present {
		return replayEditPair(fields)
	}
	edits, _ := fields["edits"].([]any)
	for _, item := range edits {
		edit, ok := item.(generationSpanJSONObject)
		if !ok || !replayEditPair(edit.values) {
			return false
		}
	}
	return len(edits) > 0
}

func replayEditPair(fields map[string]any) bool {
	for _, pair := range [][2]string{{"oldText", "newText"}, {"oldString", "newString"}, {"old_string", "new_string"}} {
		_, oldOK := fields[pair[0]].(string)
		_, newOK := fields[pair[1]].(string)
		if oldOK && newOK {
			return true
		}
	}
	return false
}

func replayShellInput(fields map[string]any) bool {
	// The shell evaluator also reads nested commands such as Codex's
	// action.command. A second command would make the attempt ambiguous.
	var command any
	var count int
	var visit func(any)
	visit = func(value any) {
		switch v := value.(type) {
		case generationSpanJSONObject:
			for key, field := range v.values {
				switch strings.ToLower(key) {
				case "command", "cmd", "script", "commandline":
					count++
					command = field
				default:
					visit(field)
				}
			}
		case []any:
			for _, item := range v {
				visit(item)
			}
		}
	}
	visit(generationSpanJSONObject{values: fields})
	if count != 1 {
		return false
	}
	switch cmd := command.(type) {
	case string:
		return strings.TrimSpace(cmd) != ""
	case []any:
		for i, arg := range cmd {
			if s, ok := arg.(string); !ok || (i == 0 && strings.TrimSpace(s) == "") {
				return false
			}
		}
		return len(cmd) > 0
	default:
		return false
	}
}

func replayIncomplete(value any) bool {
	switch v := value.(type) {
	case string:
		s := strings.ToLower(v)
		return strings.Contains(s, "[redacted") || strings.Contains(s, "[truncated]") ||
			strings.Contains(s, "[masked]") || strings.Contains(s, "[rewritten]") ||
			strings.Contains(s, "<redacted>") || s == "***"
	case generationSpanJSONObject:
		for key, field := range v.values {
			if replayIncomplete(key) || replayIncomplete(field) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, replayIncomplete)
	}
	return false
}
