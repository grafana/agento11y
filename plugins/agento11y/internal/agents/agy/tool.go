package agy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
	"github.com/grafana/agento11y/plugins/agento11y/internal/xdg"
)

// PostToolUse identifies the transcript step containing the result. Only
// identifiers, a digest and timing go to disk, regardless of capture mode.
type execution struct {
	ID, Name  string
	Arguments [32]byte
	End       time.Time
	Failed    bool
	Start     time.Time `json:"-"`
	Result    string    `json:"-"`
}

type session struct {
	Last  int
	Tools map[int]execution `json:",omitempty"`
}

func updateSession(id string, change func(*session, string) error) error {
	path := filepath.Join(xdg.AppStateRoot(), "agy", xdg.SafeComponent(id)+".json")
	return fragmentstore.WithFileLock(path, func() error {
		state, _, err := fragmentstore.ReadJSON[session](path)
		if err != nil {
			return err
		}
		if state == nil {
			state = &session{Last: -1}
		}
		return change(state, path)
	})
}

func digest(args json.RawMessage) [32]byte {
	// The transcript and hook can serialise object keys in different orders.
	var values any
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.UseNumber()
	if err := decoder.Decode(&values); err != nil {
		return sha256.Sum256(args)
	}
	b, _ := json.Marshal(values)
	return sha256.Sum256(b)
}

func rememberTool(e hookEvent) error {
	if e.Tool.ID == "" || e.Tool.Name == "" {
		return nil
	}
	return updateSession(e.Conversation, func(state *session, path string) error {
		if state.Tools == nil {
			state.Tools = map[int]execution{}
		}
		state.Tools[e.StepIndex] = execution{ID: e.Tool.ID, Name: e.Tool.Name, Arguments: digest(e.Tool.Args), End: time.Now().UTC(), Failed: e.Error != ""}
		return fragmentstore.WriteJSON(path, state)
	})
}

func attachExecution(calls []toolCall, rec execution, item step) {
	for i, c := range calls {
		if c.execution == nil && c.Name == rec.Name && digest(c.Args) == rec.Arguments {
			rec.Start = item.Created
			rec.Result = item.Content
			calls[i].execution = &rec
			return
		}
	}
}

func cleanResult(text string) string {
	return mapperutil.BoundText(redact.New().ToolPayload(text), mapperutil.MaxToolResultBytes)
}

// Tool results are input to the following invocation. Spans belong to
// the invocation that requested the execution.
func toolResults(calls []toolCall, mode agento11y.ContentCaptureMode) []agento11y.Message {
	payload := mapperutil.NormalizePayloadContentMode(mode)
	if payload == agento11y.ContentCaptureModeMetadataOnly {
		return nil
	}
	var messages []agento11y.Message
	for _, call := range calls {
		rec := call.execution
		if rec == nil {
			continue
		}
		result := agento11y.ToolResult{ToolCallID: rec.ID, Name: call.Name, IsError: rec.Failed}
		if payload == agento11y.ContentCaptureModeFull {
			result.Content = cleanResult(rec.Result)
		}
		messages = append(messages, agento11y.Message{Role: agento11y.RoleTool, Parts: []agento11y.Part{agento11y.ToolResultPart(result)}})
	}
	return messages
}

func emitExecutions(ctx context.Context, client *agento11y.Client, start agento11y.GenerationStart, calls []toolCall, mode agento11y.ContentCaptureMode) {
	for _, c := range calls {
		rec := c.execution
		if rec == nil {
			continue
		}
		_, span := client.StartToolExecution(ctx, agento11y.ToolExecutionStart{
			ToolName: c.Name, ToolType: "function", ToolCallID: rec.ID,
			ConversationID: start.ConversationID, AgentName: start.AgentName, AgentVersion: start.AgentVersion,
			RequestModel: start.Model.Name, RequestProvider: start.Model.Provider,
			StartedAt: rec.Start, ContentCapture: mode,
		})
		result := agento11y.ToolExecutionEnd{CompletedAt: rec.End}
		if mapperutil.NormalizePayloadContentMode(mode) == agento11y.ContentCaptureModeFull {
			result.Arguments = string(mapperutil.BoundJSON(redact.New().ToolPayloadJSON(c.Args), mapperutil.MaxToolInputBytes))
			result.Result = cleanResult(rec.Result)
		}
		span.SetResult(result)
		if rec.Failed {
			span.SetExecError(errors.New("Antigravity tool execution failed"))
		}
		span.End()
	}
}
