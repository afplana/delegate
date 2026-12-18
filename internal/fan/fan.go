// Package fan reads and checks the manifest of `delegate fan`: one feature
// across several repos, one slice per repo.
package fan

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Parallel limits.
const (
	DefaultParallel = 3
	MaxParallel     = 8
)

var groupName = regexp.MustCompile(`^[a-z0-9-]+$`)

// ValidGroup reports whether name can name a group: it becomes part of a
// directory name, so nothing path-like is accepted.
func ValidGroup(name string) bool { return groupName.MatchString(name) }

// Manifest is the decoded manifest with every path made absolute.
type Manifest struct {
	Group    string  `yaml:"group"`
	Contract string  `yaml:"contract"`
	Parallel int     `yaml:"parallel"`
	Slices   []Slice `yaml:"slices"`
}

// Slice is one repo's share of the feature.
type Slice struct {
	Repo    string        `yaml:"repo"`
	Plan    string        `yaml:"plan"`
	Profile string        `yaml:"profile"`
	Verify  []string      `yaml:"verify"`
	Timeout time.Duration `yaml:"timeout"`
}

// Load reads the manifest at path. Relative paths resolve against the
// manifest's directory; `~/` against the home directory. Unknown keys are an
// error. Call Validate on the result.
func Load(path string) (Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("read manifest: %w", err)
	}
	var m Manifest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil && !errors.Is(err, io.EOF) {
		return Manifest{}, fmt.Errorf("%s: %w", path, err)
	}
	base := filepath.Dir(path)
	if m.Parallel == 0 {
		m.Parallel = DefaultParallel
	}
	if m.Contract != "" {
		m.Contract = resolve(base, m.Contract)
	}
	for i := range m.Slices {
		m.Slices[i].Repo = resolve(base, m.Slices[i].Repo)
		m.Slices[i].Plan = resolve(base, m.Slices[i].Plan)
	}
	return m, nil
}

// resolve makes p absolute: `~/x` from the home directory, a relative path
// from base. An empty p stays empty so Validate can report it.
func resolve(base, p string) string {
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// Validate returns every problem found, joined, or nil.
func (m Manifest) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if m.Group == "" {
		add("group is required")
	} else if !ValidGroup(m.Group) {
		add("group %q: use only a-z, 0-9 and -", m.Group)
	}
	if m.Parallel < 1 || m.Parallel > MaxParallel {
		add("parallel %d: must be 1..%d", m.Parallel, MaxParallel)
	}
	if m.Contract != "" {
		if err := isFile(m.Contract); err != nil {
			add("contract: %v", err)
		}
	}
	if len(m.Slices) == 0 {
		add("no slices")
	}
	seen := map[string]int{}
	for i, s := range m.Slices {
		n := i + 1
		if s.Repo == "" {
			add("slice %d: repo is required", n)
		} else {
			key := s.Repo
			if real, err := filepath.EvalSymlinks(key); err == nil {
				key = real
			}
			if first, dup := seen[key]; dup {
				add("slice %d: repo %s is already slice %d", n, s.Repo, first)
			} else {
				seen[key] = n
			}
		}
		if s.Plan == "" {
			add("slice %d: plan is required", n)
		} else if err := isFile(s.Plan); err != nil {
			add("slice %d: plan: %v", n, err)
		}
		if s.Timeout < 0 {
			add("slice %d: timeout must not be negative", n)
		}
	}
	return errors.Join(errs...)
}

func isFile(p string) error {
	info, err := os.Stat(p)
	if err != nil {
		return fmt.Errorf("%s: not found", p)
	}
	if info.IsDir() {
		return fmt.Errorf("%s: is a directory", p)
	}
	return nil
}
