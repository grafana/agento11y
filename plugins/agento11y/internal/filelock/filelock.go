// Package filelock holds an exclusive operating-system file lock. The kernel
// releases the lock when the holding process exits, so a killed process
// cannot leave it behind, unlike the lock files in fragmentstore.
package filelock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// ErrBusy reports that a non-blocking lock request found the lock held by
// another process.
var ErrBusy = errors.New("lock held by another process")

// pollInterval is how often AcquireContext retries a busy lock.
const pollInterval = 20 * time.Millisecond

// AcquireContext takes the lock on path, creating its directory and file when
// they are missing. It retries a busy lock until ctx ends and then returns
// ctx's error.
func AcquireContext(ctx context.Context, path string) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	for {
		lock, err := Acquire(path, false)
		if !errors.Is(err, ErrBusy) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}
