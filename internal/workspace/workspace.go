// Package workspace prepares the directory a worker runs in and reports
// what the worker changed there, using plain git commands.
package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Options says where and how to prepare a workspace.
type Options struct {
	Repo  Repo
	RunID string
	// InPlace runs in Repo itself instead of a new worktree. Refused on main/master.
	InPlace bool
	// WorktreeRoot is the parent directory for new worktrees. Unused when InPlace.
	WorktreeRoot string
	// IncludeDirty copies the repo's uncommitted and untracked files, but not the
	// ignored ones, for LoadSnapshot. Unused when InPlace.
	IncludeDirty bool
}

// Workspace is a prepared directory plus what it started from.
type Workspace struct {
	Dir    string
	Branch string
	// Base is the commit the worker started from; Changes diffs against it.
	Base string
	// Dirty is true when the repo had uncommitted or untracked files. In a new
	// worktree the worker sees them only through Snapshot; in place, Changes includes them.
	Dirty bool
	// Snapshot is the git tree with Base plus the repo's uncommitted work. When set,
	// Changes diffs against it instead of Base. Empty unless IncludeDirty found any.
	Snapshot string
	// GitDir is Dir's git directory as the main repo recorded it. A worker can
	// rewrite Dir's .git file, so that is never followed. Empty in the user's own
	// checkout.
	GitDir string
	// checkout is where git filters run, set with GitDir: see filterSettings.
	checkout string
}

// Changes is what a worker changed relative to Workspace.Base.
type Changes struct {
	Files    []string
	Diffstat string
}

// cancelGrace is how long a canceled git may take to clean up.
const cancelGrace = 2 * time.Second

// Prepare creates a worktree on branch delegate/<RunID> from the repo's HEAD,
// or with InPlace returns the repo itself after checking its branch.
// Dirty says whether the repo had uncommitted changes. They are not in a new
// worktree; with IncludeDirty, LoadSnapshot puts a copy there.
func Prepare(ctx context.Context, opts Options) (Workspace, error) {
	repo := opts.Repo
	base, err := repo.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return Workspace{}, err
	}
	dirty, err := repo.dirty(ctx)
	if err != nil {
		return Workspace{}, err
	}

	if opts.InPlace {
		branch, err := repo.git(ctx, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			return Workspace{}, err
		}
		if branch == "main" || branch == "master" {
			return Workspace{}, fmt.Errorf("refusing to run in place on %q: switch to a feature branch or drop --in-place", branch)
		}
		return Workspace{Dir: repo.Top, Branch: branch, Base: base, Dirty: dirty, GitDir: repo.gitDir, checkout: repo.checkout}, nil
	}

	var tree string
	if dirty && opts.IncludeDirty {
		if tree, err = repo.writeSnapshot(ctx); err != nil {
			return Workspace{}, fmt.Errorf("copy uncommitted changes: %w", err)
		}
	}
	branch := "delegate/" + opts.RunID
	dir := filepath.Join(opts.WorktreeRoot, opts.RunID)
	add := []string{"worktree", "add", "-b", branch, dir, base}
	if repo.gitDir != "" {
		// base may be a worker's commit, so its files are checked out below, with the
		// filters overridden. Only then is it known which ones the new worktree has.
		add = slices.Insert(add, 2, "--no-checkout")
	}
	if _, err := repo.git(ctx, add...); err != nil {
		return Workspace{}, err
	}
	gitDir, err := repo.worktreeGitDir(ctx, dir)
	if err != nil {
		return Workspace{}, err
	}
	w := Workspace{Dir: dir, Branch: branch, Base: base, Dirty: dirty, Snapshot: tree, GitDir: gitDir, checkout: repo.filterDir()}
	if repo.gitDir != "" {
		if _, err := w.git(ctx, nil, "reset", "--hard", "--no-recurse-submodules", "--quiet"); err != nil {
			return Workspace{}, err
		}
	}
	return w, nil
}

// ignoreNested keeps git from running status inside nested repos, whose
// config is the worker's. A flag, because .gitmodules overrides the setting.
const ignoreNested = "--ignore-submodules=dirty"

// shortNested keeps git diff from running a diff inside them, as the user's
// diff.submodule setting can ask for.
const shortNested = "--submodule=short"

// git runs git on the workspace after a worker may have changed it.
func (w Workspace) git(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	return w.gitEnv(ctx, nil, stdin, args...)
}

func (w Workspace) gitEnv(ctx context.Context, env []string, stdin io.Reader, args ...string) (string, error) {
	base := []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.quotePath=false"}
	if w.GitDir != "" {
		base = append(base, "--git-dir="+w.GitDir, "--work-tree="+w.Dir)
	}
	flags, filters, err := w.filterSettings(ctx)
	if err != nil {
		return "", err
	}
	base, env = append(base, flags...), append(env, filters...)
	return gitOutput(ctx, w.Dir, env, stdin, append(base, args...)...)
}

// Existing returns the workspace of an earlier run so work can continue in
// it: dir is a worktree of repo, or repo itself after a run in place. Base
// stays the original one, so Changes covers the whole chain. It fails when dir
// is gone or no longer has branch checked out.
func Existing(ctx context.Context, repo Repo, dir, branch, base string) (Workspace, error) {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return Workspace{}, fmt.Errorf("workdir %s is gone: start a new run instead", dir)
	}
	w := Workspace{Dir: dir, Branch: branch, Base: base, checkout: repo.filterDir()}
	if sameDir(repo.Top, dir) {
		w.GitDir = repo.gitDir
	} else if w.GitDir, err = repo.worktreeGitDir(ctx, dir); err != nil {
		return Workspace{}, err
	}
	current, err := w.git(ctx, nil, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return Workspace{}, err
	}
	current = strings.TrimSpace(current)
	if current != branch {
		return Workspace{}, fmt.Errorf("workdir %s is on branch %q, not %q: check %q out again or start a new run", dir, current, branch, branch)
	}
	return w, nil
}

// CheckGitFile returns an error if a worker changed the worktree's .git file.
func (w Workspace) CheckGitFile() error {
	if w.GitDir == "" {
		return nil
	}
	return checkGitFile(w.Dir, w.GitDir)
}

// Changes lists files that differ from Base, or from Snapshot if set, committed or not, including new
// untracked files, plus git's one-line diffstat. Empty when nothing changed.
func (w Workspace) Changes(ctx context.Context) (Changes, error) {
	// Intent-to-add makes untracked files visible to git diff without staging their
	// content. Not `add --all`: that runs status inside nested repos.
	untracked, err := w.git(ctx, nil, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return Changes{}, err
	}
	if untracked != "" {
		_, err := w.git(ctx, strings.NewReader(untracked), "--literal-pathspecs", "add", "--intent-to-add", "--pathspec-from-file=-", "--pathspec-file-nul")
		if err != nil {
			return Changes{}, err
		}
	}
	names, err := w.git(ctx, nil, "diff", ignoreNested, shortNested, "--name-only", w.start())
	if err != nil {
		return Changes{}, err
	}
	stat, err := w.git(ctx, nil, "diff", ignoreNested, shortNested, "--shortstat", w.start())
	if err != nil {
		return Changes{}, err
	}

	names, stat = strings.TrimSpace(names), strings.TrimSpace(stat)
	var files []string
	if names != "" {
		files = strings.Split(names, "\n")
	}
	return Changes{Files: files, Diffstat: stat}, nil
}

// Diff returns the changes since Base or Snapshot as a patch, only those of path if it is
// not empty. New files are in it once Changes has run. Diff programs set in git
// config do not run; clean filters, such as Git LFS, do (see filterSettings).
func (w Workspace) Diff(ctx context.Context, path string) (string, error) {
	args := []string{"diff", ignoreNested, shortNested, "--no-ext-diff", "--no-textconv", "--no-color", w.start(), "--"}
	if path != "" {
		args = append(args, ":(top,literal)"+path)
	}
	return w.git(ctx, nil, args...)
}

// git is gitOutput without the surrounding white space.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitOutput(ctx, dir, nil, nil, args...)
	return strings.TrimSpace(out), err
}

// gitOutput runs git in dir, with env added, and returns its stdout. On failure the error
// carries git's stderr, which is where git explains what went wrong.
func gitOutput(ctx context.Context, dir string, env []string, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...) //nolint:gosec // G204: fixed binary, exec passes args without a shell
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = stdin
	// Its own process group, so Ctrl-C in a terminal reaches only delegate, which
	// then still lists the changes of the canceled run.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// SIGTERM lets git remove its lock files; the group includes its hooks.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = cancelGrace
	out, err := cmd.Output()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(exitErr.Stderr)))
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}
