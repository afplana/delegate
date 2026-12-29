package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/acp/acptest"
	"github.com/afplana/delegate/internal/fan"
	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cancelWhen returns a context that is canceled, as Ctrl-C does, once a
// worktree in state has a file called marker.
func cancelWhen(t *testing.T, state, marker string) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil {
			if found, _ := filepath.Glob(filepath.Join(state, "delegate", "worktrees", "*", marker)); len(found) > 0 {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return ctx
}

// runCanceledWhen runs `delegate run` and cancels it once the worktree has a
// file called marker.
func runCanceledWhen(t *testing.T, marker string, profiles map[string]runner.Profile, extraArgs ...string) (int, result) {
	t.Helper()
	t.Setenv("DELEGATE_RUN_ID", "")
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	repo := gittest.InitRepo(t)
	task := filepath.Join(t.TempDir(), "plan.md")
	require.NoError(t, os.WriteFile(task, []byte(validPlan), 0o600))
	ctx := cancelWhen(t, state, marker)

	var stdout, stderr bytes.Buffer
	args := append([]string{"run", "--task", task, "--repo", repo, "--profile", "fake"}, extraArgs...)
	code := runCommands(ctx, args, &stdout, &stderr, withProfiles(profiles))
	require.Error(t, ctx.Err(), "the run ended before it was canceled")
	res := decodeResult(t, &stdout, &stderr)
	assert.JSONEq(t, stdout.String(), readFile(t, filepath.Join(res.LogDir, "result.json")))
	return code, res
}

func TestRun_CanceledWorkerKeepsItsChanges(t *testing.T) {
	tests := []struct {
		name     string
		profiles map[string]runner.Profile
	}{
		{name: "exec", profiles: fakeWorker(`echo partial; echo x > new.txt; sleep 30`)},
		{name: "acp", profiles: acpWorker(t, acptest.Script{WriteFile: "new.txt", Chunks: []string{"partial"}, WaitForCancel: true})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, res := runCanceledWhen(t, "new.txt", tt.profiles, "--verify", "touch verified")

			assert.Equal(t, 1, code)
			assert.Equal(t, "error", res.Status)
			assert.Equal(t, "canceled before the worker finished", res.Error)
			assert.Equal(t, []string{"new.txt"}, res.FilesChanged)
			assert.Contains(t, res.Diffstat, "1 file changed")
			assert.Equal(t, "partial", res.Summary)
			assert.Empty(t, res.Verify, "no check starts after a cancel")
			assert.NoFileExists(t, filepath.Join(res.Workdir, "verified"))
		})
	}
}

func TestAsk_CanceledKeepsItsReasonAndPartialAnswer(t *testing.T) {
	t.Setenv("DELEGATE_RUN_ID", "")
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	ctx := cancelWhen(t, state, "started")

	var stdout, stderr bytes.Buffer
	code := runCommands(ctx, []string{"ask", "--message", "why?", "--repo", gittest.InitRepo(t), "--profile", "fake"},
		&stdout, &stderr, withProfiles(fakeWorker(`echo partial; touch started; sleep 30`)))
	require.Error(t, ctx.Err(), "the ask ended before it was canceled")

	res := decodeResult(t, &stdout, &stderr)
	assert.Equal(t, 1, code)
	assert.Equal(t, "error", res.Status)
	assert.Equal(t, "canceled before the worker finished", res.Error)
	assert.Equal(t, "partial", res.Answer)
}

func TestRun_CanceledDuringVerifyIsNotOK(t *testing.T) {
	code, res := runCanceledWhen(t, "checking", fakeWorker(`echo x > new.txt`),
		"--verify", "true", "--verify", "touch checking; sleep 30", "--verify", "touch third")

	assert.Equal(t, 1, code)
	assert.Equal(t, "error", res.Status)
	assert.Equal(t, "canceled during --verify; the worker had finished", res.Error)
	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, []string{"new.txt"}, res.FilesChanged)
	require.Len(t, res.Verify, 3, "resume repeats this list, so it stays complete")
	assert.Equal(t, 0, res.Verify[0].Exit)
	assert.Equal(t, -1, res.Verify[1].Exit)
	assert.Equal(t, verifyResult{Cmd: "touch third", Exit: -1, Tail: "not run: canceled"}, res.Verify[2])
	assert.NoFileExists(t, filepath.Join(res.Workdir, "third"))
}

func TestRun_CanceledDuringVerifyKeepsTheWorkersOwnStatus(t *testing.T) {
	for want, script := range map[string]string{
		"needs_input": `printf '<delegate-question>\nWhich?\n</delegate-question>\n'`,
		"failed":      `exit 3`,
	} {
		t.Run(want, func(t *testing.T) {
			_, res := runCanceledWhen(t, "checking", fakeWorker(script), "--verify", "touch checking; sleep 30")

			assert.Equal(t, want, res.Status)
			assert.Empty(t, res.Error)
			require.Len(t, res.Verify, 1)
			assert.Equal(t, -1, res.Verify[0].Exit)
		})
	}
}

func TestCanceled_ATimeoutStaysATimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.True(t, workerCanceled(ctx, runner.Result{ExitCode: -1}, nil))
	assert.False(t, workerCanceled(ctx, runner.Result{ExitCode: -1, TimedOut: true}, nil))
	assert.False(t, workerCanceled(ctx, runner.Result{ExitCode: 3}, nil))
	assert.False(t, workerCanceled(t.Context(), runner.Result{ExitCode: -1}, nil))
	assert.True(t, checksCutShort(ctx, []runner.VerifyResult{{Exit: 0}, {Exit: -1}}))
	assert.False(t, checksCutShort(ctx, []runner.VerifyResult{{Exit: -1, TimedOut: true}}))
	assert.False(t, checksCutShort(ctx, []runner.VerifyResult{{Exit: 0}}), "every check had finished")
	assert.False(t, checksCutShort(ctx, nil))
}

// writerFunc is a stdout that runs a function on each write.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// Ctrl-C on `delegate run | jq` also ends jq; writing to the closed pipe then
// kills delegate, so the result must be on disk by that time.
func TestEmit_SavesTheResultBeforePrintingIt(t *testing.T) {
	dir := t.TempDir()
	saved := false
	stdout := writerFunc(func(p []byte) (int, error) {
		_, err := os.Stat(filepath.Join(dir, "result.json"))
		saved = err == nil
		return len(p), nil
	})

	emit(result{Status: "ok", LogDir: dir}, stdout, io.Discard)

	assert.True(t, saved)
}

func TestRunSlices_CanceledSlicesNeverStart(t *testing.T) {
	t.Setenv("DELEGATE_RUN_ID", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	m := fan.Manifest{Group: "g", Parallel: 8, Slices: make([]fan.Slice, 40)}

	for _, res := range runSlices(ctx, m, "", false, withProfiles(fakeWorker("true")), io.Discard) {
		assert.Equal(t, "canceled before start", res.Error)
	}
}

func TestShutdownContext_StopsOnEverySignalThatWouldKillDelegate(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			if signal.Ignored(sig) {
				t.Skip("ignored by the parent process, e.g. nohup")
			}
			ctx, stop := shutdownContext(t.Context())
			defer stop()

			require.NoError(t, syscall.Kill(os.Getpid(), sig))

			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the signal did not cancel the context")
			}
		})
	}
}
