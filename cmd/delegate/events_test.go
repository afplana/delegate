package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/acp"
	"github.com/afplana/delegate/internal/acp/acptest"
	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runWithStreams runs `delegate run` and returns stdout and stderr.
func runWithStreams(t *testing.T, profiles map[string]runner.Profile, extraArgs ...string) (string, string) {
	t.Helper()
	t.Setenv("DELEGATE_RUN_ID", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := gittest.InitRepo(t)
	task := filepath.Join(t.TempDir(), "plan.md")
	require.NoError(t, os.WriteFile(task, []byte(validPlan), 0o600))
	var stdout, stderr bytes.Buffer
	args := append([]string{"run", "--task", task, "--repo", repo, "--profile", "fake"}, extraArgs...)
	runCommands(t.Context(), args, &stdout, &stderr, withProfiles(profiles))
	return stdout.String(), stderr.String()
}

// eventLines returns the JSON lines of stderr; other lines are warnings.
func eventLines(t *testing.T, stderr string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(stderr, "\n") {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m), line)
		out = append(out, m)
	}
	return out
}

func TestRun_EventsPrintProgressOnStderr(t *testing.T) {
	profiles := acpWorker(t, acptest.Script{
		Updates: []json.RawMessage{
			json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"t1","name":"Bash","kind":"execute","rawInput":{"command":"secret-command"}}`),
			json.RawMessage(`{"sessionUpdate":"plan","entries":[{"status":"completed"},{"status":"pending"}]}`),
		},
		Chunks: []string{"<delegate-summary>\nDone\n</delegate-summary>\n"},
	})

	stdout, stderr := runWithStreams(t, profiles, "--events")

	events := eventLines(t, stderr)
	require.Len(t, events, 4, stderr)
	var names []any
	for _, ev := range events {
		names = append(names, ev["event"])
		assert.Contains(t, ev, "elapsed_s")
	}
	assert.Equal(t, []any{"started", "tool_call", "plan", "finished"}, names)
	assert.NotEmpty(t, events[0]["run_id"])
	assert.Equal(t, "Bash", events[1]["tool"])
	assert.EqualValues(t, 2, events[2]["steps"])
	assert.EqualValues(t, 1, events[2]["done"])
	assert.Equal(t, "ok", events[3]["status"])
	assert.NotContains(t, stderr, "secret-command")

	var res result
	require.NoError(t, json.Unmarshal([]byte(stdout), &res), "stdout is one result line: %s", stdout)
	assert.Equal(t, events[0]["run_id"], res.RunID)
	assert.Equal(t, 1, strings.Count(stdout, "\n"))
}

func TestRun_WithoutEventsStderrHasNoEventLines(t *testing.T) {
	profiles := acpWorker(t, acptest.Script{
		Updates: []json.RawMessage{
			json.RawMessage(`{"sessionUpdate":"plan","entries":[{"status":"pending"}]}`),
		},
	})

	_, stderr := runWithStreams(t, profiles)

	assert.Empty(t, eventLines(t, stderr))
}

func TestRun_EventsForAnExecProfileAreStartedAndFinished(t *testing.T) {
	_, stderr := runWithStreams(t, fakeWorker(`printf '<delegate-summary>\nok\n</delegate-summary>\n'`), "--events")

	events := eventLines(t, stderr)
	require.Len(t, events, 2, stderr)
	assert.Equal(t, "started", events[0]["event"])
	assert.Equal(t, "finished", events[1]["event"])
	assert.Equal(t, "ok", events[1]["status"])
}

// gatedWriter blocks every Write until release is closed.
type gatedWriter struct {
	release chan struct{}
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	<-g.release
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.buf.Write(p)
}

func TestEventWriter_EmitNeverBlocksAndCloseReportsDrops(t *testing.T) {
	w := &gatedWriter{release: make(chan struct{})}
	ew := newEventWriter(w)

	done := make(chan struct{})
	go func() {
		for range 400 {
			ew.Emit(acp.Event{Event: "plan"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Emit blocked on a stuck writer")
	}
	close(w.release)
	ew.Close()

	lines := strings.Split(strings.TrimSpace(w.buf.String()), "\n")
	var last struct {
		Event string `json:"event"`
		Count int    `json:"count"`
	}
	require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &last))
	assert.Equal(t, "dropped", last.Event)
	assert.Positive(t, last.Count)
	assert.Equal(t, 400, len(lines)-1+last.Count, "every event is written or counted")
}
