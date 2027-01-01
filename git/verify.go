package git

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"golang.org/x/crypto/ssh"
)

// ZeroSHA is the all-zeros object ID git uses for "no commit" (branch creation or deletion).
const ZeroSHA = "0000000000000000000000000000000000000000"

type sshSigBlob struct {
	Version       uint32
	PublicKey     []byte
	Namespace     string
	Reserved      string
	HashAlgorithm string
	Signature     []byte
}

type sshSigSignedData struct {
	Namespace     string
	Reserved      string
	HashAlgorithm string
	Hash          []byte
}

// Verify checks newRev in cfg.Dir from genesis (oldRev == "" or zero SHA) or
// incrementally over oldRev..newRev (requiring cfg.Pin) and returns the verified state.
func Verify(ctx context.Context, cfg Config, oldRev, newRev string) (Result, error) {
	err := ctx.Err()
	if err != nil {
		return Result{}, err
	}
	release, err := lockRepo(ctx, cfg.Dir, true)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(cfg.Dir)
	if err != nil {
		return Result{}, err
	}

	signingSub := prefixPath(cfg.Prefix, cfg.signingDirName())
	storePaths := []string{signingSub, prefixPath(cfg.Prefix, aclFile)}

	var activeKeys Keys
	// latest is the newest committer time on the chain so far: a commit with a
	// slow clock must not reopen the window of a revoked key.
	var latest time.Time
	var chain []gitCommitInfo
	var history []gitCommitInfo
	var lastVerified Commit

	if isZeroRev(oldRev) {
		chain, err = firstParentChain(ctx, repo, "", newRev)
		if err != nil {
			return Result{}, err
		}
		if len(chain) == 0 {
			return Result{}, fmt.Errorf("%w: no commits found at %s", ErrNoKeys, newRev)
		}

		c0 := chain[0]
		if cfg.Pin != "" {
			gotPin, err := treeHashAt(repo, c0.sha, signingSub)
			if err != nil {
				return Result{}, err
			}
			if gotPin != cfg.Pin {
				return Result{}, fmt.Errorf("%w: commit 0 (%s) signing/ hash %s != %s", ErrPinMismatch, c0.sha, gotPin, cfg.Pin)
			}
		}

		files0, err := readTreeFiles(repo, c0.sha, signingSub)
		if err != nil {
			return Result{}, err
		}
		keys0, err := parseSigningFiles(files0)
		if err != nil {
			return Result{}, err
		}
		if len(keys0) == 0 {
			return Result{}, fmt.Errorf("%w: commit 0 (%s) defines no keys", ErrNoKeys, c0.sha)
		}

		verified0, err := verifyCommitAgainstKeys(cfg, c0, mergeKeys(keys0, cfg.Inherited), time.Time{}, true)
		if err != nil {
			return Result{}, fmt.Errorf("commit 0 (%s): %w", c0.sha, err)
		}
		activeKeys = keys0
		latest = verified0.CommitterTime
		lastVerified = verified0
		history = append(history, c0)
		chain = chain[1:]
	} else {
		if cfg.Pin == "" {
			return Result{}, fmt.Errorf("%w: cfg.Pin is required for incremental verification from %s", ErrPinMismatch, oldRev)
		}
		oldPin, err := treeHashAt(repo, oldRev, signingSub)
		if err != nil {
			return Result{}, err
		}
		if oldPin != cfg.Pin {
			return Result{}, fmt.Errorf("%w: %s signing/ hash %s != %s", ErrPinMismatch, oldRev, oldPin, cfg.Pin)
		}

		oldFiles, err := readTreeFiles(repo, oldRev, signingSub)
		if err != nil {
			return Result{}, err
		}
		activeKeys, err = parseSigningFiles(oldFiles)
		if err != nil {
			return Result{}, err
		}
		if len(activeKeys) == 0 {
			return Result{}, fmt.Errorf("%w: %s defines no keys", ErrNoKeys, oldRev)
		}

		oldInfo, err := readCommitInfo(repo, oldRev)
		if err != nil {
			return Result{}, err
		}
		history, err = firstParentChain(ctx, repo, "", oldRev)
		if err != nil {
			return Result{}, err
		}
		for _, h := range history {
			at, err := parseCommitterTime(h.raw)
			if err != nil {
				return Result{}, fmt.Errorf("commit %s: %w", h.sha, err)
			}
			if at.After(latest) {
				latest = at
			}
		}

		chain, err = firstParentChain(ctx, repo, oldRev, newRev)
		if err != nil {
			return Result{}, err
		}
		if len(chain) == 0 {
			touchesStore, err := commitTouchesPaths(repo, oldInfo.sha, storePaths)
			if err != nil {
				return Result{}, err
			}
			verified, err := verifyCommitAgainstKeys(cfg, oldInfo, mergeKeys(activeKeys, cfg.Inherited), time.Time{}, touchesStore)
			if err != nil {
				return Result{}, fmt.Errorf("commit %s: %w", oldInfo.sha, err)
			}

			return Result{Commit: verified, Pin: oldPin, Keys: activeKeys}, nil
		}
	}

	for _, c := range chain {
		err := ctx.Err()
		if err != nil {
			return Result{}, err
		}

		touchesStore, err := commitTouchesPaths(repo, c.sha, storePaths)
		if err != nil {
			return Result{}, err
		}

		if touchesStore {
			verified, err := verifyCommitAgainstKeys(cfg, c, mergeKeys(activeKeys, cfg.Inherited), latest, true)
			if err != nil {
				return Result{}, fmt.Errorf("store edit %s: %w", c.sha, err)
			}

			nextFiles, err := readTreeFiles(repo, c.sha, signingSub)
			if err != nil {
				return Result{}, err
			}
			nextKeys, err := parseSigningFiles(nextFiles)
			if err != nil {
				return Result{}, err
			}
			if len(nextKeys) == 0 {
				return Result{}, fmt.Errorf("%w: commit %s leaves signing/ empty", ErrNoKeys, c.sha)
			}

			err = checkMonotonicity(activeKeys, nextKeys, c.sha)
			if err != nil {
				return Result{}, err
			}
			err = checkRevokedHistory(repo, signingSub, storePaths, history, activeKeys, nextKeys)
			if err != nil {
				return Result{}, fmt.Errorf("revocation in %s: %w", c.sha, err)
			}
			if !hasActiveMaintainer(mergeKeys(nextKeys, cfg.Inherited), verified.CommitterTime) {
				return Result{}, fmt.Errorf("%w: commit %s leaves no active maintainer", ErrNoKeys, c.sha)
			}

			activeKeys = nextKeys
			if verified.CommitterTime.After(latest) {
				latest = verified.CommitterTime
			}
			lastVerified = verified
			history = append(history, c)
			continue
		}

		verified, err := verifyCommitAgainstKeys(cfg, c, mergeKeys(activeKeys, cfg.Inherited), latest, false)
		if err != nil {
			return Result{}, fmt.Errorf("commit %s: %w", c.sha, err)
		}
		if verified.CommitterTime.After(latest) {
			latest = verified.CommitterTime
		}
		lastVerified = verified
		history = append(history, c)
	}

	finalPin, err := treeHashAt(repo, lastVerified.SHA, signingSub)
	if err != nil {
		return Result{}, err
	}

	return Result{
		Commit: lastVerified,
		Pin:    finalPin,
		Keys:   activeKeys,
	}, nil
}

// VerifyCommit checks rev alone, against the keys of its first parent (its own
// for a first commit). It says nothing about the history before; Verify does.
func VerifyCommit(ctx context.Context, cfg Config, rev string) (Commit, error) {
	release, err := lockRepo(ctx, cfg.Dir, true)
	if err != nil {
		return Commit{}, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(cfg.Dir)
	if err != nil {
		return Commit{}, err
	}
	info, err := readCommitInfo(repo, rev)
	if err != nil {
		return Commit{}, err
	}

	signingSub := prefixPath(cfg.Prefix, cfg.signingDirName())
	files, err := readTreeFiles(repo, info.sha, signingSub)
	if err != nil {
		return Commit{}, err
	}
	next, err := parseSigningFiles(files)
	if err != nil {
		return Commit{}, fmt.Errorf("commit %s: %w", info.sha, err)
	}
	if len(next) == 0 {
		return Commit{}, fmt.Errorf("%w: commit %s", ErrNoKeys, info.sha)
	}

	keys := next
	storeEdit := true
	if len(info.parents) > 0 {
		files, err = readTreeFiles(repo, info.parents[0], signingSub)
		if err != nil {
			return Commit{}, fmt.Errorf("reading the parent of commit %s: %w", info.sha, err)
		}
		keys, err = parseSigningFiles(files)
		if err != nil {
			return Commit{}, fmt.Errorf("commit %s: %w", info.parents[0], err)
		}
		storeEdit, err = commitTouchesPaths(repo, info.sha, []string{signingSub, prefixPath(cfg.Prefix, aclFile)})
		if err != nil {
			return Commit{}, err
		}
		if len(keys) == 0 {
			return Commit{}, fmt.Errorf("%w: commit %s", ErrNoKeys, info.parents[0])
		}
	}

	verified, err := verifyCommitAgainstKeys(cfg, info, mergeKeys(keys, cfg.Inherited), time.Time{}, storeEdit)
	if err != nil {
		return Commit{}, fmt.Errorf("commit %s: %w", info.sha, err)
	}
	if storeEdit {
		err = checkMonotonicity(keys, next, info.sha)
		if err != nil {
			return Commit{}, err
		}
		if !hasActiveMaintainer(mergeKeys(next, cfg.Inherited), verified.CommitterTime) {
			return Commit{}, fmt.Errorf("%w: commit %s leaves no active maintainer", ErrNoKeys, info.sha)
		}
	}

	return verified, nil
}

// VerifySignature checks only the SSH commit signature of rev without consulting signing/.
func VerifySignature(ctx context.Context, cfg Config, rev string) (Commit, error) {
	err := ctx.Err()
	if err != nil {
		return Commit{}, err
	}
	release, err := lockRepo(ctx, cfg.Dir, true)
	if err != nil {
		return Commit{}, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(cfg.Dir)
	if err != nil {
		return Commit{}, err
	}
	info, err := readCommitInfo(repo, rev)
	if err != nil {
		return Commit{}, err
	}

	pubKey, committerTime, err := verifyRawCommitSignature(info.raw)
	if err != nil {
		return Commit{}, fmt.Errorf("commit %s: %w", info.sha, err)
	}

	return Commit{
		SHA:           info.sha,
		Fingerprint:   ssh.FingerprintSHA256(pubKey),
		CommitterTime: committerTime,
	}, nil
}

// FirstRevoke returns the committer timestamp of the first commit in rev's
// first-parent history that revoked the key with the given fingerprint.
func FirstRevoke(ctx context.Context, cfg Config, rev string, fingerprint string) (time.Time, error) {
	err := ctx.Err()
	if err != nil {
		return time.Time{}, err
	}
	release, err := lockRepo(ctx, cfg.Dir, true)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(cfg.Dir)
	if err != nil {
		return time.Time{}, err
	}

	signingSub := prefixPath(cfg.Prefix, cfg.signingDirName())

	chain, err := firstParentChain(ctx, repo, "", rev)
	if err != nil {
		return time.Time{}, err
	}

	for _, c := range chain {
		files, err := readTreeFiles(repo, c.sha, signingSub)
		if err != nil {
			return time.Time{}, err
		}
		keys, err := parseSigningFiles(files)
		if err != nil {
			return time.Time{}, err
		}
		for _, k := range keys {
			if k.Fingerprint == fingerprint && k.Revoked(time.Time{}) {
				info, err := readCommitInfo(repo, c.sha)
				if err != nil {
					return time.Time{}, err
				}
				return parseCommitterTime(info.raw)
			}
		}
	}

	return time.Time{}, fmt.Errorf("%w: no prior revocation commit found for %s in %s", ErrInvalidRevocation, fingerprint, rev)
}

func verifyCommitAgainstKeys(cfg Config, info gitCommitInfo, keys Keys, latest time.Time, storeEdit bool) (Commit, error) {
	if len(keys) == 0 {
		return Commit{}, ErrNoKeys
	}

	pubKey, committerTime, err := verifyRawCommitSignature(info.raw)
	if err != nil {
		return Commit{}, err
	}

	if cfg.Skew > 0 {
		diff := cfg.now().Sub(committerTime)
		if diff < 0 {
			diff = -diff
		}
		if diff > cfg.Skew {
			return Commit{}, fmt.Errorf("%w: commit time %s differs by %s (limit %s)",
				ErrTimestampSkew, committerTime.Format(time.RFC3339), diff.Truncate(time.Second), cfg.Skew)
		}
	}

	fp := ssh.FingerprintSHA256(pubKey)
	want, other := "signer", "maintainer"
	if storeEdit {
		want, other = "maintainer", "signer"
	}
	var matched *Key
	var sawRevoked bool
	var sawOther bool
	for i := range keys {
		k := &keys[i]
		if k.Fingerprint != fp {
			continue
		}
		if k.Role == other {
			sawOther = true
			continue
		}
		if k.Role != want {
			continue
		}
		// Anti-backdating: once a key is expired/revoked at latest, no
		// descendant commit signed by it is valid regardless of claimed time.
		if k.Revoked(committerTime) || (!latest.IsZero() && k.Revoked(latest)) {
			sawRevoked = true
			continue
		}
		matched = k
		break
	}

	if matched == nil {
		if sawRevoked {
			return Commit{}, fmt.Errorf("%w: %s", ErrRevokedSigner, fp)
		}
		if sawOther {
			if storeEdit {
				return Commit{}, fmt.Errorf("%w: %s has role %q", ErrUnauthorizedStoreEdit, fp, other)
			}
			return Commit{}, fmt.Errorf("%w: %s has role %q", ErrUnauthorizedCommit, fp, other)
		}

		return Commit{}, fmt.Errorf("%w: %s", ErrUntrustedSigner, fp)
	}

	return Commit{
		SHA:           info.sha,
		Fingerprint:   fp,
		Role:          matched.Role,
		UUID:          matched.UUID,
		CommitterTime: committerTime,
	}, nil
}

func checkMonotonicity(prev Keys, next Keys, sha string) error {
	nextByRef := make(map[KeyRef]Key, len(next))
	for _, k := range next {
		nextByRef[k.Ref()] = k
	}

	for _, pk := range prev {
		nk, ok := nextByRef[pk.Ref()]
		if !ok {
			return fmt.Errorf("%w: key %s/%s/%d removed at %s", ErrInvalidRevocation, pk.Role, pk.UUID, pk.Version, sha)
		}
		if nk.Fingerprint != pk.Fingerprint {
			return fmt.Errorf("%w: key %s/%s/%d fingerprint changed at %s", ErrInvalidRevocation, pk.Role, pk.UUID, pk.Version, sha)
		}
		if !pk.Expiry.IsZero() {
			if nk.Expiry.IsZero() {
				return fmt.Errorf("%w: revoked key %s/%s/%d reactivated at %s", ErrInvalidRevocation, pk.Role, pk.UUID, pk.Version, sha)
			}
			if nk.Expiry.After(pk.Expiry) {
				return fmt.Errorf("%w: key %s/%s/%d expiry moved forward at %s", ErrInvalidRevocation, pk.Role, pk.UUID, pk.Version, sha)
			}
		}
	}

	return nil
}

// checkRevokedHistory rejects a store edit whose new cutoffs fall before a
// commit the revoked key already signed. A commit revoking its own signer is
// exempt: it is what introduced the cutoff.
func checkRevokedHistory(repo *git.Repository, signingSub string, storePaths []string, history []gitCommitInfo, prev Keys, next Keys) error {
	prevExpiry := make(map[KeyRef]time.Time, len(prev))
	for _, k := range prev {
		prevExpiry[k.Ref()] = k.Expiry
	}
	revoked := map[string]bool{}
	for _, k := range next {
		if !k.Expiry.IsZero() && !k.Expiry.Equal(prevExpiry[k.Ref()]) {
			revoked[k.Fingerprint] = true
		}
	}
	if len(revoked) == 0 {
		return nil
	}

	for _, c := range history {
		pubKey, at, err := verifyRawCommitSignature(c.raw)
		if err != nil {
			return fmt.Errorf("commit %s: %w", c.sha, err)
		}
		fp := ssh.FingerprintSHA256(pubKey)
		if !revoked[fp] {
			continue
		}
		storeEdit, err := commitTouchesPaths(repo, c.sha, storePaths)
		if err != nil {
			return err
		}
		role := "signer"
		if storeEdit {
			role = "maintainer"
		}

		var cutoff time.Time
		valid := false
		for _, k := range next {
			if k.Fingerprint != fp || k.Role != role {
				continue
			}
			if k.Expiry.IsZero() || !at.After(k.Expiry) {
				valid = true
				break
			}
			cutoff = k.Expiry
		}
		if valid || cutoff.IsZero() {
			continue
		}

		if storeEdit {
			files, err := readTreeFiles(repo, c.sha, signingSub)
			if err != nil {
				return err
			}
			own, err := parseSigningFiles(files)
			if err != nil {
				return err
			}
			if slices.ContainsFunc(own, func(k Key) bool {
				return k.Fingerprint == fp && k.Role == role && k.Revoked(at)
			}) {
				continue
			}
		}

		return fmt.Errorf("%w: commit %s was signed by %s at %s, after the cutoff %s", ErrRevokedSigner, c.sha, fp, at.Format(time.RFC3339), cutoff.Format(time.RFC3339))
	}

	return nil
}

func hasActiveMaintainer(keys Keys, at time.Time) bool {
	for _, k := range keys {
		if k.Role == "maintainer" && !k.Revoked(at) {
			return true
		}
	}

	return false
}

func mergeKeys(local Keys, inherited Keys) Keys {
	if len(inherited) == 0 {
		return local
	}
	if len(local) == 0 {
		return inherited
	}
	out := make(Keys, 0, len(local)+len(inherited))
	out = append(out, local...)
	out = append(out, inherited...)

	return out
}

func verifyRawCommitSignature(raw []byte) (ssh.PublicKey, time.Time, error) {
	committerTime, err := parseCommitterTime(raw)
	if err != nil {
		return nil, time.Time{}, err
	}

	payload, armoredSig, err := splitCommitSignature(raw)
	if err != nil {
		return nil, time.Time{}, err
	}

	sigBytes, err := decodeArmoredSSHSig(armoredSig)
	if err != nil {
		return nil, time.Time{}, err
	}

	const magic = "SSHSIG"
	if len(sigBytes) < len(magic) || string(sigBytes[:len(magic)]) != magic {
		return nil, time.Time{}, fmt.Errorf("%w: missing SSHSIG magic preamble", ErrInvalidSignature)
	}

	var blob sshSigBlob
	err = ssh.Unmarshal(sigBytes[len(magic):], &blob)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: unmarshaling SSHSIG blob: %w", ErrInvalidSignature, err)
	}
	if blob.Version != 1 {
		return nil, time.Time{}, fmt.Errorf("%w: unsupported SSHSIG version %d", ErrInvalidSignature, blob.Version)
	}
	if blob.Namespace != "git" {
		return nil, time.Time{}, fmt.Errorf("%w: unexpected SSHSIG namespace %q", ErrInvalidSignature, blob.Namespace)
	}

	pubKey, err := ssh.ParsePublicKey(blob.PublicKey)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: parsing signing public key: %w", ErrInvalidSignature, err)
	}

	var sig ssh.Signature
	err = ssh.Unmarshal(blob.Signature, &sig)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: unmarshaling signature: %w", ErrInvalidSignature, err)
	}

	var digest []byte
	switch blob.HashAlgorithm {
	case "sha256":
		sum := sha256.Sum256(payload)
		digest = sum[:]
	case "sha512":
		sum := sha512.Sum512(payload)
		digest = sum[:]
	default:
		return nil, time.Time{}, fmt.Errorf("%w: unsupported hash algorithm %q", ErrInvalidSignature, blob.HashAlgorithm)
	}

	signed := append([]byte(magic), ssh.Marshal(sshSigSignedData{
		Namespace:     blob.Namespace,
		Reserved:      blob.Reserved,
		HashAlgorithm: blob.HashAlgorithm,
		Hash:          digest,
	})...)

	err = pubKey.Verify(signed, &sig)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: signature verification failed: %w", ErrInvalidSignature, err)
	}

	return pubKey, committerTime, nil
}

func parseCommitterTime(raw []byte) (time.Time, error) {
	headerBytes, _, _ := bytes.Cut(raw, []byte("\n\n"))
	for _, line := range strings.Split(string(headerBytes), "\n") {
		if !strings.HasPrefix(line, "committer ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return time.Time{}, fmt.Errorf("%w: malformed committer header", ErrInvalidSignature)
		}
		unixSec, err := strconv.ParseInt(fields[len(fields)-2], 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("%w: parsing committer timestamp: %w", ErrInvalidSignature, err)
		}

		return time.Unix(unixSec, 0).UTC(), nil
	}

	return time.Time{}, fmt.Errorf("%w: missing committer header", ErrInvalidSignature)
}

func splitCommitSignature(raw []byte) ([]byte, string, error) {
	headerBytes, bodyBytes, hasBody := bytes.Cut(raw, []byte("\n\n"))
	lines := strings.Split(string(headerBytes), "\n")

	var payloadLines []string
	var sigLines []string
	inSig := false
	foundSig := false

	for _, line := range lines {
		if inSig {
			if strings.HasPrefix(line, " ") {
				sigLines = append(sigLines, line[1:])
				continue
			}
			inSig = false
		}

		if strings.HasPrefix(line, "gpgsig ") {
			inSig = true
			foundSig = true
			sigLines = append(sigLines, strings.TrimPrefix(line, "gpgsig "))
			continue
		}

		payloadLines = append(payloadLines, line)
	}

	if !foundSig {
		return nil, "", ErrUnsignedCommit
	}

	var payload bytes.Buffer
	payload.WriteString(strings.Join(payloadLines, "\n"))
	if hasBody {
		payload.WriteString("\n\n")
		payload.Write(bodyBytes)
	}

	return payload.Bytes(), strings.Join(sigLines, "\n"), nil
}

func decodeArmoredSSHSig(armored string) ([]byte, error) {
	const beginHeader = "-----BEGIN SSH SIGNATURE-----"
	const endHeader = "-----END SSH SIGNATURE-----"

	lines := strings.Split(strings.TrimSpace(armored), "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != beginHeader || strings.TrimSpace(lines[len(lines)-1]) != endHeader {
		return nil, fmt.Errorf("%w: signature is not an SSH SIGNATURE armor block", ErrInvalidSignature)
	}

	var b64 strings.Builder
	for _, line := range lines[1 : len(lines)-1] {
		b64.WriteString(strings.TrimSpace(line))
	}

	decoded, err := base64.StdEncoding.DecodeString(b64.String())
	if err != nil {
		return nil, fmt.Errorf("%w: decoding base64 signature: %w", ErrInvalidSignature, err)
	}

	return decoded, nil
}

// CheckSharedRoot refuses a new ref whose genesis commit is not the default
// branch's (HEAD): a new ref carries no pin, so an unrelated history would vouch for
// itself. Before the default branch exists there is nothing to anchor to.
func CheckSharedRoot(ctx context.Context, dir string, newRev string) error {
	_, err := ResolveRevision(ctx, dir, "HEAD")
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	roots := make([]string, 0, 2)
	for _, rev := range []string{"HEAD", newRev} {
		commits, err := RevList(ctx, dir, RevListOptions{From: rev, FirstParent: true})
		if err != nil {
			return err
		}
		roots = append(roots, commits[len(commits)-1])
	}
	if roots[0] != roots[1] {
		return fmt.Errorf("%s is unrelated to the default branch (genesis %s, expected %s)", newRev, roots[1], roots[0])
	}

	return nil
}
