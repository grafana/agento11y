package local

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeCapturedConversation stands in for a live-captured conversation. Gap
// detection only checks that the file exists, so its content is a marker the
// tests can compare after an import.
func writeCapturedConversation(t *testing.T, s *Storage, id string) string {
	t.Helper()
	path := s.Path(filepath.Join(ConversationsDir, id+".jsonl"))
	require.NoError(t, os.WriteFile(path, []byte("{\"live\":true}\n"), 0o600))
	return path
}

func TestStorageHasConversation(t *testing.T) {
	store, err := NewStorage(t.TempDir())
	require.NoError(t, err)
	assert.False(t, store.HasConversations(), "a new store holds nothing")
	assert.False(t, store.HasConversation("sess-1"))

	writeCapturedConversation(t, store, "sess-1")
	assert.True(t, store.HasConversations())
	assert.True(t, store.HasConversation("sess-1"))
	assert.False(t, store.HasConversation("sess-2"))
	assert.False(t, store.HasConversation("../sess-1"), "an ID that is not a file name is never held")

	missing, err := OpenStorageReadOnly(filepath.Join(t.TempDir(), "absent"))
	require.NoError(t, err)
	assert.False(t, missing.HasConversations(), "a store that was never created holds nothing")
}

func TestFindHistoryGapsDoesNotCreateTheStore(t *testing.T) {
	isolateHistoryState(t)
	writeHistoryTranscript(t, "sess-missed", 2, time.Now().Add(-2*time.Hour))
	dir := filepath.Join(t.TempDir(), "local")

	report, err := FindHistoryGaps(context.Background(), dir, time.Now())
	require.NoError(t, err)
	require.Len(t, report.Gaps, 1)
	assert.Equal(t, 1, report.Gaps[0].Sessions)
	assert.NoDirExists(t, dir)
}

func TestHistoryGapsEndpoint(t *testing.T) {
	isolateHistoryState(t)
	pinLocalMode(t)
	srv, _ := newHistoryServer(t)
	missedAt := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	writeHistoryTranscript(t, "sess-missed", 2, missedAt)
	writeHistoryTranscript(t, "sess-live", 2, time.Now().Add(-time.Hour))
	writeHistoryTranscript(t, "sess-old", 2, time.Now().Add(-30*24*time.Hour))
	writeCapturedConversation(t, srv.storage, "sess-live")
	require.NoError(t, os.WriteFile(srv.configPath, []byte("AGENTO11Y_LOCAL=false\n"), 0o600))

	var got struct {
		Since     string           `json:"since"`
		LocalMode string           `json:"local_mode"`
		Gaps      []historyGapJSON `json:"gaps"`
	}
	require.Equal(t, 200, getJSON(t, srv, "/api/v1/history/gaps", &got))
	assert.Equal(t, "off", got.LocalMode)
	assert.NotEmpty(t, got.Since)
	assert.Equal(t, []historyGapJSON{{
		Agent: "claude-code", DisplayName: "Claude Code", Sessions: 1,
		// writeHistoryTranscript's last answer is 30s before the time it is given.
		NewestAt: missedAt.Add(-30 * time.Second).UTC().Format(time.RFC3339),
	}}, got.Gaps, "only the recent session the store never captured is a gap")

	writeCapturedConversation(t, srv.storage, "sess-missed")
	require.Equal(t, 200, getJSON(t, srv, "/api/v1/history/gaps", &got))
	assert.Empty(t, got.Gaps, "a captured session is not a gap")
}

func TestLocalModeSetting(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{file: "", want: "unset"},
		{file: "AGENTO11Y_LOCAL=true\n", want: "on"},
		{file: "AGENTO11Y_LOCAL=false\n", want: "off"},
		{file: "SIGIL_LOCAL=1\n", want: "on"},
	} {
		t.Run(tc.want+"/"+tc.file, func(t *testing.T) {
			pinLocalMode(t)
			srv, _ := newTestServer(t)
			require.NoError(t, os.WriteFile(srv.configPath, []byte(tc.file), 0o600))
			assert.Equal(t, tc.want, srv.localModeSetting())
		})
	}
}

// An import of missed sessions leaves the captured ones alone. For Claude
// Code, live capture and an import give a turn different generation IDs, so
// importing a captured session would store every turn twice.
func TestHistoryImportOfMissedSessionsSkipsCapturedOnes(t *testing.T) {
	isolateHistoryState(t)
	srv, _ := newHistoryServer(t)
	writeHistoryTranscript(t, "sess-missed", 2, time.Now().Add(-3*time.Hour))
	writeHistoryTranscript(t, "sess-live", 2, time.Now().Add(-time.Hour))
	livePath := writeCapturedConversation(t, srv.storage, "sess-live")

	run := waitForTerminalRun(t, srv, startImport(t, srv, `{"agent":"claude-code","missed":true}`))
	require.Equal(t, importStatusCompleted, run.Status, "error: %s, warnings: %v", run.Error, run.Warnings)
	assert.Equal(t, 1, run.Selected)
	assert.Equal(t, 2, run.Imported)

	detail, err := srv.storage.ConversationDetail("sess-missed")
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Len(t, detail.Generations, 2)
	live, err := os.ReadFile(livePath)
	require.NoError(t, err)
	assert.Equal(t, "{\"live\":true}\n", string(live), "the captured conversation gained imported turns")
}

// pinLocalMode blanks both LOCAL spellings, so a developer with local mode
// exported does not change what the server reads from config.env.
func pinLocalMode(t *testing.T) {
	t.Helper()
	t.Setenv(envconfig.PreferredKey("LOCAL"), "")
	t.Setenv(envconfig.LegacyKey("LOCAL"), "")
}
