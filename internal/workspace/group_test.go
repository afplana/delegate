package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/workspace"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ctrl-C in a terminal signals delegate's whole process group. git must be
// outside it, or the changes of a canceled run cannot be listed.
func TestGit_RunsOutsideDelegatesProcessGroup(t *testing.T) {
	bin := t.TempDir()
	fake := "#!/bin/sh\nexec ps -o pgid= -p $$\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o700)) //nolint:gosec // G306: the fake git must be executable
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	repo, err := workspace.Store{}.Open(t.Context(), t.TempDir()) // Top is git's stdout

	require.NoError(t, err)
	assert.NotEqual(t, strconv.Itoa(syscall.Getpgrp()), repo.Top)
}

// A git hook that hangs must not outlive a cancel, or hold it up.
func TestGit_CancelStopsHooksToo(t *testing.T) {
	bin := t.TempDir()
	pidFile := filepath.Join(bin, "pid")
	fake := "#!/bin/sh\nsleep 30 &\necho $! > " + pidFile + ".tmp; mv " + pidFile + ".tmp " + pidFile + "\nwait\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o700)) //nolint:gosec // G306: the fake git must be executable
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(pidFile); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	begin := time.Now()

	_, err := workspace.Store{}.Open(ctx, t.TempDir())

	require.Error(t, err)
	assert.Less(t, time.Since(begin), 10*time.Second)
	data, err := os.ReadFile(pidFile) //nolint:gosec // G304: the test's own file
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil }, 5*time.Second, 20*time.Millisecond)
}
