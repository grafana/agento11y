package history

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/chatstore"
)

const (
	grokSystemBlob    = `{"role":"system","content":"You are Grok Build.","providerOptions":{"cursor":{"systemPromptFingerprint":{"model":"grok-4.7"}}}}`
	grokUserBlob      = `{"role":"user","content":[{"type":"text","text":"run the tests"}]}`
	grokAssistantBlob = `{"role":"assistant","content":[{"type":"reasoning","text":"","providerOptions":{"cursor":{"modelName":"%s"}}},{"type":"text","text":"Done."}],"providerOptions":{"cursor":{"modelProviderMessageId":"msg_1"}}}`
)

// writeGrokSessionStore writes a Grok Build session store for sessionID under
// home, holding blobs in the order given.
func writeGrokSessionStore(t *testing.T, home, sessionID string, blobs ...string) string {
	t.Helper()
	dir := filepath.Join(home, ".grok", "agent-host-daemon", "sessions", sessionID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "session.sqlite")
	db, err := sql.Open("sqlite", chatstore.URI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`create table ItemTable (key text unique on conflict replace, value blob)`,
		`create table cursorDiskKV (key text unique on conflict replace, value blob)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for i, blob := range blobs {
		if _, err := db.Exec(`insert into cursorDiskKV (key, value) values (?, ?)`, "agentKv:blob:"+string(rune('a'+i)), []byte(blob)); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func grokAssistant(model string) string {
	return fmt.Sprintf(grokAssistantBlob, model)
}

func TestGrokBuildTranscriptTakesModelFromSessionStore(t *testing.T) {
	home := t.TempDir()
	sid := "0f2b19b1-3d1f-4c1a-9a1e-2f7c1b9d4e55"
	path := writeCursorTranscript(t, filepath.Join(home, ".grok", "agent-host-daemon", "projects"), "proj", sid, "two-turn.jsonl")
	writeGrokSessionStore(t, home, sid, grokSystemBlob, grokUserBlob, grokAssistant("grok-4.7-medium-fast"), grokUserBlob, grokAssistant("composer-2.5-fast"))

	imp := &cursorImporter{}
	turns, problems := cursorWalk(t, imp, cursorPreview(t, imp, path))
	if len(problems) != 0 || len(turns) != 2 {
		t.Fatalf("got %d turns and problems %v, want 2 turns", len(turns), problems)
	}
	for i, turn := range turns {
		if turn.Quality.MissingModel {
			t.Errorf("turn %d: MissingModel = true for a session whose store names a model", i)
		}
		// The newest assistant message names the session's model.
		if turn.Gen.ResponseModel != "composer-2.5-fast" {
			t.Errorf("turn %d: response model = %q, want composer-2.5-fast", i, turn.Gen.ResponseModel)
		}
	}
}

// Grok Build gave the sessions it migrated from Cursor a store too, so a
// transcript only ~/.cursor still holds finds its model there.
func TestCursorTranscriptTakesModelFromGrokBuildStore(t *testing.T) {
	home := t.TempDir()
	sid := "1a2b3c4d-0000-4000-8000-00000000abcd"
	path := writeCursorTranscript(t, filepath.Join(home, ".cursor", "projects"), "proj", sid, "two-turn.jsonl")
	writeGrokSessionStore(t, home, sid, grokAssistant("grok-4.7-medium-fast"))

	imp := &cursorImporter{}
	turns, _ := cursorWalk(t, imp, cursorPreview(t, imp, path))
	if len(turns) == 0 || turns[0].Gen.ResponseModel != "grok-4.7-medium-fast" {
		t.Fatalf("turns = %+v, want the model from the Grok Build store", turns)
	}
}

func TestGrokSessionModel(t *testing.T) {
	home := t.TempDir()
	cases := []struct {
		name  string
		blobs []string
		want  string
	}{
		{"newest assistant wins", []string{grokAssistant("grok-4.7-medium-fast"), grokAssistant("composer-2.5-fast")}, "composer-2.5-fast"},
		{"system prompt when no assistant names one", []string{grokSystemBlob, grokUserBlob, `{"role":"assistant","content":[{"type":"text","text":"Done."}]}`}, "grok-4.7"},
		{"a user message naming a model is not the session's", []string{`{"role":"user","content":[{"type":"text","text":"x","providerOptions":{"cursor":{"modelName":"typed"}}}]}`}, ""},
		{"blobs that are not JSON are skipped", []string{grokAssistant("grok-4.7"), `"modelName" not json`}, "grok-4.7"},
		{"no model", []string{grokUserBlob}, ""},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeGrokSessionStore(t, home, fmt.Sprintf("s%d", i), tc.blobs...)
			if got := grokSessionModel(context.Background(), path); got != tc.want {
				t.Fatalf("model = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGrokSessionModelWithoutAUsableStore(t *testing.T) {
	dir := t.TempDir()
	garbage := filepath.Join(dir, "session.sqlite")
	if err := os.WriteFile(garbage, []byte("not a database"), 0o640); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", filepath.Join(dir, "missing.sqlite"), garbage} {
		if got := grokSessionModel(context.Background(), path); got != "" {
			t.Errorf("grokSessionModel(%q) = %q, want none", path, got)
		}
	}
}

func TestGrokSessionStorePath(t *testing.T) {
	home := filepath.FromSlash("/home/u")
	want := filepath.Join(home, ".grok", "agent-host-daemon", "sessions", "s", "session.sqlite")
	for _, transcript := range []string{
		filepath.Join(home, ".grok", "agent-host-daemon", "projects", "p", "agent-transcripts", "s", "s.jsonl"),
		filepath.Join(home, ".cursor", "projects", "p", "agent-transcripts", "s", "s.jsonl"),
	} {
		if got := grokSessionStorePath(transcript, "s"); got != want {
			t.Errorf("grokSessionStorePath(%q) = %q, want %q", transcript, got, want)
		}
	}
	if got := grokSessionStorePath(filepath.Join(home, "elsewhere", "s.jsonl"), "s"); got != "" {
		t.Errorf("a transcript outside both projects directories has store %q", got)
	}
	if got := grokSessionStorePath(want, ""); got != "" {
		t.Errorf("a session without an ID has store %q", got)
	}
}
