package git_test

import (
	"context"
	"testing"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/stretchr/testify/require"

	octogit "github.com/octocompose/octo/git"
)

// commitFile writes content to f in dir and creates a signed commit on HEAD.
func commitFile(t *testing.T, dir string, id testIdentity, content string, msg string) string {
	t.Helper()

	writeFile(t, dir, "f", content)
	cfg := octogit.Config{Dir: dir}
	sha, err := octogit.CommitSignedWith(context.Background(), cfg, id.signer, authorAt(time.Now()), msg)
	require.NoError(t, err)
	return sha
}

// cloneWork copies srcDir into a fresh work dir and detaches HEAD at srcDir's
// HEAD, mirroring the publish flow's isolated worktree.
func cloneWork(t *testing.T, srcDir string) string {
	t.Helper()

	workDir := t.TempDir() + "/work"
	require.NoError(t, octogit.CloneLocal(context.Background(), srcDir, workDir))
	head, err := octogit.ResolveRevision(context.Background(), srcDir, "HEAD")
	require.NoError(t, err)
	require.NoError(t, octogit.ResetHardTo(context.Background(), workDir, head))
	return workDir
}

func TestPushRefLeaseRejectsMovedBranch(t *testing.T) {
	ctx := context.Background()
	id := newTestIdentity(t)

	srcDir := initTestRepo(t)
	commitFile(t, srcDir, id, "x", "c1")

	bareDir := initTestRepo(t)
	bare, err := git.PlainOpen(bareDir)
	require.NoError(t, err)
	_, err = bare.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{bareDir}})
	require.NoError(t, err)
	src, err := git.PlainOpen(srcDir)
	require.NoError(t, err)
	_, err = src.CreateRemote(&config.RemoteConfig{
		Name: "origin",
		URLs: []string{bareDir},
		Fetch: []config.RefSpec{
			config.RefSpec("+refs/heads/*:refs/remotes/origin/*"),
		},
	})
	require.NoError(t, err)

	// Push 1 from a fresh work clone: creates the publish branch.
	work1 := cloneWork(t, srcDir)
	commitFile(t, work1, id, "y", "c2")
	require.NoError(t, octogit.PushRef(ctx, work1, bareDir, "origin", "HEAD", "pub", true))

	// srcDir fetches: the tracking ref now records push 1.
	require.NoError(t, octogit.Fetch(ctx, srcDir, octogit.FetchOptions{Remote: "origin"}))

	// Someone else moves the publish branch.
	workOther := cloneWork(t, srcDir)
	commitFile(t, workOther, id, "z", "c3")
	require.NoError(t, octogit.PushRef(ctx, workOther, bareDir, "origin", "HEAD", "pub", true))

	// A clone of srcDir still holds the stale tracking ref (srcDir has not
	// fetched since): its lease push must be rejected.
	staleDir := cloneWork(t, srcDir)
	commitFile(t, staleDir, id, "w", "c4")
	err = octogit.PushRef(ctx, staleDir, bareDir, "origin", "HEAD", "pub", true)
	require.ErrorIs(t, err, octogit.ErrLeaseRejected)

	// After a fresh fetch the tracking ref matches the remote: push succeeds.
	require.NoError(t, octogit.Fetch(ctx, srcDir, octogit.FetchOptions{Remote: "origin"}))
	freshDir := cloneWork(t, srcDir)
	commitFile(t, freshDir, id, "v", "c5")
	require.NoError(t, octogit.PushRef(ctx, freshDir, bareDir, "origin", "HEAD", "pub", true))
}

func TestPushRefLeaseRejectsUnseenBranch(t *testing.T) {
	ctx := context.Background()
	id := newTestIdentity(t)
	srcDir := initTestRepo(t)
	commitFile(t, srcDir, id, "x", "c1")
	bareDir := initTestRepo(t)

	work1 := cloneWork(t, srcDir)
	theirs := commitFile(t, work1, id, "theirs", "c2")
	require.NoError(t, octogit.PushRef(ctx, work1, bareDir, "origin", "HEAD", "pub", true))

	// This clone never fetched pub, so it must not overwrite it.
	work2 := cloneWork(t, srcDir)
	commitFile(t, work2, id, "ours", "c2")
	err := octogit.PushRef(ctx, work2, bareDir, "origin", "HEAD", "pub", true)
	require.ErrorIs(t, err, octogit.ErrLeaseRejected)
	got, err := octogit.ResolveRevision(ctx, bareDir, "refs/heads/pub")
	require.NoError(t, err)
	require.Equal(t, theirs, got)
}
