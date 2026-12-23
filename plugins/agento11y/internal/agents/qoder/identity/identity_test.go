package identity

import (
	"encoding/json"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
)

func TestProvider(t *testing.T) {
	cases := map[string]string{
		"mode-a4b81bd882fe493cbbdc1326291bd6ef": "qoder",
		"":                                      "qoder",
		"claude-sonnet-4-20250514":              "anthropic",
		"gpt-5":                                 "openai",
	}
	for model, want := range cases {
		if got := Provider(model); got != want {
			t.Errorf("provider(%q) = %q, want %q", model, got, want)
		}
	}
}

func TestNormalizeRequestIDs(t *testing.T) {
	lines := []transcript.Line{
		{Type: "user", Message: json.RawMessage(`{"role":"user","content":"hi"}`)},
		{Type: "assistant", Message: json.RawMessage(`{"id":"chatcmpl-1","content":[{"type":"text","text":"a"}]}`)},
		{Type: "assistant", Message: json.RawMessage(`{"id":"chatcmpl-1","content":[{"type":"tool_use","id":"tu1"}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`)},
		{Type: "assistant", RequestID: "req-existing", Message: json.RawMessage(`{"id":"chatcmpl-2"}`)},
		{Type: "assistant", Message: json.RawMessage(`{"content":[]}`)},
		{Type: "assistant", Message: json.RawMessage(`not json`)},
	}
	NormalizeRequestIDs(lines)
	want := []string{"", "chatcmpl-1", "chatcmpl-1", "req-existing", "", ""}
	for i, w := range want {
		if lines[i].RequestID != w {
			t.Errorf("lines[%d].RequestID = %q, want %q", i, lines[i].RequestID, w)
		}
	}
}