package codexlog

import (
	"os"
	"strings"
	"testing"
)

// The fixtures follow the record order Codex writes around a compaction,
// with invented ids, models, and summaries.
const (
	fxUsageRecord = `{"timestamp":"2026-11-02T09:10:00.000Z","type":"token_usage_record","payload":{"response_id":"resp_auto","turn_id":"turn-2","session_id":"acme","thread_id":"acme","root_turn_id":"turn-2","usage":{"input_tokens":230000,"cached_input_tokens":200000,"cache_write_input_tokens":0,"output_tokens":3000,"reasoning_output_tokens":100,"total_tokens":233000}}}`
	fxCompacted   = `{"timestamp":"2026-11-02T09:10:00.020Z","type":"compacted","payload":{"message":"Nordwind summary","replacement_history":[],"compaction_response_id":"resp_auto","window_number":1,"latest_token_usage_record":{"response_id":"resp_auto","turn_id":"turn-2","usage":{"input_tokens":230000,"cached_input_tokens":200000,"output_tokens":3000,"reasoning_output_tokens":100,"total_tokens":233000}}}}`
)

func inlineAutoRollout() []string {
	return []string{
		`{"type":"session_meta","payload":{"id":"acme"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-1","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":900,"total_tokens":1000}}}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-2","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"exec","call_id":"c1"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":229000,"output_tokens":1000,"total_tokens":230000}}}}`,
		fxUsageRecord,
		fxCompacted,
		`{"type":"world_state","payload":{}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-2","model":"gpt-5.5"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":0,"output_tokens":0,"total_tokens":20000}}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"ContextCompaction"}}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	}
}

func TestReadCompactionsInlineAuto(t *testing.T) {
	got, err := ReadCompactions(writeTranscript(t, inlineAutoRollout()...), LiveScanOptions())
	if err != nil {
		t.Fatalf("ReadCompactions: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("compactions = %d, want 1", len(got))
	}
	c := got[0]
	if c.ResponseID != "resp_auto" || c.TurnID != "turn-2" || c.Model != "gpt-5.5" || c.Summary != "Nordwind summary" {
		t.Fatalf("unexpected compaction: %+v", c)
	}
	if c.Key() != "compaction:resp_auto" || c.Line != 10 || c.Timestamp != "2026-11-02T09:10:00.020Z" {
		t.Fatalf("key/line/timestamp = %q %d %q", c.Key(), c.Line, c.Timestamp)
	}
	if c.Usage == nil || c.Usage.InputTokens != 230000 || c.Usage.CachedInputTokens != 200000 || c.Usage.OutputTokens != 3000 || c.Usage.ReasoningOutputTokens != 100 || c.Usage.TotalTokens != 233000 {
		t.Fatalf("usage = %+v", c.Usage)
	}
	if c.WindowNumber == nil || *c.WindowNumber != 1 {
		t.Fatalf("window number = %v", c.WindowNumber)
	}
	if c.TokensBefore != 230000 || c.TokensAfter != 20000 {
		t.Fatalf("tokens before/after = %d/%d", c.TokensBefore, c.TokensAfter)
	}
	// Ran between model calls of turn-2, which then continues: turn-2 is the
	// parent and there is no next-turn edge.
	if c.Standalone || c.PreviousTurnID != "turn-2" || c.NextTurnID != "" {
		t.Fatalf("shape: standalone=%v previous=%q next=%q", c.Standalone, c.PreviousTurnID, c.NextTurnID)
	}
}

func TestReadCompactionsManualStandaloneTurn(t *testing.T) {
	path := writeTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"turn-1","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":"done"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":49000,"output_tokens":1000,"total_tokens":50000}}}}`,
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"type":"token_usage_record","payload":{"response_id":"resp_manual","turn_id":"turn-2","usage":{"input_tokens":50000,"output_tokens":800,"total_tokens":50800}}}`,
		`{"timestamp":"2026-11-02T10:00:00Z","type":"compacted","payload":{"message":"","replacement_history":[{"type":"compaction","encrypted_content":"opaque"}],"compaction_response_id":"resp_manual","latest_token_usage_record":{"response_id":"resp_manual","turn_id":"turn-2","usage":{"input_tokens":50000,"output_tokens":800,"total_tokens":50800}}}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":4000}}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"ContextCompaction"}}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-2","model":"gpt-5.5-mini"}}`,
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-2"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-3"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-3","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	)
	got, err := ReadCompactions(path, LiveScanOptions())
	if err != nil || len(got) != 1 {
		t.Fatalf("ReadCompactions = %+v, %v", got, err)
	}
	c := got[0]
	if !c.Standalone || c.TurnID != "turn-2" || c.PreviousTurnID != "turn-1" || c.NextTurnID != "turn-3" {
		t.Fatalf("shape: %+v", c)
	}
	if c.Summary != "" || c.Model != "gpt-5.5-mini" || c.Usage == nil || c.Usage.TotalTokens != 50800 {
		t.Fatalf("fields: %+v usage=%+v", c, c.Usage)
	}
	if c.TokensBefore != 50000 || c.TokensAfter != 4000 || c.WindowNumber != nil {
		t.Fatalf("tokens %d/%d window %v", c.TokensBefore, c.TokensAfter, c.WindowNumber)
	}
}

// A compaction before a turn's first model call, as when the context is
// already full at the prompt, is automatic and the turn continues from it.
func TestReadCompactionsPreTurn(t *testing.T) {
	path := writeTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"turn-1"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"type":"compacted","payload":{"message":"","compaction_response_id":"resp_pre"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-2"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":"next"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	)
	got, err := ReadCompactions(path, LiveScanOptions())
	if err != nil || len(got) != 1 {
		t.Fatalf("ReadCompactions = %+v, %v", got, err)
	}
	c := got[0]
	if c.Standalone || c.TurnID != "turn-2" || c.PreviousTurnID != "turn-1" || c.NextTurnID != "turn-2" {
		t.Fatalf("shape: %+v", c)
	}
	if c.Usage != nil {
		t.Fatalf("usage without a usage record = %+v", c.Usage)
	}
}

// Older rollouts have no response id and no usage record. The line keys them.
func TestReadCompactionsWithoutResponseIDKeysByLine(t *testing.T) {
	path := writeTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"turn-1"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"compacted","payload":{"message":"Acme summary","compaction_response_id":null,"latest_token_usage_record":null}}`,
	)
	got, err := ReadCompactions(path, LiveScanOptions())
	if err != nil || len(got) != 1 {
		t.Fatalf("ReadCompactions = %+v, %v", got, err)
	}
	if got[0].Key() != "compaction:line:3" || got[0].Usage != nil || got[0].TurnID != "turn-1" {
		t.Fatalf("compaction: %+v", got[0])
	}
}

// A forked or subagent rollout starts with the parent's compacted history.
// That compaction ran in the parent session and is not this session's.
func TestReadCompactionsSkipsInheritedHistory(t *testing.T) {
	path := writeTranscript(t,
		`{"type":"session_meta","payload":{"id":"child"}}`,
		`{"type":"session_meta","payload":{"id":"parent"}}`,
		`{"type":"compacted","payload":{"message":"","compaction_response_id":"resp_parent","latest_token_usage_record":null}}`,
		`{"type":"turn_context","payload":{"turn_id":"parent-turn"}}`,
		`{"type":"turn_context","payload":{"turn_id":"child-turn"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	)
	got, err := ReadCompactions(path, LiveScanOptions())
	if err != nil || len(got) != 0 {
		t.Fatalf("ReadCompactions = %+v, %v; want none", got, err)
	}
}

// A compacted record holds the whole replacement history and can pass the
// live line cap. The compaction is still found, keyed and paired through the
// usage record on the line before, without its summary.
func TestReadCompactionsOversizedRecord(t *testing.T) {
	big := `{"timestamp":"2026-11-02T09:10:00.020Z","type":"compacted","payload":{"message":"Nordwind summary","replacement_history":[{"type":"message","role":"user","content":"` + strings.Repeat("x", 4096) + `"}],"compaction_response_id":"resp_auto"}}`
	lines := inlineAutoRollout()
	lines[9] = big
	opts := LiveScanOptions()
	opts.MaxLineBytes = 2048
	got, err := ReadCompactions(writeTranscript(t, lines...), opts)
	if err != nil || len(got) != 1 {
		t.Fatalf("ReadCompactions = %+v, %v", got, err)
	}
	c := got[0]
	if c.Key() != "compaction:resp_auto" || c.Summary != "" || c.TurnID != "turn-2" || c.Timestamp != "2026-11-02T09:10:00.020Z" {
		t.Fatalf("compaction: %+v", c)
	}
	if c.Usage == nil || c.Usage.TotalTokens != 233000 {
		t.Fatalf("usage = %+v", c.Usage)
	}
}

// The rollout keeps growing while the session runs. Rereading it must give
// earlier compactions the same key and line.
func TestReadCompactionsStableAcrossRereads(t *testing.T) {
	path := writeTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"turn-1"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"compacted","payload":{"message":"first"}}`,
	)
	first, err := ReadCompactions(path, LiveScanOptions())
	if err != nil || len(first) != 1 {
		t.Fatalf("first read = %+v, %v", first, err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"turn_context","payload":{"turn_id":"turn-2"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"reasoning"}}` + "\n" +
		`{"type":"compacted","payload":{"message":"second"}}` + "\n")
	_ = f.Close()
	second, err := ReadCompactions(path, LiveScanOptions())
	if err != nil || len(second) != 2 {
		t.Fatalf("second read = %+v, %v", second, err)
	}
	if second[0].Key() != first[0].Key() || second[1].Key() == first[0].Key() {
		t.Fatalf("keys: first %q, then %q and %q", first[0].Key(), second[0].Key(), second[1].Key())
	}
}
