package workspace_test

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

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

	pgid, err := workspace.Root(t.Context(), t.TempDir()) // Root returns git's stdout

	require.NoError(t, err)
	assert.NotEqual(t, strconv.Itoa(syscall.Getpgrp()), pgid)
}
