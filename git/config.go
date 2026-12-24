package git

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	_ "github.com/go-git/go-git/v6/x/plugin" // registers the default ConfigLoader (env-aware)
	xconfig "github.com/go-git/go-git/v6/x/plugin/config"
	"golang.org/x/crypto/ssh"
)

// loadScopedConfig loads a non-local config scope through go-git's default
// ConfigLoader source, which translates GIT_CONFIG_GLOBAL / GIT_CONFIG_SYSTEM
// / GIT_CONFIG_NOSYSTEM the way git itself does.
func loadScopedConfig(scope config.Scope) *config.Config {
	st, err := xconfig.NewAuto().Load(scope)
	if err != nil {
		return config.NewConfig()
	}
	cfg, err := st.Config()
	if err != nil {
		return config.NewConfig()
	}
	return cfg
}

// scopedConfig returns the repository config merged over global and system
// config via the registered ConfigLoader plugin (env-aware).
func scopedConfig(repo *git.Repository) *config.Config {
	cfg, err := repo.ConfigScoped(config.SystemScope)
	if err != nil {
		local, localErr := repo.Config()
		if localErr != nil {
			return config.NewConfig()
		}
		return local
	}
	return cfg
}

// rawRemoteURL reads the un-rewritten remote.<name>.url from the local config.
func rawRemoteURL(repo *git.Repository, name string) string {
	cfg, err := repo.Config()
	if err != nil || cfg.Raw == nil {
		return ""
	}
	return cfg.Raw.Section("remote").Subsection(name).Option("url")
}

// applyInsteadOf rewrites rawURL with url.<base>.insteadOf rules from the
// repository at dir (when openable), plus global and system config.
func applyInsteadOf(dir string, rawURL string) string {
	if rawURL == "" {
		return ""
	}
	var rules []*config.URL
	collect := func(cfg *config.Config) {
		if cfg != nil {
			rules = append(rules, cfg.URLs...)
		}
	}
	if repo, err := openRepo(dir); err == nil {
		collect(scopedConfig(repo))
	} else {
		collect(loadScopedConfig(config.GlobalScope))
		collect(loadScopedConfig(config.SystemScope))
	}
	// Longest matching insteadOf wins, like git.
	best := ""
	for _, u := range rules {
		for _, prefix := range u.InsteadOfs {
			if strings.HasPrefix(rawURL, prefix) && len(prefix) > len(best) {
				best = prefix
			}
		}
	}
	if best != "" {
		for _, u := range rules {
			for _, prefix := range u.InsteadOfs {
				if prefix == best {
					return u.Name + strings.TrimPrefix(rawURL, prefix)
				}
			}
		}
	}
	return rawURL
}

// ConfigValue returns a git config value for dir ("" when unset), reading the
// repo config merged over global and system config (git config --get key).
// An empty dir reads only global and system config.
func ConfigValue(dir string, key string) string {
	var repo *git.Repository
	if dir != "" {
		repo, _ = openRepo(dir)
	}
	var cfg *config.Config
	if repo != nil {
		cfg = scopedConfig(repo)
	} else {
		merged := config.Merge(config.NewConfig(), loadScopedConfig(config.SystemScope), loadScopedConfig(config.GlobalScope))
		cfg = &merged
	}
	switch key {
	case "user.name":
		return cfg.User.Name
	case "user.email":
		return cfg.User.Email
	case "user.signingkey":
		return cfg.User.SigningKey
	case "gpg.format":
		return cfg.GPG.Format
	}
	if strings.HasPrefix(key, "remote.") && strings.HasSuffix(key, ".url") {
		name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".url")
		if repo != nil {
			return rawRemoteURL(repo, name)
		}
	}
	return ""
}

// ShowToplevel returns the absolute git root of the repository containing dir.
func ShowToplevel(dir string) (string, error) {
	repo, err := openRepo(dir)
	if err != nil {
		return "", err
	}
	w, err := repo.Worktree()
	if err != nil {
		return "", fmt.Errorf("%s is bare", dir)
	}
	return w.Filesystem().Root(), nil
}

// RemoteURLRaw returns the configured (un-rewritten) URL of remote in dir,
// or "" when unset (git config --get remote.<name>.url).
func RemoteURLRaw(dir string, remote string) string {
	repo, err := openRepo(dir)
	if err != nil {
		return ""
	}
	return rawRemoteURL(repo, remote)
}

// TransportURL resolves remote's raw URL through url.insteadOf rules from the
// repo at dir plus global/system config (the URL git would actually use).
func TransportURL(dir string, remote string) string {
	return applyInsteadOf(dir, RemoteURLRaw(dir, remote))
}

// RewriteURL applies url.insteadOf rules from the repo at configDir (when
// openable) plus global/system config to rawURL, returning the transport URL.
func RewriteURL(configDir string, rawURL string) string {
	return applyInsteadOf(configDir, rawURL)
}

// DefaultBranch returns the remote HEAD branch name of remote in dir, falling
// back to the local HEAD branch, then "main" (git symbolic-ref
// refs/remotes/<remote>/HEAD).
func DefaultBranch(dir string, remote string) string {
	repo, err := openRepo(dir)
	if err != nil {
		return "main"
	}
	ref, err := repo.Reference(plumbing.ReferenceName("refs/remotes/"+remote+"/HEAD"), false)
	if err == nil && ref.Type() == plumbing.SymbolicReference {
		target := string(ref.Target())
		if b, ok := strings.CutPrefix(target, "refs/remotes/"+remote+"/"); ok && b != "" {
			return b
		}
	}
	if head, err := repo.Head(); err == nil && head.Name().IsBranch() {
		return head.Name().Short()
	}
	return "main"
}

// ValidateBranchName reports whether name is a valid git branch name
// (git check-ref-format --branch).
func ValidateBranchName(name string) error {
	return plumbing.ValidateBranchName(name)
}

// loadSSHSigner reads user.signingkey from the merged config of dir and
// returns an SSH signer for the private key file. A ".pub" suffix is stripped
// like ssh-keygen does when signing with a public key file.
func loadSSHSigner(dir string) (ssh.Signer, error) {
	key := strings.TrimSpace(ConfigValue(dir, "user.signingkey"))
	if key == "" {
		return nil, fmt.Errorf("git user.signingkey is not configured")
	}
	if strings.HasPrefix(key, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			key = filepath.Join(home, key[2:])
		}
	}
	candidates := []string{key}
	if strings.HasSuffix(key, ".pub") {
		candidates = append(candidates, strings.TrimSuffix(key, ".pub"))
	}
	var errs error
	for _, candidate := range candidates {
		data, err := os.ReadFile(candidate)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		signer, err := ssh.ParsePrivateKey(data)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("parsing %s: %w", candidate, err))
			continue
		}
		return signer, nil
	}
	return nil, fmt.Errorf("loading private key for user.signingkey %q: %w", key, errs)
}

// SignerFingerprint returns the SHA256 fingerprint of the public key belonging
// to the private key configured as user.signingkey for dir.
func SignerFingerprint(dir string) (string, error) {
	signer, err := loadSSHSigner(dir)
	if err != nil {
		return "", err
	}
	return ssh.FingerprintSHA256(signer.PublicKey()), nil
}

// forceSSHFormat overwrites gpg.format with "ssh" in the repository's local
// config, so the git CLI also produces SSH signatures in this repo regardless
// of the user's global format. Unknown config sections are preserved.
func forceSSHFormat(repo *git.Repository) error {
	cfg, err := repo.Config()
	if err != nil {
		return fmt.Errorf("reading local config: %w", err)
	}
	if cfg.GPG.Format == "ssh" {
		return nil
	}
	cfg.GPG.Format = "ssh"
	err = repo.SetConfig(cfg)
	if err != nil {
		return fmt.Errorf("writing gpg.format=ssh to local config: %w", err)
	}
	return nil
}
