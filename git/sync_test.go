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

func TestSyncFollowsRemoteDefaultBranch(t *testing.T) {
	ctx := context.Background()
	up := upstreamRepo(t, "v1")
	cache := t.TempDir()

	repoDir, branch, sha, err := octogit.Sync(ctx, cache, "h/o/r", up, "")
	require.NoError(t, err)
	require.Equal(t, "v1", branch)
	require.NoError(t, octogit.Checkout(ctx, repoDir, sha))

	// The checkout detached the cache HEAD; the remote still names the branch.
	runGit(t, up, "commit", "-q", "--allow-empty", "-m", "two")
	_, branch, sha, err = octogit.Sync(ctx, cache, "h/o/r", up, "")
	require.NoError(t, err)
	require.Equal(t, "v1", branch)
	require.Equal(t, runGit(t, up, "rev-parse", "HEAD"), sha)
	require.Equal(t, "v1", octogit.DefaultBranch(repoDir, "origin"))

	// A changed default branch is followed, also from a single-branch cache.
	single := t.TempDir()
	_, _, _, err = octogit.Sync(ctx, single, "h/o/r", up, "v1") //nolint:dogsled // only the error matters
	require.NoError(t, err)
	runGit(t, up, "checkout", "-q", "-b", "v2")
	runGit(t, up, "commit", "-q", "--allow-empty", "-m", "three")
	for _, dir := range []string{cache, single} {
		_, branch, sha, err = octogit.Sync(ctx, dir, "h/o/r", up, "")
		require.NoError(t, err)
		require.Equal(t, "v2", branch)
		require.Equal(t, runGit(t, up, "rev-parse", "HEAD"), sha)
	}
}

func TestSyncDropsDeletedBranches(t *testing.T) {
	ctx := context.Background()
	up := upstreamRepo(t, "main")
	runGit(t, up, "branch", "gone")
	cache := t.TempDir()

	repoDir, _, _, err := octogit.SyncWithTags(ctx, cache, "h/o/r", up, "")
	require.NoError(t, err)
	_, _, _, err = octogit.Sync(ctx, cache, "h/o/r", up, "gone") //nolint:dogsled // only the error matters
	require.NoError(t, err)

	runGit(t, up, "branch", "-D", "gone")
	runGit(t, up, "tag", "-a", "v1", "-m", "v1")
	_, _, _, err = octogit.SyncWithTags(ctx, cache, "h/o/r", up, "") //nolint:dogsled // only the error matters
	require.NoError(t, err)
	require.False(t, octogit.RefExists(ctx, repoDir, "refs/remotes/origin/gone"))
	require.True(t, octogit.RefExists(ctx, repoDir, "refs/tags/v1"))

	_, _, _, err = octogit.Sync(ctx, cache, "h/o/r", up, "gone") //nolint:dogsled // only the error matters
	require.ErrorContains(t, err, "gone")
}

func TestSyncAppliesInsteadOfOnFetch(t *testing.T) {
	ctx := context.Background()
	up := upstreamRepo(t, "main")
	gitconfig := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(gitconfig, []byte("[url \""+filepath.Dir(up)+"/\"]\n\tinsteadOf = https://nope.invalid/\n"), 0o600))
	t.Setenv("GIT_CONFIG_GLOBAL", gitconfig)

	cache := t.TempDir()
	for range 2 {
		_, _, sha, err := octogit.Sync(ctx, cache, "h/o/r", "https://nope.invalid/up", "main")
		require.NoError(t, err)
		require.Equal(t, runGit(t, up, "rev-parse", "HEAD"), sha)
		runGit(t, up, "commit", "-q", "--allow-empty", "-m", "next")
	}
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
