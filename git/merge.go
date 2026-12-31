package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"sort"
	"strings"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// MergeTrees three-way merges the tree of other onto the tree of base, using
// their merge base as the common ancestor, and returns the SHA of a synthetic
// commit holding the merged tree. The commit is unreferenced: it exists so the
// merged tree can be staged with StageTreeAsIndex and diffed like any other
// rev, and it is never pushed. conflicts lists the paths both sides changed
// differently; when non-empty no commit is created and the returned SHA is
// empty.
//
// The merge is tree-level: every entry in the result is copied byte-for-byte
// from base or other, never synthesized. A path both sides changed differently
// (including delete vs modify) is a conflict rather than a content-level merge.
func MergeTrees(ctx context.Context, dir string, base string, other string) (string, []string, error) {
	err := ctx.Err()
	if err != nil {
		return "", nil, err
	}

	release, err := lockRepo(ctx, dir, false)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = release() }()

	repo, err := openRepo(dir)
	if err != nil {
		return "", nil, err
	}

	baseCommit, err := resolveCommit(repo, base)
	if err != nil {
		return "", nil, err
	}
	otherCommit, err := resolveCommit(repo, other)
	if err != nil {
		return "", nil, err
	}

	bases, err := baseCommit.MergeBase(otherCommit)
	if err != nil {
		return "", nil, fmt.Errorf("finding merge base of %s and %s: %w", base, other, err)
	}
	if len(bases) == 0 {
		return "", nil, fmt.Errorf("no merge base between %s and %s: unrelated histories", base, other)
	}
	// Criss-cross histories can yield several bases; the first is as good as
	// any for a tree-level merge.
	ancestor := bases[0]

	baseEntries, err := flattenTree(baseCommit)
	if err != nil {
		return "", nil, err
	}
	otherEntries, err := flattenTree(otherCommit)
	if err != nil {
		return "", nil, err
	}
	ancestorEntries, err := flattenTree(ancestor)
	if err != nil {
		return "", nil, err
	}

	merged := maps.Clone(baseEntries)
	var conflicts []string

	// Additions and modifications on the other side.
	for p, o := range otherEntries {
		a, inAncestor := ancestorEntries[p]
		if inAncestor && sameEntry(a, o) {
			continue
		}
		b, inBase := baseEntries[p]
		baseUntouched := inBase == inAncestor && (!inBase || sameEntry(b, a))
		if baseUntouched {
			merged[p] = o
			continue
		}
		if inBase && sameEntry(b, o) {
			// Both sides made the identical change.
			continue
		}
		conflicts = append(conflicts, p)
	}

	// Deletions on the other side.
	for p, a := range ancestorEntries {
		_, ok := otherEntries[p]
		if ok {
			continue
		}
		b, inBase := baseEntries[p]
		if !inBase {
			continue
		}
		if sameEntry(b, a) {
			delete(merged, p)
			continue
		}
		conflicts = append(conflicts, p)
	}

	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return "", conflicts, nil
	}

	hasher := plumbing.FromObjectFormat(baseCommit.Hash.Format())
	treeHash, err := writeSubtree(repo, hasher, merged)
	if err != nil {
		return "", nil, fmt.Errorf("writing merged tree: %w", err)
	}

	// The synthetic commit borrows base's identity and timestamps: it is never
	// pushed or signature-verified, only staged and diffed.
	synthetic := &object.Commit{
		TreeHash:     treeHash,
		ParentHashes: []plumbing.Hash{baseCommit.Hash},
		Author:       baseCommit.Author,
		Committer:    baseCommit.Committer,
		Message:      "octo/git: synthetic merge tree (unreferenced)\n",
	}
	obj := plumbing.NewMemoryObject(hasher)
	err = synthetic.Encode(obj)
	if err != nil {
		return "", nil, fmt.Errorf("encoding synthetic merge commit: %w", err)
	}
	hash, err := repo.Storer.SetEncodedObject(obj)
	if err != nil {
		return "", nil, fmt.Errorf("storing synthetic merge commit: %w", err)
	}

	return hash.String(), nil, nil
}

// flattenTree returns the leaf entries of commit's tree keyed by full path.
func flattenTree(c *object.Commit) (map[string]object.TreeEntry, error) {
	tree, err := c.Tree()
	if err != nil {
		return nil, fmt.Errorf("reading tree of %s: %w", c.Hash, err)
	}

	entries := make(map[string]object.TreeEntry)
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	for {
		name, entry, err := walker.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("walking tree of %s: %w", c.Hash, err)
		}
		if entry.Mode == filemode.Dir {
			continue
		}
		entries[name] = entry
	}

	return entries, nil
}

func sameEntry(a object.TreeEntry, b object.TreeEntry) bool {
	return a.Hash == b.Hash && a.Mode == b.Mode
}

// writeSubtree stores the tree for entries, whose keys are paths relative to
// the subtree root, and returns its hash. Entry hashes are reused as-is:
// every entry comes from an existing tree.
func writeSubtree(repo *git.Repository, hasher *plumbing.ObjectHasher, entries map[string]object.TreeEntry) (plumbing.Hash, error) {
	var treeEntries []object.TreeEntry
	subdirs := make(map[string]map[string]object.TreeEntry)
	for p, e := range entries {
		i := strings.IndexByte(p, '/')
		if i < 0 {
			treeEntries = append(treeEntries, object.TreeEntry{Name: p, Mode: e.Mode, Hash: e.Hash})
			continue
		}
		dir := p[:i]
		if subdirs[dir] == nil {
			subdirs[dir] = make(map[string]object.TreeEntry)
		}
		subdirs[dir][p[i+1:]] = e
	}

	for name, sub := range subdirs {
		hash, err := writeSubtree(repo, hasher, sub)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		treeEntries = append(treeEntries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: hash})
	}

	sort.Sort(object.TreeEntrySorter(treeEntries))

	tree := &object.Tree{Entries: treeEntries}
	obj := plumbing.NewMemoryObject(hasher)
	err := tree.Encode(obj)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	return repo.Storer.SetEncodedObject(obj)
}
