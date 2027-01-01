package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bestEnv runs one plan with several fake workers. --verify is `test -f good`.
type bestEnv struct {
	t        *testing.T
	repo     string
	state    string
	plan     string
	profiles map[string]runner.Profile
}

func newBestEnv(t *testing.T) bestEnv {
	t.Helper()
	t.Setenv("DELEGATE_RUN_ID", "")
	e := bestEnv{t: t, repo: gittest.InitRepo(t), state: t.TempDir(), plan: filepath.Join(t.TempDir(), "plan.md"), profiles: map[string]runner.Profile{}}
	t.Setenv("XDG_STATE_HOME", e.state)
	require.NoError(t, os.WriteFile(e.plan, []byte(validPlan+"\n# Files\n- `good`\n"), 0o600))
	for name, script := range map[string]string{
		"small":   `echo 1 > good; echo "small is done"`,
		"big":     `seq 50 > good; echo "big is done"`,
		"stray":   `echo 1 > good; echo 1 > other; echo "stray is done"`,
		"red":     `echo 1 > bad`,
		"crash":   `echo 1 > good; exit 3`,
		"nothing": `true`,
	} {
		p := fakeWorker(script)["fake"]
		p.Name = name
		e.profiles[name] = p
	}
	return e
}

func (e bestEnv) exec(args ...string) (code int, stdout, stderr string) {
	e.t.Helper()
	var out, errOut bytes.Buffer
	args = append([]string{"run", "--task", e.plan, "--repo", e.repo}, args...)
	code = runCommands(e.t.Context(), args, &out, &errOut, withProfiles(e.profiles))
	return code, out.String(), errOut.String()
}

func (e bestEnv) best(args ...string) (int, groupResult) {
	e.t.Helper()
	code, stdout, stderr := e.exec(append(args, "--verify", "test -f good")...)
	var g groupResult
	require.NoError(e.t, json.Unmarshal([]byte(stdout), &g), "stdout: %s\nstderr: %s", stdout, stderr)
	return code, g
}

func profilesOf(runs []result) []string {
	names := make([]string, 0, len(runs))
	for _, r := range runs {
		names = append(names, r.Profile)
	}
	return names
}

func TestBest_RanksTheRuns(t *testing.T) {
	e := newBestEnv(t)

	code, g := e.best("--profile", "crash,red,stray,big,small")

	assert.Equal(t, 0, code)
	assert.Equal(t, "ok", g.Status, "the best run is ok")
	assert.Equal(t, "best-of-5", g.Group)
	assert.Equal(t, []string{"small", "big", "stray", "red", "crash"}, profilesOf(g.Runs))
	dirs := map[string]bool{}
	for _, r := range g.Runs {
		assert.Equal(t, "best-of-5", r.Group)
		dirs[r.Workdir] = true
	}
	assert.Len(t, dirs, 5, "each run has its own worktree")
}

// The planner pays for every token, and needs the details of one run only.
func TestBest_OnlyTheTopRunHasDetails(t *testing.T) {
	e := newBestEnv(t)

	_, g := e.best("--profile", "big,small")

	require.Len(t, g.Runs, 2)
	assert.Contains(t, g.Runs[0].Summary, "small is done")
	assert.Empty(t, g.Runs[1].Summary)
	var out, errOut bytes.Buffer
	require.Equal(t, 0, runCommands(t.Context(), []string{"status", g.Runs[1].RunID}, &out, &errOut, withProfiles(e.profiles)))
	assert.Contains(t, out.String(), "big is done", "the stored result keeps them")
}

func TestBest_NRunsOneProfile(t *testing.T) {
	e := newBestEnv(t)

	code, g := e.best("--n", "3", "--profile", "small")

	assert.Equal(t, 0, code)
	assert.Equal(t, []string{"small", "small", "small"}, profilesOf(g.Runs))

	var out, errOut bytes.Buffer
	require.Equal(t, 0, runCommands(t.Context(), []string{"status", "best-of-3"}, &out, &errOut, withProfiles(e.profiles)))
	assert.Contains(t, out.String(), g.Runs[0].RunID)
}

func TestBest_NoGoodRunIsNotOK(t *testing.T) {
	e := newBestEnv(t)
	code, g := e.best("--profile", "crash,red")
	assert.Equal(t, 1, code)
	assert.Equal(t, "failed", g.Status)
	assert.Equal(t, []string{"red", "crash"}, profilesOf(g.Runs))
}

// Checks that already passed before the run would make doing nothing the
// smallest change.
func TestBest_DoingNothingDoesNotWin(t *testing.T) {
	e := newBestEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(e.repo, "good"), []byte("0\n"), 0o600))
	gittest.Run(t, e.repo, "add", "good")
	gittest.Run(t, e.repo, "commit", "--message", "add good")

	_, g := e.best("--profile", "nothing,big")
	assert.Equal(t, []string{"big", "nothing"}, profilesOf(g.Runs))

	code, g := e.best("--profile", "nothing", "--n", "2")
	assert.Equal(t, 1, code)
	assert.Equal(t, "failed", g.Status)
}

func TestBest_OneIsAPlainRun(t *testing.T) {
	e := newBestEnv(t)
	code, stdout, _ := e.exec("--n", "1", "--profile", "small")
	var res result
	require.NoError(t, json.Unmarshal([]byte(stdout), &res))
	assert.Equal(t, 0, code)
	assert.Equal(t, "ok", res.Status)
	assert.Empty(t, res.Group)
}

func TestBest_UsageErrors(t *testing.T) {
	e := newBestEnv(t)
	check := []string{"--verify", "true"}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no check":           {[]string{"--n", "2", "--profile", "small"}, "--verify"},
		"blank check":        {[]string{"--n", "2", "--verify", "true", "--verify", " "}, "--verify"},
		"zero":               {append([]string{"--n", "0"}, check...), "--n"},
		"too many":           {append([]string{"--n", "9"}, check...), "--n"},
		"too many profiles":  {append([]string{"--profile", "a,b,c,d,e,f,g,h,i"}, check...), "8"},
		"n and a list":       {append([]string{"--n", "2", "--profile", "small,big"}, check...), "--n"},
		"empty profile name": {append([]string{"--profile", "small,"}, check...), "--profile"},
		"in place":           {append([]string{"--n", "2", "--in-place"}, check...), "--in-place"},
	} {
		t.Run(name, func(t *testing.T) {
			e.t = t
			code, stdout, stderr := e.exec(tc.args...)
			assert.Equal(t, 2, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, tc.want)
		})
	}
	assert.Equal(t, 0, worktreeCount(t, e.state))
}

// One bad profile stops all of it before any worker costs tokens.
func TestBest_ProblemsStopItBeforeAnyWorktree(t *testing.T) {
	e := newBestEnv(t)
	e.profiles["missing"] = runner.Profile{Name: "missing", Command: "no-such-cli", Timeout: time.Second}

	code, g := e.best("--profile", "small,missing,nope,missing")

	assert.Equal(t, 1, code)
	assert.Equal(t, "error", g.Status)
	assert.Contains(t, g.Error, "no-such-cli")
	assert.Contains(t, g.Error, "nope")
	assert.Equal(t, 1, bytes.Count([]byte(g.Error), []byte("no-such-cli")), "each problem once: %s", g.Error)
	assert.Empty(t, g.Runs)
	assert.Equal(t, 0, worktreeCount(t, e.state))
}

func TestBest_RefusesToStartInsideAnotherRun(t *testing.T) {
	e := newBestEnv(t)
	t.Setenv("DELEGATE_RUN_ID", "20270101-000000-abcd")
	code, g := e.best("--n", "2", "--profile", "small")
	assert.Equal(t, 1, code)
	assert.Equal(t, "error", g.Status)
	assert.Contains(t, g.Error, "nested")
}

func TestRankRuns(t *testing.T) {
	green, red := []verifyResult{{Exit: 0}, {Exit: 0}}, []verifyResult{{Exit: 0}, {Exit: 1}}
	changed := []string{"a"}
	runs := []result{
		{RunID: "error", Status: "error"},
		{RunID: "timeout", Status: "timeout", FilesChanged: changed, Verify: green},
		{RunID: "asks", Status: "needs_input", FilesChanged: changed, Verify: green},
		{RunID: "two red", Status: "ok", FilesChanged: changed, Verify: []verifyResult{{Exit: 1}, {Exit: -1}}},
		{RunID: "one red", Status: "ok", FilesChanged: changed, Verify: red, Diffstat: "9 files changed, 900 insertions(+)"},
		{RunID: "idle", Status: "ok", Verify: green},
		{RunID: "stray", Status: "ok", FilesChanged: changed, Verify: green, OutOfScope: []string{"x"}, Diffstat: "1 file changed, 1 insertion(+)"},
		{RunID: "binary", Status: "ok", FilesChanged: changed, Verify: green, Diffstat: "1 file changed, 0 insertions(+), 0 deletions(-)"},
		{RunID: "huge", Status: "ok", FilesChanged: changed, Verify: green, Diffstat: "1 file changed, 99999999999999999999 insertions(+)"},
		{RunID: "12 lines", Status: "ok", FilesChanged: changed, Verify: green, Diffstat: "1 file changed, 2 insertions(+), 10 deletions(-)"},
		{RunID: "11 lines", Status: "ok", FilesChanged: changed, Verify: green, Diffstat: "3 files changed, 11 insertions(+)"},
		{RunID: "11 lines too", Status: "ok", FilesChanged: changed, Verify: green, Diffstat: "1 file changed, 11 deletions(-)"},
	}

	rankRuns(runs)

	var got []string
	for _, r := range runs {
		got = append(got, r.RunID)
	}
	assert.Equal(t, []string{"11 lines", "11 lines too", "12 lines", "binary", "huge", "stray", "one red", "two red", "asks", "idle", "timeout", "error"}, got)
}

// Four runs, three at a time: the fourth starts after a commit in the repo,
// and must still be comparable with the others.
func TestBest_EveryRunStartsFromTheSameCommit(t *testing.T) {
	e := newBestEnv(t)
	p := fakeWorker(`git -C "` + e.repo + `" commit -q --allow-empty -m moved; echo 1 > good`)["fake"]
	p.Name = "mover"
	e.profiles["mover"] = p

	_, g := e.best("--n", "4", "--profile", "mover")

	require.Len(t, g.Runs, 4)
	for _, r := range g.Runs {
		assert.Equal(t, g.Runs[0].Base, r.Base)
	}
}

func TestBest_CanceledStillPrintsEveryRun(t *testing.T) {
	e := newBestEnv(t)
	started := t.TempDir()
	p := fakeWorker(`touch "` + started + `/$$"; exec sleep 30`)["fake"]
	p.Name = "slow"
	e.profiles["slow"] = p
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { // cancel once three workers run and the fourth waits
		for ctx.Err() == nil {
			if workers, err := os.ReadDir(started); err == nil && len(workers) == 3 {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	var out, errOut bytes.Buffer
	code := runCommands(ctx, []string{"run", "--task", e.plan, "--repo", e.repo, "--n", "4", "--profile", "slow", "--verify", "true"}, &out, &errOut, withProfiles(e.profiles))

	assert.Equal(t, 1, code)
	var g groupResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &g), errOut.String())
	require.Len(t, g.Runs, 4)
	waiting := 0
	for _, r := range g.Runs {
		assert.NotEqual(t, "ok", r.Status)
		assert.FileExists(t, filepath.Join(r.LogDir, "result.json"))
		if r.Error == "canceled before the worker started" {
			waiting++
		}
	}
	assert.Equal(t, 1, waiting, "the run that waited for its turn never starts")
}
