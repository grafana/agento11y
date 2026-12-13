package transcript

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// compactionFixture is an invented Copilot CLI transcript with one automatic
// and one manual compaction between turns.
var compactionFixture = []string{
	`{"type":"session.start","id":"ev-1","timestamp":"2026-05-03T12:00:00Z","data":{"sessionId":"sess-c","copilotVersion":"1.0.60"}}`,
	`{"type":"user.message","id":"ev-2","timestamp":"2026-05-03T12:00:01Z","data":{"content":"refactor the Acme billing module","interactionId":"int-1"}}`,
	`{"type":"session.compaction_start","id":"ev-3","timestamp":"2026-05-03T12:00:10Z","data":{"trigger":"threshold","currentTokens":150000,"tokenLimit":160000}}`,
	`{"type":"assistant.message","id":"ev-4","timestamp":"2026-05-03T12:00:20Z","data":{"messageId":"msg-1","model":"claude-sonnet-4.6","content":"done","interactionId":"int-1","turnId":"0","outputTokens":40,"requestId":"req-1"}}`,
	`{"type":"session.compaction_complete","id":"ev-5","timestamp":"2026-05-03T12:01:10Z","data":{"success":true,"trigger":"threshold","requestId":"cmp-req-1","checkpointNumber":1,"preCompactionTokens":150000,"postCompactionTokens":40000,"messagesRemoved":90,"tokensRemoved":110000,"tokenLimit":160000,"summaryContent":"Summary of the Nordwind work so far","compactionTokensUsed":{"model":"claude-sonnet-4.6","inputTokens":151000,"outputTokens":3000,"cacheReadTokens":20000,"cacheWriteTokens":500,"duration":45000,"requestCount":1,"provider":{"id":"copilot","kind":"copilot","label":"Copilot"}}}}`,
	`{"type":"user.message","id":"ev-6","timestamp":"2026-05-03T12:02:00Z","data":{"content":"now add tests","interactionId":"int-2"}}`,
	`{"type":"session.compaction_start","id":"ev-7","timestamp":"2026-05-03T12:02:05Z","data":{"trigger":"manual"}}`,
	`{"type":"session.compaction_complete","id":"ev-8","timestamp":"2026-05-03T12:02:30Z","data":{"success":true,"trigger":"manual","requestId":"cmp-req-2","checkpointNumber":2,"preCompactionTokens":60000,"postCompactionTokens":20000,"summaryContent":"Second summary","compactionTokensUsed":{"model":"claude-sonnet-4.6","inputTokens":61000,"outputTokens":1200}}}`,
	`{"type":"assistant.message","id":"ev-9","timestamp":"2026-05-03T12:02:40Z","data":{"messageId":"msg-2","model":"claude-sonnet-4.6","content":"tests added","interactionId":"int-2","turnId":"1","outputTokens":30,"requestId":"req-2"}}`,
}

func writeTranscript(t *testing.T, lines []string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	return path
}

func TestScanCompactions(t *testing.T) {
	path := writeTranscript(t, compactionFixture)

	got, err := readAllCompactions(path, true)
	require.NoError(t, err)
	require.Len(t, got, 2)

	auto := got[0]
	assert.Equal(t, "ev-5", auto.EventID)
	assert.Equal(t, "2026-05-03T12:01:10Z", auto.CompletedAt)
	assert.Equal(t, "2026-05-03T12:00:10Z", auto.StartedAt)
	assert.Equal(t, "threshold", auto.Trigger)
	require.NotNil(t, auto.Success)
	assert.True(t, *auto.Success)
	assert.Equal(t, "cmp-req-1", auto.RequestID)
	assert.Equal(t, "compaction:cmp-req-1", auto.Key())
	assert.Equal(t, int64(1), *auto.CheckpointNumber)
	assert.Equal(t, int64(150000), *auto.PreCompactionTokens)
	assert.Equal(t, int64(40000), *auto.PostCompactionTokens)
	assert.Equal(t, int64(90), *auto.MessagesRemoved)
	assert.Equal(t, int64(110000), *auto.TokensRemoved)
	assert.Equal(t, int64(160000), *auto.TokenLimit)
	assert.Equal(t, "Summary of the Nordwind work so far", auto.Summary)
	assert.Equal(t, "claude-sonnet-4.6", auto.Model)
	assert.Equal(t, "copilot", auto.ProviderID)
	assert.Equal(t, int64(151000), *auto.InputTokens)
	assert.Equal(t, int64(3000), *auto.OutputTokens)
	assert.Equal(t, int64(20000), *auto.CacheReadTokens)
	assert.Equal(t, int64(500), *auto.CacheWriteTokens)
	assert.InDelta(t, 45000, *auto.DurationMs, 0)
	assert.Equal(t, int64(1), *auto.RequestCount)

	manual := got[1]
	assert.Equal(t, "manual", manual.Trigger)
	assert.Equal(t, "2026-05-03T12:02:05Z", manual.StartedAt)
	assert.Equal(t, "Second summary", manual.Summary)
	assert.Nil(t, manual.DurationMs)
	assert.Nil(t, manual.MessagesRemoved)
}

func TestScanCompactionsWithoutSummary(t *testing.T) {
	path := writeTranscript(t, compactionFixture)

	got, err := readAllCompactions(path, false)
	require.NoError(t, err)
	require.Len(t, got, 2)
	for _, c := range got {
		assert.Empty(t, c.Summary)
	}
}

func TestScanCompactionsKeyFallbacks(t *testing.T) {
	path := writeTranscript(t, []string{
		`{"type":"session.compaction_complete","id":"ev-a","timestamp":"2026-05-03T12:00:00Z","data":{"checkpointNumber":3}}`,
		`{"type":"session.compaction_complete","timestamp":"2026-05-03T12:00:01Z","data":{"checkpointNumber":4}}`,
		`{"type":"session.compaction_complete","timestamp":"2026-05-03T12:00:02Z","data":{}}`,
	})

	got, err := readAllCompactions(path, false)
	require.NoError(t, err)
	require.Len(t, got, 2, "a compaction with no stable key is skipped")
	assert.Equal(t, "compaction:event:ev-a", got[0].Key())
	assert.Equal(t, "compaction:checkpoint:4", got[1].Key())
}

// The summary lives only in compaction_complete, so the turn reader must keep
// using the real user message as the prompt of the turn after a compaction.
func TestReadAssistantTurnIgnoresCompactionSummary(t *testing.T) {
	path := writeTranscript(t, compactionFixture)

	got, ok, err := ReadAssistantTurn(path, ReadHint{UserPrompt: "now add tests"})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "now add tests", got.UserPrompt)
	assert.Equal(t, "tests added", got.AssistantText)
	assert.NotContains(t, got.UserPrompt, "summary")
}

// readAllCompactions scans a whole file in one call.
func readAllCompactions(path string, includeSummary bool) ([]Compaction, error) {
	got, _, err := ScanCompactions(path, CompactionScan{}, CompactionScanOptions{IncludeSummary: includeSummary})
	return got, err
}

func compactionLine(id, ts, requestID string) string {
	return `{"type":"session.compaction_complete","id":"` + id + `","timestamp":"` + ts + `","data":{"success":true,"trigger":"threshold","requestId":"` + requestID + `"}}`
}

// fillerLine is an invented tool event of about n bytes.
func fillerLine(n int) string {
	return `{"type":"tool.execution_complete","data":{"result":"` + strings.Repeat("x", n) + `"}}`
}

func TestScanCompactionsResumesFromOffset(t *testing.T) {
	path := writeTranscript(t, compactionFixture[:3])

	got, scan, err := ScanCompactions(path, CompactionScan{}, CompactionScanOptions{})
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Equal(t, path, scan.Path)
	assert.Equal(t, fileSize(path), scan.Offset)
	assert.Equal(t, "2026-05-03T12:00:10Z", scan.OpenedAt, "the open compaction_start is carried to the next call")

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(strings.Join(compactionFixture[3:], "\n") + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	got, scan, err = ScanCompactions(path, scan, CompactionScanOptions{})
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "2026-05-03T12:00:10Z", got[0].StartedAt)
	assert.Equal(t, "cmp-req-2", got[1].RequestID)

	got, _, err = ScanCompactions(path, scan, CompactionScanOptions{})
	require.NoError(t, err)
	assert.Empty(t, got, "a second call with the saved state reads nothing again")
}

func TestScanCompactionsLeavesHalfWrittenLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	full := compactionLine("ev-1", "2026-05-03T12:00:00Z", "cmp-req-1")
	require.NoError(t, os.WriteFile(path, []byte(full[:40]), 0o600))

	got, scan, err := ScanCompactions(path, CompactionScan{}, CompactionScanOptions{})
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Zero(t, scan.Offset, "the unterminated line is left for the next call")

	require.NoError(t, os.WriteFile(path, []byte(full+"\n"), 0o600))
	got, _, err = ScanCompactions(path, scan, CompactionScanOptions{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "cmp-req-1", got[0].RequestID)
}

func TestScanCompactionsSkipsOversizedLine(t *testing.T) {
	path := writeTranscript(t, []string{
		compactionLine("ev-1", "2026-05-03T12:00:00Z", "cmp-req-1"),
		fillerLine(4096),
		compactionLine("ev-3", "2026-05-03T12:00:02Z", "cmp-req-2"),
	})

	got, scan, err := ScanCompactions(path, CompactionScan{}, CompactionScanOptions{MaxLineBytes: 1024})
	require.NoError(t, err)
	require.Len(t, got, 2, "one oversized line costs only itself")
	assert.Equal(t, "cmp-req-2", got[1].RequestID)
	assert.Equal(t, fileSize(path), scan.Offset)
}

func TestScanCompactionsReadsPastTheBudgetInPieces(t *testing.T) {
	lines := []string{compactionLine("ev-1", "2026-05-03T12:00:00Z", "cmp-req-1")}
	for range 8 {
		lines = append(lines, fillerLine(512))
	}
	lines = append(lines, compactionLine("ev-9", "2026-05-03T12:00:09Z", "cmp-req-9"))
	path := writeTranscript(t, lines)
	opts := CompactionScanOptions{MaxBytes: 1024}

	var (
		all   []Compaction
		scan  CompactionScan
		calls int
	)
	for calls = 1; calls < 50; calls++ {
		got, next, err := ScanCompactions(path, scan, opts)
		require.NoError(t, err)
		all = append(all, got...)
		if next.Offset == scan.Offset {
			break
		}
		scan = next
	}
	assert.Greater(t, calls, 2, "the budget splits the file over several calls")
	require.Len(t, all, 2)
	assert.Equal(t, "cmp-req-1", all[0].RequestID)
	assert.Equal(t, "cmp-req-9", all[1].RequestID)
}

func TestScanCompactionsStartsOverOnShorterOrOtherFile(t *testing.T) {
	path := writeTranscript(t, []string{compactionLine("ev-1", "2026-05-03T12:00:00Z", "cmp-req-1")})
	got, _, err := ScanCompactions(path, CompactionScan{Path: path, Offset: 1 << 20}, CompactionScanOptions{})
	require.NoError(t, err)
	assert.Len(t, got, 1, "an offset past the end means the file was replaced")

	got, _, err = ScanCompactions(path, CompactionScan{Path: path + ".old", Offset: 10}, CompactionScanOptions{})
	require.NoError(t, err)
	assert.Len(t, got, 1)
}

func TestScanCompactionsResumesOnAlternatePathSpelling(t *testing.T) {
	path := writeTranscript(t, []string{compactionLine("Acme", "2026-05-18T12:00:00Z", "Birke")})
	dir, name := filepath.Split(path)
	alias := dir + "." + string(filepath.Separator) + name
	if filepath.Separator == '\\' {
		alias = filepath.ToSlash(path)
	}
	_, scan, err := ScanCompactions(path, CompactionScan{}, CompactionScanOptions{})
	require.NoError(t, err)
	got, next, err := ScanCompactions(alias, scan, CompactionScanOptions{})
	require.NoError(t, err)
	assert.Empty(t, got, "another spelling of the same file must not restart the scan")
	assert.Equal(t, alias, next.Path)
	assert.Equal(t, scan.Offset, next.Offset)
}
