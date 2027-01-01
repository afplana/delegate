package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/afplana/delegate/internal/config"
	"github.com/afplana/delegate/internal/fan"
	"github.com/afplana/delegate/internal/plan"
)

// maxBest is how many runs of one plan `--n` or a `--profile` list may ask for.
const maxBest = 8

// bestProfiles turns --n and --profile into one profile name per run. nSet
// says whether --n was given. One name means a plain run.
func bestProfiles(n int, nSet bool, profile string) ([]string, error) {
	if n < 1 || n > maxBest {
		return nil, fmt.Errorf("--n %d: must be 1..%d", n, maxBest)
	}
	if !strings.Contains(profile, ",") {
		return slices.Repeat([]string{profile}, n), nil
	}
	if nSet {
		return nil, errors.New("--n and a list of profiles can't be combined: name a profile twice to run it twice")
	}
	names := strings.Split(profile, ",")
	if len(names) > maxBest {
		return nil, fmt.Errorf("--profile names %d profiles: at most %d", len(names), maxBest)
	}
	for i, name := range names {
		names[i] = strings.TrimSpace(name)
		if names[i] == "" {
			return nil, fmt.Errorf("--profile %q: empty profile name", profile)
		}
	}
	return names, nil
}

// runBest runs one plan once per name in profiles, each in its own worktree,
// and prints one group result with the best run first.
func runBest(ctx context.Context, f runFlags, profiles []string, cfg config.Config, stdout, stderr io.Writer) int {
	start := time.Now()
	group := groupResult{Group: fmt.Sprintf("best-of-%d", len(profiles)), Runs: []result{}}
	fail := func(err error) int {
		group.Status, group.Error = "error", err.Error()
		return emitGroup(group, start, stdout, stderr)
	}
	if outer := os.Getenv(runIDEnv); outer != "" {
		return fail(fmt.Errorf("nested delegate run inside run %s", outer))
	}
	// Read once, so every run gets the same plan.
	data, err := os.ReadFile(f.task)
	if err != nil {
		return fail(fmt.Errorf("read task: %w", err))
	}
	f.plan = string(data)
	if err := checkBest(ctx, f, profiles, cfg); err != nil {
		return fail(err)
	}

	f.group = group.Group
	group.Runs = runAll(ctx, f, profiles, cfg, &lockedWriter{w: stderr})
	rankRuns(group.Runs)
	group.Status = bestStatus(group.Runs)
	// The caller reviews the first run. The others keep what ranks them;
	// `delegate status <run_id>` has the rest.
	for i := 1; i < len(group.Runs); i++ {
		r := &group.Runs[i]
		r.Summary = ""
		for j := range r.Verify {
			r.Verify[j].Tail = ""
		}
	}
	return emitGroup(group, start, stdout, stderr)
}

// checkBest reports every problem that would stop a run, before any worktree
// exists and any worker costs tokens.
func checkBest(ctx context.Context, f runFlags, profiles []string, cfg config.Config) error {
	if missing := plan.Parse(f.plan).Missing(); len(missing) > 0 {
		return fmt.Errorf("plan missing sections: %s", strings.Join(missing, ", "))
	}
	state, err := stateDir()
	if err != nil {
		return err
	}
	repo, err := storeIn(state).Open(ctx, f.repo)
	if err != nil {
		return err
	}
	cfg, err = cfg.WithRepoFile(filepath.Join(repo.Top, ".delegate.yaml"))
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range slices.Compact(slices.Sorted(slices.Values(profiles))) {
		errs = append(errs, checkProfile(cfg, name))
	}
	return errors.Join(errs...)
}

// runAll does one run per profile, at most fan.DefaultParallel at a time.
func runAll(ctx context.Context, f runFlags, profiles []string, cfg config.Config, stderr io.Writer) []result {
	results := make([]result, len(profiles))
	sem := make(chan struct{}, fan.DefaultParallel)
	var wg sync.WaitGroup
	// Every worktree first: a run that waits for its turn must not start from
	// a commit made in the meantime.
	executions := make([]*execution, len(profiles))
	for i, name := range profiles {
		if ctx.Err() != nil {
			results[i] = canceledResult(name, f.repo, f.group)
			continue
		}
		f.profile = name
		ex, failed := prepareRun(ctx, f, cfg, stderr)
		if failed != nil {
			results[i] = *failed
			if err := saveResult(results[i]); err != nil {
				fmt.Fprintf(stderr, "delegate: save result: %v\n", err)
			}
			continue
		}
		executions[i] = &ex
	}
	for i, ex := range executions {
		if ex == nil {
			continue
		}
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
			}
			// Checked here too: select picks at random when both are ready.
			if ctx.Err() != nil {
				defer ex.release()
				ex.res.Status, ex.res.Error = "error", "canceled before the worker started"
				results[i] = ex.res
				if err := saveResult(ex.res); err != nil {
					fmt.Fprintf(stderr, "delegate: save result: %v\n", err)
				}
				return
			}
			ex.start = time.Now() // the wait is not the worker's time
			ex.res.StartedAt = ex.start.UTC().Format(time.RFC3339)
			results[i] = workAndSave(ctx, *ex, stderr)
		})
	}
	wg.Wait()
	return results
}

// rankRuns sorts runs best first: finished with a change, then fewest failed
// checks, then fewest files outside the plan, then fewest changed lines.
// Equal runs keep their order.
func rankRuns(runs []result) {
	slices.SortStableFunc(runs, func(a, b result) int {
		return cmp.Or(
			cmp.Compare(outcome(a), outcome(b)),
			cmp.Compare(failedChecks(a), failedChecks(b)),
			cmp.Compare(len(a.OutOfScope), len(b.OutOfScope)),
			cmp.Compare(changedLines(a.Diffstat), changedLines(b.Diffstat)),
		)
	})
}

// outcome orders how runs ended, best first. A run that changed nothing would
// otherwise win with the smallest diff whenever the checks passed before it.
func outcome(r result) int {
	switch {
	case r.Status == "ok" && len(r.FilesChanged) > 0:
		return 0
	case r.Status == "needs_input":
		return 1
	case r.Status == "ok":
		return 2
	case r.Status == "error":
		return 4
	default: // failed, timeout
		return 3
	}
}

func failedChecks(r result) int {
	n := 0
	for _, v := range r.Verify {
		if v.Exit != 0 {
			n++
		}
	}
	return n
}

var diffLines = regexp.MustCompile(`(\d+) (?:insertion|deletion)`)

// changedLines adds up the insertions and deletions of a git shortstat line.
// A change without lines (a binary file, a rename) counts as the largest: its
// real size is unknown, so it must not win as the smallest.
func changedLines(diffstat string) int {
	total := 0
	for _, m := range diffLines.FindAllStringSubmatch(diffstat, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return math.MaxInt // more digits than an int holds
		}
		total += n
	}
	if total == 0 {
		return math.MaxInt
	}
	return total
}

// bestStatus is the status of ranked runs: ok only when the first one finished
// with a change and every check passed.
func bestStatus(ranked []result) string {
	best := ranked[0]
	switch {
	case outcome(best) == 0 && failedChecks(best) == 0:
		return "ok"
	case best.Status == "needs_input" || best.Status == "error":
		return best.Status
	default:
		return "failed"
	}
}
