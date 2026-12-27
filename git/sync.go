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
	gitDir := filepath.Join(repoDir, ".git")

	err := os.MkdirAll(filepath.Dir(repoDir), 0o750)
	if err != nil {
		return "", "", "", fmt.Errorf("creating repo cache parent: %w", err)
	}

	release, err := lockRepo(ctx, repoDir, false)
	if err != nil {
		return "", "", "", err
	}
	defer func() { _ = release() }()

	_, err = os.Stat(gitDir)
	if err != nil {
		transportURL, err := applyInsteadOf("", cloneURL)
		if err != nil {
			return "", "", "", err
		}
		// go-git has no partial-clone filters: plain full clone, no checkout.
		cloneOpts := &git.CloneOptions{
			URL:        transportURL,
			NoCheckout: true,
			Tags:       plumbing.TagFollowing,
		}
		if withTags {
			cloneOpts.Tags = plumbing.AllTags
		}
		if branch != "" {
			cloneOpts.ReferenceName = plumbing.NewBranchReferenceName(branch)
			cloneOpts.SingleBranch = true
		}
		_, err = git.PlainCloneContext(ctx, repoDir, cloneOpts)
		if err != nil {
			return "", "", "", fmt.Errorf("cloning %s: %w", redactURL(cloneURL), err)
		}
	} else {
		r, err := openRepo(repoDir)
		if err != nil {
			return "", "", "", err
		}
		cfg, err := r.Config()
		if err != nil {
			return "", "", "", err
		}
		if cfg.Remotes["origin"] == nil {
			cfg.Remotes["origin"] = &config.RemoteConfig{Name: "origin"}
		}
		cfg.Remotes["origin"].URLs = []string{cloneURL}
		err = r.SetConfig(cfg)
		if err != nil {
			return "", "", "", fmt.Errorf("updating origin URL: %w", err)
		}

		fetchOpts := &git.FetchOptions{RemoteName: "origin", Tags: plumbing.TagFollowing}
		if withTags {
			fetchOpts.Tags = plumbing.AllTags
		}
		if branch != "" {
			fetchOpts.RefSpecs = []config.RefSpec{
				config.RefSpec("+refs/heads/*:refs/remotes/origin/*"),
				config.RefSpec("+refs/heads/" + branch + ":refs/remotes/origin/" + branch),
			}
		}
		err = r.FetchContext(ctx, fetchOpts)
		if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
			return "", "", "", fmt.Errorf("fetching %s: %w", redactURL(cloneURL), err)
		}
	}

	if branch == "" {
		branch = DefaultBranch(repoDir, "origin")
	}

	r, err := openRepo(repoDir)
	if err != nil {
		return "", "", "", err
	}
	revRef := plumbing.ReferenceName("refs/remotes/origin/" + branch)
	sha, err := r.Reference(revRef, true)
	if err != nil {
		sha, err = r.Reference("FETCH_HEAD", true)
		if err != nil {
			sha, err = r.Head()
			if err != nil {
				return "", "", "", fmt.Errorf("resolving revision for %s: %w", repo, err)
			}
		}
	}

	return repoDir, branch, sha.Hash().String(), nil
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
