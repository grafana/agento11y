package codexlog

import (
	"encoding/json"
	"os"
	"strconv"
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
	if c.SummaryOmitted != "too_large" {
		t.Fatalf("summary omitted = %q, want too_large", c.SummaryOmitted)
	}
}

// A remote compaction writes an empty message. Passing the line cap then drops
// nothing, so it is not flagged.
func TestReadCompactionsOversizedRemoteRecordIsNotFlagged(t *testing.T) {
	big := `{"timestamp":"2026-11-02T09:10:00.020Z","type":"compacted","payload":{"message":"","replacement_history":[{"type":"compaction","encrypted_content":"` + strings.Repeat("x", 4096) + `"}],"compaction_response_id":"resp_auto"}}`
	lines := inlineAutoRollout()
	lines[9] = big
	opts := LiveScanOptions()
	opts.MaxLineBytes = 2048
	got, err := ReadCompactions(writeTranscript(t, lines...), opts)
	if err != nil || len(got) != 1 {
		t.Fatalf("ReadCompactions = %+v, %v", got, err)
	}
	if got[0].SummaryOmitted != "" {
		t.Fatalf("summary omitted = %q, want none", got[0].SummaryOmitted)
	}
}

// forkRollout is a forked or subagent rollout as Codex writes it: the child's
// session_meta, the parent's copied items with turns and a compaction, the
// child's own thread_settings_applied that ends the copy, then its own turns.
func forkRollout() []string {
	return []string{
		`{"type":"session_meta","payload":{"id":"child","forked_from_id":"parent","thread_source":"subagent"}}`,
		`{"type":"session_meta","payload":{"id":"parent"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"parent-1"}}`,
		`{"type":"turn_context","payload":{"turn_id":"parent-1","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"compacted","payload":{"message":"Nordwind parent summary","compaction_response_id":"resp_parent"}}`,
		`{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":"parent"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":"child"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"child-1"}}`,
		`{"type":"turn_context","payload":{"turn_id":"child-1","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"compacted","payload":{"message":"","compaction_response_id":"resp_child"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	}
}

// The parent's turns in the copy come before its compaction, so the
// first-turn guard alone would let the parent's compaction through.
func TestReadCompactionsSkipsCopiedForkHistory(t *testing.T) {
	got, err := ReadCompactions(writeTranscript(t, forkRollout()...), LiveScanOptions())
	if err != nil || len(got) != 1 {
		t.Fatalf("ReadCompactions = %+v, %v; want only the child's", got, err)
	}
	if c := got[0]; c.Key() != "compaction:resp_child" || c.TurnID != "child-1" || c.PreviousTurnID != "child-1" {
		t.Fatalf("compaction: %+v", c)
	}
}

// The copy can end in a later call than it started.
func TestScanCompactionsKeepsForkStateAcrossCalls(t *testing.T) {
	lines := forkRollout()
	path := writeTranscript(t, lines[:5]...)
	ready, scan, err := ScanCompactions(path, CompactionScan{}, LiveScanOptions())
	if err != nil || len(ready) != 0 || !scan.Inherited {
		t.Fatalf("first scan: %+v %+v %v", ready, scan, err)
	}
	appendRollout(t, path, lines[5:]...)
	ready, _, err = ScanCompactions(path, roundTrip(t, scan), LiveScanOptions())
	if err != nil || len(ready) != 1 || ready[0].Key() != "compaction:resp_child" {
		t.Fatalf("second scan: %+v, %v", ready, err)
	}
}

// Without the child's own thread_settings_applied there is no telling where
// the copy ends. Nothing is exported rather than the parent's compactions.
func TestReadCompactionsForkWithoutBoundaryExportsNothing(t *testing.T) {
	lines := forkRollout()
	lines = append(lines[:8], lines[9:]...)
	got, err := ReadCompactions(writeTranscript(t, lines...), LiveScanOptions())
	if err != nil || len(got) != 0 {
		t.Fatalf("ReadCompactions = %+v, %v; want none", got, err)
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

// roundTrip saves and loads the scan state the way the hook keeps it in the
// session file between Stops.
func roundTrip(t *testing.T, scan CompactionScan) CompactionScan {
	t.Helper()
	raw, err := json.Marshal(scan)
	if err != nil {
		t.Fatal(err)
	}
	var out CompactionScan
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func appendRollout(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// Each call reads only what was written since the last one, and a manual
// /compact split across two calls is still settled with its model and next
// turn.
func TestScanCompactionsReadsOnlyTheNewTail(t *testing.T) {
	path := writeTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"turn-1","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	)
	ready, scan, err := ScanCompactions(path, CompactionScan{}, LiveScanOptions())
	if err != nil || len(ready) != 0 || scan.Offset != fileSize(path) || scan.Line != 2 {
		t.Fatalf("first scan: ready=%+v scan=%+v err=%v", ready, scan, err)
	}

	appendRollout(t, path,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2"}}`,
		`{"type":"token_usage_record","payload":{"response_id":"resp_manual","turn_id":"turn-2","usage":{"total_tokens":800}}}`,
		`{"type":"compacted","payload":{"message":"Acme summary","compaction_response_id":"resp_manual"}}`,
	)
	ready, scan, err = ScanCompactions(path, roundTrip(t, scan), LiveScanOptions())
	if err != nil || len(ready) != 0 || len(scan.Pending) != 1 {
		t.Fatalf("second scan: the compaction waits for the next activity: ready=%+v pending=%+v err=%v", ready, scan.Pending, err)
	}

	appendRollout(t, path,
		`{"type":"turn_context","payload":{"turn_id":"turn-2","model":"gpt-5.5-mini"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-3"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-3","model":"gpt-5.5"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	)
	ready, scan, err = ScanCompactions(path, roundTrip(t, scan), LiveScanOptions())
	if err != nil || len(ready) != 1 || len(scan.Pending) != 0 {
		t.Fatalf("third scan: ready=%+v pending=%+v err=%v", ready, scan.Pending, err)
	}
	c := ready[0]
	if c.Key() != "compaction:resp_manual" || c.Line != 5 || !c.Standalone || c.Model != "gpt-5.5-mini" ||
		c.PreviousTurnID != "turn-1" || c.NextTurnID != "turn-3" || c.Usage == nil || c.Usage.TotalTokens != 800 {
		t.Fatalf("compaction: %+v", c)
	}

	ready, _, err = ScanCompactions(path, roundTrip(t, scan), LiveScanOptions())
	if err != nil || len(ready) != 0 {
		t.Fatalf("a scan with nothing new found %+v, %v", ready, err)
	}
}

// Codex may be halfway through writing the last line. It is left for the next
// call instead of being skipped for good.
func TestScanCompactionsLeavesAnUnfinishedLine(t *testing.T) {
	path := writeTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"turn-1"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"compacted","payload":{"message":"","compac`)
	_ = f.Close()
	before := fileSize(path)

	_, scan, err := ScanCompactions(path, CompactionScan{}, LiveScanOptions())
	if err != nil || scan.Offset >= before || scan.Line != 2 {
		t.Fatalf("scan consumed the unfinished line: %+v, %v", scan, err)
	}
	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`tion_response_id":"resp_late"}}` + "\n" + `{"type":"response_item","payload":{"type":"reasoning"}}` + "\n")
	_ = f.Close()
	ready, _, err := ScanCompactions(path, roundTrip(t, scan), LiveScanOptions())
	if err != nil || len(ready) != 1 || ready[0].Key() != "compaction:resp_late" || ready[0].Line != 3 {
		t.Fatalf("ready = %+v, %v", ready, err)
	}
}

// One call reads at most MaxBytes. A rollout of any size is read in pieces and
// every compaction in it is found once.
func TestScanCompactionsReadsALargeRolloutInPieces(t *testing.T) {
	filler := `{"type":"response_item","payload":{"type":"message","role":"user","content":"` + strings.Repeat("x", 900) + `"}}`
	var lines []string
	lines = append(lines, `{"type":"turn_context","payload":{"turn_id":"turn-1"}}`, `{"type":"response_item","payload":{"type":"reasoning"}}`)
	for i := range 5 {
		for range 20 {
			lines = append(lines, filler)
		}
		lines = append(lines,
			`{"type":"compacted","payload":{"message":"","compaction_response_id":"resp_`+strconv.Itoa(i)+`"}}`,
			`{"type":"response_item","payload":{"type":"reasoning"}}`)
	}
	path := writeTranscript(t, lines...)
	opts := LiveScanOptions()
	opts.MaxBytes = 4096

	var scan CompactionScan
	seen := map[string]int{}
	calls := 0
	for scan.Offset < fileSize(path) {
		calls++
		if calls > 1000 {
			t.Fatal("scan makes no progress")
		}
		ready, next, err := ScanCompactions(path, roundTrip(t, scan), opts)
		if err != nil {
			t.Fatalf("call %d: %v", calls, err)
		}
		for _, c := range ready {
			seen[c.Key()]++
		}
		scan = next
	}
	if calls < 10 || len(seen) != 5 {
		t.Fatalf("calls=%d seen=%v", calls, seen)
	}
	for key, n := range seen {
		if n != 1 {
			t.Fatalf("%s found %d times", key, n)
		}
	}
}

// A rollout shorter than the saved offset, or another rollout, starts over.
func TestScanCompactionsStartsOverOnAnotherRollout(t *testing.T) {
	path := writeTranscript(t,
		`{"type":"turn_context","payload":{"turn_id":"turn-1"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
		`{"type":"compacted","payload":{"message":"","compaction_response_id":"resp_a"}}`,
		`{"type":"response_item","payload":{"type":"reasoning"}}`,
	)
	stale := CompactionScan{Path: path, ScanPosition: ScanPosition{Offset: fileSize(path) + 100, Line: 99}, SeenTurn: true, ActiveTurnID: "gone"}
	ready, _, err := ScanCompactions(path, stale, LiveScanOptions())
	if err != nil || len(ready) != 1 || ready[0].TurnID != "turn-1" {
		t.Fatalf("stale offset: %+v, %v", ready, err)
	}
	other := CompactionScan{Path: path + ".old", ScanPosition: ScanPosition{Offset: 10, Line: 1}}
	ready, _, err = ScanCompactions(path, other, LiveScanOptions())
	if err != nil || len(ready) != 1 {
		t.Fatalf("other path: %+v, %v", ready, err)
	}
}

func TestOversizedRecordsPreserveCompactionLinks(t *testing.T) {
	padding := strings.Repeat("x", 8192)
	for _, tc := range []struct{ name, context, activity string }{
		{"turn context", `{"type":"turn_context","payload":{"turn_id":"birke","instructions":"` + padding + `"}}`, `{"type":"response_item","payload":{"type":"reasoning"}}`},
		{"assistant message", `{"type":"turn_context","payload":{"turn_id":"birke"}}`, `{"type":"response_item","payload":{"type":"message","role":"assistant","content":"` + padding + `"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTranscript(t,
				`{"type":"turn_context","payload":{"turn_id":"acme"}}`,
				`{"type":"response_item","payload":{"type":"reasoning"}}`,
				`{"type":"compacted","payload":{"message":"Lumen notes"}}`,
				`{"type":"event_msg","payload":{"type":"task_started","turn_id":"birke"}}`,
				tc.context,
				`{"type":"response_item","payload":{"type":"message","role":"user","content":"`+padding+`"}}`,
				tc.activity,
				`{"type":"turn_context","payload":{"turn_id":"nordwind"}}`,
				`{"type":"response_item","payload":{"type":"reasoning"}}`)
			opts := LiveScanOptions()
			opts.MaxLineBytes = 1024
			got, err := ReadCompactions(path, opts)
			if err != nil || len(got) != 1 || got[0].NextTurnID != "birke" {
				t.Fatalf("compaction should link to Birke: %+v, %v", got, err)
			}
		})
	}
}

func TestOversizedForkMetadataSkipsParentCompactions(t *testing.T) {
	for _, index := range []int{0, 8} {
		lines := forkRollout()
		lines[index] = strings.TrimSuffix(lines[index], "}}") + `,"instructions":"` + strings.Repeat("x", 8192) + `"}}`
		opts := LiveScanOptions()
		opts.MaxLineBytes = 1024
		got, err := ReadCompactions(writeTranscript(t, lines...), opts)
		if err != nil || len(got) != 1 || got[0].Key() != "compaction:resp_child" {
			t.Errorf("oversized line %d: %+v, %v", index+1, got, err)
		}
	}
}
