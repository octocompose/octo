package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"sort"
	"strings"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/index"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// HasCommit reports whether rev resolves to a commit in the repository at dir.
func HasCommit(ctx context.Context, dir string, rev string) bool {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return false
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return false
	}

	_, err = resolveCommit(repo, rev)
	return err == nil
}

// ResolveRevision resolves rev to a commit SHA in the repository at dir.
func ResolveRevision(ctx context.Context, dir string, rev string) (string, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return "", err
	}

	c, err := resolveCommit(repo, rev)
	if err != nil {
		return "", err
	}

	return c.Hash.String(), nil
}

// TreeHash returns the tree hash at path in rev. An empty path returns the
// root tree hash.
func TreeHash(ctx context.Context, dir string, rev string, subPath string) (Hash, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return "", err
	}

	return treeHashAt(repo, rev, subPath)
}

// ListFiles lists file paths under subdir at rev. Paths are relative to subdir.
func ListFiles(ctx context.Context, dir string, rev string, subdir string) ([]string, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return nil, err
	}

	files, err := readTreeFiles(repo, rev, subdir)
	if err != nil {
		return nil, err
	}

	out := make([]string, 0, len(files))
	for name := range files {
		out = append(out, name)
	}

	return out, nil
}

// ListDirs lists directory names under subdir at rev.
func ListDirs(ctx context.Context, dir string, rev string, subdir string) ([]string, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return nil, err
	}

	c, err := resolveCommit(repo, rev)
	if err != nil {
		return nil, err
	}

	root, err := c.Tree()
	if err != nil {
		return nil, err
	}

	target := root
	cleanSub := strings.Trim(subdir, "/")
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

	var dirs []string
	for _, entry := range target.Entries {
		if entry.Mode == 0o40000 {
			dirs = append(dirs, entry.Name)
		}
	}

	return dirs, nil
}

// ReadBlob reads the blob at path in rev.
func ReadBlob(ctx context.Context, dir string, rev string, filePath string) ([]byte, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return nil, err
	}

	c, err := resolveCommit(repo, rev)
	if err != nil {
		return nil, err
	}

	root, err := c.Tree()
	if err != nil {
		return nil, err
	}

	file, err := root.File(path.Clean(filePath))
	if err != nil {
		return nil, fmt.Errorf("reading %s at %s: %w", filePath, rev, err)
	}

	r, err := file.Reader()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()

	return io.ReadAll(r)
}

// ReadCommit returns the raw commit bytes for rev.
func ReadCommit(ctx context.Context, dir string, rev string) ([]byte, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return nil, err
	}

	c, err := resolveCommit(repo, rev)
	if err != nil {
		return nil, err
	}

	return rawCommitBytes(repo, c.Hash)
}

// ListRefs lists all branch, remote, and tag refs in the repository at dir.
func ListRefs(ctx context.Context, dir string) ([]string, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return nil, err
	}

	iter, err := repo.References()
	if err != nil {
		return nil, err
	}

	var out []string
	err = iter.ForEach(func(ref *plumbing.Reference) error {
		name := string(ref.Name())
		if ref.Type() == plumbing.SymbolicReference {
			return nil
		}
		if strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/remotes/") || strings.HasPrefix(name, "refs/tags/") {
			out = append(out, name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Strings(out)
	return out, nil
}

// RevListOptions carries what RevList reads.
type RevListOptions struct {
	From        string
	Range       string
	All         bool
	FirstParent bool
	Reverse     bool
	Path        string
}

// RevList lists commit SHAs matching opts in the repository at dir, like
// git rev-list. FirstParent walks only the first parent chain; Path filters
// to commits touching the path relative to their first parent.
func RevList(ctx context.Context, dir string, opts RevListOptions) ([]string, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return nil, err
	}

	// First-parent walks are done manually (go-git Log has no first-parent mode).
	if opts.FirstParent {
		return revListFirstParent(repo, opts)
	}

	if opts.All {
		return revListAll(repo, opts)
	}

	from := opts.From
	if opts.Range != "" {
		_, newRev, _ := strings.Cut(opts.Range, "..")
		if from == "" {
			from = newRev
		}
	}
	c, err := resolveCommit(repo, from)
	if err != nil {
		return nil, err
	}
	logOpts := &git.LogOptions{From: c.Hash}
	if opts.Range != "" {
		oldRev, _, _ := strings.Cut(opts.Range, "..")
		oldC, err := resolveCommit(repo, oldRev)
		if err != nil {
			return nil, err
		}
		logOpts.To = oldC.Hash
	}
	if opts.Path != "" {
		logOpts.PathFilter = pathFilterFunc(opts.Path)
	}
	iter, err := repo.Log(logOpts)
	if err != nil {
		return nil, fmt.Errorf("walking history: %w", err)
	}
	var out []string
	err = iter.ForEach(func(c *object.Commit) error {
		out = append(out, c.Hash.String())
		return nil
	})
	if err != nil {
		return nil, err
	}
	if opts.Reverse {
		slicesReverse(out)
	}
	return out, nil
}

// revListFirstParent walks the first-parent chain from opts.From (or the new
// side of opts.Range) down to the old side of opts.Range, optionally filtered
// to commits touching opts.Path.
func revListFirstParent(repo *git.Repository, opts RevListOptions) ([]string, error) {
	var start, stop plumbing.Hash
	if opts.Range != "" {
		oldRev, newRev, _ := strings.Cut(opts.Range, "..")
		newC, err := resolveCommit(repo, newRev)
		if err != nil {
			return nil, err
		}
		start = newC.Hash
		oldC, err := resolveCommit(repo, oldRev)
		if err != nil {
			return nil, err
		}
		stop = oldC.Hash
	} else {
		c, err := resolveCommit(repo, opts.From)
		if err != nil {
			return nil, err
		}
		start = c.Hash
	}
	var out []string
	cur := start
	for {
		c, err := repo.CommitObject(cur)
		if err != nil {
			return nil, fmt.Errorf("walking %s: %w", cur, err)
		}
		if opts.Range != "" && cur == stop {
			break
		}
		if opts.Path == "" {
			out = append(out, cur.String())
		} else {
			touches, err := commitTouchesPath(c, opts.Path)
			if err != nil {
				return nil, err
			}
			if touches {
				out = append(out, cur.String())
			}
		}
		if c.NumParents() == 0 {
			break
		}
		parent, err := c.Parents().Next()
		if err != nil {
			return nil, err
		}
		cur = parent.Hash
	}
	if opts.Reverse {
		slicesReverse(out)
	}
	return out, nil
}

// revListAll collects every commit reachable from any ref in topological
// order (git rev-list --all --topo-order); when opts.Reverse is set, parents
// come before children (--reverse).
func revListAll(repo *git.Repository, opts RevListOptions) ([]string, error) {
	iter, err := repo.Log(&git.LogOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("walking all refs: %w", err)
	}
	byHash := map[plumbing.Hash]*object.Commit{}
	var order []plumbing.Hash
	err = iter.ForEach(func(c *object.Commit) error {
		_, ok := byHash[c.Hash]
		if !ok {
			byHash[c.Hash] = c
			order = append(order, c.Hash)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Kahn's algorithm for parents-before-children ordering.
	children := map[plumbing.Hash][]plumbing.Hash{}
	indegree := map[plumbing.Hash]int{}
	for _, h := range order {
		c := byHash[h]
		parents := 0
		_ = c.Parents().ForEach(func(p *object.Commit) error {
			_, ok := byHash[p.Hash]
			if ok {
				children[p.Hash] = append(children[p.Hash], h)
				parents++
			}
			return nil
		})
		indegree[h] = parents
	}
	var queue []plumbing.Hash
	for _, h := range order {
		if indegree[h] == 0 {
			queue = append(queue, h)
		}
	}
	var sorted []plumbing.Hash
	for len(queue) > 0 {
		h := queue[0]
		queue = queue[1:]
		sorted = append(sorted, h)
		for _, child := range children[h] {
			indegree[child]--
			if indegree[child] == 0 {
				queue = append(queue, child)
			}
		}
	}

	var out []string
	for _, h := range sorted {
		out = append(out, h.String())
	}
	if !opts.Reverse {
		slicesReverse(out)
	}
	return out, nil
}

// pathFilterFunc returns a go-git PathFilter matching path or anything under it.
func pathFilterFunc(path string) func(string) bool {
	prefix := strings.Trim(path, "/") + "/"
	cleaned := strings.Trim(path, "/")
	return func(p string) bool {
		return p == cleaned || strings.HasPrefix(p, prefix)
	}
}

// commitTouchesPath reports whether commit c changed path relative to its
// first parent.
func commitTouchesPath(c *object.Commit, path string) (bool, error) {
	if c.NumParents() == 0 {
		// Root commit: touches when path exists in its tree.
		tree, err := c.Tree()
		if err != nil {
			return false, err
		}
		_, err = tree.FindEntry(strings.Trim(path, "/"))
		return err == nil, nil
	}
	parent, err := c.Parents().Next()
	if err != nil {
		return false, err
	}
	oldTree, err := parent.Tree()
	if err != nil {
		return false, err
	}
	newTree, err := c.Tree()
	if err != nil {
		return false, err
	}
	changes, err := object.DiffTree(oldTree, newTree)
	if err != nil {
		return false, err
	}
	prefix := strings.Trim(path, "/")
	for _, ch := range changes {
		from := ch.From.Name
		to := ch.To.Name
		if (from != "" && (from == prefix || strings.HasPrefix(from, prefix+"/"))) ||
			(to != "" && (to == prefix || strings.HasPrefix(to, prefix+"/"))) {
			return true, nil
		}
	}
	return false, nil
}

func slicesReverse(s []string) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}

// RefExists reports whether ref resolves in dir (git rev-parse --verify ref).
func RefExists(ctx context.Context, dir string, ref string) bool {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return false
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return false
	}
	_, err = repo.Reference(plumbing.ReferenceName(ref), true)
	return err == nil
}

// CommitAuthor returns the author name and email of rev (git log -1
// --format=%an%n%ae).
func CommitAuthor(ctx context.Context, dir string, rev string) (string, string, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return "", "", err
	}
	c, err := resolveCommit(repo, rev)
	if err != nil {
		return "", "", err
	}
	return c.Author.Name, c.Author.Email, nil
}

// IsAncestor reports whether old is an ancestor of newer.
func IsAncestor(ctx context.Context, dir string, old string, newer string) (bool, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return false, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return false, err
	}

	oldCommit, err := resolveCommit(repo, old)
	if err != nil {
		return false, err
	}
	newCommit, err := resolveCommit(repo, newer)
	if err != nil {
		return false, err
	}

	return oldCommit.IsAncestor(newCommit)
}

// PathExists reports whether path exists in the tree at rev.
func PathExists(ctx context.Context, dir string, rev string, filePath string) (bool, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return false, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return false, err
	}

	c, err := resolveCommit(repo, rev)
	if err != nil {
		return false, err
	}

	root, err := c.Tree()
	if err != nil {
		return false, err
	}

	cleaned := strings.Trim(path.Clean(filePath), "/")
	if cleaned == "" || cleaned == "." {
		return true, nil
	}
	_, err = root.FindEntry(cleaned)
	return err == nil, nil
}

// Checkout detaches HEAD at rev and resets index and worktree to it, so the
// full tree is materialized (git checkout --detach --force).
func Checkout(ctx context.Context, dir string, rev string) error {
	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return err
	}

	c, err := resolveCommit(repo, rev)
	if err != nil {
		return err
	}

	err = repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, c.Hash))
	if err != nil {
		return fmt.Errorf("detaching HEAD at %s: %w", rev, err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("opening worktree %s: %w", dir, err)
	}

	err = wt.Reset(&git.ResetOptions{Mode: git.HardReset})
	if err != nil {
		return fmt.Errorf("checking out %s: %w", rev, err)
	}

	return nil
}

// Stage stages the named paths in the working tree at dir.
func Stage(ctx context.Context, dir string, paths ...string) error {
	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return err
	}

	wt, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("opening worktree %s: %w", dir, err)
	}

	for _, p := range paths {
		_, err = wt.Add(p)
		if err != nil {
			return fmt.Errorf("staging %s: %w", p, err)
		}
	}

	return nil
}

// StageAll stages all changes in the working tree at dir.
func StageAll(ctx context.Context, dir string) error {
	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return err
	}

	wt, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("opening worktree %s: %w", dir, err)
	}

	err = loadUserExcludes(repo, wt)
	if err != nil {
		return err
	}
	// Not AddOptions.All: that applies the excludes to tracked files too.
	_, err = wt.Add(".")
	if err != nil {
		return fmt.Errorf("staging working tree: %w", err)
	}

	return nil
}

// CommitPathsSigned creates an SSH-signed commit on HEAD holding only the
// current state of paths (files or directories, relative to dir), leaving
// other staged and unstaged edits as they are. It returns "" when paths do not
// differ from HEAD. A path missing from both HEAD and the worktree is skipped.
// Only the repository's .gitignore applies: the user's own excludes must not
// drop a file the caller asked for.
func CommitPathsSigned(ctx context.Context, dir string, msg string, paths ...string) (string, error) {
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

	before, err := repo.Storer.Index()
	if err != nil {
		return "", fmt.Errorf("reading index: %w", err)
	}
	err = wt.Reset(&git.ResetOptions{Mode: git.MixedReset})
	if err != nil {
		return "", fmt.Errorf("resetting index: %w", err)
	}

	sha, err := commitPaths(repo, wt, dir, msg, paths)
	if err != nil {
		return "", errors.Join(err, repo.Storer.SetIndex(before))
	}

	// Put back what was staged outside paths.
	after, err := repo.Storer.Index()
	if err != nil {
		return "", fmt.Errorf("reading index: %w", err)
	}
	committed := func(e *index.Entry) bool {
		return slices.ContainsFunc(paths, func(p string) bool {
			return e.Name == p || strings.HasPrefix(e.Name, p+"/")
		})
	}
	restored := slices.DeleteFunc(slices.Clone(before.Entries), committed)
	for _, e := range after.Entries {
		if committed(e) {
			restored = append(restored, e)
		}
	}
	slices.SortFunc(restored, func(a, b *index.Entry) int { return strings.Compare(a.Name, b.Name) })
	after.Entries = restored
	err = repo.Storer.SetIndex(after)
	if err != nil {
		return "", fmt.Errorf("restoring index: %w", err)
	}

	return sha, nil
}

// commitPaths stages paths on an index equal to HEAD and commits them.
func commitPaths(repo *git.Repository, wt *git.Worktree, dir string, msg string, paths []string) (string, error) {
	for _, p := range paths {
		_, err := wt.Filesystem().Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			idx, idxErr := repo.Storer.Index()
			if idxErr != nil {
				return "", idxErr
			}
			tracked := slices.ContainsFunc(idx.Entries, func(e *index.Entry) bool {
				return e.Name == p || strings.HasPrefix(e.Name, p+"/")
			})
			if !tracked {
				continue
			}
			_, err = wt.Remove(p)
			if err != nil {
				return "", fmt.Errorf("staging removal of %s: %w", p, err)
			}
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = wt.Add(p)
		if err != nil {
			return "", fmt.Errorf("staging %s: %w", p, err)
		}
	}

	sha, err := commitIndexSigned(repo, wt, dir, msg)
	if errors.Is(err, git.ErrEmptyCommit) {
		return "", nil
	}

	return sha, err
}

// CloneOptions carries what Clone reads.
type CloneOptions struct {
	Branch       string
	SingleBranch bool
	Depth        int
	Tags         bool
}

// Init creates a new non-bare repository at dir with default branch "main"
// (git init -b main) and local gpg.format=ssh, matching the DefaultBranch
// fallback convention.
func Init(dir string) error {
	repo, err := git.PlainInit(dir, false, git.WithDefaultBranch(plumbing.NewBranchReferenceName("main")))
	if err != nil {
		return fmt.Errorf("initializing repository at %s: %w", dir, err)
	}
	err = forceSSHFormat(repo)
	if err != nil {
		return err
	}
	return nil
}

// Clone clones url into dir.
func Clone(ctx context.Context, url string, dir string, opts CloneOptions) error {
	co := &git.CloneOptions{
		URL:   url,
		Depth: opts.Depth,
	}
	if opts.Branch != "" {
		co.ReferenceName = plumbing.NewBranchReferenceName(opts.Branch)
		co.SingleBranch = opts.SingleBranch
	}
	if !opts.Tags {
		co.Tags = git.NoTags
	}

	_, err := git.PlainCloneContext(ctx, dir, co)
	if err != nil {
		return fmt.Errorf("cloning %s into %s: %w", url, dir, err)
	}

	return nil
}

// FetchOptions carries what Fetch reads.
type FetchOptions struct {
	Remote  string
	RefSpec string
	Tags    bool
	Depth   int
}

// Fetch fetches from the remote in the repository at dir.
func Fetch(ctx context.Context, dir string, opts FetchOptions) error {
	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return err
	}

	remoteName := opts.Remote
	if remoteName == "" {
		remoteName = "origin"
	}

	fo := &git.FetchOptions{
		RemoteName: remoteName,
		Depth:      opts.Depth,
		Tags:       git.AllTags,
	}
	if !opts.Tags {
		fo.Tags = git.NoTags
	}
	if opts.RefSpec != "" {
		fo.RefSpecs = []config.RefSpec{config.RefSpec(opts.RefSpec)}
	}

	err = repo.FetchContext(ctx, fo)
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("fetching from %s: %w", remoteName, err)
	}

	return nil
}

// PushOptions carries what Push reads.
type PushOptions struct {
	Remote         string
	RefSpec        string
	Force          bool
	ForceWithLease bool
}

// Push pushes refs to the remote from the repository at dir.
func Push(ctx context.Context, dir string, opts PushOptions) error {
	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return err
	}

	remoteName := opts.Remote
	if remoteName == "" {
		remoteName = "origin"
	}

	po := &git.PushOptions{
		RemoteName: remoteName,
	}
	if opts.RefSpec != "" {
		po.RefSpecs = []config.RefSpec{config.RefSpec(opts.RefSpec)}
	}
	if opts.ForceWithLease {
		po.ForceWithLease = &git.ForceWithLease{}
	} else if opts.Force {
		po.Force = true
	}

	err = repo.PushContext(ctx, po)
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("pushing to %s: %w", remoteName, err)
	}

	return nil
}

// CurrentBranch returns the short name of the branch HEAD points at in the
// repository at dir.
func CurrentBranch(ctx context.Context, dir string) (string, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return "", err
	}
	head, err := repo.Head()
	if err != nil {
		return "", err
	}
	if !head.Name().IsBranch() {
		return "", fmt.Errorf("HEAD is detached in %s", dir)
	}
	return head.Name().Short(), nil
}

// Pull fast-forwards the current branch of the repository at dir to
// remote/branch via the git CLI. It never creates commits and never touches
// uncommitted changes: a diverged or dirty tree fails, and the git output is
// included in the error.
func Pull(ctx context.Context, dir string, remote string, branch string) error {
	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	cmd := exec.CommandContext(ctx, "git", "-C", dir, "pull", "--ff-only", remote, branch) //nolint:gosec // dir, remote and branch come from the user's own checkout
	out, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail != "" {
			return fmt.Errorf("git pull --ff-only %s %s: %w: %s", remote, branch, err, detail)
		}
		return fmt.Errorf("git pull --ff-only %s %s: %w", remote, branch, err)
	}
	return nil
}
