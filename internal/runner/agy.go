package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/afplana/delegate/internal/acp"
)

// maxAgyContinues is how often a turn that agy cut short is continued.
const maxAgyContinues = 5

// agyContinuePrompt never offers a way around the denial: permissions are the
// profile's business.
const agyContinuePrompt = "The last action was denied and cannot be approved in this session. Do not retry it or " +
	"work around it, and do not start subagents. Finish the original task without it, then give your complete final " +
	"answer in the format the task asked for, even if you already gave part of it."

// agyTurn is what `agy --print --output-format json` prints (Antigravity CLI).
type agyTurn struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Response       string `json:"response"`
	Error          string `json:"error"`
	// Usage counts the whole conversation so far, not only this turn.
	Usage struct {
		InputTokens     int64 `json:"input_tokens"`
		OutputTokens    int64 `json:"output_tokens"`
		CacheReadTokens int64 `json:"cache_read_tokens"`
	} `json:"usage"`
	DeniedActions []struct {
		Action string `json:"action"`
	} `json:"denied_actions"`
}

func parseAgyTurn(stdout string) (agyTurn, error) {
	var turn agyTurn
	if err := json.Unmarshal([]byte(stdout), &turn); err != nil {
		return turn, fmt.Errorf("parse agy json: %w", err)
	}
	if turn.Status == "" {
		return turn, errors.New("parse agy json: no status")
	}
	return turn, nil
}

// runAgy runs agy until it gives a complete answer. In print mode agy can't ask
// for permission: it denies the action, ends the turn there and still reports
// success. So a turn with denied actions is continued without them. ctx already
// carries the profile timeout, which covers all turns.
func runAgy(ctx context.Context, profile Profile, task Task) (Result, error) {
	var total Result
	args := profile.Args
	for continues := 0; ; continues++ {
		res, err := runExec(ctx, profile, task)
		total.Log += res.Output
		total.Stderr += res.Stderr
		total.ExitCode, total.TimedOut = res.ExitCode, res.TimedOut
		if err != nil {
			return total, err
		}
		turn, err := parseAgyTurn(res.Output)
		if err != nil {
			if res.TimedOut {
				return total, nil // what earlier turns said is still the best reply
			}
			total.Output = res.Output // e.g. why it crashed
			said := strings.TrimSpace(res.Output)
			if said == "" {
				said = "no message; see stderr.log in log_dir"
			}
			if res.ExitCode == 0 {
				total.Incomplete = fmt.Sprintf("agy printed no JSON result (the profile's args need --output-format json): %.300s", said)
			} else {
				total.Incomplete = fmt.Sprintf("agy exited with code %d: %.300s", res.ExitCode, said)
			}
			return total, nil
		}
		total.Output = turn.Response
		if u := turn.Usage; u.InputTokens > 0 || total.Usage == nil {
			total.Usage = &Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CacheReadTokens: u.CacheReadTokens}
		}
		var denied []string
		for _, d := range turn.DeniedActions {
			denied = append(denied, d.Action)
			total.Denied = append(total.Denied, acp.Denial{Tool: d.Action, Reason: "the profile doesn't allow it, and agy can't ask in print mode"})
		}
		switch {
		case res.ExitCode != 0 || turn.Status != "SUCCESS":
			total.Incomplete = strings.TrimSpace(fmt.Sprintf("agy ended with status %s: %s", turn.Status, turn.Error))
			return total, nil
		case len(denied) == 0:
			if strings.TrimSpace(turn.Response) == "" {
				total.Incomplete = "agy finished without an answer"
			}
			return total, nil
		case continues == maxAgyContinues || turn.ConversationID == "":
			total.Incomplete = fmt.Sprintf("agy stopped at an action it has no permission for (%s), also after %d continues", strings.Join(denied, ", "), continues)
			return total, nil
		}
		profile.Args = slices.Concat([]string{"--conversation", turn.ConversationID}, args)
		task.Prompt = agyContinuePrompt
	}
}
