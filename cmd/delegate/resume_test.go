package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afplana/delegate/internal/acp/acptest"
	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const askColour = "<delegate-question>Which colour?</delegate-question>"

// resumeEnv is one repo and state dir shared by a `run` and its resumes.
type resumeEnv struct {
	t    *testing.T
	repo string
}

func newResumeEnv(t *testing.T) resumeEnv {
	t.Helper()
	t.Setenv("DELEGATE_RUN_ID", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	return resumeEnv{t: t, repo: gittest.InitRepo(t)}
}

func decodeResult(t *testing.T, stdout, stderr *bytes.Buffer) result {
	t.Helper()
	var res result
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &res), "stdout: %s\nstderr: %s", stdout.String(), stderr.String())
	return res
}

// run starts a run with the "fake" profile and returns its result.
func (e resumeEnv) run(profiles map[string]runner.Profile, extraArgs ...string) result {
	e.t.Helper()
	task := filepath.Join(e.t.TempDir(), "plan.md")
	require.NoError(e.t, os.WriteFile(task, []byte(validPlan), 0o600))
	var stdout, stderr bytes.Buffer
	args := append([]string{"run", "--task", task, "--repo", e.repo, "--profile", "fake"}, extraArgs...)
	runCommands(e.t.Context(), args, &stdout, &stderr, withProfiles(profiles))
	return decodeResult(e.t, &stdout, &stderr)
}

// resume runs `delegate resume args...` and returns the exit code, the result
// line (zero when nothing was printed) and stderr.
func (e resumeEnv) resume(profiles map[string]runner.Profile, args ...string) (int, result, string) {
	e.t.Helper()
	var stdout, stderr bytes.Buffer
	code := runCommands(e.t.Context(), append([]string{"resume"}, args...), &stdout, &stderr, withProfiles(profiles))
	var res result
	if stdout.Len() > 0 {
		res = decodeResult(e.t, &stdout, &stderr)
	}
	return code, res, stderr.String()
}

// askingACP is the first turn: the worker writes a.txt and asks a question.
func askingACP(t *testing.T) map[string]runner.Profile {
	t.Helper()
	return acpWorker(t, acptest.Script{
		WriteFile: "a.txt",
		Chunks:    []string{"Need an answer.\n" + askColour + "\n<delegate-summary>\nStopped at a.txt\n</delegate-summary>\n"},
	})
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func TestResume_ACPContinuesTheSameSessionInTheSameWorktree(t *testing.T) {
	e := newResumeEnv(t)
	first := e.run(askingACP(t))
	require.Equal(t, "needs_input", first.Status)
	assert.FileExists(t, filepath.Join(first.LogDir, "session.json"))
	assert.FileExists(t, filepath.Join(first.LogDir, "plan.md"))

	profiles := acpWorker(t, acptest.Script{
		Resume:    "resume",
		WriteFile: "b.txt",
		Chunks:    []string{"<delegate-summary>\nAdded b.txt\n</delegate-summary>\n"},
	})
	code, res, stderr := e.resume(profiles, first.RunID, "--answer", "blue")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, "ok", res.Status)
	assert.NotEqual(t, first.RunID, res.RunID)
	assert.Equal(t, first.RunID, res.ResumedFrom)
	assert.True(t, res.ResumedSession)
	assert.Equal(t, "fake", res.Profile)
	assert.Equal(t, first.Workdir, res.Workdir)
	assert.Equal(t, first.Branch, res.Branch)
	assert.Equal(t, first.Base, res.Base)
	assert.Equal(t, []string{"a.txt", "b.txt"}, res.FilesChanged, "the diff covers the whole chain")
	assert.Equal(t, "Added b.txt", res.Summary)

	transcript := readFile(t, filepath.Join(res.LogDir, "acp.jsonl"))
	assert.Contains(t, transcript, `session/resume`)
	assert.NotContains(t, transcript, `session/new`)
	assert.Contains(t, transcript, "The planner answers your question:")
	assert.Contains(t, transcript, "blue")
	assert.NotContains(t, readFile(t, filepath.Join(res.LogDir, "prompt.md")), "# Goal", "the session already has the plan")
	for _, dir := range []string{first.LogDir, res.LogDir} {
		assert.FileExists(t, filepath.Join(dir, "session.json"))
		assert.FileExists(t, filepath.Join(dir, "plan.md"))
	}
}

func TestResume_FallsBackToANewSessionWithTheFullPrompt(t *testing.T) {
	e := newResumeEnv(t)
	first := e.run(askingACP(t))
	require.Equal(t, "needs_input", first.Status)

	profiles := acpWorker(t, acptest.Script{
		WriteFile: "b.txt",
		Chunks:    []string{"<delegate-summary>\nAdded b.txt\n</delegate-summary>\n"},
	})
	code, res, stderr := e.resume(profiles, first.RunID, "--answer", "blue")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, "ok", res.Status)
	assert.False(t, res.ResumedSession)
	assert.Equal(t, first.RunID, res.ResumedFrom)
	assert.Equal(t, []string{"a.txt", "b.txt"}, res.FilesChanged)
	assert.Equal(t, 1, strings.Count(stderr, "could not resume the agent session ("), stderr)
	assert.Contains(t, stderr, "(the agent supports neither session/resume nor session/load)")
	assert.Contains(t, stderr, "starting a new session with the full plan")

	prompt := readFile(t, filepath.Join(res.LogDir, "prompt.md"))
	assert.Contains(t, prompt, "Create new.txt", "the plan")
	assert.Contains(t, prompt, "Which colour?")
	assert.Contains(t, prompt, "blue")
	transcript := readFile(t, filepath.Join(res.LogDir, "acp.jsonl"))
	assert.Contains(t, transcript, "session/new")
	assert.Contains(t, transcript, "Which colour?")
}

func TestResume_ExecProfileGetsThePlanQuestionAndAnswer(t *testing.T) {
	e := newResumeEnv(t)
	first := e.run(fakeWorker(`touch a.txt; printf '<delegate-question>\nWhich colour?\n</delegate-question>\n'`))
	require.Equal(t, "needs_input", first.Status)

	code, res, stderr := e.resume(fakeWorker(`printf %s "$1" > seen.txt; printf '<delegate-summary>\nDone\n</delegate-summary>\n'`),
		first.RunID, "--answer", "blue")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, "ok", res.Status)
	assert.False(t, res.ResumedSession)
	assert.Equal(t, first.Workdir, res.Workdir)
	assert.Equal(t, []string{"a.txt", "seen.txt"}, res.FilesChanged)
	seen := readFile(t, filepath.Join(res.Workdir, "seen.txt"))
	assert.Contains(t, seen, "Create new.txt")
	assert.Contains(t, seen, "Which colour?")
	assert.Contains(t, seen, "blue")
	assert.Equal(t, seen, readFile(t, filepath.Join(res.LogDir, "prompt.md")))
	assert.NoFileExists(t, filepath.Join(res.LogDir, "session.json"))
}

func TestResume_VerifyDefaultsToTheOriginalCommandsAndFlagReplacesThem(t *testing.T) {
	ask := `printf '<delegate-question>\nWhich colour?\n</delegate-question>\n'`
	done := `printf '<delegate-summary>\nDone\n</delegate-summary>\n'`

	t.Run("default", func(t *testing.T) {
		e := newResumeEnv(t)
		first := e.run(fakeWorker(ask), "--verify", "echo one", "--verify", "echo two")
		require.Equal(t, "needs_input", first.Status)

		_, res, stderr := e.resume(fakeWorker(done), first.RunID, "--answer", "x")

		require.Len(t, res.Verify, 2, stderr)
		assert.Equal(t, "echo one", res.Verify[0].Cmd)
		assert.Equal(t, "echo two", res.Verify[1].Cmd)
	})
	t.Run("replaced", func(t *testing.T) {
		e := newResumeEnv(t)
		first := e.run(fakeWorker(ask), "--verify", "echo one")
		require.Equal(t, "needs_input", first.Status)

		_, res, stderr := e.resume(fakeWorker(done), first.RunID, "--answer", "x", "--verify", "echo three")

		require.Len(t, res.Verify, 1, stderr)
		assert.Equal(t, "echo three", res.Verify[0].Cmd)
	})
}

func TestResume_ARunThatAsksAgainCanBeResumedAgain(t *testing.T) {
	e := newResumeEnv(t)
	first := e.run(askingACP(t))
	require.Equal(t, "needs_input", first.Status)

	second := acpWorker(t, acptest.Script{Resume: "resume", Chunks: []string{"<delegate-question>And the size?</delegate-question>"}})
	_, mid, stderr := e.resume(second, first.RunID, "--answer", "blue")
	require.Equal(t, "needs_input", mid.Status, stderr)
	assert.Equal(t, "And the size?", mid.Question)

	third := acpWorker(t, acptest.Script{Resume: "resume", Chunks: []string{"<delegate-summary>\nDone\n</delegate-summary>\n"}})
	code, last, stderr := e.resume(third, mid.RunID, "--answer", "large")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, mid.RunID, last.ResumedFrom)
	assert.True(t, last.ResumedSession)
}

func TestResume_Refusals(t *testing.T) {
	ok := fakeWorker(`printf '<delegate-summary>\nDone\n</delegate-summary>\n'`)
	ask := fakeWorker(`printf '<delegate-question>\nWhich colour?\n</delegate-question>\n'`)

	tests := []struct {
		name    string
		prepare func(e resumeEnv) string // returns the run id to resume
		wantErr string
	}{
		{
			name: "a run that is not needs_input",
			prepare: func(e resumeEnv) string {
				return e.run(ok).RunID
			},
			wantErr: `has status "ok"`,
		},
		{
			name:    "unknown run",
			prepare: func(resumeEnv) string { return "20260101-000000-dead" },
			wantErr: "no run",
		},
		{
			name:    "path-like id",
			prepare: func(resumeEnv) string { return "../x" },
			wantErr: `no run "../x"`,
		},
		{
			name: "run already resumed",
			prepare: func(e resumeEnv) string {
				first := e.run(ask)
				_, again, _ := e.resume(ask, first.RunID, "--answer", "a")
				require.Equal(t, first.RunID, again.ResumedFrom)
				return first.RunID
			},
			wantErr: "already resumed by run",
		},
		{
			name: "workdir removed",
			prepare: func(e resumeEnv) string {
				first := e.run(ask)
				require.NoError(t, os.RemoveAll(first.Workdir))
				return first.RunID
			},
			wantErr: "is gone",
		},
		{
			name: "branch changed",
			prepare: func(e resumeEnv) string {
				first := e.run(ask)
				gittest.Run(t, first.Workdir, "checkout", "-b", "other")
				return first.RunID
			},
			wantErr: `is on branch "other"`,
		},
		{
			name: "no plan.md",
			prepare: func(e resumeEnv) string {
				first := e.run(ask)
				require.NoError(t, os.Remove(filepath.Join(first.LogDir, "plan.md")))
				return first.RunID
			},
			wantErr: "predates resume",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newResumeEnv(t)
			id := tt.prepare(e)

			code, res, stderr := e.resume(ask, id, "--answer", "blue")

			assert.Equal(t, 1, code, stderr)
			assert.Equal(t, "error", res.Status)
			assert.Contains(t, res.Error, tt.wantErr)
		})
	}
}

func TestResume_AlreadyResumedNamesTheRunToResumeInstead(t *testing.T) {
	e := newResumeEnv(t)
	ask := fakeWorker(`printf '<delegate-question>\nWhich colour?\n</delegate-question>\n'`)
	first := e.run(ask)
	_, second, _ := e.resume(ask, first.RunID, "--answer", "a")

	_, res, _ := e.resume(ask, first.RunID, "--answer", "b")

	assert.Contains(t, res.Error, "resume "+second.RunID+" instead")
}

func TestResume_AnErroredResumeDoesNotBlockTheRun(t *testing.T) {
	e := newResumeEnv(t)
	first := e.run(askingACP(t))
	require.Equal(t, "needs_input", first.Status)

	failing := acpWorker(t, acptest.Script{
		Resume: "resume",
		PromptError: &struct {
			Code    int
			Message string
		}{-32000, "boom"},
	})
	_, errored, stderr := e.resume(failing, first.RunID, "--answer", "blue")
	require.Equal(t, "error", errored.Status, stderr)

	working := acpWorker(t, acptest.Script{
		Resume:    "resume",
		WriteFile: "b.txt",
		Chunks:    []string{"<delegate-summary>\nAdded b.txt\n</delegate-summary>\n"},
	})
	code, res, stderr := e.resume(working, first.RunID, "--answer", "blue")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, "ok", res.Status)
	assert.Equal(t, first.RunID, res.ResumedFrom)
}

func TestResume_AlreadyResumedSaysWhatToDo(t *testing.T) {
	ask := fakeWorker(`printf '<delegate-question>\nWhich colour?\n</delegate-question>\n'`)
	done := fakeWorker(`printf '<delegate-summary>\nDone\n</delegate-summary>\n'`)

	t.Run("child finished", func(t *testing.T) {
		e := newResumeEnv(t)
		first := e.run(ask)
		_, child, stderr := e.resume(done, first.RunID, "--answer", "a")
		require.Equal(t, "ok", child.Status, stderr)

		_, res, _ := e.resume(ask, first.RunID, "--answer", "b")

		assert.Contains(t, res.Error, "(status ok)")
		assert.Contains(t, res.Error, "start a new run")
		assert.NotContains(t, res.Error, "resume "+child.RunID+" instead")
	})
	t.Run("child asked again", func(t *testing.T) {
		e := newResumeEnv(t)
		first := e.run(ask)
		_, child, stderr := e.resume(ask, first.RunID, "--answer", "a")
		require.Equal(t, "needs_input", child.Status, stderr)

		_, res, _ := e.resume(done, first.RunID, "--answer", "b")

		assert.Contains(t, res.Error, "resume "+child.RunID+" instead")
	})
}

func TestResume_RefusesInsideAWorker(t *testing.T) {
	e := newResumeEnv(t)
	ask := fakeWorker(`printf '<delegate-question>\nWhich colour?\n</delegate-question>\n'`)
	first := e.run(ask)
	t.Setenv("DELEGATE_RUN_ID", "outer")

	code, res, _ := e.resume(ask, first.RunID, "--answer", "blue")

	assert.Equal(t, 1, code)
	assert.Equal(t, "error", res.Status)
	assert.Contains(t, res.Error, "nested")
}

func TestResume_UsageErrorsExitTwo(t *testing.T) {
	e := newResumeEnv(t)
	ask := fakeWorker("true")

	for name, args := range map[string][]string{
		"no id":        {},
		"flag as id":   {"--answer", "x"},
		"no answer":    {"some-id"},
		"empty answer": {"some-id", "--answer", ""},
	} {
		t.Run(name, func(t *testing.T) {
			code, res, stderr := e.resume(ask, args...)

			assert.Equal(t, 2, code)
			assert.Empty(t, res.Status, "no result line for a usage error")
			assert.Contains(t, stderr, "usage: delegate resume")
		})
	}
}
