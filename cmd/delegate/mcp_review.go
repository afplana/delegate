package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/afplana/delegate/internal/history"
	"github.com/afplana/delegate/internal/workspace"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxDiffPage is how many bytes of a diff one call returns. Clients cut or
// refuse much longer replies.
const maxDiffPage = 40_000

type mcpDiffInput struct {
	RunID  string `json:"run_id" jsonschema:"a finished run"`
	Path   string `json:"path,omitempty" jsonschema:"only this file or folder, relative to workdir, as in files_changed"`
	Offset int    `json:"offset,omitempty" jsonschema:"where to continue a long diff, as the previous reply said"`
}

type mcpAskInput struct {
	Question       string `json:"question" jsonschema:"the plan or idea to challenge, or with facts the question about the code, with all the context needed; the reviewer can read the repository"`
	Facts          bool   `json:"facts,omitempty" jsonschema:"true for a plain question about the code: the answer has only facts with path:line, no review; not with continue"`
	Repo           string `json:"repo,omitempty" jsonschema:"absolute path of the git repository; required unless continue is set"`
	IncludeDirty   bool   `json:"include_dirty,omitempty" jsonschema:"true to let the reviewer see uncommitted and untracked files of the repo too, but not ignored ones; not with continue"`
	Profile        string `json:"profile,omitempty" jsonschema:"reviewer profile name from delegate_profiles, best one with another model than yours; the user's default when omitted"`
	Continue       string `json:"continue,omitempty" jsonschema:"run_id of a finished ask to send a follow-up to; repo, profile, facts and the files it sees stay the same"`
	TimeoutMinutes int    `json:"timeout_minutes,omitempty" jsonschema:"stop the reviewer after this many minutes (1-240; default: the profile's)"`
}

type mcpReviewInput struct {
	RunID   string `json:"run_id" jsonschema:"a finished run"`
	Verdict string `json:"verdict" jsonschema:"accepted, needs-fixes or failed"`
	Note    string `json:"note,omitempty" jsonschema:"one line saying why"`
}

// mcpStats is one profile's row. Figures no run reported are left out.
type mcpStats struct {
	Profile            string   `json:"profile"`
	Runs               int      `json:"runs"`
	OK                 int      `json:"ok"`
	NeedsInput         int      `json:"needs_input"`
	Failed             int      `json:"failed"`
	Timeout            int      `json:"timeout"`
	Error              int      `json:"error"`
	Reviewed           int      `json:"reviewed"`
	Accepted           int      `json:"accepted"`
	MedianInputTokens  *int64   `json:"median_input_tokens,omitempty"`
	MedianOutputTokens *int64   `json:"median_output_tokens,omitempty"`
	CostUSD            *float64 `json:"cost_usd,omitempty"`
	TokensPerAccepted  *int64   `json:"tokens_per_accepted,omitempty"`
	CostPerAccepted    *float64 `json:"cost_per_accepted,omitempty"`
}

func (s *mcpServer) addReviewTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delegate_diff",
		Description: "Show what a finished run changed, as a git diff against the commit it started from, new files included. A long diff comes in pages.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.diff)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delegate_ask",
		Description: "Ask another model to challenge a plan or idea before you commit to it, or with facts to answer a question about the code so you need not read large files yourself. It sees the last commit; pass include_dirty for uncommitted changes too. A result with dirty but no snapshot means they were left out. The reviewer is told to change nothing and works in its own worktree. Returns a run_id at once; delegate_status then gives its answer. Send a follow-up with continue. The answer is input for your decision, not a verdict.",
	}, s.ask)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delegate_review",
		Description: "Record how the review of a run ended, for delegate_stats. It replaces an earlier verdict, so use the user's decision when there is one. It merges nothing.",
	}, s.review)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delegate_stats",
		Description: "Compare worker profiles over the past runs in the repositories this server may use: outcomes, accepted runs, tokens and cost.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.stats)
}

func (s *mcpServer) diff(ctx context.Context, _ *mcp.CallToolRequest, in mcpDiffInput) (*mcp.CallToolResult, any, error) {
	if in.Offset < 0 {
		return nil, nil, fmt.Errorf("offset %d: must not be negative", in.Offset)
	}
	if filepath.IsAbs(in.Path) {
		return nil, nil, fmt.Errorf("path %s: pass it relative to workdir, as in files_changed", in.Path)
	}
	if s.job(in.RunID) != nil {
		return nil, nil, fmt.Errorf("run %s is still running: wait for it with delegate_status", in.RunID)
	}
	run, err := s.stored(ctx, in.RunID)
	if err != nil {
		return nil, nil, err
	}
	if run.Workdir == "" {
		return nil, nil, fmt.Errorf("run %s never got a worktree: %s", in.RunID, run.Error)
	}
	if !s.ownWorktree(run) {
		return nil, nil, fmt.Errorf("run %s worked in place, not in its own worktree: look at the repo itself", in.RunID)
	}
	repo, err := storeIn(s.state).Open(ctx, run.Repo)
	if err != nil {
		return nil, nil, err
	}
	ws, err := workspace.Existing(ctx, repo, run.Workdir, run.Branch, run.Base)
	if err != nil {
		return nil, nil, err
	}
	ws.Snapshot = run.Snapshot
	unlock, err := readLockWorkdir(ws.Dir)
	if err != nil {
		return nil, nil, err
	}
	diff, err := ws.Diff(ctx, in.Path)
	unlock()
	if err != nil {
		return nil, nil, err
	}
	if diff == "" {
		diff = "no changes"
		if in.Path != "" {
			diff += " under " + in.Path + " (paths are relative to workdir, as in files_changed)"
		}
	}
	if in.Offset >= len(diff) {
		return nil, nil, fmt.Errorf("offset %d is past the end of the diff (%d bytes)", in.Offset, len(diff))
	}
	page, next := diffPage(diff, in.Offset)
	content := []mcp.Content{&mcp.TextContent{Text: page}}
	if next < len(diff) {
		content = append(content, &mcp.TextContent{Text: fmt.Sprintf("[%d of %d bytes shown: call delegate_diff again with offset %d for the rest, or with a path]", next, len(diff), next)})
	}
	return &mcp.CallToolResult{Content: content}, nil, nil
}

// diffPage returns the part of diff that starts at offset and where the next
// one starts. It ends at a line end, or inside a line that is too long for one
// page, but never inside a character.
func diffPage(diff string, offset int) (page string, next int) {
	rest := diff[offset:]
	if len(rest) <= maxDiffPage {
		return rest, len(diff)
	}
	end := strings.LastIndexByte(rest[:maxDiffPage], '\n') + 1
	if end == 0 {
		end = maxDiffPage
		for end > maxDiffPage-utf8.UTFMax && !utf8.RuneStart(rest[end]) {
			end--
		}
	}
	return rest[:end], offset + end
}

func (s *mcpServer) ask(ctx context.Context, _ *mcp.CallToolRequest, in mcpAskInput) (*mcp.CallToolResult, any, error) {
	if strings.TrimSpace(in.Question) == "" {
		return nil, nil, errors.New("question is empty")
	}
	timeout, err := minutes(in.TimeoutMinutes)
	if err != nil {
		return nil, nil, err
	}
	f := askFlags{message: in.Question, facts: in.Facts, includeDirty: in.IncludeDirty, profile: in.Profile, continueID: in.Continue, timeout: timeout}
	if in.Continue == "" {
		if f.repo, err = s.checkRepo(ctx, in.Repo); err != nil {
			return nil, nil, err
		}
	} else {
		if in.Repo != "" || in.Profile != "" {
			return nil, nil, errors.New("leave out repo and profile with continue: the conversation keeps its profile and worktree")
		}
		if in.Facts {
			return nil, nil, errors.New("leave out facts with continue: the conversation stays what it was, facts or review")
		}
		if in.IncludeDirty {
			return nil, nil, errors.New("leave out include_dirty with continue: the conversation keeps the files it started with")
		}
		if _, err := s.stored(ctx, in.Continue); err != nil {
			return nil, nil, err
		}
	}
	return s.start(ctx, "", func(ctx context.Context) (execution, *result) {
		return prepareAsk(ctx, f, s.cfg, strings.NewReader(""), s.stderr)
	})
}

func (s *mcpServer) review(ctx context.Context, _ *mcp.CallToolRequest, in mcpReviewInput) (*mcp.CallToolResult, any, error) {
	if _, err := s.stored(ctx, in.RunID); err != nil {
		return nil, nil, err
	}
	if err := history.WriteReview(filepath.Join(s.state, "runs"), in.RunID, in.Verdict, in.Note, time.Now()); err != nil {
		return nil, nil, err
	}
	return nil, map[string]string{"run_id": in.RunID, "verdict": in.Verdict}, nil
}

func (s *mcpServer) stats(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
	all, _, err := history.Load(filepath.Join(s.state, "runs"))
	if err != nil {
		return nil, nil, err
	}
	allowed := map[string]bool{} // by repo: many runs share one
	var visible []history.Run
	for _, run := range all {
		ok, known := allowed[run.Repo]
		if !known {
			_, err := s.checkRepo(ctx, run.Repo)
			ok = err == nil
			allowed[run.Repo] = ok
		}
		if ok {
			visible = append(visible, run)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err // the repo checks may have failed because of it
	}
	rows := []mcpStats{}
	for _, p := range history.Summarize(visible) {
		row := mcpStats{
			Profile: p.Profile, Runs: p.Runs, OK: p.OK, NeedsInput: p.NeedsInput, Failed: p.Failed,
			Timeout: p.Timeout, Error: p.Error, Reviewed: p.Reviewed, Accepted: p.Accepted,
		}
		if p.WithUsage > 0 {
			row.MedianInputTokens, row.MedianOutputTokens = &p.MedianInput, &p.MedianOutput
		}
		if p.CostUSD > 0 {
			row.CostUSD = &p.CostUSD
		}
		if v, ok := p.TokensPerAccepted(); ok {
			row.TokensPerAccepted = &v
		}
		if v, ok := p.CostPerAccepted(); ok {
			row.CostPerAccepted = &v
		}
		rows = append(rows, row)
	}
	return nil, map[string]any{"profiles": rows}, nil
}
