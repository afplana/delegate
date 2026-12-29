package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/afplana/delegate/internal/acp"
	"github.com/afplana/delegate/internal/config"
	"github.com/afplana/delegate/internal/history"
	"github.com/afplana/delegate/internal/plan"
	"github.com/afplana/delegate/internal/runner"
	"github.com/afplana/delegate/internal/workspace"
)

// askFlags are the flags of `delegate ask`.
type askFlags struct {
	questionFile string // --question: a file, or "-" for stdin
	message      string // --message
	profile      string
	repo         string
	continueID   string
	includeDirty bool // --include-dirty: copy uncommitted work into the worktree
	facts        bool // --facts: what the code says, not a review
	timeout      time.Duration
	events       bool
}

// runAsk implements `delegate ask`: a read-only question to another model.
// Flag mistakes print usage and return 2; anything else prints one result.
func runAsk(ctx context.Context, args []string, stdout, stderr io.Writer, cfg config.Config) int {
	const usage = `usage: delegate ask (--question FILE | --message TEXT) [--facts] [--include-dirty] [--profile p] [--repo dir] [--timeout d] [--events]
       delegate ask --continue <run-id> (--question FILE | --message TEXT) [--timeout d] [--events]`
	var f askFlags
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&f.questionFile, "question", "", "file with the question (- for stdin)")
	fs.StringVar(&f.message, "message", "", "the question as text")
	fs.StringVar(&f.profile, "profile", "", "reviewer profile (default: default_profile from the config, else "+config.DefaultProfile+")")
	fs.StringVar(&f.repo, "repo", ".", "git repository the reviewer reads")
	fs.StringVar(&f.continueID, "continue", "", "send a follow-up in the conversation of this ask run")
	fs.BoolVar(&f.facts, "facts", false, "answer a question about the code, without reviewing anything")
	fs.BoolVar(&f.includeDirty, "include-dirty", false, "let the reviewer see uncommitted and untracked files, but not ignored ones")
	fs.DurationVar(&f.timeout, "timeout", 0, "stop the reviewer after this long (default: the profile's)")
	fs.BoolVar(&f.events, "events", false, "print progress as JSON lines on stderr while the reviewer runs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	set := map[string]bool{}
	fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	usageErr := func(msg string) int {
		fmt.Fprintln(stderr, "delegate ask: "+msg)
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if fs.NArg() > 0 {
		return usageErr("unexpected argument " + fs.Arg(0))
	}
	if set["question"] == set["message"] {
		return usageErr("pass exactly one of --question and --message")
	}
	if set["continue"] && (set["profile"] || set["repo"]) {
		return usageErr("--profile and --repo cannot be used with --continue: the conversation keeps its profile and worktree")
	}
	if set["continue"] && set["facts"] {
		return usageErr("--facts cannot be used with --continue: the conversation stays what it was, facts or review")
	}
	if set["continue"] && set["include-dirty"] {
		return usageErr("--include-dirty cannot be used with --continue: the conversation keeps the files it started with")
	}
	if set["continue"] && f.continueID == "" {
		return usageErr("--continue needs a run id")
	}
	return emit(ask(ctx, f, cfg, os.Stdin, stderr), stdout, stderr)
}

// ask does one ask turn. Failures of delegate itself, and every refusal,
// become status "error".
func ask(ctx context.Context, f askFlags, cfg config.Config, stdin io.Reader, stderr io.Writer) result {
	ex, failed := prepareAsk(ctx, f, cfg, stdin, stderr)
	if failed != nil {
		return *failed
	}
	return workAndSave(ctx, ex, stderr)
}

// prepareAsk does everything before the reviewer starts. It returns the result
// to report when the ask cannot start, else nil.
func prepareAsk(ctx context.Context, f askFlags, cfg config.Config, stdin io.Reader, stderr io.Writer) (execution, *result) {
	var unlock func() // set once the worktree is locked
	start := time.Now()
	res := result{
		RunID:         newRunID(start),
		Kind:          "ask",
		Profile:       f.profile,
		Repo:          absPath(f.repo),
		ContinuedFrom: f.continueID,
		Facts:         f.facts,
		StartedAt:     start.UTC().Format(time.RFC3339),
		FilesChanged:  []string{},
	}
	fail := func(err error) (execution, *result) {
		if unlock != nil {
			unlock()
		}
		res.Status = "error"
		res.Error = err.Error()
		res.DurationMS = time.Since(start).Milliseconds()
		return execution{}, &res
	}

	if outer := os.Getenv(runIDEnv); outer != "" {
		return fail(fmt.Errorf("nested delegate ask inside run %s", outer))
	}
	message, err := readMessage(f, stdin)
	if err != nil {
		return fail(err)
	}
	state, err := stateDir()
	if err != nil {
		return fail(err)
	}
	runs := filepath.Join(state, "runs")

	var (
		profile         runner.Profile
		repo            workspace.Repo
		ws              workspace.Workspace
		prompt          string
		resumeSessionID string
		fallbackPrompt  string
	)
	if f.continueID == "" {
		repo, err = storeIn(state).Open(ctx, f.repo)
		if err != nil {
			return fail(err)
		}
		cfg, err = cfg.WithRepoFile(filepath.Join(repo.Top, ".delegate.yaml"))
		if err != nil {
			return fail(err)
		}
		isDefault := f.profile == ""
		if isDefault {
			f.profile = cfg.Default
		}
		res.Profile = f.profile
		profile, err = config.Lookup(cfg.Profiles, f.profile)
		if err != nil {
			return fail(err)
		}
		if profile.Transport == runner.TransportACP && profile.ACPMode == "" {
			fmt.Fprintf(stderr, "delegate: profile %q has transport acp but no acp_mode: the agent decides permissions itself and delegate's permissions policy is not applied\n", profile.Name)
		}
		if _, err := findCommand(cfg, profile, isDefault); err != nil {
			return fail(err)
		}
	} else {
		orig, err := loadAsk(runs, f.continueID)
		if err != nil {
			return fail(err)
		}
		res.Profile, res.Repo, res.Facts = orig.Profile, orig.Repo, orig.Facts
		res.Dirty, res.Snapshot = orig.Dirty, orig.Snapshot // the worktree is still the one made then
		repo, err = storeIn(state).Open(ctx, orig.Repo)
		if err != nil {
			return fail(fmt.Errorf("repo %s of run %s: %w", orig.Repo, f.continueID, err))
		}
		cfg, err = cfg.WithRepoFile(filepath.Join(repo.Top, ".delegate.yaml"))
		if err != nil {
			return fail(err)
		}
		// Never switch profile: the conversation belongs to this one.
		profile, err = config.Lookup(cfg.Profiles, orig.Profile)
		if err != nil {
			return fail(fmt.Errorf("profile %q of run %s: %w", orig.Profile, f.continueID, err))
		}
		if _, err := exec.LookPath(profile.Command); err != nil {
			return fail(fmt.Errorf("profile %q: command %q not on PATH: install it and continue again (ask never switches profile)", profile.Name, profile.Command))
		}
		ws, err = workspace.Existing(ctx, repo, orig.Workdir, orig.Branch, orig.Base)
		if err != nil {
			return fail(err)
		}
		if err := ws.CheckGitFile(); err != nil {
			return fail(err)
		}
		ws.Snapshot = orig.Snapshot
		unlock, err = lockWorkdir(ws.Dir)
		if err != nil {
			return fail(err)
		}
		prompt, err = replayPrompt(runs, f.continueID, message, askContract(orig))
		if err != nil {
			return fail(err)
		}
		if profile.Transport == runner.TransportACP {
			if sessionID := readSessionID(filepath.Join(runs, f.continueID)); sessionID != "" {
				resumeSessionID = sessionID
				fallbackPrompt = prompt
				prompt = "Follow-up from the planner:\n" + message + "\n\nStay read-only."
				if orig.Facts {
					prompt += " Answer only the question: facts from the code, no advice."
				}
			}
		}
	}
	if f.timeout > 0 {
		profile.Timeout = f.timeout
	}

	logDir, err := createRunDir(runs, res.RunID)
	if err != nil {
		res.RunID = "" // no run was created, and the id may belong to another one
		return fail(fmt.Errorf("create log dir: %w", err))
	}
	res.LogDir = logDir
	if f.continueID == "" {
		// Always a new worktree, never in place: an exec profile can write, and
		// the worktree keeps the user's repo safe.
		ws, err = workspace.Prepare(ctx, workspace.Options{
			Repo:         repo,
			RunID:        res.RunID,
			WorktreeRoot: filepath.Join(state, "worktrees"),
			IncludeDirty: f.includeDirty,
		})
		if err != nil {
			if ctx.Err() != nil {
				err = fmt.Errorf("canceled before the worker started: %w", err)
			}
			return fail(err)
		}
		res.Dirty, res.Snapshot = ws.Dirty, ws.Snapshot
		prompt = askContract(res) + "# Question\n" + message
		// Before saveOrigin: clean leaves a worktree without a record alone.
		if unlock, err = lockWorkdir(ws.Dir); err != nil {
			return fail(err)
		}
	}
	res.Workdir, res.Branch, res.Base, res.GitDir = ws.Dir, ws.Branch, ws.Base, ws.GitDir
	if res.Dirty && res.Snapshot == "" {
		fmt.Fprintf(stderr, "delegate: the repo had uncommitted or untracked files when this conversation started: the reviewer does not see them, only commit %s\n", ws.Base)
	}
	if err := saveOrigin(res); err != nil {
		return fail(err)
	}
	if f.continueID == "" {
		// After saveOrigin, so clean knows the worktree if this is interrupted.
		if err := ws.LoadSnapshot(ctx); err != nil {
			return fail(fmt.Errorf("copy uncommitted changes: %w", err))
		}
	}

	return execution{
		res:             res,
		start:           start,
		profile:         profile,
		ws:              ws,
		parsed:          plan.Plan{},
		prompt:          prompt,
		events:          f.events,
		policy:          acp.Policy{Allow: acp.ReadOnlyAllow, Deny: append(slices.Clone(acp.ReadOnlyDeny), cfg.Permissions.Deny...), ReadOnly: true},
		resumeSessionID: resumeSessionID,
		fallbackPrompt:  fallbackPrompt,
		ask:             true,
		question:        message,
		unlock:          unlock,
	}, nil
}

// askContract returns what the reviewer is told before the question.
func askContract(res result) string {
	contract := runner.AskContract
	if res.Facts {
		contract = runner.FactsContract
	}
	if res.Snapshot != "" {
		contract += runner.DirtyNote
	}
	return contract
}

// readMessage returns the new message of an ask turn.
func readMessage(f askFlags, stdin io.Reader) (string, error) {
	text := f.message
	if f.questionFile != "" {
		var data []byte
		var err error
		if f.questionFile == "-" {
			data, err = io.ReadAll(stdin)
		} else {
			data, err = os.ReadFile(f.questionFile)
		}
		if err != nil {
			return "", fmt.Errorf("read question: %w", err)
		}
		text = string(data)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("the question is empty")
	}
	return text, nil
}

// loadAsk reads run id's result and refuses unless it is a finished ask.
func loadAsk(runs, id string) (result, error) {
	var orig result
	if !history.ValidRunID(id) {
		return orig, fmt.Errorf("no run %q", id)
	}
	data, err := os.ReadFile(filepath.Join(runs, id, "result.json")) //nolint:gosec // G703: id is checked by history.ValidRunID above
	if err != nil {
		return orig, fmt.Errorf("no run %q: %w", id, err)
	}
	if err := json.Unmarshal(data, &orig); err != nil {
		return orig, fmt.Errorf("read result of run %s: %w", id, err)
	}
	if orig.Kind != "ask" || orig.Status != "ok" {
		return orig, fmt.Errorf("run %s is not a finished ask: it has kind %q and status %q (only an ask with status ok can be continued)", id, orig.Kind, orig.Status)
	}
	return orig, nil
}

// replayPrompt rebuilds the whole conversation up to run id, oldest turn
// first, followed by the new message. It is what a profile without a session
// to resume gets.
func replayPrompt(runs, id, message, contract string) (string, error) {
	var chain []result // newest first
	var questions []string
	seen := map[string]bool{}
	for cur := id; cur != ""; {
		if seen[cur] {
			return "", fmt.Errorf("ask %s: continued_from loops at run %s", id, cur)
		}
		seen[cur] = true
		r, err := loadAsk(runs, cur)
		if err != nil {
			return "", fmt.Errorf("conversation of ask %s: %w", id, err)
		}
		q, err := os.ReadFile(filepath.Join(runs, cur, questionFileName)) //nolint:gosec // G703: cur is checked by history.ValidRunID in loadAsk
		if err != nil {
			return "", fmt.Errorf("conversation of ask %s: run %s has no %s: %w", id, cur, questionFileName, err)
		}
		chain = append(chain, r)
		questions = append(questions, string(q))
		cur = r.ContinuedFrom
	}
	var b strings.Builder
	b.WriteString(contract + "# Conversation so far\n")
	for i := range slices.Backward(chain) {
		fmt.Fprintf(&b, "## Planner\n%s\n\n## You\n%s\n\n", strings.TrimSpace(questions[i]), chain[i].Answer)
	}
	b.WriteString("# Planner's follow-up\n" + message)
	return b.String(), nil
}
