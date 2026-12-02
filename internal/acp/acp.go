// Package acp is a minimal Agent Client Protocol client: it starts an agent
// CLI, speaks JSON-RPC 2.0 over its stdin/stdout, sends one prompt and
// collects the reply. It must not import internal/runner.
package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// cancelGrace is how long Run waits for the prompt response after sending
// session/cancel before it kills the agent.
const cancelGrace = 2 * time.Second

// maxLineBytes is the longest stdout line the reader accepts; a longer one
// ends the read like EOF.
const maxLineBytes = 16 << 20

// stderrTailBytes is how much of the agent's stderr an error message quotes.
const stderrTailBytes = 2000

// Options describes one ACP run.
type Options struct {
	Command string
	Args    []string
	// Dir is the working directory of the agent and the session cwd.
	Dir string
	// Env holds extra "KEY=value" variables, added to the parent environment.
	Env    []string
	Prompt string
	// ResumeSessionID, when set, continues that agent session instead of
	// creating one (session/resume, else session/load). A failure to resume
	// matches ErrResumeFailed and happens before any prompt is sent.
	ResumeSessionID string
	// Meta is sent as _meta in session/new when non-empty.
	Meta map[string]any
	// Transcript receives every message in both directions, one JSON line each.
	Transcript io.Writer
	// Mode, when set, is the session mode requested with session/set_mode
	// after session/new (the agent only asks permission in some modes).
	Mode string
	// Policy answers the agent's permission requests; Dir is the workdir
	// edits must stay inside.
	Policy Policy
	// OnEvent, when set, gets one Event per progress milestone. It is called
	// from the reader goroutine and from permission answers, possibly
	// concurrently, and must never block.
	OnEvent func(Event)
}

// Usage is what the prompt consumed, with the same meaning as runner.Usage.
type Usage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	// CostUSD is nil when the agent reported no USD cost.
	CostUSD *float64
}

// Outcome is what the agent produced. Run fills it even when it also returns
// an error, with whatever was collected before the failure.
type Outcome struct {
	Text       string
	StopReason string
	Usage      *Usage
	Stderr     string
	// Denied lists every permission request the policy refused.
	Denied []Denial
	// SessionID is the session the prompt ran in; empty when none was made.
	SessionID string
}

// ErrResumeFailed marks a session that could not be resumed. No prompt was
// sent, so the caller can start again with a new session.
var ErrResumeFailed = errors.New("could not resume the agent session")

// rpcError is a JSON-RPC error object.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// message is any JSON-RPC message; which fields are set tells the kind.
type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type response struct {
	result json.RawMessage
	err    *rpcError
}

var errAgentExited = errors.New("the agent exited before answering")

type client struct {
	stdin io.WriteCloser

	writeMu sync.Mutex // serializes writes to the agent

	handlers sync.WaitGroup // in-flight agent-to-client request answers

	logMu      sync.Mutex // serializes transcript lines from reader and writers
	transcript io.Writer

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan response
	text    strings.Builder
	cost    *float64
	closed  bool // reader finished; no more responses will arrive
	denied  []Denial
	opts    Options
	auth    LoginStatus
	events  *tracker // nil when opts.OnEvent is nil
	// replaying is true while session/load runs: the agent replays the
	// history as session/update notifications, which are not new output.
	replaying bool

	done chan struct{} // closed when the reader goroutine ends
}

// LoginStatus is what the agent reported about its login. It never holds the
// account's email.
type LoginStatus struct {
	// State is the last auth/status_update state: "authenticated",
	// "unauthenticated", or "" when the agent reported none.
	State string
	// Label names the active account (else the first), "" if none.
	Label string
}

// Run starts the agent, plays initialize, session/new and session/prompt, and
// returns the reply. The agent runs in its own process group, killed before
// Run returns.
func Run(ctx context.Context, opts Options) (Outcome, error) {
	return runAgent(opts, func(c *client) (Outcome, error) { return c.drive(ctx, opts) })
}

// Login starts the agent, plays initialize and session/new only (never a
// prompt) and returns the login status the agent reported meanwhile. Prompt,
// Mode and Policy are ignored.
func Login(ctx context.Context, opts Options) (LoginStatus, error) {
	var status LoginStatus
	_, err := runAgent(opts, func(c *client) (Outcome, error) {
		if _, err := c.start(ctx, opts); err != nil {
			return c.partial(), err
		}
		status = c.loginStatus()
		return Outcome{}, nil
	})
	return status, err
}

// runAgent starts the agent, hands the client to play, then always reaps the
// process group.
func runAgent(opts Options, play func(c *client) (Outcome, error)) (Outcome, error) {
	cmd := exec.Command(opts.Command, opts.Args...) //nolint:gosec // G204: command comes from the user's own config
	cmd.Dir = opts.Dir
	if len(opts.Env) > 0 {
		cmd.Env = append(os.Environ(), opts.Env...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = cancelGrace
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return Outcome{}, fmt.Errorf("start %s: %w", opts.Command, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Outcome{}, fmt.Errorf("start %s: %w", opts.Command, err)
	}
	if err := cmd.Start(); err != nil {
		return Outcome{}, fmt.Errorf("start %s: %w", opts.Command, err)
	}

	c := &client{
		stdin:      stdin,
		transcript: opts.Transcript,
		pending:    map[int64]chan response{},
		opts:       opts,
		done:       make(chan struct{}),
	}
	if opts.OnEvent != nil {
		c.events = newTracker(opts.Dir)
	}
	go c.read(stdout)

	out, runErr := play(c)
	out.Denied = c.deniedCopy()

	// Always reap: kill the group (the agent's children too), then wait.
	_ = stdin.Close()
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Wait()
	<-c.done
	out.Stderr = stderr.String()
	if errors.Is(runErr, errAgentExited) {
		runErr = fmt.Errorf("%w; stderr tail: %s", runErr, tail(out.Stderr))
	}
	return out, runErr
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > stderrTailBytes {
		s = "..." + s[len(s)-stderrTailBytes:]
	}
	if s == "" {
		return "(empty)"
	}
	return s
}

func (c *client) deniedCopy() []Denial {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.denied)
}

// partial is what was collected so far, for error returns.
func (c *client) partial() Outcome {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Outcome{Text: c.text.String()}
}

// finish adds the collected text and the last USD cost to out.
func (c *client) finish(out Outcome, usage *Usage) Outcome {
	c.mu.Lock()
	defer c.mu.Unlock()
	out.Text = c.text.String()
	if c.cost != nil {
		if usage == nil {
			usage = &Usage{}
		}
		usage.CostUSD = c.cost
	}
	out.Usage = usage
	return out
}

func (c *client) loginStatus() LoginStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.auth
}

type sessionInfo struct {
	SessionID string `json:"sessionId"`
	Modes     *struct {
		AvailableModes []struct {
			ID string `json:"id"`
		} `json:"availableModes"`
	} `json:"modes"`
}

// start plays initialize and then session/new, or the resume of
// opts.ResumeSessionID, and returns the session.
func (c *client) start(ctx context.Context, opts Options) (sessionInfo, error) {
	initResult, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
	})
	if err != nil {
		return sessionInfo{}, err
	}

	params := map[string]any{"cwd": opts.Dir, "mcpServers": []any{}}
	if len(opts.Meta) > 0 {
		params["_meta"] = opts.Meta
	}
	if opts.ResumeSessionID != "" {
		return c.resume(ctx, opts.ResumeSessionID, initResult, params)
	}
	raw, err := c.call(ctx, "session/new", params)
	if err != nil {
		return sessionInfo{}, err
	}
	var session sessionInfo
	if err := json.Unmarshal(raw, &session); err != nil || session.SessionID == "" {
		return sessionInfo{}, fmt.Errorf("acp session/new: no sessionId in response %s", raw)
	}
	return session, nil
}

// resume continues an earlier session. It prefers session/resume, which does
// not replay history, over session/load, whose replayed updates are dropped.
// Every failure to resume matches ErrResumeFailed.
func (c *client) resume(ctx context.Context, id string, initResult json.RawMessage, params map[string]any) (sessionInfo, error) {
	var caps struct {
		AgentCapabilities struct {
			LoadSession         bool                       `json:"loadSession"`
			SessionCapabilities map[string]json.RawMessage `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	_ = json.Unmarshal(initResult, &caps)
	_, canResume := caps.AgentCapabilities.SessionCapabilities["resume"]
	method := "session/resume"
	switch {
	case canResume:
	case caps.AgentCapabilities.LoadSession:
		method = "session/load"
	default:
		return sessionInfo{}, fmt.Errorf("%w: the agent supports neither session/resume nor session/load", ErrResumeFailed)
	}
	params["sessionId"] = id

	if method == "session/load" {
		c.setReplaying(true)
		defer c.setReplaying(false)
	}
	raw, err := c.call(ctx, method, params)
	if err != nil {
		if _, isRPC := errors.AsType[rpcCallError](err); isRPC {
			return sessionInfo{}, fmt.Errorf("%w: %w", ErrResumeFailed, err)
		}
		return sessionInfo{}, err
	}
	var session sessionInfo
	if err := json.Unmarshal(raw, &session); err != nil || session.SessionID == "" {
		return sessionInfo{}, fmt.Errorf("%w: acp %s: no sessionId in response %s", ErrResumeFailed, method, raw)
	}
	return session, nil
}

func (c *client) setReplaying(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.replaying = v
}

// drive plays the protocol. It does not reap the process.
func (c *client) drive(ctx context.Context, opts Options) (Outcome, error) {
	session, err := c.start(ctx, opts)
	if err != nil {
		return c.partial(), err
	}
	out, err := c.prompt(ctx, opts, session)
	out.SessionID = session.SessionID
	return out, err
}

// prompt sets the mode and sends the prompt in session.
func (c *client) prompt(ctx context.Context, opts Options, session sessionInfo) (Outcome, error) {
	if opts.Mode != "" {
		var ids []string
		if session.Modes != nil {
			for _, m := range session.Modes.AvailableModes {
				ids = append(ids, m.ID)
			}
		}
		if len(ids) > 0 && !slices.Contains(ids, opts.Mode) {
			return c.partial(), fmt.Errorf("acp session/set_mode: the agent has no mode %q (available: %s); fix acp_mode in the profile", opts.Mode, strings.Join(ids, ", "))
		}
		if _, err := c.call(ctx, "session/set_mode", map[string]any{"sessionId": session.SessionID, "modeId": opts.Mode}); err != nil {
			return c.partial(), err
		}
	}

	id, ch, err := c.send("session/prompt", map[string]any{
		"sessionId": session.SessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": opts.Prompt}},
	})
	if err != nil {
		return c.partial(), err
	}

	var resp response
	var ok bool
	select {
	case resp, ok = <-ch:
	case <-ctx.Done():
		_ = c.notify("session/cancel", map[string]any{"sessionId": session.SessionID})
		timer := time.NewTimer(cancelGrace)
		defer timer.Stop()
		select {
		case <-ch:
		case <-timer.C:
		}
		c.forget(id)
		return c.finish(Outcome{}, nil), fmt.Errorf("acp session/prompt: %w", ctx.Err())
	}
	if !ok {
		return c.partial(), errAgentExited
	}
	if resp.err != nil {
		return c.partial(), rpcFailure("session/prompt", resp.err)
	}
	var result struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			InputTokens      int64 `json:"inputTokens"`
			OutputTokens     int64 `json:"outputTokens"`
			CachedReadTokens int64 `json:"cachedReadTokens"`
			CachedWriteToken int64 `json:"cachedWriteTokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(resp.result, &result); err != nil {
		return c.partial(), fmt.Errorf("acp session/prompt: bad response %s: %w", resp.result, err)
	}
	var usage *Usage
	if u := result.Usage; u != nil {
		usage = &Usage{
			InputTokens:      u.InputTokens,
			OutputTokens:     u.OutputTokens,
			CacheReadTokens:  u.CachedReadTokens,
			CacheWriteTokens: u.CachedWriteToken,
		}
	}
	return c.finish(Outcome{StopReason: result.StopReason}, usage), nil
}

func rpcFailure(method string, e *rpcError) error {
	msg := fmt.Sprintf("acp %s: error %d: %s", method, e.Code, e.Message)
	if e.Code == -32000 && strings.Contains(strings.ToLower(e.Message), "auth") {
		msg += "; log the agent CLI in (e.g. claude auth login)"
	}
	return rpcCallError{msg}
}

// rpcCallError is a JSON-RPC error response, as opposed to a transport
// failure such as the agent exiting.
type rpcCallError struct{ msg string }

func (e rpcCallError) Error() string { return e.msg }

// call sends a request and waits for its response or for ctx.
func (c *client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id, ch, err := c.send(method, params)
	if err != nil {
		return nil, err
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, errAgentExited
		}
		if resp.err != nil {
			return nil, rpcFailure(method, resp.err)
		}
		return resp.result, nil
	case <-ctx.Done():
		c.forget(id)
		return nil, fmt.Errorf("acp %s: %w", method, ctx.Err())
	}
}

func (c *client) forget(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, id)
}

// send writes a request and registers its pending response channel. The
// channel is closed without a value if the agent's stdout ends first.
func (c *client) send(method string, params any) (int64, chan response, error) {
	ch := make(chan response, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, nil, errAgentExited
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()

	err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		c.forget(id)
		return 0, nil, fmt.Errorf("acp %s: write to agent: %v: %w", method, err, errAgentExited)
	}
	return id, ch, nil
}

func (c *client) notify(method string, params any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *client) reply(id json.RawMessage, result any, rerr *rpcError) {
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if rerr != nil {
		msg["error"] = rerr
	} else {
		msg["result"] = result
	}
	_ = c.write(msg)
}

// write sends one message and logs it; writes are serialized.
func (c *client) write(msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.log("out", data)
	_, err = c.stdin.Write(append(data, '\n'))
	return err
}

// log appends one transcript line.
func (c *client) log(dir string, raw []byte) {
	if c.transcript == nil {
		return
	}
	line, err := json.Marshal(struct {
		Dir string          `json:"dir"`
		Msg json.RawMessage `json:"msg"`
	}{dir, raw})
	if err != nil {
		return
	}
	c.logMu.Lock()
	defer c.logMu.Unlock()
	_, _ = c.transcript.Write(append(line, '\n'))
}

// logRaw appends a transcript line for agent output that is not JSON.
func (c *client) logRaw(line string) {
	if c.transcript == nil {
		return
	}
	data, err := json.Marshal(struct {
		Dir string `json:"dir"`
		Raw string `json:"raw"`
	}{"in", line})
	if err != nil {
		return
	}
	c.logMu.Lock()
	defer c.logMu.Unlock()
	_, _ = c.transcript.Write(append(data, '\n'))
}

// read decodes the agent's stdout until it ends.
func (c *client) read(r io.Reader) {
	defer close(c.done)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		raw := json.RawMessage(bytes.Clone(line))
		if !json.Valid(raw) {
			c.logRaw(string(line))
			continue
		}
		c.log("in", raw)
		var m message
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		switch {
		case m.Method != "" && len(m.ID) > 0:
			// Own goroutine: answering writes to the agent, which must
			// never stall the reader.
			c.handlers.Go(func() { c.handleRequest(m) })
		case m.Method != "":
			c.handleNotification(m)
		case len(m.ID) > 0:
			c.deliver(m)
		}
	}
	// Run kills the agent before waiting on done, so blocked answers fail fast.
	c.handlers.Wait()
	c.mu.Lock()
	c.closed = true
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
}

func (c *client) deliver(m message) {
	var id int64
	if err := json.Unmarshal(m.ID, &id); err != nil {
		return
	}
	c.mu.Lock()
	ch, ok := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ok {
		ch <- response{result: m.Result, err: m.Error}
	}
}

// handleRequest answers an agent-to-client request. Only permission requests
// are supported; Decide applies the policy.
func (c *client) handleRequest(m message) {
	if m.Method != "session/request_permission" {
		c.reply(m.ID, nil, &rpcError{Code: -32601, Message: "method not found"})
		return
	}
	var p struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(m.Params, &p)
	pick := func(kinds ...string) (string, bool) {
		for _, kind := range kinds {
			for _, o := range p.Options {
				if o.Kind == kind {
					return o.OptionID, true
				}
			}
		}
		return "", false
	}
	answer := func(kinds ...string) {
		if id, ok := pick(kinds...); ok {
			c.reply(m.ID, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": id}}, nil)
			return
		}
		c.reply(m.ID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, nil)
	}

	r := requestFrom(m.Params)
	allow, reason := Decide(c.opts.Policy, c.opts.Dir, r)
	if allow {
		answer("allow_once", "allow_always")
		return
	}
	d := Denial{Tool: r.Title, Input: r.Command, Reason: reason}
	if d.Tool == "" {
		d.Tool = r.Kind
	}
	if d.Input == "" {
		d.Input = strings.Join(r.Paths, ", ")
	}
	c.mu.Lock()
	c.denied = append(c.denied, d)
	c.mu.Unlock()
	if c.opts.OnEvent != nil {
		c.opts.OnEvent(Event{Event: EventPermissionDenied, Kind: r.Kind, Reason: d.Reason})
	}
	answer("reject_once", "reject_always")
}

// recordAuth keeps the state and the active account's label of an
// auth/status_update; the last one wins. The email is never read.
func (c *client) recordAuth(params json.RawMessage) {
	var p struct {
		State    string `json:"state"`
		Accounts []struct {
			Label  string `json:"label"`
			Active bool   `json:"active"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	var label string
	if len(p.Accounts) > 0 {
		label = p.Accounts[0].Label
	}
	for _, a := range p.Accounts {
		if a.Active {
			label = a.Label
			break
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.auth = LoginStatus{State: p.State, Label: label}
}

func (c *client) handleNotification(m message) {
	if m.Method == "auth/status_update" {
		c.recordAuth(m.Params)
		return
	}
	if m.Method != "session/update" {
		return // logged in the transcript, otherwise ignored
	}
	c.mu.Lock()
	replaying := c.replaying
	c.mu.Unlock()
	if replaying {
		return // session/load replays old history; none of it is new output
	}
	// The tracker reads the raw update on its own: a real tool_call carries
	// content as an array, which the typed struct below cannot decode.
	if c.events != nil {
		var raw struct {
			Update json.RawMessage `json:"update"`
		}
		if json.Unmarshal(m.Params, &raw) == nil {
			c.mu.Lock()
			events := c.events.update(raw.Update)
			c.mu.Unlock()
			for _, ev := range events {
				c.opts.OnEvent(ev)
			}
		}
	}
	var p struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Content       struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Cost *struct {
				Amount   float64 `json:"amount"`
				Currency string  `json:"currency"`
			} `json:"cost"`
		} `json:"update"`
	}
	if err := json.Unmarshal(m.Params, &p); err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch p.Update.SessionUpdate {
	case "agent_message_chunk":
		if p.Update.Content.Type == "text" {
			c.text.WriteString(p.Update.Content.Text)
		}
	case "usage_update":
		if cost := p.Update.Cost; cost != nil && cost.Currency == "USD" {
			amount := cost.Amount
			c.cost = &amount
		}
	}
}
