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
		// A 307 would replay the diagnostic and identity at the new location.
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer receiver.Close()

	text, ok := Call(t.Context(), receiver.URL, Find, json.RawMessage(`{"error":"E1","_agento11y":"bound"}`), nil)
	require.False(t, ok)
	require.Equal(t, failUnavailable, text)
	require.EqualValues(t, 1, hits.Load())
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

func findBinding(t *testing.T) Binding {
	t.Helper()
	return Binding{
		Host: "claude-code", Session: "session", Call: "call", Directory: t.TempDir(),
		Tool: Prefix + Find, Input: json.RawMessage(`{"error":"E1"}`),
	}
}

func TestBindDistinguishesUnrelatedToolsFromUnavailableMemory(t *testing.T) {
	b := findBinding(t)
	var out bytes.Buffer
	transform := json.RawMessage(`{"error":"redacted"}`)
	// Without a registration, another agento11y server owns the name.
	for _, endpoint := range []string{"", "https://example.com"} {
		t.Setenv(ReceiverEnv, endpoint)
		require.Equal(t, NotMemory, Bind(t.Context(), &out, b, transform), endpoint)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	t.Setenv(ReceiverEnv, closed.URL)
	require.Equal(t, BindFailed, Bind(t.Context(), &out, b, transform))
	for _, tool := range []string{"Bash", Prefix + "other", "mcp__other__" + Find} {
		b.Tool = tool
		require.Equal(t, NotMemory, Bind(t.Context(), &out, b, transform))
	}
	require.Empty(t, out.String())
}

func TestBindRejectsInvalidBinding(t *testing.T) {
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid binding reached %s", r.URL.Path)
	}))
	defer receiver.Close()
	t.Setenv(ReceiverEnv, receiver.URL)
	valid := findBinding(t)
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
		{"model supplied ID", func(b *Binding) { b.Input = json.RawMessage(`{"error":"E1","_agento11y":"forged"}`) }},
		{"model supplied directory", func(b *Binding) { b.Input = json.RawMessage(`{"error":"E1","directory":"other"}`) }},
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
	for _, transform := range []string{`{}`, `{"error":1}`, `{"error":"redacted","scope":"global"}`} {
		var out bytes.Buffer
		require.Equal(t, BindFailed, Bind(t.Context(), &out, valid, json.RawMessage(transform)))
		require.Empty(t, out.String())
	}
}

func TestBindRequiresReceiverID(t *testing.T) {
	b := findBinding(t)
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
	const find = `{"error":"E1"}`
	const claude = `{"error":"E1","_agento11y":"bound"}`
	turn := map[string]any{"thread_id": "thread", "turn_id": "turn"}
	codex := func(call, metadata any) map[string]any {
		return map[string]any{"callId": call, "x-codex-turn-metadata": metadata}
	}
	for _, tc := range []struct {
		name, tool, args string
		meta             map[string]any
	}{
		{"no identity", Find, find, nil},
		{"empty ID", Find, `{"error":"E1","_agento11y":""}`, nil},
		{"non-string ID", Find, `{"error":"E1","_agento11y":42}`, nil},
		{"missing call cannot use Claude ID", Find, claude, map[string]any{"x-codex-turn-metadata": turn}},
		{"empty call", Find, find, codex("", turn)},
		{"non-string call cannot use Claude ID", Find, claude, codex(42, turn)},
		{"conflicting thread", Find, find, map[string]any{"callId": "call", "threadId": "other", "x-codex-turn-metadata": turn}},
		{"missing thread", Find, find, codex("call", map[string]any{"turn_id": "turn"})},
		{"missing turn", Find, find, codex("call", map[string]any{"thread_id": "thread"})},
		{"malformed metadata", Find, find, codex("call", "not an object")},
		{"non-string turn", Find, find, codex("call", map[string]any{"thread_id": "thread", "turn_id": 42})},
		{"no Claude fallback", Find, claude, map[string]any{"callId": "call"}},
		{"Codex with model ID", Find, claude, codex("call", turn)},
		{"model supplied session", Find, `{"error":"E1","session":"other","_agento11y":"bound"}`, nil},
		{"model supplied scope", Propose, `{"problem":"E1","fix":"retry","scope":"global"}`, codex("call", turn)},
		{"missing fix", Propose, `{"problem":"E1"}`, codex("call", turn)},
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
	long := strings.Repeat("a", MaxText+1)
	secret := "E1 for person@example.com"
	// JSON escapes each < as six bytes.
	large := strings.Repeat("<", 6*MaxText)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for _, tc := range []struct {
		name, error string
		meta        map[string]any
		status      int
		reply, want string
		ok          bool
	}{
		// Claude Code calls without an ID when the hook refused to bind.
		{name: "long text without a binding", error: long, want: failLong},
		{name: "email without a binding", error: secret, want: failSensitive},
		{name: "unbound Claude Code call", error: "E1", want: failUnverified},
		// The receiver redacts Codex's original arguments from the binding.
		{name: "guarded original arguments", error: secret, meta: codex, status: 200, reply: `{"text":"No matching fix."}`, want: "No matching fix.", ok: true},
		{name: "large result", error: "E1", meta: codex, status: 200, reply: `{"text":"` + strings.ReplaceAll(large, "<", `\u003c`) + `"}`, want: large, ok: true},
		{name: "receiver refuses a secret", error: "E1", meta: codex, status: 400, reply: SensitiveError, want: failSensitive},
		{name: "receiver refuses long text", error: long, meta: codex, status: 400, reply: "invalid memory request", want: failLong},
		{name: "receiver has no binding", error: "E1", meta: codex, status: 400, reply: "invalid memory request", want: failUnverified},
		{name: "receiver unavailable", error: "E1", meta: codex, status: 503, reply: "memory unavailable", want: failUnavailable},
		{name: "receiver stopped", error: "E1", meta: codex, want: failUnavailable},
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
			args, err := json.Marshal(map[string]string{"error": tc.error})
			require.NoError(t, err)
			text, ok := Call(t.Context(), endpoint, Find, args, tc.meta)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, text)
		})
	}
}
