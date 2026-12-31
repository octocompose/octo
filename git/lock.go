package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
// nothing to reap. Linked worktrees share one lock, as they share their refs.
// A reader of a git dir it cannot write goes without: it could not lock out a
// writer there anyway.
func lockRepo(ctx context.Context, dir string, shared bool) (func() error, error) {
	if dir == "" {
		return nil, fmt.Errorf("locking: repository directory is required")
	}

	gitDir, err := commonGitDir(dir)
	if err != nil {
		return nil, err
	}
	lockPath := dir + ".lock"
	if gitDir != "" {
		lockPath = filepath.Join(gitDir, "octo.lock")
	}

	return lockFile(ctx, lockPath, shared)
}

func lockFile(ctx context.Context, lockPath string, shared bool) (func() error, error) {
	file := flock.New(lockPath)

	var (
		ok  bool
		err error
	)
	if shared {
		ok, err = file.TryRLockContext(ctx, lockRetry)
	} else {
		ok, err = file.TryLockContext(ctx, lockRetry)
	}
	if shared && (errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)) {
		_ = file.Close()
		return func() error { return nil }, nil
	}
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("waiting for %s: %w", lockPath, err)
	}
	if !ok {
		_ = file.Close()
		return nil, fmt.Errorf("waiting for %s: not acquired", lockPath)
	}

	return func() error {
		err := file.Unlock()
		if err != nil {
			return fmt.Errorf("releasing %s: %w", lockPath, err)
		}

		return file.Close()
	}, nil
}

// commonGitDir returns the git dir of the repository containing dir, the main
// repository's for a linked worktree, or "" when dir is in no repository.
func commonGitDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	_, headErr := os.Stat(filepath.Join(abs, "HEAD"))
	_, objectsErr := os.Stat(filepath.Join(abs, "objects"))
	if headErr == nil && objectsErr == nil {
		return abs, nil
	}

	for d := abs; ; d = filepath.Dir(d) {
		dotGit := filepath.Join(d, ".git")
		info, err := os.Stat(dotGit)
		if err != nil {
			if filepath.Dir(d) == d {
				return "", nil
			}
			continue
		}
		if info.IsDir() {
			return dotGit, nil
		}

		data, err := os.ReadFile(dotGit) //nolint:gosec // the repository's own .git file
		if err != nil {
			return "", err
		}
		target, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
		if !ok {
			return "", fmt.Errorf("%s names no gitdir", dotGit)
		}
		gitDir := resolveFrom(d, strings.TrimSpace(target))
		common, err := os.ReadFile(filepath.Join(gitDir, "commondir")) //nolint:gosec // the repository's own git dir
		if errors.Is(err, fs.ErrNotExist) {
			return gitDir, nil
		}
		if err != nil {
			return "", err
		}

		return resolveFrom(gitDir, strings.TrimSpace(string(common))), nil
	}
}

func resolveFrom(base string, target string) string {
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}

	return filepath.Join(base, target)
}

// lockRepoWait is lockRepo's exclusive form for writers that take no context.
func lockRepoWait(dir string, timeout time.Duration) (func() error, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	return lockRepo(ctx, dir, false)
}
