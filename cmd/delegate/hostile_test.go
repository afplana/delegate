package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afplana/delegate/internal/gittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// plantRepo points worktree's .git file at a repo inside it whose config runs a
// program. It returns the file that program creates.
func plantRepo(t *testing.T, worktree string) (marker string) {
	t.Helper()
	marker = filepath.Join(t.TempDir(), "ran")
	fake := filepath.Join(worktree, "fake")
	gittest.Run(t, worktree, "init", "--initial-branch", "main", fake)
	gittest.Run(t, fake, "commit", "--allow-empty", "--message", "x")
	gittest.Run(t, fake, "worktree", "add", "-b", "delegate/x", filepath.Join(worktree, "tmp"))
	admin := filepath.Join(fake, ".git", "worktrees", "tmp")
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+admin+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(admin, "gitdir"), []byte(filepath.Join(worktree, ".git")+"\n"), 0o600))
	gittest.Run(t, fake, "config", "core.fsmonitor", "touch "+marker+" #")
	return marker
}

// Follow-up rounds and second opinions start on an earlier worker's worktree.
func TestRepoFlag_RefusesAWorktreeWhoseGitFileWasChanged(t *testing.T) {
	for name, args := range map[string][]string{
		"run":      {"run", "--task", "PLAN"},
		"in place": {"run", "--task", "PLAN", "--in-place"},
		"ask":      {"ask", "--message", "ok?"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newResumeEnv(t)
			first := e.run(fakeWorker("echo work > work.txt"))
			require.Equal(t, "ok", first.Status, first.Error)
			marker := plantRepo(t, first.Workdir)
			task := filepath.Join(t.TempDir(), "plan.md")
			require.NoError(t, os.WriteFile(task, []byte(validPlan), 0o600))
			line := strings.Split(strings.ReplaceAll(strings.Join(args, "\n"), "PLAN", task), "\n")
			var stdout, stderr bytes.Buffer

			runCommands(t.Context(), append(line, "--profile", "fake", "--repo", first.Workdir), &stdout, &stderr, withProfiles(fakeWorker("true")))

			res := decodeResult(t, &stdout, &stderr)
			assert.NoFileExists(t, marker)
			assert.Equal(t, "error", res.Status)
			assert.Contains(t, res.Error, ".git was changed")
		})
	}
}

func TestRepoFlag_ANewRoundBuildsOnAnEarlierWorktree(t *testing.T) {
	e := newResumeEnv(t)
	first := e.run(fakeWorker("echo work > work.txt"))
	require.Equal(t, "ok", first.Status, first.Error)
	gittest.Run(t, first.Workdir, "add", "work.txt")
	gittest.Run(t, first.Workdir, "commit", "--message", "first round")
	head := strings.TrimSpace(gittest.Run(t, first.Workdir, "rev-parse", "HEAD"))
	e.repo = first.Workdir

	same := e.run(fakeWorker("echo more > more.txt"), "--in-place")
	fresh := e.run(fakeWorker("echo other > other.txt"))

	require.Equal(t, "ok", same.Status, same.Error)
	assert.Equal(t, first.Workdir, same.Workdir)
	assert.Equal(t, first.Branch, same.Branch)
	assert.Equal(t, []string{"more.txt"}, same.FilesChanged)
	require.Equal(t, "ok", fresh.Status, fresh.Error)
	assert.Equal(t, head, fresh.Base, "it starts from the earlier branch")
	assert.True(t, fresh.Dirty, "more.txt is not committed")
	assert.Equal(t, []string{"other.txt"}, fresh.FilesChanged)
}

// Whoever reviews the run next runs git in the worktree.
func TestRun_ReportsAWorkerThatChangedTheGitFile(t *testing.T) {
	e := newResumeEnv(t)
	verified := filepath.Join(t.TempDir(), "verified")

	res := e.run(fakeWorker("echo work > work.txt; mkdir fake; echo \"gitdir: $PWD/fake\" > .git"), "--verify", "touch "+verified)

	assert.Equal(t, "error", res.Status)
	assert.Contains(t, res.Error, ".git was changed")
	assert.Contains(t, res.Error, res.GitDir, "how to repair it")
	assert.Contains(t, res.FilesChanged, "work.txt")
	assert.NoFileExists(t, verified, "checks may run git")
}

// git and delegate must read the same path from .git, or the check is worthless.
func TestRun_ReadsTheGitFileAsGitDoes(t *testing.T) {
	const evil = `real=$(sed 's/^gitdir: //' .git); git init -q evil; git -C evil commit -q --allow-empty -m x; mkdir -p far/away; `
	for name, script := range map[string]string{
		"trailing space":    evil + `ln -s "$real" x; ln -s evil/.git "x "; printf 'gitdir: x \n' > .git`,
		"dots after a link": evil + `ln -s "$real" x; ln -s far/away hop; ln -s ../evil/.git far/x; printf 'gitdir: hop/../x\n' > .git`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newResumeEnv(t)
			verified := filepath.Join(t.TempDir(), "verified")

			res := e.run(fakeWorker(script), "--verify", "touch "+verified)

			seen := strings.TrimSpace(gittest.Run(t, res.Workdir, "rev-parse", "--absolute-git-dir"))
			require.Contains(t, seen, "evil", "git must follow the planted path, or this tests nothing")
			assert.Equal(t, "error", res.Status)
			assert.Contains(t, res.Error, ".git was changed")
			assert.NoFileExists(t, verified)
		})
	}
}

// macOS disks ignore case, so the same worktree has many spellings.
func TestRepoFlag_KnowsAWorktreeByAnySpelling(t *testing.T) {
	e := newResumeEnv(t)
	first := e.run(fakeWorker("echo work > work.txt"))
	require.Equal(t, "ok", first.Status, first.Error)
	odd := strings.Replace(first.Workdir, "/delegate/worktrees/", "/DELEGATE/Worktrees/", 1)
	if _, err := os.Stat(odd); err != nil {
		t.Skip("this disk tells upper from lower case")
	}
	marker := plantRepo(t, first.Workdir)
	e.repo = odd

	res := e.run(fakeWorker("true"))

	assert.NoFileExists(t, marker)
	assert.Contains(t, res.Error, ".git was changed")
}

func TestRun_AcceptsRelativeWorktreePathsBehindASymlink(t *testing.T) {
	e := newResumeEnv(t)
	real := filepath.Join(t.TempDir(), "a", "b", "c")
	require.NoError(t, os.MkdirAll(real, 0o700))
	link := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Symlink(real, link))
	t.Setenv("XDG_STATE_HOME", link)
	gittest.Run(t, e.repo, "config", "worktree.useRelativePaths", "true")

	res := e.run(fakeWorker("echo work > work.txt"), "--verify", "true")

	assert.Equal(t, "ok", res.Status, res.Error)
	assert.Len(t, res.Verify, 1)
}

func TestRun_TheFinishedEventHasTheFinalStatus(t *testing.T) {
	e := newResumeEnv(t)
	task := filepath.Join(t.TempDir(), "plan.md")
	require.NoError(t, os.WriteFile(task, []byte(validPlan), 0o600))
	var stdout, stderr bytes.Buffer

	runCommands(t.Context(), []string{"run", "--task", task, "--repo", e.repo, "--profile", "fake", "--events"},
		&stdout, &stderr, withProfiles(fakeWorker("echo gone > .git")))

	assert.Equal(t, "error", decodeResult(t, &stdout, &stderr).Status)
	assert.Contains(t, stderr.String(), `"status":"error"`)
	assert.NotContains(t, stderr.String(), `"status":"ok"`)
}

// With diff.submodule=diff git runs a second diff inside a nested repo.
func TestMCP_DiffRunsNothingFromANestedRepo(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	e := newMCPEnv(t, fakeWorker(`git init -q nest && cd nest && echo x > f && git add f && git commit -qm x && git config diff.external "touch `+marker+` #"`))
	gittest.Run(t, e.repo, "config", "diff.submodule", "diff")
	done := e.finished(e.start()["run_id"])

	text, isErr := e.text("delegate_diff", map[string]any{"run_id": done["run_id"]})

	assert.False(t, isErr, text)
	assert.Contains(t, text, "Subproject commit")
	assert.NoFileExists(t, marker)
}

// A plain git diff runs git status inside a nested repo.
func TestMCP_InstructionsNameOnlyTheSafeDiff(t *testing.T) {
	assert.Contains(t, mcpInstructions, "delegate_diff")
	assert.NotContains(t, mcpInstructions, "git -C")
}
