package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/workspace"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const oldRunID = "20200101-000000-aaaa"

// oldRunState makes a 2020 run with a worktree and a log dir in a fresh state dir.
func oldRunState(t *testing.T) (worktree, logDir string) {
	t.Helper()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	root := filepath.Join(state, "delegate")
	repo := gittest.InitRepo(t)
	opened, err := workspace.Store{}.Open(t.Context(), repo)
	require.NoError(t, err)
	ws, err := workspace.Prepare(t.Context(), workspace.Options{
		Repo: opened, RunID: oldRunID, WorktreeRoot: filepath.Join(root, "worktrees"),
	})
	require.NoError(t, err)
	logDir = filepath.Join(root, "runs", oldRunID)
	require.NoError(t, os.MkdirAll(logDir, 0o700))
	require.NoError(t, saveResult(result{RunID: oldRunID, Repo: repo, Status: "ok", LogDir: logDir, Workdir: ws.Dir, GitDir: ws.GitDir}))
	return ws.Dir, logDir
}

func TestClean_PreviewsWithoutYes(t *testing.T) {
	worktree, logDir := oldRunState(t)
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"clean", "--logs"}, &stdout, &stderr, withProfiles(nil))

	require.Equal(t, 0, code, "stderr: %s", stderr.String())
	out := stdout.String()
	assert.Contains(t, out, "would remove worktree "+oldRunID)
	assert.Contains(t, out, "would remove 1 run log dir(s)")
	assert.Contains(t, out, "--yes")
	assert.DirExists(t, worktree, "a preview deletes nothing")
	assert.DirExists(t, logDir)
}

func TestClean_YesRemovesWorktreeButKeepsLogsUnlessAsked(t *testing.T) {
	worktree, logDir := oldRunState(t)
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"clean", "--yes"}, &stdout, &stderr, withProfiles(nil))

	require.Equal(t, 0, code, "stderr: %s", stderr.String())
	assert.Contains(t, stdout.String(), "removed worktree "+oldRunID)
	assert.NoDirExists(t, worktree)
	assert.DirExists(t, logDir, "logs feed delegate stats; only --logs removes them")
}

func TestClean_YesWithLogsRemovesLogsToo(t *testing.T) {
	_, logDir := oldRunState(t)
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"clean", "--yes", "--logs"}, &stdout, &stderr, withProfiles(nil))

	require.Equal(t, 0, code, "stderr: %s", stderr.String())
	assert.NoDirExists(t, logDir)
}

func TestClean_SaysTheWorktreeWentWhenOnlyTheBranchIsKept(t *testing.T) {
	// Seen for real: cherry-picked work leaves the branch "not fully merged".
	worktree, _ := oldRunState(t)
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "new.txt"), []byte("x\n"), 0o600))
	gittest.Run(t, worktree, "add", "new.txt")
	gittest.Run(t, worktree, "commit", "--message", "worker commit")
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"clean", "--yes"}, &stdout, &stderr, withProfiles(nil))

	require.Equal(t, 0, code)
	out := stdout.String()
	assert.Contains(t, out, "removed worktree "+oldRunID)
	assert.Contains(t, out, "kept branch delegate/"+oldRunID)
	assert.NotContains(t, out, "kept   worktree")
	assert.NoDirExists(t, worktree)
}

func TestClean_RecentRunsAreLeftAlone(t *testing.T) {
	worktree, _ := oldRunState(t)
	var stdout, stderr bytes.Buffer

	// 2020 is younger than 100 years.
	code := runCommands(t.Context(), []string{"clean", "--yes", "--days", "36500"}, &stdout, &stderr, withProfiles(nil))

	require.Equal(t, 0, code)
	assert.Contains(t, stdout.String(), "nothing to clean")
	assert.DirExists(t, worktree)
}

// A worker can rewrite its worktree's .git file to name a repo whose config
// runs a program. clean must go by delegate's own record of the repo.
func TestClean_RunsNothingFromARepoTheWorkerNamed(t *testing.T) {
	worktree, logDir := oldRunState(t)
	marker := plantRepo(t, worktree)
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"clean", "--yes"}, &stdout, &stderr, withProfiles(nil))

	require.Equal(t, 0, code)
	assert.NoFileExists(t, marker)
	assert.Contains(t, stdout.String(), "skip   worktree "+oldRunID)
	assert.Contains(t, stdout.String(), ".git was changed")
	assert.DirExists(t, worktree)

	// The same for a record from before git_dir existed.
	var res result
	path := filepath.Join(logDir, "result.json")
	require.NoError(t, json.Unmarshal([]byte(readFile(t, path)), &res))
	require.NotEmpty(t, res.GitDir)
	res.GitDir = ""
	require.NoError(t, saveResult(res))
	runCommands(t.Context(), []string{"clean", "--yes"}, &stdout, &stderr, withProfiles(nil))
	assert.NoFileExists(t, marker)
	assert.DirExists(t, worktree)
}

func TestClean_SkipsAWorktreeWithoutARunRecord(t *testing.T) {
	worktree, logDir := oldRunState(t)
	require.NoError(t, os.Remove(filepath.Join(logDir, "result.json")))
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"clean", "--yes"}, &stdout, &stderr, withProfiles(nil))

	require.Equal(t, 0, code)
	assert.Contains(t, stdout.String(), "skip   worktree "+oldRunID+": no record of its repo")
	assert.DirExists(t, worktree)
}

func TestClean_KeepsTheRecordOfAWorktreeItKept(t *testing.T) {
	worktree, logDir := oldRunState(t)
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "README.md"), []byte("worker edit\n"), 0o600))
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"clean", "--yes", "--logs"}, &stdout, &stderr, withProfiles(nil))

	require.Equal(t, 0, code)
	assert.DirExists(t, worktree)
	assert.DirExists(t, logDir, "a later clean needs it to find the repo")
	assert.Contains(t, stdout.String(), "kept   run log "+oldRunID)
}

// Seen for real: reviews ran on a temporary checkout that was deleted later.
func TestClean_FindsTheRepoWhenTheCheckoutItRanOnIsGone(t *testing.T) {
	e := newResumeEnv(t)
	checkout := filepath.Join(t.TempDir(), "checkout")
	gittest.Run(t, e.repo, "worktree", "add", "-b", "review", checkout)
	main := e.repo
	e.repo = checkout
	run := e.run(fakeWorker("true"))
	require.Equal(t, "ok", run.Status, run.Error)
	gittest.Run(t, main, "worktree", "remove", checkout)
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"clean", "--yes", "--days", "-1"}, &stdout, &stderr, withProfiles(nil))

	require.Equal(t, 0, code)
	assert.Contains(t, stdout.String(), "removed worktree "+run.RunID)
	assert.NoDirExists(t, run.Workdir)
	assert.Empty(t, gittest.Run(t, main, "branch", "--list", "delegate/*"))
}

// Without the resume's log, its question would look unanswered and could be
// resumed again on top of the finished work.
func TestClean_KeepsTheWholeChainOfAWorktreeItKept(t *testing.T) {
	e := newResumeEnv(t)
	asked := e.run(fakeWorker(`printf '` + askColour + `'`))
	_, resumed, _ := e.resume(fakeWorker("touch work.txt"), asked.RunID, "--answer", "blue")
	require.Equal(t, "ok", resumed.Status, resumed.Error)
	var stdout, stderr bytes.Buffer

	runCommands(t.Context(), []string{"clean", "--yes", "--logs", "--days", "-1"}, &stdout, &stderr, withProfiles(nil))

	assert.DirExists(t, asked.Workdir)
	assert.DirExists(t, asked.LogDir)
	assert.DirExists(t, resumed.LogDir)
	_, again, _ := e.resume(fakeWorker("true"), asked.RunID, "--answer", "red")
	assert.Contains(t, again.Error, "already resumed")
}

func TestClean_KeepsTheWholeChainUnderAnotherSpellingOfTheStateDir(t *testing.T) {
	e := newResumeEnv(t)
	asked := e.run(fakeWorker(`printf '` + askColour + `'`))
	_, resumed, _ := e.resume(fakeWorker("touch work.txt"), asked.RunID, "--answer", "blue")
	require.Equal(t, "ok", resumed.Status, resumed.Error)
	link := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Symlink(os.Getenv("XDG_STATE_HOME"), link))
	t.Setenv("XDG_STATE_HOME", link)
	var stdout, stderr bytes.Buffer

	runCommands(t.Context(), []string{"clean", "--yes", "--logs", "--days", "-1"}, &stdout, &stderr, withProfiles(nil))

	assert.DirExists(t, asked.Workdir)
	assert.DirExists(t, resumed.LogDir, stdout.String())
}

func TestClean_PreviewLeavesOutLogsItWouldKeep(t *testing.T) {
	_, logDir := oldRunState(t)
	var res result
	require.NoError(t, json.Unmarshal([]byte(readFile(t, filepath.Join(logDir, "result.json"))), &res))
	res.GitDir, res.Repo = "", "/nowhere" // clean will skip its worktree
	require.NoError(t, saveResult(res))
	var stdout, stderr bytes.Buffer

	runCommands(t.Context(), []string{"clean", "--logs"}, &stdout, &stderr, withProfiles(nil))

	assert.Contains(t, stdout.String(), "would remove 0 run log dir(s)")
	assert.Contains(t, stdout.String(), "kept   run log "+oldRunID)
}

func TestClean_KeepsAWorktreeInUse(t *testing.T) {
	worktree, _ := oldRunState(t)
	unlock, err := lockWorkdir(worktree) // as resume does
	require.NoError(t, err)
	defer unlock()
	var stdout, stderr bytes.Buffer

	runCommands(t.Context(), []string{"clean", "--yes"}, &stdout, &stderr, withProfiles(nil))

	assert.Contains(t, stdout.String(), "in use by another run")
	assert.DirExists(t, worktree)
}

func TestClean_KeepsTheWorktreeAndLogsOfALiveRun(t *testing.T) {
	for name, start := range map[string]func(resumeEnv) result{
		"run": func(e resumeEnv) result { return e.run(fakeWorker(slowWorker)) },
		"ask": func(e resumeEnv) result {
			_, res, _ := e.ask(fakeWorker(slowWorker), "--repo", e.repo, "--message", "ok?", "--profile", "fake")
			return res
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newResumeEnv(t)
			state, err := stateDir()
			require.NoError(t, err)
			var res result
			var wg sync.WaitGroup
			wg.Go(func() { res = start(e) })
			var started []string
			require.Eventually(t, func() bool {
				started, _ = filepath.Glob(filepath.Join(state, "worktrees", "*", "started"))
				return len(started) == 1
			}, 10*time.Second, 10*time.Millisecond)
			// A run that has changed nothing yet looks clean to git.
			require.NoError(t, os.Remove(started[0]))
			var stdout, stderr bytes.Buffer

			runCommands(t.Context(), []string{"clean", "--yes", "--logs", "--days", "-1"}, &stdout, &stderr, withProfiles(nil))

			assert.Contains(t, stdout.String(), "in use by another run")
			if assert.DirExists(t, filepath.Dir(started[0])) {
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(started[0]), "finish"), nil, 0o600))
			}
			wg.Wait()
			assert.Equal(t, "ok", res.Status, res.Error)
			assert.FileExists(t, filepath.Join(res.LogDir, "result.json"))
		})
	}
}

// A delegate that was killed never wrote result.json.
func TestClean_RemovesTheWorktreeOfAKilledRun(t *testing.T) {
	e := newResumeEnv(t)
	run := e.run(fakeWorker("true"))
	require.NoError(t, os.Remove(filepath.Join(run.LogDir, "result.json")))
	var stdout, stderr bytes.Buffer

	runCommands(t.Context(), []string{"clean", "--yes", "--days", "-1"}, &stdout, &stderr, withProfiles(nil))

	assert.Contains(t, stdout.String(), "removed worktree "+run.RunID)
	assert.NoDirExists(t, run.Workdir)
}

func TestClean_RemovesAWorktreeOfASubmodule(t *testing.T) {
	e := newResumeEnv(t)
	super := gittest.InitRepo(t)
	gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", e.repo, "sub")
	e.repo = filepath.Join(super, "sub")
	run := e.run(fakeWorker("true"))
	require.Equal(t, "ok", run.Status, run.Error)
	var stdout, stderr bytes.Buffer

	runCommands(t.Context(), []string{"clean", "--yes", "--days", "-1"}, &stdout, &stderr, withProfiles(nil))

	assert.NoDirExists(t, run.Workdir, stdout.String())
	assert.Empty(t, gittest.Run(t, e.repo, "branch", "--list", "delegate/*"))
}
