package local

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/stretchr/testify/require"
)

func TestMemoryFreeForm(t *testing.T) {
	s, dir := newMemoryServer(t)
	memorySwitch(t, s, true)
	require.JSONEq(t, `{"enabled":true,"pi":true,"notes":true}`, memoryDo(t, s, "POST", ":status", "{}", 200))
	call := func(id, host, tool string, input map[string]string) string {
		data, err := json.Marshal(input)
		require.NoError(t, err)
		b := memorytools.Binding{Host: host, Session: "s-" + host, Call: id, Directory: dir, Tool: tool, Input: data}
		if host == "codex" {
			b.Turn = "t1"
		}
		return memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200)
	}
	const content = "## Architecture\n\nWe chose SQLite so multiple readers can share one database."
	const revised = "## Design\n\nUse WAL for concurrent readers."
	search := func(id, q string) string { return call(id, "codex", memorytools.Search, map[string]string{"query": q}) }
	require.Contains(t, call("note", "pi", memorytools.Save, map[string]string{"content": content}), "Memory pending review.")
	require.Contains(t, search("before", "SQLite"), "No matching memory.")
	notes := memoryList(t, s)
	require.Len(t, notes, 1)
	require.Equal(t, content, notes[0].Content)
	require.Empty(t, notes[0].Problem)
	path := "/" + notes[0].ID
	memoryDo(t, s, "POST", path+":approve", `{"revision":1}`, 200)
	require.Contains(t, search("after", "Why SQLite?"), "## Memory 1 of 1")
	require.Contains(t, call("seen", "claude-code", memorytools.Search, map[string]string{"query": "database"}), "multiple readers")
	require.Contains(t, call("dup", "pi", memorytools.Save, map[string]string{"content": content}), "Already recorded.")
	memoryDo(t, s, "PATCH", path, map[string]any{"revision": 2, "content": revised}, 200)
	require.Contains(t, search("old", "SQLite"), "No matching memory.")
	require.Contains(t, search("new", "WAL"), "concurrent readers")
	for _, bad := range []string{`{"revision":3,"content":" "}`, `{"revision":3,"problem":"A","fix":""}`, `{"revision":3,"content":"test","fix":"no"}`, `{"revision":3,"content":"private@example.com"}`} {
		memoryDo(t, s, "PATCH", path, bad, 400)
	}
	memoryDo(t, s, "DELETE", path, `{"revision":3}`, 200)
	require.Empty(t, memoryList(t, s))
	require.Zero(t, testSQLCount(t, s.storage.sql, `SELECT count(*) FROM memory_text`))
}

func TestMemorySearchContent(t *testing.T) {
	s, dir := newMemoryServer(t)
	memorySwitch(t, s, true)
	var result struct {
		Matches  []memoryNote
		Searched int
	}
	search := func(q string) []memoryNote {
		t.Helper()
		require.NoError(t, json.Unmarshal([]byte(memoryDo(t, s, "POST", ":search", map[string]string{"directory": dir, "query": q}, 200)), &result))
		return result.Matches
	}
	for i, content := range []string{
		"Use Python for migrations", "Use Go for command line tools", "migrations require a second review",
		"A decision about schema migrations", "Run migrations in the Go integration tests", "Привет Москва",
		"For frontend packages CI runs lint then build, in that order.",
		"TestInvoice/refund depends on the ledger. TestLedgerDoubleEntry checks that credits balance.",
	} {
		raw, err := json.Marshal(map[string]string{"content": content})
		require.NoError(t, err)
		b := memorytools.Binding{Host: "pi", Session: "hello", Call: fmt.Sprint(i), Directory: dir, Tool: memorytools.Save, Input: raw}
		memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200)
		notes := memoryList(t, s)
		memoryDo(t, s, "POST", "/"+notes[len(notes)-1].ID+":approve", `{"revision":1}`, 200)
	}
	hits := search("go migration tests")
	require.NotEmpty(t, hits)
	require.Contains(t, hits[0].Content, "integration tests")
	require.Len(t, search("migrations"), 3)
	require.Equal(t, 8, result.Searched)
	require.Len(t, search("required frontend CI jobs and order"), 1)
	require.Len(t, search("billing frontend CI jobs"), 1)
	require.Empty(t, search("backend CI jobs"))
	require.Empty(t, search("billing frontend CI jobs\nwrapper failed again"))
	require.Empty(t, search("Python for migrations browser screenshots"))
	require.Len(t, search("unrelated log output\n--- FAIL: TestLedgerDoubleEntry (1.2s)\n--- FAIL: TestOther (0s)"), 1)
	require.Empty(t, search("TestInvoice/tax"))
	require.Len(t, search("МОСКВА"), 1)
	require.Empty(t, search("Python deployment"), "one shared term is not a match for a pair of keywords")
	require.Empty(t, search("migration rollback planning"), "repeating one word is not enough")
	require.Empty(t, search(`" OR * : - (`))
	require.Empty(t, search(strings.Repeat("?", 8192)))
	memoryDo(t, s, "POST", ":search", map[string]string{"directory": dir, "query": strings.Repeat("x", 8193)}, 400)
	memoryDo(t, s, "POST", ":search", map[string]string{"directory": dir, "query": "a", "error": "b"}, 400)
}

func TestMemoryBackfill(t *testing.T) {
	s, dir := newMemoryServer(t)
	memorySwitch(t, s, true)
	b := memorytools.Binding{Host: "pi", Session: "old", Call: "save", Directory: dir, Tool: memorytools.Propose, Input: json.RawMessage(`{"problem":"TS2322","fix":"Run the schema generator"}`)}
	memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200)
	note := memoryList(t, s)[0]
	memoryDo(t, s, "POST", "/"+note.ID+":approve", `{"revision":1}`, 200)
	_, err := s.storage.sql.db.Exec(`DELETE FROM memory_text`)
	require.NoError(t, err)
	s.Close()
	s = NewServer(s.storage, nil, s.configPath)
	defer s.Close()
	require.Contains(t, memoryDo(t, s, "POST", ":search", map[string]string{"query": "schema generator", "directory": dir}, 200), "TS2322")
	require.Equal(t, "TS2322\n\nRun the schema generator", memoryList(t, s)[0].Content)
	require.False(t, memoryList(t, s)[0].Worktrees)
	memoryDo(t, s, "PATCH", "/"+note.ID, `{"content":"New instructions","revision":2}`, 200)
	require.Zero(t, testSQLCount(t, s.storage.sql, `SELECT count(*) FROM memory_text WHERE memory_text MATCH 'generator'`))
	require.Zero(t, testSQLCount(t, s.storage.sql, `SELECT count(*) FROM memory_fts WHERE memory_fts MATCH 'TS2322'`))
}

func TestMemoryLinkedScope(t *testing.T) {
	s, _ := newMemoryServer(t)
	memorySwitch(t, s, true)
	main, linked, _ := memoryWorktreeFixture(t)
	other, _, _ := memoryWorktreeFixture(t)
	for _, d := range []string{filepath.Join(main, "api", "v2"), filepath.Join(main, "other"), filepath.Join(linked, "api"), filepath.Join(other, "api")} {
		require.NoError(t, os.MkdirAll(d, 0700))
	}
	marker := filepath.Join(linked, ".git")
	b := memorytools.Binding{Host: "pi", Session: "one", Call: "note", Directory: filepath.Join(linked, "api"), Tool: memorytools.Save, Input: json.RawMessage(`{"content":"The API uses a ledger."}`)}
	memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200)
	n := memoryList(t, s)[0]
	memoryDo(t, s, "POST", "/"+n.ID+":approve", `{"revision":1}`, 200)
	lookup := func(dir string) int {
		var result struct{ Matches []memoryNote }
		require.NoError(t, json.Unmarshal([]byte(memoryDo(t, s, "POST", ":search", map[string]string{"query": "ledger", "directory": dir}, 200)), &result))
		return len(result.Matches)
	}
	if memoryDirectoryID(filepath.Join(main, ".git")) == "" {
		require.False(t, n.Worktrees)
		require.Equal(t, 1, lookup(b.Directory))
		require.Zero(t, lookup(filepath.Join(main, "api")))
		return
	}
	require.True(t, n.Worktrees)
	require.Equal(t, 1, lookup(filepath.Join(main, "api", "v2")))
	require.Zero(t, lookup(main))
	require.Zero(t, lookup(filepath.Join(main, "other")))
	require.Zero(t, lookup(filepath.Join(other, "api")))
	b.Directory, b.Call = filepath.Join(main, "api"), "duplicate"
	require.Contains(t, memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200), "Already recorded")
	b.Directory, b.Call = filepath.Join(linked, "api"), "stale"
	req := memoryBind(t, s, b)
	require.NoError(t, os.Remove(marker))
	memoryDo(t, s, "POST", ":call", req, 400)
	require.Zero(t, lookup(b.Directory))
	require.NoError(t, os.RemoveAll(linked))
	common := filepath.Join(main, ".git")
	writeMemoryGitFile(t, filepath.Join(common, "HEAD"), "ref: refs/heads/topic\n")
	require.Equal(t, 1, lookup(filepath.Join(main, "api")))

	b.Directory, b.Call, b.Input = filepath.Join(main, "api"), "direct", json.RawMessage(`{"content":"The main checkout keeps the ledger schema."}`)
	memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200)
	b.Call, b.Tool, b.Input = "legacy", memorytools.Propose, json.RawMessage(`{"problem":"The ledger test failed","fix":"Reset the fixture"}`)
	memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200)
	notes := memoryList(t, s)
	require.Len(t, notes, 3)
	require.True(t, notes[1].Worktrees)
	require.False(t, notes[2].Worktrees)
	for _, note := range notes[1:] {
		memoryDo(t, s, "POST", "/"+note.ID+":approve", `{"revision":1}`, 200)
	}
	require.Equal(t, 3, lookup(filepath.Join(main, "api")))

	b.Call, b.Tool, b.Input = "replaced", memorytools.Save, json.RawMessage(`{"content":"The API uses a ledger."}`)
	req = memoryBind(t, s, b)
	replacement := filepath.Join(other, ".git")
	writeMemoryGitFile(t, filepath.Join(replacement, "HEAD"), "ref: refs/heads/topic\n")
	require.NoError(t, os.Rename(common, common+".old"))
	require.NoError(t, os.Rename(replacement, common))
	checkMemoryWorktree(t, main, main, common)
	memoryDo(t, s, "POST", ":call", req, 400)
	// Only the problem and fix entry has directory scope.
	require.Equal(t, 1, lookup(filepath.Join(main, "api")))
	require.NoError(t, os.Rename(common, replacement))
	require.NoError(t, os.Rename(common+".old", common))
	require.Equal(t, 3, lookup(filepath.Join(main, "api")))

	for _, note := range notes {
		memoryDo(t, s, "DELETE", "/"+note.ID, `{"revision":2}`, 200)
	}
	require.Zero(t, testSQLCount(t, s.storage.sql, `SELECT count(*) FROM memory_project`))
}
