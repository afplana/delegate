package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runStatusCmd(t *testing.T, id string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runCommands(t.Context(), []string{"status", id}, &stdout, &stderr, withProfiles(fakeWorker("true")))
	return code, stdout.String(), stderr.String()
}

func TestStatus_PrintsAStoredRun(t *testing.T) {
	_, res := runDelegate(t, fakeWorker(`echo hi > new.txt`))

	code, out, _ := runStatusCmd(t, res.RunID)

	assert.Equal(t, 0, code)
	assert.Equal(t, readFile(t, filepath.Join(res.LogDir, "result.json"))+"\n", out)
}

func TestStatus_PrintsTheGroupLine(t *testing.T) {
	e := newFanEnv(t, 3)
	var stdout, stderr bytes.Buffer
	runCommands(t.Context(), []string{"fan", e.manifest("", nil)}, &stdout, &stderr, withProfiles(fakeWorker(`echo hi > new.txt`)))

	code, out, _ := runStatusCmd(t, "add-fees")

	assert.Equal(t, 0, code)
	assert.Equal(t, stdout.String(), out)
	assert.Contains(t, out, `"group":"add-fees"`)
	assert.Contains(t, out, `"status":"ok"`)
}

func TestStatus_PrintsTheNewestFanOfAGroup(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	state, err := stateDir()
	require.NoError(t, err)
	for id, body := range map[string]string{
		"add-fees-20261201-100000-aaaa":     `{"group":"add-fees","status":"failed"}`,
		"add-fees-20261202-100000-1a2b3c4d": `{"group":"add-fees","status":"ok"}`,
		"add-fees-x-20261203-100000-cccc":   `{"group":"add-fees-x","status":"error"}`,
	} {
		dir := filepath.Join(state, "groups", id)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "group.json"), []byte(body+"\n"), 0o600))
	}

	_, out, _ := runStatusCmd(t, "add-fees")

	assert.Equal(t, `{"group":"add-fees","status":"ok"}`+"\n", out)
}

func TestStatus_RefusesPathTricksAndUnknownIDs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, id := range []string{"../x", "..", "a/b", "no-such-group", "20261201-100000-dead"} {
		code, out, errOut := runStatusCmd(t, id)
		assert.Equal(t, 1, code, id)
		assert.Empty(t, out, id)
		assert.Contains(t, errOut, "no run or group", id)
	}
}

func TestStatus_Usage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runCommands(t.Context(), []string{"status"}, &stdout, &stderr, withProfiles(fakeWorker("true")))
	assert.Equal(t, 2, code)
	assert.True(t, strings.Contains(stderr.String(), "usage: delegate status"))
}

func TestRunIDSuffix_AcceptsOldAndNewIDs(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"20261201-100000-dead", true},     // id from before 32-bit suffixes
		{"20261201-100000-1a2b3c4d", true}, // new id
		{"20261201-100000-1a2b3c", false},  // 6 hex chars
		{"20261201-100000-1a2b3c4d5", false},
		{"20261201-100000-XYZW", false},
	} {
		assert.Equal(t, tc.want, runIDSuffix.MatchString(tc.id), tc.id)
	}
}
