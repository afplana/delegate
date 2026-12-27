package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/afplana/delegate/internal/config"
	"github.com/afplana/delegate/internal/history"
	"github.com/afplana/delegate/internal/workspace"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// maxMCPRuns is how many workers one server runs at once.
	maxMCPRuns = 8
	// maxMCPTimeout bounds every run: nobody is watching a terminal here.
	maxMCPTimeout = 4 * time.Hour
	// maxMCPWait keeps a waiting delegate_status under common client limits.
	maxMCPWait = 50 * time.Second
	// cancelWait covers the ACP cancel grace plus collectGrace.
	cancelWait = 45 * time.Second
)

const mcpInstructions = `delegate hands a written plan to a worker agent, which edits a new git worktree of the repo. You plan and review; the worker types.

1. Write a self-contained plan in Markdown with non-empty "# Goal", "# Steps" and "# Acceptance criteria" sections. The worker sees none of your context. Add "# Files" with what it may change: one path per line (a file, "dir/" or a glob like "pkg/*_test.go"), no sentences. Changed files that match none are listed in out_of_scope.
2. Call delegate_run. It returns a run_id at once.
3. Call delegate_status with that run_id and wait_seconds 50 until status is no longer "running".
4. Review the changes before you trust them, with delegate_diff or git -C <workdir> diff <base>. Run the tests in workdir if you can. Nothing is merged or pushed.

Status needs_input means the worker asked something (see question): answer with delegate_resume. To have a plan challenged by another model first, use delegate_ask. The worktree starts from the last commit, so uncommitted changes are not in it. Runs stop when this server's client disconnects.`

// mcpServer runs delegate for one MCP client. Runs belong to the server, not
// to the tool call that started them.
type mcpServer struct {
	ctx    context.Context // ends with the server; every run derives from it
	stop   context.CancelFunc
	cfg    config.Config
	roots  []string // resolved folders whose repos the client may use
	state  string
	stderr io.Writer

	mu    sync.Mutex
	slots int // runs being prepared or running
	jobs  map[string]*mcpJob
	wg    sync.WaitGroup
}

// mcpJob is one running worker. res may be read once done is closed.
type mcpJob struct {
	started mcpStarted
	begin   time.Time
	cancel  context.CancelFunc
	done    chan struct{}
	res     result
}

// mcpStarted describes a run that has not finished.
type mcpStarted struct {
	RunID          string `json:"run_id"`
	Status         string `json:"status"` // always "running"
	Profile        string `json:"profile"`
	Repo           string `json:"repo"`
	Workdir        string `json:"workdir"`
	Branch         string `json:"branch"`
	ElapsedSeconds int    `json:"elapsed_seconds"`
	Note           string `json:"note,omitempty"`
}

type mcpRunInput struct {
	Plan           string `json:"plan" jsonschema:"the plan as Markdown, with non-empty # Goal, # Steps and # Acceptance criteria sections; optional # Files lists what the worker may change, one path per line, no sentences"`
	Repo           string `json:"repo" jsonschema:"absolute path of the git repository"`
	Profile        string `json:"profile,omitempty" jsonschema:"worker profile name from delegate_profiles; the user's default when omitted"`
	TimeoutMinutes int    `json:"timeout_minutes,omitempty" jsonschema:"stop the worker after this many minutes (1-240; default: the profile's)"`
}

type mcpStatusInput struct {
	RunID       string `json:"run_id,omitempty" jsonschema:"the run to look up; omit it to list the running ones"`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"wait up to this many seconds (0-50) for the run to finish"`
}

type mcpCancelInput struct {
	RunID string `json:"run_id" jsonschema:"the running run to stop"`
}

type mcpResumeInput struct {
	RunID          string `json:"run_id" jsonschema:"a run with status needs_input"`
	Answer         string `json:"answer" jsonschema:"the answer to the worker's question"`
	TimeoutMinutes int    `json:"timeout_minutes,omitempty" jsonschema:"stop the worker after this many minutes (1-240; default: the profile's)"`
}

type mcpProfile struct {
	Name      string `json:"name"`
	Default   bool   `json:"default,omitempty"`
	Installed bool   `json:"installed"`
}

// runMCP implements `delegate mcp`: an MCP server on stdin and stdout, which
// ends when the client closes stdin. Nothing else may write to stdout.
func runMCP(ctx context.Context, args []string, stderr io.Writer, cfg config.Config) int {
	const usage = "usage: delegate mcp --root <dir> [--root <dir>]..."
	var roots stringList
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Var(&roots, "root", "folder whose git repositories the client may use (repeatable, required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if len(roots) == 0 || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "delegate mcp: pass at least one --root and no other arguments")
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if outer := os.Getenv(runIDEnv); outer != "" {
		fmt.Fprintf(stderr, "delegate: nested delegate mcp inside run %s\n", outer)
		return 1
	}
	// Some clients start servers without our environment, so check the folder too.
	if state, err := stateDir(); err == nil {
		if cwd, err := os.Getwd(); err == nil && within(resolved(cwd), []string{resolved(filepath.Join(state, "worktrees"))}) {
			fmt.Fprintf(stderr, "delegate: nested delegate mcp: %s is the worktree of a delegate run\n", cwd)
			return 1
		}
	}
	// A client that dies closes our pipes. Without this, the next write to
	// stdout or stderr would end delegate before it stopped its workers.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)

	s, err := newMCPServer(ctx, cfg, roots, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "delegate: %v\n", err)
		return 1
	}
	// Stop the runs as soon as a signal arrives; Run may still be waiting for
	// open tool calls then. When the client disconnects, only Run returns.
	stopEarly := context.AfterFunc(ctx, s.shutdown)
	defer stopEarly()
	err = s.protocol().Run(ctx, &mcp.StdioTransport{})
	s.shutdown()
	if err != nil && ctx.Err() == nil {
		fmt.Fprintf(stderr, "delegate: mcp: %v\n", err)
		return 1
	}
	return 0
}

func newMCPServer(ctx context.Context, cfg config.Config, roots []string, stderr io.Writer) (*mcpServer, error) {
	state, err := stateDir()
	if err != nil {
		return nil, err
	}
	s := &mcpServer{cfg: cfg, state: state, stderr: &lockedWriter{w: stderr}, jobs: map[string]*mcpJob{}}
	for _, root := range roots {
		if rest, ok := strings.CutPrefix(root, "~/"); ok { // clients do not expand ~
			if home, err := os.UserHomeDir(); err == nil {
				root = filepath.Join(home, rest)
			}
		}
		real, err := realPath(root)
		if err != nil {
			return nil, fmt.Errorf("--root %s: %w", root, err)
		}
		s.roots = append(s.roots, real)
	}
	s.ctx, s.stop = context.WithCancel(ctx)
	return s, nil
}

// shutdown cancels every run and waits until their results are saved.
func (s *mcpServer) shutdown() {
	s.mu.Lock()
	s.stop() // under mu, so no run can reserve a slot after this
	s.mu.Unlock()
	s.wg.Wait()
}

// protocol registers the tools. verify, in-place runs, clean and the config
// are left out on purpose: see "MCP server" in docs/design.md.
func (s *mcpServer) protocol() *mcp.Server {
	server := mcp.NewServer(
		&mcp.Implementation{Name: "delegate", Version: currentVersion()},
		&mcp.ServerOptions{Instructions: mcpInstructions, Capabilities: &mcp.ServerCapabilities{}},
	)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delegate_run",
		Description: "Start a worker agent on a written plan, in a new git worktree of repo. Returns a run_id at once; the run can take many minutes. Follow it with delegate_status.",
	}, s.run)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delegate_status",
		Description: "Get a run's state, or its result once it has finished: status, files_changed, summary, workdir, base, question. Set wait_seconds to wait instead of polling. Without run_id it lists the running runs.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.status)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delegate_cancel",
		Description: "Stop a running run and return its result. What the worker changed so far stays in its worktree.",
	}, s.cancelRun)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delegate_resume",
		Description: "Answer the question of a run with status needs_input. The worker continues in the same worktree under a new run_id. Each run can be resumed once.",
	}, s.resume)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delegate_profiles",
		Description: "List the worker profiles the user configured and whether each one's CLI is installed.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.profiles)
	s.addReviewTools(server)
	return server
}

func (s *mcpServer) run(ctx context.Context, _ *mcp.CallToolRequest, in mcpRunInput) (*mcp.CallToolResult, any, error) {
	if strings.TrimSpace(in.Plan) == "" {
		return nil, nil, errors.New("plan is empty")
	}
	timeout, err := minutes(in.TimeoutMinutes)
	if err != nil {
		return nil, nil, err
	}
	repo, err := s.checkRepo(ctx, in.Repo)
	if err != nil {
		return nil, nil, err
	}
	f := runFlags{plan: in.Plan, repo: repo, profile: in.Profile, timeout: timeout}
	return s.start(ctx, "", func(ctx context.Context) (execution, *result) {
		return prepareRun(ctx, f, s.cfg, s.stderr)
	})
}

func (s *mcpServer) resume(ctx context.Context, _ *mcp.CallToolRequest, in mcpResumeInput) (*mcp.CallToolResult, any, error) {
	if strings.TrimSpace(in.Answer) == "" {
		return nil, nil, errors.New("answer is empty")
	}
	timeout, err := minutes(in.TimeoutMinutes)
	if err != nil {
		return nil, nil, err
	}
	orig, err := s.stored(ctx, in.RunID)
	if err != nil {
		return nil, nil, err
	}
	if !s.ownWorktree(orig) {
		return nil, nil, fmt.Errorf("run %s worked in place, not in its own worktree: resume it with the delegate CLI", in.RunID)
	}
	note := ""
	if len(orig.Verify)+len(orig.VerifySkipped) > 0 {
		note = "the original run's --verify commands are not run over MCP: run the checks in workdir yourself"
	}
	return s.start(ctx, note, func(ctx context.Context) (execution, *result) {
		return prepareResume(ctx, in.RunID, resumeFlags{answer: in.Answer, timeout: timeout, noVerify: true}, s.cfg)
	})
}

// start prepares a run while the client waits, so mistakes come back at once,
// then lets the worker run in the background.
func (s *mcpServer) start(req context.Context, note string, prepare func(context.Context) (execution, *result)) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return nil, nil, errors.New("the delegate server is shutting down")
	}
	if s.slots >= maxMCPRuns {
		s.mu.Unlock()
		return nil, nil, fmt.Errorf("%d runs are already running: wait for one to finish or cancel it", maxMCPRuns)
	}
	s.slots++
	s.wg.Add(1)
	s.mu.Unlock()

	begin := time.Now()
	ctx, cancel := context.WithCancel(s.ctx)
	release := func() {
		cancel()
		s.mu.Lock()
		s.slots--
		s.mu.Unlock()
		s.wg.Done()
	}
	stopWatching := context.AfterFunc(req, cancel)
	ex, failed := prepare(ctx)
	if !stopWatching() && failed == nil {
		// Nobody would learn the run id, so do not start the worker.
		ex.release()
		ex.res.Status, ex.res.Error = "error", "canceled before the worker started: the client canceled the request"
		failed = &ex.res
	}
	if failed != nil {
		s.save(*failed)
		release()
		// The SDK fills Content only for successful results.
		text, err := json.Marshal(*failed)
		if err != nil {
			return nil, nil, fmt.Errorf("encode result: %w", err)
		}
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(text)}}}, nil, nil
	}
	ex.profile.Timeout = mcpTimeout(ex.profile.Timeout)

	job := &mcpJob{
		started: mcpStarted{
			RunID: ex.res.RunID, Status: "running", Profile: ex.res.Profile, Repo: ex.res.Repo,
			Workdir: ex.res.Workdir, Branch: ex.res.Branch, Note: note,
		},
		begin: begin, cancel: cancel, done: make(chan struct{}),
	}
	s.mu.Lock()
	s.jobs[ex.res.RunID] = job
	s.mu.Unlock()
	go func() {
		defer release()
		job.res = workAndSave(ctx, ex, s.stderr) // before the job goes, so the result is never missing
		s.mu.Lock()
		delete(s.jobs, ex.res.RunID)
		s.mu.Unlock()
		close(job.done)
	}()
	return nil, job.started, nil
}

func (s *mcpServer) status(ctx context.Context, _ *mcp.CallToolRequest, in mcpStatusInput) (*mcp.CallToolResult, any, error) {
	if in.RunID == "" {
		return nil, map[string]any{"running": s.running()}, nil
	}
	wait := time.Duration(in.WaitSeconds) * time.Second
	if wait < 0 || wait > maxMCPWait {
		return nil, nil, fmt.Errorf("wait_seconds %d: must be 0 to %d", in.WaitSeconds, int(maxMCPWait.Seconds()))
	}
	if job := s.job(in.RunID); job != nil {
		if job.wait(ctx, s.ctx, wait) {
			return nil, job.res, nil
		}
		return nil, job.state(), nil
	}
	res, err := s.stored(ctx, in.RunID)
	if err != nil {
		return nil, nil, err
	}
	return nil, res, nil
}

func (s *mcpServer) cancelRun(ctx context.Context, _ *mcp.CallToolRequest, in mcpCancelInput) (*mcp.CallToolResult, any, error) {
	job := s.job(in.RunID)
	if job == nil {
		return nil, nil, fmt.Errorf("run %q is not running here", in.RunID)
	}
	job.cancel()
	if job.wait(ctx, context.Background(), cancelWait) {
		return nil, job.res, nil
	}
	return nil, job.state(), nil
}

func (s *mcpServer) profiles(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
	list := []mcpProfile{}
	for _, name := range slices.Sorted(maps.Keys(s.cfg.Profiles)) {
		_, err := exec.LookPath(s.cfg.Profiles[name].Command)
		list = append(list, mcpProfile{Name: name, Default: name == s.cfg.Default, Installed: err == nil})
	}
	return nil, map[string]any{"profiles": list}, nil
}

func (s *mcpServer) job(id string) *mcpJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jobs[id]
}

// running lists the running runs, oldest first.
func (s *mcpServer) running() []mcpStarted {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := []mcpStarted{}
	for _, id := range slices.Sorted(maps.Keys(s.jobs)) {
		list = append(list, s.jobs[id].state())
	}
	return list
}

func (j *mcpJob) state() mcpStarted {
	st := j.started
	st.ElapsedSeconds = int(time.Since(j.begin).Seconds())
	return st
}

// wait reports whether the job finished within d, before either context ended.
func (j *mcpJob) wait(req, server context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-j.done:
		return true
	case <-timer.C:
	case <-req.Done():
	case <-server.Done():
	}
	return false
}

func (s *mcpServer) save(res result) {
	if err := saveResult(res); err != nil {
		fmt.Fprintf(s.stderr, "delegate: save result: %v\n", err)
	}
}

// stored reads the result of a finished run. Runs of repos the client may not
// use are reported like unknown ones.
func (s *mcpServer) stored(ctx context.Context, id string) (result, error) {
	var res result
	if !history.ValidRunID(id) {
		return res, fmt.Errorf("no run %q", id)
	}
	dir := filepath.Join(s.state, "runs", id)
	data, err := os.ReadFile(filepath.Join(dir, "result.json")) //nolint:gosec // G304: id is checked by history.ValidRunID above
	if err != nil {
		if _, statErr := os.Stat(dir); statErr == nil {
			return res, fmt.Errorf("run %s has no result: it is running in another delegate process, or was killed", id)
		}
		return res, fmt.Errorf("no run %q", id)
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return res, fmt.Errorf("read result of run %s: %w", id, err)
	}
	if _, err := s.checkRepo(ctx, res.Repo); err != nil {
		return result{}, fmt.Errorf("no run %q", id)
	}
	return res, nil
}

// ownWorktree reports whether run worked in a worktree delegate made for it.
func (s *mcpServer) ownWorktree(run result) bool {
	worktrees := resolved(filepath.Join(s.state, "worktrees"))
	real, err := realPath(run.Workdir)
	if err != nil { // removed since: its folder still tells
		return resolved(filepath.Dir(run.Workdir)) == worktrees
	}
	return within(real, []string{worktrees})
}

// checkRepo returns the top of repo's working tree. It refuses a repo whose
// working tree or git directory is outside the roots, and a worker's own
// worktree: a worker must not start workers.
func (s *mcpServer) checkRepo(ctx context.Context, repo string) (string, error) {
	if !filepath.IsAbs(repo) {
		return "", fmt.Errorf("repo %q: pass an absolute path", repo)
	}
	check := func(path string) error {
		real, err := realPath(path)
		if err != nil {
			return fmt.Errorf("repo %s: %w", repo, err)
		}
		if !within(real, s.roots) {
			return fmt.Errorf("repo %s is outside the folders this server may use (%s); the user sets them with --root", repo, strings.Join(s.roots, ", "))
		}
		if within(real, []string{resolved(filepath.Join(s.state, "worktrees"))}) {
			return fmt.Errorf("repo %s is the worktree of a delegate run: use the original repo", repo)
		}
		return nil
	}
	if err := check(repo); err != nil {
		return "", err
	}
	top, err := workspace.Root(ctx, repo)
	if err != nil {
		return "", err
	}
	if err := check(top); err != nil {
		return "", err
	}
	// The branch and the worktree are created there, and its hooks run.
	gitDir, err := workspace.CommonDir(ctx, top)
	if err != nil {
		return "", err
	}
	return top, check(gitDir)
}

// realPath is path without symlinks; it must be an existing directory.
func realPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("not a directory")
	}
	return real, nil
}

// resolved is realPath, or the cleaned path when it no longer exists.
func resolved(path string) string {
	if real, err := realPath(path); err == nil {
		return real
	}
	return filepath.Clean(path)
}

// within reports whether path is one of dirs or inside one.
func within(path string, dirs []string) bool {
	return slices.ContainsFunc(dirs, func(dir string) bool {
		rel, err := filepath.Rel(dir, path)
		return err == nil && filepath.IsLocal(rel)
	})
}

// minutes checks a timeout_minutes input; 0 keeps the profile's timeout.
func minutes(n int) (time.Duration, error) {
	limit := int(maxMCPTimeout.Minutes())
	if n < 0 || n > limit {
		return 0, fmt.Errorf("timeout_minutes %d: must be 1 to %d", n, limit)
	}
	return time.Duration(n) * time.Minute, nil
}

// mcpTimeout bounds a profile's timeout; 0 means it had none.
func mcpTimeout(d time.Duration) time.Duration {
	if d <= 0 || d > maxMCPTimeout {
		return maxMCPTimeout
	}
	return d
}
