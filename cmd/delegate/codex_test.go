package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/afplana/delegate/internal/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A codex turn that failed after the worker had already reported.
const codexFailed = `printf '%s\n' '{"type":"thread.started"}' \
  '{"type":"item.completed","item":{"type":"agent_message","text":"<delegate-summary>half done</delegate-summary>"}}' \
  '{"type":"turn.failed","error":{"message":"usage limit"}}'; exit `

func TestCodex_AFailedTurnSaysWhyInError(t *testing.T) {
	for _, exit := range []string{"1", "0"} {
		t.Run("exit "+exit, func(t *testing.T) {
			e := newBestEnv(t)
			p := fakeWorker(codexFailed + exit)["fake"]
			p.Name, p.Parse = "codex", runner.ParseCodexJSON
			e.profiles["codex"] = p

			code, stdout, stderr := e.exec("--profile", "codex")

			assert.Equal(t, 1, code)
			var res result
			require.NoError(t, json.Unmarshal([]byte(stdout), &res), stderr)
			assert.Equal(t, "failed", res.Status)
			assert.Equal(t, "usage limit", res.Error)
			assert.Equal(t, "half done", res.Summary)
			log, err := os.ReadFile(filepath.Join(res.LogDir, "stdout.log"))
			require.NoError(t, err)
			assert.Contains(t, string(log), "turn.failed", "the raw events are kept")
		})
	}
}
