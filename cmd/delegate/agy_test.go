package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afplana/delegate/internal/config"
	"github.com/afplana/delegate/internal/gittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What agy 1.6.4 printed in a real run where it was denied a file read, and
// when that conversation was continued.
const (
	agyDenied = `{"conversation_id":"4b48","status":"SUCCESS","response":"","num_turns":1,"usage":{"input_tokens":23004,"output_tokens":242,"thinking_tokens":210,"cache_read_tokens":0,"total_tokens":23246},"denied_actions":[{"action":"read_file","display_name":"ReadFile"}]}`
	agyDone   = `{"conversation_id":"4b48","status":"SUCCESS","response":"the answer\n","num_turns":2,"usage":{"input_tokens":28049,"output_tokens":630,"thinking_tokens":448,"cache_read_tokens":42319,"total_tokens":28679}}`
	agyError  = `{"conversation_id":"4b48","status":"ERROR","response":"","error":"quota exhausted","num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"cache_read_tokens":0}}`
)

// agyEnv has a profile "agy" whose CLI is a script. The script's turns are
// numbered from 1 in $turn, and every call's arguments end up in calls.
type agyEnv struct {
	t     *testing.T
	repo  string
	calls string
	cfg   config.Config
}

func newAgyEnv(t *testing.T, script string) agyEnv {
	t.Helper()
	t.Setenv("DELEGATE_RUN_ID", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	e := agyEnv{t: t, repo: gittest.InitRepo(t), calls: filepath.Join(dir, "calls")}
	body := "#!/bin/sh\nfor a in \"$@\"; do printf '<%s>' \"$a\"; done | tr '\\n' ' ' >> '" + e.calls + "'\necho >> '" + e.calls + "'\n" +
		"turn=$(wc -l < '" + e.calls + "' | tr -d ' ')\n" + script + "\n"
	bin := filepath.Join(dir, "agy")
	require.NoError(t, os.WriteFile(bin, []byte(body), 0o700)) //nolint:gosec // G306: must be executable
	file := filepath.Join(dir, "config.yaml")
	yaml := "profiles:\n  agy:\n    command: " + bin + "\n    args: [\"--sandbox\", \"--print\", \"{prompt}\"]\n    output: agy-json\n    timeout: 10s\n"
	require.NoError(t, os.WriteFile(file, []byte(yaml), 0o600))
	var err error
	e.cfg, err = config.Defaults().WithUserFile(file)
	require.NoError(t, err)
	return e
}

func (e agyEnv) run(args ...string) result {
	e.t.Helper()
	var stdout, stderr bytes.Buffer
	runCommands(e.t.Context(), append(args, "--repo", e.repo, "--profile", "agy"), &stdout, &stderr, e.cfg)
	return decodeResult(e.t, &stdout, &stderr)
}

func (e agyEnv) ask() result {
	e.t.Helper()
	return e.run("ask", "--message", "what is it?")
}

func (e agyEnv) task() result {
	e.t.Helper()
	file := filepath.Join(e.t.TempDir(), "plan.md")
	require.NoError(e.t, os.WriteFile(file, []byte(validPlan), 0o600))
	return e.run("run", "--task", file)
}

func (e agyEnv) argLines() []string {
	e.t.Helper()
	data, err := os.ReadFile(e.calls)
	require.NoError(e.t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func echo(s string) string { return "printf '%s\\n' '" + s + "'" }

func TestAgy_ReplyAndUsage(t *testing.T) {
	e := newAgyEnv(t, echo(agyDone))

	res := e.ask()

	assert.Equal(t, "ok", res.Status, res.Error)
	assert.Equal(t, "the answer", res.Answer)
	assert.Equal(t, &usage{InputTokens: 28049, OutputTokens: 630, CacheReadTokens: 42319}, res.Usage)
	assert.Empty(t, res.Denied)
	assert.Len(t, e.argLines(), 1)
}

func TestAgy_ContinuesAfterADeniedAction(t *testing.T) {
	e := newAgyEnv(t, `if [ "$turn" = 1 ]; then `+echo(agyDenied)+`; else `+echo(agyDone)+`; fi`)

	res := e.ask()

	assert.Equal(t, "ok", res.Status, res.Error)
	assert.Equal(t, "the answer", res.Answer)
	// agy reports usage for the whole conversation, so the turns don't add up.
	assert.Equal(t, &usage{InputTokens: 28049, OutputTokens: 630, CacheReadTokens: 42319}, res.Usage)
	require.Len(t, res.Denied, 1)
	assert.Equal(t, "read_file", res.Denied[0].Tool)
	calls := e.argLines()
	require.Len(t, calls, 2)
	assert.True(t, strings.HasPrefix(calls[1], "<--conversation><4b48><--sandbox><--print><"), calls[1])
	assert.NotContains(t, calls[1], "what is it?")
	log, err := os.ReadFile(filepath.Join(res.LogDir, "stdout.log"))
	require.NoError(t, err)
	assert.Contains(t, string(log), "denied_actions")
	assert.Contains(t, string(log), "the answer")
}

func TestAgy_GivesUpAfterFiveContinues(t *testing.T) {
	e := newAgyEnv(t, echo(agyDenied))

	res := e.ask()

	assert.Equal(t, "failed", res.Status)
	assert.Contains(t, res.Error, "read_file")
	assert.Len(t, e.argLines(), 6)
	assert.Len(t, res.Denied, 6)
}

func TestAgy_NoCompleteAnswerIsFailed(t *testing.T) {
	empty := strings.Replace(agyDone, `the answer\n`, "", 1)
	for name, tc := range map[string]struct{ script, want string }{
		"empty reply":       {echo(empty), "without an answer"},
		"error status":      {echo(agyError) + "; exit 1", "quota exhausted"},
		"error but exit 0":  {echo(agyError), "quota exhausted"},
		"not JSON":          {"echo hello", "--output-format json"},
		"says what it got":  {"echo not logged in", "not logged in"},
		"error with text":   {echo(strings.Replace(agyError, `"response":""`, `"response":"partly"`, 1)), "quota exhausted"},
		"other JSON":        {"echo '{}'", "--output-format json"},
		"no conversation":   {echo(strings.Replace(agyDenied, "4b48", "", 1)), "read_file"},
		"fails on continue": {`if [ "$turn" = 1 ]; then ` + echo(agyDenied) + `; else ` + echo(agyError) + `; fi`, "quota exhausted"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAgyEnv(t, tc.script)

			asked := e.ask()
			assert.Equal(t, "failed", asked.Status)
			assert.Contains(t, asked.Error, tc.want)
			assert.Empty(t, asked.Answer)

			require.NoError(t, os.Remove(e.calls))
			ran := e.task()
			assert.Equal(t, "failed", ran.Status)
			assert.Contains(t, ran.Error, tc.want)
		})
	}
}

// A crash before any JSON keeps its message, as for other CLIs.
func TestAgy_CrashMessageIsTheError(t *testing.T) {
	res := newAgyEnv(t, "echo 'not logged in'; exit 1").ask()
	assert.Equal(t, "failed", res.Status)
	assert.Equal(t, 1, res.ExitCode)
	assert.Contains(t, res.Error, "not logged in")
}

// Text from before the crash is not the reason for it.
func TestAgy_CrashOnContinueIsTheError(t *testing.T) {
	partial := strings.Replace(agyDenied, `"response":""`, `"response":"partly done"`, 1)
	for name, tc := range map[string]struct{ crash, want string }{
		"with a message": {"echo 'not logged in'", "not logged in"},
		"silent":         {"true", "exited with code 1"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAgyEnv(t, `if [ "$turn" = 1 ]; then `+echo(partial)+`; else `+tc.crash+`; exit 1; fi`)
			asked := e.ask()
			require.NoError(t, os.Remove(e.calls))
			for _, res := range []result{asked, e.task()} {
				assert.Equal(t, "failed", res.Status)
				assert.Equal(t, 1, res.ExitCode)
				assert.Contains(t, res.Error, tc.want)
				assert.NotContains(t, res.Error, "partly done")
				assert.Empty(t, res.Answer)
			}
		})
	}
}

// Tokens of the first turn were spent even if agy is gone for the second.
func TestAgy_UsageIsKeptWhenAContinueCannotStart(t *testing.T) {
	res := newAgyEnv(t, echo(agyDenied)+`; rm "$0"`).ask()
	assert.Equal(t, "error", res.Status)
	assert.Equal(t, &usage{InputTokens: 23004, OutputTokens: 242}, res.Usage)
	assert.Len(t, res.Denied, 1)
}

// The profile's timeout covers all turns together.
func TestAgy_TimeoutCoversEveryTurn(t *testing.T) {
	e := newAgyEnv(t, `if [ "$turn" = 1 ]; then `+echo(agyDenied)+`; else sleep 30; fi`)
	res := e.run("ask", "--message", "q", "--timeout", "2s")
	assert.Equal(t, "timeout", res.Status)
	assert.Less(t, res.DurationMS, int64(15_000))
	assert.Len(t, res.Denied, 1)
}

func TestAgy_RunContinuesAndKeepsTheSummary(t *testing.T) {
	done := strings.Replace(agyDone, `the answer\n`, `all done\n`, 1)
	e := newAgyEnv(t, `if [ "$turn" = 1 ]; then `+echo(agyDenied)+`; else echo hi > new.txt; `+echo(done)+`; fi`)

	res := e.task()

	assert.Equal(t, "ok", res.Status, res.Error)
	assert.Equal(t, []string{"new.txt"}, res.FilesChanged)
	assert.Contains(t, res.Summary, "all done")
	assert.Len(t, res.Denied, 1)
}
