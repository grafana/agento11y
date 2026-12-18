package history

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/go/proto/agento11y/wire"
	"go.opentelemetry.io/otel/codes"
)

// claudeSkillUserLine builds a user line with the identity fields Claude Code
// writes for a slash command record and its expanded body.
func claudeSkillUserLine(sessionID, uuid, parentUUID, ts string, meta bool, content any) string {
	fields := map[string]any{
		"type": "user", "sessionId": sessionID, "timestamp": ts,
		"uuid": uuid, "parentUuid": parentUUID,
		"message": map[string]any{"role": "user", "content": content},
	}
	if meta {
		fields["isMeta"] = true
	}
	return claudeLine(fields)
}

func claudeSkillAssistantLine(sessionID, ts, requestID, stop, attribution string, content []map[string]any) string {
	fields := map[string]any{
		"type": "assistant", "sessionId": sessionID, "timestamp": ts, "requestId": requestID,
		"message": map[string]any{
			"model": "claude-sonnet-4-20250514", "content": content, "stop_reason": stop,
			"usage": map[string]any{"input_tokens": 100, "output_tokens": 25},
		},
	}
	if attribution != "" {
		fields["attributionSkill"] = attribution
	}
	return claudeLine(fields)
}

func claudeSkillResultLine(sessionID, ts, toolUseID string, isError bool) string {
	return claudeLine(map[string]any{
		"type": "user", "sessionId": sessionID, "timestamp": ts,
		"message": map[string]any{"role": "user", "content": []map[string]any{
			{"type": "tool_result", "tool_use_id": toolUseID, "content": "Launching skill", "is_error": isError},
		}},
	})
}

func claudeSlashRecord(name string) string {
	return "<command-message>" + strings.TrimPrefix(name, "/") + "</command-message>\n<command-name>" + name +
		"</command-name>\n<command-args>private-args</command-args>"
}

// writeClaudeSkillSession writes a session that loads skills every way Claude
// Code records one, next to commands that are not skill loads.
func writeClaudeSkillSession(t *testing.T, root, sessionID string) string {
	t.Helper()
	text := func(s string) []map[string]any { return []map[string]any{{"type": "text", "text": s}} }
	skillCall := func(id, skill string) map[string]any {
		return map[string]any{"type": "tool_use", "id": id, "name": "Skill", "input": map[string]any{"skill": skill}}
	}
	lines := []string{
		// A slash skill whose expansion is a SKILL.md body.
		claudeSkillUserLine(sessionID, "cmd-1", "", "2026-01-10T12:00:00Z", false, claudeSlashRecord("/openspec-explore")),
		claudeSkillUserLine(sessionID, "meta-1", "cmd-1", "2026-01-10T12:00:00.5Z", true, []any{map[string]any{
			"type": "text", "text": "Base directory for this skill: /private/skills/openspec-explore\n\nbody",
		}}),
		claudeSkillAssistantLine(sessionID, "2026-01-10T12:00:03Z", "req-a", "end_turn", "openspec-explore", text("explored")),
		// A native Skill call, then one whose result failed.
		claudeUserLine(sessionID, "/work/repo", "2026-01-10T12:01:00Z", "review it"),
		claudeSkillAssistantLine(sessionID, "2026-01-10T12:01:05Z", "req-b", "tool_use", "",
			[]map[string]any{skillCall("tu_review", "code-review")}),
		claudeSkillResultLine(sessionID, "2026-01-10T12:01:07Z", "tu_review", false),
		claudeSkillAssistantLine(sessionID, "2026-01-10T12:01:10Z", "req-c", "tool_use", "",
			[]map[string]any{skillCall("tu_lint", "lint")}),
		claudeSkillResultLine(sessionID, "2026-01-10T12:01:11Z", "tu_lint", true),
		claudeSkillAssistantLine(sessionID, "2026-01-10T12:01:12Z", "req-d", "end_turn", "", text("reviewed")),
		// A local command writes a record but never expands.
		claudeSkillUserLine(sessionID, "cmd-2", "", "2026-01-10T12:02:00Z", false, claudeSlashRecord("/model")),
		claudeSkillUserLine(sessionID, "out-2", "cmd-2", "2026-01-10T12:02:00Z", false, "<local-command-stdout>Set model</local-command-stdout>"),
		claudeUserLine(sessionID, "/work/repo", "2026-01-10T12:02:05Z", "go on"),
		claudeSkillAssistantLine(sessionID, "2026-01-10T12:02:10Z", "req-e", "end_turn", "model", text("ok")),
		// Expanded, but the answer is attributed to no skill.
		claudeSkillUserLine(sessionID, "cmd-3", "", "2026-01-10T12:03:00Z", false, claudeSlashRecord("/not-a-skill")),
		claudeSkillUserLine(sessionID, "meta-3", "cmd-3", "2026-01-10T12:03:00.1Z", true, "expanded prompt"),
		claudeSkillAssistantLine(sessionID, "2026-01-10T12:03:05Z", "req-f", "end_turn", "", text("done")),
	}
	return writeFile(t, filepath.Join(root, "-work-repo", sessionID+".jsonl"), strings.Join(lines, ""))
}

func claudeSkillTurns(t *testing.T) []HistoricalGeneration {
	t.Helper()
	root := t.TempDir()
	path := writeClaudeSkillSession(t, root, "sess-skills")
	imp := claudeImporterAt(root)
	preview, ok, err := imp.Preview(context.Background(), path)
	if err != nil || !ok {
		t.Fatalf("Preview: ok=%v err=%v", ok, err)
	}
	return collectTurns(t, imp, preview)
}

// TestClaudeImportsSkillLoads checks that an imported turn carries the skills
// it loaded, found by the same rules as live capture: a native Skill call
// with a result, or a slash skill confirmed by its body or its attribution.
func TestClaudeImportsSkillLoads(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	want := map[string][]SkillLoad{
		"explored": {{ToolName: "Skill", CallID: "slash:cmd-1", SkillName: "openspec-explore",
			StartedAt: at("2026-01-10T12:00:00Z"), CompletedAt: at("2026-01-10T12:00:00.5Z")}},
		"tu_review": {{ToolName: "Skill", CallID: "tu_review", SkillName: "code-review",
			StartedAt: at("2026-01-10T12:01:05Z"), CompletedAt: at("2026-01-10T12:01:07Z")}},
		"tu_lint": {{ToolName: "Skill", CallID: "tu_lint", SkillName: "lint",
			StartedAt: at("2026-01-10T12:01:10Z"), CompletedAt: at("2026-01-10T12:01:11Z"), Failed: true}},
	}
	turns := claudeSkillTurns(t)
	if len(turns) != 6 {
		t.Fatalf("got %d turns, want 6", len(turns))
	}
	for _, turn := range turns {
		label := ""
		for _, part := range turn.Gen.Output[0].Parts {
			if part.ToolCall != nil {
				label = part.ToolCall.ID
			} else if label == "" {
				label = part.Text
			}
		}
		if got := turn.SkillLoads; !reflect.DeepEqual(got, want[label]) {
			t.Errorf("turn %q skill loads = %+v, want %+v", label, got, want[label])
		}
	}
}

// TestExporterRecordsSkillLoadSpans checks that an imported skill load leaves
// as a load_skill tool span under its generation span, shaped like the live
// hook's, and carries no tool content.
func TestExporterRecordsSkillLoadSpans(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req, err := wire.UnmarshalExportGenerationsJSON(body)
		if err != nil {
			http.Error(w, "decode failed", http.StatusBadRequest)
			return
		}
		results := make([]map[string]any, len(req.Generations))
		for i, gen := range req.Generations {
			results[i] = map[string]any{"generation_id": gen.Id, "accepted": true}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(srv.Close)
	exp, recorder := sdkHistoryExporter(t, srv.URL, agento11y.ContentCaptureModeFull)

	var loads []SkillLoad
	for _, turn := range claudeSkillTurns(t) {
		loads = append(loads, turn.SkillLoads...)
		if err := exp.ExportHistoricalGeneration(context.Background(), turn); err != nil {
			t.Fatalf("ExportHistoricalGeneration: %v", err)
		}
	}
	if err := exp.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	generations := map[string]bool{}
	tools := map[string]int{}
	ended := recorder.Ended()
	for i, span := range ended {
		if !strings.HasPrefix(span.Name(), "execute_tool") {
			generations[span.SpanContext().SpanID().String()] = true
			continue
		}
		tools[span.Name()] = i
	}
	if len(tools) != len(loads) {
		t.Fatalf("tool spans = %v, want one per skill load (%d)", tools, len(loads))
	}
	for _, load := range loads {
		i, ok := tools["execute_tool Skill "+load.SkillName]
		if !ok {
			t.Errorf("no tool span for skill %q", load.SkillName)
			continue
		}
		span := ended[i]
		attrs := map[string]string{}
		for _, kv := range span.Attributes() {
			attrs[string(kv.Key)] = kv.Value.String()
		}
		if attrs["gen_ai.skill.name"] != load.SkillName || attrs["gen_ai.tool.name"] != "Skill" ||
			attrs["gen_ai.tool.call.id"] != load.CallID || attrs["gen_ai.conversation.id"] != "sess-skills" {
			t.Errorf("skill span %q attributes = %v", span.Name(), attrs)
		}
		if attrs["gen_ai.tool.call.arguments"] != "" || attrs["gen_ai.tool.call.result"] != "" {
			t.Errorf("skill span %q carries tool content", span.Name())
		}
		if !generations[span.Parent().SpanID().String()] {
			t.Errorf("skill span %q is not a child of a generation span", span.Name())
		}
		if !span.StartTime().Equal(load.StartedAt) || !span.EndTime().Equal(load.CompletedAt) {
			t.Errorf("skill span %q window = %v..%v, want %v..%v", span.Name(), span.StartTime(), span.EndTime(), load.StartedAt, load.CompletedAt)
		}
		if failed := span.Status().Code == codes.Error; failed != load.Failed {
			t.Errorf("skill span %q failed = %v, want %v", span.Name(), failed, load.Failed)
		}
	}
}

// TestClaudeCoveredSubagentSkillLoadCountsOnce pins that a Skill call on a
// sidechain line the subagent's own transcript covers is reported from that
// transcript only. Coalescing groups it with the parent fragment that shares
// its request ID before covered lines are dropped, and the merged turn takes
// the last fragment's identity, so the parent turn still carries the covered
// call among its sources.
func TestClaudeCoveredSubagentSkillLoadCountsOnce(t *testing.T) {
	const sessionID, agentID = "sess-sub-skill", "a1b2c3d4e5f60718"
	root := t.TempDir()
	project := filepath.Join(root, "-work-repo")
	side := func(fields map[string]any) map[string]any {
		fields["isSidechain"], fields["agentId"] = true, agentID
		return fields
	}
	skillCall := []map[string]any{{"type": "tool_use", "id": "tu_side", "name": "Skill", "input": map[string]any{"skill": "code-review"}}}
	sideCall := side(map[string]any{
		"type": "assistant", "sessionId": sessionID, "timestamp": "2026-01-10T12:00:06Z", "requestId": "req-shared",
		"message": map[string]any{"model": "claude-sonnet-4-20250514", "content": skillCall, "stop_reason": "tool_use",
			"usage": map[string]any{"input_tokens": 10, "output_tokens": 5}},
	})
	sideResult := side(map[string]any{
		"type": "user", "sessionId": sessionID, "timestamp": "2026-01-10T12:00:07Z",
		"message": map[string]any{"role": "user", "content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "tu_side", "content": "Launching skill: code-review"},
		}},
	})
	parent := claudeUserLine(sessionID, "/work/repo", "2026-01-10T12:00:00Z", "review it") +
		claudeLine(sideCall) +
		claudeLine(map[string]any{
			"type": "assistant", "sessionId": sessionID, "timestamp": "2026-01-10T12:00:05Z", "requestId": "req-shared",
			"message": map[string]any{"model": "claude-sonnet-4-20250514", "content": []map[string]any{{"type": "text", "text": "Delegating."}},
				"usage": map[string]any{"input_tokens": 10, "output_tokens": 5}},
		}) +
		claudeLine(sideResult) +
		claudeSkillAssistantLine(sessionID, "2026-01-10T12:01:00Z", "req-final", "end_turn", "",
			[]map[string]any{{"type": "text", "text": "Reviewed."}})
	parentPath := writeFile(t, filepath.Join(project, sessionID+".jsonl"), parent)
	writeFile(t, filepath.Join(project, sessionID, "subagents", "agent-"+agentID+".jsonl"),
		claudeLine(side(map[string]any{
			"type": "user", "sessionId": sessionID, "timestamp": "2026-01-10T12:00:05Z",
			"message": map[string]any{"role": "user", "content": "review it"},
		}))+claudeLine(sideCall)+claudeLine(sideResult))

	imp := claudeImporterAt(root)
	preview, ok, err := imp.Preview(context.Background(), parentPath)
	if err != nil || !ok {
		t.Fatalf("Preview: ok=%v err=%v", ok, err)
	}
	var loads []string
	for _, turn := range collectTurns(t, imp, preview) {
		for _, load := range turn.SkillLoads {
			loads = append(loads, fmt.Sprintf("%s from %s", load.CallID, filepath.Base(turn.Source.SourcePath)))
		}
	}
	want := []string{"tu_side from agent-" + agentID + ".jsonl"}
	if !reflect.DeepEqual(loads, want) {
		t.Fatalf("skill loads = %v, want %v", loads, want)
	}
}
