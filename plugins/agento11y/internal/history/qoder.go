package history

import (
	"os"
	"path/filepath"

	qoderidentity "github.com/grafana/agento11y/plugins/agento11y/internal/agents/qoder/identity"
)

func init() {
	Register(AgentSpec{
		ID:          AgentQoder,
		DisplayName: "Qoder",
	}, func() Importer {
		imp := &claudeImporter{
			id:        AgentQoder,
			provider:  qoderidentity.Provider,
			normalize: qoderidentity.NormalizeRequestIDs,
			// Qoder has no Claude Code account files; never read another
			// host's credentials for an end-user id.
			userID: func() string { return "" },
			// Qoder omits requestId; every content-block line of one model
			// request shares the Anthropic message id instead.
			requestMarker: []byte(`"message":{"id":"`),
		}
		if home, err := os.UserHomeDir(); err == nil {
			imp.roots = []string{filepath.Join(home, ".qoder", "projects")}
		}
		return imp
	})
}