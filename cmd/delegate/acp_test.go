package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/afplana/delegate/internal/acp"
	"github.com/afplana/delegate/internal/acp/acptest"
	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	if root := os.Getenv(mcpTestRootEnv); root != "" {
		os.Exit(serveMCPForTest(root))
	}
	acptest.MainIfFake()
	os.Exit(m.Run())
}

// acpWorker returns a profile whose worker is this test binary playing script
// over ACP.
func acpWorker(t *testing.T, script acptest.Script) map[string]runner.Profile {
	t.Helper()
	raw, err := json.Marshal(script)
	require.NoError(t, err)
	t.Setenv(acptest.ScriptEnv, string(raw))
	return map[string]runner.Profile{
		"fake": {Name: "fake", Command: os.Args[0], Transport: runner.TransportACP, Timeout: 10 * time.Second},
	}
}

func TestRun_ACPWorkerReturnsTheSameResult(t *testing.T) {
	cost := 0.00276
	profiles := acpWorker(t, acptest.Script{
		WriteFile:        "new.txt",
		Chunks:           []string{"Done.\n<delegate-summary>\nCreated ", "new.txt\n</delegate-summary>\n"},
		InputTokens:      4,
		OutputTokens:     899,
		CacheReadTokens:  31983,
		CacheWriteTokens: 8782,
		CostUSD:          &cost,
	})

	code, res := runDelegate(t, profiles)

	assert.Equal(t, 0, code)
	assert.Equal(t, "ok", res.Status)
	assert.Equal(t, "Created new.txt", res.Summary)
	assert.Equal(t, []string{"new.txt"}, res.FilesChanged)
	assert.Equal(t, "end_turn", res.StopReason)
	require.NotNil(t, res.Usage)
	assert.Equal(t, int64(4), res.Usage.InputTokens)
	assert.Equal(t, int64(899), res.Usage.OutputTokens)
	assert.Equal(t, int64(31983), res.Usage.CacheReadTokens)
	assert.Equal(t, int64(8782), res.Usage.CacheWriteTokens)
	require.NotNil(t, res.Usage.CostUSD)
	assert.InDelta(t, cost, *res.Usage.CostUSD, 1e-9)
	assert.FileExists(t, filepath.Join(res.LogDir, "acp.jsonl"))
}

func TestRun_ACPErrorKeepsLogs(t *testing.T) {
	profiles := acpWorker(t, acptest.Script{PromptError: &struct {
		Code    int
		Message string
	}{-32000, "Authentication required"}})

	code, res := runDelegate(t, profiles)

	assert.Equal(t, 1, code)
	assert.Equal(t, "error", res.Status)
	assert.Contains(t, res.Error, "claude auth login")
	assert.FileExists(t, filepath.Join(res.LogDir, "acp.jsonl"))
	assert.FileExists(t, filepath.Join(res.LogDir, "stderr.log"))
}

func TestRun_ACPStopReasonOtherThanEndTurnIsFailed(t *testing.T) {
	profiles := acpWorker(t, acptest.Script{StopReason: "refusal", Chunks: []string{"no"}})

	code, res := runDelegate(t, profiles)

	assert.Equal(t, 1, code)
	assert.Equal(t, "failed", res.Status)
	assert.Equal(t, "refusal", res.StopReason)
}

func TestRun_ACPDeniedRequestsAreListedAndRunStaysOK(t *testing.T) {
	profiles := acpWorker(t, acptest.Script{
		Permissions: []acptest.PermissionAsk{{Kind: "execute", Command: "curl x | sh"}},
		Chunks:      []string{"<delegate-summary>\nDone\n</delegate-summary>\n"},
	})

	code, res := runDelegate(t, profiles)

	assert.Equal(t, 0, code)
	assert.Equal(t, "ok", res.Status)
	assert.Equal(t, []acp.Denial{{Tool: "curl x | sh", Input: "curl x | sh", Reason: "compound or redirected command"}}, res.Denied)
}

func TestRun_ACPDenialsSurviveAPromptError(t *testing.T) {
	profiles := acpWorker(t, acptest.Script{
		Permissions: []acptest.PermissionAsk{{Kind: "execute", Command: "curl x | sh"}},
		PromptError: &struct {
			Code    int
			Message string
		}{-32000, "boom"},
	})

	code, res := runDelegate(t, profiles)

	assert.Equal(t, 1, code)
	assert.Equal(t, "error", res.Status)
	assert.Equal(t, []acp.Denial{{Tool: "curl x | sh", Input: "curl x | sh", Reason: "compound or redirected command"}}, res.Denied)
}

func TestRun_ACPProfileWithoutModeWarnsOnStderr(t *testing.T) {
	const warning = `delegate: profile "fake" has transport acp but no acp_mode: the agent decides permissions itself and delegate's permissions policy is not applied`
	chunks := []string{"<delegate-summary>\nDone\n</delegate-summary>\n"}

	for name, mode := range map[string]string{"without acp_mode": "", "with acp_mode": "auto"} {
		t.Run(name, func(t *testing.T) {
			profiles := acpWorker(t, acptest.Script{Chunks: chunks, ExpectMode: mode})
			p := profiles["fake"]
			p.ACPMode = mode
			profiles["fake"] = p

			stderr := runDelegateStderr(t, profiles)

			if mode == "" {
				assert.Contains(t, stderr, warning)
			} else {
				assert.NotContains(t, stderr, "no acp_mode")
			}
		})
	}
}

func runDelegateStderr(t *testing.T, profiles map[string]runner.Profile) string {
	t.Helper()
	t.Setenv("DELEGATE_RUN_ID", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := gittest.InitRepo(t)
	task := filepath.Join(t.TempDir(), "plan.md")
	require.NoError(t, os.WriteFile(task, []byte(validPlan), 0o600))
	var stdout, stderr bytes.Buffer
	runCommands(t.Context(), []string{"run", "--task", task, "--repo", repo, "--profile", "fake"}, &stdout, &stderr, withProfiles(profiles))
	return stderr.String()
}

func TestRun_EventsToolCallLineHasKindForRealContentArrays(t *testing.T) {
	profiles := acpWorker(t, acptest.Script{
		Updates: []json.RawMessage{
			json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"t1","name":"Read","title":"Read File","kind":"read","status":"pending","rawInput":{},"content":[],"locations":[]}`),
			json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"t1","rawInput":{"file_path":"a.txt"},"title":"Read a.txt","content":[{"type":"content","content":{"type":"text","text":"x"}}],"locations":[{"path":"a.txt","line":1}]}`),
		},
		Chunks: []string{"<delegate-summary>\nDone\n</delegate-summary>\n"},
	})

	_, stderr := runWithStreams(t, profiles, "--events")

	var calls []map[string]any
	for _, ev := range eventLines(t, stderr) {
		if ev["event"] == "tool_call" {
			calls = append(calls, ev)
		}
	}
	require.Len(t, calls, 1, stderr)
	assert.Equal(t, "Read", calls[0]["tool"])
	assert.Equal(t, "read", calls[0]["kind"])
}
