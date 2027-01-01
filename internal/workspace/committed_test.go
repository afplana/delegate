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

// A new worktree would hold other bytes than the checkout.
func TestIsCommitted_ConvertedOnCheckout(t *testing.T) {
	for _, attr := range []string{"filter=x", "working-tree-encoding=UTF-16LE"} {
		t.Run(attr, func(t *testing.T) {
			dir := gittest.InitRepo(t)
			repo, err := workspace.Store{}.Open(t.Context(), dir)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("README.md "+attr+"\n"), 0o600))

			assert.False(t, repo.IsCommitted(t.Context(), "README.md"))
		})
	}
}
