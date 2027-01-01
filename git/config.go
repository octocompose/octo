package git

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/gitignore"
	"github.com/go-git/go-git/v6/storage/filesystem"
	_ "github.com/go-git/go-git/v6/x/plugin" // registers go-git's default ConfigLoader for go-git internals
	"golang.org/x/crypto/ssh"
)

// readConfigFile parses one git config file. A missing file yields nil, nil:
// git skips config files that do not exist. Read and parse errors are
// returned - swallowing them into an empty config makes a broken or
// unreadable config file indistinguishable from an unconfigured key.
func readConfigFile(path string) (*config.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading config %s: %w", path, err)
	}
	cfg := config.NewConfig()
	err = cfg.Unmarshal(data)
	if err != nil {
		return nil, fmt.Errorf("parsing config %s: %w", path, err)
	}
	return cfg, nil
}

// loadConfigFiles reads paths in order and merges them so that later files
// win per key, the way git merges its config files.
func loadConfigFiles(paths []string) (*config.Config, error) {
	configs := make([]*config.Config, 0, len(paths))
	for _, p := range paths {
		cfg, err := readConfigFile(p)
		if err != nil {
			return nil, err
		}
		if cfg != nil {
			configs = append(configs, cfg)
		}
	}
	if len(configs) == 0 {
		return config.NewConfig(), nil
	}
	merged := config.Merge(configs...)
	return &merged, nil
}

// globalConfigPaths returns the global config files in git's read order: the
// XDG config first, then ~/.gitconfig, so ~/.gitconfig wins per key. Git
// reads both and merges them; they are not alternatives. GIT_CONFIG_GLOBAL
// replaces both, and set to "" it disables global config entirely.
func globalConfigPaths() ([]string, error) {
	path, ok := os.LookupEnv("GIT_CONFIG_GLOBAL")
	if ok {
		if path == "" {
			return nil, nil
		}
		return []string{path}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolving home directory: %w", err)
	}
	xdgHome := os.Getenv("XDG_CONFIG_HOME")
	if xdgHome == "" {
		if runtime.GOOS == "windows" && os.Getenv("APPDATA") != "" {
			xdgHome = os.Getenv("APPDATA")
		} else {
			xdgHome = filepath.Join(home, ".config")
		}
	}
	return []string{
		filepath.Join(xdgHome, "git", "config"),
		filepath.Join(home, ".gitconfig"),
	}, nil
}

// systemConfigPaths returns the system config file. GIT_CONFIG_NOSYSTEM
// disables it; GIT_CONFIG_SYSTEM replaces the default path, and set to ""
// disables it too.
func systemConfigPaths() []string {
	v := os.Getenv("GIT_CONFIG_NOSYSTEM")
	if v != "" {
		switch strings.ToLower(v) {
		case "0", "false", "no", "off":
		default:
			return nil
		}
	}
	path, ok := os.LookupEnv("GIT_CONFIG_SYSTEM")
	if ok {
		if path == "" {
			return nil
		}
		return []string{path}
	}
	if runtime.GOOS == "windows" {
		pf := os.Getenv("PROGRAMFILES")
		if pf != "" {
			return []string{filepath.Join(pf, "Git", "etc", "gitconfig")}
		}
		return nil
	}
	return []string{"/etc/gitconfig"}
}

// loadScopedConfig loads one non-local config scope from its files, merged in
// git's order (later files win per key). The files are read with plain os
// calls rather than go-git's default ConfigLoader: that loader goes through a
// billy filesystem backed by os.Root, which refuses absolute symlinks, so a
// home-manager symlinked ~/.config/git/config was unreadable and the error
// was swallowed into an empty config.
func loadScopedConfig(scope config.Scope) (*config.Config, error) {
	var paths []string
	switch scope {
	case config.GlobalScope:
		var err error
		paths, err = globalConfigPaths()
		if err != nil {
			return nil, err
		}
	case config.SystemScope:
		paths = systemConfigPaths()
	default:
		return nil, fmt.Errorf("unsupported config scope: %d", scope)
	}
	return loadConfigFiles(paths)
}

// scopedConfig returns the repository config merged over global and system
// config (local wins per key), reading every file itself instead of through
// go-git's ConfigLoader plugin.
func scopedConfig(repo *git.Repository) (*config.Config, error) {
	local, err := repo.Config()
	if err != nil {
		return nil, fmt.Errorf("reading local config: %w", err)
	}
	global, err := loadScopedConfig(config.GlobalScope)
	if err != nil {
		return nil, err
	}
	system, err := loadScopedConfig(config.SystemScope)
	if err != nil {
		return nil, err
	}
	merged := config.Merge(system, global, local)
	return &merged, nil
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
func applyInsteadOf(dir string, rawURL string) (string, error) {
	if rawURL == "" {
		return "", nil
	}
	var rules []*config.URL
	collect := func(cfg *config.Config) {
		if cfg != nil {
			rules = append(rules, cfg.URLs...)
		}
	}
	repo, err := openRepo(dir)
	if err == nil {
		cfg, err := scopedConfig(repo)
		if err != nil {
			return "", err
		}
		collect(cfg)
	} else {
		global, err := loadScopedConfig(config.GlobalScope)
		if err != nil {
			return "", err
		}
		collect(global)
		system, err := loadScopedConfig(config.SystemScope)
		if err != nil {
			return "", err
		}
		collect(system)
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
					return u.Name + strings.TrimPrefix(rawURL, prefix), nil
				}
			}
		}
	}
	return rawURL, nil
}

// ConfigValue returns a git config value for dir ("" when unset), reading the
// repo config merged over global and system config (git config --get key).
// An empty dir reads only global and system config. Config read and parse
// errors are returned: a broken config file must not look like an unset key.
func ConfigValue(dir string, key string) (string, error) {
	var repo *git.Repository
	if dir != "" {
		repo, _ = openRepo(dir)
	}
	var cfg *config.Config
	if repo != nil {
		var err error
		cfg, err = scopedConfig(repo)
		if err != nil {
			return "", err
		}
	} else {
		system, err := loadScopedConfig(config.SystemScope)
		if err != nil {
			return "", err
		}
		global, err := loadScopedConfig(config.GlobalScope)
		if err != nil {
			return "", err
		}
		merged := config.Merge(system, global)
		cfg = &merged
	}
	switch key {
	case "user.name":
		return cfg.User.Name, nil
	case "user.email":
		return cfg.User.Email, nil
	case "user.signingkey":
		return cfg.User.SigningKey, nil
	case "gpg.format":
		return cfg.GPG.Format, nil
	}
	if strings.HasPrefix(key, "remote.") && strings.HasSuffix(key, ".url") {
		name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".url")
		if repo != nil {
			return rawRemoteURL(repo, name), nil
		}
	}
	return "", nil
}

// loadUserExcludes adds the ignore rules go-git leaves out, core.excludesFile
// and .git/info/exclude, to w. The root .gitignore is repeated after them
// because w.Excludes outranks it and git ranks it higher.
func loadUserExcludes(repo *git.Repository, w *git.Worktree) error {
	local, err := repo.Config()
	if err != nil {
		return fmt.Errorf("reading local config: %w", err)
	}
	globalPaths, err := globalConfigPaths()
	if err != nil {
		return err
	}
	// config.Merge drops Raw, the only place this key lives, so the files are
	// read one by one, highest priority last.
	excludesFile := ""
	for _, p := range slices.Concat(systemConfigPaths(), globalPaths) {
		cfg, err := readConfigFile(p)
		if err != nil {
			return err
		}
		if cfg != nil && cfg.Raw.Section("core").HasOption("excludesFile") {
			excludesFile = cfg.Raw.Section("core").Option("excludesFile")
		}
	}
	if local.Raw != nil && local.Raw.Section("core").HasOption("excludesFile") {
		excludesFile = local.Raw.Section("core").Option("excludesFile")
	}
	home, _ := os.UserHomeDir()
	if excludesFile == "" {
		xdg := os.Getenv("XDG_CONFIG_HOME")
		if xdg == "" {
			xdg = filepath.Join(home, ".config")
		}
		excludesFile = filepath.Join(xdg, "git", "ignore")
	}
	rel, ok := strings.CutPrefix(excludesFile, "~/")
	if ok {
		excludesFile = filepath.Join(home, rel)
	}
	userRules, err := os.ReadFile(excludesFile) //nolint:gosec // path comes from the user's own git config
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading core.excludesFile: %w", err)
	}

	var repoRules []byte
	storage, ok := repo.Storer.(*filesystem.Storage)
	if ok {
		f, openErr := storage.Filesystem().Open("info/exclude")
		if openErr != nil && !errors.Is(openErr, os.ErrNotExist) {
			return fmt.Errorf("reading info/exclude: %w", openErr)
		}
		if openErr == nil {
			repoRules, err = io.ReadAll(f)
			_ = f.Close()
			if err != nil {
				return fmt.Errorf("reading info/exclude: %w", err)
			}
		}
	}

	var patterns []gitignore.Pattern
	for _, data := range [][]byte{userRules, repoRules} {
		for line := range strings.Lines(string(data)) {
			line = strings.TrimRight(line, "\r\n")
			if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
				continue
			}
			patterns = append(patterns, gitignore.ParsePattern(line, nil))
		}
	}
	root, err := gitignore.DirPatterns(w.Filesystem(), nil)
	if err != nil {
		return fmt.Errorf("reading .gitignore: %w", err)
	}
	w.Excludes = slices.Concat(patterns, root)

	return nil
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
func TransportURL(dir string, remote string) (string, error) {
	return applyInsteadOf(dir, RemoteURLRaw(dir, remote))
}

// RewriteURL applies url.insteadOf rules from the repo at configDir (when
// openable) plus global/system config to rawURL, returning the transport URL.
func RewriteURL(configDir string, rawURL string) (string, error) {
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
		b, ok := strings.CutPrefix(target, "refs/remotes/"+remote+"/")
		if ok && b != "" {
			return b
		}
	}
	head, err := repo.Head()
	if err == nil && head.Name().IsBranch() {
		return head.Name().Short()
	}
	return "main"
}

// ValidateBranchName reports whether name is a valid git branch name
// (git check-ref-format --branch).
func ValidateBranchName(name string) error {
	return plumbing.ValidateBranchName(name)
}

// signingKeyPath returns the user.signingkey value configured for dir as a
// file path with ~ expanded.
func signingKeyPath(dir string) (string, error) {
	key, err := ConfigValue(dir, "user.signingkey")
	if err != nil {
		return "", err
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", fmt.Errorf("git user.signingkey is not configured")
	}
	if strings.HasPrefix(key, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			key = filepath.Join(home, key[2:])
		}
	}
	return key, nil
}

// loadSSHSigner parses the private key at path and returns an SSH signer for
// it. A ".pub" suffix is stripped like ssh-keygen does when signing with a
// public key file.
func loadSSHSigner(path string) (ssh.Signer, error) {
	candidates := []string{path}
	if strings.HasSuffix(path, ".pub") {
		candidates = append(candidates, strings.TrimSuffix(path, ".pub"))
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
	return nil, fmt.Errorf("loading private key for user.signingkey %q: %w", path, errs)
}

// loadPublicKey parses the public key at path, falling back to path+".pub"
// when path itself is not a public key file.
func loadPublicKey(path string) (ssh.PublicKey, error) {
	var errs error
	for _, candidate := range []string{path, path + ".pub"} {
		data, err := os.ReadFile(candidate)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		pub, _, _, _, err := ssh.ParseAuthorizedKey(data) //nolint:dogsled // ssh.ParseAuthorizedKey returns 5 values
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("parsing %s: %w", candidate, err))
			continue
		}
		return pub, nil
	}
	return nil, fmt.Errorf("loading public key for user.signingkey %q: %w", path, errs)
}

// SignerFingerprint returns the SHA256 fingerprint of the public key belonging
// to the signing key configured as user.signingkey for dir. When the private
// key cannot be parsed in-process (FIDO2 security keys, passphrase-protected
// keys), the fingerprint comes from the public key file instead.
func SignerFingerprint(dir string) (string, error) {
	key, err := signingKeyPath(dir)
	if err != nil {
		return "", err
	}
	signer, loadErr := loadSSHSigner(key)
	if loadErr == nil {
		return ssh.FingerprintSHA256(signer.PublicKey()), nil
	}
	pub, err := loadPublicKey(key)
	if err != nil {
		return "", errors.Join(loadErr, err)
	}
	return ssh.FingerprintSHA256(pub), nil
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

// SetSigningKey writes user.signingkey to the local config of the repository
// at dir, where it wins over the global one. Unknown config sections are
// preserved.
func SetSigningKey(dir string, key string) error {
	repo, err := openRepo(dir)
	if err != nil {
		return err
	}
	cfg, err := repo.Config()
	if err != nil {
		return fmt.Errorf("reading local config: %w", err)
	}
	cfg.User.SigningKey = key
	err = repo.SetConfig(cfg)
	if err != nil {
		return fmt.Errorf("writing user.signingkey to local config: %w", err)
	}
	return nil
}
