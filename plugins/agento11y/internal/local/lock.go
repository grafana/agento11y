package local

import (
	"path/filepath"

	"github.com/grafana/agento11y/plugins/agento11y/internal/filelock"
)

// acquireDaemonLock takes the lock that serialises daemon starts under dir.
// It waits for a concurrent EnsureRunning to finish rather than failing, so
// the caller that loses the race sees the daemon the winner started.
func acquireDaemonLock(dir string) (*filelock.Lock, error) {
	return filelock.Acquire(filepath.Join(dir, LockFile), true)
}
