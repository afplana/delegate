// Package history reads past runs from the state dir and records how their
// review went, so the choice of worker profile can rest on data.
package history

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Verdicts are the review outcomes `delegate review` accepts.
var Verdicts = []string{"accepted", "needs-fixes", "failed"}

const (
	resultFile = "result.json"
	reviewFile = "review.json"
)

// Usage is the part of a run's token usage that stats aggregate.
type Usage struct {
	InputTokens  int64    `json:"input_tokens"`
	OutputTokens int64    `json:"output_tokens"`
	CostUSD      *float64 `json:"cost_usd"`
}

// Run is one past run: what result.json said, plus its review if any.
type Run struct {
	ID      string `json:"run_id"`
	Profile string `json:"profile"`
	Repo    string `json:"repo"`
	Status  string `json:"status"`
	Usage   *Usage `json:"usage"`
	// ResumedFrom is the run this one continued after a question.
	ResumedFrom string `json:"resumed_from"`
	// Kind is "ask" for `delegate ask` results, empty for worker runs.
	Kind    string `json:"kind"`
	Verdict string `json:"-"`
	Note    string `json:"-"`
}

type review struct {
	Verdict    string `json:"verdict"`
	Note       string `json:"note,omitempty"`
	ReviewedAt string `json:"reviewed_at"`
}

// ValidRunID reports whether id can name a run dir. The id names a
// directory: anything path-like could escape the runs dir.
func ValidRunID(id string) bool {
	return id != "" && id == filepath.Base(id) && !strings.HasPrefix(id, ".")
}

// WriteReview records the verdict for run id, replacing any earlier one.
func WriteReview(runsDir, id, verdict, note string, now time.Time) error {
	if !slices.Contains(Verdicts, verdict) {
		return fmt.Errorf("unknown verdict %q (want %s)", verdict, strings.Join(Verdicts, ", "))
	}
	if !ValidRunID(id) {
		return fmt.Errorf("no run %q", id)
	}
	dir := filepath.Join(runsDir, id)
	if _, err := os.Stat(filepath.Join(dir, resultFile)); err != nil {
		return fmt.Errorf("no run %q", id)
	}
	data, err := json.Marshal(review{Verdict: verdict, Note: note, ReviewedAt: now.UTC().Format(time.RFC3339)})
	if err != nil {
		return fmt.Errorf("encode review: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, reviewFile), data, 0o600); err != nil {
		return fmt.Errorf("write review: %w", err)
	}
	return nil
}

// Load reads every run under runsDir. Run dirs without a readable
// result.json are returned in skipped, so callers can say they exist instead
// of silently leaving them out. A missing runsDir means no runs yet.
func Load(runsDir string) (runs []Run, skipped []string, err error) {
	entries, err := os.ReadDir(runsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read runs: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(runsDir, entry.Name())
		var run Run
		data, err := os.ReadFile(filepath.Join(dir, resultFile))
		if err != nil || json.Unmarshal(data, &run) != nil {
			skipped = append(skipped, entry.Name())
			continue
		}
		run.ID = entry.Name()
		var rev review
		if data, err := os.ReadFile(filepath.Join(dir, reviewFile)); err == nil && json.Unmarshal(data, &rev) == nil {
			run.Verdict, run.Note = rev.Verdict, rev.Note
		}
		runs = append(runs, run)
	}
	return runs, skipped, nil
}

// ProfileStats aggregates the runs of one profile. Medians cover the runs
// that recorded usage (WithUsage); CostUSD sums the runs that reported cost.
type ProfileStats struct {
	Profile                                      string
	Runs, OK, NeedsInput, Failed, Timeout, Error int
	Reviewed, Accepted                           int
	WithUsage                                    int
	MedianInput, MedianOutput                    int64
	CostUSD                                      float64
	Tokens                                       int64
	AcceptedWithUsage, AcceptedWithCost          int
}

// chosenChildren maps each resumed run to the one child whose chain it belongs
// to: its greatest-id child that did not error, or its greatest-id child when
// all of them errored. Ids sort by start time, so greatest is latest.
func chosenChildren(runs []Run) map[string]string {
	children := map[string][]Run{}
	for _, r := range runs {
		if r.ResumedFrom != "" {
			children[r.ResumedFrom] = append(children[r.ResumedFrom], r)
		}
	}
	chosen := make(map[string]string, len(children))
	for parent, kids := range children {
		best := kids[0]
		for _, k := range kids[1:] {
			if (k.Status == "error") != (best.Status == "error") {
				if best.Status == "error" {
					best = k
				}
			} else if k.ID > best.ID {
				best = k
			}
		}
		chosen[parent] = best.ID
	}
	return chosen
}

// collapseChains merges each chain of resumed runs into one run: the status,
// profile and id are those of its last run (the one nobody resumed), the
// verdict is the latest one given anywhere in the chain, and usage is summed.
// A child that is not its parent's chosen child (see chosenChildren) is a
// chain of its own: it never takes the parent's usage.
func collapseChains(runs []Run) []Run {
	byID := make(map[string]Run, len(runs))
	for _, r := range runs {
		byID[r.ID] = r
	}
	chosen := chosenChildren(runs)
	var out []Run
	for _, r := range runs {
		if _, ok := chosen[r.ID]; ok {
			continue
		}
		merged := r
		var sum *Usage
		add := func(u *Usage) {
			if u == nil {
				return
			}
			if sum == nil {
				sum = &Usage{}
			}
			sum.InputTokens += u.InputTokens
			sum.OutputTokens += u.OutputTokens
			if u.CostUSD != nil {
				cost := *u.CostUSD
				if sum.CostUSD != nil {
					cost += *sum.CostUSD
				}
				sum.CostUSD = &cost
			}
		}
		add(r.Usage)
		seen := map[string]bool{r.ID: true}
		for cur := r; cur.ResumedFrom != "" && !seen[cur.ResumedFrom]; {
			prev, ok := byID[cur.ResumedFrom]
			if !ok {
				break // the earlier run's logs were cleaned up
			}
			if chosen[prev.ID] != cur.ID {
				break // cur is an errored sibling's chain: not this parent's
			}
			seen[prev.ID] = true
			add(prev.Usage)
			if merged.Verdict == "" {
				merged.Verdict, merged.Note = prev.Verdict, prev.Note
			}
			cur = prev
		}
		merged.Usage = sum
		out = append(out, merged)
	}
	return out
}

// Summarize groups runs by profile, sorted by profile name. A chain of
// resumed runs counts as one run.
func Summarize(runs []Run) []ProfileStats {
	byProfile := map[string][]Run{}
	// Asks are not worker runs; a later card can report them.
	workers := slices.DeleteFunc(slices.Clone(runs), func(r Run) bool { return r.Kind == "ask" })
	for _, r := range collapseChains(workers) {
		byProfile[r.Profile] = append(byProfile[r.Profile], r)
	}
	stats := make([]ProfileStats, 0, len(byProfile))
	for _, name := range slices.Sorted(maps.Keys(byProfile)) {
		s := ProfileStats{Profile: name}
		var inputs, outputs []int64
		for _, r := range byProfile[name] {
			s.Runs++
			switch r.Status {
			case "ok":
				s.OK++
			case "needs_input":
				s.NeedsInput++
			case "failed":
				s.Failed++
			case "timeout":
				s.Timeout++
			case "error":
				s.Error++
			}
			accepted := r.Verdict == "accepted"
			if r.Verdict != "" {
				s.Reviewed++
				if accepted {
					s.Accepted++
				}
			}
			if r.Usage != nil {
				inputs = append(inputs, r.Usage.InputTokens)
				outputs = append(outputs, r.Usage.OutputTokens)
				s.Tokens += r.Usage.InputTokens + r.Usage.OutputTokens
				if accepted {
					s.AcceptedWithUsage++
				}
				if r.Usage.CostUSD != nil {
					s.CostUSD += *r.Usage.CostUSD
					if accepted {
						s.AcceptedWithCost++
					}
				}
			}
		}
		s.WithUsage = len(inputs)
		s.MedianInput, s.MedianOutput = median(inputs), median(outputs)
		stats = append(stats, s)
	}
	return stats
}

// TokensPerAccepted divides the input plus output tokens of every run with
// usage by the accepted runs among them, rounded down. ok is false when none
// of them was accepted.
func (s ProfileStats) TokensPerAccepted() (tokens int64, ok bool) {
	if s.AcceptedWithUsage == 0 {
		return 0, false
	}
	return s.Tokens / int64(s.AcceptedWithUsage), true
}

// CostPerAccepted divides the cost of every run that reported one by the
// accepted runs among them. ok is false when none of them was accepted.
func (s ProfileStats) CostPerAccepted() (costUSD float64, ok bool) {
	if s.AcceptedWithCost == 0 {
		return 0, false
	}
	return s.CostUSD / float64(s.AcceptedWithCost), true
}

// median returns the middle value, or the mean of the middle two; 0 for none.
func median(values []int64) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Sorted(slices.Values(values))
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2
}

// runIDLayout is the timestamp prefix of every run id.
const runIDLayout = "20060102-150405"

// OlderThan returns the run dirs under runsDir whose run id says they started
// before cutoff. Dirs whose name is not a run id are never returned, so a
// cleanup built on this cannot delete anything delegate did not create.
func OlderThan(runsDir string, cutoff time.Time) ([]string, error) {
	entries, err := os.ReadDir(runsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read runs: %w", err)
	}
	var old []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || len(name) < len(runIDLayout) {
			continue
		}
		started, err := time.Parse(runIDLayout, name[:len(runIDLayout)])
		if err == nil && started.Before(cutoff) {
			old = append(old, name)
		}
	}
	return old, nil
}
