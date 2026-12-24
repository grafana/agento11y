package local

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func matchMemories(t *testing.T, notes []memoryNote, directory, query string) ([]memoryNote, []string, int) {
	t.Helper()
	s, _ := newMemoryServer(t)
	var matches []memoryNote
	var terms []string
	var searched int
	err := s.storage.sql.memoryTransaction(t.Context(), s.now(), false, func(tx memoryTx) error {
		fixtures := map[string]memoryNote{}
		for _, n := range notes {
			source := memorySource{Agent: "codex", Conversation: "session", Generation: "gen", Call: "call", At: tx.now}
			fix := n.Fix
			if fix == "" {
				fix = "fix"
			}
			added, err := tx.add(source, n.Directory, n.Problem, fix, n.Status == "pending", false)
			if err != nil {
				return err
			}
			id := n.ID
			if id == "" {
				id = added.ID
			}
			updated := n.UpdatedAt
			if updated.IsZero() {
				updated = tx.now
			}
			if _, err := tx.Exec(`UPDATE memory_note SET id=?, updated_at=? WHERE id=?`, id, updated.UTC(), added.ID); err != nil {
				return err
			}
			fixtures[id] = n
		}
		var err error
		matches, terms, searched, err = tx.find(directory, query, true)
		for i, n := range matches {
			matches[i] = fixtures[n.ID]
		}
		return err
	})
	require.NoError(t, err)
	return matches, terms, searched
}

func TestMemoryMatchDiagnostics(t *testing.T) {
	dir := t.TempDir()
	notes := []memoryNote{
		{ID: "seal", Directory: dir, Status: "saved", Problem: "Build fails with E217 seal mismatch"},
		{ID: "invoice", Directory: dir, Status: "saved", Problem: "TestInvoiceTotal: incorrect rounding"},
		{ID: "browser", Directory: dir, Status: "saved", Problem: "Browser executable not found", Fix: "Run the installer for E101"},
	}
	const vat = "--- FAIL: TestCreditNoteVATRounding (0.00s)\n    credit_notes_test.go:31: total = 119.99, want 120.00\nFAIL\nexit status 1"
	for _, tc := range []struct {
		name, query, want string
		terms             []string
	}{
		{"whole code", "error[E217]: seal mismatch", "seal", []string{"E217"}},
		{"code alone", "E217 E217", "seal", []string{"E217"}},
		{"conflicting code", "E101 seal mismatch", "", []string{"E101"}},
		{"colored conflict", "\x1b[1;31mE101\x1b[0m seal mismatch", "", []string{"E101"}},
		{"colored code", "error[\x1b[31mE217\x1b[0m]", "seal", []string{"E217"}},
		{"platform and code", "linux/amd64 E217", "seal", []string{"E217"}},
		{"platform and prose", "ARM64 browser executable", "browser", []string{"browser", "executable"}},
		{"additional conflicting code", "E217 E101 seal mismatch", "", []string{"E217", "E101"}},
		{"longer code", "E2170", "", []string{"E2170"}},
		{"embedded code", "prefix_E217_suffix", "", nil},
		{"whole test name", "--- FAIL: TestInvoiceTotal (0.01s)", "invoice", []string{"TestInvoiceTotal"}},
		{"longer test name", "TestInvoiceTotalTax: incorrect rounding", "", []string{"TestInvoiceTotalTax"}},
		{"unrelated VAT test", vat, "", []string{"TestCreditNoteVATRounding", "want 120.00"}},
		{"distinctive words", "error: browser EXECUTABLE not found", "browser", []string{"browser", "EXECUTABLE"}},
		{"repetition is one word", "browser browser not found", "", []string{"browser"}},
		{"boilerplate", "build fails with error: exit status 1", "", nil},
		{"code only in fix", "E101", "", []string{"E101"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			matches, terms, searched := matchMemories(t, notes, dir, tc.query)
			assert.Equal(t, len(notes), searched)
			if tc.terms != nil {
				assert.Equal(t, tc.terms, terms)
			}
			if tc.want == "" {
				assert.Empty(t, matches)
				return
			}
			require.Len(t, matches, 1)
			assert.Equal(t, tc.want, matches[0].ID)
		})
	}
}

func TestMemoryMatchOneProblem(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, problem, query string
		match                bool
	}{
		{"other module", "Missing Python module psycopg2", "Missing module boto3", false},
		{"same module", "Missing Python module psycopg2", "ModuleNotFoundError: No module named 'psycopg2'", true},
		{"other import for the same code", "error[E0432]: unresolved import `serde_json`", "error[E0432]: unresolved import `tokio`", false},
		{"other package", "Cannot find module '@acme/billing-core'", "Cannot find module '@acme/inventory-core'", false},
		{"other subtest", "TestInvoice/refund fails", "TestInvoice/tax fails", false},
		{"same subtest", "TestInvoice/refund fails", "--- FAIL: TestInvoice (0.00s)\n    --- FAIL: TestInvoice/refund (0.00s)", true},
		{"another failing test", "TestRefund fails", "TestRefund passes, TestInvoice fails", false},
		{"verbose passing test", "TestInvoice fails", "=== RUN   TestRefund\n--- PASS: TestRefund (0.00s)\n=== RUN   TestInvoice\n--- FAIL: TestInvoice (0.00s)", true},
		{"other HTTP status", "HTTP 401 on /api/v1/users", "HTTP 500 on /api/v1/users", false},
		{"same HTTP status", "HTTP 401 on /api/v1/users", "GET /api/v1/users: request failed with status code 401", true},
		{"HTTP reason phrase", "HTTP/1.1 503 Service Unavailable from /api/v1/users", "503 Service Unavailable", true},
		{"errno", "ENOENT", "Error: ENOENT: no such file or directory, open 'config.json'", true},
		{"other errno", "ENOENT config.json", "EACCES config.json", false},
		{"error constant", "ERR_MODULE_NOT_FOUND", "Error [ERR_MODULE_NOT_FOUND]: Cannot find package", true},
		{"other error constant", "ERR_MODULE_NOT_FOUND", "Error [ERR_REQUIRE_ESM]: require() of ES Module", false},
		{"types are not codes", "Rust E0308", "error[E0308]: mismatched types: expected `i32`, found `u64`", true},
		{"types still count as names", "E0308: expected i32, found u64", "error[E0308]: expected `String`, found `&str`", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notes := []memoryNote{{ID: "note", Directory: dir, Status: "saved", Problem: tc.problem}}
			matches, _, _ := matchMemories(t, notes, dir, tc.query)
			assert.Equal(t, tc.match, len(matches) == 1)
		})
	}
}

func TestMemoryFindResponseSeparatesFixes(t *testing.T) {
	got := memoryFindResponse([]memoryNote{
		{Problem: "E217 on macOS", Fix: "Use the macOS image."},
		{Problem: "E217 on Linux", Fix: "Use the Linux image.\n\nRebuild the fixture."},
	})
	assert.Equal(t, "2 saved fixes matched. Each one is a separate fix. Check a fix before you use it.\n\n"+
		"## Fix 1 of 2\nProblem:\nE217 on macOS\n\nFix:\nUse the macOS image.\n\n"+
		"## Fix 2 of 2\nProblem:\nE217 on Linux\n\nFix:\nUse the Linux image.\n\nRebuild the fixture.", got)
}

func TestMemoryMatchPlatformIsNotADiagnostic(t *testing.T) {
	dir := t.TempDir()
	notes := []memoryNote{{Directory: dir, Status: "saved", Problem: "amd64 compiler crashed"}}
	matches, terms, _ := matchMemories(t, notes, dir, "AMD64")
	assert.Empty(t, matches)
	assert.Empty(t, terms)

	matches, terms, _ = matchMemories(t, notes, dir, "amd64 compiler timeout")
	assert.Empty(t, matches)
	assert.Equal(t, []string{"compiler", "timeout"}, terms)
}

func TestMemoryMatchFormattedProblem(t *testing.T) {
	dir := t.TempDir()
	notes := []memoryNote{{Directory: dir, Status: "saved", Problem: "arm64 \x1b[31mTS64\x1b[0m"}}
	matches, terms, _ := matchMemories(t, notes, dir, "ts64")
	assert.Equal(t, notes, matches)
	assert.Equal(t, []string{"ts64"}, terms)
}

func TestMemoryMatchConflictingCodesOverrideTestName(t *testing.T) {
	dir := t.TempDir()
	notes := []memoryNote{{Directory: dir, Status: "saved", Problem: "TestSeal: E217 seal mismatch"}}
	matches, _, _ := matchMemories(t, notes, dir, "TestSeal: E101 seal mismatch")
	assert.Empty(t, matches)
}

func TestMemoryMatchRankingAndLimit(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "api")
	note := func(id, dir, problem string, updated int64) memoryNote {
		return memoryNote{ID: id, Directory: dir, Status: "saved", Problem: problem, UpdatedAt: time.Unix(updated, 0)}
	}
	// Stronger diagnostics outrank proximity. For equally strong matches,
	// the nearest scope wins even over a more recent fix from its parent.
	notes := []memoryNote{
		note("far-newest", parent, "E217 seal", 5),
		note("near-first", child, "E217 seal", 3),
		note("near-latest", child, "E217 seal", 4),
		note("more-words", parent, "E217 seal mismatch", 2),
		note("both-identifiers", parent, "TestSeal E217", 1),
	}
	matches, _, searched := matchMemories(t, notes, child, "TestSeal: E217 seal mismatch")
	assert.Equal(t, 5, searched)
	assert.Equal(t, []memoryNote{notes[4], notes[3], notes[2]}, matches)
}

func TestMemoryMatchDirectoryScope(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	billing := filepath.Join(root, "billing")
	api := filepath.Join(billing, "api")
	other := filepath.Join(root, "billing-old")
	require.NoError(t, os.MkdirAll(api, 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(other, "api"), 0o700))
	notes := []memoryNote{
		{ID: "billing", Directory: billing, Status: "saved", Problem: "E217"},
		{ID: "api", Directory: api, Status: "saved", Problem: "E101"},
		{ID: "pending", Directory: api, Status: "pending", Problem: "E217"},
		{ID: "other", Directory: other, Status: "saved", Problem: "E404"},
	}
	check := func(t *testing.T, dir, query string, searched int, want ...memoryNote) {
		t.Helper()
		matches, _, count := matchMemories(t, notes, dir, query)
		assert.Equal(t, searched, count)
		assert.ElementsMatch(t, want, matches)
	}
	check(t, billing, "E217", 1, notes[0])
	check(t, api, "E217", 2, notes[0])
	check(t, billing, "E101", 1) // A parent cannot see its child's note.
	check(t, other, "E217", 1)   // A shared string prefix isn't an ancestor.
	check(t, api, "E404", 2)

	t.Run("symlink escaping billing", func(t *testing.T) {
		link := filepath.Join(billing, "linked")
		if err := os.Symlink(filepath.Join(other, "api"), link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		// filepath.Join would clean away the traversal before resolving the link.
		for _, raw := range []string{link, link + string(os.PathSeparator) + ".."} {
			dir, err := memoryDirectory(raw)
			require.NoError(t, err)
			check(t, dir, "E217", 1)
			check(t, dir, "E404", 1, notes[3])
		}
	})
}

func TestMemoryViewerSearchDoesNotBroadenAgentScope(t *testing.T) {
	s, root := newMemoryServer(t)
	memorySwitch(t, s, true)
	billing := filepath.Join(root, "billing")
	other := filepath.Join(root, "billing-old")
	require.NoError(t, os.Mkdir(billing, 0o700))
	require.NoError(t, os.Mkdir(other, 0o700))
	proposal := memorytools.Binding{
		Host: "claude-code", Session: "source", Call: "propose", Directory: billing,
		Tool: memorytools.Propose, Input: json.RawMessage(`{"problem":"E217", "fix":"reseal"}`),
	}
	memoryDo(t, s, "POST", ":call", memoryBind(t, s, proposal), 200)
	notes := memoryList(t, s)
	require.Len(t, notes, 1)
	memoryDo(t, s, "POST", "/"+notes[0].ID+":approve", map[string]int{"revision": notes[0].Revision}, 200)

	lookup := memorytools.Binding{
		Host: "codex", Session: "reader", Turn: "turn", Directory: other,
		Tool: memorytools.Find, Input: json.RawMessage(`{"error":"E217"}`),
	}
	find := func(call string) string {
		t.Helper()
		lookup.Call = call
		return memoryDo(t, s, "POST", ":call", memoryBind(t, s, lookup), 200)
	}
	require.JSONEq(t, `{"text":"No matching fix."}`, find("before"))
	// The viewer can list and search outside the bound working directory.
	notes = memoryList(t, s)
	require.Len(t, notes, 1)
	body := memoryDo(t, s, "POST", ":find", map[string]string{"directory": notes[0].Directory, "error": "error[E217]"}, 200)
	var result struct {
		Matches  []memoryNote
		Terms    []string
		Searched int
	}
	require.NoError(t, json.Unmarshal([]byte(body), &result))
	assert.Equal(t, notes, result.Matches)
	assert.Equal(t, []string{"E217"}, result.Terms)
	assert.Equal(t, 1, result.Searched)
	require.JSONEq(t, `{"text":"No matching fix."}`, find("after"))
	lookup.Directory = billing
	found, _ := memoryFound("E217", "reseal")
	require.JSONEq(t, found, find("in-scope"))

	// Missing scope isn't permission to search everywhere.
	memoryDo(t, s, "POST", ":find", `{"error":"E217"}`, 400)
	lookup.Directory, lookup.Call = "", "missing"
	memoryDo(t, s, "POST", ":bind", lookup, 400)
}

func TestMemoryDirectoryRejectsInvalidScope(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "invoice.json")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	for _, raw := range []string{"", ".", "billing", filepath.Join(root, "missing"), file} {
		dir, err := memoryDirectory(raw)
		assert.ErrorIs(t, err, errMemoryInvalid, "scope %q", raw)
		assert.Empty(t, dir)
	}
}
