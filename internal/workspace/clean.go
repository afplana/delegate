package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// runIDLayout is the timestamp prefix of every run id (see newRunID).
const runIDLayout = "20060102-150405"

// Stale is a leftover worktree from an old run.
type Stale struct {
	RunID  string
	Dir    string
	Repo   string // source repository; empty when Problem is set
	Branch string
	// common is the git directory that lists the worktree and holds the branch.
	common  string
	ws      Workspace // Dir with what its run started from
	Started time.Time
	Bytes   int64
	// Problem says why git cannot remove it; such entries are only reported.
	Problem string
}

// FindStale lists the worktrees whose run started before cutoff. The start time
// comes from the run id, falling back to the directory's modification time. A
// missing Worktrees directory means nothing to clean.
func (s Store) FindStale(ctx context.Context, cutoff time.Time) ([]Stale, error) {
	entries, err := os.ReadDir(s.Worktrees)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read worktrees: %w", err)
	}
	var stale []Stale
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(s.Worktrees, entry.Name())
		started, ok := startTime(entry)
		if !ok || !started.Before(cutoff) {
			continue
		}
		old := Stale{RunID: entry.Name(), Dir: dir, Started: started, Bytes: dirSize(dir)}
		if err := old.locate(ctx, s); err != nil {
			old.Problem = err.Error()
		}
		stale = append(stale, old)
	}
	return stale, nil
}

// locate fills in the source repo and branch.
func (s *Stale) locate(ctx context.Context, store Store) error {
	repo, err := store.openWorktree(ctx, s.Dir)
	if err != nil {
		return err
	}
	common, err := repo.CommonDir(ctx)
	if err != nil {
		return err
	}
	branch, err := repo.git(ctx, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return err
	}
	s.Repo, s.Branch, s.common = filepath.Dir(common), branch, common
	s.ws = Workspace{Dir: s.Dir, Branch: branch, GitDir: repo.gitDir, Snapshot: repo.snapshot, checkout: repo.checkout}
	return nil
}

// ErrBranchKept means RemoveStale removed the worktree but git refused to
// delete its branch (not fully merged into the repo's HEAD).
var ErrBranchKept = errors.New("kept branch")

// RemoveStale removes the worktree and then its branch, never forcing either:
// git refuses a worktree with uncommitted changes and an unmerged branch, and
// both are kept. A copy of the user's uncommitted work that nobody changed does
// not count as uncommitted changes. The returned error says what was kept and why.
func RemoveStale(ctx context.Context, s Stale) error {
	if s.Problem != "" {
		return errors.New(s.Problem)
	}
	if err := s.ws.dropSnapshot(ctx); err != nil {
		return fmt.Errorf("kept worktree: %w", err)
	}
	flags, env, err := s.ws.filterSettings(ctx) // it runs status in the worktree
	if err != nil {
		return fmt.Errorf("kept worktree: %w", err)
	}
	flags = append(flags, "--git-dir="+s.common, "-c", "core.fsmonitor=false", "-c", "core.hooksPath="+os.DevNull)
	if _, err := gitOutput(ctx, s.Repo, env, nil, append(flags, "worktree", "remove", s.Dir)...); err != nil {
		return fmt.Errorf("kept worktree: %w", err)
	}
	if _, err := git(ctx, s.Repo, "--git-dir="+s.common, "branch", "-d", s.Branch); err != nil {
		// git adds hint lines about -D; the first line says why.
		reason, _, _ := strings.Cut(err.Error(), "\n")
		return fmt.Errorf("%w %s: %s", ErrBranchKept, s.Branch, reason)
	}
	return nil
}

func startTime(entry fs.DirEntry) (time.Time, bool) {
	name := entry.Name()
	if len(name) >= len(runIDLayout) {
		if t, err := time.Parse(runIDLayout, name[:len(runIDLayout)]); err == nil {
			return t, true
		}
	}
	info, err := entry.Info()
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime(), true
}

// dirSize sums file sizes under dir; unreadable entries count as zero.
func dirSize(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // best effort: a size estimate, not a check
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}
