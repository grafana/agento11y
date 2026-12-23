// Package identity holds the Qoder seams shared by the live hook adapter and
// the history importer. It stays free of the launcher dependencies the qoder
// root package carries, so the history package can import it without a cycle.
package identity

import (
	"encoding/json"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
)

// AgentName is the default agent identity Qoder adapters report.
const AgentName = "qoder"

// Provider maps a transcript model name to the exported provider. Qoder's
// gateway reports opaque model names ("mode-<hash>"); recognizable names
// still resolve to their real vendor.
func Provider(model string) string {
	if p := mapperutil.InferProvider(model); p != "" {
		return p
	}
	return AgentName
}

// NormalizeRequestIDs fills the requestId Qoder omits from the Anthropic
// message id ("chatcmpl-<uuid>"), which every content-block line of one model
// request shares. Without it Coalesce treats each block line as its own
// request and live export drops every line but the terminal one.
func NormalizeRequestIDs(lines []transcript.Line) {
	for i := range lines {
		line := &lines[i]
		if line.Type != "assistant" || line.RequestID != "" {
			continue
		}
		var msg struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(line.Message, &msg) == nil && msg.ID != "" {
			line.RequestID = msg.ID
		}
	}
}
