package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/afplana/delegate/internal/config"
	"github.com/afplana/delegate/internal/fan"
	"github.com/afplana/delegate/internal/plan"
)

// groupResult is the one JSON line `delegate fan` prints and saves as
// group.json.
type groupResult struct {
	Group      string   `json:"group"`
	Status     string   `json:"status"` // ok | needs_input | failed | error
	Runs       []result `json:"runs"`   // in manifest order
	Error      string   `json:"error,omitempty"`
	DurationMS int64    `json:"duration_ms"`
}

const groupFileName = "group.json"

// lockedWriter lets parallel slices share one stderr.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p) //nolint:wrapcheck // a plain pass-through
}

// runFan implements `delegate fan`: every slice of the manifest is a normal
// run in its own repo and worktree. Flag mistakes print usage and return 2;
// anything else prints one group result.
func runFan(ctx context.Context, args []string, stdout, stderr io.Writer, cfg config.Config) int {
	const usage = "usage: delegate fan <manifest.yaml> [--parallel N] [--events]"
	var (
		parallel int
		events   bool
	)
	fs := flag.NewFlagSet("fan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.IntVar(&parallel, "parallel", 0, "slices to run at once (default: the manifest's, else 3; 1..8)")
	fs.BoolVar(&events, "events", false, "print progress as JSON lines on stderr while the workers run")
	// Accept flags before and after the manifest.
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	manifestPath := fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}

	start := time.Now()
	out := &lockedWriter{w: stderr}
	group := groupResult{Runs: []result{}}
	finish := func() int { return emitGroup(group, start, stdout, stderr) }

	// A worker is a full agent session; it must never fan out.
	if outer := os.Getenv(runIDEnv); outer != "" {
		group.Status, group.Error = "error", fmt.Sprintf("nested delegate fan inside run %s", outer)
		return finish()
	}
	m, err := fan.Load(manifestPath)
	if err != nil {
		group.Status, group.Error = "error", err.Error()
		return finish()
	}
	group.Group = m.Group
	if parallel != 0 {
		m.Parallel = parallel
	}
	if err := errors.Join(m.Validate(), precheck(ctx, m, cfg)); err != nil {
		group.Status, group.Error = "error", err.Error()
		return finish()
	}
	var contract string
	if m.Contract != "" {
		data, err := os.ReadFile(m.Contract)
		if err != nil {
			group.Status, group.Error = "error", fmt.Sprintf("read contract: %v", err)
			return finish()
		}
		contract = string(data)
	}

	group.Runs = runSlices(ctx, m, contract, events, cfg, out)
	group.Status = groupStatus(group.Runs)
	return finish()
}

// precheck refuses the whole fan before any worktree exists: every slice's
// plan has its sections, its profile exists and its CLI is installed, and its
// repo is a git repo. Problems of all slices are reported together.
func precheck(ctx context.Context, m fan.Manifest, cfg config.Config) error {
	state, err := stateDir()
	if err != nil {
		return err
	}
	store := storeIn(state)
	var errs []error
	for i, s := range m.Slices {
		bad := func(format string, a ...any) {
			errs = append(errs, fmt.Errorf("slice %d (%s): %s", i+1, s.Repo, fmt.Sprintf(format, a...)))
		}
		if data, err := os.ReadFile(s.Plan); err == nil {
			if missing := plan.Parse(string(data)).Missing(); len(missing) > 0 {
				bad("plan missing sections: %s", strings.Join(missing, ", "))
			}
		}
		repo, err := store.Open(ctx, s.Repo)
		if err != nil {
			bad("%v", err)
			continue
		}
		repoCfg, err := cfg.WithRepoFile(filepath.Join(repo.Top, ".delegate.yaml"))
		if err != nil {
			bad("%v", err)
			continue
		}
		if err := checkProfile(repoCfg, s.Profile); err != nil {
			bad("%v", err)
		}
	}
	return errors.Join(errs...)
}

// checkProfile reports whether the profile called name exists and its CLI is
// installed. An empty name means the default profile.
func checkProfile(cfg config.Config, name string) error {
	isDefault := name == ""
	if isDefault {
		name = cfg.Default
	}
	profile, err := config.Lookup(cfg.Profiles, name)
	if err != nil {
		return err
	}
	_, err = findCommand(cfg, profile, isDefault)
	return err
}

// runSlices runs every slice, at most m.Parallel at a time, and returns the
// results in manifest order.
func runSlices(ctx context.Context, m fan.Manifest, contract string, events bool, cfg config.Config, stderr io.Writer) []result {
	results := make([]result, len(m.Slices))
	sem := make(chan struct{}, m.Parallel)
	var wg sync.WaitGroup
	for i, s := range m.Slices {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
			}
			// Checked here too: select picks at random when both are ready.
			if ctx.Err() != nil {
				results[i] = canceledResult(s.Profile, s.Repo, m.Group)
				return
			}
			results[i] = execute(ctx, runFlags{
				task:     s.Plan,
				profile:  s.Profile,
				repo:     s.Repo,
				timeout:  s.Timeout,
				verify:   s.Verify,
				events:   events,
				contract: contract,
				group:    m.Group,
			}, cfg, stderr)
			if err := saveResult(results[i]); err != nil {
				fmt.Fprintf(stderr, "delegate: save result: %v\n", err)
			}
		})
	}
	wg.Wait()
	return results
}

// canceledResult is the result of a run in a group that was canceled before
// anything was created for it.
func canceledResult(profile, repo, group string) result {
	now := time.Now()
	return result{
		RunID: newRunID(now), Profile: profile, Repo: absPath(repo), Group: group,
		StartedAt: now.UTC().Format(time.RFC3339), Status: "error",
		Error: "canceled before start", FilesChanged: []string{},
	}
}

// groupStatus: error if any run errored; ok only when every run is ok and
// every verify command exited 0; else needs_input if any run asks; else failed.
func groupStatus(runs []result) string {
	allOK, asks := true, false
	for _, r := range runs {
		switch r.Status {
		case "error":
			return "error"
		case "ok":
			for _, v := range r.Verify {
				if v.Exit != 0 {
					allOK = false
				}
			}
		case "needs_input":
			allOK, asks = false, true
		default:
			allOK = false
		}
	}
	switch {
	case allOK:
		return "ok"
	case asks:
		return "needs_input"
	default:
		return "failed"
	}
}

// emitGroup prints the group line, saves group.json when the group has a
// valid name, and returns the exit code (0 only for ok, as `emit` does).
func emitGroup(g groupResult, start time.Time, stdout, stderr io.Writer) int {
	g.DurationMS = time.Since(start).Milliseconds()
	line, err := json.Marshal(g)
	if err != nil {
		fmt.Fprintf(stderr, "delegate: encode result: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, string(line))
	if fan.ValidGroup(g.Group) {
		if err := saveGroup(g, line, start); err != nil {
			fmt.Fprintf(stderr, "delegate: save group result: %v\n", err)
		}
	}
	if g.Status != "ok" {
		return 1
	}
	return 0
}

// saveGroup writes groups/<group>-<first run id>/group.json. A group that
// never started a run gets a fresh id so `status` can still find it.
func saveGroup(g groupResult, line []byte, start time.Time) error {
	state, err := stateDir()
	if err != nil {
		return err
	}
	id := newRunID(start)
	if len(g.Runs) > 0 && g.Runs[0].RunID != "" {
		id = g.Runs[0].RunID
	}
	groups := filepath.Join(state, "groups")
	if err := os.MkdirAll(groups, 0o700); err != nil {
		return fmt.Errorf("create groups dir: %w", err)
	}
	// Mkdir, not MkdirAll: never overwrite an earlier fan's result.
	dir := filepath.Join(groups, g.Group+"-"+id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return fmt.Errorf("create group dir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, groupFileName), line, 0o600); err != nil { //nolint:gosec // G703: dir is built from a validated group name and a generated run id
		return fmt.Errorf("write %s: %w", groupFileName, err)
	}
	return nil
}
