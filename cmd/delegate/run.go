package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/afplana/delegate/internal/acp"
	"github.com/afplana/delegate/internal/config"
	"github.com/afplana/delegate/internal/plan"
	"github.com/afplana/delegate/internal/runner"
	"github.com/afplana/delegate/internal/workspace"
)

// result is the JSON contract printed on stdout. Keep it small: the caller is
// usually a model paying for every token. Full output lives in LogDir.
type result struct {
	RunID          string         `json:"run_id"`
	Profile        string         `json:"profile"`
	Repo           string         `json:"repo"`       // absolute path of --repo
	StartedAt      string         `json:"started_at"` // RFC 3339, UTC
	Status         string         `json:"status"`     // ok | needs_input | failed | timeout | error
	ExitCode       int            `json:"exit_code"`
	DurationMS     int64          `json:"duration_ms"`
	Workdir        string         `json:"workdir,omitempty"`
	Branch         string         `json:"branch,omitempty"`
	Base           string         `json:"base,omitempty"`
	GitDir         string         `json:"git_dir,omitempty"`  // the worktree's git directory, recorded before the worker ran
	Dirty          bool           `json:"dirty,omitempty"`    // repo had uncommitted or untracked files at start
	Snapshot       string         `json:"snapshot,omitempty"` // `ask --include-dirty`: the git tree with those files, which the reviewer saw
	FilesChanged   []string       `json:"files_changed"`
	OutOfScope     []string       `json:"out_of_scope,omitempty"` // changed files the plan's # Files does not allow
	Diffstat       string         `json:"diffstat"`
	Summary        string         `json:"summary"`
	ResumedFrom    string         `json:"resumed_from,omitempty"`    // run this one continued after a question
	ResumedSession bool           `json:"resumed_session,omitempty"` // the agent session was resumed (false: a new session got the full prompt)
	Group          string         `json:"group,omitempty"`           // the `delegate fan` group this run is a slice of
	Kind           string         `json:"kind,omitempty"`            // "ask" for `delegate ask`; absent for runs
	Facts          bool           `json:"facts,omitempty"`           // `ask --facts`: a question about the code, not a review
	Answer         string         `json:"answer,omitempty"`          // an ask's reply
	ContinuedFrom  string         `json:"continued_from,omitempty"`  // the ask this one follows up
	Question       string         `json:"question,omitempty"`        // what the worker needs answered
	StopReason     string         `json:"stop_reason,omitempty"`     // ACP stop reason; absent for exec profiles
	Usage          *usage         `json:"usage,omitempty"`           // absent when the CLI's output could not be parsed
	Denied         []acp.Denial   `json:"denied,omitempty"`          // permission requests that were refused (ACP, agy)
	Verify         []verifyResult `json:"verify,omitempty"`
	VerifySkipped  []string       `json:"verify_skipped,omitempty"` // the original run's checks that an MCP resume did not run
	LogDir         string         `json:"log_dir,omitempty"`
	Error          string         `json:"error,omitempty"`
}

// usage is what the worker consumed. CostUSD is absent for CLIs that do not
// report it (Cursor).
type usage struct {
	InputTokens      int64    `json:"input_tokens"`
	OutputTokens     int64    `json:"output_tokens"`
	CacheReadTokens  int64    `json:"cache_read_tokens"`
	CacheWriteTokens int64    `json:"cache_write_tokens"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
}

// verifyResult is one --verify command's outcome. Full output is in
// verify-<n>.log next to the other logs.
type verifyResult struct {
	Cmd      string `json:"cmd"`
	Exit     int    `json:"exit"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Tail     string `json:"tail"`
}

// Files in a run's log dir that `resume` reads.
const (
	sessionFileName = "session.json"
	planFileName    = "plan.md"
	// questionFileName holds an ask's new message; `ask --continue` replays it.
	questionFileName = "question.md"
	// originFileName is what clean goes by when delegate was killed before
	// it could write result.json.
	originFileName = "origin.json"
)

// sessionFile is session.json: the ACP session a run's prompt ran in.
type sessionFile struct {
	SessionID string `json:"session_id"`
}

// runIDEnv marks a worker's environment with its run id, so a delegate
// started inside a worker can tell it is nested.
const runIDEnv = "DELEGATE_RUN_ID"

type runFlags struct {
	task, profile, repo string
	inPlace             bool
	timeout             time.Duration
	verify              stringList
	events              bool
	contract            string // text of a fan's shared contract; empty for plain runs
	group               string // fan group name; empty for plain runs
	plan                string // the plan itself, instead of the file task
}

// sharedContractHeader introduces a fan's contract after the slice's plan.
const sharedContractHeader = "\n\n# Shared contract\nEvery repo in this feature builds against this contract. Do not change it; if it is wrong, ask.\n\n"

// stringList is a flag that can be passed more than once.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ", ") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// runTask implements `delegate run`. Flag mistakes print usage and return 2.
// Anything after that prints a JSON result, so the caller always gets one.
func runTask(ctx context.Context, args []string, stdout, stderr io.Writer, cfg config.Config) int {
	var (
		f runFlags
		n int
	)
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&f.task, "task", "", "file with the plan for the worker (required)")
	fs.StringVar(&f.profile, "profile", "", "worker profile (default: default_profile from the config, else "+config.DefaultProfile+"); a list like a,b,c runs the plan once with each and ranks the runs")
	fs.IntVar(&n, "n", 1, "run the plan this many times with one profile and rank the runs (1..8; needs --verify)")
	fs.StringVar(&f.repo, "repo", ".", "git repository to work on")
	fs.BoolVar(&f.inPlace, "in-place", false, "work in --repo itself instead of a new worktree (refused on main/master)")
	fs.DurationVar(&f.timeout, "timeout", 0, "stop the worker after this long (default: the profile's)")
	fs.Var(&f.verify, "verify", "shell command to run in the workdir after the worker, e.g. \"go test ./...\" (repeatable; same timeout as the worker)")
	fs.BoolVar(&f.events, "events", false, "print progress as JSON lines on stderr while the worker runs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if f.task == "" {
		fmt.Fprintln(stderr, "delegate run: --task is required")
		fs.Usage()
		return 2
	}
	nSet := false
	fs.Visit(func(fl *flag.Flag) { nSet = nSet || fl.Name == "n" })
	profiles, err := bestProfiles(n, nSet, f.profile)
	if err != nil {
		fmt.Fprintf(stderr, "delegate run: %v\n", err)
		return 2
	}
	if len(profiles) > 1 {
		blank := func(cmd string) bool { return strings.TrimSpace(cmd) == "" }
		if len(f.verify) == 0 || slices.ContainsFunc(f.verify, blank) {
			fmt.Fprintln(stderr, "delegate run: several runs need a --verify command, and none may be empty: without a check there is nothing to rank them by")
			return 2
		}
		if f.inPlace {
			fmt.Fprintln(stderr, "delegate run: several runs can't share --in-place: each needs its own worktree")
			return 2
		}
		return runBest(ctx, f, profiles, cfg, stdout, stderr)
	}

	return emit(execute(ctx, f, cfg, stderr), stdout, stderr)
}

// emit prints res as the one JSON result line, saves it as result.json in the
// log dir and returns the exit code.
func emit(res result, stdout, stderr io.Writer) int {
	line, err := json.Marshal(res)
	if err != nil {
		fmt.Fprintf(stderr, "delegate: encode result: %v\n", err)
		return 1
	}
	// Saved first: printing to a pipe whose reader is gone ends the process.
	if err := saveResult(res); err != nil {
		fmt.Fprintf(stderr, "delegate: save result: %v\n", err)
	}
	fmt.Fprintln(stdout, string(line))
	if res.Status != "ok" {
		return 1
	}
	return 0
}

// saveResult writes res as result.json in its log dir, if it has one.
func saveResult(res result) error {
	if res.LogDir == "" {
		return nil
	}
	line, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("encode result: %w", err)
	}
	// Renamed into place, so a reader never sees half a file.
	tmp := filepath.Join(res.LogDir, ".result.json.tmp")
	if err := os.WriteFile(tmp, line, 0o600); err != nil { //nolint:gosec // G703: LogDir is built by delegate from a generated run id
		return err
	}
	return os.Rename(tmp, filepath.Join(res.LogDir, "result.json")) //nolint:gosec // G703: as above
}

// saveOrigin records where a new worktree came from, before the worker starts.
func saveOrigin(res result) error {
	data, err := json.Marshal(result{RunID: res.RunID, Repo: res.Repo, Workdir: res.Workdir, GitDir: res.GitDir})
	if err != nil {
		return fmt.Errorf("encode origin: %w", err)
	}
	return writeLogs(res.LogDir, map[string]string{originFileName: string(data)})
}

// execute does one run. Failures of delegate itself become status "error".
func execute(ctx context.Context, f runFlags, cfg config.Config, stderr io.Writer) result {
	ex, failed := prepareRun(ctx, f, cfg, stderr)
	if failed != nil {
		return *failed
	}
	return workAndSave(ctx, ex, stderr)
}

// prepareRun does everything before the worker starts: it checks the request
// and creates the log dir and the worktree. It returns the result to report
// when the run cannot start, else nil.
func prepareRun(ctx context.Context, f runFlags, cfg config.Config, stderr io.Writer) (execution, *result) {
	start := time.Now()
	res := result{
		RunID:        newRunID(start),
		Profile:      f.profile,
		Repo:         absPath(f.repo),
		StartedAt:    start.UTC().Format(time.RFC3339),
		FilesChanged: []string{},
		Group:        f.group,
	}
	fail := func(err error) (execution, *result) {
		res.Status = "error"
		res.Error = err.Error()
		res.DurationMS = time.Since(start).Milliseconds()
		return execution{}, &res
	}

	// A worker is a full agent session that may have the delegate skill; it
	// must never start a worker of its own. Empty counts as unset.
	if outer := os.Getenv(runIDEnv); outer != "" {
		return fail(fmt.Errorf("nested delegate run inside run %s", outer))
	}
	// The repo's .delegate.yaml may pick the default profile and timeouts,
	// never what runs (see config.WithRepoFile).
	state, err := stateDir()
	if err != nil {
		return fail(err)
	}
	repo, err := storeIn(state).Open(ctx, f.repo)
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
	profile, err := config.Lookup(cfg.Profiles, f.profile)
	if err != nil {
		return fail(err)
	}
	if profile.Transport == runner.TransportACP && profile.ACPMode == "" {
		fmt.Fprintf(stderr, "delegate: profile %q has transport acp but no acp_mode: the agent decides permissions itself and delegate's permissions policy is not applied\n", profile.Name)
	}
	// Checked before the worktree exists, so a missing CLI leaves nothing behind.
	if _, err := findCommand(cfg, profile, isDefault); err != nil {
		return fail(err)
	}
	if f.timeout > 0 {
		profile.Timeout = f.timeout
	}
	planText := f.plan
	if planText == "" {
		data, err := os.ReadFile(f.task)
		if err != nil {
			return fail(fmt.Errorf("read task: %w", err))
		}
		planText = string(data)
	}
	parsed := plan.Parse(planText)
	if missing := parsed.Missing(); len(missing) > 0 {
		return fail(fmt.Errorf("plan missing sections: %s", strings.Join(missing, ", ")))
	}

	logDir, err := createRunDir(filepath.Join(state, "runs"), res.RunID)
	if err != nil {
		res.RunID = "" // no run was created, and the id may belong to another one
		return fail(fmt.Errorf("create log dir: %w", err))
	}
	res.LogDir = logDir

	ws, err := workspace.Prepare(ctx, workspace.Options{
		Repo:         repo,
		RunID:        res.RunID,
		InPlace:      f.inPlace,
		WorktreeRoot: filepath.Join(state, "worktrees"),
	})
	if err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("canceled before the worker started: %w", err)
		}
		return fail(err)
	}
	res.Workdir, res.Branch, res.Base, res.GitDir, res.Dirty = ws.Dir, ws.Branch, ws.Base, ws.GitDir, ws.Dirty
	var unlock func()
	if ws.GitDir != "" { // a worktree delegate made, now or for an earlier run
		// Before saveOrigin: clean leaves a worktree without a record alone.
		if unlock, err = lockWorkdir(ws.Dir); err != nil {
			return fail(err)
		}
	}
	if err := saveOrigin(res); err != nil {
		if unlock != nil {
			unlock()
		}
		return fail(err)
	}

	prompt := runner.WorkerContract + planText + runner.SummaryInstruction
	if f.contract != "" {
		prompt = runner.WorkerContract + planText + sharedContractHeader + f.contract + runner.SummaryInstruction
	}
	return execution{
		res:      res,
		start:    start,
		profile:  profile,
		ws:       ws,
		planText: planText,
		parsed:   parsed,
		prompt:   prompt,
		verify:   f.verify,
		events:   f.events,
		policy:   cfg.Permissions,
		unlock:   unlock,
	}, nil
}

// execution is everything `run` and `resume` share once the workspace exists:
// who runs, where, with what prompt and which checks afterwards.
type execution struct {
	res      result // run id, profile, repo, workspace and log dir are filled in
	start    time.Time
	profile  runner.Profile
	ws       workspace.Workspace
	planText string
	parsed   plan.Plan
	prompt   string
	verify   []string
	events   bool
	policy   acp.Policy
	// resumeSessionID, when set, makes the first attempt continue that ACP
	// session with prompt. If the agent cannot resume it, work starts again
	// in a new session with fallbackPrompt.
	resumeSessionID string
	fallbackPrompt  string
	// ask makes this a read-only question: question.md instead of plan.md, no
	// plan scope check, no verify, and the reply goes in Answer.
	ask      bool
	question string // the ask's new message (question.md)
	// unlock releases the worktree; nil for a run in place in the user's checkout.
	unlock func()
}

// workAndSave is work for an execution whose worktree is locked. It saves before
// the unlock: whoever locks it next must see this result.
func workAndSave(ctx context.Context, ex execution, stderr io.Writer) result {
	defer ex.release()
	res := work(ctx, ex, stderr)
	if err := saveResult(res); err != nil {
		fmt.Fprintf(stderr, "delegate: save result: %v\n", err)
	}
	return res
}

// release unlocks the workdir, if this execution locked it.
func (ex execution) release() {
	if ex.unlock != nil {
		ex.unlock()
	}
}

// work runs the worker, saves the logs, collects the changes, runs the
// checks and builds the result.
func work(ctx context.Context, ex execution, stderr io.Writer) (final result) {
	var ew *eventWriter
	defer func() {
		// Whoever reviews this run runs git in the worktree next.
		if err := ex.ws.CheckGitFile(); err != nil {
			final.Status = "error"
			final.Error = strings.TrimPrefix(final.Error+"; "+err.Error(), "; ")
		}
		if ew != nil {
			ew.Emit(acp.Event{Event: acp.EventFinished, Status: final.Status})
			ew.Close()
		}
	}()
	res, start, logDir, ws, profile, parsed := ex.res, ex.start, ex.res.LogDir, ex.ws, ex.profile, ex.parsed
	fail := func(err error) result {
		res.Status = "error"
		res.Error = err.Error()
		res.DurationMS = time.Since(start).Milliseconds()
		return res
	}

	prompt := ex.prompt
	logs0 := map[string]string{"prompt.md": prompt, "plan.md": ex.planText}
	if ex.ask {
		logs0 = map[string]string{"prompt.md": prompt, questionFileName: ex.question}
	}
	if err := writeLogs(logDir, logs0); err != nil {
		return fail(err)
	}
	task := runner.Task{Prompt: prompt, Dir: ws.Dir, Env: []string{runIDEnv + "=" + res.RunID}, Policy: ex.policy, ResumeSessionID: ex.resumeSessionID}
	if ex.events {
		ew = newEventWriter(stderr)
		ew.Emit(acp.Event{Event: acp.EventStarted, RunID: res.RunID})
		task.OnEvent = ew.Emit
	}
	out, err := runner.Run(ctx, profile, task)
	if task.ResumeSessionID != "" {
		res.ResumedSession = true
		if errors.Is(err, acp.ErrResumeFailed) {
			// No prompt was sent, so a new session with the full plan loses nothing.
			fmt.Fprintf(stderr, "delegate: could not resume the agent session (%s); starting a new session with the full plan\n",
				resumeReason(err))
			failed := map[string]string{"acp-resume-failed.jsonl": out.Transcript}
			if err := writeLogs(logDir, failed); err != nil {
				return fail(err)
			}
			res.ResumedSession = false
			task.ResumeSessionID, task.Prompt = "", ex.fallbackPrompt
			if err := writeLogs(logDir, map[string]string{"prompt.md": task.Prompt}); err != nil {
				return fail(err)
			}
			out, err = runner.Run(ctx, profile, task)
		}
	}
	if out.SessionID != "" {
		if data, jerr := json.Marshal(sessionFile{SessionID: out.SessionID}); jerr == nil {
			if err := writeLogs(logDir, map[string]string{sessionFileName: string(data)}); err != nil {
				return fail(err)
			}
		}
	}
	// A canceled worker was killed (exec) or gave up its turn (ACP). What it did
	// is still in the worktree, so report that instead of stopping here.
	canceled := workerCanceled(ctx, out, err)
	if err != nil && !canceled {
		// Keep whatever the worker produced: a failed run is when the logs matter.
		res.Denied, res.Usage = out.Denied, usageOf(out.Usage)
		if changes, changesErr := ws.Changes(ctx); changesErr != nil {
			fmt.Fprintf(stderr, "delegate: list changes: %v\n", changesErr)
		} else if changes.Files != nil {
			res.FilesChanged, res.Diffstat = changes.Files, changes.Diffstat
		}
		return fail(errors.Join(err, writeRunLogs(logDir, out)))
	}
	if err := writeRunLogs(logDir, out); err != nil {
		return fail(err)
	}

	if canceled {
		fmt.Fprintf(stderr, "delegate: canceled; listing the changes (up to %s)\n", collectGrace)
	}
	collectCtx, stopCollect := outlive(ctx, collectGrace)
	defer stopCollect()
	changes, err := ws.Changes(collectCtx)
	if err != nil {
		return fail(err)
	}
	if changes.Files != nil {
		res.FilesChanged = changes.Files
	}
	res.Diffstat = changes.Diffstat
	if ex.ask {
		if len(res.FilesChanged) > 0 {
			fmt.Fprintf(stderr, "delegate: ask changed files despite read-only: %s\n", strings.Join(res.FilesChanged, ", "))
		}
	} else {
		res.OutOfScope = plan.OutOfScope(res.FilesChanged, parsed.Files())
	}

	var checks []runner.VerifyResult
	changedGit := ws.CheckGitFile()
	if !ex.ask && !canceled && changedGit == nil {
		checks = runner.Verify(ctx, ws.Dir, ex.verify, profile.Timeout)
	}
	logs := make(map[string]string, len(checks))
	for i, c := range checks {
		res.Verify = append(res.Verify, verifyResult{Cmd: c.Cmd, Exit: c.Exit, TimedOut: c.TimedOut, Tail: c.Tail})
		logs[fmt.Sprintf("verify-%d.log", i+1)] = c.Output
	}
	if err := writeLogs(logDir, logs); err != nil {
		return fail(err)
	}

	res.ExitCode = out.ExitCode
	res.StopReason = out.StopReason
	res.Denied = out.Denied
	reply := out.Output
	if out.Usage != nil {
		res.Usage = usageOf(out.Usage)
	} else if profile.Parse != nil {
		// A parse failure is not delegate's failure: a worker that crashed
		// early prints plain text, which is still the best reply there is.
		if parsed, err := profile.Parse(out.Output); err == nil {
			reply = parsed.Text
			res.Usage = usageOf(parsed.Usage)
			if parsed.Failure != "" {
				out.Incomplete = parsed.Failure
			}
		}
	}
	if ex.ask {
		res.Kind = "ask"
		res.Answer = strings.TrimSpace(reply)
		res.Status = status(out, false)
		if canceled {
			res.Status, res.Error = "error", canceledWorker
		}
		// A CLI that crashed or is not logged in prints why. That is no opinion.
		if res.Status == "failed" && out.Incomplete != "" {
			res.Error, res.Answer = out.Incomplete, "" // part of an answer is in stdout.log
		} else if res.Status == "failed" && out.ExitCode != 0 {
			res.Error, res.Answer = res.Answer, ""
			if res.Error == "" {
				res.Error = fmt.Sprintf("the agent exited with code %d and no message: check stderr.log and stdout.log in log_dir", out.ExitCode)
			}
		}
		// Some CLIs exit 0 when they stopped early; the answer is all an ask delivers.
		if res.Status == "ok" && res.Answer == "" {
			res.Status = "failed"
			res.Error = "the agent finished without an answer: check stderr.log and stdout.log in log_dir, then ask again"
		}
		res.DurationMS = time.Since(start).Milliseconds()
		return res
	}
	res.Summary = runner.ExtractSummary(reply)
	question, asked := runner.ExtractQuestion(reply)
	res.Question = question
	res.Status = status(out, asked)
	switch {
	case canceled:
		res.Status, res.Error = "error", canceledWorker
	case res.Status == "failed":
		res.Error = out.Incomplete
	case res.Status == "ok" && checksCutShort(ctx, checks):
		// The checks did not all run, so the result must not look verified. Any
		// other status already tells the planner what to handle first.
		res.Status, res.Error = "error", "canceled during --verify; the worker had finished"
	}
	res.DurationMS = time.Since(start).Milliseconds()
	return res
}

const canceledWorker = "canceled before the worker finished"

// collectGrace is how long git may still take to list the changes after a cancel.
const collectGrace = 30 * time.Second

// outlive returns a context that ends grace after ctx is canceled, not with it.
func outlive(ctx context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	longer, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(grace, cancel) })
	return longer, func() { stop(); cancel() }
}

// workerCanceled reports whether a cancel, and not the worker itself, ended it.
func workerCanceled(ctx context.Context, out runner.Result, err error) bool {
	return ctx.Err() != nil && !out.TimedOut && (err != nil || out.ExitCode == -1)
}

// checksCutShort reports whether a cancel stopped a check or kept one from starting.
func checksCutShort(ctx context.Context, checks []runner.VerifyResult) bool {
	if ctx.Err() == nil || len(checks) == 0 {
		return false
	}
	last := checks[len(checks)-1]
	return last.Exit == -1 && !last.TimedOut
}

// status maps the worker's outcome. A crash or timeout wins over a question:
// the process outcome is what the planner must handle first.
func status(out runner.Result, asked bool) string {
	switch {
	case out.TimedOut:
		return "timeout"
	case out.ExitCode != 0:
		return "failed"
	case out.Incomplete != "":
		return "failed"
	case out.StopReason != "" && out.StopReason != "end_turn":
		return "failed"
	case asked:
		return "needs_input"
	default:
		return "ok"
	}
}

// resumeReason is the part of a resume error after its acp.ErrResumeFailed
// prefix. The runner wraps the error as "run <command> over acp: ", and that
// wrap repeats the prefix, so the last occurrence is the real reason.
func resumeReason(err error) string {
	msg := err.Error()
	marker := acp.ErrResumeFailed.Error() + ": "
	if i := strings.LastIndex(msg, marker); i >= 0 {
		return msg[i+len(marker):]
	}
	return msg
}

// newRunID is sortable by time and unique enough for runs started in the same
// second: the suffix is 32 random bits. Ids from before this change have 4 hex
// chars instead of 8; they stay readable (see runIDSuffix in status.go).
func newRunID(now time.Time) string {
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix) // crypto/rand.Read never returns an error
	return now.UTC().Format("20060102-150405") + "-" + hex.EncodeToString(suffix)
}

// createRunDir makes the log dir for run id under runsDir. It fails if the dir
// already exists: a collision means two runs share an id, and reusing the dir
// would mix their logs. There is no retry; 32 random bits make it unlikely.
func createRunDir(runsDir, id string) (string, error) {
	if err := os.MkdirAll(runsDir, 0o700); err != nil {
		return "", err
	}
	dir := filepath.Join(runsDir, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("run id %s collided with an existing run; start the run again", id)
		}
		return "", err
	}
	return dir, nil
}

// absPath makes a past result traceable to its repo. If the path cannot be
// resolved, the flag value as given still beats an empty field.
func absPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// stateDir follows the XDG base directory spec: $XDG_STATE_HOME/delegate,
// falling back to ~/.local/state/delegate.
func stateDir() (string, error) {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "delegate"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find state dir: %w", err)
	}
	return filepath.Join(home, ".local", "state", "delegate"), nil
}

// usageOf is u in the shape of the result; nil stays nil.
func usageOf(u *runner.Usage) *usage {
	if u == nil {
		return nil
	}
	return &usage{
		InputTokens:      u.InputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens,
		CostUSD:          u.CostUSD,
	}
}

// writeRunLogs writes the worker's stdout.log and stderr.log, and acp.jsonl
// when there is a transcript.
func writeRunLogs(dir string, out runner.Result) error {
	files := map[string]string{"stdout.log": out.Output, "stderr.log": out.Stderr}
	if out.Log != "" {
		files["stdout.log"] = out.Log
	}
	if out.Transcript != "" {
		files["acp.jsonl"] = out.Transcript
	}
	return writeLogs(dir, files)
}

func writeLogs(dir string, files map[string]string) error {
	var errs []error
	for name, content := range files {
		errs = append(errs, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("write logs: %w", err)
	}
	return nil
}
