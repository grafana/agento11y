package claudecode

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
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

// TestHook_REPLSkillCases covers the attribution shapes around a REPL skill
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
