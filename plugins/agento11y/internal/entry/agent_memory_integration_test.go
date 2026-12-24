package entry

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	agento11yv1 "github.com/grafana/agento11y/go/proto/agento11y/v1"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

func runMemoryCase(t *testing.T, name, repo, binary string) {
	for _, scenario := range []string{"concurrent_resume", "missing_binding", "denied", "disabled"} {
		t.Run(scenario, func(t *testing.T) { checkMemoryHost(t, name, repo, binary, scenario) })
	}
	t.Run("guarded_transform", func(t *testing.T) { checkGuardedMemory(t, name, repo, binary) })
	t.Run("cross_agent", func(t *testing.T) {
		selected, err := parseAgentSelection(os.Getenv("AGENT_CLI_TESTS"))
		require.NoError(t, err)
		if !selected["claude"] || !selected["codex"] {
			t.Skip("cross-agent Memory requires AGENT_CLI_TESTS=claude,codex")
		}
		for _, transport := range []string{"http", "implicit_otel"} {
			t.Run(transport, func(t *testing.T) { checkCrossAgentMemory(t, name, repo, binary, transport) })
		}
	})
}

func memoryTurn(prompt string, calls ...shellCall) modelTurn {
	usage := providerUsage{input: 10, output: 5}
	turn := modelTurn{prompt: prompt}
	for _, call := range calls {
		turn.responses = append(turn.responses, modelResponse{calls: []shellCall{call}, usage: usage})
	}
	turn.responses = append(turn.responses, modelResponse{text: "Done.", usage: usage})
	return turn
}

func memorySearchCall(id, query, output string) shellCall {
	return shellCall{id: id, tool: memorytools.Prefix + memorytools.Search, arguments: map[string]string{"query": query}, output: output}
}

func memorySaveCall(id, content, output string) shellCall {
	return shellCall{id: id, tool: memorytools.Prefix + memorytools.Save, arguments: map[string]string{"content": content}, output: output}
}

func checkMemoryHost(t *testing.T, name, repo, binary, mode string) {
	host := cliAgent(name)
	search := memorySearchCall("call_search", "release day", "No matching memory.")
	save := memorySaveCall("call_save", "We release on Wednesdays.", "Memory pending review.")
	if mode != "concurrent_resume" {
		search.failed = true
	}
	switch mode {
	case "missing_binding":
		search.output = "Memory could not verify this call"
	case "disabled":
		search.output = "Memory is unavailable"
	case "denied":
		search.output = "blocked tool"
	}
	turns := []modelTurn{memoryTurn("Check the release schedule", search), memoryTurn("Remember the release day", save)}
	model := newScriptedModel(agentProvider(host), turns)
	modelURL := newLoopbackServer(t, model).URL
	cli := newAgentCLI(name, "memory", repo, modelURL)
	home, capture := startHookExport(t, scenario{Agent: host, Env: cli.env})
	registerAgentDiagnostics(t, home, model.requestLog)
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	work := setupAgentMetadataFixture(t)
	realWork, err := filepath.EvalSymlinks(work)
	require.NoError(t, err)
	var mu sync.Mutex
	pending := map[string]memorytools.Binding{}
	calls := map[[2]string]memorytools.Binding{}
	receiver := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/hooks:evaluate":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), search.tool) {
				_, _ = io.WriteString(w, `{"action":"deny","reason":"blocked tool"}`)
			} else {
				_, _ = io.WriteString(w, `{"action":"allow"}`)
			}
		case "/api/v1/generations:export":
			body, _ := io.ReadAll(r.Body)
			capture.mu.Lock()
			capture.requests = append(capture.requests, capturedRequest{path: r.URL.Path, body: body})
			capture.mu.Unlock()
			writeAcceptedGenerationResponse(w, body)
		case "/api/v1/memories:bind":
			var b memorytools.Binding
			if json.NewDecoder(r.Body).Decode(&b) != nil || b.Session == "" || b.Host != host || b.Call == "" || b.Directory != realWork || mode == "denied" {
				t.Errorf("invalid binding: %+v", b)
				w.WriteHeader(400)
				return
			}
			id := uuid.NewString()
			if host == "codex" {
				id = b.Session + "/" + b.Turn + "/" + b.Call
			}
			pending[id] = b
			_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
		case "/api/v1/memories:call":
			var call memorytools.Request
			if json.NewDecoder(r.Body).Decode(&call) != nil {
				w.WriteHeader(400)
				return
			}
			if host == "codex" {
				call.ID = call.Session + "/" + call.Turn + "/" + call.Call
			}
			b, ok := pending[call.ID]
			delete(pending, call.ID)
			var input map[string]string
			// The receiver's statuses: Memory off, then an unknown or changed call.
			if mode == "disabled" {
				w.WriteHeader(503)
				return
			}
			if !ok || b.Tool != call.Tool || json.Unmarshal(b.Input, &input) != nil || !maps.Equal(input, call.Input) {
				w.WriteHeader(400)
				return
			}
			calls[[2]string{b.Session, b.Call}] = b
			text := search.output
			if b.Tool == memorytools.Save {
				text = save.output
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"text": text})
		default:
			http.NotFound(w, r)
		}
	}))
	if mode != "missing_binding" {
		t.Setenv(memorytools.ReceiverEnv, receiver.URL)
	}
	if mode == "denied" {
		t.Setenv("AGENTO11Y_ENDPOINT", receiver.URL)
		t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
	}
	args := memorytools.Args(host, binary, receiver.URL)
	// A second per-run configuration must not replace the first one.
	existing := slices.Clone(args)
	existing[1] = strings.Replace(existing[1], `"agento11y":`, `"existing":`, 1)
	existing[1] = strings.Replace(existing[1], "mcp_servers.agento11y=", "mcp_servers.existing=", 1)
	run := memoryRunner(t, cli, work, append(existing, args...))
	check := func(o agentOutcome, session string) string {
		t.Helper()
		return requireMemorySession(t, cli, o, session)
	}
	if mode != "concurrent_resume" {
		session := check(run(modelURL, agentSessionID, turns[0].prompt, false), agentSessionID)
		require.NoError(t, model.verify(1))
		mu.Lock()
		defer mu.Unlock()
		require.Empty(t, calls)
		requireMemoryCapture(t, capture, session, search)
		return
	}
	second := newScriptedModel(agentProvider(host), turns[:1])
	secondURL := newLoopbackServer(t, second).URL
	secondSession := uuid.NewString()
	concurrent := make(chan agentOutcome, 1)
	go func() { concurrent <- run(secondURL, secondSession, turns[0].prompt, false) }()
	first := run(modelURL, agentSessionID, turns[0].prompt, false)
	other := <-concurrent
	session := check(first, agentSessionID)
	secondSession = check(other, secondSession)
	require.NotEqual(t, session, secondSession)
	require.NoError(t, model.verify(1))
	require.NoError(t, second.verify(1))
	require.Equal(t, session, check(run(modelURL, session, turns[1].prompt, true), session))
	require.NoError(t, model.verify(2))
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, calls, 3)
	for _, pair := range []struct {
		id   string
		call shellCall
	}{{session, search}, {secondSession, search}, {session, save}} {
		b := calls[[2]string{pair.id, pair.call.id}]
		require.Equal(t, pair.call.tool, memorytools.Prefix+b.Tool)
		requireMemoryCapture(t, capture, pair.id, pair.call)
	}
}

// memoryRunner installs the fixture hooks once and keeps the host's sandbox
// unchanged. Concurrent sessions can use different scripted model endpoints.
func memoryRunner(t *testing.T, cli agentCLI, work string, args []string) func(url, session, prompt string, resume bool) agentOutcome {
	t.Helper()
	if cli.agent == "claude-code" {
		// Simulate prior consent in the throwaway home. The launcher must not grant it.
		require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "settings.json"), []byte(`{"permissions":{"allow":["mcp__agento11y__memory_search","mcp__agento11y__memory_save"]}}`), 0600))
	}
	for _, argv := range cli.setup {
		require.NoError(t, runAgentProcess(t.Context(), work, argv).check(""))
	}
	if cli.agent == "codex" {
		// Since 0.174.0, codex exec cancels MCP calls that need approval, and
		// only memory_search is read-only. Simulate prior consent for
		// memory_save after the plugin setup, which writes config.toml.
		config, err := os.OpenFile(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		require.NoError(t, err)
		_, err = config.WriteString("\n[mcp_servers.agento11y.tools.memory_save]\napproval_mode = \"approve\"\n")
		require.NoError(t, errors.Join(err, config.Close()))
	}
	return func(url, session, prompt string, resume bool) agentOutcome {
		if cli.agent == "claude-code" {
			argv := cli.start(prompt)
			argv[slices.Index(argv, agentSessionID)] = session
			if resume {
				argv = cli.resume(session, prompt)
			}
			return runAgentProcess(t.Context(), work, slices.Concat(argv, args), "ANTHROPIC_BASE_URL="+url)
		}
		provider := `name="fake",base_url="` + url + `/v1",wire_api="responses",env_key="FAKE_MODEL_KEY"`
		codex := cmp.Or(os.Getenv("TEST_CODEX_LAUNCHER"), "codex")
		argv := []string{codex, "exec", "--json", "--dangerously-bypass-hook-trust", "--skip-git-repo-check", "-c", "model_provider=fake", "-c", "model_providers.fake={" + provider + "}", "-m", fakeModelName}
		argv = append(argv, args...)
		if resume {
			argv = append(argv, "resume", session)
		}
		return runAgentProcess(t.Context(), work, append(argv, prompt))
	}
}

func requireMemorySession(t *testing.T, cli agentCLI, o agentOutcome, session string) string {
	t.Helper()
	require.NoError(t, o.check(""))
	if cli.agent == "codex" {
		events, err := parseCodexEvents(o.stdout)
		require.NoError(t, err)
		return events.thread
	}
	return session
}

func requireMemoryCapture(t *testing.T, capture *exportCapture, session string, c shellCall) {
	t.Helper()
	var callGeneration, resultGeneration string
	var captured bool
	for _, req := range capture.snapshot() {
		var body agento11yv1.ExportGenerationsRequest
		require.NoError(t, protojson.Unmarshal(req.body, &body))
		for _, g := range body.Generations {
			if g.ConversationId != session {
				continue
			}
			captured = true
			for _, msg := range g.Output {
				for _, part := range msg.Parts {
					if tc := part.GetToolCall(); tc != nil && tc.Id == c.id {
						require.Equal(t, c.tool, tc.Name)
						callGeneration = g.Id
					}
				}
			}
			for _, msg := range g.Input {
				for _, part := range msg.Parts {
					if tr := part.GetToolResult(); tr != nil && tr.ToolCallId == c.id && !tr.IsError && strings.Contains(tr.Content+string(tr.ContentJson), c.output) {
						resultGeneration = g.Id
					}
				}
			}
		}
	}
	require.True(t, captured, "ordinary session capture must continue")
	if c.failed {
		// Codex omits PostToolUse for rejected calls.
		return
	}
	require.NotEmpty(t, callGeneration)
	require.NotEmpty(t, resultGeneration)
	t.Logf("%s: %s call generation %s result generation %s", session, c.id, callGeneration, resultGeneration)
}
