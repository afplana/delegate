package workspace_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/workspace"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func write(t *testing.T, dir, name, text string) {
	t.Helper()
	file := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
	require.NoError(t, os.WriteFile(file, []byte(text), 0o600))
}

// snapshot prepares a worktree of repo with its uncommitted work and checks
// that repo itself did not change.
func snapshot(t *testing.T, repo workspace.Repo) workspace.Workspace {
	t.Helper()
	index := strings.TrimSpace(gittest.Run(t, repo.Top, "rev-parse", "--path-format=absolute", "--git-path", "index"))
	before, _ := os.ReadFile(index) //nolint:gosec // G304: a test repo
	ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: repo, RunID: "snap", WorktreeRoot: t.TempDir(), IncludeDirty: true})
	require.NoError(t, err)
	require.NoError(t, ws.LoadSnapshot(t.Context()))
	after, _ := os.ReadFile(index) //nolint:gosec // G304: as above
	assert.Equal(t, before, after, "the user's index is not touched")
	return ws
}

func TestSnapshot_HasWhatTheUserSees(t *testing.T) {
	repo := gittest.InitRepo(t)
	for _, name := range []string{"both.txt", "gone.txt", "old.txt", "dir/f", "file", "same.txt"} {
		write(t, repo, name, "committed\n")
	}
	write(t, repo, ".gitignore", "*.log\n")
	gittest.Run(t, repo, "add", ".")
	gittest.Run(t, repo, "commit", "-m", "more")

	write(t, repo, "README.md", "edited\n")
	write(t, repo, "both.txt", "staged\n")
	gittest.Run(t, repo, "add", "both.txt")
	write(t, repo, "both.txt", "edited after staging\n")
	require.NoError(t, os.Remove(filepath.Join(repo, "gone.txt")))
	gittest.Run(t, repo, "mv", "old.txt", "new.txt")
	require.NoError(t, os.RemoveAll(filepath.Join(repo, "dir")))
	write(t, repo, "dir", "now a file\n")
	require.NoError(t, os.Remove(filepath.Join(repo, "file")))
	write(t, repo, "file/f", "now a folder\n")
	write(t, repo, "sub/ñew *[a]\n.txt", "untracked\n")
	write(t, repo, "later.txt", "intent to add\n")
	gittest.Run(t, repo, "add", "-N", "later.txt")
	write(t, repo, "ignored.log", "secret\n")
	write(t, repo, "forced.log", "added on purpose\n")
	gittest.Run(t, repo, "add", "-f", "forced.log")
	require.NoError(t, os.Symlink("README.md", filepath.Join(repo, "link")))
	write(t, repo, "run.sh", "true\n")
	require.NoError(t, os.Chmod(filepath.Join(repo, "run.sh"), 0o700)) //nolint:gosec // G302: the mode is what is tested
	status := gittest.Run(t, repo, "status", "--porcelain")

	ws := snapshot(t, open(t, repo))

	assert.Equal(t, status, gittest.Run(t, repo, "status", "--porcelain"))
	assert.True(t, ws.Dirty)
	assert.NotEmpty(t, ws.Snapshot)
	for name, want := range map[string]string{
		"README.md": "edited\n", "both.txt": "edited after staging\n", "new.txt": "committed\n", "dir": "now a file\n",
		"file/f": "now a folder\n", "sub/ñew *[a]\n.txt": "untracked\n", "later.txt": "intent to add\n",
		"forced.log": "added on purpose\n", "link": "edited\n", "same.txt": "committed\n",
	} {
		got, err := os.ReadFile(filepath.Join(ws.Dir, name)) //nolint:gosec // G304: a test repo
		require.NoError(t, err)
		assert.Equal(t, want, string(got), name)
	}
	for _, name := range []string{"gone.txt", "old.txt", "ignored.log"} {
		assert.NoFileExists(t, filepath.Join(ws.Dir, name))
	}
	info, err := os.Stat(filepath.Join(ws.Dir, "run.sh"))
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&0o100, "still executable")
	assert.Contains(t, gittest.Run(t, ws.Dir, "diff", "HEAD"), "+edited after staging", "the reviewer can see what is new")
	assert.Equal(t, gittest.Run(t, repo, "rev-parse", "HEAD"), gittest.Run(t, ws.Dir, "rev-parse", "HEAD"), "no commit is made")
}

func TestSnapshot_ChangesListsOnlyTheReviewersEdits(t *testing.T) {
	repo := gittest.InitRepo(t)
	write(t, repo, "README.md", "edited\n")
	write(t, repo, "draft.txt", "draft\n")
	ws := snapshot(t, open(t, repo))

	changes, err := ws.Changes(t.Context())
	require.NoError(t, err)
	assert.Empty(t, changes.Files)
	write(t, ws.Dir, "draft.txt", "changed by the reviewer\n")
	changes, err = ws.Changes(t.Context())
	require.NoError(t, err)
	diff, err := ws.Diff(t.Context(), "")
	require.NoError(t, err)

	assert.Equal(t, []string{"draft.txt"}, changes.Files)
	assert.Contains(t, diff, "+changed by the reviewer")
	assert.NotContains(t, diff, "README.md")
}

func TestSnapshot_NoneOfACleanRepo(t *testing.T) {
	ws := snapshot(t, open(t, gittest.InitRepo(t)))

	assert.Empty(t, ws.Snapshot)
	assert.False(t, ws.Dirty)
}

func TestSnapshot_DuringAMergeConflict(t *testing.T) {
	repo := gittest.InitRepo(t)
	gittest.Run(t, repo, "switch", "-c", "other")
	write(t, repo, "README.md", "theirs\n")
	gittest.Run(t, repo, "commit", "-am", "theirs")
	gittest.Run(t, repo, "switch", "main")
	write(t, repo, "README.md", "ours\n")
	gittest.Run(t, repo, "commit", "-am", "ours")
	gittest.Run(t, repo, "config", "alias.trymerge", "!git merge other || true")
	gittest.Run(t, repo, "trymerge")

	ws := snapshot(t, open(t, repo))

	got, err := os.ReadFile(filepath.Join(ws.Dir, "README.md"))
	require.NoError(t, err)
	assert.Contains(t, string(got), "<<<<<<<")
}

func TestSnapshot_LeavesNestedReposOutAndRunsNothingInThem(t *testing.T) {
	// A worker's worktree: what a worker wrote there must not run outside its sandbox.
	source, root := gittest.InitRepo(t), t.TempDir()
	first, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, source), RunID: "run1", WorktreeRoot: root})
	require.NoError(t, err)
	repo := first.Dir
	marker := filepath.Join(t.TempDir(), "ran")
	for _, name := range []string{"nested", "tracked"} {
		nested := filepath.Join(repo, name)
		gittest.Run(t, repo, "init", nested)
		write(t, nested, "a.txt", "a\n")
		gittest.Run(t, nested, "add", ".")
		gittest.Run(t, nested, "commit", "-m", "a")
		if name == "tracked" {
			gittest.Run(t, repo, "add", name)
			gittest.Run(t, repo, "commit", "-m", "a gitlink")
		}
		gittest.Run(t, nested, "config", "core.fsmonitor", "touch '"+marker+"'; false")
		write(t, nested, "a.txt", "changed\n")
	}
	gittest.Run(t, repo, "init", filepath.Join(repo, "empty")) // no commit: git add refuses it
	write(t, repo, "draft.txt", "draft\n")
	require.NoError(t, os.RemoveAll(marker))

	store := workspace.Store{Worktrees: root, Origin: func(string) (workspace.Origin, error) {
		return workspace.Origin{Repo: source, GitDir: first.GitDir}, nil
	}}
	opened, err := store.Open(t.Context(), repo)
	require.NoError(t, err)

	ws := snapshot(t, opened)

	assert.NoFileExists(t, marker)
	assert.FileExists(t, filepath.Join(ws.Dir, "draft.txt"))
	assert.NoFileExists(t, filepath.Join(ws.Dir, "nested", "a.txt"))
}

func TestSnapshot_RemoveStaleKeepsWhatSomeoneStagedInTheCopy(t *testing.T) {
	repo, root := gittest.InitRepo(t), t.TempDir()
	write(t, repo, "draft.txt", "draft\n")
	const id = "20200101-000000-aaaa"
	ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, repo), RunID: id, WorktreeRoot: root, IncludeDirty: true})
	require.NoError(t, err)
	require.NoError(t, ws.LoadSnapshot(t.Context()))
	write(t, ws.Dir, "draft.txt", "only staged\n")
	gittest.Run(t, ws.Dir, "add", "draft.txt")
	write(t, ws.Dir, "draft.txt", "draft\n") // the file itself is as it was
	store := workspace.Store{Worktrees: root, Origin: func(string) (workspace.Origin, error) {
		return workspace.Origin{Repo: repo, GitDir: ws.GitDir, Snapshot: ws.Snapshot}, nil
	}}
	stale, err := store.FindStale(t.Context(), time.Now())
	require.NoError(t, err)
	require.Len(t, stale, 1)

	err = workspace.RemoveStale(t.Context(), stale[0])

	require.ErrorContains(t, err, "kept worktree")
	assert.Equal(t, "only staged\n", gittest.Run(t, ws.Dir, "show", ":draft.txt"))
}
