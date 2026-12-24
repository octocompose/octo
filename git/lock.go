package git

import (
	"context"
	"fmt"
	"time"

	"github.com/gofrs/flock"
)

const (
	lockRetry = 100 * time.Millisecond
	// lockWait bounds a writer that has no context of its own to inherit.
	lockWait = 5 * time.Second
)

// lockRepo holds the advisory lock guarding dir's git state, exclusive for a
// writer and shared for a reader, and returns its release.
// The kernel drops the lock when the holder dies, so a killed caller leaves
// nothing to reap; the file is the sibling <dir>.lock so git never sees it.
func lockRepo(ctx context.Context, dir string, shared bool) (func() error, error) {
	if dir == "" {
		return nil, fmt.Errorf("locking: repository directory is required")
	}

	file := flock.New(dir + ".lock")

	var (
		ok  bool
		err error
	)
	if shared {
		ok, err = file.TryRLockContext(ctx, lockRetry)
	} else {
		ok, err = file.TryLockContext(ctx, lockRetry)
	}
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("waiting for %s.lock: %w", dir, err)
	}
	if !ok {
		_ = file.Close()
		return nil, fmt.Errorf("waiting for %s.lock: not acquired", dir)
	}

	return func() error {
		err := file.Unlock()
		if err != nil {
			return fmt.Errorf("releasing %s.lock: %w", dir, err)
		}

		return file.Close()
	}, nil
}

// lockRepoWait is lockRepo's exclusive form for writers that take no context.
func lockRepoWait(dir string, timeout time.Duration) (func() error, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	return lockRepo(ctx, dir, false)
}
