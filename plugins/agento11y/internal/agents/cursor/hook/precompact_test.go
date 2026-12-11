package hook

import (
	"encoding/json"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
)

// The preCompact fields as Cursor documents them, including a count sent as a
// float, which must not fail the decode.
func TestPayload_PreCompactFields(t *testing.T) {
	raw := `{"hook_event_name":"preCompact","conversation_id":"conv","generation_id":"gen","model":"gpt-5",` +
		`"trigger":"manual","context_usage_percent":87.25,"context_tokens":174500.0,"context_window_size":200000,` +
		`"message_count":42,"messages_to_compact":36,"is_first_compaction":true}`
	var p Payload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	if p.Trigger != "manual" || resolvedModel(p) != "gpt-5" {
		t.Errorf("trigger=%q model=%q", p.Trigger, resolvedModel(p))
	}
	for name, got := range map[string]*float64{
		"context_usage_percent": p.ContextUsagePercent,
		"context_tokens":        p.ContextTokens,
		"context_window_size":   p.ContextWindowSize,
		"message_count":         p.MessageCount,
		"messages_to_compact":   p.MessagesToCompact,
	} {
		if got == nil {
			t.Errorf("%s not decoded", name)
		}
	}
	if *p.ContextUsagePercent != 87.25 || *p.ContextTokens != 174500 || *p.MessagesToCompact != 36 {
		t.Errorf("values = %v %v %v", *p.ContextUsagePercent, *p.ContextTokens, *p.MessagesToCompact)
	}

	in := compactionInputs(p, nil, config.Config{ContentCapture: agento11y.ContentCaptureModeFull})
	if in.GenerationID != "gen" || in.Trigger != "manual" || in.Model != "gpt-5" {
		t.Errorf("inputs = %+v", in)
	}
}
