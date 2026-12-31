package git_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	octogit "github.com/octocompose/octo/git"
)

// upstreamRepo creates a repo with one commit on branch.
func upstreamRepo(t *testing.T, branch string) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "up")
	require.NoError(t, os.Mkdir(dir, 0o750))
	runGit(t, dir, "init", "-q", "-b", branch)
	configTestRepo(t, dir)
	runGit(t, dir, "commit", "-q", "--allow-empty", "-m", "one")

	return dir
}

func TestLockStaysInsideTheGitDir(t *testing.T) {
	ctx := context.Background()
	dir := upstreamRepo(t, "main")
	sub := filepath.Join(dir, "octo")
	require.NoError(t, os.Mkdir(sub, 0o750))
	require.NoError(t, octogit.AddKey(octogit.Config{Dir: sub}, octogit.Key{Role: "signer", UUID: "s", Version: 1, Pub: newTestIdentity(t).pubLine}))
	require.Equal(t, "?? octo/", runGit(t, dir, "status", "--porcelain"))
	require.NoFileExists(t, sub+".lock")

	parent := filepath.Dir(dir)
	require.NoError(t, os.Chmod(parent, 0o500))       //nolint:gosec // a directory needs its x bit
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) }) //nolint:gosec // restored for cleanup
	_, err := octogit.ResolveRevision(ctx, dir, "HEAD")
	require.NoError(t, err)

	// Reading a repository nobody here can write needs no lock.
	gitDir := filepath.Join(dir, ".git")
	require.NoError(t, os.RemoveAll(filepath.Join(gitDir, "octo.lock")))
	require.NoError(t, os.Chmod(gitDir, 0o500))       //nolint:gosec // a directory needs its x bit
	t.Cleanup(func() { _ = os.Chmod(gitDir, 0o700) }) //nolint:gosec // restored for cleanup
	_, err = octogit.ResolveRevision(ctx, dir, "HEAD")
	require.NoError(t, err)
}

func TestLinkedWorktreeSharesLockAndClones(t *testing.T) {
	ctx := context.Background()
	dir := upstreamRepo(t, "main")
	linked := filepath.Join(filepath.Dir(dir), "linked")
	runGit(t, dir, "worktree", "add", "-q", linked)
	runGit(t, linked, "commit", "-q", "--allow-empty", "-m", "on linked")

	clone := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, octogit.CloneLocal(ctx, linked, clone))
	require.Equal(t, runGit(t, linked, "rev-parse", "HEAD"), runGit(t, clone, "rev-parse", "HEAD"))

	_, err := octogit.ResolveRevision(ctx, linked, "HEAD")
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(dir, ".git", "octo.lock"))
	require.NoFileExists(t, linked+".lock")
}
