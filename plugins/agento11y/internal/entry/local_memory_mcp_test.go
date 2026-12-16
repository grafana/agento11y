package entry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemoryMCPRejectsRemoteReceiver(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.EqualError(t, runMemoryMCP(ctx, "http://192.0.2.1:4318"), "memory requires a local receiver")
}

func TestMemoryMCP(t *testing.T) {
	requests := make(chan string, 1)
	receiver := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/memories:call", r.URL.Path)
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		select {
		case requests <- string(body):
		default:
			t.Error("multiple receiver requests for one MCP call")
		}
		_, _ = io.WriteString(w, `{"text":"receiver result"}`)
	}))

	// Exercise the real stdio server with an SDK client, without launching an agent.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stdin, send, err := os.Pipe()
	require.NoError(t, err)
	defer stdin.Close()
	defer send.Close()
	recv, stdout, err := os.Pipe()
	require.NoError(t, err)
	defer recv.Close()
	defer stdout.Close()
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = stdin, stdout
	done := make(chan error, 1)
	go func() { done <- runMemoryMCP(ctx, receiver.URL) }()
	defer func() {
		// Closing the client session sends EOF to the stdio server.
		err := <-done
		os.Stdin, os.Stdout = oldIn, oldOut
		assert.NoError(t, err)
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: recv, Writer: send}, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer session.Close()
	checkMemoryMCPTools(t, ctx, session)

	call := func(params *mcp.CallToolParams, wantBody string) {
		t.Helper()
		result, err := session.CallTool(ctx, params)
		require.NoError(t, err)
		require.Len(t, result.Content, 1)
		if wantBody == "" {
			require.True(t, result.IsError)
			require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "could not verify this call")
			require.Empty(t, requests)
			return
		}
		require.False(t, result.IsError)
		require.Equal(t, &mcp.TextContent{Text: "receiver result"}, result.Content[0])
		require.Len(t, requests, 1)
		require.JSONEq(t, wantBody, <-requests)
	}
	call(&mcp.CallToolParams{Name: "memory_find", Arguments: map[string]string{"error": "E1", "_agento11y": "bound"}},
		`{"id":"bound","tool":"memory_find","input":{"error":"E1"}}`)
	// Identical diagnostics must not reuse a previous binding when identity is missing.
	call(&mcp.CallToolParams{Name: "memory_find", Arguments: map[string]string{"error": "E1"}}, "")
	proposal := map[string]string{"problem": "E1", "fix": "regenerate"}
	call(&mcp.CallToolParams{Name: "memory_propose", Arguments: proposal, Meta: mcp.Meta{
		"callId":                "call",
		"threadId":              "thread",
		"x-codex-turn-metadata": map[string]any{"thread_id": "thread", "turn_id": "turn"},
	}}, `{"session":"thread","turn":"turn","call":"call","tool":"memory_propose","input":{"problem":"E1","fix":"regenerate"}}`)
	call(&mcp.CallToolParams{Name: "memory_propose", Arguments: proposal}, "")
}

func checkMemoryMCPTools(t *testing.T, ctx context.Context, session *mcp.ClientSession) {
	t.Helper()
	list, err := session.ListTools(ctx, nil)
	require.NoError(t, err)
	fields := map[string][]string{"memory_find": {"error"}, "memory_propose": {"problem", "fix"}}
	for _, tool := range list.Tools {
		require.Contains(t, fields, tool.Name)
		require.NotEmpty(t, tool.Description)
		data, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		var schema struct {
			Type                 string
			Properties           map[string]struct{ Type, Description string }
			Required             []string
			AdditionalProperties *bool
		}
		require.NoError(t, json.Unmarshal(data, &schema))
		require.Equal(t, "object", schema.Type)
		require.Equal(t, fields[tool.Name], schema.Required)
		require.Len(t, schema.Properties, len(fields[tool.Name]))
		for _, name := range fields[tool.Name] {
			require.Equal(t, "string", schema.Properties[name].Type, name)
			require.NotEmpty(t, schema.Properties[name].Description, name)
		}
		require.NotNil(t, schema.AdditionalProperties)
		require.False(t, *schema.AdditionalProperties)
		require.NotNil(t, tool.Annotations)
		require.Equal(t, tool.Name == "memory_find", tool.Annotations.ReadOnlyHint)
		delete(fields, tool.Name)
	}
	require.Empty(t, fields, "missing tools")
}
