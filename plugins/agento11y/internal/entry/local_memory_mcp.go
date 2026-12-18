package entry

import (
	"context"
	"errors"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func runMemoryMCP(ctx context.Context, endpoint string) error {
	if !memorytools.ValidReceiver(endpoint) {
		return errors.New("memory requires a local receiver")
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "agento11y", Version: version}, nil)
	add := func(name, description string, fields ...[2]string) {
		properties := map[string]any{}
		required := make([]string, 0, len(fields))
		for _, field := range fields {
			properties[field[0]] = map[string]string{"type": "string", "description": field[1]}
			required = append(required, field[0])
		}
		server.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: map[string]any{
			"type": "object", "properties": properties, "required": required, "additionalProperties": false,
		}, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: name == memorytools.Find}}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			text, ok := memorytools.Call(ctx, endpoint, name, req.Params.Arguments, req.Params.Meta)
			return &mcp.CallToolResult{IsError: !ok, Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
		})
	}
	add(memorytools.Find, "When a build, test or command fails, check whether an agent already solved the same problem in this project. "+
		"Call once for each failure. Each result names the problem that its fix solved. "+
		"Verify a fix before you apply it. Another agent can save a fix without human review.",
		[2]string{"error", "The failing diagnostic. Include the error code or the failing test name, and the message. " +
			"A fix matches when it has the same code or test name, or the same distinctive words. " +
			"Leave out unrelated output, secrets and personal information. Keep it under 8 KB."})
	add(memorytools.Propose, "After you verify a fix that is not obvious, suggest it for future sessions in this project. "+
		"Skip routine fixes and fixes that memory_find already returned. "+
		"Omit secrets and personal information. The user reviews suggestions, unless auto-approval is on.",
		[2]string{"problem", "The original diagnostic, with its error code or failing test name. " +
			"memory_find compares future failures with this text. Keep it under 8 KB."},
		[2]string{"fix", "The cause, the change that fixed it and how you verified it. Keep it under 8 KB."})
	return server.Run(ctx, &mcp.StdioTransport{})
}
