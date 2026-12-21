package local

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
	"github.com/stretchr/testify/require"
)

func replaySourceCall(id, input string) agento11y.Part {
	return agento11y.ToolCallPart(agento11y.ToolCall{ID: id, Name: "Bash", InputJSON: json.RawMessage(input)})
}

func checkReplayReduction(t *testing.T, s *Storage) {
	t.Helper()
	files, err := s.conversationFiles()
	require.NoError(t, err)
	for _, file := range files {
		data, err := os.ReadFile(file.path)
		require.NoError(t, err)
		for line := range bytes.Lines(data) {
			line = bytes.TrimRight(line, "\r\n")
			reduced, err := reduceReplayRecord(line)
			require.NoError(t, err)
			var full replayRecord
			if json.Unmarshal(line, &full) != nil {
				require.NotNil(t, reduced)
				require.Nil(t, reduced.data)
				continue
			}
			n := replayOutputCount(line)
			if n == 0 {
				require.Nil(t, reduced)
				continue
			}
			require.NotNil(t, reduced)
			compact, err := decodeSQLRaw(rawCodecDeflate, reduced.data)
			require.NoError(t, err)
			require.Len(t, compact, reduced.size)
			var got replayRecord
			require.NoError(t, json.Unmarshal(compact, &got))
			require.Equal(t, full.adapter(), got.adapter())
			require.Equal(t, full.hookContext(full.adapter()), got.hookContext(got.adapter()))
			visit := func(data []byte, version string) []replayOccurrence {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				session := replaySession{file: file, records: map[int]*periodGeneration{0: {outputCalls: n}}}
				var calls []replayOccurrence
				session.visitRecord(ctx, cancel, 0, data, version, func(c replayOccurrence) error {
					calls = append(calls, c)
					return nil
				})
				require.NoError(t, context.Cause(ctx))
				return calls
			}
			require.Equal(t, visit(line, recordVersion(line)), visit(compact, recordVersionFromDigest(reduced.digest[:])))
		}
	}
}

func replaySourceRead(t *testing.T, s *Storage, scope replayScope) (replayCoverage, []replayOccurrence) {
	t.Helper()
	checkReplayReduction(t, s)
	want, err := s.replayScope(t.Context(), scope)
	require.NoError(t, err)
	var calls []replayOccurrence
	got, err := s.scanReplay(t.Context(), scope, func(call replayOccurrence) error {
		calls = append(calls, call)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Len(t, calls, got.Calls)
	return got, calls
}

func replaySourceCompare(t *testing.T, s *Storage, scope replayScope, rules ...guardeval.Rule) *replayComparison {
	t.Helper()
	checkReplayReduction(t, s)
	data, err := guardeval.EncodeRules(rules)
	require.NoError(t, err)
	snap := guardSnapshot{data: data, rules: rules}
	proposal, err := snap.buildProposal(guardDraft{Enabled: true})
	require.NoError(t, err)
	result, err := s.compareReplay(t.Context(), scope, snap, proposal)
	require.NoError(t, err)
	return result
}

func TestReplaySourceLatestOutputs(t *testing.T) {
	s := newStorage(t)
	scope := replayScope{Days: 7, Before: mustParse(t, "2026-10-12T10:00:00Z")}
	const received = "2026-10-11T12:00:00Z"
	first := replaySourceCall("same", `{"command":"echo first"}`)
	second := replaySourceCall("same", `{"command":"echo second"}`)
	anon := replaySourceCall("", `{"command":"echo third"}`)
	orphan := agento11y.ToolResultPart(agento11y.ToolResult{ToolCallID: "missing", Name: "Read"})
	writeGen(t, s, "a", "g", agento11y.Generation{Output: []agento11y.Message{{Parts: []agento11y.Part{anon}}}}, received)
	before, _ := replaySourceRead(t, s, scope)
	require.Equal(t, 1, before.Calls)
	writeGen(t, s, "a", "history", agento11y.Generation{
		Input:  []agento11y.Message{{Parts: []agento11y.Part{first, second, anon}}},
		Output: []agento11y.Message{{Parts: []agento11y.Part{orphan}}},
	}, received)
	writeGen(t, s, "a", "g", agento11y.Generation{
		AgentName: "opencode:plan/reviewer", Model: agento11y.ModelRef{Name: "requested", Provider: "provider"}, ResponseModel: "returned",
		Output: []agento11y.Message{{Parts: []agento11y.Part{agento11y.TextPart("text"), first, orphan}}, {Parts: []agento11y.Part{second, anon}}},
	}, received)
	for range 2 {
		writeGen(t, s, "a", "", agento11y.Generation{Output: []agento11y.Message{{Parts: []agento11y.Part{anon}}}}, received)
	}
	coverage, calls := replaySourceRead(t, s, scope)
	require.Equal(t, 1, coverage.Sessions)
	require.Len(t, calls, 5)
	for i, want := range []agento11y.Part{first, second, anon, anon, anon} {
		call := calls[i]
		require.Empty(t, call.Invalid)
		require.Equal(t, "a", call.Conversation)
		require.Equal(t, mustParse(t, received), call.At)
		if i < 3 {
			require.Equal(t, "g", call.Generation)
			require.Equal(t, 2, call.Record)
			require.Equal(t, i, call.Ordinal)
			require.Equal(t, "opencode:plan/reviewer", call.Request.Context.AgentName)
			require.Equal(t, &agento11y.HookModel{Name: "requested", Provider: "provider"}, call.Request.Context.Model)
		} else {
			require.Empty(t, call.Generation)
			require.Equal(t, i, call.Record)
			require.Zero(t, call.Ordinal)
		}
		require.Equal(t, "a", call.Request.Context.ConversationID)
		require.Equal(t, agento11y.HookPhasePostflight, call.Request.Phase)
		require.Equal(t, agento11y.HookInput{Output: []agento11y.Message{{Role: agento11y.RoleAssistant, Parts: []agento11y.Part{want}}}}, call.Request.Input)
	}
}

func migrateReplayStorage(t *testing.T, s *Storage) {
	t.Helper()
	db, err := openSQLStore(s.Dir(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	s.sql = db
	runTestMigration(t, s)
	require.NoError(t, os.Rename(s.Path(ConversationsDir), s.Path("legacy")))
}

func TestReplayInputsAcrossMigration(t *testing.T) {
	s := newStorage(t)
	scope := replayScope{Days: 7, Before: mustParse(t, "2026-10-11T00:00:00Z")}
	const part = `{"tool_call":{"name":"Bash","input_json":{"command":"pwd"}}}`
	const line = `{"generation":{"output":[{"parts":[` + part + `,` + part + `]}]}, "received_at":"2026-10-10T00:00:00Z"}`
	appendRaw(t, filepath.Join(s.Dir(), ConversationsDir, "a.jsonl"), line+"\r\nnot JSON\n"+line+"\n")
	appendRaw(t, filepath.Join(s.Dir(), ConversationsDir, "unreadable.jsonl"), "not JSON\n")
	capture := func() (string, []string) {
		t.Helper()
		var keys []string
		coverage, inputs, err := s.replayInputs(t.Context(), scope, func(call replayOccurrence, key string) error {
			require.Empty(t, call.Invalid)
			require.Empty(t, call.Generation)
			require.Empty(t, call.Request.Context.ConversationID)
			require.Equal(t, recordVersion([]byte(line)), call.RecordVersion)
			require.NotContains(t, keys, key)
			keys = append(keys, key)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 2, coverage.Unreadable)
		require.Len(t, keys, 4)
		return inputs, keys
	}
	inputs, keys := capture()
	migrateReplayStorage(t, s)
	after, migratedKeys := capture()
	require.Equal(t, inputs, after)
	require.Equal(t, keys, migratedKeys)
}

func TestReplaySourceSQLiteSnapshot(t *testing.T) {
	s := newSQLiteStorage(t)
	scope := replayScope{Days: 7, Before: mustParse(t, "2026-10-11T00:00:00Z")}
	write := func(id, at, input string) {
		t.Helper()
		writeGen(t, s, id, id, agento11y.Generation{Output: packRequest("Bash", input).Input.Output}, at)
	}
	const older = "2026-10-10T00:00:00Z"
	write("b", older, `{"command":"echo old"}`)
	write("a", "2026-10-10T01:00:00Z", `{"command":"pwd"}`)
	_, before, err := s.replayInputs(t.Context(), scope, nil)
	require.NoError(t, err)
	var visited []string
	_, during, err := s.replayInputs(t.Context(), scope, func(call replayOccurrence, _ string) error {
		visited = append(visited, call.Conversation)
		if call.Conversation == "a" {
			// Both summaries are ready, but replay has not read b's arguments yet.
			write("b", older, `{"command":"echo new"}`)
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, visited)
	require.Equal(t, before, during)
	_, after, err := s.replayInputs(t.Context(), scope, nil)
	require.NoError(t, err)
	require.NotEqual(t, before, after)
}

func TestReplaySourceScope(t *testing.T) {
	s := newStorage(t)
	before := mustParse(t, "2026-10-12T10:00:00Z")
	since := before.Add(-7 * 24 * time.Hour)
	const secret = "ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	write := func(session, id, agent, project string, start, end time.Time) {
		writeGen(t, s, session, id, agento11y.Generation{
			AgentName: agent, StartedAt: start, CompletedAt: end, Tags: map[string]string{"cwd": project},
			Output: []agento11y.Message{{Parts: []agento11y.Part{replaySourceCall("x", `{"command":"echo ok"}`)}}},
		}, before.Format(time.RFC3339Nano))
	}
	write("a", "earlier", "old", "/one/repo", since.Add(-time.Nanosecond), since)
	write("a", "lower", "claude-code/subagent", "", since, before)
	write("a", "other-host", "opencode:plan", "", time.Time{}, since)
	write("a", "upper", "late", "", before, before)
	write("b", "inner", "opencode:build/child", "/two/repo", since.Add(time.Hour), before)
	write("b", "replace", "replaced", "", since, before)
	write("b", "replace", "replaced", "", before, before)
	write("c", "unnamed", "", "", since, since)
	write("d", "private", secret, "/"+secret, since, since)
	decoded := recordDecodes(&s.summaries)
	scope := replayScope{Days: 7, Before: before}
	all, _ := replaySourceRead(t, s, scope)
	require.Equal(t, 5, all.Calls)
	require.Equal(t, 4, all.Sessions)
	require.Len(t, all.Projects, 4)
	require.Len(t, all.Agents, 4)
	encoded, err := json.Marshal(all)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), secret)
	id := func(facets []replayFacet, label string) string {
		t.Helper()
		for _, f := range facets {
			if f.Label == label {
				require.NotEmpty(t, f.ID)
				require.NotEqual(t, label, f.ID)
				return f.ID
			}
		}
		t.Fatalf("missing facet %q", label)
		return ""
	}
	one, two := id(all.Projects, "/one/repo"), id(all.Projects, "/two/repo")
	require.NotEqual(t, one, two)
	opencode, claude := id(all.Agents, "opencode"), id(all.Agents, "claude-code")
	for _, tc := range []struct {
		projects, agents []string
		calls, sessions  int
	}{
		{[]string{one}, nil, 2, 1},
		{[]string{two}, []string{claude}, 0, 0},
		{[]string{one, two}, []string{claude, opencode}, 3, 2},
		{nil, []string{opencode}, 2, 2},
		{[]string{id(all.Projects, "Unknown")}, []string{id(all.Agents, "Unknown")}, 1, 1},
	} {
		scope.Projects, scope.Agents = tc.projects, tc.agents
		got, _ := replaySourceRead(t, s, scope)
		require.Equal(t, tc.calls, got.Calls)
		require.Equal(t, tc.sessions, got.Sessions)
		require.Equal(t, all.Projects, got.Projects)
		require.Equal(t, all.Agents, got.Agents)
	}
	require.Len(t, *decoded, 4)
	for _, bad := range []replayScope{
		{Days: 30}, {Days: 91, Before: before},
		{Days: 7, Before: before, Agents: []string{one}},
		{Days: 7, Before: before, Projects: []string{one, one}},
		{Days: 7, Before: before, Projects: []string{"/one/repo"}},
	} {
		_, err := s.replayScope(t.Context(), bad)
		require.ErrorIs(t, err, errReplayScope)
	}
}

func TestReplaySourceAgentFacetMasksBeforeHostSplit(t *testing.T) {
	s := newStorage(t)
	scope := replayScope{Days: 7, Before: mustParse(t, "2026-10-11T00:00:00Z")}
	const first = "Bearer abcdefghijklmnopqrs"
	const second = "Bearer 1234567890123456789"
	for id, agent := range map[string]string{"a": first + "/child", "b": first + "/other", "c": second + "/child"} {
		writeGen(t, s, "a", id, agento11y.Generation{
			AgentName: agent, Output: packRequest("Bash", `{"command":"pwd"}`).Input.Output,
		}, "2026-10-10T00:00:00Z")
	}
	scope.Agents = []string{replayDigest("agent", first)}
	got, _ := replaySourceRead(t, s, scope)
	require.Equal(t, 2, got.Calls)
	require.Len(t, got.Agents, 2)
	require.NotEqual(t, got.Agents[0].ID, got.Agents[1].ID)
	for _, facet := range got.Agents {
		require.Equal(t, replayText(first+"/child"), facet.Label)
	}
}

func TestReplaySourceWorkspacePerGeneration(t *testing.T) {
	s := newStorage(t)
	scope := replayScope{Days: 7, Before: mustParse(t, "2026-10-11T00:00:00Z")}
	for _, project := range []string{"/a", "/b", ""} {
		writeGen(t, s, "a", "turn"+project, agento11y.Generation{
			AgentName: "codex", Tags: map[string]string{"cwd": project},
			Output: packRequest("Bash", `{"command":"git reset --hard"}`).Input.Output,
		}, "2026-10-10T00:00:00Z")
	}
	all, calls := replaySourceRead(t, s, scope)
	require.Equal(t, 1, all.Sessions)
	require.Len(t, all.Projects, 2)
	require.Equal(t, "/a", calls[0].Project)
	require.Equal(t, "/b", calls[1].Project)
	require.Equal(t, "/a", calls[2].Project)
	scope.Projects = []string{replayDigest("project", "/b")}
	git, err := packRule(packGit)
	require.NoError(t, err)
	got := replaySourceCompare(t, s, scope, git)
	require.Equal(t, 1, got.Coverage.Calls)
	require.Len(t, got.rows, 1)
	require.Equal(t, "/b", got.rows[0].Project)
}

func TestReplaySourceInputs(t *testing.T) {
	const args = `{"command":"echo hi"}`
	for _, tc := range []struct{ name, agent, tool, input, want string }{
		{"object", "pi", "Bash", args, args},
		{"proto bytes", "pi", "Bash", `"` + base64.StdEncoding.EncodeToString([]byte(args)) + `"`, args},
		{"copilot", "copilot", "Bash", `"{\"command\":\"echo hi\"}"`, args},
		{"no unverified wrapper", "pi", "Bash", `"{\"command\":\"echo hi\"}"`, ""},
		{"antigravity", "agy", "run_command", `{"CommandLine":"echo hi","Other":1}`, `{"command":"echo hi","Other":1}`},
		{"other host", "pi", "run_command", `{"CommandLine":"echo hi"}`, `{"CommandLine":"echo hi"}`},
		{"ambiguous", "agy", "run_command", `{"CommandLine":"echo hi","command":"echo other"}`, ""},
		{"missing", "pi", "Bash", "", ""},
		{"empty shell command", "opencode:build", "Bash", `{}`, ""},
		{"malformed command", "pi", "Bash", `{"command":null}`, ""},
		{"conflicting commands", "pi", "Bash", `{"command":"one","cmd":"two"}`, ""},
		{"argv", "codex", "shell", `{"cmd":["echo","hi"]}`, `{"cmd":["echo","hi"]}`},
		{"nested argv", "codex", "local_shell", `{"action":{"command":["echo","hi"]}}`, `{"action":{"command":["echo","hi"]}}`},
		{"nested conflict", "codex", "local_shell", `{"command":"pwd","action":{"command":["git","push","--force"]}}`, ""},
		{"nested aliases", "codex", "local_shell", `{"action":{"command":"one","cmd":"two"}}`, ""},
		{"nested array conflict", "pi", "bash", `{"cmd":"pwd","actions":[{"script":"other"}]}`, ""},
		{"missing nested command", "codex", "local_shell", `{"action":{"type":"exec"}}`, ""},
		{"bad nested argv", "codex", "local_shell", `{"action":{"command":[42]}}`, ""},
		{"no command", "pi", "Bash", `{"cwd":"/tmp"}`, ""},
		{"missing read", "opencode:build", "read", `{}`, ""},
		{"missing path", "pi", "read", `{"offset":10}`, ""},
		{"empty path", "claude-code", "Read", `{"file_path":" "}`, ""},
		{"read", "opencode:build", "read", `{"filePath":"a"}`, `{"filePath":"a"}`},
		{"empty write", "pi", "write", `{}`, ""},
		{"missing write content", "opencode:build", "write", `{"filePath":"a"}`, ""},
		{"empty file", "pi", "write", `{"path":"a","content":""}`, `{"path":"a","content":""}`},
		{"missing edits", "pi", "edit", `{"path":"a"}`, ""},
		{"edit", "pi", "edit", `{"path":"a","edits":[{"oldText":"a","newText":""}]}`, `{"path":"a","edits":[{"oldText":"a","newText":""}]}`},
		{"empty fetch", "opencode:plan", "fetch", `{}`, ""},
		{"invalid tool", "opencode:build", "invalid", `{}`, ""},
		{"no arguments directory listing", "pi", "ls", `{}`, `{}`},
		{"unverified event", "pi", "local_shell_call", args, args},
		{"unrecognized shell action", "codex", "local_shell_call", `{"action":{"type":"other","command":"pwd"}}`, ""},
		{"empty patch", "codex", "apply_patch", `{}`, ""},
		{"empty search", "opencode:build", "grep", `{}`, ""},
		{"no arguments needed", "pi", "ListTools", `{}`, `{}`},
		{"unnamed", "pi", "", args, ""},
		{"malformed", "copilot", "Bash", `"{bad"`, ""},
		{"duplicate key", "pi", "Bash", `{"command":"one","command":"two"}`, ""},
		{"not object", "pi", "Bash", `[]`, ""},
		{"null", "pi", "Bash", `null`, ""},
		{"bounded input", "pi", "Bash", `"{\"command\": [truncated]"`, ""},
		{"truncated import", "pi", "Bash", `"[TRUNCATED]"`, ""},
		{"masked nested", "pi", "Bash", `{"command":["echo","\u005bREDACTED:github-token]"]}`, ""},
		{"rewritten", "copilot", "Bash", `{"command":"echo [REDACTED]"}`, ""},
		{"masked wrapper", "copilot", "Bash", `"{\"command\":\"echo [REDACTED]\"}"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStorage(t)
			part := replaySourceCall("", tc.input)
			part.ToolCall.Name = tc.tool
			writeGen(t, s, "a", "one", agento11y.Generation{AgentName: tc.agent, Output: []agento11y.Message{{Parts: []agento11y.Part{part}}}}, "2026-10-10T00:00:00Z")
			_, got := replaySourceRead(t, s, replayScope{Days: 30, Before: mustParse(t, "2026-10-11T00:00:00Z")})
			require.Len(t, got, 1)
			if tc.want == "" {
				require.NotEmpty(t, got[0].Invalid)
				require.Empty(t, got[0].Request.Input.Output)
				return
			}
			require.Empty(t, got[0].Invalid)
			call := got[0].Request.Input.Output[0].Parts[0].ToolCall
			require.Equal(t, tc.tool, call.Name)
			require.JSONEq(t, tc.want, string(call.InputJSON))
		})
	}
}

func TestReplaySourceImportedCalls(t *testing.T) {
	s := newStorage(t)
	scope := replayScope{Days: 7, Before: mustParse(t, "2026-10-11T00:00:00Z")}
	write := func(id, agent, tool, args string) {
		writeGen(t, s, "a", id, agento11y.Generation{
			AgentName: agent, Metadata: map[string]any{history.MetaBackfill: true},
			Output: packRequest(tool, args).Input.Output,
		}, "2026-10-10T00:00:00Z")
	}
	git, err := packRule(packGit)
	require.NoError(t, err)
	write("missing", "opencode:build", "read", `{}`)
	write("ambiguous", "codex", "local_shell", `{"command":"pwd","action":{"command":["git","push","--force"]}}`)
	gaps := replaySourceCompare(t, s, scope, git)
	require.Equal(t, 2, gaps.Stats.Current[replayUnknown])
	require.Equal(t, 2, gaps.Stats.Proposed[replayUnknown])
	require.Empty(t, gaps.rows)
	write("shell", "codex", "local_shell_call", `{"type":"local_shell_call","action":{"type":"exec","command":["bash","-lc","git push --force"]}}`)
	write("noargs", "pi", "ListTools", `{}`)
	got := replaySourceCompare(t, s, scope, git)
	require.Equal(t, 4, got.Coverage.Calls)
	require.Equal(t, 1, got.Stats.Proposed[replayAllowed])
	require.Len(t, got.rows, 1)
	require.Equal(t, "shell", got.rows[0].Generation)
	require.Equal(t, "force-push", got.rows[0].Command)
}

func TestReplaySourceCoverage(t *testing.T) {
	s := newStorage(t)
	path := filepath.Join(s.Dir(), ConversationsDir, "a.jsonl")
	data := `not JSON

{"generation":{"output":[{"parts":[{"tool_call":{}},{"tool_call":{}}]}]}}
{"received_at":"2026-10-10T00:00:00Z","generation":{"output":42}}
{"received_at":"2026-10-10T00:00:00Z","generation":{"id":"a","input":42,"output":[{"parts":[{"tool_call":{"name":"Bash","input_json":{"command":"echo ok"}}}]}]}}
{"received_at":"2026-10-10T00:00:00Z","generation":{"id":"b","output":[{"parts":[{"tool_call":{"name":123}},{"tool_call":{"name":"Bash"}}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	got, calls := replaySourceRead(t, s, replayScope{Days: 90, Before: mustParse(t, "2026-10-11T00:00:00Z")})
	require.Equal(t, 2, got.Unreadable)
	require.Equal(t, 1, got.Unplaced)
	require.Len(t, calls, 3)
	require.Empty(t, calls[0].Invalid)
	require.Equal(t, 3, calls[0].Record)
	require.NotEmpty(t, calls[1].Invalid)
	require.NotEmpty(t, calls[2].Invalid)
}

func TestReplaySourceContext(t *testing.T) {
	s := newStorage(t)
	const received = "2026-10-10T00:00:00Z"
	gen := agento11y.Generation{
		AgentName: "pi", AgentVersion: "1.2", Tags: map[string]string{"cwd": "/repo", "masked": "[REDACTED]"},
		Output: []agento11y.Message{{Parts: []agento11y.Part{replaySourceCall("", `{"command":"echo"}`)}}},
	}
	writeGen(t, s, "a", "live", gen, received)
	gen.Metadata = map[string]any{history.MetaBackfill: true, history.MetaMissingModel: true}
	gen.Model = agento11y.ModelRef{Provider: "pi", Name: "unknown"}
	writeGen(t, s, "a", "import", gen, received)
	gen.Metadata, gen.AgentName = nil, "claude-code/child"
	writeGen(t, s, "a", "go-hook", gen, received)
	_, calls := replaySourceRead(t, s, replayScope{Days: 30, Before: mustParse(t, "2026-10-11T00:00:00Z")})
	require.Len(t, calls, 3)
	require.Equal(t, "1.2", calls[0].Request.Context.AgentVersion)
	require.Equal(t, map[string]string{"cwd": "/repo"}, calls[0].Request.Context.Tags)
	require.Nil(t, calls[1].Request.Context.Model)
	require.Empty(t, calls[1].Request.Context.Tags)
	require.Empty(t, calls[2].Request.Context.Tags)
	require.Empty(t, calls[2].Request.Context.AgentVersion)
	require.Equal(t, "claude-code/child", calls[2].Request.Context.AgentName)
}

func TestReplaySourceHookSelectors(t *testing.T) {
	const slug = "cursor-grok-4.6-high-fast"
	model := agento11y.ModelRef{Name: "grok-4.6", Provider: "x-ai"}
	for _, tc := range []struct {
		name                  string
		gen                   agento11y.Generation
		field, value, outcome string
	}{
		{"Codex child", agento11y.Generation{AgentName: "codex/subagent", Tags: map[string]string{"entrypoint": "codex", "codex.thread_source": "subagent"}}, "agent_name", "codex", replayBlocked},
		{"renamed Codex child", agento11y.Generation{AgentName: "org/bot/subagent", Tags: map[string]string{"entrypoint": "codex", "codex.thread_source": "subagent"}}, "agent_name", "org/bot", replayBlocked},
		{"Codex import", agento11y.Generation{AgentName: "codex/subagent", Metadata: map[string]any{history.MetaBackfill: true}}, "agent_name", "custom", replayUnknown},
		{"Claude Code sidechain", agento11y.Generation{AgentName: "claude-code/reviewer", Tags: map[string]string{"subagent": "true"}}, "agent_name", "claude-code", replayBlocked},
		{"OpenCode mode", agento11y.Generation{AgentName: "opencode:plan"}, "agent_name", "opencode:plan", replayBlocked},
		{"Cursor model", agento11y.Generation{AgentName: "cursor", Model: model, ResponseModel: slug}, "model.name", slug, replayBlocked},
		{"renamed Grok Build model", agento11y.Generation{AgentName: "custom", Tags: map[string]string{"entrypoint": "grok-build"}, Model: model, ResponseModel: slug}, "model.name", slug, replayBlocked},
		{"Cursor session version", agento11y.Generation{AgentName: "cursor", AgentVersion: "1.1"}, "agent_version", "1.2", replayUnknown},
		{"reported Cursor provider", agento11y.Generation{AgentName: "cursor", Model: agento11y.ModelRef{Name: "private", Provider: "internal"}, ResponseModel: "private"}, "model.provider", "internal", replayBlocked},
		{"missing Cursor slug", agento11y.Generation{AgentName: "grok-build", Model: model}, "model.name", slug, replayUnknown},
		{"masked Cursor slug", agento11y.Generation{AgentName: "cursor", Model: model, ResponseModel: "[REDACTED]"}, "model.name", slug, replayUnknown},
		{"inferred Cursor provider", agento11y.Generation{AgentName: "cursor", Model: model, ResponseModel: slug}, "model.provider", "cursor", replayUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStorage(t)
			tc.gen.Output = packRequest("Bash", `{"command":"pwd"}`).Input.Output
			writeGen(t, s, "a", "one", tc.gen, "2026-10-10T00:00:00Z")
			rule := guardeval.Rule{RuleID: "deny", Match: map[string]any{tc.field: tc.value}, ToolFilter: &guardeval.ToolFilterConfig{BlockedNames: []string{"Bash"}}}
			got := replaySourceCompare(t, s, replayScope{Days: 7, Before: mustParse(t, "2026-10-11T00:00:00Z")}, rule)
			require.Equal(t, 1, got.Stats.Proposed[tc.outcome])
			if tc.outcome == replayBlocked {
				require.Len(t, got.rows, 1)
				require.Equal(t, tc.gen.AgentName, got.rows[0].Agent)
			} else {
				require.Equal(t, 1, got.Stats.Current[replayUnknown])
			}
		})
	}
}

func TestReplaySourceLimits(t *testing.T) {
	scope := replayScope{Days: 30, Before: mustParse(t, "2026-10-11T00:00:00Z")}
	t.Run("calls only limit a run", func(t *testing.T) {
		s := newStorage(t)
		path := filepath.Join(s.Dir(), ConversationsDir, "a.jsonl")
		data := `{"received_at":"2026-10-10T00:00:00Z","generation":{"output":[{"parts":[` + strings.Repeat(`{"tool_call":{}},`, maxReplayCalls) + `{"tool_call":{}}]}]}}`
		require.NoError(t, os.WriteFile(path, []byte(data), 0600))
		got, err := s.replayScope(t.Context(), scope)
		require.NoError(t, err)
		require.Equal(t, maxReplayCalls+1, got.Calls)
		got, err = s.scanReplay(t.Context(), scope, func(replayOccurrence) error {
			t.Fatal("visited oversized scope")
			return nil
		})
		require.ErrorIs(t, err, errReplayCalls)
		require.ErrorContains(t, err, fmt.Sprintf("%d calls selected, %d allowed", maxReplayCalls+1, maxReplayCalls))
		require.Zero(t, got)
	})
	t.Run("cold bytes", func(t *testing.T) {
		s := newStorage(t)
		path := filepath.Join(s.Dir(), ConversationsDir, "a.jsonl")
		require.NoError(t, os.WriteFile(path, nil, 0600))
		require.NoError(t, os.Truncate(path, maxReplayReadBytes+1))
		_, err := s.replayScope(t.Context(), scope)
		require.ErrorIs(t, err, errReplayRead)
		require.Empty(t, s.summaries.inflight)
		require.Empty(t, s.summaries.entries)
	})
	t.Run("cold SQLite summaries read no records", func(t *testing.T) {
		s := newSQLiteStorage(t)
		writeGen(t, s, "a", "g", agento11y.Generation{
			Output: []agento11y.Message{{Parts: []agento11y.Part{replaySourceCall("c", `{"command":"ls"}`)}}},
		}, "2026-10-10T00:00:00Z")
		_, err := s.sql.db.Exec(`UPDATE conversation SET raw_bytes = ?`, maxReplayReadBytes+1)
		require.NoError(t, err)
		got, err := s.replayScope(t.Context(), scope)
		require.NoError(t, err)
		require.Equal(t, 1, got.Calls)
		_, err = s.scanReplay(t.Context(), scope, func(replayOccurrence) error { return nil })
		require.NoError(t, err)
	})
	t.Run("bytes across all selected sessions", func(t *testing.T) {
		forEachStorage(t, func(t *testing.T, s *Storage) {
			const size = maxReplayReadBytes/2 + 1
			for _, id := range []string{"a", "b", "c"} {
				writeGen(t, s, id, "g", agento11y.Generation{Output: packRequest("Bash", `{"command":"pwd"}`).Input.Output}, "2026-10-10T00:00:00Z")
				if s.sqlOnly {
					_, err := s.sql.db.Exec(`UPDATE replay_record SET record_bytes=?,record=x'00' WHERE conv_id=?`, size, id)
					require.NoError(t, err)
				} else {
					file := conversationFileFor(t, s, id)
					entry, err := s.summaries.get(file)
					require.NoError(t, err)
					require.NoError(t, os.Truncate(file.path, size))
					// Simulate a warm summary without parsing hundreds of MiB.
					entry.size, entry.modTime = size, conversationFileFor(t, s, id).modTime
				}
			}
			_, err := s.scanReplay(t.Context(), scope, func(replayOccurrence) error {
				t.Fatal("visited oversized selection")
				return nil
			})
			require.ErrorIs(t, err, errReplayRead)
			require.ErrorContains(t, err, fmt.Sprintf("%d bytes requested, %d allowed", 3*size, maxReplayReadBytes))
		})
	})
	t.Run("cancel while waiting for a cold summary", func(t *testing.T) {
		s := newStorage(t)
		writeGen(t, s, "a", "g", agento11y.Generation{}, "2026-10-10T00:00:00Z")
		file := conversationFileFor(t, s, "a")
		_, flight, owned := s.summaries.claim(file)
		require.True(t, owned)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := s.replayScope(ctx, scope)
			done <- err
		}()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(time.Second):
			t.Error("replay waited for a shared decode after its deadline")
		}
		_, err := s.summaries.fill(t.Context(), file, flight, nil, decodeFileSummaryContext)
		require.NoError(t, err)
	})
	t.Run("stop mid record", func(t *testing.T) {
		s := newStorage(t)
		part := replaySourceCall("", `{"command":"echo"}`)
		writeGen(t, s, "a", "g", agento11y.Generation{Output: []agento11y.Message{{Parts: []agento11y.Part{part, part}}}}, "2026-10-10T00:00:00Z")
		for _, want := range []error{context.Canceled, errors.New("visitor stopped")} {
			ctx, cancel := context.WithCancel(t.Context())
			visits := 0
			got, err := s.scanReplay(ctx, scope, func(replayOccurrence) error {
				visits++
				if errors.Is(want, context.Canceled) {
					cancel()
					return nil
				}
				return want
			})
			cancel()
			require.ErrorIs(t, err, want)
			require.Equal(t, 1, visits)
			require.Zero(t, got)
		}
	})
}
