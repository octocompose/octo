package git

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	signingDir     = "signing"
	delegationsDir = "delegations"
	aclFile        = "_acl"
)

func prefixPath(prefix string, elem string) string {
	clean := strings.Trim(prefix, "/")
	if clean == "" {
		return elem
	}

	return path.Join(clean, elem)
}

func validatePathSegment(name string, label string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("invalid %s %q", label, name)
	}

	return nil
}

func validateKeyRef(ref KeyRef) error {
	err := validatePathSegment(ref.Role, "role")
	if err != nil {
		return err
	}
	err = validatePathSegment(ref.UUID, "uuid")
	if err != nil {
		return err
	}
	if ref.Version < 1 {
		return fmt.Errorf("invalid key version %d (must be >= 1)", ref.Version)
	}

	return nil
}

func keyDirFS(cfg Config, ref KeyRef) (string, error) {
	if cfg.Dir == "" {
		return "", fmt.Errorf("repository directory is required")
	}
	err := validateKeyRef(ref)
	if err != nil {
		return "", err
	}
	rel := prefixPath(cfg.Prefix, path.Join(cfg.signingDirName(), ref.Role, ref.UUID, strconv.Itoa(ref.Version)))

	return filepath.Join(cfg.Dir, filepath.FromSlash(rel)), nil
}

// LoadKeys reads all key entries (active and expired/revoked) from signing/ at rev.
func LoadKeys(ctx context.Context, cfg Config, rev string) (Keys, error) {
	err := ctx.Err()
	if err != nil {
		return nil, err
	}
	release, err := lockRepo(ctx, cfg.Dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(cfg.Dir)
	if err != nil {
		return nil, err
	}

	files, err := readTreeFiles(repo, rev, prefixPath(cfg.Prefix, cfg.signingDirName()))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}

	return parseSigningFiles(files)
}

// LoadKeysWorktree reads all key entries from the signing/ directory in the
// working tree at cfg.Dir, including uncommitted changes. cfg.Prefix is
// relative to cfg.Dir, which must be the directory holding signing/.
func LoadKeysWorktree(cfg Config) (Keys, error) {
	root := filepath.Join(cfg.Dir, filepath.FromSlash(prefixPath(cfg.Prefix, cfg.signingDirName())))
	files := map[string][]byte{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p) //nolint:gosec // reading the key store the user asked to check
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = data
		return nil
	})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}

	return parseSigningFiles(files)
}

func parseSigningFiles(files map[string][]byte) (Keys, error) {
	type entryFiles struct {
		ref     KeyRef
		pub     []byte
		hasPub  bool
		expiry  []byte
		hasExp  bool
		comment []byte
		scopes  []byte
	}

	entries := make(map[KeyRef]*entryFiles)
	for rel, data := range files {
		parts := strings.Split(rel, "/")
		if len(parts) != 4 {
			continue
		}
		ver, err := strconv.Atoi(parts[2])
		if err != nil || ver < 1 {
			return nil, fmt.Errorf("invalid key version %q in %s", parts[2], rel)
		}
		ref := KeyRef{Role: parts[0], UUID: parts[1], Version: ver}
		e, ok := entries[ref]
		if !ok {
			e = &entryFiles{ref: ref}
			entries[ref] = e
		}
		switch parts[3] {
		case "key.pub":
			e.pub = data
			e.hasPub = true
		case "expiry":
			e.expiry = data
			e.hasExp = true
		case "comment":
			e.comment = data
		case "scopes":
			e.scopes = data
		}
	}

	keys := make(Keys, 0, len(entries))
	for _, e := range entries {
		if !e.hasPub {
			return nil, fmt.Errorf("%w: missing key.pub for %s/%s/%d", ErrNoKeys, e.ref.Role, e.ref.UUID, e.ref.Version)
		}
		pubLine := strings.TrimSpace(string(e.pub))
		pubKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pubLine)) //nolint:dogsled // ssh.ParseAuthorizedKey returns 5 values
		if err != nil {
			return nil, fmt.Errorf("parsing key.pub for %s/%s/%d: %w", e.ref.Role, e.ref.UUID, e.ref.Version, err)
		}

		k := Key{
			Role:        e.ref.Role,
			UUID:        e.ref.UUID,
			Version:     e.ref.Version,
			Pub:         pubLine,
			Fingerprint: ssh.FingerprintSHA256(pubKey),
			Comment:     strings.TrimSpace(string(e.comment)),
			Scopes:      parseScopes(e.scopes),
		}
		if e.hasExp {
			exp, reason, err := parseExpiry(e.expiry)
			if err != nil {
				return nil, fmt.Errorf("parsing expiry for %s/%s/%d: %w", e.ref.Role, e.ref.UUID, e.ref.Version, err)
			}
			k.Expiry = exp
			k.RevokeReason = reason
		}
		keys = append(keys, k)
	}

	slices.SortFunc(keys, func(a, b Key) int {
		c := cmp.Compare(a.Role, b.Role)
		if c != 0 {
			return c
		}
		c = cmp.Compare(a.UUID, b.UUID)
		if c != 0 {
			return c
		}

		return cmp.Compare(a.Version, b.Version)
	})

	return keys, nil
}

func parseExpiry(data []byte) (time.Time, string, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return time.Time{}, "", fmt.Errorf("%w: empty expiry file", ErrInvalidRevocation)
	}
	lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	line1 := strings.TrimSpace(lines[0])
	if !strings.HasSuffix(line1, "Z") {
		return time.Time{}, "", fmt.Errorf("%w: timestamp %q must be RFC 3339 UTC ending in Z", ErrInvalidRevocation, line1)
	}
	ts, err := time.Parse(time.RFC3339, line1)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("%w: parsing timestamp %q: %w", ErrInvalidRevocation, line1, err)
	}
	var reason string
	if len(lines) > 1 {
		reason = strings.TrimSpace(lines[1])
	}

	return ts.UTC(), reason, nil
}

func parseScopes(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		out = append(out, t)
	}

	return out
}

// LoadDelegations reads all delegations/<label>/ entries at rev.
func LoadDelegations(ctx context.Context, cfg Config, rev string) ([]Delegation, error) {
	err := ctx.Err()
	if err != nil {
		return nil, err
	}
	release, err := lockRepo(ctx, cfg.Dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(cfg.Dir)
	if err != nil {
		return nil, err
	}

	files, err := readTreeFiles(repo, rev, prefixPath(cfg.Prefix, delegationsDir))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}

	byLabel := make(map[string]*Delegation)
	for rel, data := range files {
		parts := strings.Split(rel, "/")
		if len(parts) != 2 {
			continue
		}
		label, field := parts[0], parts[1]
		d, ok := byLabel[label]
		if !ok {
			d = &Delegation{Label: label}
			byLabel[label] = d
		}
		val := strings.TrimSpace(string(data))
		switch field {
		case "repo_read":
			d.Read = val
		case "repo_write":
			d.Write = val
		case "signers_hash":
			d.Pin = Hash(val)
		}
	}

	out := make([]Delegation, 0, len(byLabel))
	for _, d := range byLabel {
		out = append(out, *d)
	}
	slices.SortFunc(out, func(a, b Delegation) int {
		return cmp.Compare(a.Label, b.Label)
	})

	return out, nil
}

// LoadPinHash returns the signing/ tree hash at rev for callers that record pins.
func LoadPinHash(ctx context.Context, cfg Config, rev string) (Hash, error) {
	err := ctx.Err()
	if err != nil {
		return "", err
	}
	release, err := lockRepo(ctx, cfg.Dir, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(cfg.Dir)
	if err != nil {
		return "", err
	}

	return treeHashAt(repo, rev, prefixPath(cfg.Prefix, cfg.signingDirName()))
}

// AddKey writes a key entry under signing/<role>/<uuid>/<version>/ in the working tree.
func AddKey(cfg Config, k Key) error {
	release, err := lockRepoWait(cfg.Dir, cfg.lockTimeout())
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	return addKey(cfg, k)
}

// AddKeyAndCommit writes a key entry and creates an SSH-signed commit in one
// lock hold, so no other process can interleave between the write and the commit.
func AddKeyAndCommit(ctx context.Context, cfg Config, k Key, signer ssh.Signer, author Author, msg string, parents ...string) (string, error) {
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

	err = addKey(cfg, k)
	if err != nil {
		return "", err
	}

	return commitSigned(cfg, signer, author, msg, parents...)
}

func addKey(cfg Config, k Key) error {
	dir, err := keyDirFS(cfg, k.Ref())
	if err != nil {
		return err
	}
	pubLine := strings.TrimSpace(k.Pub)
	pubKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pubLine)) //nolint:dogsled // ssh.ParseAuthorizedKey returns 5 values
	if err != nil {
		return fmt.Errorf("invalid SSH public key: %w", err)
	}
	if pubKey == nil {
		return fmt.Errorf("invalid SSH public key: empty")
	}

	err = writeAtomic(filepath.Join(dir, "key.pub"), []byte(pubLine+"\n"))
	if err != nil {
		return err
	}
	if k.Comment != "" {
		err = writeAtomic(filepath.Join(dir, "comment"), []byte(strings.TrimSpace(k.Comment)+"\n"))
		if err != nil {
			return err
		}
	}
	if !k.Expiry.IsZero() {
		err = revokeKey(cfg, k.Ref(), k.Expiry, k.RevokeReason)
		if err != nil {
			return err
		}
	}
	if len(k.Scopes) > 0 {
		err = setScopes(cfg, k.Ref(), k.Scopes)
		if err != nil {
			return err
		}
	}

	return nil
}

// RevokeKey writes expiry (RFC 3339 UTC timestamp and optional reason) for ref in place.
func RevokeKey(cfg Config, ref KeyRef, at time.Time, reason string) error {
	release, err := lockRepoWait(cfg.Dir, cfg.lockTimeout())
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	return revokeKey(cfg, ref, at, reason)
}

func revokeKey(cfg Config, ref KeyRef, at time.Time, reason string) error {
	dir, err := keyDirFS(cfg, ref)
	if err != nil {
		return err
	}
	if at.IsZero() {
		return fmt.Errorf("%w: revocation timestamp is required", ErrInvalidRevocation)
	}
	trimmedReason := strings.TrimSpace(reason)
	if strings.ContainsAny(trimmedReason, "\r\n") {
		return fmt.Errorf("%w: revocation reason must be a single line", ErrInvalidRevocation)
	}

	var b strings.Builder
	b.WriteString(at.UTC().Truncate(time.Second).Format(time.RFC3339))
	b.WriteByte('\n')
	if trimmedReason != "" {
		b.WriteString(trimmedReason)
		b.WriteByte('\n')
	}

	return writeAtomic(filepath.Join(dir, "expiry"), []byte(b.String()))
}

// SetScopes writes the scopes file for an accessor key entry in the working tree.
func SetScopes(cfg Config, ref KeyRef, scopes []string) error {
	release, err := lockRepoWait(cfg.Dir, cfg.lockTimeout())
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	return setScopes(cfg, ref, scopes)
}

func setScopes(cfg Config, ref KeyRef, scopes []string) error {
	dir, err := keyDirFS(cfg, ref)
	if err != nil {
		return err
	}
	if ref.Role == "signer" || ref.Role == "maintainer" {
		return fmt.Errorf("role %q cannot carry scopes", ref.Role)
	}

	var b strings.Builder
	for _, s := range scopes {
		t := strings.TrimSpace(s)
		if t == "" {
			continue
		}
		if strings.ContainsAny(t, "\r\n") {
			return fmt.Errorf("scope %q must be a single line", s)
		}
		b.WriteString(t)
		b.WriteByte('\n')
	}

	return writeAtomic(filepath.Join(dir, "scopes"), []byte(b.String()))
}

func writeAtomic(dest string, data []byte) error {
	err := os.MkdirAll(filepath.Dir(dest), 0o750)
	if err != nil {
		return fmt.Errorf("creating directory %s: %w", filepath.Dir(dest), err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".octogit-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()

	_, err = tmp.Write(data)
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	err = tmp.Chmod(0o644)
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	err = tmp.Close()
	if err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	return os.Rename(tmpPath, dest)
}
