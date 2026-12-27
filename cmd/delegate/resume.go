package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/afplana/delegate/internal/config"
	"github.com/afplana/delegate/internal/history"
	"github.com/afplana/delegate/internal/plan"
	"github.com/afplana/delegate/internal/runner"
	"github.com/afplana/delegate/internal/workspace"
)

// resumeFlags are the flags of `delegate resume`. The profile, repo and
// workspace always come from the run being resumed.
type resumeFlags struct {
	answer  string
	timeout time.Duration
	verify  stringList
	events  bool
	// noVerify drops the original run's commands instead of repeating them.
	noVerify bool
}

// runResume implements `delegate resume <run-id> --answer "..."`: it answers a
// needs_input run's question and continues in the same worktree and branch.
// Flag mistakes print usage and return 2; anything else prints one result.
func runResume(ctx context.Context, args []string, stdout, stderr io.Writer, cfg config.Config) int {
	const usage = `usage: delegate resume <run-id> --answer "..." [--verify cmd]... [--timeout d] [--events]`
	if len(args) < 1 || args[0] == "" || args[0][0] == '-' {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	id := args[0]
	var f resumeFlags
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&f.answer, "answer", "", "the planner's answer to the worker's question (required)")
	fs.DurationVar(&f.timeout, "timeout", 0, "stop the worker after this long (default: the profile's)")
	fs.Var(&f.verify, "verify", "shell command to run in the workdir after the worker (repeatable; replaces the original run's commands)")
	fs.BoolVar(&f.events, "events", false, "print progress as JSON lines on stderr while the worker runs")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if f.answer == "" {
		fmt.Fprintln(stderr, "delegate resume: --answer is required")
		fmt.Fprintln(stderr, usage)
		return 2
	}
	return emit(resume(ctx, id, f, cfg, stderr), stdout, stderr)
}

// resume does one resumed run. Failures of delegate itself, and every refusal,
// become status "error".
func resume(ctx context.Context, id string, f resumeFlags, cfg config.Config, stderr io.Writer) result {
	ex, failed := prepareResume(ctx, id, f, cfg)
	if failed != nil {
		return *failed
	}
	defer ex.release()
	res := work(ctx, ex, stderr)
	// Saved before the unlock: the next resume must see that this one happened.
	if err := saveResult(res); err != nil {
		fmt.Fprintf(stderr, "delegate: save result: %v\n", err)
	}
	return res
}

// prepareResume does everything before the worker starts. It returns the
// result to report when the run cannot be resumed, else nil.
func prepareResume(ctx context.Context, id string, f resumeFlags, cfg config.Config) (execution, *result) {
	start := time.Now()
	res := result{
		RunID:        newRunID(start),
		ResumedFrom:  id,
		StartedAt:    start.UTC().Format(time.RFC3339),
		FilesChanged: []string{},
	}
	fail := func(err error) (execution, *result) {
		res.Status = "error"
		res.Error = err.Error()
		res.DurationMS = time.Since(start).Milliseconds()
		return execution{}, &res
	}

	if outer := os.Getenv(runIDEnv); outer != "" {
		return fail(fmt.Errorf("nested delegate resume inside run %s", outer))
	}
	state, err := stateDir()
	if err != nil {
		return fail(err)
	}
	runs := filepath.Join(state, "runs")
	orig, err := loadResumable(runs, id)
	if err != nil {
		return fail(err)
	}
	res.Profile, res.Repo = orig.Profile, orig.Repo

	// The repo's .delegate.yaml may pick timeouts, never what runs.
	root, err := workspace.Root(ctx, orig.Repo)
	if err != nil {
		return fail(fmt.Errorf("repo %s of run %s: %w", orig.Repo, id, err))
	}
	cfg, err = cfg.WithRepoFile(filepath.Join(root, ".delegate.yaml"))
	if err != nil {
		return fail(err)
	}
	// Never switch profile: the question was asked to this one.
	profile, err := config.Lookup(cfg.Profiles, orig.Profile)
	if err != nil {
		return fail(fmt.Errorf("profile %q of run %s: %w", orig.Profile, id, err))
	}
	if _, err := exec.LookPath(profile.Command); err != nil {
		return fail(fmt.Errorf("profile %q: command %q not on PATH: install it and resume again (resume never switches profile)", profile.Name, profile.Command))
	}
	if f.timeout > 0 {
		profile.Timeout = f.timeout
	}

	planText, err := os.ReadFile(filepath.Join(runs, id, planFileName)) //nolint:gosec // G703: id was checked by history.ValidRunID in loadResumable
	if err != nil {
		return fail(fmt.Errorf("run %s has no %s (it predates resume): start a new run with the answer in the plan", id, planFileName))
	}
	ws, err := workspace.Existing(ctx, orig.Workdir, orig.Branch, orig.Base)
	if err != nil {
		return fail(err)
	}

	unlock, err := lockWorkdir(ws.Dir)
	if err != nil {
		return fail(err)
	}
	// Checked again under the lock: another resume may have just finished.
	if _, err := loadResumable(runs, id); err != nil {
		unlock()
		return fail(err)
	}

	logDir, err := createRunDir(filepath.Join(state, "runs"), res.RunID)
	if err != nil {
		res.RunID = "" // no run was created, and the id may belong to another one
		unlock()
		return fail(fmt.Errorf("create log dir: %w", err))
	}
	res.LogDir = logDir
	res.Workdir, res.Branch, res.Base = ws.Dir, ws.Branch, ws.Base

	verify := []string(f.verify)
	if len(verify) == 0 {
		// At most one of the two is set.
		verify = append(verify, orig.VerifySkipped...)
		for _, v := range orig.Verify {
			verify = append(verify, v.Cmd)
		}
	}
	if f.noVerify {
		// Recorded, so a later resume with the CLI runs them again.
		res.VerifySkipped, verify = verify, nil
	}

	full := runner.WorkerContract + string(planText) +
		"\n\n# Earlier question\n" + orig.Question +
		"\n\n# Planner's answer\n" + f.answer +
		"\n\nYour earlier work is already in this worktree; continue from it.\n" + runner.SummaryInstruction
	ex := execution{
		res:      res,
		start:    start,
		profile:  profile,
		ws:       ws,
		planText: string(planText),
		parsed:   plan.Parse(string(planText)),
		prompt:   full,
		verify:   verify,
		events:   f.events,
		policy:   cfg.Permissions,
		unlock:   unlock,
	}
	if profile.Transport == runner.TransportACP {
		if sessionID := readSessionID(filepath.Join(runs, id)); sessionID != "" {
			ex.resumeSessionID = sessionID
			ex.fallbackPrompt = full
			ex.prompt = "The planner answers your question:\n" + f.answer +
				"\n\nContinue the task in this worktree.\n" + runner.SummaryInstruction
		}
	}
	return ex, nil
}

// loadResumable reads run id's result and refuses unless it is a needs_input
// run nobody has resumed yet.
func loadResumable(runs, id string) (result, error) {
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
	if orig.Status != "needs_input" {
		return orig, fmt.Errorf("run %s has status %q: only a needs_input run can be resumed", id, orig.Status)
	}
	if _, err := os.Stat(filepath.Join(runs, id, planFileName)); err != nil { //nolint:gosec // G703: id is checked by history.ValidRunID above
		return orig, fmt.Errorf("run %s has no %s (it predates resume): start a new run with the answer in the plan", id, planFileName)
	}
	all, _, err := history.Load(runs)
	if err != nil {
		return orig, err
	}
	// An errored resume does not block: the question is still open.
	var child *history.Run
	for i := range all {
		r := &all[i]
		if r.ResumedFrom != id || r.Status == "error" {
			continue
		}
		if child == nil || r.ID > child.ID {
			child = r
		}
	}
	if child == nil {
		return orig, nil
	}
	if child.Status == "needs_input" {
		return orig, fmt.Errorf("run %s was already resumed by run %s, which asks again: resume %s instead", id, child.ID, child.ID)
	}
	return orig, fmt.Errorf("run %s was already resumed by run %s (status %s): start a new run to change it", id, child.ID, child.Status)
}

// readSessionID returns the session id saved in a run's log dir, or "" when
// there is none (an exec profile, or a run from before resume existed).
func readSessionID(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, sessionFileName)) //nolint:gosec // G703: dir is a validated run dir
	if err != nil {
		return ""
	}
	var s sessionFile
	if json.Unmarshal(data, &s) != nil {
		return ""
	}
	return s.SessionID
}
