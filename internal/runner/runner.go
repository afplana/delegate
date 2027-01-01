// Package runner executes one task with one agent CLI profile.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/afplana/delegate/internal/acp"
)

// waitDelay is how long Run waits for output pipes after the worker is killed.
const waitDelay = 2 * time.Second

// PromptVia values: how the prompt reaches the worker.
const (
	// PromptArg replaces "{prompt}" in Args. It is the zero value.
	PromptArg = ""
	// PromptStdin writes the prompt to the worker's stdin. No argv size limit
	// applies, and the prompt does not show up in `ps`.
	PromptStdin = "stdin"
)

// Transport values: how delegate talks to the worker.
const (
	// TransportExec runs the CLI once and parses its stdout. It is the zero value.
	TransportExec = ""
	// TransportACP speaks the Agent Client Protocol over the agent's stdio.
	TransportACP = "acp"
)

// Profile describes how to invoke one agent CLI.
type Profile struct {
	Name    string
	Command string
	// Args may contain the placeholder "{prompt}", replaced by Task.Prompt.
	Args []string
	// PromptVia is PromptArg or PromptStdin.
	PromptVia string
	// Timeout stops the command after this long. Zero means no limit.
	Timeout time.Duration
	// Parse reads the reply and usage out of stdout. Nil means stdout is
	// the plain-text reply and usage is unknown.
	Parse ParseFunc
	// Agy is set for the Antigravity CLI with JSON output, which can need
	// several turns for one answer. Parse is not used then.
	Agy bool
	// Transport is TransportExec or TransportACP.
	Transport string
	// ACPMeta is sent as _meta in the ACP session/new request.
	ACPMeta map[string]any
	// ACPMode is requested with session/set_mode after session/new.
	ACPMode string
}

// Task is the work handed to the worker.
type Task struct {
	Prompt string
	// Dir is the working directory the command runs in.
	Dir string
	// Env holds extra "KEY=value" variables, added to the parent environment.
	Env []string
	// Policy answers an ACP worker's permission requests.
	Policy acp.Policy
	// OnEvent gets ACP progress events; the exec path ignores it.
	OnEvent func(acp.Event)
	// ResumeSessionID continues that ACP session instead of starting one;
	// the exec path ignores it.
	ResumeSessionID string
}

// Result is what happened when the task ran.
type Result struct {
	ExitCode int
	// Output is the command's stdout, or the reply when Usage is set.
	Output string
	// Log is the raw stdout when Output is not.
	Log string
	// Stderr is the command's stderr, kept separate so it never pollutes Output.
	Stderr string
	// TimedOut is true when the command was stopped by Profile.Timeout.
	TimedOut bool
	// StopReason is the ACP stop reason; empty for exec profiles.
	StopReason string
	// Incomplete says why an agent that ran did not finish its task, when its
	// exit code doesn't show that. Empty otherwise.
	Incomplete string
	// Usage is set when Run has read it from the agent (ACP, Agy).
	Usage *Usage
	// Transcript is the ACP message log, one JSON line per message.
	Transcript string
	// Denied lists the permission requests that were refused (ACP, Agy).
	Denied []acp.Denial
	// SessionID is the ACP session the prompt ran in; empty for exec profiles.
	SessionID string
}

// Run executes task with profile and reports the result.
func Run(ctx context.Context, profile Profile, task Task) (Result, error) {
	if profile.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, profile.Timeout)
		defer cancel()
	}

	if profile.Transport == TransportACP {
		return runACP(ctx, profile, task)
	}
	if profile.Agy {
		return runAgy(ctx, profile, task)
	}
	return runExec(ctx, profile, task)
}

// runExec runs the worker's command once. ctx already carries the profile timeout.
func runExec(ctx context.Context, profile Profile, task Task) (Result, error) {
	args := make([]string, 0, len(profile.Args))
	for _, arg := range profile.Args {
		args = append(args, strings.ReplaceAll(arg, "{prompt}", task.Prompt))
	}

	cmd := exec.CommandContext(ctx, profile.Command, args...) //nolint:gosec // G204: command comes from the user's own config
	cmd.Dir = task.Dir
	// A nil Stdin reads from /dev/null, so an arg profile never blocks on it.
	if profile.PromptVia == PromptStdin {
		cmd.Stdin = strings.NewReader(task.Prompt)
	}
	if len(task.Env) > 0 {
		cmd.Env = append(os.Environ(), task.Env...)
	}
	// Run the worker in its own process group and kill the whole group on
	// timeout or cancel: agent CLIs spawn children that would otherwise keep
	// running and keep stdout open. WaitDelay caps the wait for those pipes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	output := stdout.String()
	errOutput := stderr.String()

	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return Result{ExitCode: -1, Output: output, TimedOut: true, Stderr: errOutput}, nil
	}

	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return Result{ExitCode: exitErr.ExitCode(), Output: output, Stderr: errOutput}, nil
	}

	if err != nil {
		return Result{}, fmt.Errorf("run %s: %w", profile.Command, err)
	}

	return Result{ExitCode: 0, Output: output, Stderr: errOutput}, nil
}

// runACP runs the worker over ACP. ctx already carries the profile timeout.
func runACP(ctx context.Context, profile Profile, task Task) (Result, error) {
	var transcript bytes.Buffer
	out, err := acp.Run(ctx, acp.Options{
		Command:         profile.Command,
		Args:            profile.Args,
		Dir:             task.Dir,
		Env:             task.Env,
		Prompt:          task.Prompt,
		Meta:            profile.ACPMeta,
		Transcript:      &transcript,
		Mode:            profile.ACPMode,
		Policy:          task.Policy,
		OnEvent:         task.OnEvent,
		ResumeSessionID: task.ResumeSessionID,
	})
	res := Result{Output: out.Text, Stderr: out.Stderr, StopReason: out.StopReason, Transcript: transcript.String(), Denied: out.Denied, SessionID: out.SessionID}
	if u := out.Usage; u != nil {
		res.Usage = &Usage{
			InputTokens:      u.InputTokens,
			OutputTokens:     u.OutputTokens,
			CacheReadTokens:  u.CacheReadTokens,
			CacheWriteTokens: u.CacheWriteTokens,
			CostUSD:          u.CostUSD,
		}
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			res.ExitCode = -1
			res.TimedOut = true
			return res, nil
		}
		return res, fmt.Errorf("run %s over acp: %w", profile.Command, err)
	}
	return res, nil
}
