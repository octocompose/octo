package git_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	octogit "github.com/octocompose/octo/git"
)

// mergeTestRepo builds a repo on main with one committed file and returns the
// dir and the base commit SHA.
func mergeTestRepo(t *testing.T) (string, string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", t.TempDir()+"/gitconfig")

	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	configTestRepo(t, dir)
	writeFile(t, dir, "apps/myapp/v1.0.0/r1/chart.cue", "package myapp\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")

	return dir, runGit(t, dir, "rev-parse", "HEAD")
}

// commitOn writes files on the current branch and commits them, returning the
// new HEAD SHA.
func commitOn(t *testing.T, dir string, msg string, files map[string]string) string {
	t.Helper()
	for rel, content := range files {
		writeFile(t, dir, rel, content)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", msg)
	return runGit(t, dir, "rev-parse", "HEAD")
}

func TestMergeTreesFreshBranchKeepsOtherTree(t *testing.T) {
	ctx := context.Background()
	dir, baseSHA := mergeTestRepo(t)

	runGit(t, dir, "checkout", "-b", "pr")
	prSHA := commitOn(t, dir, "pr", map[string]string{"apps/myapp/v2.0.0/r1/chart.cue": "package myapp\n"})

	// Base is an ancestor of the PR head: the merged tree is the PR tree.
	mergedSHA, conflicts, err := octogit.MergeTrees(ctx, dir, baseSHA, prSHA)
	require.NoError(t, err)
	require.Empty(t, conflicts)

	mergedTree, err := octogit.TreeHash(ctx, dir, mergedSHA, "")
	require.NoError(t, err)
	prTree, err := octogit.TreeHash(ctx, dir, prSHA, "")
	require.NoError(t, err)
	require.Equal(t, prTree, mergedTree)
}

func TestMergeTreesStaleBranchAppliesPatchOnTopOfBase(t *testing.T) {
	ctx := context.Background()
	dir, _ := mergeTestRepo(t)

	// PR branch cut from base, adding v2.0.0.
	runGit(t, dir, "checkout", "-b", "pr")
	prSHA := commitOn(t, dir, "pr", map[string]string{"apps/myapp/v2.0.0/r1/chart.cue": "package myapp\n"})

	// Main moves on without the PR: another release lands (the merged PR #3
	// in the reporting scenario).
	runGit(t, dir, "checkout", "main")
	mainSHA := commitOn(t, dir, "main advances", map[string]string{"apps/myapp/v1.5.0/r1/chart.cue": "package myapp\n"})

	mergedSHA, conflicts, err := octogit.MergeTrees(ctx, dir, mainSHA, prSHA)
	require.NoError(t, err)
	require.Empty(t, conflicts)

	// The merged tree keeps what base gained and adds the PR's patch.
	for _, p := range []string{
		"apps/myapp/v1.0.0/r1/chart.cue",
		"apps/myapp/v1.5.0/r1/chart.cue",
		"apps/myapp/v2.0.0/r1/chart.cue",
	} {
		ok, err := octogit.PathExists(ctx, dir, mergedSHA, p)
		require.NoError(t, err)
		require.True(t, ok, "merged tree missing %s", p)
	}

	// The effective diff against base is exactly the PR's patch: one added file.
	entries, err := octogit.DiffNameStatus(ctx, dir, mainSHA, mergedSHA)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "A", entries[0].Status)
	require.Equal(t, "apps/myapp/v2.0.0/r1/chart.cue", entries[0].Path)
}

func TestMergeTreesConflictOnDivergingEdits(t *testing.T) {
	ctx := context.Background()
	dir, _ := mergeTestRepo(t)

	runGit(t, dir, "checkout", "-b", "pr")
	prSHA := commitOn(t, dir, "pr", map[string]string{"apps/myapp/v1.0.0/r1/chart.cue": "package myapp\n// pr edit\n"})

	runGit(t, dir, "checkout", "main")
	mainSHA := commitOn(t, dir, "main edit", map[string]string{"apps/myapp/v1.0.0/r1/chart.cue": "package myapp\n// main edit\n"})

	mergedSHA, conflicts, err := octogit.MergeTrees(ctx, dir, mainSHA, prSHA)
	require.NoError(t, err)
	require.Empty(t, mergedSHA)
	require.Equal(t, []string{"apps/myapp/v1.0.0/r1/chart.cue"}, conflicts)
}

func TestMergeTreesDeleteVsModifyConflicts(t *testing.T) {
	ctx := context.Background()
	dir, _ := mergeTestRepo(t)

	runGit(t, dir, "checkout", "-b", "pr")
	runGit(t, dir, "rm", "apps/myapp/v1.0.0/r1/chart.cue")
	runGit(t, dir, "commit", "-m", "pr deletes")
	prSHA := runGit(t, dir, "rev-parse", "HEAD")

	runGit(t, dir, "checkout", "main")
	mainSHA := commitOn(t, dir, "main edits", map[string]string{"apps/myapp/v1.0.0/r1/chart.cue": "package myapp\n// main edit\n"})

	mergedSHA, conflicts, err := octogit.MergeTrees(ctx, dir, mainSHA, prSHA)
	require.NoError(t, err)
	require.Empty(t, mergedSHA)
	require.Equal(t, []string{"apps/myapp/v1.0.0/r1/chart.cue"}, conflicts)
}

func TestMergeTreesDeletionAppliesWhenBaseUntouched(t *testing.T) {
	ctx := context.Background()
	dir, _ := mergeTestRepo(t)
	writeFile(t, dir, "notes.txt", "keep\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "add notes")

	runGit(t, dir, "checkout", "-b", "pr")
	runGit(t, dir, "rm", "notes.txt")
	runGit(t, dir, "commit", "-m", "pr deletes notes")
	prSHA := runGit(t, dir, "rev-parse", "HEAD")

	// Base moves on without touching notes.txt.
	runGit(t, dir, "checkout", "main")
	mainSHA := commitOn(t, dir, "main advances", map[string]string{"apps/myapp/v1.5.0/r1/chart.cue": "package myapp\n"})

	mergedSHA, conflicts, err := octogit.MergeTrees(ctx, dir, mainSHA, prSHA)
	require.NoError(t, err)
	require.Empty(t, conflicts)

	ok, err := octogit.PathExists(ctx, dir, mergedSHA, "notes.txt")
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = octogit.PathExists(ctx, dir, mergedSHA, "apps/myapp/v1.5.0/r1/chart.cue")
	require.NoError(t, err)
	require.True(t, ok)
}

func TestMergeTreesIdenticalAddOnBothSides(t *testing.T) {
	ctx := context.Background()
	dir, _ := mergeTestRepo(t)

	runGit(t, dir, "checkout", "-b", "pr")
	prSHA := commitOn(t, dir, "pr", map[string]string{"shared.txt": "same\n"})

	runGit(t, dir, "checkout", "main")
	mainSHA := commitOn(t, dir, "main", map[string]string{"shared.txt": "same\n"})

	mergedSHA, conflicts, err := octogit.MergeTrees(ctx, dir, mainSHA, prSHA)
	require.NoError(t, err)
	require.Empty(t, conflicts)

	content, err := octogit.ReadBlob(ctx, dir, mergedSHA, "shared.txt")
	require.NoError(t, err)
	require.Equal(t, "same\n", string(content))
}

func TestMergeTreesUnrelatedHistories(t *testing.T) {
	ctx := context.Background()
	dir, _ := mergeTestRepo(t)
	mainSHA := runGit(t, dir, "rev-parse", "HEAD")

	// A second root commit on an orphan branch.
	runGit(t, dir, "checkout", "--orphan", "other")
	runGit(t, dir, "rm", "-rf", ".")
	otherSHA := commitOn(t, dir, "unrelated", map[string]string{"x.txt": "x\n"})

	_, _, err := octogit.MergeTrees(ctx, dir, mainSHA, otherSHA)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unrelated histories")
}
