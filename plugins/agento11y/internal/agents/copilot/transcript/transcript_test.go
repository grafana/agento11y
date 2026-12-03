package transcript

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadLatestAssistantTurn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	contents := "" +
		"{\"type\":\"session.start\",\"data\":{\"sessionId\":\"sess-1\",\"copilotVersion\":\"1.0.48\"}}\n" +
		"{\"type\":\"session.model_change\",\"data\":{\"newModel\":\"gpt-5.4\",\"reasoningEffort\":\"medium\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"hello world\",\"interactionId\":\"int-1\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-1\",\"model\":\"gpt-5.4\",\"content\":\"assistant answer\",\"interactionId\":\"int-1\",\"turnId\":\"4\",\"inputTokens\":80,\"outputTokens\":12,\"requestId\":\"req-1\"}}\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	got, ok, err := ReadLatestAssistantTurn(path)
	if err != nil {
		t.Fatalf("ReadLatestAssistantTurn: %v", err)
	}
	if !ok {
		t.Fatal("expected transcript snapshot")
	}
	if got.SessionID != "sess-1" {
		t.Fatalf("SessionID = %q", got.SessionID)
	}
	if got.CopilotVersion != "1.0.48" {
		t.Fatalf("CopilotVersion = %q", got.CopilotVersion)
	}
	if got.Model != "gpt-5.4" {
		t.Fatalf("Model = %q", got.Model)
	}
	if got.ReasoningEffort != "medium" {
		t.Fatalf("ReasoningEffort = %q", got.ReasoningEffort)
	}
	if got.NativeTurnID != "4" {
		t.Fatalf("NativeTurnID = %q", got.NativeTurnID)
	}
	if got.InteractionID != "int-1" {
		t.Fatalf("InteractionID = %q", got.InteractionID)
	}
	if got.RequestID != "req-1" {
		t.Fatalf("RequestID = %q", got.RequestID)
	}
	if got.MessageID != "msg-1" {
		t.Fatalf("MessageID = %q", got.MessageID)
	}
	if got.AssistantText != "assistant answer" {
		t.Fatalf("AssistantText = %q", got.AssistantText)
	}
	if got.UserPrompt != "hello world" {
		t.Fatalf("UserPrompt = %q", got.UserPrompt)
	}
	if got.InputTokens == nil || *got.InputTokens != 80 {
		t.Fatalf("InputTokens = %+v", got.InputTokens)
	}
	if got.OutputTokens == nil || *got.OutputTokens != 12 {
		t.Fatalf("OutputTokens = %+v", got.OutputTokens)
	}
}

func TestReadAssistantTurnDoesNotReusePreviousTranscriptTurnWhenPromptChanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	contents := "" +
		"{\"type\":\"session.start\",\"data\":{\"sessionId\":\"sess-1\",\"copilotVersion\":\"1.0.49\"}}\n" +
		"{\"type\":\"session.model_change\",\"data\":{\"newModel\":\"auto\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"first prompt\",\"interactionId\":\"int-1\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-1\",\"model\":\"claude-sonnet-4.6\",\"content\":\"first answer\",\"interactionId\":\"int-1\",\"turnId\":\"0\",\"outputTokens\":621,\"requestId\":\"req-1\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"second prompt\",\"interactionId\":\"int-2\"}}\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	got, ok, err := ReadAssistantTurn(path, ReadHint{UserPrompt: "second prompt"})
	if err != nil {
		t.Fatalf("ReadAssistantTurn before second reply: %v", err)
	}
	if ok {
		t.Fatalf("got snapshot before second reply: %+v", got)
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open transcript for append: %v", err)
	}
	_, _ = f.WriteString("{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-2\",\"model\":\"gpt-4.1\",\"content\":\"second answer\",\"interactionId\":\"int-2\",\"turnId\":\"0\",\"outputTokens\":123,\"requestId\":\"req-2\"}}\n")
	_ = f.Close()

	got, ok, err = ReadAssistantTurn(path, ReadHint{UserPrompt: "second prompt"})
	if err != nil {
		t.Fatalf("ReadAssistantTurn after second reply: %v", err)
	}
	if !ok {
		t.Fatal("expected transcript snapshot after second reply")
	}
	if got.Model != "gpt-4.1" {
		t.Fatalf("Model = %q", got.Model)
	}
	if got.RequestID != "req-2" {
		t.Fatalf("RequestID = %q", got.RequestID)
	}
	if got.AssistantText != "second answer" {
		t.Fatalf("AssistantText = %q", got.AssistantText)
	}
	if got.OutputTokens == nil || *got.OutputTokens != 123 {
		t.Fatalf("OutputTokens = %+v", got.OutputTokens)
	}
}

func TestReadAssistantTurnDoesNotReusePreviousTranscriptTurnWhenPromptRepeats(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	contents := "" +
		"{\"type\":\"session.start\",\"data\":{\"sessionId\":\"sess-1\",\"copilotVersion\":\"1.0.49\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"same prompt\",\"interactionId\":\"int-1\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-1\",\"model\":\"claude-sonnet-4.6\",\"content\":\"first answer\",\"interactionId\":\"int-1\",\"turnId\":\"0\",\"outputTokens\":621,\"requestId\":\"req-1\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"same prompt\",\"interactionId\":\"int-2\"}}\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	got, ok, err := ReadAssistantTurn(path, ReadHint{UserPrompt: "same prompt"})
	if err != nil {
		t.Fatalf("ReadAssistantTurn before repeated reply: %v", err)
	}
	if ok {
		t.Fatalf("got snapshot before repeated reply: %+v", got)
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open transcript for append: %v", err)
	}
	_, _ = f.WriteString("{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-2\",\"model\":\"gpt-4.1\",\"content\":\"second answer\",\"interactionId\":\"int-2\",\"turnId\":\"0\",\"outputTokens\":123,\"requestId\":\"req-2\"}}\n")
	_ = f.Close()

	got, ok, err = ReadAssistantTurn(path, ReadHint{UserPrompt: "same prompt"})
	if err != nil {
		t.Fatalf("ReadAssistantTurn after repeated reply: %v", err)
	}
	if !ok {
		t.Fatal("expected transcript snapshot after repeated reply")
	}
	if got.InteractionID != "int-2" {
		t.Fatalf("InteractionID = %q", got.InteractionID)
	}
	if got.Model != "gpt-4.1" {
		t.Fatalf("Model = %q", got.Model)
	}
	if got.RequestID != "req-2" {
		t.Fatalf("RequestID = %q", got.RequestID)
	}
}

func TestReadAssistantTurnDoesNotReusePreviousTranscriptTurnWhenPromptHashRepeats(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	contents := "" +
		"{\"type\":\"session.start\",\"data\":{\"sessionId\":\"sess-1\",\"copilotVersion\":\"1.0.49\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"same prompt\",\"interactionId\":\"int-1\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-1\",\"model\":\"claude-sonnet-4.6\",\"content\":\"first answer\",\"interactionId\":\"int-1\",\"turnId\":\"0\",\"outputTokens\":621,\"requestId\":\"req-1\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"same prompt\",\"interactionId\":\"int-2\"}}\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	hint := ReadHint{UserPromptHash: PromptHash("same prompt")}
	got, ok, err := ReadAssistantTurn(path, hint)
	if err != nil {
		t.Fatalf("ReadAssistantTurn before repeated reply by hash: %v", err)
	}
	if ok {
		t.Fatalf("got snapshot before repeated reply: %+v", got)
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open transcript for append: %v", err)
	}
	_, _ = f.WriteString("{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-2\",\"model\":\"gpt-4.1\",\"content\":\"second answer\",\"interactionId\":\"int-2\",\"turnId\":\"0\",\"outputTokens\":123,\"requestId\":\"req-2\"}}\n")
	_ = f.Close()

	got, ok, err = ReadAssistantTurn(path, hint)
	if err != nil {
		t.Fatalf("ReadAssistantTurn after repeated reply by hash: %v", err)
	}
	if !ok {
		t.Fatal("expected transcript snapshot after repeated reply")
	}
	if got.InteractionID != "int-2" {
		t.Fatalf("InteractionID = %q", got.InteractionID)
	}
	if got.RequestID != "req-2" {
		t.Fatalf("RequestID = %q", got.RequestID)
	}
}

func TestReadAssistantTurnDoesNotReusePreviousTranscriptTurnWhenHintPromptNeverAppears(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	contents := "" +
		"{\"type\":\"session.start\",\"data\":{\"sessionId\":\"sess-1\",\"copilotVersion\":\"1.0.49\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"first prompt\",\"interactionId\":\"int-1\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-1\",\"model\":\"claude-sonnet-4.6\",\"content\":\"first answer\",\"interactionId\":\"int-1\",\"turnId\":\"0\",\"outputTokens\":621,\"requestId\":\"req-1\"}}\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	got, ok, err := ReadAssistantTurn(path, ReadHint{UserPrompt: "missing prompt"})
	if err != nil {
		t.Fatalf("ReadAssistantTurn missing prompt: %v", err)
	}
	if ok {
		t.Fatalf("got stale snapshot for missing prompt: %+v", got)
	}
}

func TestReadAssistantTurnMatchesPromptHash(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	contents := "" +
		"{\"type\":\"session.start\",\"data\":{\"sessionId\":\"sess-1\",\"copilotVersion\":\"1.0.49\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"first prompt\",\"interactionId\":\"int-1\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-1\",\"model\":\"claude-sonnet-4.6\",\"content\":\"first answer\",\"interactionId\":\"int-1\",\"turnId\":\"0\",\"outputTokens\":621,\"requestId\":\"req-1\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"second prompt\",\"interactionId\":\"int-2\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"msg-2\",\"model\":\"gpt-4.1\",\"content\":\"second answer\",\"interactionId\":\"int-2\",\"turnId\":\"0\",\"outputTokens\":123,\"requestId\":\"req-2\"}}\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	got, ok, err := ReadAssistantTurn(path, ReadHint{UserPromptHash: PromptHash("second prompt")})
	if err != nil {
		t.Fatalf("ReadAssistantTurn by hash: %v", err)
	}
	if !ok {
		t.Fatal("expected transcript snapshot")
	}
	if got.Model != "gpt-4.1" {
		t.Fatalf("Model = %q", got.Model)
	}
	if got.RequestID != "req-2" {
		t.Fatalf("RequestID = %q", got.RequestID)
	}
}

// TestReadAssistantTurnVSCodeFormatNoInteractionID mirrors the copilot-chat
// transcript emitted by VS Code, which (unlike the Copilot CLI) omits
// interactionId. The prompt-hint match must still associate the final
// assistant.message with the preceding user.message via the lastUserPrompt
// fallback, otherwise assistant text is silently dropped for VS Code sessions.
func TestReadAssistantTurnVSCodeFormatNoInteractionID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	contents := "" +
		"{\"type\":\"session.start\",\"data\":{\"sessionId\":\"sess-1\",\"copilotVersion\":\"0.50.1\"}}\n" +
		"{\"type\":\"user.message\",\"data\":{\"content\":\"create an empty test file\"}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"m1\",\"content\":\"Creating that now.\",\"toolRequests\":[{\"toolCallId\":\"c1\"}]}}\n" +
		"{\"type\":\"tool.execution_start\",\"data\":{\"toolCallId\":\"c1\",\"toolName\":\"create_file\"}}\n" +
		"{\"type\":\"tool.execution_complete\",\"data\":{\"toolCallId\":\"c1\",\"success\":true}}\n" +
		"{\"type\":\"assistant.message\",\"data\":{\"messageId\":\"m2\",\"content\":\"Created an empty file at test.\"}}\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	prompt := "create an empty test file"
	got, ok, err := ReadAssistantTurn(path, ReadHint{UserPrompt: prompt, UserPromptHash: PromptHash(prompt)})
	if err != nil {
		t.Fatalf("ReadAssistantTurn: %v", err)
	}
	if !ok {
		t.Fatal("expected transcript snapshot via lastUserPrompt fallback")
	}
	if got.AssistantText != "Created an empty file at test." {
		t.Fatalf("AssistantText = %q", got.AssistantText)
	}
	if got.CopilotVersion != "0.50.1" {
		t.Fatalf("CopilotVersion = %q", got.CopilotVersion)
	}
	if got.UserPrompt != prompt {
		t.Fatalf("UserPrompt = %q", got.UserPrompt)
	}
}

func usageRecord(id, agentID, usageID string, seq, in, out, cr, cw, reasoning int) string {
	envelope := ""
	if agentID != "" {
		envelope = fmt.Sprintf(`"agentId":%q,`, agentID)
	}
	accounting := ""
	if usageID != "" {
		accounting = fmt.Sprintf(`,"accounting":{"usageId":%q}`, usageID)
		if seq > 0 {
			accounting = fmt.Sprintf(`,"accounting":{"sourceSessionId":"s","sequence":%d,"usageId":%q}`, seq, usageID)
		}
	}
	return fmt.Sprintf(`{"id":%q,%s"type":"session.usage_record","data":{"usage":{"model":"gpt-5.4","inputTokens":%d,"outputTokens":%d,"cacheReadTokens":%d,"cacheWriteTokens":%d,"reasoningTokens":%d%s}}}`+"\n", id, envelope, in, out, cr, cw, reasoning, accounting)
}

func TestReadAssistantTurnSumsUsageRecordsPerTurn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	contents := "" +
		`{"type":"session.start","data":{"sessionId":"s"}}` + "\n" +
		`{"type":"user.message","data":{"content":"first","interactionId":"i1"}}` + "\n" +
		`{"type":"assistant.message","data":{"messageId":"m1","model":"gpt-5.4","content":"a1","interactionId":"i1","outputTokens":5}}` + "\n" +
		usageRecord("u1", "", "", 0, 100, 5, 40, 10, 0) +
		`{"type":"user.message","data":{"content":"second","interactionId":"i2"}}` + "\n" +
		// Two model calls in one turn; the second record is written after the
		// final assistant.message and is a duplicate of u3 in the file.
		usageRecord("u2", "", "", 0, 200, 20, 80, 0, 7) +
		`{"type":"assistant.message","data":{"messageId":"m2","model":"gpt-5.4","content":"a2","interactionId":"i2","outputTokens":9}}` + "\n" +
		usageRecord("u3", "", "", 0, 300, 30, 120, 5, 3) +
		usageRecord("u3", "", "", 0, 300, 30, 120, 5, 3)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	check := func(t *testing.T, hint ReadHint, want [5]int64) {
		t.Helper()
		// Reading twice mimics a hook retry and must give the same totals.
		for i := range 2 {
			got, ok, err := ReadAssistantTurn(path, hint)
			if err != nil || !ok {
				t.Fatalf("ReadAssistantTurn ok=%v err=%v", ok, err)
			}
			if got.Usage == nil {
				t.Fatal("Usage = nil")
			}
			have := [5]int64{*got.Usage.InputTokens, *got.Usage.OutputTokens, *got.Usage.CacheReadTokens, *got.Usage.CacheWriteTokens, *got.Usage.ReasoningTokens}
			if have != want {
				t.Fatalf("read %d: usage = %v, want %v", i, have, want)
			}
		}
	}
	t.Run("latest turn", func(t *testing.T) {
		check(t, ReadHint{}, [5]int64{500, 50, 200, 5, 10})
	})
	t.Run("first turn by prompt", func(t *testing.T) {
		check(t, ReadHint{UserPrompt: "first"}, [5]int64{100, 5, 40, 10, 0})
	})
}

func TestReadLatestAssistantTurnWithoutUsageRecordHasNilUsage(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	contents := `{"type":"user.message","data":{"content":"hi","interactionId":"i"}}` + "\n" +
		`{"type":"assistant.message","data":{"messageId":"m","content":"a","interactionId":"i","inputTokens":8,"outputTokens":2}}` + "\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ReadLatestAssistantTurn(path)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if got.Usage != nil {
		t.Fatalf("Usage = %+v, want nil", got.Usage)
	}
	if got.InputTokens == nil || *got.InputTokens != 8 {
		t.Fatalf("InputTokens = %v", got.InputTokens)
	}
}

func TestReadAssistantTurnUsageByAgent(t *testing.T) {
	const (
		start     = `{"id":"e0","type":"session.start","data":{"sessionId":"s","copilotVersion":"1.0.120"}}` + "\n"
		rootUser  = `{"id":"e1","type":"user.message","data":{"content":"fix the bug","interactionId":"i1"}}` + "\n"
		rootTool  = `{"id":"e3","type":"assistant.message","data":{"messageId":"m1","model":"gpt-5.4","content":"delegating","interactionId":"i1"}}` + "\n"
		subUser   = `{"id":"e4","agentId":"sub-1","type":"user.message","data":{"content":"inspect files","interactionId":"i1"}}` + "\n"
		subModel  = `{"id":"e5","agentId":"sub-1","type":"session.model_change","data":{"newModel":"claude-haiku-4.5"}}` + "\n"
		subReply  = `{"id":"e7","agentId":"sub-1","type":"assistant.message","data":{"messageId":"m2","model":"claude-haiku-4.5","content":"sub answer","interactionId":"i1"}}` + "\n"
		subEnd    = `{"id":"e8","agentId":"sub-1","type":"assistant.turn_end","data":{"turnId":"0"}}` + "\n"
		subStop   = `{"id":"e9","agentId":"sub-1","type":"hook.start","data":{"hookInvocationId":"h1","hookType":"agentStop"}}` + "\n"
		rootReply = `{"id":"e11","type":"assistant.message","data":{"messageId":"m3","model":"gpt-5.4","content":"root answer","interactionId":"i1"}}` + "\n"
		rootEnd   = `{"id":"e12","type":"assistant.turn_end","data":{"turnId":"1"}}` + "\n"
		rootStop  = `{"id":"e13","type":"hook.start","data":{"hookInvocationId":"h2","hookType":"agentStop"}}` + "\n"
	)
	rootBeforeStop := start + rootUser +
		usageRecord("e2", "", "call-1", 1, 100, 10, 60, 0, 0) +
		rootTool + subUser + subModel +
		usageRecord("e6", "sub-1", "call-2", 2, 50, 5, 20, 0, 0) +
		subReply + subEnd + subStop +
		usageRecord("e10", "", "call-3", 3, 300, 30, 200, 0, 0) +
		rootReply + rootEnd
	usage := func(in, out, cr int64) *Usage {
		return &Usage{InputTokens: &in, OutputTokens: &out, CacheReadTokens: &cr, CacheWriteTokens: new(int64(0)), ReasoningTokens: new(int64(0))}
	}
	tests := []struct {
		name          string
		contents      string
		hint          ReadHint
		wantUsage     *Usage
		wantPrompt    string
		wantModel     string
		wantText      string
		wantRecords   bool
		wantTurnEnded bool
	}{
		{
			name:          "root turn excludes the sub-agent in its middle",
			contents:      rootBeforeStop + rootStop,
			hint:          ReadHint{UserPrompt: "fix the bug"},
			wantUsage:     usage(400, 40, 260),
			wantPrompt:    "fix the bug",
			wantModel:     "gpt-5.4",
			wantText:      "root answer",
			wantRecords:   true,
			wantTurnEnded: true,
		},
		{
			name:          "sub-agent read",
			contents:      rootBeforeStop + rootStop,
			hint:          ReadHint{UserPrompt: "inspect files", AgentID: "sub-1"},
			wantUsage:     usage(50, 5, 20),
			wantPrompt:    "inspect files",
			wantModel:     "claude-haiku-4.5",
			wantText:      "sub answer",
			wantRecords:   true,
			wantTurnEnded: true,
		},
		{
			name:        "sub-agent marker does not end the root turn",
			contents:    rootBeforeStop,
			hint:        ReadHint{UserPrompt: "fix the bug"},
			wantUsage:   usage(400, 40, 260),
			wantPrompt:  "fix the bug",
			wantModel:   "gpt-5.4",
			wantText:    "root answer",
			wantRecords: true,
		},
		{
			name: "same usageId under two envelope ids counts once",
			contents: start + rootUser +
				usageRecord("e2", "", "call-1", 0, 200, 20, 0, 0, 0) +
				usageRecord("e3", "", "call-1", 0, 200, 20, 0, 0, 0) +
				rootReply,
			hint:        ReadHint{UserPrompt: "fix the bug"},
			wantUsage:   usage(200, 20, 0),
			wantPrompt:  "fix the bug",
			wantModel:   "gpt-5.4",
			wantText:    "root answer",
			wantRecords: true,
		},
		{
			name: "same accounting sequence under two envelope ids counts once",
			contents: start + rootUser +
				usageRecord("e2", "", "call-1", 1, 200, 20, 0, 0, 0) +
				usageRecord("e3", "", "call-1", 1, 200, 20, 0, 0, 0) +
				rootReply,
			hint:        ReadHint{UserPrompt: "fix the bug"},
			wantUsage:   usage(200, 20, 0),
			wantPrompt:  "fix the bug",
			wantModel:   "gpt-5.4",
			wantText:    "root answer",
			wantRecords: true,
		},
		{
			name: "reused usageId with a new sequence counts both calls",
			contents: start + rootUser +
				usageRecord("e2", "", "chatcmpl-1", 1, 200, 20, 0, 0, 0) +
				usageRecord("e3", "", "chatcmpl-1", 2, 100, 10, 0, 0, 0) +
				rootReply,
			hint:        ReadHint{UserPrompt: "fix the bug"},
			wantUsage:   usage(300, 30, 0),
			wantPrompt:  "fix the bug",
			wantModel:   "gpt-5.4",
			wantText:    "root answer",
			wantRecords: true,
		},
		{
			name:          "no usage records",
			contents:      start + rootUser + rootReply + rootEnd + rootStop,
			hint:          ReadHint{UserPrompt: "fix the bug"},
			wantPrompt:    "fix the bug",
			wantModel:     "gpt-5.4",
			wantText:      "root answer",
			wantTurnEnded: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.jsonl")
			require.NoError(t, os.WriteFile(path, []byte(tc.contents), 0o600))
			got, ok, err := ReadAssistantTurn(path, tc.hint)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, tc.wantUsage, got.Usage)
			assert.Equal(t, tc.wantPrompt, got.UserPrompt)
			assert.Equal(t, tc.wantModel, got.Model)
			assert.Equal(t, tc.wantText, got.AssistantText)
			// session.start is written once, for the root agent.
			assert.Equal(t, "1.0.120", got.CopilotVersion)
			assert.Equal(t, tc.wantRecords, got.HasUsageRecords)
			assert.Equal(t, tc.wantTurnEnded, got.TurnEnded)
		})
	}
}
