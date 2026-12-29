package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/afplana/delegate/internal/history"
	"github.com/afplana/delegate/internal/workspace"
)

// runClean implements `delegate clean [--days N] [--logs] [--yes]`. Without
// --yes it only prints what it would remove.
func runClean(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("clean", flag.ContinueOnError)
	fs.SetOutput(stderr)
	days := fs.Int("days", 7, "only runs that started more than this many days ago")
	logs := fs.Bool("logs", false, "also remove run log dirs (delegate stats reads them)")
	yes := fs.Bool("yes", false, "remove; without it, only show what would be removed")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	state, err := stateDir()
	if err != nil {
		fmt.Fprintf(stderr, "delegate: %v\n", err)
		return 1
	}
	cutoff := time.Now().Add(-time.Duration(*days) * 24 * time.Hour)
	worktrees, runsDir := filepath.Join(state, "worktrees"), filepath.Join(state, "runs")
	stale, err := storeIn(state).FindStale(ctx, cutoff)
	if err != nil {
		fmt.Fprintf(stderr, "delegate: %v\n", err)
		return 1
	}
	var oldLogs []string
	if *logs {
		if oldLogs, err = history.OlderThan(runsDir, cutoff); err != nil {
			fmt.Fprintf(stderr, "delegate: %v\n", err)
			return 1
		}
	}
	if len(stale) == 0 && len(oldLogs) == 0 {
		fmt.Fprintf(stdout, "nothing to clean older than %d days\n", *days)
		return 0
	}

	var total int64
	removable, skipped := 0, 0
	going := map[string]bool{} // worktrees this run removes, or would
	for _, s := range stale {
		if s.Problem != "" {
			skipped++
		} else {
			removable++
			going[s.Dir] = true
			total += s.Bytes
		}
		label := fmt.Sprintf("worktree %s (%s, %s, branch %s, repo %s)",
			s.RunID, s.Started.Format(time.DateOnly), humanBytes(s.Bytes), s.Branch, s.Repo)
		switch {
		case s.Problem != "":
			fmt.Fprintf(stdout, "skip   worktree %s: %s\n", s.RunID, s.Problem)
		case !*yes:
			fmt.Fprintf(stdout, "would remove %s\n", label)
		default:
			err := removeStale(ctx, s)
			if errors.Is(err, workspace.ErrBranchKept) {
				fmt.Fprintf(stdout, "removed %s; %v (if its work landed by cherry-pick, `git cherry -v HEAD %s` shows every line with -)\n", label, err, s.Branch)
				continue
			}
			if err != nil {
				fmt.Fprintf(stdout, "kept   worktree %s: %v\n", s.RunID, err)
				continue
			}
			fmt.Fprintf(stdout, "removed %s\n", label)
		}
	}

	removed := 0
	for _, id := range oldLogs {
		// Also the logs of resumes: without them a question that was answered
		// would look open. The preview assumes git removes what it lists.
		dir := worktreeOf(worktrees, runsDir, id)
		if _, err := os.Stat(dir); err == nil && (*yes || !going[dir]) {
			fmt.Fprintf(stdout, "kept   run log %s: its worktree is still there\n", id)
			continue
		}
		if *yes {
			if err := os.RemoveAll(filepath.Join(runsDir, id)); err != nil {
				fmt.Fprintf(stdout, "kept   run log %s: %v\n", id, err)
				continue
			}
		}
		removed++
	}
	switch {
	case len(oldLogs) == 0:
	case *yes:
		fmt.Fprintf(stdout, "removed %d run log dir(s)\n", removed)
	default:
		fmt.Fprintf(stdout, "would remove %d run log dir(s) older than %d days (fewer if git keeps a worktree with changes)\n", removed, *days)
	}

	if !*yes {
		fmt.Fprintf(stdout, "%d worktree(s) to remove, %s; %d skipped. Run again with --yes to remove.\n", removable, humanBytes(total), skipped)
	}
	return 0
}

// worktreeOf returns the worktree run id worked in: a resume's is that of the
// run it continued. Of a run in place it returns a path that does not exist.
func worktreeOf(worktrees, runs, id string) string {
	if res, err := readRecord(runs, id); err == nil && res.Workdir != "" {
		// Compared as files: the state dir may have been spelled differently then.
		parent, errParent := os.Stat(filepath.Dir(res.Workdir))
		if root, err := os.Stat(worktrees); err == nil && errParent == nil && os.SameFile(parent, root) {
			return filepath.Join(worktrees, filepath.Base(res.Workdir))
		}
	}
	return filepath.Join(worktrees, id)
}

// removeStale removes the worktree unless a run is working in it.
func removeStale(ctx context.Context, s workspace.Stale) error {
	unlock, err := lockWorkdir(s.Dir)
	if err != nil {
		return err
	}
	defer unlock()
	return workspace.RemoveStale(ctx, s)
}

// readRecord reads the result.json of run id, else its origin.json.
func readRecord(runs, id string) (result, error) {
	var res result
	data, err := os.ReadFile(filepath.Join(runs, id, "result.json")) //nolint:gosec // G304: id is a directory name delegate listed
	if errors.Is(err, os.ErrNotExist) {
		data, err = os.ReadFile(filepath.Join(runs, id, originFileName)) //nolint:gosec // G304: as above
	}
	if err != nil {
		return res, errors.New("its run has no result.json")
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return res, fmt.Errorf("read result.json: %w", err)
	}
	return res, nil
}

// storeIn describes the worktrees under the state dir.
func storeIn(state string) workspace.Store {
	return workspace.Store{Worktrees: filepath.Join(state, "worktrees"), Origin: func(runID string) (workspace.Origin, error) {
		return recordedOrigin(filepath.Join(state, "runs"), runID)
	}}
}

// recordedOrigin reads where run id started from its result.json.
func recordedOrigin(runs, id string) (workspace.Origin, error) {
	res, err := readRecord(runs, id)
	if err != nil {
		return workspace.Origin{}, err
	}
	if !filepath.IsAbs(res.Repo) {
		return workspace.Origin{}, errors.New("result.json names no repo")
	}
	return workspace.Origin{Repo: res.Repo, GitDir: res.GitDir, Snapshot: res.Snapshot}, nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, suffix := float64(n), "KMGT"
	i := -1
	for value >= unit && i < len(suffix)-1 {
		value /= unit
		i++
	}
	return fmt.Sprintf("%.1f %cB", value, suffix[i])
}
