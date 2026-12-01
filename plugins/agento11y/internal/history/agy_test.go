package history

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/agy/transcript"
	"github.com/stretchr/testify/require"
)

func TestAgyTranscriptImport(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const id = "12b7e751-70ce-4fa9-b044-f0a4fc057405"
	imp := agyImporter{}
	root := imp.Roots()[0]
	file := filepath.Join(root, id, ".system_generated", "logs", "transcript_full.jsonl")
	require.True(t, imp.Match(file))
	require.False(t, imp.Match(filepath.Join(root, "archive", "brain", id, ".system_generated", "logs", "transcript_full.jsonl")))
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
	require.NoError(t, os.WriteFile(file, []byte(`{"type":"USER_INPUT","content":"<USER_REQUEST>\nhello\n</USER_REQUEST>\n<ADDITIONAL_METADATA>private context</ADDITIONAL_METADATA>","created_at":"2026-01-01T01:00:00Z"}
{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-01-01T01:00:01Z","model":"gemini-test","input_tokens":2,"cache_read_tokens":9,"output_tokens":3,"tool_calls":[{"name":"read_file","args":{"Path":"marker"}}]}
{"type":"GENERIC","step_index":3,"created_at":"2026-01-01T01:00:02Z","content":"unattributed result"}
{"type":"PLANNER_RESPONSE","step_index":4,"created_at":"2026-01-01T01:00:03Z","model":"gemini-test","content":"reply"}`), 0600))
	pv, ok, err := imp.Preview(t.Context(), file)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, id, pv.Title)
	require.Equal(t, 2, pv.TurnCount)
	var turns []HistoricalGeneration
	for g, err := range imp.Turns(t.Context(), pv) {
		require.NoError(t, err)
		turns = append(turns, g)
	}
	require.Len(t, turns, 2)
	first := turns[0]
	require.Equal(t, transcript.GenerationID(id, 2), first.Source.GenerationID())
	require.Equal(t, first.Source.GenerationID(), first.Gen.ID)
	require.Equal(t, "hello", first.Gen.Input[0].Parts[0].Text)
	require.EqualValues(t, 11, first.Gen.Usage.InputTokens)
	require.Equal(t, "read_file", first.Gen.Output[0].Parts[0].ToolCall.Name)
	require.Empty(t, turns[1].Gen.Input)
	require.Equal(t, "reply", turns[1].Gen.Output[0].Parts[0].Text)
}
