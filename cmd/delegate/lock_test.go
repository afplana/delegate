package main

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const slowWorker = `touch started; while [ ! -e finish ]; do sleep 0.02; done; echo answer`

// waitForFile fails the test when path does not appear in time.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	require.Eventually(t, func() bool { _, err := os.Stat(path); return err == nil }, 10*time.Second, 10*time.Millisecond, path)
}

func TestResume_RefusesWhileTheWorktreeIsInUse(t *testing.T) {
	e := newResumeEnv(t)
	first := e.run(fakeWorker(`printf '` + askColour + `'`))
	require.Equal(t, "needs_input", first.Status)
	var wg sync.WaitGroup
	wg.Go(func() {
		_, res, _ := e.resume(fakeWorker(slowWorker), first.RunID, "--answer", "blue")
		assert.Equal(t, "ok", res.Status, res.Error)
	})
	waitForFile(t, filepath.Join(first.Workdir, "started"))

	code, second, _ := e.resume(fakeWorker(`touch second`), first.RunID, "--answer", "red")

	assert.Equal(t, 1, code)
	assert.Equal(t, "error", second.Status)
	assert.Contains(t, second.Error, "in use by another run")
	assert.NoFileExists(t, filepath.Join(first.Workdir, "second"))
	require.NoError(t, os.WriteFile(filepath.Join(first.Workdir, "finish"), nil, 0o600))
	wg.Wait()
	_, third, _ := e.resume(fakeWorker(`true`), first.RunID, "--answer", "red")
	assert.Contains(t, third.Error, "was already resumed", "the lock is released, and the finished resume counts")
}

func TestAsk_ContinueRefusesWhileTheWorktreeIsInUse(t *testing.T) {
	e := newResumeEnv(t)
	first := e.firstAsk(fakeWorker(`echo one`), "q")
	var wg sync.WaitGroup
	wg.Go(func() { e.ask(fakeWorker(slowWorker), "--continue", first.RunID, "--message", "two") })
	waitForFile(t, filepath.Join(first.Workdir, "started"))

	_, res, _ := e.ask(fakeWorker(`echo three`), "--continue", first.RunID, "--message", "three")

	assert.Contains(t, res.Error, "in use by another run")
	require.NoError(t, os.WriteFile(filepath.Join(first.Workdir, "finish"), nil, 0o600))
	wg.Wait()
}

func TestSaveResult_ReplacesTheFileInOneStep(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "result.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"status":"ok"}`), 0o600))
	before, err := os.Stat(path)
	require.NoError(t, err)

	require.NoError(t, saveResult(result{Status: "failed", LogDir: dir}))

	after, err := os.Stat(path)
	require.NoError(t, err)
	assert.False(t, os.SameFile(before, after), "a reader must never see half a file")
	assert.Contains(t, readFile(t, path), `"failed"`)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temporary file left")
}
