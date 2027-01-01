package runner_test

import (
	"strings"
	"testing"

	"github.com/afplana/delegate/internal/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cursorJSON is real `cursor-agent -p --output-format json` output (2026-11-10).
const cursorJSON = `{"type":"result","subtype":"success","is_error":false,"duration_ms":9827,` +
	`"duration_api_ms":9827,"result":"ok","session_id":"s","request_id":"r",` +
	`"usage":{"inputTokens":17070,"outputTokens":33,"cacheReadTokens":64,"cacheWriteTokens":0}}`

// claudeJSON follows `claude -p --output-format json` as recorded on 2026-10-23.
const claudeJSON = `{"type":"result","subtype":"success","is_error":false,"duration_ms":5000,` +
	`"num_turns":3,"result":"done\n<delegate-summary>\nok\n</delegate-summary>","total_cost_usd":0.0123,` +
	`"usage":{"input_tokens":120,"output_tokens":45,"cache_read_input_tokens":9000,"cache_creation_input_tokens":300}}`

func TestParseCursorJSON(t *testing.T) {
	reply, usage, err := runner.ParseCursorJSON(cursorJSON)

	require.NoError(t, err)
	assert.Equal(t, "ok", reply)
	assert.Equal(t, &runner.Usage{InputTokens: 17070, OutputTokens: 33, CacheReadTokens: 64}, usage)
	assert.Nil(t, usage.CostUSD, "cursor reports no cost")
}

func TestParseClaudeJSON(t *testing.T) {
	reply, usage, err := runner.ParseClaudeJSON(claudeJSON)

	require.NoError(t, err)
	assert.Equal(t, "done\n<delegate-summary>\nok\n</delegate-summary>", reply)
	require.NotNil(t, usage.CostUSD)
	assert.InDelta(t, 0.0123, *usage.CostUSD, 1e-9)
	assert.Equal(t, int64(120), usage.InputTokens)
	assert.Equal(t, int64(45), usage.OutputTokens)
	assert.Equal(t, int64(9000), usage.CacheReadTokens)
	assert.Equal(t, int64(300), usage.CacheWriteTokens)
}

func TestParsers_RejectNonJSON(t *testing.T) {
	// A worker that dies early prints plain text; the caller falls back to it.
	for name, parse := range map[string]runner.ParseFunc{"claude": runner.ParseClaudeJSON, "cursor": runner.ParseCursorJSON, "codex": runner.ParseCodexJSON} {
		t.Run(name, func(t *testing.T) {
			_, _, err := parse("Failed to authenticate: OAuth session expired\n")

			assert.Error(t, err)
		})
	}
}

// codexLimit is real `codex exec --json` output of codex-cli 0.180.0 on
// 2027-01-01, shortened, after the account's quota ran out.
const codexLimit = `{"type":"thread.started","thread_id":"01a2"}
{"type":"turn.started"}
{"type":"error","message":"You've hit your usage limit."}
{"type":"turn.failed","error":{"message":"You've hit your usage limit."}}
`

// codexJSON follows exec_events.rs of codex-cli 0.180.0.
const codexJSON = `{"type":"thread.started","thread_id":"01a2"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"I'll look first."}}
{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"ls","status":"in_progress"}}
{"type":"error","message":"Reconnecting... 1/5"}
{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"ls","status":"completed"}}
{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"done\n<delegate-summary>\nok\n</delegate-summary>"}}
{"type":"turn.completed","usage":{"input_tokens":52990,"cached_input_tokens":39573,"cache_write_input_tokens":0,"output_tokens":703,"reasoning_output_tokens":26}}
`

func TestParseCodexJSON(t *testing.T) {
	reply, usage, err := runner.ParseCodexJSON(codexJSON)

	require.NoError(t, err)
	assert.Equal(t, "done\n<delegate-summary>\nok\n</delegate-summary>", reply, "the last message, not the first")
	// Codex counts cached tokens in input_tokens; delegate keeps them apart.
	assert.Equal(t, &runner.Usage{InputTokens: 13417, OutputTokens: 703, CacheReadTokens: 39573}, usage)
}

func TestParseCodexJSON_FailedTurnSaysWhy(t *testing.T) {
	reply, usage, err := runner.ParseCodexJSON(codexLimit)

	require.NoError(t, err)
	assert.Equal(t, "You've hit your usage limit.", reply)
	assert.Nil(t, usage, "Codex reports no tokens for a failed turn")
}

func TestParseCodexJSON_FailedTurnKeepsTheLastMessage(t *testing.T) {
	out := strings.ReplaceAll(codexJSON, `{"type":"turn.completed"`, `{"type":"turn.failed","error":{"message":"limit"}}`+"\n"+`{"type":"other"`)

	reply, _, err := runner.ParseCodexJSON(out)

	require.NoError(t, err)
	assert.Equal(t, "done\n<delegate-summary>\nok\n</delegate-summary>\n\nlimit", reply)
}

// A worker killed at its timeout leaves half a line and no usage.
func TestParseCodexJSON_CutOff(t *testing.T) {
	reply, usage, err := runner.ParseCodexJSON(codexJSON[:strings.Index(codexJSON, `,"cached_input`)])

	require.NoError(t, err)
	assert.Contains(t, reply, "done")
	assert.Nil(t, usage)
}
