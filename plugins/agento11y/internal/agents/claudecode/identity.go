package claudecode

import (
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/state"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode/userid"
)

// Identity selects which agent a Claude-Code-shaped hook pipeline reports.
// The zero value must reproduce the claude-code adapter byte-for-byte; hosts
// that share Claude Code's hook and transcript format set the seams instead
// of forking the pipeline. The claudecode package stays host-agnostic: no
// consumer-specific code belongs here.
type Identity struct {
	// Name is the default agent identity; AGENTO11Y_AGENT_NAME still overrides
	// it per run. Blank means AgentName.
	Name string
	// Provider maps a transcript model name to the exported model provider.
	// nil means "anthropic" for every model.
	Provider func(model string) string
	// NormalizeLines adapts raw transcript lines in place before coalescing
	// (e.g. a host that omits requestId). nil leaves lines untouched.
	NormalizeLines func([]transcript.Line)
	// UserID resolves the end-user id. nil reads the Claude Code account
	// files, which only exist for that host.
	UserID func() string
}

func (id Identity) normalized() Identity {
	if id.Name == "" {
		id.Name = AgentName
	}
	if id.Provider == nil {
		id.Provider = func(string) string { return "anthropic" }
	}
	if id.UserID == nil {
		id.UserID = userid.Resolve
	}
	return id
}

func (id Identity) store() state.Store {
	return state.Store{DirName: id.Name}
}

func (id Identity) instrumentationName() string {
	return "agento11y." + id.Name
}