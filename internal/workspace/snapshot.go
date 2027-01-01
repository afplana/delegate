package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// writeSnapshot writes a git tree with the repo's files as they are now, untracked
// ones included and ignored ones not, and returns its id. It works on a copy of
// the index, so what the user staged stays as it is. Files inside submodules and
// nested repos are left out, because git keeps them elsewhere.
func (r Repo) writeSnapshot(ctx context.Context) (string, error) {
	index, err := r.git(ctx, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp("", "delegate-index-")
	if err != nil {
		return "", fmt.Errorf("copy index: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	// The real index, not HEAD: it knows ignored files the user added on purpose,
	// and which files a sparse checkout leaves out.
	data, err := os.ReadFile(index) //nolint:gosec // G304: the path comes from git
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("copy index: %w", err)
	}
	copied := filepath.Join(tmp, "index")
	if err == nil {
		if err := os.WriteFile(copied, data, 0o600); err != nil { //nolint:gosec // G703: a file in the new temp dir
			return "", fmt.Errorf("copy index: %w", err)
		}
	}
	run := func(stdin string, args ...string) (string, error) {
		args = append([]string{"-c", "core.splitIndex=false"}, args...)
		w := Workspace{Dir: r.Top, GitDir: r.gitDir, checkout: r.checkout}
		return w.gitEnv(ctx, []string{"GIT_INDEX_FILE=" + copied}, strings.NewReader(stdin), args...)
	}

	// Not `git add --all`: that runs status inside nested repos (see Changes).
	tracked, err := run("", "diff-files", ignoreNested, "-z", "--name-only")
	if err != nil {
		return "", err
	}
	if _, err := run(tracked, "update-index", "--remove", "-z", "--stdin"); err != nil {
		return "", err
	}
	others, err := run("", "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return "", err
	}
	var untracked strings.Builder
	for name := range strings.SplitSeq(others, "\x00") {
		if name != "" && !strings.HasSuffix(name, "/") { // a folder here is a nested repo
			untracked.WriteString(name + "\x00")
		}
	}
	if _, err := run(untracked.String(), "update-index", "--add", "-z", "--stdin"); err != nil {
		return "", err
	}
	tree, err := run("", "write-tree")
	return strings.TrimSpace(tree), err
}

// LoadSnapshot puts the files of Snapshot, if there is one, in the new worktree.
// They are staged but not committed, so `git diff HEAD` there shows them and
// the branch has nothing that could be pushed by accident.
func (w Workspace) LoadSnapshot(ctx context.Context) error {
	if w.Snapshot == "" {
		return nil
	}
	_, err := w.git(ctx, nil, "read-tree", "--reset", "-u", w.Snapshot)
	return err
}

// dropSnapshot takes the files of Snapshot out of the worktree again, so that git
// agrees to remove it. It does nothing if anything there changed since, staged
// or not.
func (w Workspace) dropSnapshot(ctx context.Context) error {
	if w.Snapshot == "" {
		return nil
	}
	changes, err := w.Changes(ctx)
	if err != nil || len(changes.Files) > 0 {
		return err
	}
	staged, err := w.git(ctx, nil, "diff", "--cached", ignoreNested, "--name-only", w.Snapshot)
	if err != nil || staged != "" {
		return err
	}
	// -m and not --reset: git then refuses to overwrite a file that someone saves
	// just now. It compares file times, so those have to be up to date first.
	if _, err := w.git(ctx, nil, "update-index", "-q", "--refresh"); err != nil {
		return err
	}
	_, err = w.git(ctx, nil, "read-tree", "-m", "-u", w.Snapshot, "HEAD")
	return err
}

// start is what Changes and Diff compare with.
func (w Workspace) start() string {
	if w.Snapshot != "" {
		return w.Snapshot
	}
	return w.Base
}
