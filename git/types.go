package git

import (
	"context"
	"errors"
	"time"
)

const zeroSHA = "0000000000000000000000000000000000000000"

var (
	// ErrUnsignedCommit reports a Git commit without an SSH signature.
	ErrUnsignedCommit = errors.New("commit is not SSH-signed")
	// ErrInvalidSignature reports a malformed or cryptographically invalid SSH signature.
	ErrInvalidSignature = errors.New("invalid SSH signature")
	// ErrUntrustedSigner reports a valid SSH signature whose key is not in the trusted key set.
	ErrUntrustedSigner = errors.New("untrusted signer")
	// ErrNoKeys reports an empty or missing signing/ directory.
	ErrNoKeys = errors.New("no keys found in signing/")
	// ErrRevokedSigner reports a commit signed by a revoked or expired SSH key.
	ErrRevokedSigner = errors.New("signer key is revoked or expired")
	// ErrInvalidRevocation reports a malformed, deleted, or non-monotonic revocation.
	ErrInvalidRevocation = errors.New("invalid key revocation")
	// ErrHistoryRewritten reports a non-fast-forward history rewrite.
	ErrHistoryRewritten = errors.New("repository history is not fast-forward")
	// ErrPinMismatch reports a signing/ tree hash that does not match the expected pin.
	ErrPinMismatch = errors.New("signing tree hash does not match pin")
	// ErrUnauthorizedStoreEdit reports a signing/ or _acl edit not signed by a maintainer.
	ErrUnauthorizedStoreEdit = errors.New("store edit requires a maintainer signature")
	// ErrUnauthorizedCommit reports a history commit not signed by a signer-role key.
	ErrUnauthorizedCommit = errors.New("commit requires a signer signature")
	// ErrTimestampSkew reports a commit timestamp outside the allowed skew window.
	ErrTimestampSkew = errors.New("commit timestamp skew exceeds limit")
	// ErrLeaseRejected reports a push whose remote branch moved since the last fetch.
	ErrLeaseRejected = errors.New("remote branch moved since last fetch")
)

// Hash is a Git tree hash pinning a signing/ directory.
type Hash string

// Author identifies the author and committer of a signed commit.
type Author struct {
	Name  string
	Email string
	When  time.Time
}

// KeyRef addresses one versioned key entry under signing/<Role>/<UUID>/<Version>/.
type KeyRef struct {
	Role    string
	UUID    string
	Version int
}

// Key is one SSH public key entry loaded from signing/<Role>/<UUID>/<Version>/.
type Key struct {
	Role         string
	UUID         string
	Version      int
	Pub          string
	Fingerprint  string
	Expiry       time.Time
	RevokeReason string
	Comment      string
	Scopes       []string
}

// Ref returns the KeyRef addressing k.
func (k Key) Ref() KeyRef {
	return KeyRef{Role: k.Role, UUID: k.UUID, Version: k.Version}
}

// Revoked reports whether k is expired or revoked at time at.
func (k Key) Revoked(at time.Time) bool {
	if k.Expiry.IsZero() {
		return false
	}
	if at.IsZero() {
		return true
	}

	return !at.Before(k.Expiry)
}

// Keys is a set of Key entries loaded from signing/.
type Keys []Key

// Active returns the subset of ks that are not revoked or expired at time at.
func (ks Keys) Active(at time.Time) Keys {
	var out Keys
	for _, k := range ks {
		if !k.Revoked(at) {
			out = append(out, k)
		}
	}

	return out
}

// Config names one repository and the verification policy applied to it.
type Config struct {
	Dir    string
	Prefix string
	// SigningDir is the repository-relative directory holding key entries.
	// Defaults to "signing" when empty.
	SigningDir string
	// Pin is the expected signing/ tree hash. When oldRev is "" / zero SHA, it
	// pins commit 0 (optional; omit for TOFU). When oldRev is non-empty, it is
	// required and pins oldRev itself - never the commit-0 delegation pin.
	Pin Hash
	// LockTimeout bounds how long a writer without a context waits for the
	// repository lock. Defaults to 5 seconds when zero.
	LockTimeout time.Duration
	Inherited   Keys
	Now         func() time.Time
	Skew        time.Duration
}

// signingDirName returns the configured signing directory name or the default.
func (c Config) signingDirName() string {
	if c.SigningDir != "" {
		return c.SigningDir
	}

	return signingDir
}

// lockTimeout returns the configured lock timeout or the default.
func (c Config) lockTimeout() time.Duration {
	if c.LockTimeout > 0 {
		return c.LockTimeout
	}

	return lockWait
}

func (c Config) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}

	return time.Now().UTC()
}

// Commit describes the verified signer and metadata of a Git commit.
type Commit struct {
	SHA           string
	Fingerprint   string
	Role          string
	UUID          string
	CommitterTime time.Time
}

// Result is what a successful Verify establishes at newRev.
// Save (res.Commit.SHA, res.Pin) as the next call's (oldRev, cfg.Pin) to advance incrementally.
type Result struct {
	Commit Commit
	Pin    Hash
	Keys   Keys
}

// Delegation describes one child repository entry under delegations/<Label>/.
type Delegation struct {
	Label string
	Read  string
	Write string
	Pin   Hash
}

// Hop records one verified repository in a top-down VerifyTree walk.
type Hop struct {
	Label string
	Pin   Hash
	SHA   string
}

// RepoOpener opens a delegated child repository for VerifyTree; fetch and auth belong to the caller.
type RepoOpener func(ctx context.Context, d Delegation) (cfg Config, rev string, err error)

func isZeroRev(rev string) bool {
	return rev == "" || rev == zeroSHA
}
