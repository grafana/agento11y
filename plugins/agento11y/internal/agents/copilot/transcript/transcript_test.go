package transcript

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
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

func usageRecord(id string, in, out, cr, cw, reasoning int) string {
	return fmt.Sprintf(`{"id":%q,"type":"session.usage_record","data":{"usage":{"inputTokens":%d,"outputTokens":%d,"cacheReadTokens":%d,"cacheWriteTokens":%d,"reasoningTokens":%d}}}`+"\n", id, in, out, cr, cw, reasoning)
}

func TestReadAssistantTurnSumsUsageRecordsPerTurn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	contents := "" +
		`{"type":"session.start","data":{"sessionId":"s"}}` + "\n" +
		`{"type":"user.message","data":{"content":"first","interactionId":"i1"}}` + "\n" +
		`{"type":"assistant.message","data":{"messageId":"m1","model":"gpt-5.4","content":"a1","interactionId":"i1","outputTokens":5}}` + "\n" +
		usageRecord("u1", 100, 5, 40, 10, 0) +
		`{"type":"user.message","data":{"content":"second","interactionId":"i2"}}` + "\n" +
		// Two model calls in one turn; the second record is written after the
		// final assistant.message and is a duplicate of u3 in the file.
		usageRecord("u2", 200, 20, 80, 0, 7) +
		`{"type":"assistant.message","data":{"messageId":"m2","model":"gpt-5.4","content":"a2","interactionId":"i2","outputTokens":9}}` + "\n" +
		usageRecord("u3", 300, 30, 120, 5, 3) +
		usageRecord("u3", 300, 30, 120, 5, 3)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	check := func(t *testing.T, hint ReadHint, want [5]int64) {
		t.Helper()
		// Reading twice mimics a hook retry and must give the same totals.
		for i := 0; i < 2; i++ {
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
