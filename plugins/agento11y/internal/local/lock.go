package local

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/filelock"
)

// acquireDaemonLock takes the lock that serialises daemon starts under dir.
// It waits for a concurrent EnsureRunning to finish rather than failing, so
// the caller that loses the race sees the daemon the winner started. The wait
// ends with ctx's error when ctx ends first.
func acquireDaemonLock(ctx context.Context, dir string) (*filelock.Lock, error) {
	path := filepath.Join(dir, LockFile)
	lock, err := filelock.AcquireContext(ctx, path)
	if err != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("wait for another start to release %s: %w", path, err)
	}
	return lock, err
}

// serveLockRetry is how long tryServeLock retries a busy serve lock, and
// serveLockPoll is how often. serveLockHeld and removeStaleStatus hold the
// lock for a moment only, so a lock that stays busy this long has a receiver.
const (
	serveLockRetry = 50 * time.Millisecond
	serveLockPoll  = 5 * time.Millisecond
)

// tryServeLock takes dir's serve lock. It does not wait for a receiver, but
// it retries for serveLockRetry, so another process that checks the lock at
// the same moment does not count as a receiver.
func tryServeLock(dir string) (*filelock.Lock, error) {
	path := filepath.Join(dir, ServeLockFile)
	deadline := time.Now().Add(serveLockRetry)
	for {
		lock, err := filelock.Acquire(path, false)
		if !errors.Is(err, filelock.ErrBusy) || !time.Now().Before(deadline) {
			return lock, err
		}
		time.Sleep(serveLockPoll)
	}
}

// acquireServeLock takes the lock a receiver holds for as long as it serves
// dir. It does not wait for a receiver: a second receiver on the same store
// must fail.
func acquireServeLock(dir string) (*filelock.Lock, error) {
	lock, err := tryServeLock(dir)
	if errors.Is(err, filelock.ErrBusy) {
		return nil, fmt.Errorf("another receiver serves %s", dir)
	}
	return lock, err
}

// serveLockHeld reports whether a receiver serves dir. It takes the serve
// lock and releases it at once. An error other than a busy lock counts as
// not held.
func serveLockHeld(dir string) bool {
	lock, err := tryServeLock(dir)
	if err != nil {
		return errors.Is(err, filelock.ErrBusy)
	}
	lock.Release()
	return false
}
