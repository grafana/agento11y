package local

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func newMemoryServer(t *testing.T) (*Server, string) {
	t.Helper()
	clearForwardEnv(t)
	t.Setenv(labsKey, "")
	storage := newSQLiteStorage(t)
	s := NewServer(storage, nil, configPathFor(storage.Dir()))
	t.Cleanup(s.Close)
	return s, storage.Dir()
}

func memoryDo(t *testing.T, s *Server, method, suffix string, body any, status int) string {
	t.Helper()
	text, raw := body.(string)
	if !raw {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		text = string(data)
	}
	resp := doReq(t, s, method, memoryAPI+suffix, text)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, status, resp.StatusCode, "%s %s: %s", method, suffix, data)
	require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	return string(data)
}

// memoryFound is the find result, and its delivered text, for one matching fix.
func memoryFound(problem, fix string) (result, delivered string) {
	text := memoryFindResponse([]memoryNote{{Problem: problem, Fix: fix}})
	data, _ := json.Marshal(text)
	return `{"text":` + string(data) + `}`, string(data)
}

func memoryList(t *testing.T, s *Server) []memoryNote {
	t.Helper()
	var result struct {
		Notes          []memoryNote
		Pending, Saved int
		Path           string
	}
	require.NoError(t, json.Unmarshal([]byte(memoryDo(t, s, "GET", "", "", 200)), &result))
	require.Equal(t, s.storage.Path(DatabaseFile), result.Path)
	require.Len(t, result.Notes, result.Pending+result.Saved)
	return result.Notes
}

func memorySwitch(t *testing.T, s *Server, on bool) {
	t.Helper()
	if on {
		require.NoError(t, dotenv.WriteDotenv(s.configPath, map[string]string{labsKey: "true"}, nil))
	}
	resp := doReq(t, s, "PATCH", "/api/v1/config", fmt.Sprintf(`{"memory":%t}`, on))
	defer resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
}

func memoryBind(t *testing.T, s *Server, b memorytools.Binding) memorytools.Request {
	t.Helper()
	var req memorytools.Request
	require.NoError(t, json.Unmarshal([]byte(memoryDo(t, s, "POST", ":bind", b, 200)), &req))
	require.NotEmpty(t, req.ID)
	if b.Host == "codex" {
		req.ID, req.Session, req.Turn, req.Call = "", b.Session, b.Turn, b.Call
	}
	req.Tool = b.Tool
	require.NoError(t, json.Unmarshal(b.Input, &req.Input))
	return req
}

func TestMemoryReview(t *testing.T) {
	s, dir := newMemoryServer(t)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	memorySwitch(t, s, true)
	b := memorytools.Binding{Host: "claude-code", Session: "one", Directory: dir, Tool: memorytools.Propose, Input: json.RawMessage(`{"problem":"E217", "fix":"draft"}`)}
	call := func(id string) string {
		b.Call = id
		return memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200)
	}
	require.Contains(t, call("propose"), "pending")
	require.Contains(t, call("duplicate"), "Already")
	notes := memoryList(t, s)
	require.Len(t, notes, 1)
	n := notes[0]
	path := "/" + n.ID
	results := make(chan int, 2)
	for range 2 {
		go func() {
			resp := doReq(t, s, "PATCH", memoryAPI+path, `{"revision":1,"problem":"E217","fix":"reviewed"}`)
			defer resp.Body.Close()
			results <- resp.StatusCode
		}()
	}
	require.ElementsMatch(t, []int{200, 409}, []int{<-results, <-results})
	memoryDo(t, s, "POST", path+":approve", `{"revision":1}`, 409)
	require.Equal(t, "pending", memoryList(t, s)[0].Status)
	b.Tool, b.Input = memorytools.Find, json.RawMessage(`{"error":"E217"}`)
	require.Contains(t, call("pending"), "No matching")
	now = now.Add(24 * time.Hour)
	memoryDo(t, s, "POST", path+":approve", `{"revision":2}`, 200)
	found, _ := memoryFound("E217", "reviewed")
	require.JSONEq(t, found, call("found"))
	b.Tool, b.Input = memorytools.Propose, json.RawMessage(`{"problem":"E101","fix":"other"}`)
	call("discard")
	memoryDo(t, s, "POST", "/"+memoryList(t, s)[1].ID+":dismiss", `{"revision":1}`, 200)
	call("another")
	memoryDo(t, s, "POST", "/"+memoryList(t, s)[1].ID+":approve", `{"revision":1}`, 200)
	originalExpiry := now.Add(memoryLifetime)
	now = now.Add(84 * 24 * time.Hour)
	memoryDo(t, s, "PATCH", path, `{"revision":3,"problem":"E217","fix":"updated"}`, 200)
	require.True(t, originalExpiry.Equal(memoryList(t, s)[0].ExpiresAt))
	b.Tool, b.Input = memorytools.Propose, json.RawMessage(`{"problem":"E217","fix":"updated"}`)
	require.Contains(t, call("already-approved"), "Already")
	require.Equal(t, "saved", memoryList(t, s)[0].Status)
	memoryDo(t, s, "POST", path+":renew", `{"revision":4}`, 200)
	memorySwitch(t, s, false)
	now = originalExpiry
	s.pruneMemory()
	require.Zero(t, testSQLCount(t, s.storage.sql, `SELECT count(*) FROM memory_note WHERE problem='E101'`))
	require.Zero(t, testSQLCount(t, s.storage.sql, `SELECT count(*) FROM memory_fts WHERE memory_fts MATCH 'E101'`))
	memorySwitch(t, s, true)
	require.Len(t, memoryList(t, s), 1)
	require.Equal(t, n.ID, memoryList(t, s)[0].ID)
	memoryDo(t, s, "DELETE", path, `{"revision":5}`, 200)
	now = now.Add(memoryLifetime)
	memorySwitch(t, s, false)
	s.pruneMemory()
	for _, table := range []string{"memory_note", "memory_fts", "memory_pending", "memory_retrieval"} {
		require.Zero(t, testSQLCount(t, s.storage.sql, `SELECT count(*) FROM `+table), table)
	}
}

func TestMemorySQLiteLifecycle(t *testing.T) {
	clearForwardEnv(t)
	t.Setenv(labsKey, "")
	storage := newSQLiteStorage(t)
	dir := storage.Dir()
	require.NoError(t, storage.sql.writeGenerations([]generationRecord{
		sqlStoreRecord("existing", "gen", `{"conversation_id":"existing","id":"gen"}`),
	}))
	require.NoError(t, storage.Close())
	open := func() *Server {
		store, err := OpenStorage(dir, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		s := NewServer(store, nil, configPathFor(dir))
		t.Cleanup(s.Close)
		return s
	}
	s := open()
	memorySwitch(t, s, true)
	resp := doReq(t, s, "PATCH", "/api/v1/config", `{"memoryAutoApprove":true}`)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, 200, resp.StatusCode)
	b := memorytools.Binding{Host: "claude-code", Session: "source", Call: "fail", Directory: dir, Tool: memorytools.Propose,
		Input: json.RawMessage(`{"problem":"E217", "fix":"avoid E999"}`)}
	store := s.storage.sql
	_, err := store.db.Exec(`CREATE TRIGGER reject_evidence BEFORE INSERT ON memory_pending BEGIN SELECT RAISE(ABORT,'test'); END`)
	require.NoError(t, err)
	memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 503)
	require.Zero(t, testSQLCount(t, store, `SELECT count(*) FROM memory_note`))
	require.Zero(t, testSQLCount(t, store, `SELECT count(*) FROM memory_fts WHERE memory_fts MATCH 'E217'`))
	_, err = store.db.Exec(`DROP TRIGGER reject_evidence`)
	require.NoError(t, err)
	b.Call = "save"
	memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200)
	n := memoryList(t, s)[0]
	memoryDo(t, s, "PATCH", "/"+n.ID, `{"revision":1,"problem":"E303","fix":"avoid E999"}`, 200)
	s.Close()
	require.NoError(t, s.storage.Close())
	s = open()
	store = s.storage.sql
	require.Equal(t, 1, testSQLCount(t, store, `SELECT count(*) FROM generation WHERE conv_id='existing'`))
	require.Zero(t, testSQLCount(t, store, `SELECT count(*) FROM memory_fts WHERE memory_fts MATCH 'E217 OR E999'`))
	require.Equal(t, 1, testSQLCount(t, store, `SELECT count(*) FROM memory_fts WHERE memory_fts MATCH 'E303'`))
	memoryDo(t, s, "POST", ":bind", b, 400)
	find := func() string {
		return memoryDo(t, s, "POST", ":find", map[string]string{"directory": dir, "error": "E303"}, 200)
	}
	require.Contains(t, find(), n.ID)
	s.now = func() time.Time { return n.ExpiresAt }
	require.NotContains(t, find(), n.ID)
	memoryDo(t, s, "POST", "/"+n.ID+":renew", `{"revision":2}`, 409)
	s.pruneMemory()
	require.Zero(t, testSQLCount(t, store, `SELECT count(*) FROM memory_pending`))
	require.Zero(t, testSQLCount(t, store, `SELECT count(*) FROM memory_fts WHERE memory_fts MATCH 'E303'`))
}

func TestMemoryAutoApprove(t *testing.T) {
	s, base := newMemoryServer(t)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	memorySwitch(t, s, true)
	dir := filepath.Join(base, "billing")
	child := filepath.Join(dir, "api")
	require.NoError(t, os.MkdirAll(child, 0700))
	setAuto := func(enabled bool) {
		t.Helper()
		resp := doReq(t, s, "PATCH", "/api/v1/config", fmt.Sprintf(`{"memoryAutoApprove":%t}`, enabled))
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	propose := func(id, problem string) string {
		t.Helper()
		b := memorytools.Binding{Host: "claude-code", Session: "one", Call: id, Directory: dir, Tool: memorytools.Propose,
			Input: json.RawMessage(fmt.Sprintf(`{"problem":%q,"fix":"regenerate"}`, problem))}
		return memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200)
	}
	require.Contains(t, propose("before", "E217"), "pending review")
	pending := memoryList(t, s)[0]
	setAuto(true)
	require.Contains(t, propose("duplicate", "E217"), "Already recorded")
	require.Equal(t, []memoryNote{pending}, memoryList(t, s))
	require.Contains(t, propose("during", "E101"), "approved automatically")
	setAuto(false)
	require.Contains(t, propose("after", "E303"), "pending review")
	notes := memoryList(t, s)
	require.Len(t, notes, 3)
	n := notes[1]
	require.Equal(t, "agent_proposal", n.Kind)
	require.Equal(t, "saved", n.Status)
	require.True(t, n.AutoApproved)
	require.True(t, n.ApprovedAt.Equal(now))
	require.True(t, n.ExpiresAt.Equal(now.Add(memoryLifetime)))
	require.Equal(t, "during", n.Source.Call)
	for _, tc := range []struct{ id, cwd, problem, want string }{
		{"old", dir, "E217", ""},
		{"same", dir, "E101", "regenerate"},
		{"below", child, "E101", "regenerate"},
		{"outside", base, "E101", ""},
		{"new", dir, "E303", ""},
	} {
		b := memorytools.Binding{Host: "codex", Session: "two", Turn: "turn", Call: tc.id, Directory: tc.cwd, Tool: memorytools.Find,
			Input: json.RawMessage(fmt.Sprintf(`{"error":%q}`, tc.problem))}
		want := `{"text":"No matching fix."}`
		if tc.want != "" {
			want, _ = memoryFound(tc.problem, tc.want)
		}
		require.JSONEq(t, want, memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200), tc.id)
	}
}

func TestMemoryBinding(t *testing.T) {
	s, dir := newMemoryServer(t)
	memorySwitch(t, s, true)
	b := memorytools.Binding{Host: "codex", Session: "one", Call: "a", Turn: "turn", Directory: dir, Tool: memorytools.Propose, Input: json.RawMessage(`{"problem":"E217","fix":"draft"}`)}
	req := memoryBind(t, s, b)
	memoryDo(t, s, "POST", ":bind", b, 400)
	memoryDo(t, s, "POST", ":call", req, 400)
	b.Call = "b"
	req = memoryBind(t, s, b)
	req.Turn = "different"
	memoryDo(t, s, "POST", ":call", req, 400)
	req.Turn = b.Turn
	memorySwitch(t, s, false)
	memoryDo(t, s, "POST", ":call", req, 503)
	memoryDo(t, s, "POST", ":bind", b, 503)
	memorySwitch(t, s, true)
	memoryDo(t, s, "POST", ":call", req, 400)
	b.Call = "c"
	req = memoryBind(t, s, b)
	req.Input["fix"] = "different"
	memoryDo(t, s, "POST", ":call", req, 400)
	require.Empty(t, memoryList(t, s))
	b.Call = "transformed"
	original := map[string]string{"problem": "E217", "fix": "original"}
	b.OriginalDigest = memorytools.InputDigest(original)
	req = memoryBind(t, s, b)
	memoryDo(t, s, "POST", ":call", req, 400)
	b.Call = "d"
	req = memoryBind(t, s, b)
	req.Input = original
	memoryDo(t, s, "POST", ":call", req, 200)
	require.Equal(t, "draft", memoryList(t, s)[0].Fix)
	memoryDo(t, s, "POST", ":call", req, 400)
	b.Session = ""
	memoryDo(t, s, "POST", ":bind", b, 400)
	require.Len(t, memoryList(t, s), 1)
}

func TestMemorySourceAndEvidence(t *testing.T) {
	s, base := newMemoryServer(t)
	memorySwitch(t, s, true)
	dir := filepath.Join(base, "billing")
	child := filepath.Join(dir, "api")
	require.NoError(t, os.MkdirAll(child, 0700))
	export := func(generations string) {
		resp := doReq(t, s, "POST", "/api/v1/generations:export", `{"generations":[`+generations+`]}`)
		defer resp.Body.Close()
		require.Equal(t, 200, resp.StatusCode)
	}
	export(fmt.Sprintf(`{"conversation_id":"one","id":"first","tags":{"cwd":%q}},
		{"conversation_id":"one","agent_name":"claude-code","id":"source","tags":{"cwd":%q},"output":[{"parts":[{"tool_call":{"id":"a","name":"Bash"}}]}]},
		{"conversation_id":"one","id":"next","input":[{"parts":[{"tool_result":{"tool_call_id":"a","content":"do not copy this result"}}]}]}`, base, dir))
	scope := `{"conversation_id":"one","generation_id":"source","tool_call_id":"a"}`
	realDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"directory":%q,"worktrees":false}`, realDir), memoryDo(t, s, "POST", ":scope", scope, 200))
	save := fmt.Sprintf(`{"conversation_id":"one","generation_id":"source","tool_call_id":"a","problem":"E217","fix":"reviewed","directory":%q}`, realDir)
	require.NoError(t, os.Rename(dir, dir+"-old"))
	require.NoError(t, os.Symlink(base, dir))
	memoryDo(t, s, "POST", "", save, 409)
	require.Empty(t, memoryList(t, s))
	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.Rename(dir+"-old", dir))
	export(fmt.Sprintf(`{"conversation_id":"one","agent_name":"claude-code","id":"copy","metadata":{"agento11y.import.backfill":true},"tags":{"cwd":%q},"output":[{"parts":[{"tool_call":{"id":"a","name":"Bash"}}]}]}`, base))
	memoryDo(t, s, "POST", "", save, 200)
	memoryDo(t, s, "POST", ":scope", strings.Replace(scope, "source", "copy", 1), 400)
	export(`{"conversation_id":"one","agent_name":"claude-code","id":"copy-result","metadata":{"agento11y.import.backfill":true},"input":[{"parts":[{"tool_result":{"tool_call_id":"a","content":"imported"}}]}]}`)
	memoryDo(t, s, "POST", ":scope", strings.Replace(scope, "source", "copy", 1), 200)
	export(`{"conversation_id":"one","agent_name":"claude-code","id":"collision","output":[{"parts":[{"tool_call":{"id":"a","name":"Bash"}}]}]}`)
	memoryDo(t, s, "POST", "", save, 400)
	require.NotContains(t, memoryDo(t, s, "GET", "", "", 200), "do not copy")
	b := memorytools.Binding{Host: "codex", Session: "conversation", Turn: "turn", Call: "lookup", Directory: base, Tool: memorytools.Find, Input: json.RawMessage(`{"error":"E217"}`)}
	find := func() string { return memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200) }
	require.Contains(t, find(), "No matching")
	b.Directory, b.Call = child, "hit"
	found, delivered := memoryFound("E217", "reviewed")
	require.JSONEq(t, found, find())
	require.Contains(t, memoryDo(t, s, "POST", ":find", map[string]string{"directory": child, "error": "E217"}, 200), "reviewed")
	require.Empty(t, memoryList(t, s)[0].Retrievals)
	span := generationSpanTestSpan()
	span.Attributes = append(span.Attributes, generationSpanTestAttr("gen_ai.agent.name", "codex"),
		generationSpanTestAttr("gen_ai.output.messages", `[{"role":"assistant","parts":[{"type":"tool_call","id":"hit","name":"mcp__agento11y__memory_find"}]}]`),
		generationSpanTestAttr("gen_ai.input.messages", `[{"role":"tool","parts":[{"type":"tool_call_response","id":"hit","response":`+delivered+`}]}]`))
	body, err := proto.Marshal(generationSpanTestRequest(span))
	require.NoError(t, err)
	for range 2 {
		resp := postBytes(t, s, otlpTracesPath, "application/x-protobuf", body)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, 200, resp.StatusCode)
	}
	n := memoryList(t, s)[0]
	require.Equal(t, "source", n.Source.Generation)
	require.Len(t, n.Retrievals, 1)
	require.Equal(t, "original", n.Retrievals[0].Generation)
	b.Host, b.Turn, b.Session = "claude-code", "", "second"
	require.JSONEq(t, found, find())
	export(`{"id":"g","conversation_id":"second","agent_name":"claude-code","output":[{"parts":[{"tool_call":{"id":"hit","name":"mcp__agento11y__memory_find"}}]}]}`)
	s.Close()
	s = NewServer(s.storage, nil, s.configPath)
	defer s.Close()
	s.now = func() time.Time { return time.Now().UTC().Add(23 * time.Hour) }
	for _, tr := range []string{`"content":"reviewed","tool_call_id":"hit"`, `"name":"mcp__agento11y__memory_find","content":` + delivered, `"tool_call_id":"hit","content":` + delivered + `,"is_error":true`, `"tool_call_id":"hit","content":""`} {
		export(`{"id":"result","conversation_id":"second","agent_name":"claude-code","input":[{"parts":[{"tool_result":{` + tr + `}}]}]}`)
		require.Len(t, memoryList(t, s)[0].Retrievals, 1)
	}
	for range 2 {
		export(`{"id":"result","conversation_id":"second","agent_name":"claude-code","input":[{"parts":[{"tool_result":{"tool_call_id":"hit","content":` + delivered + `}}]}]}`)
	}
	n = memoryList(t, s)[0]
	require.Len(t, n.Retrievals, 2)
	require.Equal(t, "second", n.Retrievals[1].Conversation)
	require.Equal(t, "g", n.Retrievals[1].Generation)
}

func TestMemoryPiScope(t *testing.T) {
	s, dir := newMemoryServer(t)
	memorySwitch(t, s, true)
	realDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	for _, imported := range []bool{false, true} {
		id := fmt.Sprintf("pi-%t", imported)
		body := fmt.Sprintf(`{"generations":[
			{"id":%q,"conversation_id":"one","agent_name":"custom/pi","tags":{"cwd":%q},"metadata":{"agento11y.import.backfill":%t},
			 "output":[{"parts":[{"tool_call":{"id":"a","name":"bash"}},{"tool_call":{"id":"b","name":"bash"}}]},
			           {"parts":[{"tool_result":{"tool_call_id":"a","content":"failed","is_error":true}}]}]},
			{"id":%q,"conversation_id":"one","metadata":{"agento11y.import.backfill":%t},
			 "output":[{"parts":[{"tool_result":{"tool_call_id":"b","content":"elsewhere"}}]}]}
		]}`, id, dir, imported, id+"-other", imported)
		resp := doReq(t, s, "POST", "/api/v1/generations:export", body)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, 200, resp.StatusCode)
		scope := memoryOriginRequest{Conversation: "one", Generation: id, Call: "b"}
		memoryDo(t, s, "POST", ":scope", scope, 400)
		scope.Call = "a"
		require.JSONEq(t, fmt.Sprintf(`{"directory":%q,"worktrees":false}`, realDir), memoryDo(t, s, "POST", ":scope", scope, 200))
		save := map[string]string{"conversation_id": "one", "generation_id": id, "tool_call_id": "a",
			"directory": realDir, "content": id + " uses SQLite for local sessions"}
		save["scope_key"] = "different project"
		memoryDo(t, s, "POST", "", save, 409)
		delete(save, "scope_key")
		memoryDo(t, s, "POST", "", save, 200)
	}
	require.Len(t, memoryList(t, s), 2)
}

func TestMemoryPiEvidence(t *testing.T) {
	s, dir := newMemoryServer(t)
	memorySwitch(t, s, true)
	b := memorytools.Binding{Host: "pi", Agent: "custom/pi", Session: "one", Directory: dir, Call: "proposal",
		Tool: memorytools.Propose, Input: json.RawMessage(`{"problem":"E217","fix":"reviewed"}`)}
	req := memoryBind(t, s, b)
	memoryDo(t, s, "POST", ":call", req, 200)
	memoryDo(t, s, "POST", ":call", req, 400)
	memoryDo(t, s, "POST", "/"+memoryList(t, s)[0].ID+":approve", `{"revision":1}`, 200)
	b.Tool, b.Call, b.Input = memorytools.Find, "find", json.RawMessage(`{"error":"E217"}`)
	found, delivered := memoryFound("E217", "reviewed")
	require.JSONEq(t, found, memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200))
	const calls = `{"parts":[{"tool_call":{"id":"proposal","name":"agento11y_memory_propose"}},{"tool_call":{"id":"find","name":"agento11y_memory_find"}}]}`
	result := `{"parts":[{"tool_result":{"tool_call_id":"find","name":"agento11y_memory_find","content_json":"","content":` + delivered + `}}]}`
	export := func(session, agent, metadata, output, input string) memoryNote {
		t.Helper()
		body := fmt.Sprintf(`{"generations":[{"id":"actual","conversation_id":%q,"agent_name":%q,"metadata":%s,"output":[%s],"input":[%s]}]}`, session, agent, metadata, output, input)
		resp := doReq(t, s, "POST", "/api/v1/generations:export", body)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, 200, resp.StatusCode)
		return memoryList(t, s)[0]
	}
	both := calls + "," + result
	for _, n := range []memoryNote{
		export("other", b.Agent, `{}`, both, ""),
		export(b.Session, b.Agent+"/child", `{}`, both, ""),
		export(b.Session, b.Agent, `{"agento11y.import.backfill":true}`, both, ""),
	} {
		require.Empty(t, n.Source.Generation)
		require.Empty(t, n.Retrievals)
	}
	require.Empty(t, export(b.Session, b.Agent, `{}`, calls, result).Retrievals)
	require.Empty(t, export(b.Session, b.Agent, `{}`, result, "").Retrievals)
	for _, bad := range []string{
		strings.Replace(result, `"find"`, `"other"`, 1),
		strings.Replace(result, `"content"`, `"is_error":true,"content"`, 1),
		strings.Replace(result, "reviewed", "changed", 1),
		strings.Replace(result, `"content_json":""`, `"content_json":{}`, 1),
		strings.Replace(result, "agento11y_memory_find", "memory_find", 1),
		result + "," + result,
	} {
		require.Empty(t, export(b.Session, b.Agent, `{}`, calls+","+bad, "").Retrievals)
	}
	n := export(b.Session, b.Agent, `{}`, both, "")
	require.Len(t, n.Retrievals, 1)
	for _, ref := range []memorySource{n.Source, n.Retrievals[0]} {
		require.Equal(t, b.Session, ref.Conversation)
		require.Equal(t, "actual", ref.Generation)
		require.Equal(t, b.Agent, ref.Agent)
	}
}

func TestMemoryRejectsAmbiguousCalls(t *testing.T) {
	const piCall = `{"tool_call":{"id":"find","name":"agento11y_memory_find"}}`
	const mcpCall = `{"tool_call":{"id":"find","name":"mcp__agento11y__memory_find"}}`
	for _, tc := range []struct{ host, calls string }{
		{"pi", piCall + "," + piCall},
		{"pi", mcpCall},
		{"claude-code", piCall},
		{"codex", piCall},
	} {
		e := memoryEvidence{Host: tc.host, Agent: "custom", Session: "one", Call: "find", Tool: memorytools.Find}
		var g storedGeneration
		require.NoError(t, json.Unmarshal([]byte(`{"id":"g","conversation_id":"one","agent_name":"custom","output":[{"parts":[`+tc.calls+`]}]}`), &g))
		_, discard := e.observe(g)
		require.True(t, discard, "%s: %s", tc.host, tc.calls)
	}
}

func TestMemoryExportIdentity(t *testing.T) {
	for _, tc := range []struct{ host, turn, session, conversation, agent, exported, metadata string }{
		{"claude-code", "", "one", "one", "custom/claude", "custom/claude", `{}`},
		{"codex", "turn", "one", "one", "custom", "custom", `{}`},
		{"codex", "turn", "child", "parent", "custom", "custom/subagent", `{"codex.child_session_id":"child"}`},
	} {
		t.Run(tc.exported, func(t *testing.T) {
			s, dir := newMemoryServer(t)
			memorySwitch(t, s, true)
			b := memorytools.Binding{Host: tc.host, Agent: tc.agent, Turn: tc.turn, Session: tc.session, Call: "proposal", Directory: dir, Tool: memorytools.Propose, Input: json.RawMessage(`{"problem":"E217","fix":"text"}`)}
			memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200)
			memoryDo(t, s, "POST", "/"+memoryList(t, s)[0].ID+":approve", `{"revision":1}`, 200)
			b.Tool, b.Call, b.Input = memorytools.Find, "find", json.RawMessage(`{"error":"E217"}`)
			found, delivered := memoryFound("E217", "text")
			require.JSONEq(t, found, memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200))
			b.Call = "unused"
			unused := memoryBind(t, s, b)
			s.Close()
			s = NewServer(s.storage, nil, s.configPath)
			defer s.Close()
			memoryDo(t, s, "POST", ":call", unused, 400)
			s.now = func() time.Time { return time.Now().UTC().Add(25 * time.Hour) }
			export := func(agent, metadata, result string) memoryNote {
				body := fmt.Sprintf(`{"generations":[{"id":"actual","conversation_id":%q,"agent_name":%q,"metadata":%s,"output":[{"parts":[{"tool_call":{"id":"proposal","name":"mcp__agento11y__memory_propose"}},{"tool_call":{"id":"find","name":"mcp__agento11y__memory_find"}}]}],"input":[{"parts":[{"tool_result":{"tool_call_id":"find","content_json":%s}}]}]}]}`, tc.conversation, agent, metadata, result)
				resp := doReq(t, s, "POST", "/api/v1/generations:export", body)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, 200, resp.StatusCode)
				return memoryList(t, s)[0]
			}
			good := `{"content":[{"type":"text","text":` + delivered + `}]}`
			require.Empty(t, export("wrong", tc.metadata, good).Retrievals)
			require.Empty(t, export(tc.exported, `{"codex.child_session_id":"other"}`, good).Retrievals)
			require.Empty(t, export(tc.exported, `{"agento11y.import.backfill":true}`, good).Retrievals)
			for _, bad := range []string{`{"content":[{"type":"text","text":""}]}`, `{"other":"text"}`, `{"content":[{"type":"text","text":"not text"}]}`, `{"isError":true,"content":[{"type":"text","text":` + delivered + `}]}`} {
				require.Empty(t, export(tc.exported, tc.metadata, bad).Retrievals)
			}
			n := export(tc.exported, tc.metadata, good)
			require.Len(t, n.Retrievals, 1)
			for _, ref := range []memorySource{n.Source, n.Retrievals[0]} {
				require.Equal(t, tc.conversation, ref.Conversation)
				require.Equal(t, "actual", ref.Generation)
				require.Equal(t, tc.exported, ref.Agent)
			}
		})
	}
}

func TestMemoryRetrievalKeepsRetrievedVersion(t *testing.T) {
	for _, tc := range []struct {
		name, before, after string
		earlier             bool
	}{
		{name: "unchanged"},
		{name: "same text saved again", before: "reseal"},
		{name: "edited before export", before: "reseal E888", earlier: true},
		{name: "edited after export", after: "reseal E888", earlier: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := newMemoryServer(t)
			memorySwitch(t, s, true)
			b := memorytools.Binding{Host: "claude-code", Session: "writer", Call: "propose", Directory: dir,
				Tool: memorytools.Propose, Input: json.RawMessage(`{"problem":"E777","fix":"reseal"}`)}
			memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200)
			id := "/" + memoryList(t, s)[0].ID
			memoryDo(t, s, "POST", id+":approve", `{"revision":1}`, 200)
			edit := func(fix string) {
				if fix != "" {
					body := fmt.Sprintf(`{"revision":%d,"problem":"E777","fix":%q}`, memoryList(t, s)[0].Revision, fix)
					memoryDo(t, s, "PATCH", id, body, 200)
				}
			}
			b.Session, b.Call, b.Tool, b.Input = "reader", "find", memorytools.Find, json.RawMessage(`{"error":"E777"}`)
			found, delivered := memoryFound("E777", "reseal")
			require.JSONEq(t, found, memoryDo(t, s, "POST", ":call", memoryBind(t, s, b), 200))
			edit(tc.before)
			resp := doReq(t, s, "POST", "/api/v1/generations:export", `{"generations":[{"id":"g","conversation_id":"reader","agent_name":"claude-code",`+
				`"output":[{"parts":[{"tool_call":{"id":"find","name":"mcp__agento11y__memory_find"}}]}],`+
				`"input":[{"parts":[{"tool_result":{"tool_call_id":"find","content":`+delivered+`}}]}]}]}`)
			require.NoError(t, resp.Body.Close())
			edit(tc.after)
			retrievals := memoryList(t, s)[0].Retrievals
			require.Len(t, retrievals, 1)
			require.Equal(t, tc.earlier, retrievals[0].Earlier)
		})
	}
}

func TestMemoryPrivacy(t *testing.T) {
	var hits atomic.Int32
	cloud := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer cloud.Close()
	s, dir := newForwardingTestServer(t, cloud, map[string]string{"AGENTO11Y_LOCAL_FORWARD": "true", "AGENTO11Y_ENDPOINT": cloud.URL, "AGENTO11Y_AUTH_TENANT_ID": "t", "AGENTO11Y_AUTH_TOKEN": "k", labsKey: "true", memoryConfigKey: "true", memoryAutoApproveKey: "true"})
	require.NoError(t, s.storage.openSQL(nil))
	t.Cleanup(func() { _ = s.storage.Close() })
	s.pruneMemory()
	for _, secret := range []string{"person@example.com", "ghp_" + strings.Repeat("a", 36)} {
		got := memoryDo(t, s, "POST", "", map[string]string{"problem": "E217", "fix": secret}, 400)
		require.Contains(t, got, "remove secrets")
		require.NotContains(t, got, secret)
		b := memorytools.Binding{Host: "codex", Session: "one", Turn: "turn", Call: "sensitive", Directory: dir, Tool: memorytools.Propose,
			Input: json.RawMessage(fmt.Sprintf(`{"problem":"E217","fix":%q}`, secret))}
		require.Contains(t, memoryDo(t, s, "POST", ":bind", b, 400), "remove secrets")
		// A viewer lookup is not stored, so ordinary command output can contain these.
		memoryDo(t, s, "POST", ":find", map[string]string{"directory": dir, "error": "E217 " + secret}, 200)
	}
	escaped, err := json.Marshal(map[string]string{"problem": strings.Repeat("<", 8192), "fix": strings.Repeat("<", 8192)})
	require.NoError(t, err)
	memoryDo(t, s, "POST", ":bind", memorytools.Binding{Host: "codex", Session: "one", Turn: "turn", Call: "escaped",
		Directory: dir, Tool: memorytools.Propose, Input: escaped}, 200)
	oversized := `{"problem":"E217","fix":"` + strings.Repeat("a", memoryBodyLimit) + `"}`
	for _, body := range []string{`{"status":"saved"}`, `{} {}`, `null`, oversized} {
		memoryDo(t, s, "POST", "", body, 400)
	}
	require.NoFileExists(t, filepath.Join(dir, "memory.json"))
	require.Empty(t, memoryList(t, s))
	require.Zero(t, testSQLCount(t, s.storage.sql, `SELECT count(*) FROM memory_pending`))
	require.NoError(t, s.storage.Close())
	memoryDo(t, s, "GET", "", "", 503)
	s.forward.wait()
	require.Zero(t, hits.Load())
}
