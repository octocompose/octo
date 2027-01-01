package git

import (
	"context"
	"fmt"
	"sort"
	"strings"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/utils/merkletrie"
)

// DiffTreeRoot lists the files changed by commit sha, including the root
// commit (git diff-tree --no-commit-id --name-only -r --root sha).
func DiffTreeRoot(ctx context.Context, dir string, sha string) ([]string, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return nil, err
	}
	c, err := resolveCommit(repo, sha)
	if err != nil {
		return nil, err
	}

	var oldTree *object.Tree
	if c.NumParents() > 0 {
		parent, err := c.Parents().Next()
		if err != nil {
			return nil, err
		}
		oldTree, err = parent.Tree()
		if err != nil {
			return nil, err
		}
	}
	newTree, err := c.Tree()
	if err != nil {
		return nil, err
	}
	changes, err := object.DiffTree(oldTree, newTree)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ch := range changes {
		name := ch.To.Name
		if name == "" {
			name = ch.From.Name
		}
		if name != "" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// DiffEntry is one name-status diff entry (status letter + repo-relative path).
type DiffEntry struct {
	Status string
	Path   string
}

// DiffNameStatus lists changes between two commits as name-status entries
// (git diff --name-status --no-renames a b -- paths...).
func DiffNameStatus(ctx context.Context, dir string, a string, b string, paths ...string) ([]DiffEntry, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return nil, err
	}
	treeA, err := commitTree(repo, a)
	if err != nil {
		return nil, err
	}
	treeB, err := commitTree(repo, b)
	if err != nil {
		return nil, err
	}
	changes, err := object.DiffTree(treeA, treeB)
	if err != nil {
		return nil, err
	}
	var out []DiffEntry
	for _, ch := range changes {
		name := ch.To.Name
		if name == "" {
			name = ch.From.Name
		}
		if name == "" || !pathUnder(name, paths) {
			continue
		}
		out = append(out, DiffEntry{Status: changeStatus(ch), Path: name})
	}
	return out, nil
}

// DiffPathsVsBase returns the sorted union of paths changed between base and
// HEAD, between base and the working tree/index, and untracked paths,
// optionally restricted to the under prefixes (git diff base...HEAD, git diff
// base, git ls-files --others --exclude-standard).
func DiffPathsVsBase(ctx context.Context, dir string, base string, under ...string) ([]string, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return nil, err
	}
	w, err := repo.Worktree()
	if err != nil {
		return nil, err
	}

	err = loadUserExcludes(repo, w)
	if err != nil {
		return nil, err
	}

	set := map[string]struct{}{}

	baseC, err := resolveCommit(repo, base)
	if err != nil {
		return nil, err
	}
	headRef, err := repo.Head()
	if err != nil {
		return nil, err
	}
	headC, err := repo.CommitObject(headRef.Hash())
	if err != nil {
		return nil, err
	}

	// Committed changes base...HEAD (merge-base..HEAD).
	bases, err := baseC.MergeBase(headC)
	if err != nil {
		return nil, err
	}
	committedBase := baseC
	if len(bases) > 0 {
		committedBase = bases[0]
	}
	baseTree, err := committedBase.Tree()
	if err != nil {
		return nil, err
	}
	headTree, err := headC.Tree()
	if err != nil {
		return nil, err
	}
	committed, err := object.DiffTree(baseTree, headTree)
	if err != nil {
		return nil, err
	}
	for _, ch := range committed {
		name := ch.To.Name
		if name == "" {
			name = ch.From.Name
		}
		if name != "" {
			set[name] = struct{}{}
		}
	}

	// Uncommitted (index/worktree vs HEAD) and untracked.
	status, err := w.Status()
	if err != nil {
		return nil, err
	}
	for p, fs := range status {
		if fs.Staging == git.Untracked && fs.Worktree == git.Untracked {
			set[p] = struct{}{}
			continue
		}
		if fs.Staging != git.Unmodified || fs.Worktree != git.Unmodified {
			set[p] = struct{}{}
		}
	}

	var out []string
	for p := range set {
		if pathUnder(p, under) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}

// IndexDiffersFromHead reports whether the index has staged changes relative
// to HEAD (inverse of git diff --cached --quiet succeeding).
func IndexDiffersFromHead(ctx context.Context, dir string) (bool, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return false, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return false, err
	}
	w, err := repo.Worktree()
	if err != nil {
		return false, err
	}
	status, err := w.Status()
	if err != nil {
		return false, err
	}
	for _, fs := range status {
		if fs.Staging != git.Unmodified && fs.Staging != git.Untracked {
			return true, nil
		}
	}
	return false, nil
}

// ChangedFiles lists the files in the working tree at dir that differ from
// HEAD, staged, unstaged and untracked ones, without untracked ignored files.
func ChangedFiles(ctx context.Context, dir string) ([]string, error) {
	release, err := lockRepo(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return nil, err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("opening worktree %s: %w", dir, err)
	}
	err = loadUserExcludes(repo, wt)
	if err != nil {
		return nil, err
	}
	status, err := wt.Status()
	if err != nil {
		return nil, fmt.Errorf("reading status of %s: %w", dir, err)
	}

	var out []string
	for name, fs := range status {
		if fs.Staging != git.Unmodified || fs.Worktree != git.Unmodified {
			out = append(out, name)
		}
	}
	sort.Strings(out)

	return out, nil
}

// commitTree resolves rev to its root tree.
func commitTree(repo *git.Repository, rev string) (*object.Tree, error) {
	c, err := resolveCommit(repo, rev)
	if err != nil {
		return nil, err
	}
	t, err := c.Tree()
	if err != nil {
		return nil, fmt.Errorf("reading tree of %s: %w", rev, err)
	}
	return t, nil
}

func changeStatus(ch *object.Change) string {
	action, err := ch.Action()
	if err != nil {
		return "M"
	}
	switch action {
	case merkletrie.Insert:
		return "A"
	case merkletrie.Delete:
		return "D"
	default:
		return "M"
	}
}

func pathUnder(p string, paths []string) bool {
	if len(paths) == 0 {
		return true
	}
	for _, prefix := range paths {
		prefix = strings.Trim(prefix, "/")
		if prefix == "" || p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}
