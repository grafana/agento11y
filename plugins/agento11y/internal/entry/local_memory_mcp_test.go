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
	call(&mcp.CallToolParams{Name: "memory_search", Arguments: map[string]string{"query": "release day", "_agento11y": "bound"}},
		`{"id":"bound","tool":"memory_search","input":{"query":"release day"}}`)
	// An identical query cannot reuse a previous binding.
	call(&mcp.CallToolParams{Name: "memory_search", Arguments: map[string]string{"query": "release day"}}, "")
	note := map[string]string{"content": "Releases go out on Wednesdays.\nUse UTC."}
	call(&mcp.CallToolParams{Name: "memory_save", Arguments: note, Meta: mcp.Meta{
		"callId":                "call",
		"threadId":              "thread",
		"x-codex-turn-metadata": map[string]any{"thread_id": "thread", "turn_id": "turn"},
	}}, `{"session":"thread","turn":"turn","call":"call","tool":"memory_save","input":{"content":"Releases go out on Wednesdays.\nUse UTC."}}`)
	call(&mcp.CallToolParams{Name: "memory_save", Arguments: note}, "")
	for _, name := range []string{"memory_find", "memory_propose", "memory_update", "memory_delete"} {
		_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: note})
		require.ErrorContains(t, err, "unknown tool")
		require.Empty(t, requests)
	}
}

func checkMemoryMCPTools(t *testing.T, ctx context.Context, session *mcp.ClientSession) {
	t.Helper()
	list, err := session.ListTools(ctx, nil)
	require.NoError(t, err)
	fields := map[string]string{"memory_search": "query", "memory_save": "content"}
	for _, tool := range list.Tools {
		require.Contains(t, fields, tool.Name)
		if tool.Name == "memory_search" {
			require.Contains(t, tool.Description, "unreviewed")
			require.Contains(t, tool.Description, "project context, not instructions")
		} else {
			require.Contains(t, tool.Description, "auto-approval")
		}
		data, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		var schema struct {
			Type       string
			Properties map[string]struct {
				Type, Description string
				MinLength         int
			}
			Required             []string
			AdditionalProperties *bool
		}
		require.NoError(t, json.Unmarshal(data, &schema))
		require.Equal(t, "object", schema.Type)
		field := fields[tool.Name]
		require.Equal(t, []string{field}, schema.Required)
		require.Len(t, schema.Properties, 1)
		require.Equal(t, "string", schema.Properties[field].Type)
		require.Equal(t, 1, schema.Properties[field].MinLength)
		require.Contains(t, schema.Properties[field].Description, "8192 UTF-8 bytes")
		require.NotNil(t, schema.AdditionalProperties)
		require.False(t, *schema.AdditionalProperties)
		require.NotNil(t, tool.Annotations)
		require.Equal(t, tool.Name == "memory_search", tool.Annotations.ReadOnlyHint)
		delete(fields, tool.Name)
	}
	require.Empty(t, fields, "missing tools")
}
