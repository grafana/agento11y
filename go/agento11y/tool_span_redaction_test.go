package agento11y

import (
	"context"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// toolSpanLeakMarker stands in for a recognized secret. The generation
// sanitizer below removes it from generation content. With that sanitizer
// configured, the same marker must not be stored on a tool-execution span.
const toolSpanLeakMarker = "toolspan-leak-marker"

func TestToolExecutionSpanOmitsSanitizedContent(t *testing.T) {
	t.Run("default capture", func(t *testing.T) {
		assertToolSpanOmitsMarker(t, toolSpanCase{
			mode: ContentCaptureModeDefault,
		})
	})
	t.Run("default capture title from context", func(t *testing.T) {
		assertToolSpanOmitsMarker(t, toolSpanCase{
			mode:       ContentCaptureModeDefault,
			titleInCtx: true,
		})
	})
	t.Run("default capture opted into tool content", func(t *testing.T) {
		assertToolSpanOmitsMarker(t, toolSpanCase{
			mode:           ContentCaptureModeDefault,
			includeContent: true,
			withPayload:    true,
		})
	})
	t.Run("full capture", func(t *testing.T) {
		assertToolSpanOmitsMarker(t, toolSpanCase{
			mode:        ContentCaptureModeFull,
			withPayload: true,
		})
	})
}

type toolSpanCase struct {
	mode           ContentCaptureMode
	includeContent bool
	titleInCtx     bool
	withPayload    bool
}

func assertToolSpanOmitsMarker(t *testing.T, tc toolSpanCase) {
	t.Helper()

	client, recorder, _ := newTestClient(t, Config{
		ContentCapture:      tc.mode,
		GenerationSanitizer: generationSanitizerStrippingToolSpanMarker,
	})

	title := "title " + toolSpanLeakMarker
	ctx := context.Background()
	start := ToolExecutionStart{
		ToolName:         "lookup",
		ToolCallID:       "call-1",
		ToolDescription:  "description " + toolSpanLeakMarker,
		ExecutionKind:    ToolExecutionKindLoadSkill,
		SkillName:        "demo-skill",
		SkillDescription: "skill " + toolSpanLeakMarker,
		IncludeContent:   tc.includeContent,
	}
	if tc.titleInCtx {
		ctx = WithConversationTitle(ctx, title)
	} else {
		start.ConversationTitle = title
	}

	_, rec := client.StartToolExecution(ctx, start)
	if tc.withPayload {
		rec.SetResult(ToolExecutionEnd{
			Arguments: "arguments " + toolSpanLeakMarker,
			Result:    "result " + toolSpanLeakMarker,
		})
	}
	rec.End()

	span := onlyToolSpan(t, recorder.Ended())
	if leaked := toolSpanLeakSites(span); len(leaked) > 0 {
		t.Fatalf("tool span stored unsanitized content at %s", strings.Join(leaked, ", "))
	}
}

func generationSanitizerStrippingToolSpanMarker(g Generation) Generation {
	g.SystemPrompt = stripToolSpanLeakMarker(g.SystemPrompt)
	g.ConversationTitle = stripToolSpanLeakMarker(g.ConversationTitle)
	g.CallError = stripToolSpanLeakMarker(g.CallError)
	g.Input = stripToolSpanLeakMarkerMessages(g.Input)
	g.Output = stripToolSpanLeakMarkerMessages(g.Output)
	for i := range g.Tools {
		g.Tools[i].Name = stripToolSpanLeakMarker(g.Tools[i].Name)
		g.Tools[i].Description = stripToolSpanLeakMarker(g.Tools[i].Description)
		g.Tools[i].Type = stripToolSpanLeakMarker(g.Tools[i].Type)
		g.Tools[i].InputSchema = stripToolSpanLeakMarkerBytes(g.Tools[i].InputSchema)
	}
	for i := range g.Artifacts {
		g.Artifacts[i].Name = stripToolSpanLeakMarker(g.Artifacts[i].Name)
		g.Artifacts[i].ContentType = stripToolSpanLeakMarker(g.Artifacts[i].ContentType)
		g.Artifacts[i].URI = stripToolSpanLeakMarker(g.Artifacts[i].URI)
		g.Artifacts[i].Payload = stripToolSpanLeakMarkerBytes(g.Artifacts[i].Payload)
	}
	if g.Metadata != nil {
		g.Metadata = stripToolSpanLeakMarkerMetadata(g.Metadata)
	}
	return g
}

func stripToolSpanLeakMarkerMessages(messages []Message) []Message {
	for i := range messages {
		messages[i].Name = stripToolSpanLeakMarker(messages[i].Name)
		for j := range messages[i].Parts {
			part := &messages[i].Parts[j]
			part.Text = stripToolSpanLeakMarker(part.Text)
			part.Thinking = stripToolSpanLeakMarker(part.Thinking)
			if part.ToolCall != nil {
				part.ToolCall.ID = stripToolSpanLeakMarker(part.ToolCall.ID)
				part.ToolCall.Name = stripToolSpanLeakMarker(part.ToolCall.Name)
				part.ToolCall.InputJSON = stripToolSpanLeakMarkerBytes(part.ToolCall.InputJSON)
			}
			if part.ToolResult != nil {
				part.ToolResult.ToolCallID = stripToolSpanLeakMarker(part.ToolResult.ToolCallID)
				part.ToolResult.Name = stripToolSpanLeakMarker(part.ToolResult.Name)
				part.ToolResult.Content = stripToolSpanLeakMarker(part.ToolResult.Content)
				part.ToolResult.ContentJSON = stripToolSpanLeakMarkerBytes(part.ToolResult.ContentJSON)
			}
			if part.Media != nil {
				part.Media.URL = stripToolSpanLeakMarker(part.Media.URL)
				part.Media.Name = stripToolSpanLeakMarker(part.Media.Name)
			}
		}
	}
	return messages
}

func stripToolSpanLeakMarkerMetadata(metadata map[string]any) map[string]any {
	out := make(map[string]any, len(metadata))
	for key, value := range metadata {
		out[stripToolSpanLeakMarker(key)] = stripToolSpanLeakMarkerValue(value)
	}
	return out
}

func stripToolSpanLeakMarkerValue(value any) any {
	switch typed := value.(type) {
	case string:
		return stripToolSpanLeakMarker(typed)
	case []byte:
		return stripToolSpanLeakMarkerBytes(typed)
	case map[string]any:
		return stripToolSpanLeakMarkerMetadata(typed)
	case []any:
		out := make([]any, len(typed))
		for i := range typed {
			out[i] = stripToolSpanLeakMarkerValue(typed[i])
		}
		return out
	default:
		return value
	}
}

func stripToolSpanLeakMarker(value string) string {
	return strings.ReplaceAll(value, toolSpanLeakMarker, "redacted")
}

func stripToolSpanLeakMarkerBytes(value []byte) []byte {
	return []byte(stripToolSpanLeakMarker(string(value)))
}

func toolSpanLeakSites(span sdktrace.ReadOnlySpan) []string {
	var leaked []string
	if strings.Contains(span.Name(), toolSpanLeakMarker) {
		leaked = append(leaked, "span name")
	}
	if strings.Contains(span.Status().Description, toolSpanLeakMarker) {
		leaked = append(leaked, "status")
	}
	for _, attr := range span.Attributes() {
		if strings.Contains(attr.Value.Emit(), toolSpanLeakMarker) || strings.Contains(string(attr.Key), toolSpanLeakMarker) {
			leaked = append(leaked, string(attr.Key))
		}
	}
	for _, event := range span.Events() {
		if strings.Contains(event.Name, toolSpanLeakMarker) {
			leaked = append(leaked, "event "+event.Name)
		}
		for _, attr := range event.Attributes {
			if strings.Contains(attr.Value.Emit(), toolSpanLeakMarker) || strings.Contains(string(attr.Key), toolSpanLeakMarker) {
				leaked = append(leaked, "event "+event.Name+" "+string(attr.Key))
			}
		}
	}
	return leaked
}
