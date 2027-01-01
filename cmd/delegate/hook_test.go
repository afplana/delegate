package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hookEnv is a repo with a committed file above the default line limit.
type hookEnv struct {
	t    *testing.T
	repo string
	big  string
}

func newHookEnv(t *testing.T) hookEnv {
	t.Helper()
	t.Setenv("DELEGATE_RUN_ID", "")
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "delegate"), []byte("#!/bin/sh\n"), 0o700)) //nolint:gosec // G306: must be executable
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	e := hookEnv{t: t, repo: gittest.InitRepo(t)}
	e.big = e.commit("big.go", lines(351))
	return e
}

func lines(n int) string { return strings.Repeat("x\n", n) }

func (e hookEnv) write(name, content string) string {
	e.t.Helper()
	path := filepath.Join(e.repo, name)
	require.NoError(e.t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(e.t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func (e hookEnv) commit(name, content string) string {
	e.t.Helper()
	path := e.write(name, content)
	gittest.Run(e.t, e.repo, "add", "--", name)
	gittest.Run(e.t, e.repo, "commit", "--message", "add file")
	return path
}

// raw sends stdin to `delegate hook <args>`.
func (e hookEnv) raw(stdin string, args ...string) (code int, stdout, stderr string) {
	e.t.Helper()
	in := filepath.Join(e.t.TempDir(), "stdin")
	require.NoError(e.t, os.WriteFile(in, []byte(stdin), 0o600))
	f, err := os.Open(in) //nolint:gosec // G304: a file this test wrote
	require.NoError(e.t, err)
	old := os.Stdin
	os.Stdin = f
	defer func() {
		os.Stdin = old
		_ = f.Close()
	}()
	profiles := fakeWorker("true")
	profiles["claude-haiku"] = runner.Profile{Name: "claude-haiku", Command: "sh", Timeout: time.Second}
	profiles["missing"] = runner.Profile{Name: "missing", Command: "no-such-cli", Timeout: time.Second}
	var out, errOut bytes.Buffer
	code = runCommands(e.t.Context(), append([]string{"hook"}, args...), &out, &errOut, withProfiles(profiles))
	return code, out.String(), errOut.String()
}

// read sends a Read call and returns the reason it was denied, or "".
func (e hookEnv) read(input map[string]any, args ...string) string {
	e.t.Helper()
	call, err := json.Marshal(map[string]any{
		"hook_event_name": "PreToolUse", "tool_name": "Read", "cwd": e.repo, "tool_input": input,
	})
	require.NoError(e.t, err)
	code, stdout, stderr := e.raw(string(call), append([]string{"read"}, args...)...)
	require.Equal(e.t, 0, code, stderr)
	require.Empty(e.t, stderr)
	if stdout == "" {
		return ""
	}
	var got struct {
		HookSpecificOutput struct {
			HookEventName            string `json:"hookEventName"`
			PermissionDecision       string `json:"permissionDecision"`
			PermissionDecisionReason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	require.NoError(e.t, json.Unmarshal([]byte(stdout), &got), stdout)
	assert.Equal(e.t, "PreToolUse", got.HookSpecificOutput.HookEventName)
	assert.Equal(e.t, "deny", got.HookSpecificOutput.PermissionDecision)
	require.NotEmpty(e.t, got.HookSpecificOutput.PermissionDecisionReason)
	return got.HookSpecificOutput.PermissionDecisionReason
}

func TestHookReadDeniesALargeFile(t *testing.T) {
	e := newHookEnv(t)

	reason := e.read(map[string]any{"file_path": e.big})

	assert.Contains(t, reason, "has 351 lines")
	assert.Contains(t, reason, "delegate ask --facts --profile 'claude-haiku' --repo '"+e.repo+"'")
	assert.Contains(t, reason, "big.go")
	assert.Contains(t, reason, "offset and limit")
}

func TestHookReadAllows(t *testing.T) {
	e := newHookEnv(t)
	outside := filepath.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(outside, []byte(lines(351)), 0o600))
	changed := e.commit("changed.go", lines(351))
	e.write("changed.go", lines(352))
	e.commit(".gitignore", "secret.env\n")

	for name, input := range map[string]map[string]any{
		"with offset":       {"file_path": e.big, "offset": 10},
		"with limit":        {"file_path": e.big, "limit": 1000},
		"at the line limit": {"file_path": e.commit("small.go", lines(350))},
		"a binary file":     {"file_path": e.commit("image.bin", "\x00"+lines(351))},
		"binary after text": {"file_path": e.commit("late.bin", lines(100_000)+"\x00")},
		"a huge file":       {"file_path": e.commit("huge.txt", strings.Repeat(strings.Repeat("x", 1000)+"\n", 11_000))},
		"a PDF":             {"file_path": e.commit("doc.pdf", lines(351))},
		"a notebook":        {"file_path": e.commit("book.ipynb", lines(351))},
		// The reader would see the old version, or nothing.
		"uncommitted changes": {"file_path": changed},
		"an untracked file":   {"file_path": e.write("new.go", lines(351))},
		"an ignored file":     {"file_path": e.write("secret.env", lines(351))},
		"outside a repo":      {"file_path": outside},
		"a missing file":      {"file_path": filepath.Join(e.repo, "nope.go")},
		"a directory":         {"file_path": e.repo},
		"no path":             {},
	} {
		t.Run(name, func(t *testing.T) {
			e.t = t
			assert.Empty(t, e.read(input))
		})
	}
}

func TestHookReadCountsALastLineWithoutNewline(t *testing.T) {
	e := newHookEnv(t)
	path := e.commit("tail.go", lines(350)+"last")
	assert.NotEmpty(t, e.read(map[string]any{"file_path": path}))
}

func TestHookReadNullOffsetAndLimitIsAFullRead(t *testing.T) {
	e := newHookEnv(t)
	assert.NotEmpty(t, e.read(map[string]any{"file_path": e.big, "offset": nil, "limit": nil}))
}

func TestHookReadRelativePathIsFromTheSessionsFolder(t *testing.T) {
	e := newHookEnv(t)
	assert.NotEmpty(t, e.read(map[string]any{"file_path": "big.go"}))
}

func TestHookReadMaxLines(t *testing.T) {
	e := newHookEnv(t)
	assert.Empty(t, e.read(map[string]any{"file_path": e.big}, "--max-lines", "351"))
	assert.Contains(t, e.read(map[string]any{"file_path": e.big}, "--max-lines", "100"), "has 351 lines")
}

func TestHookReadProfile(t *testing.T) {
	e := newHookEnv(t)
	assert.Contains(t, e.read(map[string]any{"file_path": e.big}, "--profile", "fake"), "--profile 'fake'")
	// Without its CLI the reader can't answer.
	assert.Empty(t, e.read(map[string]any{"file_path": e.big}, "--profile", "missing"))
}

// A worker must read files itself: it can't start another delegate.
func TestHookReadAllowsEverythingInsideARun(t *testing.T) {
	e := newHookEnv(t)
	t.Setenv("DELEGATE_RUN_ID", "20270101-000000-abcd")
	assert.Empty(t, e.read(map[string]any{"file_path": e.big}))
}

func TestHookReadIgnoresOtherTools(t *testing.T) {
	e := newHookEnv(t)
	code, stdout, _ := e.raw(`{"tool_name":"Edit","cwd":"/","tool_input":{"file_path":"`+e.big+`"}}`, "read")
	assert.Equal(t, 0, code)
	assert.Empty(t, stdout)
}

// Claude Code blocks the call on exit code 2, so a mistake must be any other.
func TestHookFailuresNeverBlock(t *testing.T) {
	e := newHookEnv(t)
	call := `{"tool_name":"Read","tool_input":{"file_path":"` + e.big + `"}}`
	for name, tc := range map[string]struct {
		stdin string
		args  []string
		want  string
	}{
		"malformed input":   {"{", []string{"read"}, "hook input"},
		"empty input":       {"", []string{"read"}, "hook input"},
		"unknown flag":      {call, []string{"read", "--nope"}, "nope"},
		"extra argument":    {call, []string{"read", "more"}, "more"},
		"bad line limit":    {call, []string{"read", "--max-lines", "0"}, "--max-lines"},
		"unknown profile":   {call, []string{"read", "--profile", "nope"}, "nope"},
		"no hook name":      {call, nil, "usage"},
		"unknown hook name": {call, []string{"write"}, "usage"},
	} {
		t.Run(name, func(t *testing.T) {
			e.t = t
			code, stdout, stderr := e.raw(tc.stdin, tc.args...)
			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, tc.want)
		})
	}
}

// The model runs the suggested command, so a file name must stay one argument.
func TestHookReadQuotesNamesInTheCommand(t *testing.T) {
	e := newHookEnv(t)
	name := "it's $(touch pwned) `x`.go"
	path := e.commit("a dir/"+name, lines(351))

	reason := e.read(map[string]any{"file_path": path})

	_, command, found := strings.Cut(reason, "\n")
	require.True(t, found, reason)
	command, _, _ = strings.Cut(command, "\n")
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `delegate() { printf '%s\n' "$@"; }; `+command) //nolint:gosec // G204: the point of the test
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	args := strings.Split(strings.TrimSpace(string(out)), "\n")
	require.Len(t, args, 8, command)
	assert.Equal(t, e.repo, args[5])
	assert.Contains(t, args[7], "a dir/"+name)
	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, left)
}

// Reading a file must not run anything a repo's config names.
func TestHookReadRunsNothingFromTheRepo(t *testing.T) {
	e := newHookEnv(t)
	filtered := e.commit("filtered.txt", lines(351))
	e.commit(".gitattributes", "*.txt filter=evil\n")
	ran := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "evil.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+ran+"'\ncat\n"), 0o700)) //nolint:gosec // G306: must be executable
	for _, key := range []string{"filter.evil.clean", "filter.evil.smudge", "core.fsmonitor", "core.pager", "diff.external"} {
		gittest.Run(t, e.repo, "config", key, script)
	}

	assert.NotEmpty(t, e.read(map[string]any{"file_path": e.big}))
	// The filter would change this one in the reader's worktree.
	assert.Empty(t, e.read(map[string]any{"file_path": filtered}))
	assert.NoFileExists(t, ran)
}

// The hook may be set up with the full path because delegate is not on PATH.
func TestHookReadNamesItsOwnPathWhenNotOnPATH(t *testing.T) {
	e := newHookEnv(t)
	dirs := slices.DeleteFunc(filepath.SplitList(os.Getenv("PATH")), func(dir string) bool {
		_, err := os.Stat(filepath.Join(dir, "delegate"))
		return err == nil
	})
	t.Setenv("PATH", strings.Join(dirs, string(os.PathListSeparator)))
	self, err := os.Executable()
	require.NoError(t, err)

	assert.Contains(t, e.read(map[string]any{"file_path": e.big}), "\n'"+self+"' ask --facts")
}

func TestHookReadFollowsASymlink(t *testing.T) {
	e := newHookEnv(t)
	link := filepath.Join(t.TempDir(), "link.go")
	require.NoError(t, os.Symlink(e.big, link))
	assert.Contains(t, e.read(map[string]any{"file_path": link}), "--repo '"+e.repo+"'")
}
