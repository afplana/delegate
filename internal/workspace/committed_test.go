package workspace_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/workspace"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsCommitted(t *testing.T) {
	dir := gittest.InitRepo(t)
	repo, err := workspace.Store{}.Open(t.Context(), dir)
	require.NoError(t, err)
	readme := filepath.Join(dir, "README.md")

	assert.True(t, repo.IsCommitted(t.Context(), "README.md"))
	assert.False(t, repo.IsCommitted(t.Context(), "missing.md"))

	require.NoError(t, os.WriteFile(readme, []byte("changed\n"), 0o600))
	assert.False(t, repo.IsCommitted(t.Context(), "README.md"), "edited")

	gittest.Run(t, dir, "add", "README.md")
	assert.False(t, repo.IsCommitted(t.Context(), "README.md"), "staged, not committed")
}
