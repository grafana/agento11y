package fragment

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/xdg"
)

const (
	agentSubdir    = "cursor"
	fragmentPrefix = "gen-"
	// compactionPrefix marks a compaction whose export has not been
	// confirmed. It is not a fragment, so the fragment sweep never sees it.
	compactionPrefix = "compaction-"
	fragmentSuffix   = ".json"
)

// StateRoot returns the root state directory for the cursor adapter.
// Scoped under the shared agento11y state root so agent data layouts can
// evolve independently.
func StateRoot() string {
	return filepath.Join(xdg.AppStateRoot(), agentSubdir)
}

// ConversationDir is the directory holding all fragments for one conversation.
// The conversation ID is routed through xdg.SafeComponent so a malformed
// payload can't escape the state root via "../" or embedded separators.
func ConversationDir(conversationID string) string {
	return filepath.Join(StateRoot(), xdg.SafeComponent(conversationID))
}

// SessionFilePath is where session metadata is stored after sessionStart.
func SessionFilePath(conversationID string) string {
	return filepath.Join(ConversationDir(conversationID), "session.json")
}

// FragmentFilePath is the JSON file for one accumulating generation. The
// generation ID is sanitised the same way as the conversation ID.
func FragmentFilePath(conversationID, generationID string) string {
	return filepath.Join(
		ConversationDir(conversationID),
		fragmentPrefix+xdg.SafeComponent(generationID)+fragmentSuffix,
	)
}

// ParseFragmentFilename returns the safe-component slug between
// fragmentPrefix and fragmentSuffix, or "" if the entry isn't a fragment.
//
// The returned slug is NOT the original generation ID — FragmentFilePath
// routes IDs through xdg.SafeComponent, which is not reversible. Callers
// that need the original ID must read it from the fragment JSON
// (see ListFragmentIDs).
func ParseFragmentFilename(entry string) string {
	if !strings.HasPrefix(entry, fragmentPrefix) || !strings.HasSuffix(entry, fragmentSuffix) {
		return ""
	}
	return entry[len(fragmentPrefix) : len(entry)-len(fragmentSuffix)]
}

// CompactionFilePath is where a compaction waits until its export is
// confirmed. The id is sanitised the same way as a generation ID.
func CompactionFilePath(conversationID, compactionID string) string {
	return filepath.Join(
		ConversationDir(conversationID),
		compactionPrefix+xdg.SafeComponent(compactionID)+fragmentSuffix,
	)
}

// CompactionFilePaths lists the compactions in a conversation whose export
// is not confirmed yet, sorted by name. A missing or unreadable directory
// gives none.
func CompactionFilePaths(conversationID string) []string {
	entries, err := os.ReadDir(ConversationDir(conversationID))
	if err != nil {
		return nil
	}
	var paths []string
	for _, e := range entries {
		if e.IsDir() || !isCompactionFilename(e.Name()) {
			continue
		}
		paths = append(paths, filepath.Join(ConversationDir(conversationID), e.Name()))
	}
	return paths
}

// isCompactionFilename reports whether entry is a saved compaction record.
func isCompactionFilename(entry string) bool {
	return strings.HasPrefix(entry, compactionPrefix) && strings.HasSuffix(entry, fragmentSuffix)
}
