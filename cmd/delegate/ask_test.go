package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afplana/delegate/internal/acp"
	"github.com/afplana/delegate/internal/acp/acptest"
	"github.com/afplana/delegate/internal/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ask runs `delegate ask args...` and returns the exit code, the result line
// (zero when nothing was printed) and stderr.
func (e resumeEnv) ask(profiles map[string]runner.Profile, args ...string) (int, result, string) {
	e.t.Helper()
	var stdout, stderr bytes.Buffer
	full := append([]string{"ask"}, args...)
	code := runCommands(e.t.Context(), full, &stdout, &stderr, withProfiles(profiles))
	var res result
	if stdout.Len() > 0 {
		res = decodeResult(e.t, &stdout, &stderr)
	}
	return code, res, stderr.String()
}

// firstAsk starts a conversation with the "fake" profile.
func (e resumeEnv) firstAsk(profiles map[string]runner.Profile, message string) result {
	e.t.Helper()
	code, res, stderr := e.ask(profiles, "--repo", e.repo, "--profile", "fake", "--message", message)
	require.Equal(e.t, 0, code, stderr)
	require.Equal(e.t, "ok", res.Status, res.Error)
	return res
}

func TestAsk_ACPAnswersReadOnly(t *testing.T) {
	e := newResumeEnv(t)
	profiles := acpWorker(t, acptest.Script{Chunks: []string{"1. Looks fine.\n"}})

	code, res, stderr := e.ask(profiles, "--repo", e.repo, "--profile", "fake", "--message", "Is X a good idea?")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, "ok", res.Status)
	assert.Equal(t, "ask", res.Kind)
	assert.Equal(t, "1. Looks fine.", res.Answer)
	assert.Empty(t, res.Summary)
	assert.Empty(t, res.Question)
	assert.Empty(t, res.ContinuedFrom)
	assert.Empty(t, res.FilesChanged)
	assert.Equal(t, "Is X a good idea?", readFile(t, filepath.Join(res.LogDir, "question.md")))
	assert.NoFileExists(t, filepath.Join(res.LogDir, "plan.md"))
	assert.FileExists(t, filepath.Join(res.LogDir, "session.json"))
	assert.Contains(t, readFile(t, filepath.Join(res.LogDir, "prompt.md")), "Is X a good idea?")
	assert.NotEqual(t, e.repo, res.Workdir, "an ask never works in the user's repo")
}

func TestAsk_QuestionFile(t *testing.T) {
	e := newResumeEnv(t)
	profiles := acpWorker(t, acptest.Script{Chunks: []string{"fine"}})
	file := filepath.Join(t.TempDir(), "q.md")
	require.NoError(t, os.WriteFile(file, []byte("From a file\n"), 0o600))

	code, res, stderr := e.ask(profiles, "--repo", e.repo, "--profile", "fake", "--question", file)

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, "From a file", readFile(t, filepath.Join(res.LogDir, "question.md")))
}

func TestAsk_ContinueResumesTheSameSession(t *testing.T) {
	e := newResumeEnv(t)
	first := e.firstAsk(acpWorker(t, acptest.Script{Chunks: []string{"first answer"}}), "first question")

	profiles := acpWorker(t, acptest.Script{Resume: "resume", Chunks: []string{"second answer"}})
	code, res, stderr := e.ask(profiles, "--continue", first.RunID, "--message", "but what about Y?")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, "ask", res.Kind)
	assert.Equal(t, "second answer", res.Answer)
	assert.Equal(t, first.RunID, res.ContinuedFrom)
	assert.True(t, res.ResumedSession)
	assert.Equal(t, first.Workdir, res.Workdir)
	assert.Equal(t, first.Profile, res.Profile)
	transcript := readFile(t, filepath.Join(res.LogDir, "acp.jsonl"))
	assert.Contains(t, transcript, "session/resume")
	assert.NotContains(t, transcript, "session/new")
	assert.Contains(t, transcript, "Follow-up from the planner:")
	assert.Contains(t, transcript, "but what about Y?")
	assert.NotContains(t, transcript, "first question", "the session already has the conversation")
	assert.Equal(t, "but what about Y?", readFile(t, filepath.Join(res.LogDir, "question.md")))
}

func TestAsk_ContinueFallsBackToTheReplayPrompt(t *testing.T) {
	e := newResumeEnv(t)
	first := e.firstAsk(acpWorker(t, acptest.Script{Chunks: []string{"first answer"}}), "first question")
	// The agent no longer knows this session: session/resume fails with -32002.
	require.NoError(t, os.WriteFile(filepath.Join(first.LogDir, "session.json"), []byte(`{"session_id":"gone"}`), 0o600))

	profiles := acpWorker(t, acptest.Script{Resume: "resume", Chunks: []string{"second answer"}})
	code, res, stderr := e.ask(profiles, "--continue", first.RunID, "--message", "follow-up")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, "second answer", res.Answer)
	assert.False(t, res.ResumedSession)
	assert.Contains(t, stderr, "could not resume the agent session")
	prompt := readFile(t, filepath.Join(res.LogDir, "prompt.md"))
	assert.Contains(t, prompt, "first question")
	assert.Contains(t, prompt, "first answer")
	assert.Contains(t, prompt, "follow-up")
	assert.Contains(t, readFile(t, filepath.Join(res.LogDir, "acp.jsonl")), "session/new")
}

func TestAsk_ExecContinueReplaysEveryEarlierTurn(t *testing.T) {
	e := newResumeEnv(t)
	first := e.firstAsk(fakeWorker(`printf 'answer one'`), "question one")
	code, second, stderr := e.ask(fakeWorker(`printf 'answer two'`), "--continue", first.RunID, "--message", "question two")
	require.Equal(t, 0, code, stderr)
	assert.Equal(t, "answer two", second.Answer)
	assert.NoFileExists(t, filepath.Join(first.LogDir, "session.json"))

	code, third, stderr := e.ask(fakeWorker(`printf 'answer three'`), "--continue", second.RunID, "--message", "question three")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, second.RunID, third.ContinuedFrom)
	assert.Equal(t, first.Workdir, third.Workdir)
	prompt := readFile(t, filepath.Join(third.LogDir, "prompt.md"))
	for _, want := range []string{"question one", "answer one", "question two", "answer two", "question three"} {
		assert.Contains(t, prompt, want)
	}
	assert.Less(t, bytes.Index([]byte(prompt), []byte("question one")), bytes.Index([]byte(prompt), []byte("question two")), "oldest turn first")
}

func TestAsk_EditRequestIsDenied(t *testing.T) {
	e := newResumeEnv(t)
	profiles := acpWorker(t, acptest.Script{
		Permissions: []acptest.PermissionAsk{{Kind: "edit", Path: "x.txt"}},
		Chunks:      []string{"answer"},
	})

	code, res, stderr := e.ask(profiles, "--repo", e.repo, "--profile", "fake", "--message", "q")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, "ok", res.Status)
	require.Len(t, res.Denied, 1)
	assert.Equal(t, acp.Denial{Tool: "Write x.txt", Input: "x.txt", Reason: "read-only: ask does not change files"}, res.Denied[0])
	assert.Empty(t, res.FilesChanged)
	assert.NoFileExists(t, filepath.Join(res.Workdir, "x.txt"))
}

func TestAsk_WarnsWhenFilesChanged(t *testing.T) {
	e := newResumeEnv(t)

	code, res, stderr := e.ask(fakeWorker(`touch oops.txt; printf 'answer'`), "--repo", e.repo, "--profile", "fake", "--message", "q")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, []string{"oops.txt"}, res.FilesChanged)
	assert.Contains(t, stderr, "delegate: ask changed files despite read-only: oops.txt")
}

func TestAsk_EmptyAnswerIsFailed(t *testing.T) {
	cursorJSON := fakeWorker(`printf '{"result":"","usage":{"inputTokens":7}}'`)
	p := cursorJSON["fake"]
	p.Parse = runner.ParseCursorJSON
	cursorJSON["fake"] = p

	tests := []struct {
		name     string
		profiles map[string]runner.Profile
	}{
		{name: "no output", profiles: fakeWorker(`true`)},
		{name: "only whitespace", profiles: fakeWorker(`printf ' \n\n'`)},
		{name: "empty reply in the CLI's JSON", profiles: cursorJSON},
		{name: "no message over ACP", profiles: acpWorker(t, acptest.Script{})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newResumeEnv(t)

			code, res, _ := e.ask(tt.profiles, "--repo", e.repo, "--profile", "fake", "--message", "q")

			assert.Equal(t, 1, code)
			assert.Equal(t, "failed", res.Status)
			assert.Equal(t, 0, res.ExitCode)
			assert.Contains(t, res.Error, "without an answer")
			assert.Empty(t, res.Answer)
		})
	}
}

// Seen for real: Claude Code that is not logged in prints this and exits 1.
func TestAsk_ACrashIsAnErrorNotAnAnswer(t *testing.T) {
	claudeJSON := fakeWorker(`printf '{"is_error":true,"result":"Not logged in · Please run /login","usage":{"input_tokens":7}}'; exit 1`)
	p := claudeJSON["fake"]
	p.Parse = runner.ParseClaudeJSON
	claudeJSON["fake"] = p

	tests := []struct {
		name      string
		profiles  map[string]runner.Profile
		wantExit  int
		wantError string
		wantUsage bool
		wantLog   string
	}{
		{"Claude JSON", claudeJSON, 1, "Not logged in · Please run /login", true, "is_error"},
		{"plain text", fakeWorker(`echo "please log in"; exit 2`), 2, "please log in", false, "please log in"},
		{"no output", fakeWorker(`exit 3`), 3, "exited with code 3", false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newResumeEnv(t)
			var stdout, stderr bytes.Buffer

			code := runCommands(t.Context(), []string{"ask", "--repo", e.repo, "--profile", "fake", "--message", "q"}, &stdout, &stderr, withProfiles(tt.profiles))

			res := decodeResult(t, &stdout, &stderr)
			assert.Equal(t, 1, code)
			assert.Equal(t, "failed", res.Status)
			assert.Equal(t, tt.wantExit, res.ExitCode)
			assert.Contains(t, res.Error, tt.wantError)
			assert.NotContains(t, stdout.String(), `"answer"`)
			assert.Equal(t, tt.wantUsage, res.Usage != nil)
			assert.Contains(t, readFile(t, filepath.Join(res.LogDir, "stdout.log")), tt.wantLog)
			if tt.wantLog == "" {
				assert.Contains(t, res.Error, "log_dir", "where to look next")
			}
		})
	}
}

func TestAsk_OtherFailuresKeepWhatTheReviewerSaid(t *testing.T) {
	tests := []struct {
		name       string
		profiles   map[string]runner.Profile
		wantStatus string
	}{
		{"timeout", fakeWorker(`echo partial; sleep 5`), "timeout"},
		{"other stop reason", acpWorker(t, acptest.Script{Chunks: []string{"partial"}, StopReason: "max_tokens"}), "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newResumeEnv(t)

			_, res, _ := e.ask(tt.profiles, "--repo", e.repo, "--profile", "fake", "--message", "q", "--timeout", "1s")

			assert.Equal(t, tt.wantStatus, res.Status)
			assert.Equal(t, "partial", res.Answer)
			assert.Empty(t, res.Error)
		})
	}
}

func TestRun_ACrashKeepsItsSummaryWithoutError(t *testing.T) {
	e := newResumeEnv(t)

	res := e.run(fakeWorker(`echo "please log in"; exit 2`))

	assert.Equal(t, "failed", res.Status)
	assert.Equal(t, 2, res.ExitCode)
	assert.Equal(t, "please log in", res.Summary)
	assert.Empty(t, res.Error)
}

func TestAsk_ContinueRefusals(t *testing.T) {
	ok := fakeWorker(`printf '<delegate-summary>\nDone\n</delegate-summary>\n'`)

	t.Run("a normal run", func(t *testing.T) {
		e := newResumeEnv(t)
		run := e.run(ok)

		code, res, stderr := e.ask(ok, "--continue", run.RunID, "--message", "x")

		assert.Equal(t, 1, code, stderr)
		assert.Equal(t, "error", res.Status)
		assert.Contains(t, res.Error, "is not a finished ask")
	})
	t.Run("an ask that did not finish", func(t *testing.T) {
		e := newResumeEnv(t)
		failed := e.firstAsk(fakeWorker(`printf 'a'`), "q")
		require.NoError(t, os.WriteFile(filepath.Join(failed.LogDir, "result.json"),
			[]byte(`{"run_id":"`+failed.RunID+`","kind":"ask","status":"failed"}`), 0o600))

		_, res, _ := e.ask(ok, "--continue", failed.RunID, "--message", "x")

		assert.Equal(t, "error", res.Status)
		assert.Contains(t, res.Error, "is not a finished ask")
	})
	t.Run("unknown run", func(t *testing.T) {
		e := newResumeEnv(t)

		code, res, _ := e.ask(ok, "--continue", "20260101-000000-dead", "--message", "x")

		assert.Equal(t, 1, code)
		assert.Equal(t, "error", res.Status)
		assert.Contains(t, res.Error, "no run")
	})
	t.Run("path-like id", func(t *testing.T) {
		e := newResumeEnv(t)

		_, res, _ := e.ask(ok, "--continue", "../x", "--message", "x")

		assert.Contains(t, res.Error, `no run "../x"`)
	})
}

func TestAsk_UsageErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "profile with continue", args: []string{"--continue", "abc", "--profile", "fake", "--message", "x"}},
		{name: "repo with continue", args: []string{"--continue", "abc", "--repo", ".", "--message", "x"}},
		{name: "facts with continue", args: []string{"--continue", "abc", "--facts", "--message", "x"}},
		{name: "include-dirty with continue", args: []string{"--continue", "abc", "--include-dirty", "--message", "x"}},
		{name: "both question and message", args: []string{"--question", "q.md", "--message", "x"}},
		{name: "neither", args: []string{"--profile", "fake"}},
		{name: "stray argument", args: []string{"--message", "x", "extra"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newResumeEnv(t)

			code, res, stderr := e.ask(fakeWorker(`printf a`), tt.args...)

			assert.Equal(t, 2, code)
			assert.Empty(t, res.RunID, "no result line on a usage error")
			assert.Contains(t, stderr, "usage: delegate ask")
		})
	}
}

func TestAsk_RefusesInsideAWorker(t *testing.T) {
	e := newResumeEnv(t)
	t.Setenv("DELEGATE_RUN_ID", "outer-run")

	code, res, stderr := e.ask(fakeWorker(`printf a`), "--repo", e.repo, "--profile", "fake", "--message", "x")

	assert.Equal(t, 1, code, stderr)
	assert.Equal(t, "error", res.Status)
	assert.Contains(t, res.Error, "nested delegate ask inside run outer-run")
}

// echoPrompt answers with the prompt it got.
const echoPrompt = `printf %s "$1"`

func TestAsk_FactsSendsItsOwnContract(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		want, not string
		facts     bool
	}{
		{name: "facts", args: []string{"--facts"}, want: runner.FactsContract, not: runner.AskContract, facts: true},
		{name: "default is a review", want: runner.AskContract, not: runner.FactsContract},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newResumeEnv(t)
			args := append([]string{"--repo", e.repo, "--profile", "fake", "--message", "Which functions lock?"}, tt.args...)

			code, res, stderr := e.ask(fakeWorker(echoPrompt), args...)

			assert.Equal(t, 0, code, stderr)
			assert.Equal(t, tt.facts, res.Facts)
			prompt := readFile(t, filepath.Join(res.LogDir, "prompt.md"))
			assert.Equal(t, tt.want+"# Question\nWhich functions lock?", prompt)
			assert.NotContains(t, prompt, tt.not)
			assert.Contains(t, res.Answer, "Which functions lock?")
		})
	}
}

func TestAsk_ContinueKeepsTheMode(t *testing.T) {
	e := newResumeEnv(t)
	code, first, stderr := e.ask(fakeWorker(echoPrompt), "--repo", e.repo, "--profile", "fake", "--facts", "--message", "one")
	require.Equal(t, 0, code, stderr)

	code, second, stderr := e.ask(fakeWorker(echoPrompt), "--continue", first.RunID, "--message", "two")
	require.Equal(t, 0, code, stderr)
	code, third, stderr := e.ask(fakeWorker(echoPrompt), "--continue", second.RunID, "--message", "three")
	require.Equal(t, 0, code, stderr)

	for _, res := range []result{second, third} {
		assert.True(t, res.Facts)
		prompt := readFile(t, filepath.Join(res.LogDir, "prompt.md"))
		assert.True(t, strings.HasPrefix(prompt, runner.FactsContract), prompt)
		assert.NotContains(t, prompt, runner.AskContract)
	}
}

func TestAsk_AFactsSessionThatIsGoneIsReplayedAsFacts(t *testing.T) {
	e := newResumeEnv(t)
	_, first, stderr := e.ask(acpWorker(t, acptest.Script{Chunks: []string{"a"}}),
		"--repo", e.repo, "--profile", "fake", "--facts", "--message", "one")
	require.Equal(t, "ok", first.Status, stderr)
	require.NoError(t, os.WriteFile(filepath.Join(first.LogDir, "session.json"), []byte(`{"session_id":"gone"}`), 0o600))

	_, res, stderr := e.ask(acpWorker(t, acptest.Script{Resume: "resume", Chunks: []string{"b"}}), "--continue", first.RunID, "--message", "two")

	assert.Equal(t, "ok", res.Status, stderr)
	assert.False(t, res.ResumedSession)
	assert.True(t, strings.HasPrefix(readFile(t, filepath.Join(res.LogDir, "prompt.md")), runner.FactsContract))
}

func TestAsk_AResumedSessionIsRemindedOfTheMode(t *testing.T) {
	for _, facts := range []bool{true, false} {
		t.Run(fmt.Sprintf("facts %t", facts), func(t *testing.T) {
			e := newResumeEnv(t)
			_, first, stderr := e.ask(acpWorker(t, acptest.Script{Chunks: []string{"a"}}),
				"--repo", e.repo, "--profile", "fake", fmt.Sprintf("--facts=%t", facts), "--message", "one")
			require.Equal(t, "ok", first.Status, stderr)

			profiles := acpWorker(t, acptest.Script{Resume: "resume", Chunks: []string{"b"}})
			_, res, stderr := e.ask(profiles, "--continue", first.RunID, "--message", "two")

			assert.True(t, res.ResumedSession, stderr)
			want := "Follow-up from the planner:\ntwo\n\nStay read-only."
			if facts {
				want += " Answer only the question: facts from the code, no advice."
			}
			assert.Equal(t, want, readFile(t, filepath.Join(res.LogDir, "prompt.md")))
		})
	}
}

func TestAsk_SaysWhenItCannotSeeUncommittedChanges(t *testing.T) {
	const warning = "uncommitted or untracked files"
	e := newResumeEnv(t)
	args := []string{"--repo", e.repo, "--profile", "fake", "--message", "q"}
	profiles := fakeWorker(`ls`)

	_, clean, stderr := e.ask(profiles, args...)
	assert.False(t, clean.Dirty)
	assert.NotContains(t, stderr, warning)

	require.NoError(t, os.WriteFile(filepath.Join(e.repo, "draft.txt"), []byte("x"), 0o600))
	code, res, stderr := e.ask(profiles, args...)

	assert.Equal(t, 0, code)
	assert.True(t, res.Dirty)
	assert.NotContains(t, res.Answer, "draft.txt")
	assert.Contains(t, stderr, warning)
	assert.Contains(t, stderr, res.Base)

	code, next, stderr := e.ask(profiles, "--continue", res.RunID, "--message", "q2")

	assert.Equal(t, 0, code)
	assert.True(t, next.Dirty, "the follow-up does not see them either")
	assert.Contains(t, stderr, warning)
}

func TestAsk_IncludeDirtyShowsUncommittedWork(t *testing.T) {
	e := newResumeEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(e.repo, "README.md"), []byte("edited\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(e.repo, "draft.txt"), []byte("draft\n"), 0o600))
	show := fakeWorker(`cat README.md draft.txt; printf %s "$1"`)

	code, first, stderr := e.ask(show, "--repo", e.repo, "--profile", "fake", "--include-dirty", "--message", "q")
	require.Equal(t, 0, code, stderr)
	require.NoError(t, os.WriteFile(filepath.Join(e.repo, "draft.txt"), []byte("later\n"), 0o600))
	code, second, stderr2 := e.ask(show, "--continue", first.RunID, "--message", "q2")
	require.Equal(t, 0, code, stderr2)

	assert.NotContains(t, stderr+stderr2, "uncommitted")
	for _, res := range []result{first, second} {
		assert.Contains(t, res.Answer, "edited\ndraft\n", "a follow-up keeps the copy")
		assert.Contains(t, res.Answer, "`git diff HEAD` shows them")
		assert.True(t, res.Dirty)
		assert.NotEmpty(t, res.Snapshot)
		assert.Empty(t, res.FilesChanged, "the copied files are not the reviewer's changes")
	}
	assert.Equal(t, first.Snapshot, second.Snapshot)
}

func TestAsk_IncludeDirtyOnACleanRepoIsAPlainAsk(t *testing.T) {
	e := newResumeEnv(t)

	code, res, stderr := e.ask(fakeWorker(echoPrompt), "--repo", e.repo, "--profile", "fake", "--include-dirty", "--message", "q")

	assert.Equal(t, 0, code, stderr)
	assert.Empty(t, res.Snapshot)
	assert.NotContains(t, res.Answer, "git diff HEAD")
}

func TestClean_RemovesTheCopyOfUncommittedWorkUnlessItChanged(t *testing.T) {
	for name, script := range map[string]string{"untouched": "echo a", "changed": "echo a; echo more >> draft.txt"} {
		t.Run(name, func(t *testing.T) {
			e := newResumeEnv(t)
			require.NoError(t, os.WriteFile(filepath.Join(e.repo, "draft.txt"), []byte("draft\n"), 0o600))
			_, res, stderr := e.ask(fakeWorker(script), "--repo", e.repo, "--profile", "fake", "--include-dirty", "--message", "q")
			require.Equal(t, "ok", res.Status, stderr)
			var out, errOut bytes.Buffer

			code := runCommands(t.Context(), []string{"clean", "--days", "-1", "--yes"}, &out, &errOut, withProfiles(nil))

			assert.Equal(t, 0, code, errOut.String())
			if name == "changed" {
				assert.Contains(t, out.String(), "kept   worktree")
				assert.Equal(t, "draft\nmore\n", readFile(t, filepath.Join(res.Workdir, "draft.txt")))
				return
			}
			assert.NoDirExists(t, res.Workdir, out.String())
			assert.NotContains(t, out.String(), "kept")
			assert.Equal(t, "draft\n", readFile(t, filepath.Join(e.repo, "draft.txt")), "the user's file stays")
		})
	}
}
