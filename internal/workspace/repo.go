package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Repo is a git working tree to start from.
type Repo struct {
	Top string // its top-level directory
	// gitDir is set for the worktree of an earlier run: its git directory by
	// delegate's own record, because the worker could rewrite the .git file.
	gitDir string
	// snapshot is set with gitDir: the Workspace.Snapshot of that run.
	snapshot string
	// checkout is set with gitDir: the user's checkout that the run, or the chain
	// of runs before it, started on.
	checkout string
}

// Origin is where a run's worktree came from, by delegate's own record.
type Origin struct {
	Repo   string // the repo or checkout the run was started on
	GitDir string // the worktree's git directory; empty in older records
	// Snapshot is Workspace.Snapshot, if the run had one.
	Snapshot string
}

// Store is where delegate keeps the worktrees of its runs, and what it
// recorded about them.
type Store struct {
	Worktrees string
	// Origin returns where a run started. Nil when there are no records.
	Origin func(runID string) (Origin, error)
}

// Open finds the git repository containing path. In the worktree of an earlier
// run it goes by the record of that run and never follows the .git file: that
// could name a repo whose config runs programs outside the worker's sandbox.
func (s Store) Open(ctx context.Context, path string) (Repo, error) {
	dir, ok := s.worktreeOf(path)
	if !ok {
		top, err := git(ctx, path, "rev-parse", "--show-toplevel")
		return Repo{Top: top}, err
	}
	return s.openWorktree(ctx, dir)
}

// worktreeOf returns the run's worktree that contains path, if one does.
func (s Store) worktreeOf(path string) (string, bool) {
	if s.Worktrees == "" {
		return "", false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	// Compared by file, not by name: a disk can ignore upper and lower case.
	child := real
	for !sameDir(filepath.Dir(child), s.Worktrees) {
		if child == filepath.Dir(child) {
			return "", false
		}
		child = filepath.Dir(child)
	}
	entries, err := os.ReadDir(s.Worktrees)
	if err != nil {
		return "", false
	}
	for _, entry := range entries { // for the run id as delegate spells it
		if dir := filepath.Join(s.Worktrees, entry.Name()); sameDir(dir, child) {
			return dir, true
		}
	}
	return child, true // no record will match it, so it is refused
}

func (s Store) openWorktree(ctx context.Context, dir string) (Repo, error) {
	if s.Origin == nil {
		return Repo{}, errors.New("no record of its repo; remove it by hand if unwanted")
	}
	origin, err := s.Origin(filepath.Base(dir))
	if err != nil {
		return Repo{}, fmt.Errorf("no record of its repo (%w); remove it by hand if unwanted", err)
	}
	gitDir := origin.GitDir
	if gitDir == "" {
		if d, ok := s.worktreeOf(origin.Repo); ok && sameDir(d, dir) {
			return Repo{}, errors.New("its record names itself as the repo; remove it by hand if unwanted")
		}
		parent, err := s.Open(ctx, origin.Repo)
		if err != nil {
			return Repo{}, fmt.Errorf("the repo or checkout its run started on is gone (%s); if unwanted, remove it with `git -C <its repo> worktree remove %s`", origin.Repo, dir)
		}
		if gitDir, err = parent.worktreeGitDir(ctx, dir); err != nil {
			return Repo{}, fmt.Errorf("not a git worktree of %s; remove it by hand if unwanted", origin.Repo)
		}
	} else if !belongsTo(gitDir, dir) {
		return Repo{}, fmt.Errorf("its source repo is gone or no longer knows it (%s); remove it by hand if unwanted", origin.Repo)
	}
	if err := checkGitFile(dir, gitDir); err != nil {
		return Repo{}, err
	}
	repo := Repo{Top: dir, gitDir: gitDir, snapshot: origin.Snapshot, checkout: gitDir}
	// The fallback has no scripts to find, but filters on PATH still work there.
	common, err := repo.CommonDir(ctx)
	if err != nil {
		return Repo{}, err
	}
	repo.checkout = s.checkoutOf(origin.Repo, common)
	return repo, nil
}

// git runs git on the repo and returns its output without surrounding space.
func (r Repo) git(ctx context.Context, args ...string) (string, error) {
	if r.gitDir == "" {
		return git(ctx, r.Top, args...)
	}
	out, err := Workspace{Dir: r.Top, GitDir: r.gitDir, checkout: r.checkout}.git(ctx, nil, args...)
	return strings.TrimSpace(out), err
}

// CommonDir returns the git directory the repository writes to. For a linked
// worktree or a submodule it is outside the working tree.
func (r Repo) CommonDir(ctx context.Context) (string, error) {
	return r.git(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
}

// dirty reports whether the working tree has uncommitted or untracked files.
func (r Repo) dirty(ctx context.Context) (bool, error) {
	args := []string{"status", "--porcelain"}
	if r.gitDir != "" {
		args = append(args, ignoreNested)
	}
	status, err := r.git(ctx, args...)
	return status != "", err
}

// worktreeGitDir finds the git directory of worktree dir from its main repo's
// side: the entry whose gitdir file names dir.
func (r Repo) worktreeGitDir(ctx context.Context, dir string) (string, error) {
	common, err := r.CommonDir(ctx)
	if err != nil {
		return "", err
	}
	entries, err := filepath.Glob(filepath.Join(common, "worktrees", "*", "gitdir"))
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if gitDir := filepath.Dir(entry); belongsTo(gitDir, dir) {
			return gitDir, nil
		}
	}
	return "", fmt.Errorf("workdir %s is not a worktree of %s: start a new run instead", dir, r.Top)
}

// belongsTo reports whether gitDir is the git directory of worktree dir.
func belongsTo(gitDir, dir string) bool {
	data, err := os.ReadFile(filepath.Join(gitDir, "gitdir")) //nolint:gosec // G304: a git directory delegate found or recorded
	if err != nil {
		return false
	}
	return sameDir(filepath.Dir(resolve(gitDir, strings.TrimSpace(string(data)))), dir)
}

// checkGitFile returns an error unless dir/.git still names gitDir. delegate
// does not follow that file, but a person or an agent running git there does.
func checkGitFile(dir, gitDir string) error {
	file := filepath.Join(dir, ".git")
	if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() && info.Size() < 1<<16 {
		data, err := os.ReadFile(file) //nolint:gosec // G304: a small regular file, only compared
		// Read it exactly as git does, which strips only line ends: "x " is not "x".
		if target, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: "); err == nil && ok {
			if sameDir(resolve(dir, target), gitDir) {
				return nil
			}
		}
	}
	return fmt.Errorf("%s was changed, so git there could run programs the worker chose: do not run git in it. If you trust the worker, make it a file with this one line again: gitdir: %s", file, gitDir)
}

// resolve returns path as git reads it in a file in dir: a relative one (see
// worktree.useRelativePaths) starts at the real dir, not at a symlink to it. It
// is not cleaned: after a symlink, ".." is not the folder before it.
func resolve(dir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return dir + string(filepath.Separator) + path
}

func sameDir(a, b string) bool {
	infoA, errA := os.Stat(a) //nolint:gosec // G703: only compared, never opened
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// IsCommitted reports whether a new worktree of HEAD would hold the file rel
// with the content it has on disk. It compares object ids, so it runs no
// filter, and git fetches nothing: the repo may be one whose config must not
// run programs. A file with a filter or an encoding that git converts is
// reported as different. Line endings are not checked: the text is the same.
func (r Repo) IsCommitted(ctx context.Context, rel string) bool {
	run := func(args ...string) (string, error) {
		env := []string{"GIT_NO_LAZY_FETCH=1"}
		// check-attr reads the index, which starts this program.
		args = append([]string{"-c", "core.fsmonitor=false"}, args...)
		if r.gitDir == "" {
			return gitOutput(ctx, r.Top, env, nil, args...)
		}
		return Workspace{Dir: r.Top, GitDir: r.gitDir, checkout: r.checkout}.gitEnv(ctx, env, nil, args...)
	}
	committed, err := run("rev-parse", "--verify", "--quiet", "HEAD:"+filepath.ToSlash(rel))
	if err != nil {
		return false
	}
	onDisk, err := run("hash-object", "--no-filters", "--", rel)
	if err != nil || onDisk != committed {
		return false
	}
	attrs, err := run("check-attr", "-z", "filter", "working-tree-encoding", "--", rel)
	if err != nil {
		return false
	}
	fields := strings.Split(strings.TrimSuffix(attrs, "\x00"), "\x00") // path, attribute, value, ...
	for i := 2; i < len(fields); i += 3 {
		if fields[i] != "unspecified" && fields[i] != "unset" {
			return false
		}
	}
	return true
}
