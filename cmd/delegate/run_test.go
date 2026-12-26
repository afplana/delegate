package main

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewRunID_HasEightHexSuffix(t *testing.T) {
	id := newRunID(time.Date(2026, 12, 21, 12, 15, 0, 0, time.UTC))

	assert.Regexp(t, regexp.MustCompile(`^\d{8}-\d{6}-[0-9a-f]{8}$`), id)
	assert.Equal(t, "20261221-121500-", id[:len("20261221-121500-")])
}

func TestNewRunID_SameSecondIdsAreDistinct(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 15, 0, 0, time.UTC)
	seen := make(map[string]bool, 1000)
	for range 1000 {
		id := newRunID(now)
		require.False(t, seen[id], "duplicate run id %s", id)
		seen[id] = true
	}
	assert.Len(t, seen, 1000)
}

func TestCreateRunDir_CreatesMissingParent(t *testing.T) {
	runsDir := filepath.Join(t.TempDir(), "state", "runs")

	dir, err := createRunDir(runsDir, "20261221-121500-1a2b3c4d")

	require.NoError(t, err)
	assert.Equal(t, filepath.Join(runsDir, "20261221-121500-1a2b3c4d"), dir)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
}

func TestCreateRunDir_CollisionFailsAndKeepsFiles(t *testing.T) {
	runsDir := t.TempDir()
	const id = "20261221-121500-1a2b3c4d"
	dir, err := createRunDir(runsDir, id)
	require.NoError(t, err)
	keep := filepath.Join(dir, "stdout.log")
	require.NoError(t, os.WriteFile(keep, []byte("first run\n"), 0o600))

	_, err = createRunDir(runsDir, id)

	require.Error(t, err)
	assert.Contains(t, err.Error(), id)
	assert.Contains(t, err.Error(), "collided")
	got, err := os.ReadFile(keep)
	require.NoError(t, err)
	assert.Equal(t, "first run\n", string(got))
}
