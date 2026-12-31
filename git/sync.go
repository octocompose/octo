package git

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
)

// DefaultCacheDir returns the default local cache directory for cloned chart
// repositories.
func DefaultCacheDir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolving user cache dir: %w", err)
	}

	return filepath.Join(dir, "octocompose", "repos"), nil
}

// RepoCacheDir returns the local clone directory for repo inside cacheDir.
func RepoCacheDir(cacheDir string, repo string) string {
	return filepath.Join(cacheDir, filepath.FromSlash(repo))
}

// Sync clones (full, no checkout) or fetches repo from cloneURL into the
// cache and returns its cache dir, branch, and HEAD SHA.
func Sync(ctx context.Context, cacheDir string, repo string, cloneURL string, branch string) (string, string, string, error) {
	return syncRepo(ctx, cacheDir, repo, cloneURL, branch, false)
}

// SyncWithTags is Sync but also fetches all tags, for whole-repo verification.
func SyncWithTags(ctx context.Context, cacheDir string, repo string, cloneURL string, branch string) (string, string, string, error) {
	return syncRepo(ctx, cacheDir, repo, cloneURL, branch, true)
}

func syncRepo(ctx context.Context, cacheDir string, repo string, cloneURL string, branch string, withTags bool) (string, string, string, error) {
	repoDir := RepoCacheDir(cacheDir, repo)

	err := os.MkdirAll(filepath.Dir(repoDir), 0o750)
	if err != nil {
		return "", "", "", fmt.Errorf("creating repo cache parent: %w", err)
	}

	// Beside the repo, because the git dir does not exist before the clone.
	release, err := lockFile(ctx, repoDir+".lock", false)
	if err != nil {
		return "", "", "", err
	}
	defer func() { _ = release() }()

	transportURL, err := applyInsteadOf("", cloneURL)
	if err != nil {
		return "", "", "", err
	}
	tags := plumbing.TagFollowing
	if withTags {
		tags = plumbing.AllTags
	}

	_, err = os.Stat(filepath.Join(repoDir, ".git"))
	if err != nil {
		// go-git has no partial-clone filters: plain full clone, no checkout.
		cloneOpts := &git.CloneOptions{URL: transportURL, NoCheckout: true, Tags: tags}
		if branch != "" {
			cloneOpts.ReferenceName = plumbing.NewBranchReferenceName(branch)
			cloneOpts.SingleBranch = true
		}
		_, err = git.PlainCloneContext(ctx, repoDir, cloneOpts)
		if err != nil {
			return "", "", "", fmt.Errorf("cloning %s: %w", redactURL(cloneURL), err)
		}
	} else {
		err = fetchCache(ctx, repoDir, cloneURL, transportURL, tags)
		if err != nil {
			return "", "", "", err
		}
	}

	if branch == "" {
		branch, err = followRemoteHead(ctx, repoDir, transportURL)
		if err != nil {
			return "", "", "", fmt.Errorf("resolving the default branch of %s: %w", redactURL(cloneURL), err)
		}
	}

	sha, err := ResolveRevision(ctx, repoDir, "refs/remotes/origin/"+branch)
	if err != nil {
		return "", "", "", fmt.Errorf("branch %q of %s: %w", branch, redactURL(cloneURL), err)
	}

	return repoDir, branch, sha, nil
}

// fetchCache updates every branch of the cached clone at repoDir and drops
// those the remote deleted.
func fetchCache(ctx context.Context, repoDir string, cloneURL string, transportURL string, tags plumbing.TagMode) error {
	release, err := lockRepo(ctx, repoDir, false)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	r, err := openRepo(repoDir)
	if err != nil {
		return err
	}
	cfg, err := r.Config()
	if err != nil {
		return err
	}
	if cfg.Remotes["origin"] == nil {
		cfg.Remotes["origin"] = &config.RemoteConfig{Name: "origin"}
	}
	cfg.Remotes["origin"].URLs = []string{cloneURL}
	err = r.SetConfig(cfg)
	if err != nil {
		return fmt.Errorf("updating origin URL: %w", err)
	}

	err = r.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin",
		RemoteURL:  transportURL,
		Tags:       tags,
		RefSpecs:   []config.RefSpec{"+refs/heads/*:refs/remotes/origin/*"},
		Prune:      true,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("fetching %s: %w", redactURL(cloneURL), err)
	}

	return nil
}

// followRemoteHead reads the remote's default branch and records it as
// refs/remotes/origin/HEAD, where DefaultBranch looks.
func followRemoteHead(ctx context.Context, repoDir string, transportURL string) (string, error) {
	release, err := lockRepo(ctx, repoDir, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = release() }()

	r, err := openRepo(repoDir)
	if err != nil {
		return "", err
	}
	refs, err := git.NewRemote(r.Storer, &config.RemoteConfig{Name: "origin", URLs: []string{transportURL}}).ListContext(ctx, &git.ListOptions{})
	if err != nil {
		return "", err
	}
	for _, ref := range refs {
		if ref.Name() != plumbing.HEAD || !ref.Target().IsBranch() {
			continue
		}
		branch := ref.Target().Short()

		return branch, r.Storer.SetReference(plumbing.NewSymbolicReference("refs/remotes/origin/HEAD", plumbing.NewRemoteReferenceName("origin", branch)))
	}

	return "", fmt.Errorf("the remote names no default branch; pass one")
}

// redactURL strips userinfo credentials from a URL so errors never carry them.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}
