package main

import (
	"bytes"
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

// A run whose log dir could not be created has no run of its own to name: the
// id may belong to the run it collided with.
func TestRunAndAsk_NoRunIDWithoutALogDir(t *testing.T) {
	e := newResumeEnv(t)
	state, err := stateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(state, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(state, "runs"), nil, 0o600))
	planFile := filepath.Join(t.TempDir(), "plan.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# Goal\nx\n# Steps\n1. x\n# Acceptance criteria\n- x\n"), 0o600))

	for _, args := range [][]string{
		{"run", "--repo", e.repo, "--profile", "fake", "--task", planFile},
		{"ask", "--repo", e.repo, "--profile", "fake", "--message", "ok?"},
	} {
		var stdout, stderr bytes.Buffer
		code := runCommands(t.Context(), args, &stdout, &stderr, withProfiles(fakeWorker("true")))
		res := decodeResult(t, &stdout, &stderr)

		assert.Equal(t, 1, code, args[0])
		assert.Equal(t, "error", res.Status, args[0])
		assert.Contains(t, res.Error, "create log dir", args[0])
		assert.Empty(t, res.RunID, args[0])
		assert.Empty(t, res.LogDir, args[0])
	}
}
