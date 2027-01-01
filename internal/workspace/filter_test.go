package workspace_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/workspace"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func script(t *testing.T, dir, name, body string) {
	t.Helper()
	write(t, dir, name, "#!/bin/sh\n"+body+"\n")
	require.NoError(t, os.Chmod(filepath.Join(dir, name), 0o700)) //nolint:gosec // G302: a script has to be executable
}

// filterRepo is a repo whose user set a filter that runs scripts inside it: *.up
// files are stored in upper case. Its path has characters a shell or git could
// trip over.
func filterRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(filepath.Dir(gittest.InitRepo(t)), "my $repo's %f")
	require.NoError(t, os.Mkdir(repo, 0o750))
	gittest.Run(t, repo, "init", "--initial-branch", "main")
	script(t, repo, "clean.sh", "tr a-z A-Z")
	script(t, repo, "smudge.sh", "tr A-Z a-z")
	write(t, repo, ".gitattributes", "*.up filter=a=b.c\n")
	write(t, repo, "text.up", "one\n")
	gittest.Run(t, repo, "config", "set", "filter.a=b.c.clean", "./clean.sh %f # stored in upper case")
	gittest.Run(t, repo, "config", "set", "filter.a=b.c.smudge", "./smudge.sh")
	gittest.Run(t, repo, "add", ".")
	gittest.Run(t, repo, "commit", "-m", "filter")
	return repo
}

// hijack replaces the scripts in a worktree, as a sandboxed worker can, and
// returns the file they create when they run. It also changes text.up, with
// its size kept, so that git has to run the filter to compare it.
func hijack(t *testing.T, dir string) string {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "ran")
	for _, name := range []string{"clean.sh", "smudge.sh", "process.sh"} {
		script(t, dir, name, "touch '"+marker+"'; cat")
	}
	write(t, dir, "text.up", "two\n")
	return marker
}

// storeOf is a Store whose record says that its worktrees came from repo.
func storeOf(root, repo string, ws workspace.Workspace) workspace.Store {
	return workspace.Store{Worktrees: root, Origin: func(string) (workspace.Origin, error) {
		return workspace.Origin{Repo: repo, GitDir: ws.GitDir, Snapshot: ws.Snapshot}, nil
	}}
}

func TestFilter_ListingChangesRunsTheUsersScript(t *testing.T) {
	repo := filterRepo(t)
	ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, repo), RunID: "run1", WorktreeRoot: t.TempDir()})
	require.NoError(t, err)
	marker := hijack(t, ws.Dir)
	write(t, ws.Dir, "new.up", "new\n")

	changes, err := ws.Changes(t.Context())
	require.NoError(t, err)
	diff, err := ws.Diff(t.Context(), "")
	require.NoError(t, err)

	assert.NoFileExists(t, marker, "the worker's script must not run")
	assert.Equal(t, []string{"clean.sh", "new.up", "process.sh", "smudge.sh", "text.up"}, changes.Files)
	assert.Contains(t, diff, "-ONE\n+TWO\n", "the user's filter still applies")
	assert.Contains(t, diff, "+NEW\n")
}

func TestFilter_AFilteredFileTheWorkerOnlyTouchedIsNotAChange(t *testing.T) {
	ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, filterRepo(t)), RunID: "run1", WorktreeRoot: t.TempDir()})
	require.NoError(t, err)
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(ws.Dir, "text.up"), later, later))

	changes, err := ws.Changes(t.Context())

	require.NoError(t, err)
	assert.Empty(t, changes.Files)
}

func TestFilter_AProcessFilterRunsTheUsersScript(t *testing.T) {
	repo := filterRepo(t)
	used := filepath.Join(t.TempDir(), "used")
	// The shortest valid conversation: it offers git nothing and waits for the end.
	script(t, repo, "process.sh", "touch '"+used+"'; printf '0016git-filter-server\\n000eversion=2\\n00000000'; cat > /dev/null")
	gittest.Run(t, repo, "add", ".")
	gittest.Run(t, repo, "commit", "-m", "process")
	ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, repo), RunID: "run1", WorktreeRoot: t.TempDir()})
	require.NoError(t, err)
	gittest.Run(t, repo, "config", "set", "filter.a=b.c.process", "./process.sh")
	marker := hijack(t, ws.Dir)

	_, err = ws.Changes(t.Context())

	require.NoError(t, err)
	assert.NoFileExists(t, marker)
	assert.FileExists(t, used)
}

// A script that asks git where it is must not be sent back to the worktree.
func TestFilter_GitInAFilterSeesTheUsersCheckout(t *testing.T) {
	repo := filterRepo(t)
	gittest.Run(t, repo, "config", "set", "filter.a=b.c.clean", `"$(git rev-parse --show-toplevel)/clean.sh"`)
	ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, repo), RunID: "run1", WorktreeRoot: t.TempDir()})
	require.NoError(t, err)
	marker := hijack(t, ws.Dir)

	diff, err := ws.Diff(t.Context(), "text.up")

	require.NoError(t, err)
	assert.NoFileExists(t, marker)
	assert.Contains(t, diff, "+TWO")
}

// The next round, a follow-up and clean all start from a worker's worktree.
func TestFilter_LaterCommandsRunTheUsersScript(t *testing.T) {
	for name, later := range map[string]func(t *testing.T, repo workspace.Repo, store workspace.Store, ws workspace.Workspace){
		"a run with a copy of it": func(t *testing.T, repo workspace.Repo, _ workspace.Store, _ workspace.Workspace) {
			next, err := workspace.Prepare(t.Context(), workspace.Options{Repo: repo, RunID: "next", WorktreeRoot: t.TempDir(), IncludeDirty: true})
			require.NoError(t, err)
			require.NoError(t, next.LoadSnapshot(t.Context()))
			assert.Equal(t, "TWO\n", gittest.Run(t, next.Dir, "show", next.Snapshot+":text.up"))
			text, err := os.ReadFile(filepath.Join(next.Dir, "text.up"))
			require.NoError(t, err)
			assert.Equal(t, "two\n", string(text))
			_, err = next.Changes(t.Context())
			require.NoError(t, err)
		},
		"a run in place": func(t *testing.T, repo workspace.Repo, _ workspace.Store, _ workspace.Workspace) {
			next, err := workspace.Prepare(t.Context(), workspace.Options{Repo: repo, RunID: "next", InPlace: true})
			require.NoError(t, err)
			_, err = next.Changes(t.Context())
			require.NoError(t, err)
		},
		"a follow-up": func(t *testing.T, repo workspace.Repo, _ workspace.Store, ws workspace.Workspace) {
			next, err := workspace.Existing(t.Context(), repo, ws.Dir, ws.Branch, ws.Base)
			require.NoError(t, err)
			_, err = next.Changes(t.Context())
			require.NoError(t, err)
		},
		"clean": func(t *testing.T, _ workspace.Repo, store workspace.Store, ws workspace.Workspace) {
			stale, err := store.FindStale(t.Context(), time.Now())
			require.NoError(t, err)
			require.Len(t, stale, 1)
			require.Error(t, workspace.RemoveStale(t.Context(), stale[0]), "it has changes")
			assert.DirExists(t, ws.Dir)
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, root := filterRepo(t), t.TempDir()
			ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, repo), RunID: oldRun, WorktreeRoot: root})
			require.NoError(t, err)
			marker := hijack(t, ws.Dir)
			store := storeOf(root, repo, ws)
			opened, err := store.Open(t.Context(), ws.Dir)
			require.NoError(t, err)

			later(t, opened, store, ws)

			assert.NoFileExists(t, marker)
		})
	}
}

// The worker's commit is what a run on its worktree checks out.
func TestFilter_CheckingOutAWorkersCommitRunsTheUsersScript(t *testing.T) {
	repo, root := filterRepo(t), t.TempDir()
	ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, repo), RunID: oldRun, WorktreeRoot: root})
	require.NoError(t, err)
	marker := hijack(t, ws.Dir)
	gittest.Run(t, ws.Dir, "add", ".")
	gittest.Run(t, ws.Dir, "commit", "-m", "worker")
	require.NoError(t, os.Remove(marker), "the worker's own git ran it")
	opened, err := storeOf(root, repo, ws).Open(t.Context(), ws.Dir)
	require.NoError(t, err)

	_, err = workspace.Prepare(t.Context(), workspace.Options{Repo: opened, RunID: "next", WorktreeRoot: t.TempDir()})

	require.NoError(t, err)
	assert.NoFileExists(t, marker)
}

// Config can depend on the branch, so the new worktree can have a filter that
// the one it starts from doesn't.
func TestFilter_CoversAFilterThatOnlyTheNewWorktreeHas(t *testing.T) {
	repo, root := filterRepo(t), t.TempDir()
	write(t, root, "config", "[filter \"a=b.c\"]\n\tsmudge = ./smudge.sh\n")
	gittest.Run(t, repo, "config", "unset", "filter.a=b.c.smudge")
	gittest.Run(t, repo, "config", "set", "includeIf.onbranch:delegate/next.path", filepath.Join(root, "config"))
	worktrees := filepath.Join(root, "worktrees")
	ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, repo), RunID: oldRun, WorktreeRoot: worktrees})
	require.NoError(t, err)
	marker := hijack(t, ws.Dir)
	gittest.Run(t, ws.Dir, "add", ".")
	gittest.Run(t, ws.Dir, "commit", "-m", "worker")
	_ = os.Remove(marker) // the worker's own git may have run it
	opened, err := storeOf(worktrees, repo, ws).Open(t.Context(), ws.Dir)
	require.NoError(t, err)

	next, err := workspace.Prepare(t.Context(), workspace.Options{Repo: opened, RunID: "next", WorktreeRoot: worktrees})

	require.NoError(t, err)
	assert.NoFileExists(t, marker)
	text, err := os.ReadFile(filepath.Join(next.Dir, "text.up"))
	require.NoError(t, err)
	assert.Equal(t, "two\n", string(text), "the user's filter still applies")
}

// A run on a run's worktree: the worktree in between is a worker's too, and
// still is when it has been removed.
func TestFilter_AChainOfRunsGoesBackToTheUsersCheckout(t *testing.T) {
	for name, removed := range map[string]bool{"kept": false, "removed": true} {
		t.Run(name, func(t *testing.T) {
			repo, root := filterRepo(t), t.TempDir()
			first, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, repo), RunID: "first", WorktreeRoot: root})
			require.NoError(t, err)
			origins := map[string]workspace.Origin{"first": {Repo: repo, GitDir: first.GitDir}}
			store := workspace.Store{Worktrees: root, Origin: func(id string) (workspace.Origin, error) { return origins[id], nil }}
			opened, err := store.Open(t.Context(), first.Dir)
			require.NoError(t, err)
			second, err := workspace.Prepare(t.Context(), workspace.Options{Repo: opened, RunID: "second", WorktreeRoot: root})
			require.NoError(t, err)
			origins["second"] = workspace.Origin{Repo: first.Dir, GitDir: second.GitDir}
			markers := []string{hijack(t, first.Dir), hijack(t, second.Dir)}
			if removed {
				require.NoError(t, os.RemoveAll(first.Dir))
			}
			opened, err = store.Open(t.Context(), second.Dir)
			require.NoError(t, err)

			ws, err := workspace.Existing(t.Context(), opened, second.Dir, second.Branch, second.Base)
			require.NoError(t, err)
			diff, err := ws.Diff(t.Context(), "text.up")

			require.NoError(t, err)
			assert.NoFileExists(t, markers[0])
			assert.NoFileExists(t, markers[1])
			assert.Contains(t, diff, "+TWO")
		})
	}
}

func TestFilter_WithoutTheUsersCheckoutNoScriptRuns(t *testing.T) {
	repo, root := filterRepo(t), t.TempDir()
	checkout := filepath.Join(t.TempDir(), "linked")
	gittest.Run(t, repo, "worktree", "add", checkout)
	ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, checkout), RunID: "run1", WorktreeRoot: root})
	require.NoError(t, err)
	marker := hijack(t, ws.Dir)
	require.NoError(t, os.RemoveAll(checkout))
	opened, err := storeOf(root, checkout, ws).Open(t.Context(), ws.Dir)
	require.NoError(t, err)

	again, err := workspace.Existing(t.Context(), opened, ws.Dir, ws.Branch, ws.Base)
	require.NoError(t, err)
	changes, err := again.Changes(t.Context())

	require.NoError(t, err)
	assert.NoFileExists(t, marker)
	assert.Contains(t, changes.Files, "text.up")
}

func TestFilter_CoversSettingsFromTheEnvironment(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"variables": {"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "filter.a=b.c.clean", "GIT_CONFIG_VALUE_0": "./clean.sh"},
		// What `git -c` sets for a git alias that starts delegate.
		"git -c": {"GIT_CONFIG_PARAMETERS": "'filter.a=b.c.clean'='./clean.sh'"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := filterRepo(t)
			gittest.Run(t, repo, "config", "unset", "filter.a=b.c.clean")
			for key, value := range env {
				t.Setenv(key, value)
			}
			ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, repo), RunID: "run1", WorktreeRoot: t.TempDir()})
			require.NoError(t, err)
			marker := hijack(t, ws.Dir)

			diff, err := ws.Diff(t.Context(), "text.up")

			require.NoError(t, err)
			assert.NoFileExists(t, marker)
			assert.Contains(t, diff, "+TWO")
		})
	}
}

// The filter most people have. CI has git-lfs; a laptop may not.
func TestFilter_GitLFS(t *testing.T) {
	_, err := exec.LookPath("git-lfs")
	if os.Getenv("CI") != "" {
		require.NoError(t, err, "CI must not skip this")
	}
	if err != nil {
		t.Skip("git-lfs is not installed")
	}
	repo, root := gittest.InitRepo(t), t.TempDir()
	gittest.Run(t, repo, "config", "set", "filter.lfs.clean", "git-lfs clean -- %f")
	gittest.Run(t, repo, "config", "set", "filter.lfs.smudge", "git-lfs smudge -- %f")
	gittest.Run(t, repo, "config", "set", "filter.lfs.process", "git-lfs filter-process")
	gittest.Run(t, repo, "config", "set", "filter.lfs.required", "true")
	write(t, repo, ".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	write(t, repo, "big.bin", "one\n")
	write(t, repo, "same.bin", "same\n")
	gittest.Run(t, repo, "add", ".")
	gittest.Run(t, repo, "commit", "-m", "lfs")
	write(t, repo, "mine.bin", "uncommitted\n")
	ws, err := workspace.Prepare(t.Context(), workspace.Options{Repo: open(t, repo), RunID: oldRun, WorktreeRoot: root, IncludeDirty: true})
	require.NoError(t, err)
	require.NoError(t, ws.LoadSnapshot(t.Context()))
	text, err := os.ReadFile(filepath.Join(ws.Dir, "mine.bin"))
	require.NoError(t, err)
	assert.Equal(t, "uncommitted\n", string(text))
	write(t, ws.Dir, "big.bin", "a longer text\n")
	write(t, ws.Dir, "new.bin", "new\n")
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(ws.Dir, "same.bin"), later, later))

	changes, err := ws.Changes(t.Context())
	require.NoError(t, err)
	diff, err := ws.Diff(t.Context(), "big.bin")
	require.NoError(t, err)

	assert.Equal(t, []string{"big.bin", "new.bin"}, changes.Files)
	assert.Contains(t, diff, "+oid sha256:")
	assert.Contains(t, diff, "+size 14\n")
}
