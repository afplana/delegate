package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fanContract = "POST /fees returns {amount, currency}"

// fanEnv is a manifest dir with n slices, each with its own git repo and plan.
type fanEnv struct {
	t     *testing.T
	dir   string
	repos []string
	state string
}

func newFanEnv(t *testing.T, n int) fanEnv {
	t.Helper()
	t.Setenv("DELEGATE_RUN_ID", "")
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	e := fanEnv{t: t, dir: t.TempDir(), state: state}
	require.NoError(t, os.WriteFile(filepath.Join(e.dir, "contract.md"), []byte(fanContract), 0o600))
	for i := range n {
		e.repos = append(e.repos, gittest.InitRepo(t))
		e.writePlan(i+1, validPlan)
	}
	return e
}

func (e fanEnv) writePlan(n int, text string) {
	e.t.Helper()
	require.NoError(e.t, os.WriteFile(filepath.Join(e.dir, fmt.Sprintf("plan%d.md", n)), []byte(text), 0o600))
}

// manifest writes m.yaml with a slice per repo; extra is spliced in after the
// group line, and sliceExtra[i] after slice i's plan line.
func (e fanEnv) manifest(extra string, sliceExtra map[int]string) string {
	e.t.Helper()
	var b strings.Builder
	b.WriteString("group: add-fees\ncontract: contract.md\n" + extra + "slices:\n")
	for i, repo := range e.repos {
		fmt.Fprintf(&b, "  - repo: %s\n    plan: plan%d.md\n    profile: fake\n%s", repo, i+1, sliceExtra[i])
	}
	path := filepath.Join(e.dir, "m.yaml")
	require.NoError(e.t, os.WriteFile(path, []byte(b.String()), 0o600))
	return path
}

func (e fanEnv) fan(profiles map[string]runner.Profile, args ...string) (int, groupResult) {
	e.t.Helper()
	var stdout, stderr bytes.Buffer
	code := runCommands(e.t.Context(), append([]string{"fan"}, args...), &stdout, &stderr, withProfiles(profiles))
	var g groupResult
	require.NoError(e.t, json.Unmarshal(stdout.Bytes(), &g), "stdout: %s\nstderr: %s", stdout.String(), stderr.String())
	assert.Equal(e.t, 1, strings.Count(stdout.String(), "\n"), "one line on stdout")
	return code, g
}

func worktreeCount(t *testing.T, state string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(state, "worktrees"))
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	return len(entries)
}

func TestFan_AllSlicesOK(t *testing.T) {
	e := newFanEnv(t, 3)
	code, g := e.fan(fakeWorker(`echo hi > new.txt`), e.manifest("", nil))

	assert.Equal(t, 0, code)
	assert.Equal(t, "add-fees", g.Group)
	assert.Equal(t, "ok", g.Status)
	require.Len(t, g.Runs, 3)
	for i, r := range g.Runs {
		assert.Equal(t, "ok", r.Status, "slice %d: %s", i+1, r.Error)
		assert.Equal(t, e.repos[i], r.Repo, "manifest order")
		assert.Equal(t, "add-fees", r.Group)
		assert.Equal(t, []string{"new.txt"}, r.FilesChanged)

		saved := readFile(t, filepath.Join(r.LogDir, "result.json"))
		var onDisk result
		require.NoError(t, json.Unmarshal([]byte(saved), &onDisk))
		assert.Equal(t, "add-fees", onDisk.Group)

		assert.Contains(t, readFile(t, filepath.Join(r.LogDir, "prompt.md")), fanContract)
		assert.Contains(t, readFile(t, filepath.Join(r.LogDir, "prompt.md")), "# Shared contract")
		assert.NotContains(t, readFile(t, filepath.Join(r.LogDir, "plan.md")), fanContract)
	}
}

func TestFan_ContractIsOptional(t *testing.T) {
	e := newFanEnv(t, 1)
	path := e.manifest("", nil)
	data := strings.Replace(readFile(t, path), "contract: contract.md\n", "", 1)
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

	_, g := e.fan(fakeWorker(`true`), path)

	assert.Equal(t, "ok", g.Status)
	assert.NotContains(t, readFile(t, filepath.Join(g.Runs[0].LogDir, "prompt.md")), "# Shared contract")
}

func TestFan_FailingVerifyFailsTheGroupOnly(t *testing.T) {
	e := newFanEnv(t, 3)
	m := e.manifest("", map[int]string{1: "    verify: [\"false\"]\n"})

	code, g := e.fan(fakeWorker(`echo hi > new.txt`), m)

	assert.Equal(t, 1, code)
	assert.Equal(t, "failed", g.Status)
	require.Len(t, g.Runs, 3)
	assert.Equal(t, "ok", g.Runs[0].Status)
	assert.Equal(t, "ok", g.Runs[1].Status, "the worker itself succeeded")
	require.Len(t, g.Runs[1].Verify, 1)
	assert.NotZero(t, g.Runs[1].Verify[0].Exit)
	assert.Equal(t, "ok", g.Runs[2].Status)
}

func TestFan_NeedsInputWhenASliceAsks(t *testing.T) {
	e := newFanEnv(t, 2)
	_, g := e.fan(fakeWorker(`echo "<delegate-question>Which?</delegate-question>"`), e.manifest("", nil))

	assert.Equal(t, "needs_input", g.Status)
	assert.Equal(t, "Which?", g.Runs[0].Question)
}

func TestFan_InvalidSliceStopsBeforeAnyWorktree(t *testing.T) {
	e := newFanEnv(t, 3)
	e.writePlan(2, "# Goal\nOnly a goal.\n")

	code, g := e.fan(fakeWorker(`echo hi > new.txt`), e.manifest("", nil))

	assert.Equal(t, 1, code)
	assert.Equal(t, "error", g.Status)
	assert.Contains(t, g.Error, "slice 2")
	assert.Contains(t, g.Error, "plan missing sections: Steps, Acceptance criteria")
	assert.NotContains(t, g.Error, "slice 1")
	assert.Empty(t, g.Runs)
	assert.Zero(t, worktreeCount(t, e.state), "no worktree for any slice")
	assert.NoDirExists(t, filepath.Join(e.state, "runs"))
}

func TestFan_ReportsEverySliceProblem(t *testing.T) {
	e := newFanEnv(t, 3)
	e.writePlan(1, "# Goal\nx\n")
	notRepo := t.TempDir()
	e.repos[2] = notRepo
	m := e.manifest("", map[int]string{1: "    verify: [\"true\"]\n"})
	data := strings.Replace(readFile(t, m), "profile: fake\n    verify", "profile: nope\n    verify", 1)
	require.NoError(t, os.WriteFile(m, []byte(data), 0o600))

	_, g := e.fan(fakeWorker(`true`), m)

	assert.Equal(t, "error", g.Status)
	assert.Contains(t, g.Error, "slice 1")
	assert.Contains(t, g.Error, `slice 2`)
	assert.Contains(t, g.Error, `unknown profile "nope"`)
	assert.Contains(t, g.Error, "slice 3")
	assert.Zero(t, worktreeCount(t, e.state))
}

func TestFan_SameRepoTwiceIsAnError(t *testing.T) {
	e := newFanEnv(t, 2)
	e.repos[1] = e.repos[0]

	code, g := e.fan(fakeWorker(`true`), e.manifest("", nil))

	assert.Equal(t, 1, code)
	assert.Equal(t, "error", g.Status)
	assert.Contains(t, g.Error, "already slice 1")
	assert.Zero(t, worktreeCount(t, e.state))
}

func TestFan_ParallelOneRunsSlicesOneAtATime(t *testing.T) {
	e := newFanEnv(t, 3)
	lock := filepath.Join(t.TempDir(), "lock")
	overlap := filepath.Join(t.TempDir(), "overlap")
	script := fmt.Sprintf(`mkdir %[1]s || echo overlap > %[2]s; sleep 0.2; rmdir %[1]s`, lock, overlap)

	_, g := e.fan(fakeWorker(script), e.manifest("parallel: 1\n", nil))

	assert.Equal(t, "ok", g.Status)
	assert.NoFileExists(t, overlap, "two workers ran at the same time")
}

func TestFan_ParallelFlagOverridesTheManifest(t *testing.T) {
	e := newFanEnv(t, 3)
	lock := filepath.Join(t.TempDir(), "lock")
	overlap := filepath.Join(t.TempDir(), "overlap")
	script := fmt.Sprintf(`mkdir %[1]s || echo overlap > %[2]s; sleep 0.2; rmdir %[1]s`, lock, overlap)

	_, g := e.fan(fakeWorker(script), e.manifest("parallel: 3\n", nil), "--parallel", "1")

	assert.Equal(t, "ok", g.Status)
	assert.NoFileExists(t, overlap)
}

func TestFan_RejectsParallelOutOfRange(t *testing.T) {
	e := newFanEnv(t, 1)
	_, g := e.fan(fakeWorker(`true`), e.manifest("", nil), "--parallel", "9")

	assert.Equal(t, "error", g.Status)
	assert.Contains(t, g.Error, "parallel 9")
}

func TestFan_RefusesToStartInsideAnotherRun(t *testing.T) {
	t.Setenv("DELEGATE_RUN_ID", "outer-run")
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"fan", "m.yaml"}, &stdout, &stderr, withProfiles(fakeWorker("true")))

	var g groupResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &g), "stdout: %s", stdout.String())
	assert.Equal(t, 1, code)
	assert.Equal(t, "error", g.Status)
	assert.Equal(t, "nested delegate fan inside run outer-run", g.Error)
}

func TestFan_UsageErrors(t *testing.T) {
	for name, args := range map[string][]string{
		"no manifest": {"fan"},
		"extra arg":   {"fan", "a.yaml", "b.yaml"},
		"bad flag":    {"fan", "--nope", "a.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runCommands(t.Context(), args, &stdout, &stderr, withProfiles(fakeWorker("true")))
			assert.Equal(t, 2, code)
			assert.Empty(t, stdout.String())
		})
	}
}

func TestFan_MissingManifestIsAnErrorResult(t *testing.T) {
	t.Setenv("DELEGATE_RUN_ID", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var stdout, stderr bytes.Buffer

	code := runCommands(t.Context(), []string{"fan", filepath.Join(t.TempDir(), "nope.yaml")}, &stdout, &stderr, withProfiles(fakeWorker("true")))

	var g groupResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &g))
	assert.Equal(t, 1, code)
	assert.Equal(t, "error", g.Status)
	assert.Contains(t, g.Error, "read manifest")
}

func TestGroupStatus(t *testing.T) {
	ok := result{Status: "ok"}
	badVerify := result{Status: "ok", Verify: []verifyResult{{Exit: 1}}}
	tests := []struct {
		name string
		runs []result
		want string
	}{
		{"all ok", []result{ok, ok}, "ok"},
		{"verify exit", []result{ok, badVerify}, "failed"},
		{"error wins", []result{{Status: "needs_input"}, {Status: "error"}, {Status: "failed"}}, "error"},
		{"needs input beats failed", []result{{Status: "failed"}, {Status: "needs_input"}}, "needs_input"},
		{"timeout is failed", []result{ok, {Status: "timeout"}}, "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, groupStatus(tt.runs))
		})
	}
}

func TestSaveGroup_CollisionKeepsTheEarlierResult(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	g := groupResult{Group: "add-fees", Runs: []result{{RunID: "20261221-121500-1a2b3c4d"}}}
	require.NoError(t, saveGroup(g, []byte("first"), time.Now()))

	err := saveGroup(g, []byte("second"), time.Now())

	require.ErrorIs(t, err, fs.ErrExist)
	state, err := stateDir()
	require.NoError(t, err)
	assert.Equal(t, "first", readFile(t, filepath.Join(state, "groups", "add-fees-20261221-121500-1a2b3c4d", groupFileName)))
}
