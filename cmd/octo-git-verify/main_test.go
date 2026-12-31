package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	octogit "github.com/octocompose/octo/git"
)

func TestVerifyHookCLI(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	_, err := git.PlainInit(dir, false)
	require.NoError(t, err)

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))

	now := time.Now().UTC()
	cfg := octogit.Config{Dir: dir}
	// Dual-registered like the octoctl scaffold: maintainer for the genesis
	// store edit, signer for the history commits below.
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role: "maintainer", UUID: "alice", Version: 1, Pub: pubLine,
	}))
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role: "signer", UUID: "alice", Version: 1, Pub: pubLine,
	}))
	c0, err := octogit.CommitSignedWith(ctx, cfg, signer, octogit.Author{Name: "Alice", Email: "a@b.c", When: now}, "init")
	require.NoError(t, err)

	// New branch push (octogit.ZeroSHA -> c0) passes.
	var out, errBuf bytes.Buffer
	stdin := strings.NewReader(octogit.ZeroSHA + " " + c0 + " refs/heads/main\n")
	require.NoError(t, run(ctx, []string{"--dir", dir, "--skew", "5m"}, stdin, &out, &errBuf))

	// Incremental push (c0 -> c1) passes.
	c1, err := octogit.CommitSignedWith(ctx, cfg, signer, octogit.Author{Name: "Alice", Email: "a@b.c", When: now}, "second")
	require.NoError(t, err)
	stdin = strings.NewReader(c0 + " " + c1 + " refs/heads/main\n")
	require.NoError(t, run(ctx, []string{"--dir", dir, "--skew", "5m"}, stdin, &out, &errBuf))

	// Ref deletion rejected by default, allowed with --allow-delete.
	stdin = strings.NewReader(c1 + " " + octogit.ZeroSHA + " refs/heads/main\n")
	require.Error(t, run(ctx, []string{"--dir", dir}, stdin, &out, &errBuf))

	stdin = strings.NewReader(c1 + " " + octogit.ZeroSHA + " refs/heads/main\n")
	require.NoError(t, run(ctx, []string{"--dir", dir, "--allow-delete"}, stdin, &out, &errBuf))

	// --version prints version string.
	out.Reset()
	require.NoError(t, run(ctx, []string{"--version"}, strings.NewReader(""), &out, &errBuf))
	require.Contains(t, out.String(), "octo-git-verify ")

	// Malformed stdin line fails.
	require.Error(t, run(ctx, []string{"--dir", dir}, strings.NewReader("only-two fields\n"), &out, &errBuf))

	// Invalid flag fails.
	require.Error(t, run(ctx, []string{"--no-such-flag"}, strings.NewReader(""), &out, &errBuf))

	// Skewed push is rejected with ErrTimestampSkew.
	cSkew, err := octogit.CommitSignedWith(ctx, cfg, signer, octogit.Author{Name: "Alice", Email: "a@b.c", When: now.Add(2 * time.Hour)}, "skewed")
	require.NoError(t, err)
	stdin = strings.NewReader(c1 + " " + cSkew + " refs/heads/main\n")
	require.ErrorIs(t, run(ctx, []string{"--dir", dir, "--skew", "5m"}, stdin, &out, &errBuf), octogit.ErrTimestampSkew)

	// A new ref must share the default branch's history: a branch off it
	// passes, an unrelated self-signed history does not.
	stdin = strings.NewReader(octogit.ZeroSHA + " " + c1 + " refs/heads/feature\n")
	require.NoError(t, run(ctx, []string{"--dir", dir}, stdin, &out, &errBuf))

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	foreign := foreignRoot(t, repo)
	stdin = strings.NewReader(octogit.ZeroSHA + " " + foreign + " refs/heads/evil\n")
	require.ErrorContains(t, run(ctx, []string{"--dir", dir}, stdin, &out, &errBuf), "unrelated to")

	// Missing oldRev fails cleanly.
	stdin = strings.NewReader("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef " + c1 + " refs/heads/main\n")
	require.Error(t, run(ctx, []string{"--dir", dir}, stdin, &out, &errBuf))
}

// foreignRoot adds a self-signed genesis commit by an unknown key to repo and
// leaves the current branch where it was.
func foreignRoot(t *testing.T, repo *git.Repository) string {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)

	other := t.TempDir()
	_, err = git.PlainInit(other, false)
	require.NoError(t, err)
	cfg := octogit.Config{Dir: other}
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role: "maintainer", UUID: "mallory", Version: 1,
		Pub: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))),
	}))
	sha, err := octogit.CommitSignedWith(t.Context(), cfg, signer, octogit.Author{Name: "M", Email: "m@b.c", When: time.Now()}, "init")
	require.NoError(t, err)
	require.NoError(t, git.NewRemote(repo.Storer, &config.RemoteConfig{Name: "other", URLs: []string{other}}).FetchContext(t.Context(), &git.FetchOptions{
		RefSpecs: []config.RefSpec{"+refs/heads/*:refs/foreign/*"},
	}))

	return sha
}
