package history

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/agy/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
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

func writeAgyTranscript(t *testing.T, root, id, rows string) string {
	t.Helper()
	file := filepath.Join(root, id, ".system_generated", "logs", "transcript_full.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
	require.NoError(t, os.WriteFile(file, []byte(rows), 0o600))
	return file
}

func agyTurns(t *testing.T, file string) ([]HistoricalGeneration, error) {
	t.Helper()
	imp := agyImporter{}
	pv, ok, err := imp.Preview(t.Context(), file)
	require.NoError(t, err)
	require.True(t, ok)
	var turns []HistoricalGeneration
	for g, err := range imp.Turns(t.Context(), pv) {
		if err != nil {
			return turns, err
		}
		turns = append(turns, g)
	}
	return turns, nil
}

const agyID = "12b7e751-70ce-4fa9-b044-f0a4fc057405"

// Discovery with overridden roots finds CLI transcripts, and archived copies
// stay excluded.
func TestAgyMatchesTranscriptsUnderAnyRoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := filepath.Join(t.TempDir(), "brain")
	file := writeAgyTranscript(t, root, agyID, `{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-01-01T01:00:01Z","model":"gemini-test"}`)
	imp := agyImporter{}
	require.True(t, imp.Match(file))
	require.False(t, imp.Match(filepath.Join(root, "archive", "brain", agyID, ".system_generated", "logs", "transcript_full.jsonl")))
	require.False(t, imp.Match(filepath.Join(root, "not-a-uuid", ".system_generated", "logs", "transcript_full.jsonl")))
	require.False(t, imp.Match(filepath.Join(root, agyID, ".system_generated", "logs", "transcript.jsonl")))
	d, err := Discover(t.Context(), AgentAgy, imp, DiscoverOptions{Roots: []string{root}})
	require.NoError(t, err)
	require.Len(t, d.Sessions, 1)
}

func TestAgyTranscriptEdges(t *testing.T) {
	t.Run("blank lines and unusable names are skipped", func(t *testing.T) {
		file := writeAgyTranscript(t, t.TempDir(), agyID, strings.Join([]string{
			`{"type":"USER_INPUT","content":"<USER_REQUEST>\nhello\n</USER_REQUEST>","created_at":"2026-01-01T01:00:00Z"}`,
			``,
			`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-01-01T01:00:01Z","model":" ","content":"ignored"}`,
			`{"type":"PLANNER_RESPONSE","step_index":3,"created_at":"2026-01-01T01:00:02Z","model":"gemini-test","tool_calls":[{"name":" "},{"name":"read_file","args":{"Path":"a"}}]}`,
			`   `,
		}, "\n"))
		turns, err := agyTurns(t, file)
		require.NoError(t, err)
		require.Len(t, turns, 1)
		parts := turns[0].Gen.Output[0].Parts
		require.Len(t, parts, 1)
		require.Equal(t, "read_file", parts[0].ToolCall.Name)
		require.Equal(t, "gemini-test", turns[0].Gen.ResponseModel)
	})
	t.Run("a torn last line keeps the generation before it", func(t *testing.T) {
		file := writeAgyTranscript(t, t.TempDir(), agyID, `{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-01-01T01:00:01Z","model":"gemini-test"}
{"type":"PLANNER_RESPO`)
		turns, err := agyTurns(t, file)
		require.Error(t, err)
		require.Len(t, turns, 1)
	})
	t.Run("user idle time does not stretch the last generation of a turn", func(t *testing.T) {
		file := writeAgyTranscript(t, t.TempDir(), agyID, `{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-01-01T01:00:01Z","model":"gemini-test","content":"first"}
{"type":"USER_INPUT","step_index":2,"created_at":"2026-01-02T09:00:00Z"}
{"type":"PLANNER_RESPONSE","step_index":3,"created_at":"2026-01-02T09:00:01Z","model":"gemini-test","content":"second"}`)
		turns, err := agyTurns(t, file)
		require.NoError(t, err)
		require.Len(t, turns, 2)
		require.Equal(t, turns[0].Gen.StartedAt, turns[0].Gen.CompletedAt)
	})
	t.Run("preview counts only importable generations", func(t *testing.T) {
		file := writeAgyTranscript(t, t.TempDir(), agyID, `{"type":"PLANNER_RESPONSE","step_index":1,"model":"gemini-test"}
{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-01-01T01:00:01Z","model":"gemini-test"}`)
		pv, _, err := agyImporter{}.Preview(t.Context(), file)
		require.NoError(t, err)
		require.Equal(t, 1, pv.TurnCount)
	})
}

func agyImport(t *testing.T, file, endpoint string, force bool) (ImportResult, *recordingExporter) {
	t.Helper()
	imp := agyImporter{}
	pv, _, err := imp.Preview(t.Context(), file)
	require.NoError(t, err)
	exporter := &recordingExporter{}
	result, err := RunImport(t.Context(), ImportOptions{Agent: AgentAgy, Importer: imp, Sessions: []SessionPreview{pv}, Exporter: exporter, Target: Target{Endpoint: endpoint}, Force: force})
	require.NoError(t, err)
	return result, exporter
}

const agyTwoTurns = `{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-01-01T01:00:01Z","model":"gemini-test"}
{"type":"PLANNER_RESPONSE","step_index":3,"created_at":"2026-01-01T01:00:03Z","model":"gemini-test"}`

// Turns live capture confirmed for a destination are skipped there, imported
// elsewhere, and imported again when forced.
func TestAgyImportSkipsLiveTurnsPerDestination(t *testing.T) {
	pinStateHome(t)
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "123")
	const cloud, local = "https://agento11y-prod.grafana.net", "http://127.0.0.1:8765"
	t.Setenv("AGENTO11Y_ENDPOINT", cloud)
	statePath := transcript.StatePath(agyID)
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o700))
	receipts := transcript.LiveReceipts{Exported: map[string]map[int]bool{AgyLiveDestination(): {1: true}}}
	require.NoError(t, fragmentstore.WriteJSON(statePath, receipts))
	file := writeAgyTranscript(t, t.TempDir(), agyID, agyTwoTurns)

	got, exporter := agyImport(t, file, cloud, false)
	require.Equal(t, 1, got.Imported)
	require.Equal(t, 1, got.Skipped)
	require.Equal(t, transcript.GenerationID(agyID, 3), exporter.got[0].Gen.ID)
	got, _ = agyImport(t, file, local, false)
	require.Equal(t, 2, got.Imported)
	got, _ = agyImport(t, file, cloud, true)
	require.Equal(t, 2, got.Imported)
}

// One unreadable receipt file is reported and does not stop the import.
func TestAgyImportSurvivesACorruptReceipt(t *testing.T) {
	pinStateHome(t)
	envconfig.PinAliasEnvBlank(t)
	statePath := transcript.StatePath(agyID)
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o700))
	require.NoError(t, os.WriteFile(statePath, []byte("{torn"), 0o600))
	file := writeAgyTranscript(t, t.TempDir(), agyID, agyTwoTurns)
	got, _ := agyImport(t, file, "http://127.0.0.1:8765", false)
	require.Equal(t, 2, got.Imported)
	require.NotEmpty(t, got.Warnings)
}

// Two transcripts with one session ID keep distinct generation IDs once the
// collision is detected.
func TestAgyCollidedSessionsKeepDistinctGenerationIDs(t *testing.T) {
	pinStateHome(t)
	envconfig.PinAliasEnvBlank(t)
	imp := agyImporter{}
	var sessions []SessionPreview
	for _, root := range []string{t.TempDir(), t.TempDir()} {
		pv, _, err := imp.Preview(t.Context(), writeAgyTranscript(t, root, agyID, agyTwoTurns))
		require.NoError(t, err)
		sessions = append(sessions, pv)
	}
	exporter := &recordingExporter{}
	_, err := RunImport(t.Context(), ImportOptions{Agent: AgentAgy, Importer: imp, Sessions: sessions, Exporter: exporter, Target: Target{Endpoint: "http://127.0.0.1:8765"}})
	require.NoError(t, err)
	ids := map[string]bool{}
	for _, g := range exporter.got {
		ids[g.Source.GenerationID()] = true
	}
	require.Len(t, ids, 4)
}
