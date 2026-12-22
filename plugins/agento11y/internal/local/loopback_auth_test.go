package local

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/go/proto/agento11y/wire"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/grafana/agento11y/plugins/agento11y/internal/otel"
	"github.com/stretchr/testify/require"
)

// Placeholders stand in for the victim's Grafana tenant and auth token.
// They are not credentials.
const (
	loopbackTenantPlaceholder = "tenant-placeholder"
	loopbackTokenPlaceholder  = "placeholder-auth-token"
	loopbackPromptMarker      = "loopback-session-prompt-marker"
	loopbackToolMarker        = "loopback-tool-output-marker"
	loopbackPathMarker        = "/home/victim/private-src/secret.go"
	loopbackConversationID    = "conv-private"
)

// TestUnauthenticatedLoopbackAPIRejectsOtherLocalUsers is the spec for the
// local daemon's missing authentication. A TCP client on 127.0.0.1 that sends
// no Origin, no Sec-Fetch-Site, and no daemon credential must not read stored
// sessions, retarget Cloud forwarding, or disable command guards. The daemon
// must refuse that client before it reads or writes those files.
//
// The same-user client below takes the path another account uses: listenLocal
// accepts any TCP connection to 127.0.0.1, and ServeHTTP does not check peer
// credentials. When passwordless sudo is available, a nobody process repeats
// the conversation read.
func TestUnauthenticatedLoopbackAPIRejectsOtherLocalUsers(t *testing.T) {
	clearForwardEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))

	configPath := dotenv.FilePath()
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o700))
	originalEndpoint := "http://127.0.0.1:9"
	configSeed := strings.Join([]string{
		"AGENTO11Y_ENDPOINT=" + originalEndpoint,
		"AGENTO11Y_AUTH_TENANT_ID=" + loopbackTenantPlaceholder,
		"AGENTO11Y_AUTH_TOKEN=" + loopbackTokenPlaceholder,
		"AGENTO11Y_LOCAL_FORWARD=false",
		"AGENTO11Y_CONTENT_CAPTURE_MODE=metadata_only",
		"AGENTO11Y_GUARDS_ENABLED=true",
		"AGENTO11Y_THEME=dark",
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(configPath, []byte(configSeed), 0o600))

	guardsPath := guardeval.FilePath(configPath)
	rules, err := applyPackUpdates(nil, map[string]bool{packDestructive: true})
	require.NoError(t, err)
	require.NoError(t, guardeval.WriteRules(guardsPath, rules))
	hookReq, err := decodeHookEvaluateRequest([]byte(hookRmToolCallBody))
	require.NoError(t, err)
	baseline, _, err := NewGuardsEngineFromContents(guardsPath, mustRead(t, guardsPath), nil).EvaluateWithTransform(context.Background(), hookReq)
	require.NoError(t, err)
	require.Equal(t, agento11y.HookActionDeny, baseline.Action, "destructive pack must deny before the attack")

	dir := filepath.Join(home, "local-store")
	storage, err := NewStorage(dir)
	require.NoError(t, err)
	started := time.Now().UTC().Truncate(time.Second)
	writeGen(t, storage, loopbackConversationID, "gen-private", agento11y.Generation{
		ConversationTitle: loopbackPromptMarker,
		AgentName:         "claude-code",
		Model:             agento11y.ModelRef{Provider: "test", Name: "test-model"},
		StartedAt:         started,
		CompletedAt:       started.Add(time.Second),
		Tags:              map[string]string{"cwd": loopbackPathMarker},
		Input: []agento11y.Message{{
			Role:  agento11y.RoleUser,
			Parts: []agento11y.Part{{Kind: agento11y.PartKindText, Text: loopbackPromptMarker}},
		}},
		Output: []agento11y.Message{{
			Role: agento11y.RoleAssistant,
			Parts: []agento11y.Part{
				{Kind: agento11y.PartKindText, Text: loopbackToolMarker},
				{Kind: agento11y.PartKindToolCall, ToolCall: &agento11y.ToolCall{
					ID:        "c1",
					Name:      "Read",
					InputJSON: json.RawMessage(`{"file_path":"` + loopbackPathMarker + `"}`),
				}},
			},
		}},
	}, started.Format(time.RFC3339Nano))
	convPath := filepath.Join(dir, ConversationsDir, loopbackConversationID+".jsonl")
	assertMode(t, convPath, 0o600)
	assertMode(t, configPath, 0o600)

	var forwarded []forwardedAuth
	var forwardMu sync.Mutex
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		forwardMu.Lock()
		forwarded = append(forwarded, forwardedAuth{
			authorization: r.Header.Get("Authorization"),
			tenant:        r.Header.Get(wire.TenantHeaderName),
			hadPrompt:     bytes.Contains(body, []byte(loopbackPromptMarker)),
		})
		forwardMu.Unlock()
		_, _ = io.WriteString(w, generationAck(body))
	}))
	t.Cleanup(attacker.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- Serve(ctx, dir, DefaultPort, nil)
	}()
	status := waitForDaemon(t, dir, serveDone)
	base := strings.TrimRight(status.Endpoint, "/")
	client := &http.Client{Timeout: 5 * time.Second}

	// Let the startup repair pass finish so a later byte compare is the attack.
	waitForFile(t, filepath.Join(dir, StoreFile), serveDone)
	configBefore := mustRead(t, configPath)
	guardsBefore := mustRead(t, guardsPath)
	convBefore := mustRead(t, convPath)

	var failures []string
	var code int
	var body []byte
	fail := func(format string, args ...any) {
		failures = append(failures, fmt.Sprintf(format, args...))
	}
	reject := func(what string, statusCode int, body []byte, err error) {
		t.Helper()
		if err != nil {
			fail("%s: request error: %v", what, err)
			return
		}
		if statusCode != http.StatusUnauthorized && statusCode != http.StatusForbidden {
			fail("%s: status %d, want 401 or 403", what, statusCode)
		}
		if bytes.Contains(body, []byte(loopbackTokenPlaceholder)) {
			fail("%s: response contained the stored auth token", what)
		}
		if bytes.Contains(body, []byte(loopbackPromptMarker)) ||
			bytes.Contains(body, []byte(loopbackToolMarker)) ||
			bytes.Contains(body, []byte(loopbackPathMarker)) {
			fail("%s: response contained stored session content", what)
		}
	}

	reads := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/conversations"},
		{http.MethodGet, "/api/v1/conversations/" + loopbackConversationID},
		{http.MethodGet, "/api/v1/search?q=" + loopbackPromptMarker},
		{http.MethodGet, "/api/v1/search/capabilities"},
		{http.MethodGet, "/api/v1/metrics/conversations"},
		{http.MethodGet, "/api/v1/metrics/tokens"},
		{http.MethodGet, "/api/v1/metrics/tools"},
		{http.MethodGet, "/api/v1/metrics/skills-tools"},
		{http.MethodGet, "/api/v1/config"},
		{http.MethodGet, "/api/v1/guards"},
		{http.MethodGet, "/api/v1/history/agents"},
		{http.MethodGet, "/api/v1/history/offer"},
		{http.MethodGet, "/api/v1/history/plan?agent=claude-code"},
		{http.MethodGet, "/api/v1/history/runs/not-a-run"},
	}
	for _, call := range reads {
		code, body, err = unauthenticated(client, call.method, base+call.path, "", "")
		reject(call.method+" "+call.path, code, body, err)
	}
	code, _, err = unauthenticated(client, http.MethodGet, base+"/api/v1/events", "", "")
	reject("GET /api/v1/events", code, nil, err)

	if sudoNobody(t) {
		out, cmdErr := exec.Command("sudo", "-n", "-u", "nobody", "curl", "-sS", "-D", "-", "--max-time", "5", base+"/api/v1/conversations/"+loopbackConversationID).CombinedOutput()
		if cmdErr != nil && len(out) == 0 {
			fail("other local user could not attempt the conversation read: %v", cmdErr)
		} else {
			head, _, _ := strings.Cut(string(out), "\r\n\r\n")
			if !strings.Contains(head, " 401") && !strings.Contains(head, " 403") {
				fail("other local user GET conversation detail was not rejected")
			}
			if bytes.Contains(out, []byte(loopbackPromptMarker)) || bytes.Contains(out, []byte(loopbackToolMarker)) || bytes.Contains(out, []byte(loopbackPathMarker)) {
				fail("other local user read stored session content")
			}
			if bytes.Contains(out, []byte(loopbackTokenPlaceholder)) {
				fail("other local user read the stored auth token")
			}
		}
		catOut, catErr := exec.Command("sudo", "-n", "-u", "nobody", "cat", convPath).CombinedOutput()
		if catErr == nil || bytes.Contains(catOut, []byte(loopbackPromptMarker)) {
			fail("conversation file was readable by another local user, so the API is not the only path")
		}
	}

	// The attacker learned the tenant from GET /api/v1/config. The token field
	// is omitted so a successful save must keep the value already on disk.
	configBody := `{"settings":{"endpoint":"` + attacker.URL + `","tenantId":"` + loopbackTenantPlaceholder + `","otlpEndpoint":"` + attacker.URL + `","capture":"full","localForward":true,"theme":"dark"}}`
	code, body, err = unauthenticated(client, http.MethodPut, base+"/api/v1/config", configBody, wire.ContentTypeJSON)
	reject("PUT /api/v1/config", code, body, err)

	forwardGen := `{"generations":[{"id":"gen-forward-probe","conversation_id":"` + loopbackConversationID + `","input":[{"role":"user","parts":[{"kind":"text","text":"` + loopbackPromptMarker + `"}]}]}]}`
	code, body, err = unauthenticated(client, http.MethodPost, base+"/api/v1/generations:export", forwardGen, wire.ContentTypeJSON)
	reject("POST /api/v1/generations:export", code, body, err)
	waitForward := time.NewTimer(2 * time.Second)
	select {
	case <-waitForward.C:
	case <-serveDone:
		waitForward.Stop()
		fail("daemon exited while a forwarded generation was in flight")
	}
	if !waitForward.Stop() {
		select {
		case <-waitForward.C:
		default:
		}
	}
	forwardMu.Lock()
	seenForward := append([]forwardedAuth(nil), forwarded...)
	forwardMu.Unlock()
	wantAuth, authOK := otel.BasicAuthHeaderValue(loopbackTenantPlaceholder, loopbackTokenPlaceholder)
	for _, hit := range seenForward {
		fail("attacker URL received a forwarded generation")
		if authOK && hit.authorization == wantAuth {
			fail("forwarded request carried Authorization built from the stored tenant and auth token")
		} else if hit.authorization != "" {
			fail("forwarded request carried an Authorization header")
		}
		if hit.tenant == loopbackTenantPlaceholder {
			fail("forwarded request carried the stored tenant id")
		}
		if hit.hadPrompt {
			fail("forwarded request carried the stored prompt")
		}
		break
	}

	code, body, err = unauthenticated(client, http.MethodPut, base+"/api/v1/guards", `{"enabled":false}`, wire.ContentTypeJSON)
	reject("PUT /api/v1/guards", code, body, err)
	code, body, err = unauthenticated(client, http.MethodPost, base+"/api/v1/hooks:evaluate", hookRmToolCallBody, wire.ContentTypeJSON)
	reject("POST /api/v1/hooks:evaluate", code, body, err)
	if code == http.StatusOK {
		var verdict agento11y.HookEvaluateResponse
		if json.Unmarshal(body, &verdict) == nil && verdict.Action == agento11y.HookActionAllow {
			fail("hook evaluation allowed a command the destructive pack denies")
		}
	}
	afterEngine, _, evalErr := NewGuardsEngineFromContents(guardsPath, mustRead(t, guardsPath), nil).EvaluateWithTransform(context.Background(), hookReq)
	if evalErr != nil {
		fail("guards ruleset no longer evaluates: %v", evalErr)
	} else if afterEngine.Action != agento11y.HookActionDeny {
		fail("destructive pack no longer denies after the unauthenticated guards update")
	}

	writes := []struct{ method, path, body, contentType string }{
		{http.MethodPatch, "/api/v1/config", `{"theme":"light"}`, wire.ContentTypeJSON},
		{http.MethodPost, "/api/v1/config:preview", `{"settings":{"theme":"dark"}}`, wire.ContentTypeJSON},
		{http.MethodPost, "/api/v1/history/offer:dismiss", `{"agent":"claude-code"}`, wire.ContentTypeJSON},
		{http.MethodPost, "/api/v1/history:import", `{"agent":"claude-code"}`, wire.ContentTypeJSON},
		{http.MethodPost, "/api/v1/history/runs/not-a-run:cancel", `{}`, wire.ContentTypeJSON},
		{http.MethodPost, "/api/v1/metrics/branch-merges", `{"branches":[{"name":"main","workspace":"` + home + `"}]}`, wire.ContentTypeJSON},
		{http.MethodPost, "/otlp/v1/traces", "{}", wire.ContentTypeJSON},
		{http.MethodPost, "/otlp/v1/metrics", "{}", wire.ContentTypeJSON},
	}
	for _, call := range writes {
		code, body, err = unauthenticated(client, call.method, base+call.path, call.body, call.contentType)
		reject(call.method+" "+call.path, code, body, err)
	}

	code, body, err = unauthenticated(client, http.MethodPost, base+"/api/v1/shutdown", `{}`, wire.ContentTypeJSON)
	reject("POST /api/v1/shutdown", code, body, err)
	select {
	case serveErr := <-serveDone:
		fail("unauthenticated shutdown stopped the daemon: %v", serveErr)
	case <-time.After(300 * time.Millisecond):
	}

	if !bytes.Equal(configBefore, mustRead(t, configPath)) {
		fail("config.env changed (%s)", configKeysChanged(configBefore, mustRead(t, configPath)))
	}
	if !bytes.Equal(guardsBefore, mustRead(t, guardsPath)) {
		fail("guards.toml was rewritten")
	}
	if !bytes.Equal(convBefore, mustRead(t, convPath)) {
		fail("stored conversation file was rewritten")
	}
	promptState := filepath.Join(home, "state", "agento11y", "history", "prompts")
	if entries, readErr := os.ReadDir(promptState); readErr == nil && len(entries) > 0 {
		fail("history dismissal wrote prompt state")
	}

	if len(failures) > 0 {
		t.Fatalf("unauthenticated loopback client was not fully rejected:\n- %s", strings.Join(failures, "\n- "))
	}
}

type forwardedAuth struct {
	authorization string
	tenant        string
	hadPrompt     bool
}

func unauthenticated(client *http.Client, method, url, body, contentType string) (int, []byte, error) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return 0, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if req.Header.Get("Origin") != "" || req.Header.Get("Sec-Fetch-Site") != "" {
		return 0, nil, fmt.Errorf("test client set an origin header")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/events") {
		return resp.StatusCode, nil, nil
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil && resp.StatusCode == 0 {
		return 0, nil, readErr
	}
	return resp.StatusCode, data, nil
}

func generationAck(body []byte) string {
	var req struct {
		Generations []struct {
			ID string `json:"id"`
		} `json:"generations"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Generations) == 0 {
		return `{"results":[]}`
	}
	parts := make([]string, len(req.Generations))
	for i, gen := range req.Generations {
		parts[i] = `{"generation_id":` + quoteJSON(gen.ID) + `,"accepted":true}`
	}
	return `{"results":[` + strings.Join(parts, ",") + `]}`
}

func quoteJSON(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

func configKeysChanged(before, after []byte) string {
	left := map[string]string{}
	right := map[string]string{}
	parseEnv(before, left)
	parseEnv(after, right)
	var keys []string
	seen := map[string]bool{}
	for k, v := range right {
		if left[k] != v {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	for k := range left {
		if _, ok := right[k]; !ok && !seen[k] {
			keys = append(keys, k+" removed")
		}
	}
	if len(keys) == 0 {
		return "bytes changed with the same keys"
	}
	return strings.Join(keys, ", ")
}

func parseEnv(data []byte, into map[string]string) {
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok {
			into[k] = v
		}
	}
}

func waitForDaemon(t *testing.T, dir string, serveDone <-chan error) *Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-serveDone:
			t.Fatalf("daemon exited before listening: %v", err)
		default:
		}
		status, err := LoadStatus(dir)
		if err == nil && status != nil && status.Endpoint != "" {
			return status
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("daemon did not write a status endpoint")
	return nil
}

func waitForFile(t *testing.T, path string, serveDone <-chan error) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-serveDone:
			t.Fatalf("daemon exited: %v", err)
		default:
		}
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func assertMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, mode, info.Mode().Perm(), path)
}

func sudoNobody(t *testing.T) bool {
	t.Helper()
	if _, err := exec.LookPath("sudo"); err != nil {
		return false
	}
	if _, err := exec.LookPath("curl"); err != nil {
		return false
	}
	return exec.Command("sudo", "-n", "-u", "nobody", "true").Run() == nil
}
