package acp

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Policy is the shell command patterns an ACP worker may and may not run.
// A pattern's `*` matches any run of characters; the rest is literal and the
// whole command must match. Deny wins over Allow.
type Policy struct {
	Allow, Deny []string
	// ReadOnly refuses every edit, delete and move (used by `delegate ask`).
	ReadOnly bool
}

// ReadOnlyAllow is the shell commands an ask may run: they only read.
// `find` is left out on purpose: -exec and -delete change state.
// `git grep` and `rg` are left out too: their flags run programs, and the
// agent's own read/search tools cover searching.
var ReadOnlyAllow = []string{"git status*", "git diff*", "git log*", "git show*", "ls*", "cat *", "head *", "tail *", "wc *", "grep *"}

// ReadOnlyDeny are flags of the allowed commands that write files or run
// programs, so an ask cannot change anything through them.
var ReadOnlyDeny = []string{
	"*--output*",              // git diff/log --output=FILE writes a file
	"*--pre*",                 // rg --pre=PROGRAM runs a program per file
	"* -O*",                   // git grep -O PAGER runs a pager program
	"*--open-files-in-pager*", // git grep --open-files-in-pager runs a pager program
	"*--ext-diff*",            // git diff --ext-diff runs an external diff program
}

// Request is what the agent asks permission for.
type Request struct {
	Kind, Title, Command string
	Paths                []string
}

// Denial is one refused request, listed in the run result.
type Denial struct {
	Tool   string `json:"tool"`
	Input  string `json:"input"`
	Reason string `json:"reason"`
}

// compoundMarkers make a command more than the one program a pattern names.
var compoundMarkers = []string{";", "&", "|", "`", "$(", "<", ">", "\n"}

// Decide answers one permission request from p. workdir is the directory
// edits must stay inside.
func Decide(p Policy, workdir string, r Request) (allow bool, reason string) {
	switch r.Kind {
	case "read", "search", "think":
		return true, ""
	case "edit", "delete", "move":
		if p.ReadOnly {
			return false, "read-only: ask does not change files"
		}
		if len(r.Paths) == 0 {
			return false, "writes outside the workdir (the request names no path)"
		}
		for _, path := range r.Paths {
			rel, why := relInside(workdir, path)
			if why != "" {
				return false, why + ": " + path
			}
			// EqualFold: macOS and Windows file systems ignore case by default,
			// so .GIT/hooks is .git/hooks there.
			if slices.ContainsFunc(strings.Split(rel, string(filepath.Separator)), func(c string) bool { return strings.EqualFold(c, ".git") }) {
				return false, "writes to git metadata: " + path
			}
		}
		return true, ""
	case "execute":
		cmd := strings.TrimSpace(r.Command)
		if cmd == "" {
			return false, "empty command"
		}
		for _, m := range compoundMarkers {
			if strings.Contains(cmd, m) {
				return false, "compound or redirected command"
			}
		}
		for _, pat := range p.Deny {
			if matchPattern(pat, cmd) {
				return false, "matches deny pattern " + pat
			}
		}
		for _, pat := range p.Allow {
			if matchPattern(pat, cmd) {
				return true, ""
			}
		}
		return false, "no allow pattern matches"
	}
	return false, "tool kind " + kindName(r.Kind) + " is not allowed"
}

func kindName(k string) string {
	if k == "" {
		return "(none)"
	}
	return k
}

// matchPattern reports whether cmd matches pattern, where `*` matches any run
// of characters and everything else is literal.
func matchPattern(pattern, cmd string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == cmd
	}
	if !strings.HasPrefix(cmd, parts[0]) {
		return false
	}
	cmd = cmd[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(cmd, mid)
		if i < 0 {
			return false
		}
		cmd = cmd[i+len(mid):]
	}
	return strings.HasSuffix(cmd, last)
}

const (
	whyOutside    = "writes outside the workdir"
	whyUnresolved = "writes through a symlink that does not resolve"
)

// relInside returns path relative to workdir ("." for workdir itself),
// resolving symlinks on both sides, or why the write must be denied.
func relInside(workdir, path string) (rel, why string) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(workdir, path)
	}
	base, ok := resolveExisting(workdir)
	if !ok {
		return "", whyUnresolved
	}
	target, ok := resolveExisting(path)
	if !ok {
		return "", whyUnresolved
	}
	rel, err := filepath.Rel(base, target)
	if err != nil || filepath.IsAbs(rel) {
		return "", whyOutside
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", whyOutside
	}
	return rel, ""
}

// resolveExisting resolves symlinks of the longest existing ancestor of p and
// appends the rest, since the file itself may not exist yet. It fails when a
// component exists but does not resolve (a symlink to a missing target, a
// loop, an unreadable directory): a write would follow that link to a place
// the check cannot see.
func resolveExisting(p string) (string, bool) {
	p = filepath.Clean(p)
	var rest []string
	for cur := p; ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for _, name := range slices.Backward(rest) {
				resolved = filepath.Join(resolved, name)
			}
			return resolved, true
		}
		if _, err := os.Lstat(cur); !errors.Is(err, fs.ErrNotExist) {
			return "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p, true
		}
		rest = append(rest, filepath.Base(cur))
		cur = parent
	}
}

// requestFrom reads the permission request out of session/request_permission
// params.
func requestFrom(params json.RawMessage) Request {
	var p struct {
		ToolCall struct {
			Kind     string `json:"kind"`
			Title    string `json:"title"`
			RawInput struct {
				Command      string `json:"command"`
				FilePath     string `json:"file_path"`
				Path         string `json:"path"`
				NotebookPath string `json:"notebook_path"`
			} `json:"rawInput"`
			Locations []struct {
				Path string `json:"path"`
			} `json:"locations"`
		} `json:"toolCall"`
	}
	_ = json.Unmarshal(params, &p)
	tc := p.ToolCall
	r := Request{Kind: tc.Kind, Title: tc.Title, Command: tc.RawInput.Command}
	add := func(path string) {
		if path != "" && !slices.Contains(r.Paths, path) {
			r.Paths = append(r.Paths, path)
		}
	}
	for _, l := range tc.Locations {
		add(l.Path)
	}
	add(tc.RawInput.FilePath)
	add(tc.RawInput.Path)
	add(tc.RawInput.NotebookPath)
	return r
}
