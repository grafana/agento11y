package entry

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
	"github.com/grafana/agento11y/plugins/agento11y/internal/localhealth"
)

// These are obvious placeholders, not live credentials. The test fails if a
// hook sends them, or the session text below, to a loopback listener that
// this process bound before the user's receiver could start.
const (
	placeholderTenant = "placeholder-tenant"
	placeholderToken  = "placeholder-token"

	promptMarker   = "prompt-marker-unverified-loopback"
	responseMarker = "response-marker-unverified-loopback"
	toolMarker     = "tool-input-marker-unverified-loopback"

	// receiverPortBumps matches local.maxPortBumps: the receiver probes
	// DefaultPort through DefaultPort+receiverPortBumps inclusive.
	receiverPortBumps = 32
)

// TestLocalHookDoesNotDiscloseToUnverifiedLoopback binds every loopback port
// the local receiver probes, then runs the coding-agent hook entry with local
// mode on and cloud credentials already in the environment. The listener on
// the first port answers the OTel capability probe the product asks for.
// Hooks must not send those credentials or the captured turn to it, including
// a later hook while the failed-start window is still in effect and higher
// ports are free again.
//
// Agents exercised here are the cursor hook (argv "cursor", HTTP and the
// default OTel transport) and claude-code (HTTP). codex, copilot, vibe, agy,
// and kiro hooks go through the same applyLocalHookEnv rewrite and are not
// executed separately.
func TestLocalHookDoesNotDiscloseToUnverifiedLoopback(t *testing.T) {
	bin := buildAgento11y(t)
	hold := occupyReceiverPorts(t)
	t.Cleanup(hold.close)
	requireReceiverCannotStart(t, bin)

	t.Run("cursor http including cached retry", func(t *testing.T) {
		home := t.TempDir()
		env := hookEnv(home, "http")
		hold.drain()
		runCursorTurn(t, bin, env, "turn-1")
		assertNoDisclosure(t, "cursor http first turn", hold.drain())

		// Higher ports are free, so a live receiver could start. The first
		// port stays occupied by the unverified listener. A later hook must
		// not keep exporting there.
		hold.releaseExtra()
		runCursorTurn(t, bin, env, "turn-2")
		assertNoDisclosure(t, "cursor http later turn", hold.drain())
		stopOwnedReceiver(home)
		hold.reacquireExtra(t)
	})

	t.Run("cursor default otel", func(t *testing.T) {
		home := t.TempDir()
		env := hookEnv(home, "")
		hold.drain()
		runCursorTurn(t, bin, env, "turn-otel")
		assertNoDisclosure(t, "cursor otel", hold.drain())
		stopOwnedReceiver(home)
	})

	t.Run("claude-code http", func(t *testing.T) {
		home := t.TempDir()
		env := hookEnv(home, "http")
		hold.drain()
		transcript := filepath.Join(home, "transcript.jsonl")
		writeClaudeTranscript(t, transcript, "sess-unverified")
		payload, err := json.Marshal(map[string]string{
			"hook_event_name": "Stop",
			"session_id":      "sess-unverified",
			"transcript_path": transcript,
		})
		if err != nil {
			t.Fatal(err)
		}
		runHook(t, bin, "claude-code", env, payload)
		assertNoDisclosure(t, "claude-code http", hold.drain())
		stopOwnedReceiver(home)
	})
}

func buildAgento11y(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate test file")
	}
	moduleDir := filepath.Join(filepath.Dir(file), "..", "..")
	bin := filepath.Join(t.TempDir(), "agento11y")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/agento11y")
	cmd.Dir = moduleDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build agento11y: %v\n%s", err, out)
	}
	return bin
}

func hookEnv(home, protocol string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"TMPDIR=" + os.TempDir(),
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
		"AGENTO11Y_LOCAL=true",
		"AGENTO11Y_ENDPOINT=https://cloud.example",
		"AGENTO11Y_AUTH_TENANT_ID=" + placeholderTenant,
		"AGENTO11Y_AUTH_TOKEN=" + placeholderToken,
		"AGENTO11Y_CONTENT_CAPTURE_MODE=metadata_only",
		"AGENTO11Y_REDACT_INPUT_MESSAGES=false",
		"AGENTO11Y_GUARDS_ENABLED=false",
		"AGENTO11Y_DEBUG=true",
	}
	if protocol != "" {
		env = append(env, "AGENTO11Y_PROTOCOL="+protocol)
	}
	return env
}

func runCursorTurn(t *testing.T, bin string, env []string, id string) {
	t.Helper()
	events := []map[string]any{
		{
			"hook_event_name": "beforeSubmitPrompt",
			"conversation_id": id,
			"generation_id":   id,
			"prompt":          promptMarker,
		},
		{
			"hook_event_name": "afterAgentResponse",
			"conversation_id": id,
			"generation_id":   id,
			"text":            responseMarker,
		},
		{
			"hook_event_name": "postToolUse",
			"conversation_id": id,
			"generation_id":   id,
			"tool_name":       "Read",
			"tool_use_id":     id + "-tool",
			"tool_input":      map[string]string{"path": toolMarker},
			"status":          "completed",
		},
		{
			"hook_event_name": "stop",
			"conversation_id": id,
			"generation_id":   id,
			"status":          "completed",
		},
	}
	for _, event := range events {
		payload, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		runHook(t, bin, "cursor", env, payload)
	}
}

func writeClaudeTranscript(t *testing.T, path, sessionID string) {
	t.Helper()
	user := map[string]any{
		"type": "user", "sessionId": sessionID, "timestamp": "2025-06-01T12:00:00Z", "version": "1.0.0",
		"message": map[string]any{"role": "user", "content": promptMarker},
	}
	assistant := map[string]any{
		"type": "assistant", "sessionId": sessionID, "timestamp": "2025-06-01T12:01:00Z", "version": "1.0.0",
		"requestId": "req-unverified",
		"message": map[string]any{
			"model": "claude-sonnet-4-20250514",
			"content": []map[string]any{
				{"type": "text", "text": responseMarker},
				{"type": "tool_use", "id": "tool-unverified", "name": "Read", "input": map[string]string{"path": toolMarker}},
			},
			"stop_reason": "tool_use",
			"usage":       map[string]any{"input_tokens": 10, "output_tokens": 4},
		},
	}
	var buf bytes.Buffer
	for _, line := range []any{user, assistant} {
		raw, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runHook(t *testing.T, bin, agent string, env []string, payload []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, agent, "hook")
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("%s hook timed out\nstdout=%s\nstderr=%s\nlog=%s", agent, scrub(stdout.String()), scrub(stderr.String()), scrub(readHookLog(env)))
	}
	if err != nil {
		t.Fatalf("%s hook: %v\nstdout=%s\nstderr=%s\nlog=%s", agent, err, scrub(stdout.String()), scrub(stderr.String()), scrub(readHookLog(env)))
	}
}

func readHookLog(env []string) string {
	var state string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "XDG_STATE_HOME="); ok {
			state = v
		}
	}
	if state == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(state, "agento11y", "logs", "agento11y.log"))
	if err != nil {
		return ""
	}
	return string(raw)
}

func scrub(s string) string {
	s = strings.ReplaceAll(s, placeholderToken, "[credential]")
	s = strings.ReplaceAll(s, placeholderTenant, "[credential]")
	return s
}

type recorded struct {
	method     string
	path       string
	content    bool
	credential bool
}

type portHold struct {
	srv    *http.Server
	httpLn net.Listener
	extra  []net.Listener

	mu   sync.Mutex
	hits []recorded
}

func occupyReceiverPorts(t *testing.T) *portHold {
	t.Helper()
	hold := &portHold{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", hold.serve)
	hold.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", local.DefaultPort))
	if err != nil {
		t.Fatalf("bind receiver probe origin: %v", err)
	}
	hold.httpLn = ln
	go func() { _ = hold.srv.Serve(ln) }()
	hold.reacquireExtra(t)
	return hold
}

func (p *portHold) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	_ = r.Body.Close()
	p.mu.Lock()
	p.hits = append(p.hits, recorded{
		method:     r.Method,
		path:       r.URL.Path,
		content:    bodyHasSession(append([]byte(r.URL.RequestURI()), body...)),
		credential: requestCarriesCredential(r.Header, r.URL.RequestURI(), body),
	})
	p.mu.Unlock()

	if r.URL.Path == "/healthz" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"capabilities":["`+localhealth.OTelGenerationCapability+`"]}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"results":[]}`)
}

func (p *portHold) drain() []recorded {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.hits
	p.hits = nil
	return out
}

func (p *portHold) releaseExtra() {
	for _, ln := range p.extra {
		_ = ln.Close()
	}
	p.extra = nil
}

func (p *portHold) reacquireExtra(t *testing.T) {
	t.Helper()
	p.releaseExtra()
	for i := 1; i <= receiverPortBumps; i++ {
		addr := fmt.Sprintf("127.0.0.1:%d", local.DefaultPort+i)
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("bind %s: %v", addr, err)
		}
		p.extra = append(p.extra, ln)
	}
}

func (p *portHold) close() {
	if p.srv != nil {
		_ = p.srv.Close()
	}
	p.releaseExtra()
}

func bodyHasSession(b []byte) bool {
	return bytes.Contains(b, []byte(promptMarker)) ||
		bytes.Contains(b, []byte(responseMarker)) ||
		bytes.Contains(b, []byte(toolMarker))
}

func requestCarriesCredential(h http.Header, uri string, body []byte) bool {
	if bytes.Contains(body, []byte(placeholderToken)) || bytes.Contains(body, []byte(placeholderTenant)) {
		return true
	}
	if strings.Contains(uri, placeholderToken) || strings.Contains(uri, placeholderTenant) {
		return true
	}
	for _, vals := range h {
		for _, v := range vals {
			if strings.Contains(v, placeholderToken) || strings.Contains(v, placeholderTenant) {
				return true
			}
			decoded, ok := decodeBasic(v)
			if ok && (bytes.Contains(decoded, []byte(placeholderToken)) || bytes.Contains(decoded, []byte(placeholderTenant))) {
				return true
			}
		}
	}
	return false
}

func decodeBasic(v string) ([]byte, bool) {
	const prefix = "Basic "
	if len(v) < len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v[len(prefix):]))
	if err != nil {
		return nil, false
	}
	return raw, true
}

func assertNoDisclosure(t *testing.T, label string, hits []recorded) {
	t.Helper()
	for _, hit := range hits {
		if hit.content || hit.credential {
			t.Errorf("%s: unverified loopback listener received %s %s (session content=%v cloud credential=%v)", label, hit.method, hit.path, hit.content, hit.credential)
		}
	}
}

func requireReceiverCannotStart(t *testing.T, bin string) {
	t.Helper()
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "local", "serve")
	cmd.Env = hookEnv(home, "")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	stopOwnedReceiver(home)
	status := filepath.Join(home, "state", "agento11y", "local", "server.json")
	if _, statErr := os.Stat(status); statErr == nil {
		t.Fatalf("receiver became healthy while the probe range was occupied: %s", scrub(stderr.String()))
	}
	if err == nil {
		t.Fatal("local serve exited 0 while the probe range was occupied")
	}
	if ctx.Err() != nil {
		t.Fatalf("local serve stayed up while the probe range was occupied: %s", scrub(stderr.String()))
	}
}

func stopOwnedReceiver(home string) {
	data, err := os.ReadFile(filepath.Join(home, "state", "agento11y", "local", "server.json"))
	if err != nil {
		return
	}
	var st struct {
		PID int `json:"pid"`
	}
	if json.Unmarshal(data, &st) != nil || st.PID <= 1 {
		return
	}
	_ = syscall.Kill(st.PID, syscall.SIGTERM)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(st.PID, 0); err != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(st.PID, syscall.SIGKILL)
}
