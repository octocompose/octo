package git_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	octogit "github.com/octocompose/octo/git"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

func configTestRepo(t *testing.T, dir string) {
	t.Helper()
	runGit(t, dir, "config", "user.name", "Test User")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "commit.gpgsign", "false")
}

// setupPullRepos builds a bare origin with one commit on main, a local clone,
// and a second clone used to push competing changes.
func setupPullRepos(t *testing.T) (local string, other string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))

	base := t.TempDir()
	bare := filepath.Join(base, "origin.git")
	require.NoError(t, os.MkdirAll(bare, 0o750))
	runGit(t, bare, "init", "--bare", "-b", "main")

	seed := filepath.Join(base, "seed")
	runGit(t, base, "init", "-b", "main", seed)
	configTestRepo(t, seed)
	require.NoError(t, os.WriteFile(filepath.Join(seed, "file.txt"), []byte("one\n"), 0o600))
	runGit(t, seed, "add", "file.txt")
	runGit(t, seed, "commit", "-m", "initial")
	runGit(t, seed, "remote", "add", "origin", bare)
	runGit(t, seed, "push", "-u", "origin", "main")

	local = filepath.Join(base, "local")
	runGit(t, base, "clone", bare, local)
	configTestRepo(t, local)

	other = filepath.Join(base, "other")
	runGit(t, base, "clone", bare, other)
	configTestRepo(t, other)

	return local, other
}

func TestPullFastForwards(t *testing.T) {
	ctx := context.Background()
	local, other := setupPullRepos(t)

	require.NoError(t, os.WriteFile(filepath.Join(other, "file.txt"), []byte("two\n"), 0o600))
	runGit(t, other, "add", "file.txt")
	runGit(t, other, "commit", "-m", "second")
	runGit(t, other, "push", "origin", "main")
	want := runGit(t, other, "rev-parse", "HEAD")

	require.NoError(t, octogit.Pull(ctx, local, "origin", "main"))
	require.Equal(t, want, runGit(t, local, "rev-parse", "HEAD"))

	branch, err := octogit.CurrentBranch(ctx, local)
	require.NoError(t, err)
	require.Equal(t, "main", branch)
}

func TestPullDivergedFails(t *testing.T) {
	ctx := context.Background()
	local, other := setupPullRepos(t)

	// A user config that would make a plain pull rebase (and rewrite the
	// local commit): --ff-only must still refuse.
	runGit(t, local, "config", "pull.rebase", "true")

	require.NoError(t, os.WriteFile(filepath.Join(local, "local.txt"), []byte("local\n"), 0o600))
	runGit(t, local, "add", "local.txt")
	runGit(t, local, "commit", "-m", "local commit")
	before := runGit(t, local, "rev-parse", "HEAD")

	require.NoError(t, os.WriteFile(filepath.Join(other, "other.txt"), []byte("other\n"), 0o600))
	runGit(t, other, "add", "other.txt")
	runGit(t, other, "commit", "-m", "other commit")
	runGit(t, other, "push", "origin", "main")

	err := octogit.Pull(ctx, local, "origin", "main")
	require.Error(t, err)
	require.Contains(t, err.Error(), "git pull --ff-only")
	require.Equal(t, before, runGit(t, local, "rev-parse", "HEAD"), "a failed pull leaves HEAD alone")
}

func TestPullDirtyTreeFails(t *testing.T) {
	ctx := context.Background()
	local, other := setupPullRepos(t)

	require.NoError(t, os.WriteFile(filepath.Join(other, "file.txt"), []byte("two\n"), 0o600))
	runGit(t, other, "add", "file.txt")
	runGit(t, other, "commit", "-m", "second")
	runGit(t, other, "push", "origin", "main")

	// Uncommitted edit to the same file the pull would overwrite.
	require.NoError(t, os.WriteFile(filepath.Join(local, "file.txt"), []byte("dirty\n"), 0o600))

	err := octogit.Pull(ctx, local, "origin", "main")
	require.Error(t, err)
	require.Contains(t, err.Error(), "git pull --ff-only")
	data, readErr := os.ReadFile(filepath.Join(local, "file.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "dirty\n", string(data), "a failed pull leaves the working tree alone")
}

func TestCurrentBranchDetached(t *testing.T) {
	ctx := context.Background()
	local, _ := setupPullRepos(t)

	runGit(t, local, "checkout", "--detach")
	_, err := octogit.CurrentBranch(ctx, local)
	require.Error(t, err)
	require.Contains(t, err.Error(), "detached")
}

func TestStageAllHonorsUserExcludes(t *testing.T) {
	base := t.TempDir()
	excludes := filepath.Join(base, "ignore")
	require.NoError(t, os.WriteFile(excludes, []byte("*.age\nglobal.txt\ntracked.txt\n"), 0o600))
	gitconfig := filepath.Join(base, "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", gitconfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	stagedIn := func(t *testing.T) []string {
		t.Helper()
		dir := initTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git", "info"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte("local.txt\n"), 0o600))
		writeFile(t, dir, "tracked.txt", "one\n")
		runGit(t, dir, "add", "-f", "tracked.txt")
		runGit(t, dir, "-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "-q", "-m", "init")
		writeFile(t, dir, "tracked.txt", "two\n")
		writeFile(t, dir, "global.txt", "x")
		writeFile(t, dir, "local.txt", "x")
		// The repo's own rules outrank the user's.
		writeFile(t, dir, ".gitignore", "!secrets/*.age\n")
		writeFile(t, dir, "secrets/db.age", "x")
		writeFile(t, dir, "other.age", "x")
		require.NoError(t, octogit.StageAll(context.Background(), dir))
		return strings.Fields(runGit(t, dir, "diff", "--cached", "--name-only"))
	}
	want := []string{".gitignore", "secrets/db.age", "tracked.txt"}

	require.NoError(t, os.WriteFile(gitconfig, []byte("[core]\n\texcludesFile = "+excludes+"\n"), 0o600))
	require.Equal(t, want, stagedIn(t))

	// Unset core.excludesFile falls back to $XDG_CONFIG_HOME/git/ignore.
	require.NoError(t, os.WriteFile(gitconfig, nil, 0o600))
	t.Setenv("XDG_CONFIG_HOME", base)
	require.NoError(t, os.MkdirAll(filepath.Join(base, "git"), 0o750))
	require.NoError(t, os.Rename(excludes, filepath.Join(base, "git", "ignore")))
	require.Equal(t, want, stagedIn(t))
}

func TestCommitPathsSignedLeavesOtherEditsAlone(t *testing.T) {
	ctx := context.Background()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	dir := t.TempDir()
	require.NoError(t, octogit.Init(dir))
	key, _ := newTestKeyPair(t)
	setRepoUserConfig(t, dir, key)
	for _, name := range []string{"pins/a", "pins/gone", "staged", "edited"} {
		writeFile(t, dir, name, "one\n")
	}
	require.NoError(t, octogit.StageAll(ctx, dir))
	first, err := octogit.CommitSigned(ctx, dir, "init")
	require.NoError(t, err)

	sha, err := octogit.CommitPathsSigned(ctx, dir, "nothing", "pins", "never-existed")
	require.NoError(t, err)
	require.Empty(t, sha)

	writeFile(t, dir, "pins/a", "two\n")
	writeFile(t, dir, "pins/new", "two\n")
	require.NoError(t, os.Remove(filepath.Join(dir, "pins", "gone")))
	writeFile(t, dir, "staged", "two\n")
	require.NoError(t, octogit.Stage(ctx, dir, "staged"))
	writeFile(t, dir, "edited", "two\n")
	writeFile(t, dir, "untracked", "x\n")
	statusWant := "M  staged\n M edited\n?? untracked"

	sha, err = octogit.CommitPathsSigned(ctx, dir, "pins", "pins", "never-existed")
	require.NoError(t, err)
	require.Equal(t, sha, runGit(t, dir, "rev-parse", "main"))
	require.Equal(t, "M\tpins/a\nD\tpins/gone\nA\tpins/new", runGit(t, dir, "diff-tree", "--no-commit-id", "--name-status", "-r", sha))
	require.ElementsMatch(t, strings.Split(statusWant, "\n"), strings.Split(runGitRaw(t, dir, "status", "--porcelain"), "\n"))

	// Undoing it keeps every file and stays on the branch.
	require.NoError(t, octogit.ResetKeepWorktree(ctx, dir, first))
	require.Equal(t, first, runGit(t, dir, "rev-parse", "main"))
	require.Equal(t, "main", runGit(t, dir, "symbolic-ref", "--short", "HEAD"))
	for _, name := range []string{"pins/a", "pins/new", "staged", "edited"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		require.Equal(t, "two\n", string(data), name)
	}
}

func TestChangedFiles(t *testing.T) {
	ctx := context.Background()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	require.NoError(t, octogit.Init(dir))
	key, _ := newTestKeyPair(t)
	setRepoUserConfig(t, dir, key)
	for _, name := range []string{"same", "edited", "staged", "gone", "ignored-but-tracked"} {
		writeFile(t, dir, name, "one\n")
	}
	require.NoError(t, octogit.StageAll(ctx, dir))
	_, err := octogit.CommitSigned(ctx, dir, "init")
	require.NoError(t, err)

	changed, err := octogit.ChangedFiles(ctx, dir)
	require.NoError(t, err)
	require.Empty(t, changed)

	writeFile(t, dir, ".git/info/exclude", "ignored*\n")
	writeFile(t, dir, "edited", "two\n")
	writeFile(t, dir, "ignored-but-tracked", "two\n")
	writeFile(t, dir, "ignored", "x\n")
	writeFile(t, dir, "sub/new", "x\n")
	writeFile(t, dir, "staged", "two\n")
	require.NoError(t, octogit.Stage(ctx, dir, "staged"))
	require.NoError(t, os.Remove(filepath.Join(dir, "gone")))
	before := runGitRaw(t, dir, "status", "--porcelain")

	changed, err = octogit.ChangedFiles(ctx, dir)
	require.NoError(t, err)
	require.Equal(t, []string{"edited", "gone", "ignored-but-tracked", "staged", "sub/new"}, changed)
	require.Equal(t, before, runGitRaw(t, dir, "status", "--porcelain"))
}

func runGitRaw(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(context.Background(), "git", append([]string{"-C", dir}, args...)...).Output()
	require.NoError(t, err)
	return strings.TrimRight(string(out), "\n")
}
