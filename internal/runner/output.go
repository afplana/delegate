package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Usage is what one worker run consumed, as the worker CLI reports it.
type Usage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	// CostUSD is nil when the CLI reports no cost (Cursor, Codex).
	CostUSD *float64
}

// Reply is what a worker's stdout says about its run.
type Reply struct {
	// Text is the worker's final message.
	Text string
	// Usage is nil when stdout has no token counts.
	Usage *Usage
	// Failure is the CLI's own reason for not finishing. Empty otherwise.
	Failure string
}

// ParseFunc reads a worker's stdout. It returns an error when stdout is not in
// the expected shape, e.g. a worker that crashed before printing JSON; callers
// then use stdout as is.
type ParseFunc func(stdout string) (Reply, error)

// ParseClaudeJSON reads `claude -p --output-format json` output.
func ParseClaudeJSON(stdout string) (Reply, error) {
	var out struct {
		Result       string   `json:"result"`
		TotalCostUSD *float64 `json:"total_cost_usd"`
		Usage        struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		return Reply{}, fmt.Errorf("parse claude json: %w", err)
	}
	return Reply{Text: out.Result, Usage: &Usage{
		InputTokens:      out.Usage.InputTokens,
		OutputTokens:     out.Usage.OutputTokens,
		CacheReadTokens:  out.Usage.CacheReadInputTokens,
		CacheWriteTokens: out.Usage.CacheCreationInputTokens,
		CostUSD:          out.TotalCostUSD,
	}}, nil
}

// ParseCodexJSON reads `codex exec --json` output: one event per line. The
// reply is the last agent message. Codex reports no cost, and no usage for a
// turn that did not complete.
func ParseCodexJSON(stdout string) (Reply, error) {
	var (
		reply     Reply
		lastError string
		isCodex   bool
	)
	for line := range strings.Lines(stdout) {
		var event struct {
			Type string `json:"type"`
			Item struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
			Message string `json:"message"`
			Error   struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage struct {
				InputTokens       int64 `json:"input_tokens"`
				CachedInputTokens int64 `json:"cached_input_tokens"`
				OutputTokens      int64 `json:"output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			continue // a worker killed at its timeout leaves half a line
		}
		switch event.Type {
		case "thread.started":
			isCodex = true
		case "item.completed":
			lastError = "" // it went on, so the error was a retry
			if event.Item.Type == "agent_message" {
				reply.Text = event.Item.Text
			}
		case "turn.failed":
			reply.Failure = event.Error.Message
		case "error":
			lastError = event.Message
		case "turn.completed":
			if reply.Usage == nil {
				reply.Usage = &Usage{}
			}
			// input_tokens includes the cached ones; Usage keeps them apart.
			// It also includes those written to the cache, so they are not
			// reported again as CacheWriteTokens.
			reply.Usage.InputTokens += max(0, event.Usage.InputTokens-event.Usage.CachedInputTokens)
			reply.Usage.OutputTokens += event.Usage.OutputTokens
			reply.Usage.CacheReadTokens += event.Usage.CachedInputTokens
			reply.Failure, lastError = "", ""
		}
	}
	if !isCodex {
		return Reply{}, errors.New("parse codex json: no thread.started event")
	}
	if reply.Failure == "" {
		reply.Failure = lastError // nothing came after it
	}
	return reply, nil
}

// ParseCursorJSON reads `cursor-agent -p --output-format json` output.
// Cursor reports tokens but no cost.
func ParseCursorJSON(stdout string) (Reply, error) {
	var out struct {
		Result string `json:"result"`
		Usage  struct {
			InputTokens      int64 `json:"inputTokens"`
			OutputTokens     int64 `json:"outputTokens"`
			CacheReadTokens  int64 `json:"cacheReadTokens"`
			CacheWriteTokens int64 `json:"cacheWriteTokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		return Reply{}, fmt.Errorf("parse cursor json: %w", err)
	}
	return Reply{Text: out.Result, Usage: &Usage{
		InputTokens:      out.Usage.InputTokens,
		OutputTokens:     out.Usage.OutputTokens,
		CacheReadTokens:  out.Usage.CacheReadTokens,
		CacheWriteTokens: out.Usage.CacheWriteTokens,
	}}, nil
}
