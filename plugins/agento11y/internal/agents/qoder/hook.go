// Package qoder implements the Qoder agent adapter. Qoder writes
// Claude-Code-shaped hooks and transcripts, so it reuses that pipeline
// through claudecode.Identity rather than forking it.
package qoder

import (
	"context"
	"io"
	"log"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/qoder/identity"
)

// AgentName is the default agent identity this adapter reports.
// AGENTO11Y_AGENT_NAME overrides it per run.
const AgentName = identity.AgentName

// Hook reads a single Qoder hook payload from stdin and processes it through
// the shared Claude-Code-shaped pipeline.
func Hook(ctx context.Context, stdin io.Reader, stdout io.Writer, logger *log.Logger) error {
	return claudecode.Identity{
		Name:           AgentName,
		Provider:       identity.Provider,
		NormalizeLines: identity.NormalizeRequestIDs,
		// Qoder has no Claude Code account files; never read another host's
		// credentials for an end-user id.
		UserID: func() string { return "" },
	}.Hook(ctx, stdin, stdout, logger)
}