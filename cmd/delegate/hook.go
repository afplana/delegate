package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/afplana/delegate/internal/config"
)

// defaultMaxLines is where a question to a cheap model starts to pay off
// clearly; see "Large-read hook" in docs/design.md.
const defaultMaxLines = 350

// hookFailed is the exit code for every mistake. Claude Code blocks the call on
// 2, the usual code for bad usage, and carries on with any other.
const hookFailed = 1

// runHook implements `delegate hook read`, a Claude Code PreToolUse hook that
// refuses to load a large file whole and names the `delegate ask --facts`
// command to use instead. No output means it has no objection.
func runHook(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, cfg config.Config) int {
	if len(args) < 1 || args[0] != "read" {
		fmt.Fprintln(stderr, "usage: delegate hook read [--profile p] [--max-lines N] (run by Claude Code, with the tool call on stdin)")
		return hookFailed
	}
	fs := flag.NewFlagSet("hook read", flag.ContinueOnError)
	fs.SetOutput(stderr)
	profile := fs.String("profile", "claude-haiku", "profile to suggest for questions about the file")
	maxLines := fs.Int("max-lines", defaultMaxLines, "longest file that may be read whole")
	if err := fs.Parse(args[1:]); err != nil {
		return hookFailed
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "delegate hook read: %v; the read is not blocked\n", err)
		return hookFailed
	}
	if fs.NArg() > 0 {
		return fail(fmt.Errorf("unexpected argument %s", fs.Arg(0)))
	}
	if *maxLines < 1 {
		return fail(errors.New("--max-lines must be at least 1"))
	}
	// A worker can't start another delegate, so it has to read files itself.
	if os.Getenv(runIDEnv) != "" {
		return 0
	}
	p, err := config.Lookup(cfg.Profiles, *profile)
	if err != nil {
		return fail(err)
	}
	var call readCall
	if err := json.NewDecoder(stdin).Decode(&call); err != nil {
		return fail(fmt.Errorf("parse hook input: %w", err))
	}
	if !call.isFullRead() {
		return 0
	}
	if _, err := findCommand(cfg, p, false); err != nil {
		return 0 // nobody to ask
	}
	top, rel, ok := largeCommittedFile(ctx, call.path(), *maxLines)
	if !ok {
		return 0
	}

	reason := fmt.Sprintf(`%s has more than %d lines, so reading all of it would fill your context. To learn something from it, ask a cheaper model:
delegate ask --facts --profile %s --repo %s --message %s
If you need the text itself (to edit it, to debug, or because it holds instructions), call Read again with offset and limit.`,
		rel, *maxLines, shellQuote(p.Name), shellQuote(top), shellQuote("In "+rel+": <your question>"))
	err = json.NewEncoder(stdout).Encode(map[string]any{
		"hookSpecificOutput": map[string]string{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       "deny",
			"permissionDecisionReason": reason,
		},
	})
	if err != nil {
		return fail(err)
	}
	return 0
}

// readCall is what the hook uses of a PreToolUse event.
type readCall struct {
	ToolName  string `json:"tool_name"`
	Cwd       string `json:"cwd"`
	ToolInput struct {
		FilePath string `json:"file_path"`
		Offset   any    `json:"offset"`
		Limit    any    `json:"limit"`
	} `json:"tool_input"`
}

func (c readCall) isFullRead() bool {
	return c.ToolName == "Read" && c.ToolInput.FilePath != "" && c.ToolInput.Offset == nil && c.ToolInput.Limit == nil
}

func (c readCall) path() string {
	if filepath.IsAbs(c.ToolInput.FilePath) {
		return c.ToolInput.FilePath
	}
	return filepath.Join(c.Cwd, c.ToolInput.FilePath)
}

// largeCommittedFile reports whether path is a text file with more than
// maxLines lines that `delegate ask` would see exactly as it is on disk, and
// returns its repo and its path in there. Anything else, a file with
// uncommitted changes included, is for the caller to read directly. So is
// every file that can't be checked.
func largeCommittedFile(ctx context.Context, path string, maxLines int) (top, rel string, ok bool) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", false
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".pdf", ".ipynb": // Read renders these; their lines mean nothing
		return "", "", false
	}
	if !hasMoreLines(path, maxLines) {
		return "", "", false
	}
	state, err := stateDir()
	if err != nil {
		return "", "", false
	}
	repo, err := storeIn(state).Open(ctx, filepath.Dir(path))
	if err != nil {
		return "", "", false
	}
	rel, err = filepath.Rel(repo.Top, path)
	if err != nil || !repo.IsCommitted(ctx, rel) {
		return "", "", false
	}
	return repo.Top, rel, true
}

// hasMoreLines reports whether path is a text file with more than limit lines.
func hasMoreLines(path string, limit int) bool {
	// Before opening: that would wait forever on a named pipe.
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path) //nolint:gosec // G304: the file Claude is about to read
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 64*1024)
	newlines := 0
	for {
		n, err := f.Read(buf)
		chunk := buf[:n]
		if bytes.IndexByte(chunk, 0) >= 0 {
			return false // binary
		}
		count := bytes.Count(chunk, []byte{'\n'})
		// More text after the last allowed newline is one more line.
		if newlines+count > limit || (newlines+count == limit && n > 0 && !bytes.HasSuffix(chunk, []byte{'\n'})) {
			return true
		}
		newlines += count
		if err != nil {
			return false
		}
	}
}

// shellQuote makes s one argument of a POSIX shell command.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
