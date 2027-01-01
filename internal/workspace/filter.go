package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// filterDirVar tells a filter command which folder to run in. A variable and not
// part of the command, so that no path needs quoting for both sh and git.
const filterDirVar = "DELEGATE_FILTER_DIR"

// filterEnv returns settings for git that run the user's filters in w.checkout.
//
// git runs the filters of the user's config (filter.<name>.clean and so on) in the
// worktree, so "./clean.sh" there is the worker's file, and outside its sandbox.
// From the user's own checkout the same command runs the user's file. Which files
// a command uses can't be told from its text, so this covers all of them. A filter
// gets the content on stdin and git's documentation tells it not to open the file.
func (w Workspace) filterEnv(ctx context.Context) ([]string, error) {
	if w.GitDir == "" {
		return nil, nil // the user's own checkout
	}
	if w.checkout == "" {
		return nil, errors.New("no checkout to run git filters in")
	}
	list, err := gitOutput(ctx, w.Dir, nil, nil, "--git-dir="+w.GitDir, "config", "--null", "--list")
	if err != nil {
		return nil, err
	}
	commands := map[string]string{} // the last value of a setting counts
	for entry := range strings.SplitSeq(list, "\x00") {
		name, command, _ := strings.Cut(entry, "\n")
		if strings.HasPrefix(name, "filter.") && (strings.HasSuffix(name, ".clean") || strings.HasSuffix(name, ".smudge") || strings.HasSuffix(name, ".process")) {
			commands[name] = command
		}
	}

	// Not -c: a filter's name may contain "=".
	count, _ := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	env := []string{filterDirVar + "=" + w.checkout}
	for name, command := range commands {
		if command == "" {
			continue // switched off
		}
		// git names the worktree in these variables, and a script that asks git
		// where it is would go back there.
		command = `cd "$` + filterDirVar + `" && unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_PREFIX && {` + "\n" + command + "\n}"
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", count, name), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", count, command))
		count++
	}
	return append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", count)), nil
}

// filterDir is where filters run for a worktree that starts from r.
func (r Repo) filterDir() string {
	if r.gitDir == "" {
		return r.Top
	}
	return r.checkout
}

// checkoutOf returns the user's checkout that a chain of runs started on, going
// from repo back through the runs whose worktrees it names. If that is gone it
// returns fallback.
func (s Store) checkoutOf(repo, fallback string) string {
	for range 1000 { // records could name each other
		dir, ok := s.worktreeOf(repo)
		if !ok && sameDir(filepath.Dir(repo), s.Worktrees) {
			dir, ok = repo, true // removed since
		}
		if !ok {
			if info, err := os.Stat(repo); err != nil || !info.IsDir() {
				return fallback
			}
			return repo
		}
		origin, err := s.Origin(filepath.Base(dir))
		if err != nil {
			return fallback
		}
		repo = origin.Repo
	}
	return fallback
}
