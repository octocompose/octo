package git

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"slices"
	"strings"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"golang.org/x/crypto/ssh"
)

type gitCommitInfo struct {
	sha     string
	parents []string
	raw     []byte
}

// openRepo opens the repository at dir (bare repos included) or walks up
// from dir to the containing repository.
func openRepo(dir string) (*git.Repository, error) {
	if dir == "" {
		return nil, fmt.Errorf("repository directory is required")
	}
	repo, err := git.PlainOpen(dir)
	if err == nil {
		return repo, nil
	}
	repo, err = git.PlainOpenWithOptions(dir, &git.PlainOpenOptions{DetectDotGit: true})
	if err != nil {
		return nil, fmt.Errorf("opening repository %s: %w", dir, err)
	}

	return repo, nil
}

func resolveCommit(repo *git.Repository, rev string) (*object.Commit, error) {
	if rev == "" {
		return nil, fmt.Errorf("empty revision")
	}
	h, err := repo.ResolveRevision(plumbing.Revision(rev))
	if err != nil {
		h, err = repo.ResolveRevision(plumbing.Revision(rev + "^{commit}"))
		if err != nil {
			return nil, fmt.Errorf("resolving %s: %w", rev, err)
		}
	}
	c, err := repo.CommitObject(*h)
	if err != nil {
		return nil, fmt.Errorf("reading commit %s: %w", rev, err)
	}

	return c, nil
}

func rawCommitBytes(repo *git.Repository, hash plumbing.Hash) ([]byte, error) {
	obj, err := repo.Storer.EncodedObject(plumbing.CommitObject, hash)
	if err != nil {
		return nil, fmt.Errorf("reading raw commit %s: %w", hash, err)
	}
	r, err := obj.Reader()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()

	return io.ReadAll(r)
}

func readCommitInfo(repo *git.Repository, rev string) (gitCommitInfo, error) {
	c, err := resolveCommit(repo, rev)
	if err != nil {
		return gitCommitInfo{}, err
	}
	raw, err := rawCommitBytes(repo, c.Hash)
	if err != nil {
		return gitCommitInfo{}, err
	}
	parents := make([]string, len(c.ParentHashes))
	for i, p := range c.ParentHashes {
		parents[i] = p.String()
	}

	return gitCommitInfo{
		sha:     c.Hash.String(),
		parents: parents,
		raw:     raw,
	}, nil
}

// firstParentChain returns oldest-first commits along the first-parent chain.
// When oldRev is "" or zeroSHA, returns [commit0, ..., newRev].
// When oldRev is non-empty, verifies oldRev is an ancestor of newRev and
// returns (oldRev, ..., newRev].
func firstParentChain(ctx context.Context, repo *git.Repository, oldRev, newRev string) ([]gitCommitInfo, error) {
	newCommit, err := resolveCommit(repo, newRev)
	if err != nil {
		return nil, err
	}

	var stopHash plumbing.Hash
	hasOld := !isZeroRev(oldRev)
	if hasOld {
		oldCommit, err := resolveCommit(repo, oldRev)
		if err != nil {
			return nil, err
		}
		if oldCommit.Hash == newCommit.Hash {
			return nil, nil
		}
		anc, err := oldCommit.IsAncestor(newCommit)
		if err != nil {
			return nil, fmt.Errorf("checking ancestry %s..%s: %w", oldRev, newRev, err)
		}
		if !anc {
			return nil, fmt.Errorf("%w: %s is not an ancestor of %s", ErrHistoryRewritten, oldRev, newRev)
		}
		stopHash = oldCommit.Hash
	}

	var chain []gitCommitInfo
	cur := newCommit
	for {
		err := ctx.Err()
		if err != nil {
			return nil, err
		}
		if hasOld && cur.Hash == stopHash {
			break
		}

		raw, err := rawCommitBytes(repo, cur.Hash)
		if err != nil {
			return nil, err
		}
		parents := make([]string, len(cur.ParentHashes))
		for i, p := range cur.ParentHashes {
			parents[i] = p.String()
		}
		chain = append(chain, gitCommitInfo{
			sha:     cur.Hash.String(),
			parents: parents,
			raw:     raw,
		})

		if len(cur.ParentHashes) == 0 {
			if hasOld {
				return nil, fmt.Errorf("%w: %s is not on the first-parent chain of %s", ErrHistoryRewritten, oldRev, newRev)
			}
			break
		}
		next, err := repo.CommitObject(cur.ParentHashes[0])
		if err != nil {
			return nil, fmt.Errorf("walking parent %s: %w", cur.ParentHashes[0], err)
		}
		cur = next
	}

	slices.Reverse(chain)
	return chain, nil
}

func commitTouchesPaths(repo *git.Repository, sha string, targets []string) (bool, error) {
	c, err := resolveCommit(repo, sha)
	if err != nil {
		return false, err
	}
	curTree, err := c.Tree()
	if err != nil {
		return false, err
	}

	var parentTree *object.Tree
	if len(c.ParentHashes) > 0 {
		parent, err := repo.CommitObject(c.ParentHashes[0])
		if err != nil {
			return false, err
		}
		parentTree, err = parent.Tree()
		if err != nil {
			return false, err
		}
	} else {
		parentTree = &object.Tree{}
	}

	changes, err := parentTree.Diff(curTree)
	if err != nil {
		return false, fmt.Errorf("diffing commit %s: %w", sha, err)
	}
	for _, ch := range changes {
		for _, p := range []string{ch.From.Name, ch.To.Name} {
			if p == "" {
				continue
			}
			for _, t := range targets {
				clean := strings.Trim(t, "/")
				if p == clean || strings.HasPrefix(p, clean+"/") {
					return true, nil
				}
			}
		}
	}

	return false, nil
}

func readTreeFiles(repo *git.Repository, rev string, subPath string) (map[string][]byte, error) {
	c, err := resolveCommit(repo, rev)
	if err != nil {
		return nil, err
	}
	root, err := c.Tree()
	if err != nil {
		return nil, err
	}

	target := root
	cleanSub := strings.Trim(subPath, "/")
	if cleanSub != "" {
		sub, err := root.Tree(cleanSub)
		if err != nil {
			if errors.Is(err, object.ErrDirectoryNotFound) {
				return nil, nil
			}
			return nil, fmt.Errorf("reading tree %s at %s: %w", cleanSub, rev, err)
		}
		target = sub
	}

	files := make(map[string][]byte)
	err = target.Files().ForEach(func(f *object.File) error {
		r, err := f.Reader()
		if err != nil {
			return err
		}
		defer func() { _ = r.Close() }()

		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		files[path.Clean(f.Name)] = data
		return nil
	})
	if err != nil {
		return nil, err
	}

	return files, nil
}

func treeHashAt(repo *git.Repository, rev string, subPath string) (Hash, error) {
	c, err := resolveCommit(repo, rev)
	if err != nil {
		return "", err
	}
	root, err := c.Tree()
	if err != nil {
		return "", err
	}
	cleanSub := strings.Trim(subPath, "/")
	if cleanSub == "" {
		return Hash(root.Hash.String()), nil
	}
	entry, err := root.FindEntry(cleanSub)
	if err != nil {
		if errors.Is(err, object.ErrEntryNotFound) || errors.Is(err, object.ErrDirectoryNotFound) {
			return "", fmt.Errorf("%w: %s not found at %s", ErrNoKeys, cleanSub, rev)
		}
		return "", fmt.Errorf("finding tree %s at %s: %w", cleanSub, rev, err)
	}

	return Hash(entry.Hash.String()), nil
}

// commitSigner returns the commit signer for dir's user.signingkey. The
// private key is parsed in-process when Go can load it; when it cannot
// (FIDO2 security keys hold only a handle for the hardware token, and
// passphrase-protected keys need a prompt), signing falls back to
// ssh-keygen -Y sign - the same subprocess the git CLI uses, which talks to
// the token or asks for the passphrase itself.
func commitSigner(dir string) (git.Signer, error) {
	key, err := signingKeyPath(dir)
	if err != nil {
		return nil, err
	}
	signer, loadErr := loadSSHSigner(key)
	if loadErr == nil {
		return sshCommitSigner{signer: signer}, nil
	}
	return sshKeygenSigner{key: key, loadErr: loadErr}, nil
}

// CommitSigned creates an SSH-signed commit on HEAD with the staged index
// (git commit -S -m msg), reading user.signingkey, user.name, and user.email
// from the git config of dir. The caller stages; nothing is auto-staged.
// Returns the new commit SHA.
func CommitSigned(ctx context.Context, dir string, msg string, parents ...string) (string, error) {
	err := ctx.Err()
	if err != nil {
		return "", err
	}

	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return "", err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return "", fmt.Errorf("opening worktree %s: %w", dir, err)
	}

	return commitIndexSigned(repo, wt, dir, msg, parents...)
}

// commitIndexSigned is CommitSigned without the lock; the caller must hold it.
func commitIndexSigned(repo *git.Repository, wt *git.Worktree, dir string, msg string, parents ...string) (string, error) {
	err := forceSSHFormat(repo)
	if err != nil {
		return "", err
	}
	signer, err := commitSigner(dir)
	if err != nil {
		return "", err
	}
	name, err := ConfigValue(dir, "user.name")
	if err != nil {
		return "", err
	}
	email, err := ConfigValue(dir, "user.email")
	if err != nil {
		return "", err
	}
	if name == "" || email == "" {
		return "", fmt.Errorf("git user.name and user.email are required to commit")
	}
	sig := &object.Signature{Name: name, Email: email, When: time.Now().UTC()}

	var parentHashes []plumbing.Hash
	for _, p := range parents {
		c, err := resolveCommit(repo, p)
		if err != nil {
			return "", err
		}
		parentHashes = append(parentHashes, c.Hash)
	}

	hash, err := wt.Commit(msg, &git.CommitOptions{
		Author:    sig,
		Committer: sig,
		Parents:   parentHashes,
		Signer:    signer,
	})
	if err != nil {
		return "", fmt.Errorf("creating signed commit: %w", err)
	}
	return hash.String(), nil
}

// CommitSignedWith stages the working tree and creates an SSH-signed commit
// with the given signer and author, returning its SHA.
func CommitSignedWith(ctx context.Context, cfg Config, signer ssh.Signer, author Author, msg string, parents ...string) (string, error) {
	err := ctx.Err()
	if err != nil {
		return "", err
	}
	if signer == nil {
		return "", fmt.Errorf("SSH signer is required")
	}

	release, err := lockRepo(ctx, cfg.Dir, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = release() }()

	return commitSigned(cfg, signer, author, msg, parents...)
}

// commitSigned is CommitSigned without the lock; the caller must hold it.
func commitSigned(cfg Config, signer ssh.Signer, author Author, msg string, parents ...string) (string, error) {
	repo, err := openRepo(cfg.Dir)
	if err != nil {
		return "", err
	}
	err = forceSSHFormat(repo)
	if err != nil {
		return "", err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return "", fmt.Errorf("opening worktree %s: %w", cfg.Dir, err)
	}

	err = wt.AddWithOptions(&git.AddOptions{All: true})
	if err != nil {
		return "", fmt.Errorf("staging working tree: %w", err)
	}

	when := author.When
	if when.IsZero() {
		when = cfg.now()
	}
	sig := &object.Signature{
		Name:  author.Name,
		Email: author.Email,
		When:  when.UTC(),
	}

	var parentHashes []plumbing.Hash
	for _, p := range parents {
		c, err := resolveCommit(repo, p)
		if err != nil {
			return "", err
		}
		parentHashes = append(parentHashes, c.Hash)
	}

	hash, err := wt.Commit(msg, &git.CommitOptions{
		Author:            sig,
		Committer:         sig,
		Parents:           parentHashes,
		AllowEmptyCommits: true,
		Signer:            sshCommitSigner{signer: signer},
	})
	if err != nil {
		return "", fmt.Errorf("creating signed commit: %w", err)
	}

	return hash.String(), nil
}

type sshCommitSigner struct {
	signer ssh.Signer
}

func (s sshCommitSigner) Sign(_ context.Context, message io.Reader) ([]byte, error) {
	payload, err := io.ReadAll(message)
	if err != nil {
		return nil, err
	}

	const magic = "SSHSIG"
	const hashAlg = "sha512"
	sum := sha512.Sum512(payload)

	toSign := append([]byte(magic), ssh.Marshal(sshSigSignedData{
		Namespace:     "git",
		HashAlgorithm: hashAlg,
		Hash:          sum[:],
	})...)

	sig, err := s.signer.Sign(rand.Reader, toSign)
	if err != nil {
		return nil, fmt.Errorf("signing commit payload: %w", err)
	}

	blob := append([]byte(magic), ssh.Marshal(sshSigBlob{
		Version:       1,
		PublicKey:     s.signer.PublicKey().Marshal(),
		Namespace:     "git",
		HashAlgorithm: hashAlg,
		Signature:     ssh.Marshal(sig),
	})...)

	encoded := base64.StdEncoding.EncodeToString(blob)
	var out bytes.Buffer
	out.WriteString("-----BEGIN SSH SIGNATURE-----\n")
	for i := 0; i < len(encoded); i += 70 {
		end := min(i+70, len(encoded))
		out.WriteString(encoded[i:end])
		out.WriteByte('\n')
	}
	out.WriteString("-----END SSH SIGNATURE-----\n")

	return out.Bytes(), nil
}

// sshKeygenSigner signs commit payloads by execing ssh-keygen -Y sign, which
// produces the same SSHSIG armor sshCommitSigner builds in-process. It covers
// keys Go cannot parse: FIDO2 security keys (sk-ssh-ed25519@openssh.com),
// whose private key file holds only a handle for the hardware token, and
// passphrase-protected keys.
type sshKeygenSigner struct {
	key     string // user.signingkey path with ~ expanded; ssh-keygen resolves a .pub path itself
	loadErr error  // why the in-process load failed; joined into sign errors
}

func (s sshKeygenSigner) Sign(ctx context.Context, message io.Reader) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "ssh-keygen", "-Y", "sign", "-n", "git", "-f", s.key) //nolint:gosec // key path comes from the user's own git config
	cmd.Stdin = message
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	signErr := fmt.Errorf("ssh-keygen -Y sign -f %s: %w", s.key, err)
	detail := strings.TrimSpace(stderr.String())
	if detail != "" {
		signErr = fmt.Errorf("%w: %s", signErr, detail)
	}
	return nil, errors.Join(s.loadErr, signErr)
}
