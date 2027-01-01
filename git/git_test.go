package git_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	octogit "github.com/octocompose/octo/git"
)

type testIdentity struct {
	signer      ssh.Signer
	pubLine     string
	fingerprint string
}

func newTestIdentity(t *testing.T) testIdentity {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))

	return testIdentity{
		signer:      signer,
		pubLine:     pubLine,
		fingerprint: ssh.FingerprintSHA256(signer.PublicKey()),
	}
}

func initTestRepo(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	_, err := git.PlainInit(dir, false)
	require.NoError(t, err)

	return dir
}

func authorAt(ts time.Time) octogit.Author {
	return octogit.Author{Name: "Test User", Email: "test@example.com", When: ts}
}

func writeFile(t *testing.T, dir string, rel string, content string) {
	t.Helper()

	full := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
}

func TestVerifyGenesisIncrementalAndStoreRules(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	maint := newTestIdentity(t)
	signer := newTestIdentity(t)
	accessor := newTestIdentity(t)
	stranger := newTestIdentity(t)

	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	cfg := octogit.Config{Dir: dir, Now: func() time.Time { return t0 }}

	// Commit 0: maintainer introduces itself.
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role:    "maintainer",
		UUID:    "alice",
		Version: 1,
		Pub:     maint.pubLine,
		Comment: "alice yubikey",
	}))
	c0, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0), "init maintainer")
	require.NoError(t, err)

	pin0, err := octogit.LoadPinHash(ctx, cfg, c0)
	require.NoError(t, err)
	require.NotEmpty(t, pin0)

	// Genesis verify with matching commit-0 pin succeeds.
	cfgPinned := cfg
	cfgPinned.Pin = pin0
	res0, err := octogit.Verify(ctx, cfgPinned, "", c0)
	require.NoError(t, err)
	require.Equal(t, c0, res0.Commit.SHA)
	require.Equal(t, maint.fingerprint, res0.Commit.Fingerprint)
	require.Equal(t, "maintainer", res0.Commit.Role)
	require.Equal(t, "alice", res0.Commit.UUID)
	require.Equal(t, pin0, res0.Pin)

	// Wrong commit-0 pin fails closed.
	cfgBadPin := cfg
	cfgBadPin.Pin = "deadbeef"
	_, err = octogit.Verify(ctx, cfgBadPin, "", c0)
	require.ErrorIs(t, err, octogit.ErrPinMismatch)

	// Commit 1: maintainer adds a signer and an accessor with scopes.
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role:    "signer",
		UUID:    "node-1",
		Version: 1,
		Pub:     signer.pubLine,
	}))
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role:    "admin",
		UUID:    "bob",
		Version: 1,
		Pub:     accessor.pubLine,
		Scopes:  []string{"deployments:read", "deployments:write"},
	}))
	c1, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0.Add(time.Minute)), "add node signer and admin accessor")
	require.NoError(t, err)

	// Commit 2: signer commits normal content.
	writeFile(t, dir, "settings/dns", "1.1.1.1\n")
	c2, err := octogit.CommitSignedWith(ctx, cfg, signer.signer, authorAt(t0.Add(2*time.Minute)), "set dns")
	require.NoError(t, err)

	// Genesis verify with commit-0 pin still passes even though signing/ changed at c1.
	res2, err := octogit.Verify(ctx, cfgPinned, "", "HEAD")
	require.NoError(t, err)
	require.Equal(t, c2, res2.Commit.SHA)
	require.Equal(t, "signer", res2.Commit.Role)
	require.Equal(t, "node-1", res2.Commit.UUID)
	require.NotEqual(t, pin0, res2.Pin)
	require.Len(t, res2.Keys, 3)

	// Incremental verify from c0..c2 requires cfg.Pin.
	_, err = octogit.Verify(ctx, cfg, c0, c2)
	require.ErrorIs(t, err, octogit.ErrPinMismatch)

	resInc, err := octogit.Verify(ctx, cfgPinned, c0, c2)
	require.NoError(t, err)
	require.Equal(t, c2, resInc.Commit.SHA)
	require.Equal(t, res2.Pin, resInc.Pin)

	// Verify same-rev incremental check (oldRev == newRev).
	cfgAt2 := cfg
	cfgAt2.Pin = res2.Pin
	resSame, err := octogit.Verify(ctx, cfgAt2, c2, c2)
	require.NoError(t, err)
	require.Equal(t, c2, resSame.Commit.SHA)

	// Access-only role cannot sign Git commits.
	writeFile(t, dir, "settings/dns", "9.9.9.9\n")
	cBadAccessor, err := octogit.CommitSignedWith(ctx, cfg, accessor.signer, authorAt(t0.Add(3*time.Minute)), "accessor commit")
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfgAt2, c2, cBadAccessor)
	require.ErrorIs(t, err, octogit.ErrUntrustedSigner)

	// Stranger cannot sign commits.
	cBadStranger, err := octogit.CommitSignedWith(ctx, cfg, stranger.signer, authorAt(t0.Add(4*time.Minute)), "stranger commit", c2)
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfgAt2, c2, cBadStranger)
	require.ErrorIs(t, err, octogit.ErrUntrustedSigner)

	// Signer cannot edit _acl (maintainer required).
	writeFile(t, dir, "_acl", "settings/*: extend\n")
	cBadACL, err := octogit.CommitSignedWith(ctx, cfg, signer.signer, authorAt(t0.Add(5*time.Minute)), "signer edits acl", c2)
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfgAt2, c2, cBadACL)
	require.ErrorIs(t, err, octogit.ErrUnauthorizedStoreEdit)

	// Signer cannot edit signing/.
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role:    "signer",
		UUID:    "rogue",
		Version: 1,
		Pub:     stranger.pubLine,
	}))
	cBadStore, err := octogit.CommitSignedWith(ctx, cfg, signer.signer, authorAt(t0.Add(6*time.Minute)), "signer adds rogue", c2)
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfgAt2, c2, cBadStore)
	require.ErrorIs(t, err, octogit.ErrUnauthorizedStoreEdit)

	// Non-fast-forward history check.
	_, err = octogit.Verify(ctx, cfgAt2, c2, c1)
	require.ErrorIs(t, err, octogit.ErrHistoryRewritten)
}

func TestVerifyRoleSplitHistoryNeedsSignerStoreNeedsMaintainer(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	maint := newTestIdentity(t)
	dual := newTestIdentity(t)
	carol := newTestIdentity(t)

	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	cfg := octogit.Config{Dir: dir, Now: func() time.Time { return t0 }}

	// Commit 0: maintainer-only alice plus dual-registered bob (one UUID, both roles).
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "maintainer", UUID: "alice", Version: 1, Pub: maint.pubLine}))
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "maintainer", UUID: "bob", Version: 1, Pub: dual.pubLine}))
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "signer", UUID: "bob", Version: 1, Pub: dual.pubLine}))
	c0, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0), "init")
	require.NoError(t, err)

	// Genesis is a store edit: maintainer attribution.
	res0, err := octogit.Verify(ctx, cfg, "", c0)
	require.NoError(t, err)
	require.Equal(t, "maintainer", res0.Commit.Role)
	require.Equal(t, "alice", res0.Commit.UUID)

	// History commit signed by the maintainer-only key is rejected.
	writeFile(t, dir, "settings/dns", "1.1.1.1\n")
	cBad, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0.Add(time.Minute)), "maintainer signs history")
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfg, "", cBad)
	require.ErrorIs(t, err, octogit.ErrUnauthorizedCommit)

	// History commit signed by the dual key verifies with signer attribution.
	writeFile(t, dir, "settings/dns", "9.9.9.9\n")
	c1, err := octogit.CommitSignedWith(ctx, cfg, dual.signer, authorAt(t0.Add(2*time.Minute)), "dual signs history", c0)
	require.NoError(t, err)
	res1, err := octogit.Verify(ctx, cfg, "", c1)
	require.NoError(t, err)
	require.Equal(t, "signer", res1.Commit.Role)
	require.Equal(t, "bob", res1.Commit.UUID)

	// Store edit signed by the dual key verifies with maintainer attribution.
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "signer", UUID: "carol", Version: 1, Pub: carol.pubLine}))
	c2, err := octogit.CommitSignedWith(ctx, cfg, dual.signer, authorAt(t0.Add(3*time.Minute)), "dual edits store")
	require.NoError(t, err)
	res2, err := octogit.Verify(ctx, cfg, "", c2)
	require.NoError(t, err)
	require.Equal(t, "maintainer", res2.Commit.Role)
	require.Equal(t, "bob", res2.Commit.UUID)
}

func TestVerifyDualKeyRevocationIsPerRole(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	dual := newTestIdentity(t)
	carol := newTestIdentity(t)

	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	cfg := octogit.Config{Dir: dir, Now: func() time.Time { return t0 }}

	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "maintainer", UUID: "bob", Version: 1, Pub: dual.pubLine}))
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "signer", UUID: "bob", Version: 1, Pub: dual.pubLine}))
	_, err := octogit.CommitSignedWith(ctx, cfg, dual.signer, authorAt(t0), "init dual")
	require.NoError(t, err)

	// Revoke the signer entry (store edit signed via the maintainer entry).
	revAt := t0.Add(time.Minute)
	require.NoError(t, octogit.RevokeKey(cfg, octogit.KeyRef{Role: "signer", UUID: "bob", Version: 1}, revAt, "signing power gone"))
	c1, err := octogit.CommitSignedWith(ctx, cfg, dual.signer, authorAt(t0.Add(2*time.Minute)), "revoke signer entry")
	require.NoError(t, err)
	res1, err := octogit.Verify(ctx, cfg, "", c1)
	require.NoError(t, err)
	require.Equal(t, "maintainer", res1.Commit.Role)

	// History signed after the signer-entry revocation is rejected.
	writeFile(t, dir, "settings/dns", "1.1.1.1\n")
	c2, err := octogit.CommitSignedWith(ctx, cfg, dual.signer, authorAt(t0.Add(3*time.Minute)), "history after revoke")
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfg, "", c2)
	require.ErrorIs(t, err, octogit.ErrRevokedSigner)

	// Store edits still verify via the active maintainer entry.
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "signer", UUID: "carol", Version: 1, Pub: carol.pubLine}))
	c3, err := octogit.CommitSignedWith(ctx, cfg, dual.signer, authorAt(t0.Add(4*time.Minute)), "store edit after revoke", c1)
	require.NoError(t, err)
	res3, err := octogit.Verify(ctx, cfg, "", c3)
	require.NoError(t, err)
	require.Equal(t, "maintainer", res3.Commit.Role)
}

func TestVerifyRevocationMonotonicityAndAntiBackdating(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	maint := newTestIdentity(t)
	signer := newTestIdentity(t)

	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	cfg := octogit.Config{Dir: dir, Now: func() time.Time { return t0 }}

	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role: "maintainer", UUID: "alice", Version: 1, Pub: maint.pubLine,
	}))
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role: "signer", UUID: "node-1", Version: 1, Pub: signer.pubLine,
	}))
	c0, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0), "init")
	require.NoError(t, err)

	// Revoke node-1 at t0 + 1m.
	revAt := t0.Add(time.Minute)
	require.NoError(t, octogit.RevokeKey(cfg, octogit.KeyRef{Role: "signer", UUID: "node-1", Version: 1}, revAt, "decommissioned"))
	cRev, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0.Add(2*time.Minute)), "revoke node-1")
	require.NoError(t, err)

	resRev, err := octogit.Verify(ctx, cfg, "", cRev)
	require.NoError(t, err)
	require.Len(t, resRev.Keys.Active(t0.Add(2*time.Minute)), 1)
	require.Len(t, resRev.Keys, 2)

	cfgAtRev := cfg
	cfgAtRev.Pin = resRev.Pin

	// Anti-backdating: node-1 signs a descendant commit with a backdated timestamp before revAt -> still rejected!
	writeFile(t, dir, "settings/backdated", "evil\n")
	cBackdated, err := octogit.CommitSignedWith(ctx, cfg, signer.signer, authorAt(t0.Add(10*time.Second)), "backdated", cRev)
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfgAtRev, cRev, cBackdated)
	require.ErrorIs(t, err, octogit.ErrRevokedSigner)

	// Monotonicity: moving expiry forward is rejected.
	require.NoError(t, octogit.RevokeKey(cfg, octogit.KeyRef{Role: "signer", UUID: "node-1", Version: 1}, t0.Add(10*time.Minute), "extend"))
	cForward, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0.Add(3*time.Minute)), "move expiry forward", cRev)
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfgAtRev, cRev, cForward)
	require.ErrorIs(t, err, octogit.ErrInvalidRevocation)

	// Monotonicity: removing expiry (reactivating) is rejected.
	require.NoError(t, os.Remove(filepath.Join(dir, "signing", "signer", "node-1", "1", "expiry")))
	cReactivate, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0.Add(4*time.Minute)), "reactivate", cRev)
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfgAtRev, cRev, cReactivate)
	require.ErrorIs(t, err, octogit.ErrInvalidRevocation)

	// Monotonicity: deleting key directory is rejected.
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "signing", "signer", "node-1", "1")))
	cDeleted, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0.Add(5*time.Minute)), "delete key", cRev)
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfgAtRev, cRev, cDeleted)
	require.ErrorIs(t, err, octogit.ErrInvalidRevocation)

	// Revoking the last active maintainer is rejected.
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role: "signer", UUID: "node-1", Version: 1, Pub: signer.pubLine, Expiry: revAt,
	}))
	require.NoError(t, octogit.RevokeKey(cfg, octogit.KeyRef{Role: "maintainer", UUID: "alice", Version: 1}, t0.Add(6*time.Minute), "bye"))
	cNoMaint, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0.Add(6*time.Minute)), "revoke last maintainer", cRev)
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfgAtRev, cRev, cNoMaint)
	require.ErrorIs(t, err, octogit.ErrNoKeys)

	_ = c0
}

func TestVerifyRepoCreationCeremonyAndSkew(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	bootstrap := newTestIdentity(t)
	human := newTestIdentity(t)

	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	cfg := octogit.Config{
		Dir:  dir,
		Now:  func() time.Time { return t0.Add(2 * time.Minute) },
		Skew: 5 * time.Minute,
	}

	// Commit 0: bootstrap maintainer.
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role: "maintainer", UUID: "bootstrap", Version: 1, Pub: bootstrap.pubLine,
	}))
	_, err := octogit.CommitSignedWith(ctx, cfg, bootstrap.signer, authorAt(t0), "bootstrap repo")
	require.NoError(t, err)

	// Commit 1: bootstrap adds human maintainer.
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role: "maintainer", UUID: "human", Version: 1, Pub: human.pubLine,
	}))
	_, err = octogit.CommitSignedWith(ctx, cfg, bootstrap.signer, authorAt(t0.Add(time.Minute)), "add human maintainer")
	require.NoError(t, err)

	// Commit 2: human revokes bootstrap maintainer.
	require.NoError(t, octogit.RevokeKey(cfg, octogit.KeyRef{Role: "maintainer", UUID: "bootstrap", Version: 1}, t0.Add(2*time.Minute), "handoff complete"))
	c2, err := octogit.CommitSignedWith(ctx, cfg, human.signer, authorAt(t0.Add(2*time.Minute)), "revoke bootstrap")
	require.NoError(t, err)

	res, err := octogit.Verify(ctx, cfg, "", c2)
	require.NoError(t, err)
	require.Equal(t, "human", res.Commit.UUID)
	require.Len(t, res.Keys.Active(t0.Add(2*time.Minute)), 1)

	// Skew check rejects a commit outside cfg.Skew.
	writeFile(t, dir, "settings/skew", "1\n")
	cSkewed, err := octogit.CommitSignedWith(ctx, cfg, human.signer, authorAt(t0.Add(2*time.Hour)), "future commit")
	require.NoError(t, err)
	cfgAt2 := cfg
	cfgAt2.Pin = res.Pin
	_, err = octogit.Verify(ctx, cfgAt2, c2, cSkewed)
	require.ErrorIs(t, err, octogit.ErrTimestampSkew)
}

func TestVerifyUnsignedCommitAndNonMaintainerGenesis(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	// Unsigned commit fails with ErrUnsignedCommit.
	dirUnsigned := initTestRepo(t)
	repo, err := git.PlainOpen(dirUnsigned)
	require.NoError(t, err)
	wt, err := repo.Worktree()
	require.NoError(t, err)
	writeFile(t, dirUnsigned, "README.md", "hi\n")
	_, err = wt.Add("README.md")
	require.NoError(t, err)
	h, err := wt.Commit("unsigned", &git.CommitOptions{
		Author: &object.Signature{Name: "A", Email: "a@b.c", When: t0},
	})
	require.NoError(t, err)

	_, err = octogit.VerifySignature(ctx, octogit.Config{Dir: dirUnsigned}, h.String())
	require.ErrorIs(t, err, octogit.ErrUnsignedCommit)

	// Signer-only commit 0 (no maintainer) fails with ErrUnauthorizedStoreEdit.
	dirNoMaint := initTestRepo(t)
	signer := newTestIdentity(t)
	cfg := octogit.Config{Dir: dirNoMaint, Now: func() time.Time { return t0 }}
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role: "signer", UUID: "node-1", Version: 1, Pub: signer.pubLine,
	}))
	c0, err := octogit.CommitSignedWith(ctx, cfg, signer.signer, authorAt(t0), "signer-only genesis")
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfg, "", c0)
	require.ErrorIs(t, err, octogit.ErrUnauthorizedStoreEdit)
}

func TestVerifyTreeTopDownAndInheritance(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	rootMaint := newTestIdentity(t)
	euMaint := newTestIdentity(t)
	euUser := newTestIdentity(t)
	ecaMaint := newTestIdentity(t)
	attacker := newTestIdentity(t)

	// Create eca (leaf) repo.
	ecaDir := initTestRepo(t)
	ecaCfg := octogit.Config{Dir: ecaDir, Now: func() time.Time { return t0 }}
	require.NoError(t, octogit.AddKey(ecaCfg, octogit.Key{
		Role: "maintainer", UUID: "eca-m", Version: 1, Pub: ecaMaint.pubLine,
	}))
	ecaC0, err := octogit.CommitSignedWith(ctx, ecaCfg, ecaMaint.signer, authorAt(t0), "init eca")
	require.NoError(t, err)
	ecaPin0, err := octogit.LoadPinHash(ctx, ecaCfg, ecaC0)
	require.NoError(t, err)

	// Break-glass, two steps: root's maintainer key first adds itself as
	// signer in eca (store edit, valid only via inherited keys), then signs
	// history via that signer entry.
	require.NoError(t, octogit.AddKey(ecaCfg, octogit.Key{
		Role: "signer", UUID: "root-m", Version: 1, Pub: rootMaint.pubLine,
	}))
	_, err = octogit.CommitSignedWith(ctx, ecaCfg, rootMaint.signer, authorAt(t0.Add(2*time.Minute)), "root break-glass: add root signer")
	require.NoError(t, err)
	writeFile(t, ecaDir, "settings/breakglass", "true\n")
	ecaC2, err := octogit.CommitSignedWith(ctx, ecaCfg, rootMaint.signer, authorAt(t0.Add(3*time.Minute)), "root break-glass: history")
	require.NoError(t, err)

	// Create europe repo delegating to eca.
	euDir := initTestRepo(t)
	euCfg := octogit.Config{Dir: euDir, Now: func() time.Time { return t0 }}
	require.NoError(t, octogit.AddKey(euCfg, octogit.Key{
		Role: "maintainer", UUID: "eu-m", Version: 1, Pub: euMaint.pubLine,
	}))
	writeFile(t, euDir, "delegations/eca/repo_read", ecaDir+"\n")
	writeFile(t, euDir, "delegations/eca/repo_write", ecaDir+"\n")
	writeFile(t, euDir, "delegations/eca/signers_hash", string(ecaPin0)+"\n")
	euC0, err := octogit.CommitSignedWith(ctx, euCfg, euMaint.signer, authorAt(t0), "init europe")
	require.NoError(t, err)
	euPin0, err := octogit.LoadPinHash(ctx, euCfg, euC0)
	require.NoError(t, err)

	// europe adds an accessor after commit 0 (root's pin is NEVER updated).
	require.NoError(t, octogit.AddKey(euCfg, octogit.Key{
		Role: "admin", UUID: "eu-user", Version: 1, Pub: euUser.pubLine, Scopes: []string{"read"},
	}))
	_, err = octogit.CommitSignedWith(ctx, euCfg, euMaint.signer, authorAt(t0.Add(time.Minute)), "add eu accessor")
	require.NoError(t, err)

	// Create root repo delegating to europe.
	rootDir := initTestRepo(t)
	rootCfg := octogit.Config{Dir: rootDir, Now: func() time.Time { return t0 }}
	require.NoError(t, octogit.AddKey(rootCfg, octogit.Key{
		Role: "maintainer", UUID: "root-m", Version: 1, Pub: rootMaint.pubLine,
	}))
	writeFile(t, rootDir, "delegations/europe/repo_read", euDir+"\n")
	writeFile(t, rootDir, "delegations/europe/repo_write", euDir+"\n")
	writeFile(t, rootDir, "delegations/europe/signers_hash", string(euPin0)+"\n")
	rootC0, err := octogit.CommitSignedWith(ctx, rootCfg, rootMaint.signer, authorAt(t0), "init root")
	require.NoError(t, err)
	rootPin0, err := octogit.LoadPinHash(ctx, rootCfg, rootC0)
	require.NoError(t, err)

	rootCfg.Pin = rootPin0
	opener := func(_ context.Context, d octogit.Delegation) (octogit.Config, string, error) {
		return octogit.Config{Dir: d.Read}, "HEAD", nil
	}

	hops, effectiveKeys, err := octogit.VerifyTree(ctx, rootCfg, "HEAD", []string{"europe", "eca"}, opener)
	require.NoError(t, err)
	require.Len(t, hops, 3)
	require.Equal(t, "root", hops[0].Label)
	require.Equal(t, "europe", hops[1].Label)
	require.Equal(t, "eca", hops[2].Label)
	require.Equal(t, ecaC2, hops[2].SHA)
	// Effective keys include root, europe (including post-commit-0 accessor), and eca.
	require.Len(t, effectiveKeys, 5)

	// Hostile mirror swaps europe.git for a fake self-signed repo -> ErrPinMismatch!
	fakeEuDir := initTestRepo(t)
	fakeEuCfg := octogit.Config{Dir: fakeEuDir, Now: func() time.Time { return t0 }}
	require.NoError(t, octogit.AddKey(fakeEuCfg, octogit.Key{
		Role: "maintainer", UUID: "evil", Version: 1, Pub: attacker.pubLine,
	}))
	_, err = octogit.CommitSignedWith(ctx, fakeEuCfg, attacker.signer, authorAt(t0), "fake europe")
	require.NoError(t, err)

	hostileOpener := func(_ context.Context, d octogit.Delegation) (octogit.Config, string, error) {
		if d.Label == "europe" {
			return octogit.Config{Dir: fakeEuDir}, "HEAD", nil
		}

		return octogit.Config{Dir: d.Read}, "HEAD", nil
	}
	_, _, err = octogit.VerifyTree(ctx, rootCfg, "HEAD", []string{"europe", "eca"}, hostileOpener)
	require.ErrorIs(t, err, octogit.ErrPinMismatch)
}

func TestVerifyPrefixAndFIDO2Signature(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	// Verify under Prefix: "octo".
	dir := initTestRepo(t)
	maint := newTestIdentity(t)
	cfg := octogit.Config{Dir: dir, Prefix: "octo", Now: func() time.Time { return t0 }}
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{
		Role: "maintainer", UUID: "alice", Version: 1, Pub: maint.pubLine,
	}))
	c0, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0), "prefixed init")
	require.NoError(t, err)

	res, err := octogit.Verify(ctx, cfg, "", c0)
	require.NoError(t, err)
	require.Equal(t, c0, res.Commit.SHA)

	// Real sk-ssh-ed25519@openssh.com (FIDO2 YubiKey) signed commit from charts/.
	const rawCommitB64 = "dHJlZSA4YTZmZTBlMzA4MTBjM2FlOGIzZjk4NGU0MjM0YmM0NmQyMmI0MzkyCnBhcmVudCBmZTRmYmQ0YjcxYThiYzNlNGE1NTkwNjYzN2QyZjc4ZWFkNWMyNzc4CmF1dGhvciBSZW7DqSBKb2NodW0gPHJlbmVAam9jaHVtLmRldj4gMTc5NjY4NDc5MCArMDEwMApjb21taXR0ZXIgUmVuw6kgSm9jaHVtIDxyZW5lQGpvY2h1bS5kZXY+IDE3OTY2ODQ3OTAgKzAxMDAKZ3Bnc2lnIC0tLS0tQkVHSU4gU1NIIFNJR05BVFVSRS0tLS0tCiBVMU5JVTBsSEFBQUFBUUFBQUVvQUFBQWFjMnN0YzNOb0xXVmtNalUxTVRsQWIzQmxibk56YUM1amIyMEFBQUFnWVBEWk1YCiBISU1IQ2NIa0ZTbEk5aWh5bjY4cmFWaTdGRE1jY3AwVEtqS05rQUFBQUVjM05vT2dBQUFBTm5hWFFBQUFBQUFBQUFCbk5vCiBZVFV4TWdBQUFHY0FBQUFhYzJzdGMzTm9MV1ZrTWpVMU1UbEFiM0JsYm5OemFDNWpiMjBBQUFCQVFDeUtnc0dPUG82RGJICiBaL1NQdmtqYlJwRzRlcFNvemRLeUlmNzBRaEhNaWxtVzJyS0hWUTg3cFU1eStoc1MzazlIY1FVR1djVE5SSFZGUDA0a1lVCiBCd0VBQUJIcgogLS0tLS1FTkQgU1NIIFNJR05BVFVSRS0tLS0tCgphcHBzKHBlbnBvdCk6IEFkZCBjaGFydHMgd2l0aCBAaW5pdAoKU2lnbmVkLW9mZi1ieTogUmVuw6kgSm9jaHVtIDxyZW5lQGpvY2h1bS5kZXY+Cg=="
	const expectedPubLine = "sk-ssh-ed25519@openssh.com AAAAGnNrLXNzaC1lZDI1NTE5QG9wZW5zc2guY29tAAAAIGDw2TFxyDBwnB5BUpSPYocp+vK2lYuxQzHHKdEyoyjZAAAABHNzaDo= r3j0@w2020-id_ed25519_sk"

	raw, err := base64.StdEncoding.DecodeString(rawCommitB64)
	require.NoError(t, err)
	pubKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(expectedPubLine)) //nolint:dogsled // ssh.ParseAuthorizedKey returns 5 values
	require.NoError(t, err)

	fidoDir := initTestRepo(t)
	repo, err := git.PlainOpen(fidoDir)
	require.NoError(t, err)
	obj := repo.Storer.NewEncodedObject()
	obj.SetType(plumbing.CommitObject)
	obj.SetSize(int64(len(raw)))
	w, err := obj.Writer()
	require.NoError(t, err)
	_, err = w.Write(raw)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	h, err := repo.Storer.SetEncodedObject(obj)
	require.NoError(t, err)

	verified, err := octogit.VerifySignature(ctx, octogit.Config{Dir: fidoDir}, h.String())
	require.NoError(t, err)
	require.Equal(t, ssh.FingerprintSHA256(pubKey), verified.Fingerprint)
	require.Equal(t, time.Unix(1796684790, 0).UTC(), verified.CommitterTime)
}

func TestCallerWorkflowsHostcCLIAndOctohostdRefresh(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	maint := newTestIdentity(t)
	user := newTestIdentity(t)
	childMaint := newTestIdentity(t)

	// Child repo for delegation.
	childDir := initTestRepo(t)
	childCfg := octogit.Config{Dir: childDir, Now: func() time.Time { return t0 }}
	// Dual-registered like the octoctl scaffold: maintainer for store edits,
	// signer for history.
	require.NoError(t, octogit.AddKey(childCfg, octogit.Key{
		Role: "maintainer", UUID: "child-m", Version: 1, Pub: childMaint.pubLine,
	}))
	require.NoError(t, octogit.AddKey(childCfg, octogit.Key{
		Role: "signer", UUID: "child-m", Version: 1, Pub: childMaint.pubLine,
	}))
	childC0, err := octogit.CommitSignedWith(ctx, childCfg, childMaint.signer, authorAt(t0), "init child")
	require.NoError(t, err)
	childPin0, err := octogit.LoadPinHash(ctx, childCfg, childC0)
	require.NoError(t, err)

	// Root repo: octocli adds accessor + sets scopes, then verifies pre-push.
	rootDir := initTestRepo(t)
	rootCfg := octogit.Config{Dir: rootDir, Now: func() time.Time { return t0 }}
	require.NoError(t, octogit.AddKey(rootCfg, octogit.Key{
		Role: "maintainer", UUID: "root-m", Version: 1, Pub: maint.pubLine, Comment: "root key",
	}))
	writeFile(t, rootDir, "delegations/child/repo_read", childDir+"\n")
	writeFile(t, rootDir, "delegations/child/repo_write", childDir+"\n")
	writeFile(t, rootDir, "delegations/child/signers_hash", string(childPin0)+"\n")
	rootC0, err := octogit.CommitSignedWith(ctx, rootCfg, maint.signer, authorAt(t0), "init root")
	require.NoError(t, err)
	rootPin0, err := octogit.LoadPinHash(ctx, rootCfg, rootC0)
	require.NoError(t, err)

	// octocli workflow: AddKey + SetScopes + Verify pre-push feedback.
	userRef := octogit.KeyRef{Role: "deploy", UUID: "ci-bot", Version: 1}
	require.NoError(t, octogit.AddKey(rootCfg, octogit.Key{
		Role: userRef.Role, UUID: userRef.UUID, Version: userRef.Version, Pub: user.pubLine,
	}))
	require.NoError(t, octogit.SetScopes(rootCfg, userRef, []string{"apps:read", "", "apps:deploy"}))
	rootC1, err := octogit.CommitSignedWith(ctx, rootCfg, maint.signer, authorAt(t0.Add(time.Minute)), "add ci-bot")
	require.NoError(t, err)

	prePushCfg := rootCfg
	prePushCfg.Pin = rootPin0
	res1, err := octogit.Verify(ctx, prePushCfg, rootC0, rootC1)
	require.NoError(t, err)
	require.Equal(t, rootC1, res1.Commit.SHA)

	// octo-hostc workflow: LoadKeys + LoadDelegations on the verified view.
	loadedKeys, err := octogit.LoadKeys(ctx, rootCfg, rootC1)
	require.NoError(t, err)
	require.Len(t, loadedKeys, 2)
	require.Equal(t, []string{"apps:read", "apps:deploy"}, loadedKeys[0].Scopes)
	require.Equal(t, "root key", loadedKeys[1].Comment)
	require.False(t, loadedKeys[0].Revoked(time.Time{}))
	require.False(t, loadedKeys[0].Revoked(t0))

	delegs, err := octogit.LoadDelegations(ctx, rootCfg, rootC1)
	require.NoError(t, err)
	require.Len(t, delegs, 1)
	require.Equal(t, "child", delegs[0].Label)
	require.Equal(t, childPin0, delegs[0].Pin)

	// octohostd workflow: VerifyTree initial build, then incremental Verify on leaf push.
	rootCfg.Pin = rootPin0
	opener := func(_ context.Context, d octogit.Delegation) (octogit.Config, string, error) {
		return octogit.Config{Dir: d.Read}, "HEAD", nil
	}
	hops, inherited, err := octogit.VerifyTree(ctx, rootCfg, "HEAD", []string{"child"}, opener)
	require.NoError(t, err)
	require.Len(t, hops, 2)

	// Leaf advances -> octohostd refreshes via incremental Verify using last hop's (SHA, Pin).
	writeFile(t, childDir, "settings/feature", "on\n")
	childC1, err := octogit.CommitSignedWith(ctx, childCfg, childMaint.signer, authorAt(t0.Add(2*time.Minute)), "leaf update")
	require.NoError(t, err)

	refreshCfg := childCfg
	refreshCfg.Pin = hops[1].Pin
	refreshCfg.Inherited = inherited
	refreshed, err := octogit.Verify(ctx, refreshCfg, hops[1].SHA, childC1)
	require.NoError(t, err)
	require.Equal(t, childC1, refreshed.Commit.SHA)

	// VerifyTree failure paths.
	noPinRoot := rootCfg
	noPinRoot.Pin = ""
	_, _, err = octogit.VerifyTree(ctx, noPinRoot, "HEAD", nil, nil)
	require.ErrorIs(t, err, octogit.ErrPinMismatch)

	_, _, err = octogit.VerifyTree(ctx, rootCfg, "HEAD", []string{"child"}, nil)
	require.Error(t, err)

	_, _, err = octogit.VerifyTree(ctx, rootCfg, "HEAD", []string{"missing"}, opener)
	require.ErrorIs(t, err, octogit.ErrPinMismatch)
}

func TestStoreAndSignatureErrorPaths(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	dir := initTestRepo(t)
	maint := newTestIdentity(t)
	other := newTestIdentity(t)
	cfg := octogit.Config{Dir: dir, Now: func() time.Time { return t0 }}

	// Input validation on store writes and CommitSigned.
	require.Error(t, octogit.AddKey(octogit.Config{}, octogit.Key{Role: "maintainer", UUID: "a", Version: 1, Pub: maint.pubLine}))
	require.Error(t, octogit.AddKey(cfg, octogit.Key{Role: "../bad", UUID: "a", Version: 1, Pub: maint.pubLine}))
	require.Error(t, octogit.AddKey(cfg, octogit.Key{Role: "maintainer", UUID: "a/b", Version: 1, Pub: maint.pubLine}))
	require.Error(t, octogit.AddKey(cfg, octogit.Key{Role: "maintainer", UUID: "a", Version: 0, Pub: maint.pubLine}))
	require.Error(t, octogit.AddKey(cfg, octogit.Key{Role: "maintainer", UUID: "a", Version: 1, Pub: "not-a-key"}))

	ref := octogit.KeyRef{Role: "signer", UUID: "s1", Version: 1}
	require.ErrorIs(t, octogit.RevokeKey(cfg, ref, time.Time{}, "reason"), octogit.ErrInvalidRevocation)
	require.ErrorIs(t, octogit.RevokeKey(cfg, ref, t0, "line1\nline2"), octogit.ErrInvalidRevocation)
	require.Error(t, octogit.SetScopes(cfg, octogit.KeyRef{Role: "maintainer", UUID: "m", Version: 1}, []string{"read"}))
	require.Error(t, octogit.SetScopes(cfg, octogit.KeyRef{Role: "signer", UUID: "s", Version: 1}, []string{"read"}))
	require.Error(t, octogit.SetScopes(cfg, octogit.KeyRef{Role: "admin", UUID: "u", Version: 1}, []string{"bad\nscope"}))

	_, err := octogit.CommitSignedWith(ctx, cfg, nil, authorAt(t0), "no signer")
	require.Error(t, err)

	// Key.Revoked with zero time returns true when Expiry is set.
	revokedKey := octogit.Key{Expiry: t0}
	require.True(t, revokedKey.Revoked(time.Time{}))
	require.True(t, revokedKey.Revoked(t0))
	require.False(t, revokedKey.Revoked(t0.Add(-time.Second)))

	// Missing signing/ and delegations/ at a commit.
	writeFile(t, dir, "README.md", "empty\n")
	cEmpty, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0), "no signing dir")
	require.NoError(t, err)

	emptyKeys, err := octogit.LoadKeys(ctx, cfg, cEmpty)
	require.NoError(t, err)
	require.Nil(t, emptyKeys)
	emptyDelegs, err := octogit.LoadDelegations(ctx, cfg, cEmpty)
	require.NoError(t, err)
	require.Nil(t, emptyDelegs)
	_, err = octogit.LoadPinHash(ctx, cfg, cEmpty)
	require.ErrorIs(t, err, octogit.ErrNoKeys)
	_, err = octogit.Verify(ctx, cfg, "", cEmpty)
	require.ErrorIs(t, err, octogit.ErrNoKeys)

	// Invalid signing/ files: bad expiry (non-UTC), empty expiry, missing key.pub, fingerprint swap.
	badDir := initTestRepo(t)
	badCfg := octogit.Config{Dir: badDir, Now: func() time.Time { return t0 }}
	require.NoError(t, octogit.AddKey(badCfg, octogit.Key{Role: "maintainer", UUID: "m", Version: 1, Pub: maint.pubLine}))
	cGood, err := octogit.CommitSignedWith(ctx, badCfg, maint.signer, authorAt(t0), "good init")
	require.NoError(t, err)
	goodPin, err := octogit.LoadPinHash(ctx, badCfg, cGood)
	require.NoError(t, err)

	// Swap fingerprint under same KeyRef -> ErrInvalidRevocation.
	require.NoError(t, octogit.AddKey(badCfg, octogit.Key{Role: "maintainer", UUID: "m", Version: 1, Pub: other.pubLine}))
	cSwap, err := octogit.CommitSignedWith(ctx, badCfg, maint.signer, authorAt(t0.Add(time.Minute)), "swap pubkey", cGood)
	require.NoError(t, err)
	badCfgPinned := badCfg
	badCfgPinned.Pin = goodPin
	_, err = octogit.Verify(ctx, badCfgPinned, cGood, cSwap)
	require.ErrorIs(t, err, octogit.ErrInvalidRevocation)

	// Non-UTC expiry file -> ErrInvalidRevocation.
	writeFile(t, badDir, "signing/maintainer/m/1/key.pub", maint.pubLine+"\n")
	writeFile(t, badDir, "signing/maintainer/m/1/expiry", "2026-12-15T10:00:00+01:00\n")
	cBadExp, err := octogit.CommitSignedWith(ctx, badCfg, maint.signer, authorAt(t0.Add(2*time.Minute)), "non-utc expiry", cGood)
	require.NoError(t, err)
	_, err = octogit.LoadKeys(ctx, badCfg, cBadExp)
	require.ErrorIs(t, err, octogit.ErrInvalidRevocation)

	// Empty expiry file -> ErrInvalidRevocation.
	writeFile(t, badDir, "signing/maintainer/m/1/expiry", "   \n")
	cEmptyExp, err := octogit.CommitSignedWith(ctx, badCfg, maint.signer, authorAt(t0.Add(3*time.Minute)), "empty expiry", cGood)
	require.NoError(t, err)
	_, err = octogit.LoadKeys(ctx, badCfg, cEmptyExp)
	require.ErrorIs(t, err, octogit.ErrInvalidRevocation)

	// Missing key.pub with stray comment file -> ErrNoKeys.
	require.NoError(t, os.Remove(filepath.Join(badDir, "signing", "maintainer", "m", "1", "expiry")))
	writeFile(t, badDir, "signing/signer/orphan/1/comment", "no pub\n")
	cOrphan, err := octogit.CommitSignedWith(ctx, badCfg, maint.signer, authorAt(t0.Add(4*time.Minute)), "orphan", cGood)
	require.NoError(t, err)
	_, err = octogit.LoadKeys(ctx, badCfg, cOrphan)
	require.ErrorIs(t, err, octogit.ErrNoKeys)

	// Canceled context fails immediately.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = octogit.Verify(canceled, badCfg, "", cGood)
	require.ErrorIs(t, err, context.Canceled)
	_, err = octogit.VerifySignature(canceled, badCfg, cGood)
	require.ErrorIs(t, err, context.Canceled)
	_, err = octogit.LoadKeys(canceled, badCfg, cGood)
	require.ErrorIs(t, err, context.Canceled)
	_, err = octogit.LoadDelegations(canceled, badCfg, cGood)
	require.ErrorIs(t, err, context.Canceled)
	_, err = octogit.LoadPinHash(canceled, badCfg, cGood)
	require.ErrorIs(t, err, context.Canceled)

	// Malformed/tampered SSH signature -> ErrInvalidSignature.
	repo, err := git.PlainOpen(badDir)
	require.NoError(t, err)
	rawBadSig := []byte("tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n" +
		"author A <a@b.c> 1797328800 +0000\n" +
		"committer A <a@b.c> 1797328800 +0000\n" +
		"gpgsig -----BEGIN SSH SIGNATURE-----\n" +
		" bm90LXNzaHNpZw==\n" +
		" -----END SSH SIGNATURE-----\n\nmsg\n")
	obj := repo.Storer.NewEncodedObject()
	obj.SetType(plumbing.CommitObject)
	obj.SetSize(int64(len(rawBadSig)))
	w, err := obj.Writer()
	require.NoError(t, err)
	_, err = w.Write(rawBadSig)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	badHash, err := repo.Storer.SetEncodedObject(obj)
	require.NoError(t, err)

	_, err = octogit.VerifySignature(ctx, badCfg, badHash.String())
	require.ErrorIs(t, err, octogit.ErrInvalidSignature)
}

func TestRepoLockIsSharedForReadersAndExclusiveForWriters(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	cfg := octogit.Config{Dir: dir}
	maint := newTestIdentity(t)

	// The lock file every caller of this package takes for one repository.
	held := flock.New(filepath.Join(dir, ".git", "octo.lock"))
	ok, err := held.TryLock()
	require.NoError(t, err)
	require.True(t, ok)

	t.Cleanup(func() { _ = held.Unlock() })

	shortCtx, cancelShort := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancelShort()

	_, err = octogit.LoadKeys(shortCtx, cfg, "HEAD")
	require.ErrorIs(t, err, context.DeadlineExceeded, "a reader waits for an exclusive holder")

	_, err = octogit.CommitSignedWith(shortCtx, cfg, maint.signer, authorAt(time.Unix(0, 0)), "msg")
	require.ErrorIs(t, err, context.DeadlineExceeded, "a writer waits for an exclusive holder")

	require.NoError(t, held.Unlock())

	readerCtx, cancelReader := context.WithTimeout(ctx, 5*time.Second)
	defer cancelReader()

	_, err = octogit.LoadKeys(readerCtx, cfg, "HEAD")
	require.NotErrorIs(t, err, context.DeadlineExceeded, "the lock is free again")

	// Readers share: two of them run at once instead of queueing.
	shared := flock.New(filepath.Join(dir, ".git", "octo.lock"))
	ok, err = shared.TryRLock()
	require.NoError(t, err)
	require.True(t, ok)

	t.Cleanup(func() { _ = shared.Unlock() })

	for range 2 {
		go func() {
			_, _ = octogit.LoadKeys(readerCtx, cfg, "HEAD")
		}()
	}

	require.NoFileExists(t, dir+".lock")
}

func appendRepoConfig(t *testing.T, dir string, text string) {
	t.Helper()

	f, err := os.OpenFile(filepath.Join(dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	_, err = f.WriteString(text)
	require.NoError(t, err)
}

func setRepoUserConfig(t *testing.T, dir string, signingKey string) {
	t.Helper()
	appendRepoConfig(t, dir, fmt.Sprintf("\n[user]\n\tname = Test User\n\temail = test@example.com\n\tsigningKey = %s\n", signingKey))
}

func newTestKeyPair(t *testing.T) (string, ssh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600))
	require.NoError(t, os.WriteFile(keyPath+".pub", ssh.MarshalAuthorizedKey(signer.PublicKey()), 0o600))
	return keyPath, signer
}

// newEncryptedTestKeyPair writes a passphrase-protected private key that
// ssh.ParsePrivateKey refuses to load without the passphrase, plus its .pub.
func newEncryptedTestKeyPair(t *testing.T, passphrase string) (string, ssh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	require.NoError(t, err)
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600))
	require.NoError(t, os.WriteFile(keyPath+".pub", ssh.MarshalAuthorizedKey(signer.PublicKey()), 0o600))
	return keyPath, signer
}

func commitSignedFile(ctx context.Context, t *testing.T, dir string) string {
	t.Helper()
	writeFile(t, dir, "file.txt", "hello\n")
	require.NoError(t, octogit.StageAll(ctx, dir))
	sha, err := octogit.CommitSigned(ctx, dir, "genesis")
	require.NoError(t, err)
	return sha
}

func TestInitCreatesRepoOnMain(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, octogit.Init(dir))

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	head, err := repo.Reference(plumbing.HEAD, false)
	require.NoError(t, err)
	require.Equal(t, plumbing.SymbolicReference, head.Type())
	require.Equal(t, plumbing.NewBranchReferenceName("main"), head.Target())

	cfg, err := repo.Config()
	require.NoError(t, err)
	require.Equal(t, "ssh", cfg.GPG.Format)

	// Failure path: initializing over an existing repository fails.
	require.Error(t, octogit.Init(dir))
}

func TestCommitSignedForcesSSHFormat(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	keyPath, signer := newTestKeyPair(t)
	setRepoUserConfig(t, dir, keyPath)
	appendRepoConfig(t, dir, "\n[gpg]\n\tformat = openpgp\n")

	sha := commitSignedFile(ctx, t, dir)
	c, err := octogit.VerifySignature(ctx, octogit.Config{Dir: dir}, sha)
	require.NoError(t, err)
	require.Equal(t, ssh.FingerprintSHA256(signer.PublicKey()), c.Fingerprint)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	cfg, err := repo.Config()
	require.NoError(t, err)
	require.Equal(t, "ssh", cfg.GPG.Format)
}

func TestCommitSignedSigningKeyResolution(t *testing.T) {
	ctx := context.Background()

	t.Run("public key path strips .pub", func(t *testing.T) {
		dir := initTestRepo(t)
		keyPath, signer := newTestKeyPair(t)
		setRepoUserConfig(t, dir, keyPath+".pub")

		sha := commitSignedFile(ctx, t, dir)
		c, err := octogit.VerifySignature(ctx, octogit.Config{Dir: dir}, sha)
		require.NoError(t, err)
		require.Equal(t, ssh.FingerprintSHA256(signer.PublicKey()), c.Fingerprint)
	})

	t.Run("private key path direct", func(t *testing.T) {
		dir := initTestRepo(t)
		keyPath, signer := newTestKeyPair(t)
		setRepoUserConfig(t, dir, keyPath)

		sha := commitSignedFile(ctx, t, dir)
		c, err := octogit.VerifySignature(ctx, octogit.Config{Dir: dir}, sha)
		require.NoError(t, err)
		require.Equal(t, ssh.FingerprintSHA256(signer.PublicKey()), c.Fingerprint)
	})

	t.Run("missing key fails", func(t *testing.T) {
		dir := initTestRepo(t)
		setRepoUserConfig(t, dir, filepath.Join(t.TempDir(), "absent"))

		writeFile(t, dir, "file.txt", "hello\n")
		require.NoError(t, octogit.StageAll(ctx, dir))
		_, err := octogit.CommitSigned(ctx, dir, "genesis")
		require.Error(t, err)
		require.Contains(t, err.Error(), "loading private key")
	})
}

// askpassScript writes an SSH_ASKPASS program echoing passphrase and points
// the environment at it. SSH_ASKPASS_REQUIRE=force keeps ssh-keygen off
// /dev/tty so tests never prompt on the developer's terminal.
func askpassScript(t *testing.T, passphrase string) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "askpass.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho "+passphrase+"\n"), 0o700))
	t.Setenv("SSH_ASKPASS", script)
	t.Setenv("SSH_ASKPASS_REQUIRE", "force")
	t.Setenv("DISPLAY", ":0")
}

func TestCommitSignedFallsBackToSSHKeygen(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	keyPath, signer := newEncryptedTestKeyPair(t, "secretpw")
	setRepoUserConfig(t, dir, keyPath)
	askpassScript(t, "secretpw")

	sha := commitSignedFile(ctx, t, dir)
	c, err := octogit.VerifySignature(ctx, octogit.Config{Dir: dir}, sha)
	require.NoError(t, err)
	require.Equal(t, ssh.FingerprintSHA256(signer.PublicKey()), c.Fingerprint)
}

func TestCommitSignedInProcessKeyNeedsNoSSHKeygen(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	keyPath, signer := newTestKeyPair(t)
	setRepoUserConfig(t, dir, keyPath)
	t.Setenv("PATH", t.TempDir()) // no ssh-keygen on PATH

	sha := commitSignedFile(ctx, t, dir)
	c, err := octogit.VerifySignature(ctx, octogit.Config{Dir: dir}, sha)
	require.NoError(t, err)
	require.Equal(t, ssh.FingerprintSHA256(signer.PublicKey()), c.Fingerprint)
}

func TestCommitSignedFallbackFailureJoinsLoadError(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	keyPath, _ := newEncryptedTestKeyPair(t, "secretpw")
	setRepoUserConfig(t, dir, keyPath)
	askpassScript(t, "wrongpw") // ssh-keygen cannot decrypt either

	writeFile(t, dir, "file.txt", "hello\n")
	require.NoError(t, octogit.StageAll(ctx, dir))
	_, err := octogit.CommitSigned(ctx, dir, "genesis")
	require.Error(t, err)
	require.Contains(t, err.Error(), "loading private key")
	require.Contains(t, err.Error(), "ssh-keygen")
}

func TestVerifyRejectsCommitsSignedAfterRevocationCutoff(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	maint, signer := newTestIdentity(t), newTestIdentity(t)
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	cfg := octogit.Config{Dir: dir}

	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "maintainer", UUID: "alice", Version: 1, Pub: maint.pubLine}))
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "signer", UUID: "node-1", Version: 1, Pub: signer.pubLine}))
	_, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0), "init")
	require.NoError(t, err)

	writeFile(t, dir, "settings/a", "at the cutoff\n")
	atCutoff, err := octogit.CommitSignedWith(ctx, cfg, signer.signer, authorAt(t0.Add(time.Hour)), "at cutoff")
	require.NoError(t, err)
	writeFile(t, dir, "settings/a", "after the cutoff\n")
	late, err := octogit.CommitSignedWith(ctx, cfg, signer.signer, authorAt(t0.Add(2*time.Hour)), "after cutoff")
	require.NoError(t, err)

	pin, err := octogit.LoadPinHash(ctx, cfg, late)
	require.NoError(t, err)
	pinned := cfg
	pinned.Pin = pin

	ref := octogit.KeyRef{Role: "signer", UUID: "node-1", Version: 1}
	require.NoError(t, octogit.RevokeKey(cfg, ref, t0.Add(time.Hour), "stolen"))
	revoked, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0.Add(3*time.Hour)), "revoke")
	require.NoError(t, err)

	_, err = octogit.Verify(ctx, cfg, "", revoked)
	require.ErrorIs(t, err, octogit.ErrRevokedSigner)
	require.ErrorContains(t, err, late)

	// The offending commit sits below the pin, outside the walked range.
	_, err = octogit.Verify(ctx, pinned, late, revoked)
	require.ErrorIs(t, err, octogit.ErrRevokedSigner)

	// Without the late commit the same cutoff is fine: signed at it is valid.
	require.NoError(t, octogit.ResetHardTo(ctx, dir, atCutoff))
	require.NoError(t, octogit.RevokeKey(cfg, ref, t0.Add(time.Hour), "rotated"))
	clean, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0.Add(3*time.Hour)), "revoke")
	require.NoError(t, err)
	_, err = octogit.Verify(ctx, cfg, "", clean)
	require.NoError(t, err)
}

func TestVerifyAllowsMaintainerToRevokeItself(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	alice, bob := newTestIdentity(t), newTestIdentity(t)
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	cfg := octogit.Config{Dir: dir}

	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "maintainer", UUID: "alice", Version: 1, Pub: alice.pubLine}))
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "maintainer", UUID: "bob", Version: 1, Pub: bob.pubLine}))
	_, err := octogit.CommitSignedWith(ctx, cfg, alice.signer, authorAt(t0), "init")
	require.NoError(t, err)

	ref := octogit.KeyRef{Role: "maintainer", UUID: "alice", Version: 1}
	require.NoError(t, octogit.RevokeKey(cfg, ref, t0.Add(time.Hour), "leaving"))
	_, err = octogit.CommitSignedWith(ctx, cfg, alice.signer, authorAt(t0.Add(2*time.Hour)), "revoke own key")
	require.NoError(t, err)
	// Moving the cutoff earlier re-checks history, revocation commit included.
	require.NoError(t, octogit.RevokeKey(cfg, ref, t0.Add(30*time.Minute), "leaving"))
	_, err = octogit.CommitSignedWith(ctx, cfg, bob.signer, authorAt(t0.Add(3*time.Hour)), "tighten")
	require.NoError(t, err)

	_, err = octogit.Verify(ctx, cfg, "", "HEAD")
	require.NoError(t, err)
}

func TestVerifySlowClockDoesNotReopenRevokedKey(t *testing.T) {
	ctx := context.Background()
	dir := initTestRepo(t)
	maint, revoked, honest := newTestIdentity(t), newTestIdentity(t), newTestIdentity(t)
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	cfg := octogit.Config{Dir: dir}

	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "maintainer", UUID: "alice", Version: 1, Pub: maint.pubLine}))
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "signer", UUID: "old", Version: 1, Pub: revoked.pubLine}))
	require.NoError(t, octogit.AddKey(cfg, octogit.Key{Role: "signer", UUID: "node", Version: 1, Pub: honest.pubLine}))
	_, err := octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0), "init")
	require.NoError(t, err)
	require.NoError(t, octogit.RevokeKey(cfg, octogit.KeyRef{Role: "signer", UUID: "old", Version: 1}, t0.Add(time.Hour), "stolen"))
	_, err = octogit.CommitSignedWith(ctx, cfg, maint.signer, authorAt(t0.Add(time.Hour)), "revoke")
	require.NoError(t, err)

	writeFile(t, dir, "settings/a", "slow clock\n")
	slow, err := octogit.CommitSignedWith(ctx, cfg, honest.signer, authorAt(t0.Add(50*time.Minute)), "slow clock")
	require.NoError(t, err)
	res, err := octogit.Verify(ctx, cfg, "", slow)
	require.NoError(t, err)

	writeFile(t, dir, "settings/a", "evil\n")
	evil, err := octogit.CommitSignedWith(ctx, cfg, revoked.signer, authorAt(t0.Add(55*time.Minute)), "backdated")
	require.NoError(t, err)

	_, err = octogit.Verify(ctx, cfg, "", evil)
	require.ErrorIs(t, err, octogit.ErrRevokedSigner)
	pinned := cfg
	pinned.Pin = res.Pin
	_, err = octogit.Verify(ctx, pinned, slow, evil)
	require.ErrorIs(t, err, octogit.ErrRevokedSigner)
}

func TestVerifyCommitChecksOneCommit(t *testing.T) {
	ctx := context.Background()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	dir := t.TempDir()
	require.NoError(t, octogit.Init(dir))
	cfg := octogit.Config{Dir: dir}
	addKey := func(role string, id string, pub ssh.PublicKey) {
		writeFile(t, dir, "signing/"+role+"/"+id+"/1/key.pub", string(ssh.MarshalAuthorizedKey(pub)))
	}
	const ownerID, signerID, strangerID = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"

	ownerPath, owner := newTestKeyPair(t)
	signerPath, signer := newTestKeyPair(t)
	strangerPath, stranger := newTestKeyPair(t)
	commit := func(key string) error {
		setRepoUserConfig(t, dir, key)
		require.NoError(t, octogit.StageAll(ctx, dir))
		_, err := octogit.CommitSigned(ctx, dir, "commit")
		require.NoError(t, err)
		_, err = octogit.VerifyCommit(ctx, cfg, "HEAD")
		return err
	}

	addKey("maintainer", ownerID, owner.PublicKey())
	addKey("signer", signerID, signer.PublicKey())
	require.NoError(t, commit(ownerPath), "first commit")

	writeFile(t, dir, "a", "1")
	require.NoError(t, commit(signerPath))
	writeFile(t, dir, "a", "2")
	require.ErrorIs(t, commit(ownerPath), octogit.ErrUnauthorizedCommit)
	writeFile(t, dir, "a", "3")
	require.ErrorIs(t, commit(strangerPath), octogit.ErrUntrustedSigner)

	addKey("maintainer", strangerID, stranger.PublicKey())
	require.ErrorIs(t, commit(signerPath), octogit.ErrUnauthorizedStoreEdit)
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "signing", "signer")))
	require.ErrorIs(t, commit(ownerPath), octogit.ErrInvalidRevocation, "a key is revoked, not removed")
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "signing")))
	require.ErrorIs(t, commit(ownerPath), octogit.ErrNoKeys)
}
