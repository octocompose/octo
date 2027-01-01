package git_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	octogit "github.com/octocompose/octo/git"
)

// isolateConfigEnv points HOME and XDG_CONFIG_HOME at a temp dir and disables
// the system scope and the GIT_CONFIG_* path overrides, so tests never read
// the real user or machine config.
func isolateConfigEnv(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	unsetenv(t, "GIT_CONFIG_GLOBAL")
	unsetenv(t, "GIT_CONFIG_SYSTEM")
	return home
}

func unsetenv(t *testing.T, key string) {
	t.Helper()
	old, ok := os.LookupEnv(key)
	require.NoError(t, os.Unsetenv(key))
	t.Cleanup(func() {
		if ok {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func writeConfig(t *testing.T, path string, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

// Git reads both global files and merges them per key, with ~/.gitconfig
// winning only for the keys it sets. go-git's default loader treated them as
// alternatives, so a key living only in the XDG file was invisible whenever
// ~/.gitconfig existed.
func TestConfigValueMergesGlobalFilesPerKey(t *testing.T) {
	home := isolateConfigEnv(t)
	writeConfig(t, filepath.Join(home, ".config", "git", "config"), `
[user]
	name = XDG User
	signingKey = "~/.ssh/xdg_key.pub"
`)
	writeConfig(t, filepath.Join(home, ".gitconfig"), `
[user]
	name = Dotgit User
`)

	key, err := octogit.ConfigValue("", "user.signingkey")
	require.NoError(t, err)
	require.Equal(t, "~/.ssh/xdg_key.pub", key)

	name, err := octogit.ConfigValue("", "user.name")
	require.NoError(t, err)
	require.Equal(t, "Dotgit User", name)
}

// home-manager manages ~/.config/git/config as an absolute symlink into the
// nix store. go-git v6's default loader reads config through a billy
// filesystem backed by os.Root, which refuses absolute symlinks, and octo
// swallowed that error into an empty config - every key looked unset.
func TestConfigValueReadsSymlinkedGlobalConfig(t *testing.T) {
	home := isolateConfigEnv(t)
	target := filepath.Join(home, "real-config")
	writeConfig(t, target, `
[user]
	name = Linked User
	signingKey = "~/.ssh/linked_key.pub"
`)
	link := filepath.Join(home, ".config", "git", "config")
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o750))
	require.NoError(t, os.Symlink(target, link))

	key, err := octogit.ConfigValue("", "user.signingkey")
	require.NoError(t, err)
	require.Equal(t, "~/.ssh/linked_key.pub", key)

	name, err := octogit.ConfigValue("", "user.name")
	require.NoError(t, err)
	require.Equal(t, "Linked User", name)
}

// A malformed config file must surface as an error, not as an unset key.
func TestConfigValueSurfacesConfigErrors(t *testing.T) {
	home := isolateConfigEnv(t)
	writeConfig(t, filepath.Join(home, ".gitconfig"), ":\n  - [invalid")

	_, err := octogit.ConfigValue("", "user.name")
	require.Error(t, err)
}

// GIT_CONFIG_GLOBAL replaces both standard global files; set to "" it
// disables global config entirely.
func TestConfigValueGitConfigGlobal(t *testing.T) {
	home := isolateConfigEnv(t)
	override := filepath.Join(home, "override")
	writeConfig(t, override, `
[user]
	name = Override User
`)
	writeConfig(t, filepath.Join(home, ".gitconfig"), `
[user]
	name = Dotgit User
`)

	t.Setenv("GIT_CONFIG_GLOBAL", override)
	name, err := octogit.ConfigValue("", "user.name")
	require.NoError(t, err)
	require.Equal(t, "Override User", name)

	t.Setenv("GIT_CONFIG_GLOBAL", "")
	name, err = octogit.ConfigValue("", "user.name")
	require.NoError(t, err)
	require.Equal(t, "", name)
}

// The repository's local config wins over global config per key.
func TestConfigValueLocalWinsOverGlobal(t *testing.T) {
	home := isolateConfigEnv(t)
	writeConfig(t, filepath.Join(home, ".gitconfig"), `
[user]
	name = Global User
`)

	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	require.NoError(t, err)
	cfg, err := repo.Config()
	require.NoError(t, err)
	cfg.User.Name = "Local User"
	require.NoError(t, repo.SetConfig(cfg))

	name, err := octogit.ConfigValue(dir, "user.name")
	require.NoError(t, err)
	require.Equal(t, "Local User", name)
}

func TestSignerFingerprintFallsBackToPublicKey(t *testing.T) {
	t.Run("public key path, private key not parseable in-process", func(t *testing.T) {
		dir := initTestRepo(t)
		keyPath, signer := newEncryptedTestKeyPair(t, "secretpw")
		setRepoUserConfig(t, dir, keyPath+".pub")

		fp, err := octogit.SignerFingerprint(dir)
		require.NoError(t, err)
		require.Equal(t, ssh.FingerprintSHA256(signer.PublicKey()), fp)
	})

	t.Run("private key path, private key not parseable in-process", func(t *testing.T) {
		dir := initTestRepo(t)
		keyPath, signer := newEncryptedTestKeyPair(t, "secretpw")
		setRepoUserConfig(t, dir, keyPath)

		fp, err := octogit.SignerFingerprint(dir)
		require.NoError(t, err)
		require.Equal(t, ssh.FingerprintSHA256(signer.PublicKey()), fp)
	})

	t.Run("parseable private key unchanged", func(t *testing.T) {
		dir := initTestRepo(t)
		keyPath, signer := newTestKeyPair(t)
		setRepoUserConfig(t, dir, keyPath)

		fp, err := octogit.SignerFingerprint(dir)
		require.NoError(t, err)
		require.Equal(t, ssh.FingerprintSHA256(signer.PublicKey()), fp)
	})

	t.Run("missing key fails", func(t *testing.T) {
		dir := initTestRepo(t)
		setRepoUserConfig(t, dir, filepath.Join(t.TempDir(), "absent"))

		_, err := octogit.SignerFingerprint(dir)
		require.Error(t, err)
		require.Contains(t, err.Error(), "loading private key")
	})
}

func TestSetSigningKey(t *testing.T) {
	home := isolateConfigEnv(t)
	writeConfig(t, filepath.Join(home, ".gitconfig"), "[user]\n\tname = Jane\n\tsigningKey = ABCD1234\n[gpg]\n\tformat = openpgp\n")

	dir := t.TempDir()
	require.NoError(t, octogit.Init(dir))
	appendRepoConfig(t, dir, "[custom]\n\tkeep = yes\n")
	require.NoError(t, octogit.SetSigningKey(dir, "~/.ssh/id_ed25519"))

	for key, want := range map[string]string{
		"user.signingkey": "~/.ssh/id_ed25519",
		"user.name":       "Jane",
		"gpg.format":      "ssh",
	} {
		got, err := octogit.ConfigValue(dir, key)
		require.NoError(t, err)
		require.Equal(t, want, got, key)
	}

	global, err := octogit.ConfigValue("", "user.signingkey")
	require.NoError(t, err)
	require.Equal(t, "ABCD1234", global, "the global key stays")

	data, err := os.ReadFile(filepath.Join(dir, ".git", "config"))
	require.NoError(t, err)
	require.Contains(t, string(data), "keep = yes")
	require.NotContains(t, string(data), "Jane", "global values are not copied into the local config")

	require.Error(t, octogit.SetSigningKey(t.TempDir(), "x"), "not a repository")
}
