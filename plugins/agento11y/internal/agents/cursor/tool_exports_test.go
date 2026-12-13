package cursor

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestHookToolExportsWithoutCompactionMatchMain(t *testing.T) {
	for _, id := range []string{"", "Nordwind"} {
		t.Run("promptID="+id, func(t *testing.T) { checkToolExports(t, id) })
	}
}

func checkToolExports(t *testing.T, promptID string) {
	h := newLinkHarness(t, "Acme")
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = tp.Shutdown(context.Background())
	})
	tool := func(call, at string) {
		h.send(map[string]any{"hook_event_name": "preToolUse", "generation_id": h.conv, "tool_name": "Lumen", "tool_use_id": call, "model": "Birke", "timestamp": at})
		h.send(map[string]any{"hook_event_name": "postToolUse", "generation_id": h.conv, "tool_name": "Lumen", "tool_use_id": call, "tool_input": map[string]string{"item": call}, "tool_output": "Acme", "timestamp": at})
	}
	h.send(map[string]any{"hook_event_name": "beforeSubmitPrompt", "generation_id": promptID, "prompt": "Birke", "timestamp": "2026-11-21T09:00:00Z"})
	tool("Birke", "2026-11-21T09:00:01Z")
	h.send(map[string]any{"hook_event_name": "afterAgentResponse", "generation_id": "Nordwind", "text": "Lumen", "timestamp": "2026-11-21T09:00:02Z"})
	tool("Nordwind", "2026-11-21T09:00:03Z")
	h.send(map[string]any{"hook_event_name": "stop", "generation_id": "Nordwind", "status": "completed", "model": "Lumen", "timestamp": "2026-11-21T09:00:04Z"})
	tool("Lumen", "2026-11-21T09:00:05Z")
	h.sessionEnd("2026-11-21T09:01:00Z")
	// The expected exports below were checked against origin/main. Only
	// the generated trace and span IDs vary between executions.
	order, gens, counts := h.exported()
	if !reflect.DeepEqual(order, []string{"Nordwind", "Acme"}) || counts["Nordwind"] != 1 || counts["Acme"] != 1 {
		t.Errorf("generation IDs %v, counts %v", order, counts)
	}
	turn, tools := gens["Nordwind"], gens["Acme"]
	// When the prompt names the turn, main routes both early tools
	// to it. Otherwise they stay with the late tool under Acme.
	wantStart := "2026-11-21T09:00:02Z"
	wantToolStart := "2026-11-21T09:00:01Z"
	owners := map[string]string{"Birke": "Acme", "Nordwind": "Acme", "Lumen": "Acme"}
	if promptID != "" {
		wantStart = "2026-11-21T09:00:00Z"
		wantToolStart = "2026-11-21T09:00:05Z"
		owners["Birke"], owners["Nordwind"] = promptID, promptID
	}
	if turn["started_at"] != wantStart || turn["stop_reason"] != "completed" || turn["response_model"] != "Lumen" ||
		tools["started_at"] != wantToolStart || tools["stop_reason"] != "aborted" || tools["response_model"] != "Birke" {
		t.Errorf("unexpected generation fields: %v", gens)
	}
	// The wire encoder base64-encodes tool JSON bytes.
	type object = map[string]any
	message := func(role, kind string, content any) object {
		return object{"role": "MESSAGE_ROLE_" + role, "parts": []any{object{kind: content}}}
	}
	for _, id := range order {
		var input, output []object
		if id == promptID {
			input = append(input, message("USER", "text", "Birke"))
		}
		for _, call := range []string{"Birke", "Nordwind", "Lumen"} {
			if owners[call] != id {
				continue
			}
			output = append(output, message("ASSISTANT", "tool_call", object{"name": "Lumen", "id": call, "input_json": []byte(`{"item":"` + call + `"}`)}))
			input = append(input, message("TOOL", "tool_result", object{"name": "Lumen", "tool_call_id": call, "content_json": []byte(`"Acme"`)}))
		}
		if id == "Nordwind" {
			output = append(output, message("ASSISTANT", "text", "Lumen"))
		}
		for field, want := range map[string][]object{"input": input, "output": output} {
			gotJSON, _ := json.Marshal(gens[id][field])
			wantJSON, _ := json.Marshal(want)
			if string(gotJSON) != string(wantJSON) {
				t.Errorf("%s %s = %s, want %s", id, field, gotJSON, wantJSON)
			}
		}
	}
	var calls []string
	for _, span := range recorder.Ended() {
		if !strings.HasPrefix(span.Name(), "execute_tool ") {
			continue
		}
		attrs := map[string]string{}
		for _, kv := range span.Attributes() {
			attrs[string(kv.Key)] = kv.Value.AsString()
		}
		id := attrs["gen_ai.tool.call.id"]
		calls = append(calls, id)
		if span.Parent().SpanID().String() != gens[owners[id]]["span_id"] || span.Name() != "execute_tool Lumen" ||
			attrs["gen_ai.tool.call.arguments"] != `{"item":"`+id+`"}` || attrs["gen_ai.tool.call.result"] != `"Acme"` {
			t.Errorf("unexpected tool span %s under %s: %v", id, span.Parent().SpanID(), attrs)
		}
	}
	if !reflect.DeepEqual(calls, []string{"Birke", "Nordwind", "Lumen"}) {
		t.Errorf("tool spans %v", calls)
	}
}

// Main has no turn fragment to emit when only stop supplies an ID.
func TestHookStopAloneWithoutCompactionMatchesMain(t *testing.T) {
	h := newLinkHarness(t, "Acme")
	h.send(map[string]any{"hook_event_name": "beforeSubmitPrompt", "prompt": "Birke"})
	h.stop("Nordwind", "2026-11-21T09:00")
	if len(h.generations) != 0 {
		t.Fatalf("stop fabricated a generation: %v", h.generations)
	}
}

// The conversation ID can be reused on every sweep of a reopened chat.
func TestHookRepeatedToolSweepsWithoutCompactionMatchMain(t *testing.T) {
	h := newLinkHarness(t, "Acme")
	h.turn("Birke", "2026-11-21T09:00")
	for _, id := range []string{"Lumen", "Nordwind"} {
		h.send(map[string]any{"hook_event_name": "postToolUse", "generation_id": "Acme", "tool_name": id, "tool_use_id": id})
		h.sessionEnd("2026-11-21T09:01:00Z")
	}
	h.send(map[string]any{"hook_event_name": "postToolUse", "generation_id": "Birke", "tool_name": "Acme", "tool_use_id": "Lumen"})
	h.sessionEnd("2026-11-21T09:02:00Z")
	_, _, counts := h.exported()
	if counts["Acme"] != 2 || counts["Birke"] != 2 {
		t.Fatalf("generation counts %v", counts)
	}
}

func TestHookMetadataOnlyErrorWithoutCompactionMatchesMain(t *testing.T) {
	h := newLinkHarness(t, "Acme")
	t.Setenv("SIGIL_CONTENT_CAPTURE_MODE", "metadata_only")
	h.submit("Birke", "2026-11-21T09:00")
	h.send(map[string]any{"hook_event_name": "stop", "generation_id": "Birke", "status": "error", "error": "429 Nordwind invoice"})
	raw, _ := json.Marshal(h.generations)
	if !strings.Contains(string(raw), "rate_limit") || strings.Contains(string(raw), "Nordwind invoice") {
		t.Fatalf("expected only the error category, got %s", raw)
	}
}
