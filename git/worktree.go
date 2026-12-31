package git

import (
	"context"
	"errors"
	"fmt"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/transport"
)

// ResetHardTo detaches HEAD at rev and resets index and worktree to it
// (git checkout --detach --force / merge --ff-only equivalent).
func ResetHardTo(ctx context.Context, dir string, rev string) error {
	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return err
	}
	c, err := resolveCommit(repo, rev)
	if err != nil {
		return err
	}
	err = repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, c.Hash))
	if err != nil {
		return err
	}
	w, err := repo.Worktree()
	if err != nil {
		return err
	}
	return w.Reset(&git.ResetOptions{Mode: git.HardReset})
}

// ResetKeepWorktree moves the current branch and the index to rev and leaves
// every file in the worktree as it is (git reset --mixed rev).
func ResetKeepWorktree(ctx context.Context, dir string, rev string) error {
	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return err
	}
	c, err := resolveCommit(repo, rev)
	if err != nil {
		return err
	}
	w, err := repo.Worktree()
	if err != nil {
		return err
	}

	return w.Reset(&git.ResetOptions{Mode: git.MixedReset, Commit: c.Hash})
}

// StageTreeAsIndex resets the index to rev's tree while leaving HEAD and the
// worktree alone (the staging half of git merge --squash / --no-ff --no-commit).
func StageTreeAsIndex(ctx context.Context, dir string, rev string) error {
	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return err
	}
	head, err := repo.Head()
	if err != nil {
		return err
	}
	w, err := repo.Worktree()
	if err != nil {
		return err
	}
	c, err := resolveCommit(repo, rev)
	if err != nil {
		return err
	}
	// HardReset moves index, worktree, and HEAD to rev; move HEAD back so the
	// next commit lands on the original base with the merged tree staged.
	err = w.Reset(&git.ResetOptions{Commit: c.Hash, Mode: git.HardReset})
	if err != nil {
		return err
	}
	return repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, head.Hash()))
}

// FetchRef fetches a single arbitrary ref (e.g. refs/pull/N/head) over the
// given transport URL into a local ref of the same name and returns its SHA
// (git fetch <url> <ref> + git rev-parse FETCH_HEAD).
func FetchRef(ctx context.Context, dir string, transportURL string, ref string) (string, error) {
	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return "", err
	}
	err = repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin",
		RemoteURL:  transportURL,
		Tags:       plumbing.NoTags,
		RefSpecs:   []config.RefSpec{config.RefSpec("+" + ref + ":" + ref)},
	})
	if err != nil {
		return "", err
	}
	c, err := resolveCommit(repo, ref)
	if err != nil {
		return "", err
	}
	return c.Hash.String(), nil
}

// CloneLocal clones the local repository at srcDir into dstDir (all refs, so
// remote-tracking refs and their objects come along) and copies the user/gpg
// config so signed commits work in the clone (stands in for git worktree add,
// which shares the source's config and refs).
func CloneLocal(ctx context.Context, srcDir string, dstDir string) error {
	src, err := openRepo(srcDir)
	if err != nil {
		return err
	}
	// A linked worktree is no repository to fetch from; its git dir is.
	srcURL, err := commonGitDir(srcDir)
	if err != nil {
		return err
	}
	dst, err := git.PlainInit(dstDir, false)
	if err != nil {
		return fmt.Errorf("initializing %s: %w", dstDir, err)
	}
	allRefs := config.RefSpec("+refs/*:refs/*")
	remote, err := dst.CreateRemote(&config.RemoteConfig{
		Name:  "origin",
		URLs:  []string{srcURL},
		Fetch: []config.RefSpec{allRefs},
	})
	if err != nil {
		return err
	}
	err = remote.FetchContext(ctx, &git.FetchOptions{RefSpecs: []config.RefSpec{allRefs}, Tags: plumbing.AllTags})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("cloning %s: %w", srcDir, err)
	}
	// Point the clone's HEAD at the source's HEAD.
	srcHead, headErr := src.Head()
	if headErr == nil {
		_ = dst.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, srcHead.Hash()))
	}

	srcCfg, err := src.Config()
	if err != nil {
		return err
	}
	dstCfg, err := dst.Config()
	if err != nil {
		return err
	}
	dstCfg.User = srcCfg.User
	dstCfg.GPG = srcCfg.GPG
	dstCfg.Author = srcCfg.Author
	dstCfg.Committer = srcCfg.Committer
	err = dst.SetConfig(dstCfg)
	if err != nil {
		return fmt.Errorf("copying git identity config: %w", err)
	}
	return nil
}

// PushRef pushes a local ref to a remote branch over the given transport URL.
// forceWithLease rejects the push when the remote branch moved since the last
// fetch: the expected old hash comes from the remote-tracking ref of
// remoteName (copied into this clone), compared against a fresh remote read;
// without a tracking ref the remote branch must not exist.
// The push itself carries the advertised old hash, which the server
// compare-and-swaps atomically. go-git's own ForceWithLease option is not
// used: its client-side check resolves refs/remotes/<name>/<src> locally,
// which does not exist here.
func PushRef(ctx context.Context, dir string, transportURL string, remoteName string, localRef string, remoteBranch string, forceWithLease bool) error {
	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return err
	}
	remote := git.NewRemote(repo.Storer, &config.RemoteConfig{Name: remoteName, URLs: []string{transportURL}})
	refSpec := localRef + ":refs/heads/" + remoteBranch
	if forceWithLease {
		tracking := plumbing.ReferenceName("refs/remotes/" + remoteName + "/" + remoteBranch)
		expected, trackErr := repo.Reference(tracking, true)
		if trackErr != nil && !errors.Is(trackErr, plumbing.ErrReferenceNotFound) {
			return trackErr
		}
		refs, listErr := remote.ListContext(ctx, &git.ListOptions{})
		if listErr != nil && !errors.Is(listErr, transport.ErrEmptyRemoteRepository) {
			return fmt.Errorf("reading remote refs for lease: %w", listErr)
		}
		remoteRef := plumbing.ReferenceName("refs/heads/" + remoteBranch)
		for _, r := range refs {
			if r.Name() != remoteRef {
				continue
			}
			if trackErr != nil {
				return fmt.Errorf("%w: %s is at %s and was never fetched here", ErrLeaseRejected, remoteBranch, r.Hash())
			}
			if r.Hash() != expected.Hash() {
				return fmt.Errorf("%w: %s is at %s, last fetch saw %s", ErrLeaseRejected, remoteBranch, r.Hash(), expected.Hash())
			}
		}
		refSpec = "+" + refSpec
	}
	opts := &git.PushOptions{RefSpecs: []config.RefSpec{config.RefSpec(refSpec)}}
	err = remote.PushContext(ctx, opts)
	if errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil
	}
	return err
}
