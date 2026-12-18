package entry

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
	"github.com/stretchr/testify/require"
)

type memoryReference struct {
	Agent        string `json:"agent"`
	Conversation string `json:"conversation_id"`
	Generation   string `json:"generation_id"`
	Call         string `json:"tool_call_id"`
}

type runMemoryAgent func(name, dir string, calls ...shellCall) map[string]memoryReference

func startMemoryReceiver(t *testing.T, repo, binary, transport string) (*httptest.Server, string, runMemoryAgent) {
	t.Helper()
	home, _ := startHookExport(t, scenario{})
	if transport == "http" {
		t.Setenv("AGENTO11Y_PROTOCOL", "http")
	}
	root, err := filepath.EvalSymlinks(setupAgentMetadataFixture(t))
	require.NoError(t, err)
	checkAgentAccounts(t)
	storage, err := local.NewStorage(t.TempDir())
	require.NoError(t, err)
	config := filepath.Join(t.TempDir(), "config.env")
	require.NoError(t, os.WriteFile(config, []byte("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=true\n"), 0o600))
	handler := local.NewServer(storage, nil, config)
	t.Cleanup(handler.Close)
	receiver := newLoopbackServer(t, handler)
	local.LaunchEnv{Endpoint: receiver.URL, OTLPEndpoint: receiver.URL + "/otlp"}.ApplyOS()
	t.Setenv(memorytools.ReceiverEnv, receiver.URL)

	memoryViewerRequest(t, receiver, http.MethodPatch, "config", map[string]bool{"memory": true}, nil)

	run := func(name, dir string, calls ...shellCall) map[string]memoryReference {
		t.Helper()
		turn := memoryTurn("Check the failing tests", calls...)
		model := newScriptedModel(agentProvider(cliAgent(name)), []modelTurn{turn})
		registerAgentDiagnostics(t, home, model.requestLog)
		url := newLoopbackServer(t, model).URL
		cli := newAgentCLI(name, "memory", repo, url)
		for key, value := range cli.env {
			t.Setenv(key, value)
		}
		launch := memoryRunner(t, cli, dir, memorytools.Args(cli.agent, binary, receiver.URL))
		outcome := launch(url, agentSessionID, turn.prompt, false)
		session := requireMemorySession(t, cli, outcome, agentSessionID)
		require.NoError(t, model.verify(1))
		var detail local.ConversationDetail
		memoryViewerRequest(t, receiver, http.MethodGet, "conversations/"+session, nil, &detail)
		require.Equal(t, session, detail.ID)
		refs := make(map[string]memoryReference)
		for _, call := range calls {
			refs[call.id] = requireResolvedMemoryCall(t, detail, name, dir, call)
		}
		return refs
	}
	return receiver, root, run
}

func checkGuardedMemory(t *testing.T, name, repo, binary string) {
	receiver, root, run := startMemoryReceiver(t, repo, binary, "http")
	memoryViewerRequest(t, receiver, http.MethodPut, "guards", map[string]any{
		"enabled": true, "packs": map[string]bool{"secrets": true},
	}, nil)
	t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
	proposal := shellCall{
		id: "call_guarded", tool: memorytools.Prefix + memorytools.Propose,
		arguments: map[string]string{"problem": "E217", "fix": "Replace ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		output:    "Fix pending review.",
	}
	source := run(name, root, proposal)[proposal.id]
	note := requireOnlyMemoryNote(t, receiver)
	require.Equal(t, "pending", note.Status)
	require.Equal(t, "E217", note.Problem)
	require.Equal(t, "Replace [REDACTED:github-pat]", note.Fix)
	require.Equal(t, source, note.Source)
}

// checkCrossAgentMemory drives the real receiver and both hosts. Only the
// providers are scripted: this proves delivery, not voluntary tool discovery.
func checkCrossAgentMemory(t *testing.T, writer, repo, binary, transport string) {
	reader := "codex"
	if writer == "codex" {
		reader = "claude"
	}
	receiver, root, run := startMemoryReceiver(t, repo, binary, transport)
	if transport == "http" {
		t.Setenv("AGENTO11Y_AGENT_NAME", "test/team")
	}
	child := filepath.Join(root, "api")
	require.NoError(t, os.Mkdir(child, 0o700))
	const (
		problem = "error[E217]: seal mismatch"
		fix     = "Regenerate the fixture seal with ACME_RESEAL=1 tools/acme-check."
		miss    = "No matching fix."
	)
	find := func(id, diagnostic, output string) shellCall {
		return shellCall{id: id, tool: memorytools.Prefix + memorytools.Find, arguments: map[string]string{"error": diagnostic}, output: output}
	}
	initial := find("call_source", problem, miss)
	source := run(writer, root, initial)[initial.id]
	var saved struct{ ID string }
	memoryViewerRequest(t, receiver, http.MethodPost, "memories", map[string]string{
		"problem": problem, "fix": fix, "conversation_id": source.Conversation, "directory": root,
		"generation_id": source.Generation, "tool_call_id": source.Call,
	}, &saved)
	require.NotEmpty(t, saved.ID)

	conflict := find("call_e101", "error[E101]: seal mismatch", miss)
	hit := find("call_e217", problem, "1 saved fix matched. Check it before you use it.\n\n## Fix 1 of 1\nProblem:\n"+problem+"\n\nFix:\n"+fix)
	vat := find("call_vat", "TestCreditNoteVATRounding: total = 119.99, want 120.00", miss)
	// Put the hit between two misses so neither first nor last call wins by accident.
	retrieval := run(reader, child, conflict, hit, vat)[hit.id]
	require.NotEqual(t, source.Conversation, retrieval.Conversation)

	note := requireOnlyMemoryNote(t, receiver)
	require.Equal(t, saved.ID, note.ID)
	require.Equal(t, "manual_save", note.Kind)
	require.Equal(t, "saved", note.Status)
	require.Equal(t, root, note.Directory)
	require.Equal(t, problem, note.Problem)
	require.Equal(t, fix, note.Fix)
	require.Equal(t, source, note.Source)
	require.Equal(t, []memoryReference{retrieval}, note.Retrievals)
}

type memoryNote struct {
	ID, Kind, Status, Directory string
	Problem, Fix                string
	Source                      memoryReference
	Retrievals                  []memoryReference
}

func requireOnlyMemoryNote(t *testing.T, receiver *httptest.Server) memoryNote {
	t.Helper()
	var list struct{ Notes []memoryNote }
	memoryViewerRequest(t, receiver, http.MethodGet, "memories", nil, &list)
	require.Len(t, list.Notes, 1)
	return list.Notes[0]
}

func memoryViewerRequest(t *testing.T, receiver *httptest.Server, method, path string, body, result any) {
	t.Helper()
	var input io.Reader
	if body != nil {
		input = bytes.NewReader(mustMarshalJSON(t, body))
	}
	req, err := http.NewRequestWithContext(t.Context(), method, receiver.URL+"/api/v1/"+path, input)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	res, err := receiver.Client().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.StatusCode, "%s %s: %s", method, path, data)
	if result != nil {
		require.NoError(t, json.Unmarshal(data, result))
	}
}

// Claude's result may be in the next generation. Match only by call ID and
// link the memory to the generation that issued the call on both hosts.
func requireResolvedMemoryCall(t *testing.T, detail local.ConversationDetail, name, dir string, call shellCall) memoryReference {
	t.Helper()
	agent := envconfig.ResolveAgentName(cliAgent(name))
	var generation, result string
	for _, g := range detail.Generations {
		for _, msg := range g.Messages {
			for _, part := range msg.Parts {
				if tc := part.ToolCall; tc != nil && tc.ID == call.id {
					require.Empty(t, generation, "ambiguous call %s", call.id)
					require.Equal(t, call.tool, tc.Name)
					require.Equal(t, agent, g.AgentName)
					require.Equal(t, dir, g.CWD)
					generation = g.GenerationID
				}
				tr := part.ToolResult
				if tr == nil || tr.ToolCallID != call.id {
					continue
				}
				require.Empty(t, result, "ambiguous result %s", call.id)
				require.False(t, tr.IsError)
				// Check the entire response, not just the marker the scripted
				// model checks. No directory or source link belongs in the text.
				text := tr.Content
				if name == "codex" {
					var envelope struct {
						Content []struct{ Text string }
					}
					require.NoError(t, json.Unmarshal(tr.ContentJSON, &envelope))
					require.Len(t, envelope.Content, 1)
					text = envelope.Content[0].Text
				}
				require.Equal(t, call.output, text, "result for %s", call.id)
				result = g.GenerationID
			}
		}
	}
	require.NotEmpty(t, generation, "no call %s", call.id)
	require.NotEmpty(t, result, "no result for %s", call.id)
	t.Logf("%s %s: %s call generation %s result generation %s", name, detail.ID, call.id, generation, result)
	return memoryReference{Agent: agent, Conversation: detail.ID, Generation: generation, Call: call.id}
}
