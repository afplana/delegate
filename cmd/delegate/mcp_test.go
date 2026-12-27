package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/runner"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mcpEnv is an MCP client connected to a delegate server that may use repo.
type mcpEnv struct {
	resumeEnv
	server *mcpServer
	client *mcp.ClientSession
}

func newMCPEnv(t *testing.T, profiles map[string]runner.Profile) mcpEnv {
	t.Helper()
	e := newResumeEnv(t)
	s, err := newMCPServer(t.Context(), withProfiles(profiles), []string{e.repo}, io.Discard)
	require.NoError(t, err)
	t.Cleanup(s.shutdown)
	serverSide, clientSide := mcp.NewInMemoryTransports()
	_, err = s.protocol().Connect(t.Context(), serverSide, nil)
	require.NoError(t, err)
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), clientSide, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return mcpEnv{resumeEnv: e, server: s, client: client}
}

// call calls a tool and returns its JSON reply, or its text under "text" when
// the tool answered with a plain error.
func (e mcpEnv) call(tool string, args map[string]any) (map[string]any, bool) {
	e.t.Helper()
	res, err := e.client.CallTool(e.t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	require.NoError(e.t, err)
	require.NotEmpty(e.t, res.Content)
	text := res.Content[0].(*mcp.TextContent).Text
	var out map[string]any
	if json.Unmarshal([]byte(text), &out) != nil {
		out = map[string]any{"text": text}
	}
	return out, res.IsError
}

func (e mcpEnv) start() map[string]any {
	e.t.Helper()
	out, isErr := e.call("delegate_run", map[string]any{"plan": validPlan, "repo": e.repo, "profile": "fake"})
	require.False(e.t, isErr, out)
	require.Equal(e.t, "running", out["status"])
	return out
}

func (e mcpEnv) finished(id any) map[string]any {
	e.t.Helper()
	out, _ := e.call("delegate_status", map[string]any{"run_id": id, "wait_seconds": 20})
	return out
}

func TestMCP_ToolsAreTheSafeOnes(t *testing.T) {
	e := newMCPEnv(t, fakeWorker("true"))

	list, err := e.client.ListTools(t.Context(), nil)

	require.NoError(t, err)
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		schema, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		for _, banned := range []string{"verify", "in_place", "command", "args"} {
			assert.NotContains(t, string(schema), `"`+banned+`"`, tool.Name)
		}
	}
	assert.ElementsMatch(t, []string{"delegate_run", "delegate_status", "delegate_cancel", "delegate_resume", "delegate_profiles", "delegate_diff", "delegate_ask", "delegate_review", "delegate_stats"}, names)
}

// Clients see only these texts. Without the format, Codex wrote a sentence under
// # Files, and every changed file was reported as out of scope.
func TestMCP_TellsClientsThePlanFormatAndHowToReview(t *testing.T) {
	e := newMCPEnv(t, fakeWorker("true"))

	list, err := e.client.ListTools(t.Context(), nil)

	require.NoError(t, err)
	i := slices.IndexFunc(list.Tools, func(tool *mcp.Tool) bool { return tool.Name == "delegate_run" })
	schema, err := json.Marshal(list.Tools[i].InputSchema)
	require.NoError(t, err)
	assert.Contains(t, string(schema), "one path per line")
	instructions := e.client.InitializeResult().Instructions
	assert.Contains(t, instructions, "one path per line")
	assert.Contains(t, instructions, "git -C <workdir> diff <base>")
}

func TestMCP_RunReturnsAtOnceAndStatusReturnsTheResult(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(slowWorker))

	started := e.start()
	still, _ := e.call("delegate_status", map[string]any{"run_id": started["run_id"]})
	all, _ := e.call("delegate_status", nil)
	require.NoError(t, os.WriteFile(filepath.Join(started["workdir"].(string), "finish"), nil, 0o600))
	done := e.finished(started["run_id"])
	again := e.finished(started["run_id"])

	assert.Equal(t, "running", still["status"])
	assert.Len(t, all["running"], 1)
	assert.Equal(t, "ok", done["status"], done)
	assert.Equal(t, "answer", done["summary"])
	assert.ElementsMatch(t, []any{"started", "finish"}, done["files_changed"])
	assert.Equal(t, done, again, "the stored result is the same")
	assert.FileExists(t, filepath.Join(done["log_dir"].(string), "result.json"))
}

func TestMCP_RunReportsMistakesAtOnce(t *testing.T) {
	outside := gittest.InitRepo(t)
	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{name: "plan without sections", args: map[string]any{"plan": "just do it"}, want: "plan missing sections"},
		{name: "empty plan", args: map[string]any{"plan": " "}, want: "plan is empty"},
		{name: "relative repo", args: map[string]any{"repo": "."}, want: "absolute path"},
		{name: "repo outside the roots", args: map[string]any{"repo": outside}, want: "outside the folders"},
		{name: "missing repo", args: map[string]any{"repo": "/no/such/repo"}, want: "/no/such/repo"},
		{name: "unknown profile", args: map[string]any{"profile": "nope"}, want: "nope"},
		{name: "timeout too long", args: map[string]any{"timeout_minutes": 100000}, want: "timeout_minutes"},
	}
	e := newMCPEnv(t, fakeWorker("true"))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := map[string]any{"plan": validPlan, "repo": e.repo, "profile": "fake"}
			maps.Copy(args, tt.args)

			out, isErr := e.call("delegate_run", args)

			assert.True(t, isErr)
			text, _ := json.Marshal(out)
			assert.Contains(t, string(text), tt.want)
		})
	}
	all, _ := e.call("delegate_status", nil)
	assert.Empty(t, all["running"], "a refused run holds no slot")
}

func TestMCP_RootCannotBeEscapedWithASymlinkOrAWorktree(t *testing.T) {
	e := newMCPEnv(t, fakeWorker("true"))
	link := filepath.Join(e.repo, "link")
	require.NoError(t, os.Symlink(gittest.InitRepo(t), link))

	out, isErr := e.call("delegate_run", map[string]any{"plan": validPlan, "repo": link, "profile": "fake"})
	assert.True(t, isErr)
	assert.Contains(t, out["text"], "outside the folders")

	// A worker's own worktree is refused even when a root covers it.
	state, err := stateDir()
	require.NoError(t, err)
	s, err := newMCPServer(t.Context(), withProfiles(fakeWorker("true")), []string{filepath.Dir(state)}, io.Discard)
	require.NoError(t, err)
	defer s.shutdown()
	run := e.run(fakeWorker("true"))
	_, err = s.checkRepo(t.Context(), run.Workdir)
	assert.ErrorContains(t, err, "worktree of a delegate run")
}

func TestMCP_CancelStopsTheWorkerAndKeepsItsChanges(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`touch new.txt; sleep 30`))
	started := e.start()
	waitForFile(t, filepath.Join(started["workdir"].(string), "new.txt"))

	out, isErr := e.call("delegate_cancel", map[string]any{"run_id": started["run_id"]})

	assert.False(t, isErr, out)
	assert.Equal(t, "error", out["status"])
	assert.Equal(t, "canceled before the worker finished", out["error"])
	assert.Equal(t, []any{"new.txt"}, out["files_changed"])
	_, isErr = e.call("delegate_cancel", map[string]any{"run_id": started["run_id"]})
	assert.True(t, isErr, "nothing left to cancel")
}

func TestMCP_ShutdownStopsAndSavesEveryRun(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`touch new.txt; sleep 30`))
	first, second := e.start(), e.start()
	for _, r := range []map[string]any{first, second} {
		waitForFile(t, filepath.Join(r["workdir"].(string), "new.txt"))
	}

	e.server.shutdown()

	for _, r := range []map[string]any{first, second} {
		out := e.finished(r["run_id"])
		assert.Equal(t, "canceled before the worker finished", out["error"])
		assert.Equal(t, []any{"new.txt"}, out["files_changed"])
	}
	_, isErr := e.call("delegate_run", map[string]any{"plan": validPlan, "repo": e.repo, "profile": "fake"})
	assert.True(t, isErr, "no run starts after shutdown")
}

func TestMCPJob_WaitEndsWithTheServer(t *testing.T) {
	server, stop := context.WithCancel(t.Context())
	stop()
	job := &mcpJob{done: make(chan struct{})} // still running

	begin := time.Now()
	finished := job.wait(t.Context(), server, 30*time.Second)

	assert.False(t, finished)
	assert.Less(t, time.Since(begin), 10*time.Second)
}

func TestMCP_ResumeAnswersAQuestionWithoutTheOldVerify(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`echo resumed`))
	asked := e.run(fakeWorker(`printf '`+askColour+`'`), "--verify", "touch verified")
	require.NoError(t, os.Remove(filepath.Join(asked.Workdir, "verified")))

	started, isErr := e.call("delegate_resume", map[string]any{"run_id": asked.RunID, "answer": "blue"})
	require.False(t, isErr, started)
	done := e.finished(started["run_id"])

	assert.Contains(t, started["note"], "verify")
	assert.Equal(t, "ok", done["status"], done)
	assert.Equal(t, asked.RunID, done["resumed_from"])
	assert.Nil(t, done["verify"])
	assert.NoFileExists(t, filepath.Join(asked.Workdir, "verified"), "a stored shell command never runs over MCP")
	again, isErr := e.call("delegate_resume", map[string]any{"run_id": asked.RunID, "answer": "red"})
	assert.True(t, isErr)
	assert.Contains(t, again["error"], "already resumed")
}

func TestMCP_ResumeRefusesARunThatWorkedInPlace(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`touch oops`))
	gittest.Run(t, e.repo, "switch", "-c", "feature")
	asked := e.run(fakeWorker(`printf '`+askColour+`'`), "--in-place")
	require.Equal(t, "needs_input", asked.Status, asked.Error)

	out, isErr := e.call("delegate_resume", map[string]any{"run_id": asked.RunID, "answer": "x"})

	assert.True(t, isErr)
	assert.Contains(t, out["text"], "in place")
	assert.NoFileExists(t, filepath.Join(e.repo, "oops"))
}

func TestMCP_RunsOfOtherReposAreInvisible(t *testing.T) {
	e := newMCPEnv(t, fakeWorker("true"))
	other := e
	other.repo = gittest.InitRepo(t)
	run := other.run(fakeWorker(`printf '` + askColour + `'`))

	for tool, args := range map[string]map[string]any{
		"delegate_status": {"run_id": run.RunID},
		"delegate_resume": {"run_id": run.RunID, "answer": "x"},
	} {
		out, isErr := e.call(tool, args)
		assert.True(t, isErr, tool)
		assert.Contains(t, out["text"], "no run", tool)
	}
	for _, id := range []string{"../x", "20260101-000000-dead"} {
		_, isErr := e.call("delegate_status", map[string]any{"run_id": id})
		assert.True(t, isErr, id)
	}
}

func TestMCP_LimitsParallelRuns(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`sleep 30`))
	for range maxMCPRuns {
		e.start()
	}

	out, isErr := e.call("delegate_run", map[string]any{"plan": validPlan, "repo": e.repo, "profile": "fake"})

	assert.True(t, isErr)
	assert.Contains(t, out["text"], "already running")
}

func TestMCP_ProfilesShowsWhatCanBeUsed(t *testing.T) {
	profiles := fakeWorker("true")
	profiles["gone"] = runner.Profile{Name: "gone", Command: "no-such-agent-cli"}
	e := newMCPEnv(t, profiles)

	out, isErr := e.call("delegate_profiles", nil)

	assert.False(t, isErr)
	assert.Equal(t, []any{
		map[string]any{"name": "fake", "installed": true},
		map[string]any{"name": "gone", "installed": false},
	}, out["profiles"])
}

func TestMCP_EveryRunHasATimeLimit(t *testing.T) {
	assert.Equal(t, maxMCPTimeout, mcpTimeout(0), "a repo's .delegate.yaml can set no limit")
	assert.Equal(t, maxMCPTimeout, mcpTimeout(100*time.Hour))
	assert.Equal(t, time.Minute, mcpTimeout(time.Minute))
}

func TestMCPCommand_Refusals(t *testing.T) {
	run := func(args ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		code := runCommands(context.Background(), append([]string{"mcp"}, args...), &stdout, &stderr, withProfiles(fakeWorker("true")))
		assert.Empty(t, stdout.String(), "stdout belongs to the protocol")
		return code, stderr.String()
	}
	t.Setenv("DELEGATE_RUN_ID", "")
	code, stderr := run()
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "--root")
	code, stderr = run("--root", filepath.Join(t.TempDir(), "missing"))
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "missing")
	t.Setenv("DELEGATE_RUN_ID", "outer")
	code, stderr = run("--root", t.TempDir())
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "inside run outer")
}

// A root that is only part of a repo does not give access to the whole repo.
func TestMCP_ARootInsideARepoGivesNoAccessToItsRuns(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`touch oops`))
	sub := filepath.Join(e.repo, "services")
	require.NoError(t, os.Mkdir(sub, 0o700))
	mono := e.resumeEnv
	mono.repo = sub
	run := mono.run(fakeWorker(`printf '` + askColour + `'`))
	require.Equal(t, "needs_input", run.Status, run.Error)
	s, err := newMCPServer(t.Context(), withProfiles(fakeWorker("true")), []string{sub}, io.Discard)
	require.NoError(t, err)
	defer s.shutdown()

	_, err = s.checkRepo(t.Context(), sub)
	assert.ErrorContains(t, err, "outside the folders")
	_, _, err = s.status(t.Context(), nil, mcpStatusInput{RunID: run.RunID})
	assert.ErrorContains(t, err, "no run")
	_, _, err = s.resume(t.Context(), nil, mcpResumeInput{RunID: run.RunID, Answer: "x"})
	assert.ErrorContains(t, err, "no run")
	assert.NoFileExists(t, filepath.Join(run.Workdir, "oops"))
}

// A linked worktree inside a root writes to its main repo's git directory.
func TestMCP_RefusesALinkedWorktreeOfAnOutsideRepo(t *testing.T) {
	e := newMCPEnv(t, fakeWorker("true"))
	outside := gittest.InitRepo(t)
	linked := filepath.Join(e.repo, "linked")
	gittest.Run(t, outside, "worktree", "add", "-b", "x", linked)

	out, isErr := e.call("delegate_run", map[string]any{"plan": validPlan, "repo": linked, "profile": "fake"})

	assert.True(t, isErr)
	assert.Contains(t, out["text"], "outside the folders")
	assert.NotContains(t, gittest.Run(t, outside, "branch", "--list"), "delegate/")
}

func TestMCP_ResultsWithoutARepoAreInvisible(t *testing.T) {
	e := newMCPEnv(t, fakeWorker("true"))
	t.Chdir(e.repo)
	const id = "20260101-000000-abcd"
	dir := filepath.Join(e.server.state, "runs", id)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "result.json"), []byte(`{"run_id":"`+id+`","status":"ok"}`), 0o600))

	out, isErr := e.call("delegate_status", map[string]any{"run_id": id})

	assert.True(t, isErr, out)
}

// MCP clients may start servers without DELEGATE_RUN_ID, so the folder counts too.
func TestMCPCommand_RefusesInsideAWorkersWorktree(t *testing.T) {
	e := newResumeEnv(t)
	run := e.run(fakeWorker("true"))
	t.Chdir(run.Workdir)
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"mcp", "--root", e.repo}, &stdout, &stderr, withProfiles(fakeWorker("true")))

	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "worktree of a delegate run")
}

func TestMCP_ACanceledRequestStopsItsPreparation(t *testing.T) {
	e := newMCPEnv(t, fakeWorker("true"))
	req, cancel := context.WithCancel(t.Context())
	begin := time.Now()

	_, _, _ = e.server.start(req, "", func(ctx context.Context) (execution, *result) {
		cancel()
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
		return execution{}, &result{Status: "error"}
	})

	assert.Less(t, time.Since(begin), 5*time.Second)
	assert.Zero(t, e.server.slots)
}

func TestMCP_SkippedVerifyComesBackWithTheCLI(t *testing.T) {
	ask := fakeWorker(`printf '` + askColour + `'`)
	e := newMCPEnv(t, ask)
	first := e.run(ask, "--verify", "touch verified")
	require.NoError(t, os.Remove(filepath.Join(first.Workdir, "verified")))
	started, isErr := e.call("delegate_resume", map[string]any{"run_id": first.RunID, "answer": "a"})
	require.False(t, isErr, started)
	second := e.finished(started["run_id"])
	assert.Equal(t, []any{"touch verified"}, second["verify_skipped"])
	require.Equal(t, "needs_input", second["status"])

	_, third, _ := e.resume(fakeWorker("true"), second["run_id"].(string), "--answer", "b")

	require.Len(t, third.Verify, 1, "the CLI runs the check the MCP resume skipped")
	assert.Equal(t, "touch verified", third.Verify[0].Cmd)
	assert.Empty(t, third.VerifySkipped)
}

// The real command over real pipes: every way a client goes away must stop the
// worker and save its result.
func TestMCPCommand_StopsWorkersWhenTheClientGoesAway(t *testing.T) {
	for name, leave := range map[string]func(*exec.Cmd, io.Closer, io.Closer){
		"closes stdin": func(_ *exec.Cmd, stdin, _ io.Closer) { _ = stdin.Close() },
		"dies": func(_ *exec.Cmd, stdin, stdout io.Closer) {
			_ = stdout.Close()
			_ = stdin.Close()
		},
		"sends SIGTERM": func(cmd *exec.Cmd, _, _ io.Closer) { _ = cmd.Process.Signal(syscall.SIGTERM) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newResumeEnv(t)
			cmd := exec.CommandContext(t.Context(), os.Args[0]) //nolint:gosec // G204: the test binary itself
			cmd.Env = append(os.Environ(), mcpTestRootEnv+"="+e.repo)
			stdin, err := cmd.StdinPipe()
			require.NoError(t, err)
			stdout, err := cmd.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, cmd.Start())
			client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
			session, err := client.Connect(t.Context(), &mcp.IOTransport{Reader: stdout, Writer: stdin}, nil)
			require.NoError(t, err)
			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "delegate_run", Arguments: map[string]any{"plan": validPlan, "repo": e.repo, "profile": "fake"}})
			require.NoError(t, err)
			var started mcpStarted
			require.NoError(t, json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &started))
			waitForFile(t, filepath.Join(started.Workdir, "pid"))

			leave(cmd, stdin, stdout)

			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			select {
			case err := <-exited:
				assert.NoError(t, err)
			case <-time.After(15 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatal("the server did not exit")
			}
			state, err := stateDir()
			require.NoError(t, err)
			assert.Contains(t, readFile(t, filepath.Join(state, "runs", started.RunID, "result.json")), canceledWorker)
			pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, filepath.Join(started.Workdir, "pid"))))
			require.NoError(t, err)
			assert.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil }, 5*time.Second, 20*time.Millisecond, "the worker is still running")
		})
	}
}

const mcpTestRootEnv = "DELEGATE_TEST_MCP_ROOT"

// serveMCPForTest is the subprocess of the test above: main with a fake worker.
func serveMCPForTest(root string) int {
	ctx, stop := shutdownContext(context.Background())
	defer stop()
	return runCommands(ctx, []string{"mcp", "--root", root}, os.Stdout, os.Stderr, withProfiles(fakeWorker(`echo $$ > pid.tmp; mv pid.tmp pid; exec sleep 30`)))
}
