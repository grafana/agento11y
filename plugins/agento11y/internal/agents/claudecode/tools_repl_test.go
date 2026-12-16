package claudecode

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// replCallLine builds an assistant line whose only block is a REPL tool call
// running the given script.
func replCallLine(sessionID, requestID, id, script, ts string) string {
	return buildHookAssistantLineAt(sessionID, requestID, "tool_use", ts, []any{map[string]any{
		"type": "tool_use", "id": id, "name": "REPL",
		"input": map[string]any{"script": script},
	}}, 7)
}

// namedToolCallLine builds an assistant line whose only block is a call to the
// named tool with the given input.
func namedToolCallLine(sessionID, requestID, id, name string, input map[string]any, ts string) string {
	return buildHookAssistantLineAt(sessionID, requestID, "tool_use", ts, []any{map[string]any{
		"type": "tool_use", "id": id, "name": name, "input": input,
	}}, 7)
}

func spanAttrs(span *tracepb.Span) map[string]string {
	attrs := map[string]string{}
	for _, a := range span.Attributes {
		attrs[a.Key] = a.Value.GetStringValue()
	}
	return attrs
}

type wantToolSpan struct {
	callID string
	name   string
	skill  string // expected gen_ai.skill.name; "" means the attribute is absent
}

// checkToolSpans asserts the exported tool spans match want, in order, each
// parented on a generation span, and that no pending tools remain in state.
func checkToolSpans(t *testing.T, session string, tools []*tracepb.Span, gens map[string]*tracepb.Span, want []wantToolSpan) {
	t.Helper()
	if len(tools) != len(want) {
		names := make([]string, 0, len(tools))
		for _, s := range tools {
			names = append(names, s.Name)
		}
		t.Fatalf("tool spans = %v, want %d spans", names, len(want))
	}
	for i, w := range want {
		attrs := spanAttrs(tools[i])
		if attrs["gen_ai.tool.call.id"] != w.callID {
			t.Errorf("span %d call id = %q, want %q", i, attrs["gen_ai.tool.call.id"], w.callID)
		}
		if tools[i].Name != w.name {
			t.Errorf("span %d name = %q, want %q", i, tools[i].Name, w.name)
		}
		if got := attrs["gen_ai.skill.name"]; got != w.skill {
			t.Errorf("span %d gen_ai.skill.name = %q, want %q", i, got, w.skill)
		}
		if gens[hex.EncodeToString(tools[i].ParentSpanId)] == nil {
			t.Errorf("span %d (%s) is not a child of a generation span", i, tools[i].Name)
		}
	}
	if pending := state.Load(session).Tools.Pending; len(pending) != 0 {
		t.Errorf("pending tools left in state: %v", pending)
	}
}

// TestHook_REPLSkillLoadMarksTheREPLCall checks that a skill loaded from
// inside a REPL script counts as a skill load on the REPL call's own span:
// Claude Code writes no Skill tool_use for it, but the assistant lines after
// the REPL result carry attributionSkill, and the span must carry
// gen_ai.skill.name like a native Skill load does.
func TestHook_REPLSkillLoadMarksTheREPLCall(t *testing.T) {
	const session = "repl-skill-session"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help and check my bindings", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "keybindings-help"),
	}
	for _, mode := range []agento11y.ContentCaptureMode{
		agento11y.ContentCaptureModeMetadataOnly,
		agento11y.ContentCaptureModeNoToolContent,
		agento11y.ContentCaptureModeFull,
		agento11y.ContentCaptureModeFullWithMetadataSpans,
	} {
		for _, split := range []bool{false, true} {
			name := mode.String()
			if split {
				name += "/split"
			}
			t.Run(name, func(t *testing.T) {
				batches := [][]string{lines}
				if split {
					// The REPL result and the attributed answer arrive with the
					// next hook, after the call was already observed.
					batches = [][]string{lines[:2], lines[2:]}
				}
				tools, gens, metrics := runSlashHook(t, mode, session, batches)
				checkToolSpans(t, session, tools, gens, []wantToolSpan{
					{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
				})
				attrs := spanAttrs(tools[0])
				if attrs["gen_ai.tool.name"] != "REPL" || attrs["gen_ai.tool.type"] != "function" ||
					attrs["gen_ai.conversation.id"] != session {
					t.Errorf("REPL span attributes = %v, want the REPL tool identity kept", attrs)
				}
				switch mode {
				case agento11y.ContentCaptureModeMetadataOnly:
					if attrs["gen_ai.tool.call.arguments"] != "" {
						t.Errorf("metadata-only REPL span carries arguments %q", attrs["gen_ai.tool.call.arguments"])
					}
				case agento11y.ContentCaptureModeFull:
					if !strings.Contains(attrs["gen_ai.tool.call.arguments"], "tools.Skill") {
						t.Errorf("full-mode REPL span lost its arguments: %q", attrs["gen_ai.tool.call.arguments"])
					}
				}

				found := false
				for _, metric := range metrics {
					if metric.Name != "gen_ai.client.operation.duration" {
						continue
					}
					for _, point := range metric.GetHistogram().GetDataPoints() {
						m := map[string]string{}
						for _, a := range point.Attributes {
							m[a.Key] = a.Value.GetStringValue()
						}
						if m["gen_ai.operation.name"] != "execute_tool" {
							continue
						}
						found = true
						if m["gen_ai.tool.name"] != "REPL" || m["gen_ai.skill.name"] != "keybindings-help" ||
							m["agento11y.tool.execution.kind"] != "load_skill" {
							t.Errorf("tool metric attributes = %v, want the REPL load_skill labels", m)
						}
					}
				}
				if !found {
					t.Error("no load_skill duration metric for the REPL skill load")
				}
			})
		}
	}
}

// twoREPLCallsLine builds one assistant line holding two REPL tool calls,
// as Claude Code writes when the model calls the REPL tool twice in one
// turn. Both calls share the line's source range, so their Call.Start is
// equal and recency cannot separate them.
func twoREPLCallsLine(sessionID, requestID, id1, script1, id2, script2, ts string) string {
	return buildHookAssistantLineAt(sessionID, requestID, "tool_use", ts, []any{
		map[string]any{"type": "tool_use", "id": id1, "name": "REPL", "input": map[string]any{"script": script1}},
		map[string]any{"type": "tool_use", "id": id2, "name": "REPL", "input": map[string]any{"script": script2}},
	}, 7)
}

// TestHook_REPLSkillParallelCalls covers two REPL calls that both finish
// before the attributed line arrives. Recency alone would mark the newer
// call even when the older one ran the load, so the call whose own script
// loads the skill wins; when neither script mentions it, the newest call
// is still the pick.
func TestHook_REPLSkillParallelCalls(t *testing.T) {
	const session = "repl-skill-parallel"
	answer := func(req, ts string) string {
		return withAttribution(t, buildHookAssistantJSONLAt(session, req, "end_turn", "answer", 5, ts), "keybindings-help")
	}
	tests := []struct {
		name  string
		lines []string
		want  []wantToolSpan
	}{
		{
			name: "older call loads the skill, newer call runs something else",
			lines: []string{
				buildHookUserJSONLAt(session, "load keybindings-help and list files", "2025-06-01T12:00:00Z"),
				replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
				buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
				replCallLine(session, "req_b", "repl-2", `tools.Bash({command: "ls"})`, "2025-06-01T12:00:03Z"),
				buildHookToolResultJSONLAt(session, "repl-2", "file list", "2025-06-01T12:00:04Z"),
				answer("req_c", "2025-06-01T12:00:05Z"),
			},
			want: []wantToolSpan{
				{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
				{callID: "repl-2", name: "execute_tool REPL"},
			},
		},
		{
			name: "both calls in one line, only one script loads the skill",
			lines: []string{
				buildHookUserJSONLAt(session, "load keybindings-help and list files", "2025-06-01T12:00:00Z"),
				twoREPLCallsLine(session, "req_a",
					"repl-1", `tools.Skill({skill: "keybindings-help"})`,
					"repl-2", `tools.Bash({command: "ls"})`, "2025-06-01T12:00:01Z"),
				buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
				buildHookToolResultJSONLAt(session, "repl-2", "file list", "2025-06-01T12:00:03Z"),
				answer("req_b", "2025-06-01T12:00:04Z"),
			},
			want: []wantToolSpan{
				{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
				{callID: "repl-2", name: "execute_tool REPL"},
			},
		},
		{
			name: "neither script mentions the skill, newest call wins",
			lines: []string{
				buildHookUserJSONLAt(session, "list files, then check the directory", "2025-06-01T12:00:00Z"),
				replCallLine(session, "req_a", "repl-1", `tools.Bash({command: "ls"})`, "2025-06-01T12:00:01Z"),
				buildHookToolResultJSONLAt(session, "repl-1", "file list", "2025-06-01T12:00:02Z"),
				replCallLine(session, "req_b", "repl-2", `tools.Bash({command: "pwd"})`, "2025-06-01T12:00:03Z"),
				buildHookToolResultJSONLAt(session, "repl-2", "/home/user", "2025-06-01T12:00:04Z"),
				answer("req_c", "2025-06-01T12:00:05Z"),
			},
			want: []wantToolSpan{
				{callID: "repl-1", name: "execute_tool REPL"},
				{callID: "repl-2", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{tt.lines})
			checkToolSpans(t, session, tools, gens, tt.want)
		})
	}
}

// TestHook_REPLSkillUnattributedLineDoesNotRearm checks that an assistant
// line with no attributionSkill — the shape of the notices Claude Code
// writes itself, such as API errors — does not reset the stored
// attribution. If it did, the next line repeating the current skill would
// look like a fresh load and mark an unrelated REPL call.
func TestHook_REPLSkillUnattributedLineDoesNotRearm(t *testing.T) {
	const session = "repl-skill-rearm"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help, then list files", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "keybindings-help"),
		// A line Claude Code wrote itself carries no attributionSkill.
		buildHookAssistantJSONLAt(session, "req_c", "end_turn", "API error: overloaded, retrying", 5, "2025-06-01T12:00:04Z"),
		replCallLine(session, "req_d", "repl-2", `tools.Bash({command: "ls"})`, "2025-06-01T12:00:05Z"),
		buildHookToolResultJSONLAt(session, "repl-2", "file list", "2025-06-01T12:00:06Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_e", "end_turn", "answer", 5, "2025-06-01T12:00:07Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
		{callID: "repl-2", name: "execute_tool REPL"},
	})
}

// runREPLHookBatches runs the hook once per batch like runSlashHook, but
// lets the test inspect state between batches: attribution state only
// proves itself across separate hook reads of one transcript.
func runREPLHookBatches(t *testing.T, session string, batches [][]string, afterBatch func(int)) ([]*tracepb.Span, map[string]*tracepb.Span) {
	t.Helper()
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AGENTO11Y_CONTENT_CAPTURE_MODE", agento11y.ContentCaptureModeMetadataOnly.String())
	var mu sync.Mutex
	var spans []*tracepb.Span
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/generations:export":
			r.Body = io.NopCloser(bytes.NewReader(body))
			acceptGenerationExport(w, r)
		case "/v1/traces":
			var request coltracepb.ExportTraceServiceRequest
			if err := proto.Unmarshal(body, &request); err != nil {
				t.Error(err)
			}
			for _, resource := range request.ResourceSpans {
				for _, scope := range resource.ScopeSpans {
					spans = append(spans, scope.Spans...)
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	setHookExportEnv(t, server.URL)
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)

	path := filepath.Join(t.TempDir(), "session.jsonl")
	input := hookInput{HookEventName: "Stop", SessionID: session, TranscriptPath: path}
	var written []string
	for i, batch := range batches {
		written = append(written, batch...)
		if err := os.WriteFile(path, []byte(strings.Join(written, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runHookForTest(t, input)
		if afterBatch != nil {
			afterBatch(i)
		}
	}
	var tools []*tracepb.Span
	gens := map[string]*tracepb.Span{}
	for _, span := range spans {
		switch {
		case strings.HasPrefix(span.Name, "execute_tool"):
			tools = append(tools, span)
		case strings.HasPrefix(span.Name, "generateText"):
			gens[hex.EncodeToString(span.SpanId)] = span
		}
	}
	return tools, gens
}

// TestHook_REPLSkillAttributionPersistsAcrossHooks checks that the stored
// attribution survives from one hook read to the next: a skill repeated in
// a later batch is not a new load, and a change to another skill in that
// batch still marks its own REPL call.
func TestHook_REPLSkillAttributionPersistsAcrossHooks(t *testing.T) {
	const session = "repl-skill-persistence"
	batch1 := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "keybindings-help"),
	}
	batch2 := []string{
		replCallLine(session, "req_c", "repl-2", `tools.Bash({command: "ls"})`, "2025-06-01T12:00:04Z"),
		buildHookToolResultJSONLAt(session, "repl-2", "file list", "2025-06-01T12:00:05Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_d", "end_turn", "answer", 5, "2025-06-01T12:00:06Z"), "keybindings-help"),
		replCallLine(session, "req_e", "repl-3", `tools.Skill({skill: "review"})`, "2025-06-01T12:00:07Z"),
		buildHookToolResultJSONLAt(session, "repl-3", "skill loaded", "2025-06-01T12:00:08Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_f", "end_turn", "answer", 5, "2025-06-01T12:00:09Z"), "review"),
	}
	tools, gens := runREPLHookBatches(t, session, [][]string{batch1, batch2}, func(batch int) {
		attrs := state.Load(session).Tools.Attributions
		if len(attrs) != 1 {
			t.Fatalf("after batch %d: attributions = %v, want exactly one stored value", batch, attrs)
		}
		want := "keybindings-help"
		if batch == 1 {
			want = "review"
		}
		for _, v := range attrs {
			if v != want {
				t.Errorf("after batch %d: stored attribution = %q, want %q", batch, v, want)
			}
		}
	})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
		{callID: "repl-2", name: "execute_tool REPL"},
		{callID: "repl-3", name: "execute_tool REPL review", skill: "review"},
	})
}

// TestHook_REPLSkillReloadInLaterTurnIsReported checks that the stored
// attribution is forgotten at a turn boundary: the same skill loaded again
// in a later turn is a new load and marks that turn's REPL call too. A
// line with no attributionSkill must not clear the value (that is the
// API-error case TestHook_REPLSkillUnattributedLineDoesNotRearm covers);
// only a genuine new user prompt ends the turn the attribution belongs
// to, so without the reset the second load would compare equal to the
// stored value and never be reported.
func TestHook_REPLSkillReloadInLaterTurnIsReported(t *testing.T) {
	const session = "repl-skill-reload"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "keybindings-help"),
		// A new prompt ends the turn; the plain answer after it carries
		// no attributionSkill.
		buildHookUserJSONLAt(session, "thanks, one more question", "2025-06-01T12:00:04Z"),
		buildHookAssistantJSONLAt(session, "req_c", "end_turn", "answer", 5, "2025-06-01T12:00:05Z"),
		// The same skill loaded again, in a later turn.
		buildHookUserJSONLAt(session, "load keybindings-help again", "2025-06-01T12:00:06Z"),
		replCallLine(session, "req_d", "repl-2", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:07Z"),
		buildHookToolResultJSONLAt(session, "repl-2", "skill loaded", "2025-06-01T12:00:08Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_e", "end_turn", "answer", 5, "2025-06-01T12:00:09Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
		{callID: "repl-2", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_REPLSkillLoadSurvivesDroppedSlashCandidate checks that a REPL
// load is still reported when a slash candidate exists alongside it and
// is then dropped: the user invoked the skill as a slash command, but its
// expansion carries no skill body and the next generation is not
// attributed to it, so associateSlashSkills deletes the candidate. The
// REPL mark linked to that candidate stands once it is gone.
func TestHook_REPLSkillLoadSurvivesDroppedSlashCandidate(t *testing.T) {
	const session = "repl-skill-dropped-slash"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		slashUserLine(session, "cmd-1", "", "2025-06-01T12:00:02.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-1", "cmd-1", "2025-06-01T12:00:02.6Z", true, "expanded prompt"),
		// The next generation is not attributed to the skill.
		buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"),
		// A later generation is attributed to it: the REPL call loaded it.
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_c", "end_turn", "answer", 5, "2025-06-01T12:00:04Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_REPLSkillLoadNotDoubleReportedWhenSlashConfirms checks the other
// side of the dropped-candidate fix: when the slash candidate is confirmed
// (its expansion carries the skill body and the next generation is
// attributed to it), the load is reported once, on the slash call, and the
// REPL call that also loaded it stays unmarked.
func TestHook_REPLSkillLoadNotDoubleReportedWhenSlashConfirms(t *testing.T) {
	const session = "repl-skill-slash-confirms"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		slashUserLine(session, "cmd-1", "", "2025-06-01T12:00:02.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-1", "cmd-1", "2025-06-01T12:00:02.6Z", true, []any{map[string]any{
			"type": "text", "text": "Base directory for this skill: /private/skills/keybindings-help\n\nskill body",
		}}),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL"},
		{callID: "slash:cmd-1", name: "execute_tool Skill keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_REPLSkillLoadAndSlashInSeparateTurnsAreBothReported checks that
// a REPL load in one turn and a confirmed slash load of the same skill in
// a later turn are two loads, not one: the withdrawal on slash
// confirmation must only reach the REPL mark linked to that candidate,
// never a mark from another turn.
func TestHook_REPLSkillLoadAndSlashInSeparateTurnsAreBothReported(t *testing.T) {
	const session = "repl-skill-slash-separate-turns"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "keybindings-help"),
		// A new prompt ends the turn; the slash command starts the next.
		buildHookUserJSONLAt(session, "now load it again", "2025-06-01T12:00:04Z"),
		slashUserLine(session, "cmd-1", "", "2025-06-01T12:00:04.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-1", "cmd-1", "2025-06-01T12:00:04.6Z", true, []any{map[string]any{
			"type": "text", "text": "Base directory for this skill: /private/skills/keybindings-help\n\nskill body",
		}}),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_c", "end_turn", "answer", 5, "2025-06-01T12:00:05Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
		{callID: "slash:cmd-1", name: "execute_tool Skill keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_REPLSkillLoadAfterConfirmedSlashInEarlierTurn checks the
// reverse order of the separate-turns case: a confirmed slash load in
// turn 1 must not withdraw a REPL load of the same skill in turn 2.
// The slash candidate's expansion came before the REPL call's result,
// so the mark is not linked to it.
func TestHook_REPLSkillLoadAfterConfirmedSlashInEarlierTurn(t *testing.T) {
	const session = "repl-skill-after-slash"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		slashUserLine(session, "cmd-1", "", "2025-06-01T12:00:00.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-1", "cmd-1", "2025-06-01T12:00:00.6Z", true, []any{map[string]any{
			"type": "text", "text": "Base directory for this skill: /private/skills/keybindings-help\n\nskill body",
		}}),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_a", "end_turn", "answer", 5, "2025-06-01T12:00:01Z"), "keybindings-help"),
		// A new prompt ends the turn; the same skill loads again through
		// a REPL call.
		buildHookUserJSONLAt(session, "load it again", "2025-06-01T12:00:02Z"),
		replCallLine(session, "req_b", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:03Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:04Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_c", "end_turn", "answer", 5, "2025-06-01T12:00:05Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
		{callID: "slash:cmd-1", name: "execute_tool Skill keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_REPLSkillLoadAfterNativeSkillInEarlierTurn checks that a
// native Skill load in turn 1 does not block a REPL load of the same
// skill in turn 2: the native call's result came before the REPL call's
// result, so it is a separate load.
func TestHook_REPLSkillLoadAfterNativeSkillInEarlierTurn(t *testing.T) {
	const session = "repl-skill-after-native"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		namedToolCallLine(session, "req_a", "skill-1", "Skill", map[string]any{"skill": "keybindings-help"}, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "skill-1", "skill loaded", "2025-06-01T12:00:02Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "keybindings-help"),
		// A new prompt ends the turn; the same skill loads again through
		// a REPL call.
		buildHookUserJSONLAt(session, "load it again", "2025-06-01T12:00:04Z"),
		replCallLine(session, "req_c", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:05Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:06Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_d", "end_turn", "answer", 5, "2025-06-01T12:00:07Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
		{callID: "skill-1", name: "execute_tool Skill keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_REPLSkillLoadWaitsForOutstandingNativeSkill checks that a
// native Skill call still waiting for its result defers the REPL mark:
// the native call will report the load once its result arrives, so the
// REPL call stays unmarked.
func TestHook_REPLSkillLoadWaitsForOutstandingNativeSkill(t *testing.T) {
	const session = "repl-skill-outstanding-native"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help two ways", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		namedToolCallLine(session, "req_b", "skill-1", "Skill", map[string]any{"skill": "keybindings-help"}, "2025-06-01T12:00:03Z"),
		// The attribution arrives before the native call's result.
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_c", "end_turn", "answer", 5, "2025-06-01T12:00:04Z"), "keybindings-help"),
		buildHookToolResultJSONLAt(session, "skill-1", "skill loaded", "2025-06-01T12:00:05Z"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL"},
		{callID: "skill-1", name: "execute_tool Skill keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_REPLSkillLoadWaitsForOutstandingNativeSkillOverFinishedOne
// pins the native pick: a finished native call from before the REPL
// call's result must not displace a native call still waiting for its
// result. The waiting call defers the REPL mark, so the load is reported
// once by each native call and never by the REPL call.
func TestHook_REPLSkillLoadWaitsForOutstandingNativeSkillOverFinishedOne(t *testing.T) {
	const session = "repl-skill-waiting-native-wins"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help three ways", "2025-06-01T12:00:00Z"),
		namedToolCallLine(session, "req_a", "skill-1", "Skill", map[string]any{"skill": "keybindings-help"}, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "skill-1", "skill loaded", "2025-06-01T12:00:02Z"),
		replCallLine(session, "req_b", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:03Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:04Z"),
		namedToolCallLine(session, "req_c", "skill-2", "Skill", map[string]any{"skill": "keybindings-help"}, "2025-06-01T12:00:05Z"),
		// The attribution arrives before the second native call's result.
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_d", "end_turn", "answer", 5, "2025-06-01T12:00:06Z"), "keybindings-help"),
		buildHookToolResultJSONLAt(session, "skill-2", "skill loaded", "2025-06-01T12:00:07Z"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL"},
		{callID: "skill-1", name: "execute_tool Skill keybindings-help", skill: "keybindings-help"},
		{callID: "skill-2", name: "execute_tool Skill keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_REPLSkillLoadReportedOnceWhenLinkedSlashDropsAndAnotherConfirms
// checks that a REPL load is reported exactly once when the slash
// candidate its mark is linked to is dropped but another slash candidate
// for the same skill is confirmed: the mark follows the link to the
// confirmed candidate and stands down.
func TestHook_REPLSkillLoadReportedOnceWhenLinkedSlashDropsAndAnotherConfirms(t *testing.T) {
	const session = "repl-skill-two-slash"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		slashUserLine(session, "cmd-1", "", "2025-06-01T12:00:02.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-1", "cmd-1", "2025-06-01T12:00:02.6Z", true, "expanded prompt"),
		// The next generation is not attributed to the skill, so the
		// first candidate is dropped.
		buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"),
		slashUserLine(session, "cmd-2", "", "2025-06-01T12:00:03.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-2", "cmd-2", "2025-06-01T12:00:03.6Z", true, []any{map[string]any{
			"type": "text", "text": "Base directory for this skill: /private/skills/keybindings-help\n\nskill body",
		}}),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_c", "end_turn", "answer", 5, "2025-06-01T12:00:04Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL"},
		{callID: "slash:cmd-2", name: "execute_tool Skill keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_REPLSkillLoadReportedByREPLWhenBothSlashCandidatesDrop checks
// the other side: when the linked candidate and the next one are both
// dropped, no slash call accounts for the load, so the REPL mark stands
// and the REPL span carries the skill.
func TestHook_REPLSkillLoadReportedByREPLWhenBothSlashCandidatesDrop(t *testing.T) {
	const session = "repl-skill-two-slash-drop"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		slashUserLine(session, "cmd-1", "", "2025-06-01T12:00:02.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-1", "cmd-1", "2025-06-01T12:00:02.6Z", true, "expanded prompt"),
		buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"),
		slashUserLine(session, "cmd-2", "", "2025-06-01T12:00:03.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-2", "cmd-2", "2025-06-01T12:00:03.6Z", true, "expanded prompt"),
		buildHookAssistantJSONLAt(session, "req_c", "end_turn", "answer", 5, "2025-06-01T12:00:04Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_d", "end_turn", "answer", 5, "2025-06-01T12:00:05Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
	})
}

// TestRelinkPreemptedMarksKeepsMarkForUnreadyCandidate checks the Cursor
// Bugbot finding on #1205: a replacement slash candidate whose parent is
// set but not ready can still be dropped, so the REPL mark must link to it
// instead of standing down. Only a ready candidate withdraws the mark at
// once.
func TestRelinkPreemptedMarksKeepsMarkForUnreadyCandidate(t *testing.T) {
	const session = "repl-skill-relink-unready"
	newState := func(ready bool) *state.Session {
		return &state.Session{Tools: state.ToolState{Pending: map[string]*state.PendingTool{
			"repl-1": {
				SessionID: session, Path: "transcript.jsonl", Name: "REPL",
				Result:          &state.ToolResult{ToolSource: state.ToolSource{End: 100}},
				AttributedSkill: "keybindings-help", PreemptedBy: "slash:cmd-1", AttributedAt: 90,
			},
			"slash:cmd-2": {
				SessionID: session, Path: "transcript.jsonl", Slash: true,
				SkillName: "keybindings-help",
				Call:      &state.ToolSource{Start: 50, End: 60},
				Result:    &state.ToolResult{ToolSource: state.ToolSource{End: 200}},
				Parent:    state.ToolParent{ID: "gen-1", Ready: ready},
			},
		}}}
	}
	dropped := &state.PendingTool{SessionID: session, Path: "transcript.jsonl"}

	t.Run("unready candidate keeps the mark linked", func(t *testing.T) {
		st := newState(false)
		relinkPreemptedMarks(st, "slash:cmd-1", dropped)
		repl := st.Tools.Pending["repl-1"]
		if repl.AttributedSkill != "keybindings-help" {
			t.Errorf("AttributedSkill = %q, want %q", repl.AttributedSkill, "keybindings-help")
		}
		if repl.PreemptedBy != "slash:cmd-2" {
			t.Errorf("PreemptedBy = %q, want %q", repl.PreemptedBy, "slash:cmd-2")
		}
	})

	t.Run("ready candidate withdraws the mark", func(t *testing.T) {
		st := newState(true)
		relinkPreemptedMarks(st, "slash:cmd-1", dropped)
		repl := st.Tools.Pending["repl-1"]
		if repl.AttributedSkill != "" {
			t.Errorf("AttributedSkill = %q, want empty", repl.AttributedSkill)
		}
		if repl.PreemptedBy != "" {
			t.Errorf("PreemptedBy = %q, want empty", repl.PreemptedBy)
		}
	})
}

// TestAssociateSlashSkillsKeepsMarkWhenCandidateDropsAfterFailedRecord checks
// the Cursor Bugbot finding on #1205 at the association level: a slash
// candidate associated in one run, whose generation's record then fails,
// stays unready, so the REPL mark must not stand down at association.
// When the candidate is dropped in a later run, the mark survives and the
// REPL span still carries the skill.
func TestAssociateSlashSkillsKeepsMarkWhenCandidateDropsAfterFailedRecord(t *testing.T) {
	const session = "repl-skill-failed-record"
	const path = "transcript.jsonl"
	// associateSlashSkills normalizes the path, so the pending tools must
	// carry the normalized form to be seen at all.
	normPath := toolPath(path)
	st := &state.Session{Tools: state.ToolState{Pending: map[string]*state.PendingTool{
		"repl-1": {
			SessionID: session, Path: normPath, Scope: normPath, Name: "REPL",
			Call:            &state.ToolSource{Start: 10, End: 20},
			Result:          &state.ToolResult{ToolSource: state.ToolSource{Start: 30, End: 100}},
			AttributedSkill: "keybindings-help", AttributedAt: 300, PreemptedBy: "slash:cmd-1",
		},
		"slash:cmd-1": {
			SessionID: session, Path: normPath, Scope: normPath, Slash: true,
			SkillName: "keybindings-help",
			Call:      &state.ToolSource{Start: 50, End: 60},
			Result:    &state.ToolResult{ToolSource: state.ToolSource{Start: 150, End: 200}},
		},
	}}}
	// Run 1: the first generation is attributed to the skill, so the
	// candidate is associated — but no captureToolParent call runs, so it
	// stays unready, as after a failed record.
	gens := []agento11y.Generation{{ID: "gen-a", Model: agento11y.ModelRef{Name: "claude", Provider: "anthropic"}}}
	sources := map[int]transcript.Line{0: {SessionID: session, StartOffset: 300, AttributionSkill: "keybindings-help"}}
	associateSlashSkills(st, path, sources, gens, make([][]*state.PendingTool, 1))
	cand := st.Tools.Pending["slash:cmd-1"]
	if cand == nil {
		t.Fatal("slash candidate was dropped in run 1")
	}
	if cand.Parent.ID != "gen-a" || cand.Parent.Ready {
		t.Errorf("candidate parent = %+v, want ID gen-a, Ready false", cand.Parent)
	}
	if repl := st.Tools.Pending["repl-1"]; repl.AttributedSkill != "keybindings-help" || repl.PreemptedBy != "slash:cmd-1" {
		t.Errorf("REPL mark after association = %q/%q, want keybindings-help/slash:cmd-1", repl.AttributedSkill, repl.PreemptedBy)
	}
	// Run 2: the next batch's first generation is not attributed to the
	// skill, so the candidate is dropped.
	gens2 := []agento11y.Generation{{ID: "gen-b", Model: agento11y.ModelRef{Name: "claude", Provider: "anthropic"}}}
	sources2 := map[int]transcript.Line{0: {SessionID: session, StartOffset: 400}}
	associateSlashSkills(st, path, sources2, gens2, make([][]*state.PendingTool, 1))
	if _, ok := st.Tools.Pending["slash:cmd-1"]; ok {
		t.Error("slash candidate was not dropped in run 2")
	}
	if repl := st.Tools.Pending["repl-1"]; repl.AttributedSkill != "keybindings-help" {
		t.Errorf("REPL AttributedSkill after drop = %q, want keybindings-help", repl.AttributedSkill)
	}
}

// TestWithdrawReadyLinkedMarksPinsDanglingAndUnreadyCases checks the
// pre-emission pass directly: a mark linked to a ready candidate stands
// down, a mark linked to an unready candidate stays, and a mark whose
// linked candidate is gone keeps the skill rather than losing the load.
func TestWithdrawReadyLinkedMarksPinsDanglingAndUnreadyCases(t *testing.T) {
	const session = "repl-skill-withdraw-cases"
	st := &state.Session{Tools: state.ToolState{Pending: map[string]*state.PendingTool{
		"repl-ready": {
			SessionID: session, Name: "REPL",
			AttributedSkill: "keybindings-help", PreemptedBy: "slash:ready",
		},
		"slash:ready": {
			SessionID: session, Slash: true, SkillName: "keybindings-help",
			Parent: state.ToolParent{ID: "gen-1", Ready: true},
		},
		"repl-unready": {
			SessionID: session, Name: "REPL",
			AttributedSkill: "keybindings-help", PreemptedBy: "slash:unready",
		},
		"slash:unready": {
			SessionID: session, Slash: true, SkillName: "keybindings-help",
			Parent: state.ToolParent{ID: "gen-2"},
		},
		"repl-dangling": {
			SessionID: session, Name: "REPL",
			AttributedSkill: "keybindings-help", PreemptedBy: "slash:gone",
		},
	}}}
	withdrawReadyLinkedMarks(st)
	if repl := st.Tools.Pending["repl-ready"]; repl.AttributedSkill != "" || repl.PreemptedBy != "" {
		t.Errorf("ready-linked mark = %q/%q, want empty", repl.AttributedSkill, repl.PreemptedBy)
	}
	if repl := st.Tools.Pending["repl-unready"]; repl.AttributedSkill != "keybindings-help" || repl.PreemptedBy != "slash:unready" {
		t.Errorf("unready-linked mark = %q/%q, want keybindings-help/slash:unready", repl.AttributedSkill, repl.PreemptedBy)
	}
	if repl := st.Tools.Pending["repl-dangling"]; repl.AttributedSkill != "keybindings-help" || repl.PreemptedBy != "slash:gone" {
		t.Errorf("dangling-linked mark = %q/%q, want keybindings-help/slash:gone", repl.AttributedSkill, repl.PreemptedBy)
	}
}

// TestHook_REPLSkillLoadReportedOnceWhenLinkedSlashDropsAndAnotherConfirmsSwappedIDs
// is the two-slash case with the command IDs swapped, so the confirmed
// candidate's key sorts before the dropped one's: associateSlashSkills
// confirms it first, and only the re-link's withdrawal of an
// already-confirmed candidate keeps the load to one span.
func TestHook_REPLSkillLoadReportedOnceWhenLinkedSlashDropsAndAnotherConfirmsSwappedIDs(t *testing.T) {
	const session = "repl-skill-two-slash-swapped"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		slashUserLine(session, "cmd-z", "", "2025-06-01T12:00:02.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-z", "cmd-z", "2025-06-01T12:00:02.6Z", true, "expanded prompt"),
		buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"),
		slashUserLine(session, "cmd-a", "", "2025-06-01T12:00:03.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-a", "cmd-a", "2025-06-01T12:00:03.6Z", true, []any{map[string]any{
			"type": "text", "text": "Base directory for this skill: /private/skills/keybindings-help\n\nskill body",
		}}),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_c", "end_turn", "answer", 5, "2025-06-01T12:00:04Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL"},
		{callID: "slash:cmd-a", name: "execute_tool Skill keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_REPLSkillLoadAndLaterSlashLoadAreBothReported checks that a
// slash command from a later prompt is a separate load: the REPL mark's
// link must not follow it when the earlier candidate is dropped, so both
// spans carry the skill.
func TestHook_REPLSkillLoadAndLaterSlashLoadAreBothReported(t *testing.T) {
	const session = "repl-skill-later-slash"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		slashUserLine(session, "cmd-1", "", "2025-06-01T12:00:02.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-1", "cmd-1", "2025-06-01T12:00:02.6Z", true, "expanded prompt"),
		// The next generation is not attributed to the skill, so the
		// first candidate is dropped.
		buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"),
		// A later generation is attributed to it: the REPL call loaded it.
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_c", "end_turn", "answer", 5, "2025-06-01T12:00:04Z"), "keybindings-help"),
		// A new prompt ends the turn; the user invokes the skill again.
		buildHookUserJSONLAt(session, "load it again", "2025-06-01T12:00:05Z"),
		slashUserLine(session, "cmd-2", "", "2025-06-01T12:00:05.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-2", "cmd-2", "2025-06-01T12:00:05.6Z", true, []any{map[string]any{
			"type": "text", "text": "Base directory for this skill: /private/skills/keybindings-help\n\nskill body",
		}}),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_d", "end_turn", "answer", 5, "2025-06-01T12:00:06Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
		{callID: "slash:cmd-2", name: "execute_tool Skill keybindings-help", skill: "keybindings-help"},
	})
}

// load: the skill persisting across later lines, attribution with no REPL
// load behind it, invalid names, a native Skill load in the same session,
// and two skills loaded through two REPL calls.
func TestHook_REPLSkillCases(t *testing.T) {
	const session = "repl-skill-cases"
	attributed := func(line, skill string) string {
		return withAttribution(t, line, skill)
	}
	answer := func(req, ts, skill string) string {
		line := buildHookAssistantJSONLAt(session, req, "end_turn", "answer", 5, ts)
		if skill == "" {
			return line
		}
		return attributed(line, skill)
	}
	tests := []struct {
		name    string
		batches [][]string
		want    []wantToolSpan
	}{
		{
			name: "skill persisting across later lines marks only the loading call",
			batches: [][]string{{
				buildHookUserJSONLAt(session, "load keybindings-help, then list files", "2025-06-01T12:00:00Z"),
				replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
				buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
				attributed(replCallLine(session, "req_b", "repl-2", `tools.Bash({command: "ls"})`, "2025-06-01T12:00:03Z"), "keybindings-help"),
				buildHookToolResultJSONLAt(session, "repl-2", "file list", "2025-06-01T12:00:04Z"),
				answer("req_c", "2025-06-01T12:00:05Z", "keybindings-help"),
			}},
			want: []wantToolSpan{
				{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
				{callID: "repl-2", name: "execute_tool REPL"},
			},
		},
		{
			name: "attribution with no REPL result behind it marks nothing",
			batches: [][]string{{
				buildHookUserJSONLAt(session, "list files", "2025-06-01T12:00:00Z"),
				namedToolCallLine(session, "req_a", "bash-1", "Bash", map[string]any{"command": "ls"}, "2025-06-01T12:00:01Z"),
				buildHookToolResultJSONLAt(session, "bash-1", "file list", "2025-06-01T12:00:02Z"),
				answer("req_b", "2025-06-01T12:00:03Z", "keybindings-help"),
			}},
			want: []wantToolSpan{
				{callID: "bash-1", name: "execute_tool Bash"},
			},
		},
		{
			name: "invalid attribution name marks nothing",
			batches: [][]string{{
				buildHookUserJSONLAt(session, "run a script", "2025-06-01T12:00:00Z"),
				replCallLine(session, "req_a", "repl-1", `tools.Bash({command: "ls"})`, "2025-06-01T12:00:01Z"),
				buildHookToolResultJSONLAt(session, "repl-1", "file list", "2025-06-01T12:00:02Z"),
				answer("req_b", "2025-06-01T12:00:03Z", "code review"),
			}},
			want: []wantToolSpan{
				{callID: "repl-1", name: "execute_tool REPL"},
			},
		},
		{
			name: "native Skill load after a REPL call keeps the mark on the Skill call",
			batches: [][]string{{
				buildHookUserJSONLAt(session, "run a script, then load review", "2025-06-01T12:00:00Z"),
				replCallLine(session, "req_a", "repl-1", `tools.Bash({command: "ls"})`, "2025-06-01T12:00:01Z"),
				buildHookToolResultJSONLAt(session, "repl-1", "file list", "2025-06-01T12:00:02Z"),
				namedToolCallLine(session, "req_b", "skill-1", "Skill", map[string]any{"skill": "review"}, "2025-06-01T12:00:03Z"),
				buildHookToolResultJSONLAt(session, "skill-1", "skill loaded", "2025-06-01T12:00:04Z"),
				answer("req_c", "2025-06-01T12:00:05Z", "review"),
			}},
			want: []wantToolSpan{
				{callID: "repl-1", name: "execute_tool REPL"},
				{callID: "skill-1", name: "execute_tool Skill review", skill: "review"},
			},
		},
		{
			name: "two skills loaded through two REPL calls each mark their own call",
			batches: [][]string{{
				buildHookUserJSONLAt(session, "load review, then load keybindings-help", "2025-06-01T12:00:00Z"),
				replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "review"})`, "2025-06-01T12:00:01Z"),
				buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
				attributed(replCallLine(session, "req_b", "repl-2", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:03Z"), "review"),
				buildHookToolResultJSONLAt(session, "repl-2", "skill loaded", "2025-06-01T12:00:04Z"),
				answer("req_c", "2025-06-01T12:00:05Z", "keybindings-help"),
			}},
			want: []wantToolSpan{
				{callID: "repl-1", name: "execute_tool REPL review", skill: "review"},
				{callID: "repl-2", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, tt.batches)
			checkToolSpans(t, session, tools, gens, tt.want)
		})
	}
}

// TestHook_REPLSecondSkillInOneScriptDoesNotMarkEarlierCall checks the
// Cursor Bugbot finding on #1205: one script loads two skills, so the
// attribution changes twice for the same REPL call. That call already
// carries the first skill and cannot carry the second, but the second
// change must not mark an earlier unmarked REPL call that loaded neither.
func TestHook_REPLSecondSkillInOneScriptDoesNotMarkEarlierCall(t *testing.T) {
	const session = "repl-skill-two-in-one-script"
	lines := []string{
		buildHookUserJSONLAt(session, "list files, then load review and keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Bash({command: "ls"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "file list", "2025-06-01T12:00:02Z"),
		replCallLine(session, "req_b", "repl-2", `tools.Skill({skill: "review"}); tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:03Z"),
		buildHookToolResultJSONLAt(session, "repl-2", "skills loaded", "2025-06-01T12:00:04Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_c", "end_turn", "answer", 5, "2025-06-01T12:00:05Z"), "review"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_d", "end_turn", "answer", 5, "2025-06-01T12:00:06Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL"},
		{callID: "repl-2", name: "execute_tool REPL review", skill: "review"},
	})
}

// TestHook_REPLSecondSkillMarksUnmarkedCallThatLoadsIt pins the other
// side: when a later unmarked REPL call's own script loads the second
// skill, that call is the load and is marked, even though an earlier
// marked call's script mentions the skill too.
func TestHook_REPLSecondSkillMarksUnmarkedCallThatLoadsIt(t *testing.T) {
	const session = "repl-skill-second-unmarked-loader"
	lines := []string{
		buildHookUserJSONLAt(session, "load review and keybindings-help, then keybindings-help again", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "review"}); tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skills loaded", "2025-06-01T12:00:02Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "review"),
		replCallLine(session, "req_c", "repl-2", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:04Z"),
		buildHookToolResultJSONLAt(session, "repl-2", "skill loaded", "2025-06-01T12:00:05Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_d", "end_turn", "answer", 5, "2025-06-01T12:00:06Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL review", skill: "review"},
		{callID: "repl-2", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
	})
}

// TestEmitPendingToolsHoldsLinkedREPLMarkUntilSlashResolves checks the
// Cursor Bugbot finding on #1205: a REPL span linked through PreemptedBy
// must not be emitted while its slash candidate is still unready, because
// emitting deletes the record and a candidate that later confirms would
// report the same load a second time. Once the candidate is ready, the
// mark stands down and both spans emit, the load counted once. The keys
// are the production toolKey form, under which the slash candidate sorts
// before the REPL call and emits first.
func TestEmitPendingToolsHoldsLinkedREPLMarkUntilSlashResolves(t *testing.T) {
	client, recorder := newSpanRecordingClient(t, agento11y.ContentCaptureModeMetadataOnly)
	ts := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	replKey := toolKey("repl-linked-emit", "transcript.jsonl", "toolu_1")
	slashKey := toolKey("repl-linked-emit", "transcript.jsonl", "slash:cmd-1")
	st := &state.Session{Tools: state.ToolState{Pending: map[string]*state.PendingTool{
		replKey: {
			SessionID: "repl-linked-emit", Name: "REPL", ID: "toolu_1",
			Call:            &state.ToolSource{Start: 10, End: 20, At: ts},
			Result:          &state.ToolResult{ToolSource: state.ToolSource{Start: 30, End: 100, At: ts.Add(time.Second)}},
			Parent:          state.ToolParent{ID: "gen-1", Ready: true},
			AttributedSkill: "keybindings-help", PreemptedBy: slashKey,
		},
		slashKey: {
			SessionID: "repl-linked-emit", Name: "Skill", ID: "slash:cmd-1", Slash: true,
			SkillName: "keybindings-help",
			Call:      &state.ToolSource{Start: 110, End: 120, At: ts.Add(2 * time.Second)},
			Result:    &state.ToolResult{ToolSource: state.ToolSource{Start: 130, End: 200, At: ts.Add(3 * time.Second)}},
			Parent:    state.ToolParent{ID: "gen-2"},
		},
	}}}
	clients := newRecordClients(client, agento11y.Config{}, nil)
	emitPendingTools(context.Background(), clients, st, agento11y.ContentCaptureModeMetadataOnly, nil)
	if spans := spansByName(recorder.Ended(), "execute_tool"); len(spans) != 0 {
		t.Fatalf("emitted %d tool spans while the slash candidate was unready, want 0", len(spans))
	}
	repl := st.Tools.Pending[replKey]
	if repl == nil || repl.AttributedSkill != "keybindings-help" || repl.PreemptedBy != slashKey {
		t.Fatalf("held REPL record = %+v, want it pending with its mark and link", repl)
	}
	// The candidate's parent generation records: the mark stands down and
	// both spans emit, with the skill only on the slash span.
	st.Tools.Pending[slashKey].Parent.Ready = true
	emitPendingTools(context.Background(), clients, st, agento11y.ContentCaptureModeMetadataOnly, nil)
	spans := spansByName(recorder.Ended(), "execute_tool")
	if len(spans) != 2 {
		t.Fatalf("emitted %d tool spans after the candidate resolved, want 2", len(spans))
	}
	for _, span := range spans {
		want := ""
		if spanAttr(span, "gen_ai.tool.call.id") == "slash:cmd-1" {
			want = "keybindings-help"
		}
		if got := spanAttr(span, "gen_ai.skill.name"); got != want {
			t.Errorf("span %s gen_ai.skill.name = %q, want %q", spanAttr(span, "gen_ai.tool.call.id"), got, want)
		}
	}
	if len(st.Tools.Pending) != 0 {
		t.Errorf("pending tools left after emission: %v", st.Tools.Pending)
	}
}

// TestHook_REPLSecondSkillDoesNotHideLaterTurnReload pins the boundary of
// the second-skill suppression: a marked call from an earlier turn whose
// script loaded the skill must not hide a later turn's reload of the same
// skill through a script that does not name it textually. The later call
// ran after the marked one, so the recency pick still marks it.
func TestHook_REPLSecondSkillDoesNotHideLaterTurnReload(t *testing.T) {
	const session = "repl-skill-later-turn-reload"
	lines := []string{
		buildHookUserJSONLAt(session, "load review and keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "review"}); tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skills loaded", "2025-06-01T12:00:02Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "review"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_c", "end_turn", "answer", 5, "2025-06-01T12:00:04Z"), "keybindings-help"),
		buildHookUserJSONLAt(session, "load keybindings-help again", "2025-06-01T12:00:05Z"),
		replCallLine(session, "req_d", "repl-2", `const s = "keybindings-help"; tools.Skill({skill: s})`, "2025-06-01T12:00:06Z"),
		buildHookToolResultJSONLAt(session, "repl-2", "skill loaded", "2025-06-01T12:00:07Z"),
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_e", "end_turn", "answer", 5, "2025-06-01T12:00:08Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL review", skill: "review"},
		{callID: "repl-2", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_HeldREPLSpanSurvivesSlashParentRecordFailure checks the Cursor
// Bugbot finding on #1205: the slash candidate's parent generation fails
// its HTTP record, so the candidate never becomes ready and the offset
// advances past that generation without a retry. The held REPL span must
// still emit, carrying the skill, instead of staying held until
// SessionEnd clears it.
func TestHook_HeldREPLSpanSurvivesSlashParentRecordFailure(t *testing.T) {
	const session = "repl-skill-held-record-failure"
	attributed := withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "keybindings-help")
	// A generation with no model name fails validation at record time.
	attributed = strings.ReplaceAll(attributed, `"model":"claude-opus-4"`, `"model":""`)
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		slashUserLine(session, "cmd-1", "", "2025-06-01T12:00:02.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-1", "cmd-1", "2025-06-01T12:00:02.6Z", true, []any{map[string]any{
			"type": "text", "text": "Base directory for this skill: /private/skills/keybindings-help\n\nskill body",
		}}),
		attributed,
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_HeldREPLSpanEmitsAtSessionEndWhenSlashNeverResolves checks the
// other half of the same finding: the slash candidate's parent generation
// sits in a backlog chunk the SessionEnd hook has no budget to reach, so
// the candidate is still unready when the session ends. SessionEnd must
// emit the held REPL span with its skill rather than discarding the
// completed observation with the pending tools it clears.
func TestHook_HeldREPLSpanEmitsAtSessionEndWhenSlashNeverResolves(t *testing.T) {
	oneChunkPerHook(t)
	setMaxTurnsPerHook(t, 1)
	const session = "repl-skill-held-session-end"
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		slashUserLine(session, "cmd-1", "", "2025-06-01T12:00:02.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-1", "cmd-1", "2025-06-01T12:00:02.6Z", true, []any{map[string]any{
			"type": "text", "text": "Base directory for this skill: /private/skills/keybindings-help\n\nskill body",
		}}),
		// The attributed turn would parent the slash candidate, but it
		// is the second turn and this hook exports one chunk of one.
		withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "keybindings-help"),
	}
	tools, gens, _ := runSlashHookEvent(t, agento11y.ContentCaptureModeMetadataOnly, session, "SessionEnd", [][]string{lines})
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "repl-1", name: "execute_tool REPL keybindings-help", skill: "keybindings-help"},
	})
}

// TestReleaseHeldREPLMarksRelinksBeforeStandingDown checks the release
// pass directly: dropping the unready candidate a mark is linked to
// re-links it first, so a second candidate that already confirmed still
// withdraws the mark instead of the load being reported twice, and a
// chain of unready candidates releases the mark with its skill.
func TestReleaseHeldREPLMarksRelinksBeforeStandingDown(t *testing.T) {
	const session = "repl-skill-release-relink"
	newState := func(secondReady bool) *state.Session {
		return &state.Session{Tools: state.ToolState{Pending: map[string]*state.PendingTool{
			"repl-1": {
				SessionID: session, Path: "transcript.jsonl", Scope: "transcript.jsonl", Name: "REPL",
				Result:          &state.ToolResult{ToolSource: state.ToolSource{End: 100}},
				AttributedSkill: "keybindings-help", PreemptedBy: "slash:cmd-1", AttributedAt: 300,
			},
			"slash:cmd-1": {
				SessionID: session, Path: "transcript.jsonl", Scope: "transcript.jsonl", Slash: true,
				SkillName: "keybindings-help",
				Call:      &state.ToolSource{Start: 110, End: 120},
				Result:    &state.ToolResult{ToolSource: state.ToolSource{End: 200}},
			},
			"slash:cmd-2": {
				SessionID: session, Path: "transcript.jsonl", Scope: "transcript.jsonl", Slash: true,
				SkillName: "keybindings-help",
				Call:      &state.ToolSource{Start: 210, End: 220},
				Result:    &state.ToolResult{ToolSource: state.ToolSource{End: 250}},
				Parent:    state.ToolParent{ID: "gen-2", Ready: secondReady},
			},
		}}}
	}

	t.Run("ready second candidate withdraws the mark", func(t *testing.T) {
		st := newState(true)
		releaseHeldREPLMarks(st)
		repl := st.Tools.Pending["repl-1"]
		if repl.AttributedSkill != "" || repl.PreemptedBy != "" {
			t.Errorf("mark = %q/%q, want withdrawn", repl.AttributedSkill, repl.PreemptedBy)
		}
		if _, ok := st.Tools.Pending["slash:cmd-1"]; ok {
			t.Error("unready candidate was not dropped")
		}
		if _, ok := st.Tools.Pending["slash:cmd-2"]; !ok {
			t.Error("ready candidate was dropped")
		}
	})

	t.Run("unready second candidate releases the mark", func(t *testing.T) {
		st := newState(false)
		releaseHeldREPLMarks(st)
		repl := st.Tools.Pending["repl-1"]
		if repl.AttributedSkill != "keybindings-help" || repl.PreemptedBy != "" {
			t.Errorf("mark = %q/%q, want keybindings-help with no link", repl.AttributedSkill, repl.PreemptedBy)
		}
		if len(st.Tools.Pending) != 1 {
			t.Errorf("pending = %v, want only the REPL record", st.Tools.Pending)
		}
	})
}

// TestHook_UnlinkedSlashSurvivesParentRecordFailure pins the boundary of
// the held-span fix: a slash candidate holding no REPL mark is not
// dropped when its parent generation's HTTP record fails, because a
// later generation can still parent it and its span is the only record
// of that load.
func TestHook_UnlinkedSlashSurvivesParentRecordFailure(t *testing.T) {
	const session = "slash-unlinked-record-failure"
	attributed := withAttribution(t, buildHookAssistantJSONLAt(session, "req_a", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "keybindings-help")
	attributed = strings.ReplaceAll(attributed, `"model":"claude-opus-4"`, `"model":""`)
	batches := [][]string{
		{
			buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
			slashUserLine(session, "cmd-1", "", "2025-06-01T12:00:01Z", false, slashRecord("/keybindings-help")),
			slashUserLine(session, "meta-1", "cmd-1", "2025-06-01T12:00:02Z", true, []any{map[string]any{
				"type": "text", "text": "Base directory for this skill: /private/skills/keybindings-help\n\nskill body",
			}}),
			attributed,
		},
		{
			buildHookUserJSONLAt(session, "thanks", "2025-06-01T12:00:04Z"),
			withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:05Z"), "keybindings-help"),
		},
	}
	tools, gens, _ := runSlashHook(t, agento11y.ContentCaptureModeMetadataOnly, session, batches)
	checkToolSpans(t, session, tools, gens, []wantToolSpan{
		{callID: "slash:cmd-1", name: "execute_tool Skill keybindings-help", skill: "keybindings-help"},
	})
}

// TestHook_HeldREPLSpanEmitsAtSessionEndAfterOTelRecordFailure covers the
// OTel side of the same finding: a generation record failure keeps the
// offset for a retry on Stop, but at SessionEnd there is no retry and
// pending tools are discarded, so the held REPL span must emit there.
func TestHook_HeldREPLSpanEmitsAtSessionEndAfterOTelRecordFailure(t *testing.T) {
	const session = "repl-skill-held-otel-session-end"
	attributed := withAttribution(t, buildHookAssistantJSONLAt(session, "req_b", "end_turn", "answer", 5, "2025-06-01T12:00:03Z"), "keybindings-help")
	attributed = strings.ReplaceAll(attributed, `"model":"claude-opus-4"`, `"model":""`)
	lines := []string{
		buildHookUserJSONLAt(session, "load keybindings-help", "2025-06-01T12:00:00Z"),
		replCallLine(session, "req_a", "repl-1", `tools.Skill({skill: "keybindings-help"})`, "2025-06-01T12:00:01Z"),
		buildHookToolResultJSONLAt(session, "repl-1", "skill loaded", "2025-06-01T12:00:02Z"),
		slashUserLine(session, "cmd-1", "", "2025-06-01T12:00:02.5Z", false, slashRecord("/keybindings-help")),
		slashUserLine(session, "meta-1", "cmd-1", "2025-06-01T12:00:02.6Z", true, []any{map[string]any{
			"type": "text", "text": "Base directory for this skill: /private/skills/keybindings-help\n\nskill body",
		}}),
		attributed,
	}
	tools, _, _ := runSlashHookEventProtocol(t, agento11y.ContentCaptureModeMetadataOnly, session, "SessionEnd", "otel", [][]string{lines})
	if len(tools) != 1 {
		t.Fatalf("tool spans = %v, want the held REPL span", tools)
	}
	attrs := spanAttrs(tools[0])
	if tools[0].Name != "execute_tool REPL keybindings-help" || attrs["gen_ai.tool.call.id"] != "repl-1" ||
		attrs["gen_ai.skill.name"] != "keybindings-help" {
		t.Errorf("tool span = %s %v, want the REPL span carrying the skill", tools[0].Name, attrs)
	}
	if pending := state.Load(session).Tools.Pending; len(pending) != 0 {
		t.Errorf("pending tools left in state: %v", pending)
	}
}

// TestDropFailedSlashCandidatesFollowsRelink checks that dropping the
// candidate a mark is linked to does not stop at the re-link: when the
// next candidate was parented on the same failed generation, it is
// dropped too and the mark stands, instead of staying held.
func TestDropFailedSlashCandidatesFollowsRelink(t *testing.T) {
	const session = "repl-skill-drop-failed-relink"
	cmd1 := &state.PendingTool{
		SessionID: session, Path: "transcript.jsonl", Scope: "transcript.jsonl", Slash: true,
		SkillName: "keybindings-help",
		Call:      &state.ToolSource{Start: 110, End: 120},
		Result:    &state.ToolResult{ToolSource: state.ToolSource{End: 200}},
		Parent:    state.ToolParent{ID: "gen-failed"},
	}
	cmd2 := &state.PendingTool{
		SessionID: session, Path: "transcript.jsonl", Scope: "transcript.jsonl", Slash: true,
		SkillName: "keybindings-help",
		Call:      &state.ToolSource{Start: 210, End: 220},
		Result:    &state.ToolResult{ToolSource: state.ToolSource{End: 250}},
		Parent:    state.ToolParent{ID: "gen-failed"},
	}
	st := &state.Session{Tools: state.ToolState{Pending: map[string]*state.PendingTool{
		"repl-1": {
			SessionID: session, Path: "transcript.jsonl", Scope: "transcript.jsonl", Name: "REPL",
			Call:            &state.ToolSource{At: time.Date(2025, 6, 1, 12, 0, 1, 0, time.UTC)},
			Result:          &state.ToolResult{ToolSource: state.ToolSource{End: 100, At: time.Date(2025, 6, 1, 12, 0, 2, 0, time.UTC)}},
			Parent:          state.ToolParent{ID: "gen-repl", Ready: true},
			AttributedSkill: "keybindings-help", PreemptedBy: "slash:cmd-1", AttributedAt: 300,
		},
		"slash:cmd-1": cmd1,
		"slash:cmd-2": cmd2,
	}}}
	dropFailedSlashCandidates(st, []*state.PendingTool{cmd1, cmd2})
	repl := st.Tools.Pending["repl-1"]
	if repl.AttributedSkill != "keybindings-help" || repl.PreemptedBy != "" {
		t.Errorf("mark = %q/%q, want keybindings-help with no link", repl.AttributedSkill, repl.PreemptedBy)
	}
	if len(st.Tools.Pending) != 1 {
		t.Errorf("pending = %v, want only the REPL record", st.Tools.Pending)
	}
}

// TestDropFailedSlashCandidatesKeepsCandidateWhenREPLCannotEmit checks
// that a failed parent does not drop the slash candidate when the linked
// REPL span cannot emit yet: dropping it would lose the load entirely.
// The candidate stays so a later generation can parent it, or SessionEnd
// release can still free an emittable REPL span.
func TestDropFailedSlashCandidatesKeepsCandidateWhenREPLCannotEmit(t *testing.T) {
	at := time.Date(2025, 6, 1, 12, 0, 1, 0, time.UTC)
	for _, tc := range []struct {
		name string
		repl *state.PendingTool
	}{
		{"parent not ready", &state.PendingTool{
			Name: "REPL", Call: &state.ToolSource{At: at},
			Result: &state.ToolResult{ToolSource: state.ToolSource{At: at}},
			Parent: state.ToolParent{ID: "gen-repl"},
		}},
		{"ambiguous", &state.PendingTool{
			Name: "REPL", Ambiguous: true, Call: &state.ToolSource{At: at},
			Result: &state.ToolResult{ToolSource: state.ToolSource{At: at}},
			Parent: state.ToolParent{ID: "gen-repl", Ready: true},
		}},
		{"missing timestamps", &state.PendingTool{
			Name: "REPL", Call: &state.ToolSource{},
			Result: &state.ToolResult{},
			Parent: state.ToolParent{ID: "gen-repl", Ready: true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &state.PendingTool{
				Slash: true, SkillName: "keybindings-help",
				Call:   &state.ToolSource{Start: 110, End: 120},
				Result: &state.ToolResult{ToolSource: state.ToolSource{End: 200}},
				Parent: state.ToolParent{ID: "gen-failed"},
			}
			tc.repl.AttributedSkill = "keybindings-help"
			tc.repl.PreemptedBy = "slash:cmd-1"
			st := &state.Session{Tools: state.ToolState{Pending: map[string]*state.PendingTool{
				"repl-1":      tc.repl,
				"slash:cmd-1": cmd,
			}}}
			dropFailedSlashCandidates(st, []*state.PendingTool{cmd})
			if _, ok := st.Tools.Pending["slash:cmd-1"]; !ok {
				t.Error("candidate dropped although linked REPL span cannot emit")
			}
			if tc.repl.PreemptedBy != "slash:cmd-1" || tc.repl.AttributedSkill != "keybindings-help" {
				t.Errorf("mark = %q/%q, want link and skill intact", tc.repl.AttributedSkill, tc.repl.PreemptedBy)
			}
		})
	}
}
