package memorytools

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidReceiver(t *testing.T) {
	for _, endpoint := range []string{"http://127.0.0.1:4318", "http://[::1]:4318"} {
		assert.True(t, ValidReceiver(endpoint), endpoint)
	}
	for _, endpoint := range []string{
		"", "http://192.0.2.1:4318", "http://[2001:db8::1]:4318", "http://localhost:4318",
		"https://127.0.0.1:4318", "http://127.0.0.1", "http://127.0.0.1:0",
		"http://user@127.0.0.1:4318", "http://127.0.0.1:4318/path", "http://127.0.0.1:4318?q=x",
	} {
		assert.False(t, ValidReceiver(endpoint), endpoint)
	}
}

func TestCallDoesNotFollowRedirect(t *testing.T) {
	var hits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/api/v1/memories:call" {
			t.Errorf("unexpected request to %s", r.URL.Path)
			return
		}
		// A 307 would replay the note and identity at the new location.
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer receiver.Close()

	text, ok := Call(t.Context(), receiver.URL, Save, json.RawMessage(`{"content":"use tabs","_agento11y":"bound"}`), nil)
	require.False(t, ok)
	require.Equal(t, failUnavailable, text)
	require.EqualValues(t, 1, hits.Load())
}

func TestBindAndCallClaudeTools(t *testing.T) {
	for _, tc := range []struct {
		tool, input string
	}{
		{Search, `{"query":"release process"}`},
		{Save, `{"content":"Release day: Wednesday.\nUse the staging branch."}`},
		// An older MCP process can still call the receiver after a binary update.
		{Find, `{"error":"E1"}`},
		{Propose, `{"problem":"E1","fix":"regenerate"}`},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			var input map[string]string
			require.NoError(t, json.Unmarshal([]byte(tc.input), &input))
			require.True(t, ValidFields(tc.tool, input))
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/memories:bind":
					var b Binding
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&b))
					assert.Equal(t, tc.tool, b.Tool)
					assert.JSONEq(t, tc.input, string(b.Input))
					_, _ = io.WriteString(w, `{"id":"bound"}`)
				case "/api/v1/memories:call":
					var call Request
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&call))
					assert.Equal(t, Request{ID: "bound", Tool: tc.tool, Input: input}, call)
					_, _ = io.WriteString(w, `{"text":"result"}`)
				default:
					t.Errorf("unexpected request to %s", r.URL.Path)
				}
			}))
			defer receiver.Close()
			t.Setenv(ReceiverEnv, receiver.URL)
			b := searchBinding(t)
			b.Tool, b.Input = Prefix+tc.tool, json.RawMessage(tc.input)
			var out bytes.Buffer
			require.Equal(t, Bound, Bind(t.Context(), &out, b, nil))
			require.NotContains(t, out.String(), "permissionDecision")
			var hook struct {
				HookSpecificOutput struct{ UpdatedInput json.RawMessage }
			}
			require.NoError(t, json.Unmarshal(out.Bytes(), &hook))
			text, ok := Call(t.Context(), receiver.URL, tc.tool, hook.HookSpecificOutput.UpdatedInput, nil)
			require.True(t, ok)
			require.Equal(t, "result", text)
		})
	}
}

func TestBindPreservesPermissionsAndTransformedInput(t *testing.T) {
	const original = `{"problem":" private ","fix":"regenerate"}`
	const transformed = `{"problem":"redacted","fix":"regenerate"}`
	for _, tc := range []struct {
		name, host, turn, transform, wantInput, wantUpdated string
	}{
		{"Claude", "claude-code", "", "", original, `{"problem":" private ","fix":"regenerate","_agento11y":"bound"}`},
		{"Claude transformed", "claude-code", "", transformed, transformed, `{"problem":"redacted","fix":"regenerate","_agento11y":"bound"}`},
		{"Codex", "codex", "turn", "", original, ""},
		{"Codex transformed", "codex", "turn", transformed, transformed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := Binding{
				Host: tc.host, Session: "session", Call: "call", Turn: tc.turn,
				Directory: t.TempDir(), Tool: Prefix + Propose, Input: json.RawMessage(original),
			}
			var binds atomic.Int32
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				binds.Add(1)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/memories:bind", r.URL.Path)
				var got Binding
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
				want := b
				want.Tool, want.Input = Propose, json.RawMessage(tc.wantInput)
				if tc.host == "codex" {
					const sorted = `{"fix":"regenerate","problem":" private "}`
					want.OriginalDigest = fmt.Sprintf("%x", sha256.Sum256([]byte(sorted)))
				}
				assert.Equal(t, want, got)
				_, _ = io.WriteString(w, `{"id":"bound"}`)
			}))
			defer receiver.Close()
			t.Setenv(ReceiverEnv, receiver.URL)

			var out bytes.Buffer
			require.Equal(t, Bound, Bind(t.Context(), &out, b, json.RawMessage(tc.transform)))
			require.EqualValues(t, 1, binds.Load())
			if tc.wantUpdated == "" {
				require.Empty(t, out.String())
				return
			}
			// Check the whole envelope: even an explicit allow bypasses host permissions.
			require.JSONEq(t, `{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":`+tc.wantUpdated+`}}`, out.String())
		})
	}
}

func searchBinding(t *testing.T) Binding {
	t.Helper()
	return Binding{
		Host: "claude-code", Session: "session", Call: "call", Directory: t.TempDir(),
		Tool: Prefix + Search, Input: json.RawMessage(`{"query":"release date"}`),
	}
}

func TestBindDistinguishesUnrelatedToolsFromUnavailableMemory(t *testing.T) {
	b := searchBinding(t)
	var out bytes.Buffer
	transform := json.RawMessage(`{"query":"redacted"}`)
	// Without a registration, another agento11y server owns the name.
	for _, endpoint := range []string{"", "https://example.com"} {
		t.Setenv(ReceiverEnv, endpoint)
		require.Equal(t, NotMemory, Bind(t.Context(), &out, b, transform), endpoint)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	t.Setenv(ReceiverEnv, closed.URL)
	require.Equal(t, BindFailed, Bind(t.Context(), &out, b, transform))
	for _, tool := range []string{"Bash", Prefix + "other", "mcp__other__" + Search, Prefix + "memory_update", Prefix + "memory_delete"} {
		b.Tool = tool
		require.Equal(t, NotMemory, Bind(t.Context(), &out, b, transform))
	}
	b.Host, b.Tool = "pi", Prefix+Search
	require.Equal(t, NotMemory, Bind(t.Context(), &out, b, transform))
	require.Empty(t, out.String())
}

func TestPiBinding(t *testing.T) {
	b := searchBinding(t)
	b.Host = "pi"
	b.Tool = Search
	require.True(t, b.Valid())
	b.Turn = "turn"
	require.False(t, b.Valid())
}

func TestBindRejectsInvalidBinding(t *testing.T) {
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid binding reached %s", r.URL.Path)
	}))
	defer receiver.Close()
	t.Setenv(ReceiverEnv, receiver.URL)
	valid := searchBinding(t)
	for _, tc := range []struct {
		name   string
		change func(*Binding)
	}{
		{"unknown host", func(b *Binding) { b.Host = "other" }},
		{"missing session", func(b *Binding) { b.Session = "" }},
		{"blank call", func(b *Binding) { b.Call = " " }},
		{"Codex missing turn", func(b *Binding) { b.Host = "codex" }},
		{"Claude with turn", func(b *Binding) { b.Turn = "turn" }},
		{"relative directory", func(b *Binding) { b.Directory = "project" }},
		{"model supplied ID", func(b *Binding) { b.Input = json.RawMessage(`{"query":"E1","_agento11y":"forged"}`) }},
		{"model supplied directory", func(b *Binding) { b.Input = json.RawMessage(`{"query":"E1","directory":"other"}`) }},
		{"blank query", func(b *Binding) { b.Input = json.RawMessage(`{"query":" \t "}`) }},
		{"legacy field", func(b *Binding) { b.Input = json.RawMessage(`{"error":"E1"}`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := valid
			tc.change(&b)
			var out bytes.Buffer
			require.Equal(t, BindFailed, Bind(t.Context(), &out, b, nil))
			require.Equal(t, BindFailed, Bind(t.Context(), &out, b, valid.Input))
			require.Empty(t, out.String())
		})
	}
	valid.Host, valid.Turn = "codex", "turn"
	for _, transform := range []string{`{}`, `{"query":1}`, `{"query":" "}`, `{"content":"redacted"}`, `{"query":"redacted","scope":"global"}`} {
		var out bytes.Buffer
		require.Equal(t, BindFailed, Bind(t.Context(), &out, valid, json.RawMessage(transform)))
		require.Empty(t, out.String())
	}
}

func TestBindRequiresReceiverID(t *testing.T) {
	b := searchBinding(t)
	for _, response := range []string{`{}`, `{"id":""}`, `{"id":42}`} {
		t.Run(response, func(t *testing.T) {
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, response)
			}))
			defer receiver.Close()
			t.Setenv(ReceiverEnv, receiver.URL)
			var out bytes.Buffer
			require.Equal(t, BindFailed, Bind(t.Context(), &out, b, nil))
			require.Empty(t, out.String())
		})
	}
}

func TestCallRejectsInvalidIdentityAndInput(t *testing.T) {
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid call reached %s", r.URL.Path)
	}))
	defer receiver.Close()
	const search = `{"query":"fixtures"}`
	const claude = `{"query":"fixtures","_agento11y":"bound"}`
	turn := map[string]any{"thread_id": "thread", "turn_id": "turn"}
	codex := func(call, metadata any) map[string]any {
		return map[string]any{"callId": call, "x-codex-turn-metadata": metadata}
	}
	for _, tc := range []struct {
		name, tool, args string
		meta             map[string]any
	}{
		{"no identity", Search, search, nil},
		{"empty ID", Search, `{"query":"E1","_agento11y":""}`, nil},
		{"non-string ID", Search, `{"query":"E1","_agento11y":42}`, nil},
		{"missing call cannot use Claude ID", Search, claude, map[string]any{"x-codex-turn-metadata": turn}},
		{"empty call", Search, search, codex("", turn)},
		{"non-string call cannot use Claude ID", Search, claude, codex(42, turn)},
		{"conflicting thread", Search, search, map[string]any{"callId": "call", "threadId": "other", "x-codex-turn-metadata": turn}},
		{"missing thread", Search, search, codex("call", map[string]any{"turn_id": "turn"})},
		{"missing turn", Search, search, codex("call", map[string]any{"thread_id": "thread"})},
		{"malformed metadata", Search, search, codex("call", "not an object")},
		{"non-string turn", Search, search, codex("call", map[string]any{"thread_id": "thread", "turn_id": 42})},
		{"no Claude fallback", Search, claude, map[string]any{"callId": "call"}},
		{"Codex with model ID", Search, claude, codex("call", turn)},
		{"model supplied session", Search, `{"query":"E1","session":"other","_agento11y":"bound"}`, nil},
		{"empty query", Search, `{"query":""}`, codex("call", turn)},
		{"missing content", Save, `{}`, codex("call", turn)},
		{"blank content", Save, `{"content":" \n "}`, codex("call", turn)},
		{"non-string content", Save, `{"content":42}`, codex("call", turn)},
		{"legacy fields", Save, `{"problem":"E1","fix":"retry"}`, codex("call", turn)},
		{"model supplied approval", Save, `{"content":"note","approve":"true"}`, codex("call", turn)},
		{"model supplied scope", Propose, `{"problem":"E1","fix":"retry","scope":"global"}`, codex("call", turn)},
		{"missing fix", Propose, `{"problem":"E1"}`, codex("call", turn)},
		{"new field on old tool", Find, search, codex("call", turn)},
		{"unknown update", "memory_update", `{"content":"note"}`, codex("call", turn)},
		{"unknown tool", "memory_delete", claude, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, ok := Call(t.Context(), receiver.URL, tc.tool, json.RawMessage(tc.args), tc.meta)
			require.False(t, ok)
			require.Contains(t, []string{failInput, failUnverified}, text)
		})
	}
}

func TestCallExplainsFailures(t *testing.T) {
	codex := map[string]any{"callId": "call", "x-codex-turn-metadata": map[string]any{"thread_id": "thread", "turn_id": "turn"}}
	atLimit := strings.Repeat("é", MaxText/2)
	long := atLimit + "a"
	secret := "release schedule for person@example.com"
	// JSON escapes each < as six bytes.
	large := strings.Repeat("<", 6*MaxText)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for _, tc := range []struct {
		name, query string
		meta        map[string]any
		status      int
		reply, want string
		ok          bool
	}{
		// Claude Code calls without an ID when the hook refused to bind.
		{name: "long text without a binding", query: long, want: failLong},
		{name: "email without a binding", query: secret, want: failSensitive},
		{name: "unbound Claude Code call at byte limit", query: atLimit, want: failUnverified},
		// The receiver uses the guarded text even when Codex sends the original arguments.
		{name: "guarded original arguments", query: secret, meta: codex, status: 200, reply: `{"text":"No matching memory."}`, want: "No matching memory.", ok: true},
		{name: "large result", query: "release", meta: codex, status: 200, reply: `{"text":"` + strings.ReplaceAll(large, "<", `\u003c`) + `"}`, want: large, ok: true},
		{name: "receiver refuses a secret", query: "release", meta: codex, status: 400, reply: SensitiveError, want: failSensitive},
		{name: "receiver refuses long text", query: long, meta: codex, status: 400, reply: "invalid memory request", want: failLong},
		{name: "receiver has no binding", query: "release", meta: codex, status: 400, reply: "invalid memory request", want: failUnverified},
		{name: "receiver unavailable", query: "release", meta: codex, status: 503, reply: "memory unavailable", want: failUnavailable},
		{name: "receiver stopped", query: "release", meta: codex, want: failUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := closed.URL
			if tc.status != 0 {
				receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.reply)
				}))
				defer receiver.Close()
				endpoint = receiver.URL
			}
			args, err := json.Marshal(map[string]string{"query": tc.query})
			require.NoError(t, err)
			text, ok := Call(t.Context(), endpoint, Search, args, tc.meta)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, text)
		})
	}
}
