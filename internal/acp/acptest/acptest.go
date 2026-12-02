// Package acptest is a fake ACP agent for tests: it plays the agent side of
// the protocol from a Script, so no real agent or network is needed.
package acptest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ScriptEnv names the environment variable that holds a JSON Script for the
// helper process started by MainIfFake.
const ScriptEnv = "DELEGATE_FAKE_ACP_SCRIPT"

// Script says what the fake agent does when it gets a prompt.
type Script struct {
	// Updates are raw session/update "update" objects, sent in order before
	// the reply chunks.
	Updates []json.RawMessage
	// Chunks are sent as agent_message_chunk updates, in order.
	Chunks []string
	// StopReason defaults to "end_turn".
	StopReason       string
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	// CostUSD, when set, is sent in a usage_update.
	CostUSD *float64
	// PromptError makes session/prompt fail with this JSON-RPC error, after the
	// Permissions have been asked.
	PromptError *struct {
		Code    int
		Message string
	}
	// AskPermission sends a session/request_permission before answering and
	// adds a chunk "permission=<optionId>" with the option the client chose.
	AskPermission bool
	// ExpectMode makes session/new report the real agent's modes, and fails the
	// session when session/set_mode asks for another mode.
	ExpectMode string
	// Permissions are asked in order before the reply; each answer is added as
	// a chunk "ask=<kind>:<optionId>". An allowed edit writes Path; a denied
	// ask is not performed.
	Permissions []PermissionAsk
	// WriteFile is a path, relative to the session cwd, created with "ok".
	WriteFile string
	// WaitForCancel blocks until session/cancel arrives, then answers the
	// prompt with stopReason "cancelled".
	WaitForCancel bool
	// NoiseLine is printed on stdout, not JSON, before the first response.
	NoiseLine string
	// AuthState, when set, is sent as an auth/status_update right before the
	// session/new response ("authenticated" or "unauthenticated").
	AuthState string
	// AuthLabel adds one active account with this label (and a fake email).
	AuthLabel string
	// Resume says how the agent can continue an earlier session: "resume"
	// advertises sessionCapabilities.resume, "load" advertises loadSession,
	// empty advertises neither.
	Resume string
}

// PermissionAsk is one session/request_permission the fake agent sends.
type PermissionAsk struct {
	// Kind is the tool kind: execute, edit, read, fetch...
	Kind string
	// Command is the shell command of an execute ask.
	Command string
	// Path is the file of an edit ask.
	Path string
}

type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

type agent struct {
	dec *json.Decoder
	w   io.Writer
	s   Script
	cwd string
	// mode is the last mode set with session/set_mode.
	mode string
}

// Serve plays the agent side on r and w until r ends.
func Serve(r io.Reader, w io.Writer, s Script) error {
	a := &agent{dec: json.NewDecoder(r), w: w, s: s}
	if s.NoiseLine != "" {
		if _, err := io.WriteString(w, s.NoiseLine+"\n"); err != nil {
			return err
		}
	}
	for {
		m, err := a.next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if m.Method == "" || len(m.ID) == 0 {
			continue
		}
		switch m.Method {
		case "initialize":
			err = a.result(m.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": a.capabilities()})
		case "session/resume", "session/load":
			err = a.resume(m)
		case "session/new":
			if err = a.authStatus(); err != nil {
				return err
			}
			var p struct {
				Cwd string `json:"cwd"`
			}
			_ = json.Unmarshal(m.Params, &p)
			a.cwd = p.Cwd
			res := map[string]any{"sessionId": "s1"}
			if a.s.ExpectMode != "" {
				res["modes"] = map[string]any{
					"currentModeId": "auto",
					"availableModes": []any{
						map[string]any{"id": "default"}, map[string]any{"id": "acceptEdits"},
						map[string]any{"id": "plan"}, map[string]any{"id": "auto"},
						map[string]any{"id": "bypassPermissions"},
					},
				}
			}
			err = a.result(m.ID, res)
		case "session/set_mode":
			var p struct {
				ModeID string `json:"modeId"`
			}
			_ = json.Unmarshal(m.Params, &p)
			if a.s.ExpectMode != "" && p.ModeID != a.s.ExpectMode {
				err = a.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32602, "message": fmt.Sprintf("unexpected mode %q, want %q", p.ModeID, a.s.ExpectMode)}})
			} else {
				a.mode = p.ModeID
				err = a.result(m.ID, map[string]any{})
			}
		case "session/prompt":
			err = a.prompt(m.ID)
		default:
			err = a.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
		}
		if err != nil {
			return err
		}
	}
}

func (a *agent) authStatus() error {
	if a.s.AuthState == "" {
		return nil
	}
	params := map[string]any{"state": a.s.AuthState}
	if a.s.AuthLabel != "" {
		params["accounts"] = []any{map[string]any{"label": a.s.AuthLabel, "active": true, "email": "fake@example.com"}}
	}
	return a.send(map[string]any{"jsonrpc": "2.0", "method": "auth/status_update", "params": params})
}

func (a *agent) next() (message, error) {
	var m message
	err := a.dec.Decode(&m)
	return m, err
}

func (a *agent) send(msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = a.w.Write(append(data, '\n'))
	return err
}

func (a *agent) result(id json.RawMessage, result any) error {
	return a.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (a *agent) update(update map[string]any) error {
	return a.send(map[string]any{
		"jsonrpc": "2.0", "method": "session/update",
		"params": map[string]any{"sessionId": "s1", "update": update},
	})
}

func (a *agent) chunk(text string) error {
	return a.update(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": text},
	})
}

func (a *agent) prompt(id json.RawMessage) error {
	s := a.s
	if err := a.update(map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": []any{}}); err != nil {
		return err
	}
	if s.AskPermission {
		if err := a.askPermission(); err != nil {
			return err
		}
	}
	for _, ask := range s.Permissions {
		if err := a.askPermissionFor(ask); err != nil {
			return err
		}
	}
	if s.PromptError != nil {
		return a.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": s.PromptError.Code, "message": s.PromptError.Message}})
	}
	for _, u := range s.Updates {
		if err := a.send(map[string]any{
			"jsonrpc": "2.0", "method": "session/update",
			"params": map[string]any{"sessionId": "s1", "update": u},
		}); err != nil {
			return err
		}
	}
	if a.mode != "" {
		if err := a.chunk("mode=" + a.mode + "\n"); err != nil {
			return err
		}
	}
	if s.WriteFile != "" {
		path := filepath.Join(a.cwd, s.WriteFile)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte("ok"), 0o600); err != nil {
			return err
		}
	}
	for _, c := range s.Chunks {
		if err := a.chunk(c); err != nil {
			return err
		}
	}
	if s.CostUSD != nil {
		if err := a.update(map[string]any{
			"sessionUpdate": "usage_update", "used": 1, "size": 2,
			"cost": map[string]any{"amount": *s.CostUSD, "currency": "USD"},
		}); err != nil {
			return err
		}
	}
	stop := s.StopReason
	if stop == "" {
		stop = "end_turn"
	}
	if s.WaitForCancel {
		for {
			m, err := a.next()
			if err != nil {
				return err
			}
			if m.Method == "session/cancel" {
				break
			}
		}
		stop = "cancelled"
	}
	return a.result(id, map[string]any{
		"stopReason": stop,
		"usage": map[string]any{
			"inputTokens":       s.InputTokens,
			"outputTokens":      s.OutputTokens,
			"cachedReadTokens":  s.CacheReadTokens,
			"cachedWriteTokens": s.CacheWriteTokens,
			"totalTokens":       s.InputTokens + s.OutputTokens + s.CacheReadTokens + s.CacheWriteTokens,
		},
	})
}

// askPermission asks about a read, which any policy allows.
func (a *agent) askPermission() error {
	id, err := a.request(map[string]any{"toolCallId": "t0", "kind": "read", "title": "Read file"})
	if err != nil {
		return err
	}
	return a.chunk("permission=" + id)
}

func (a *agent) askPermissionFor(ask PermissionAsk) error {
	call := map[string]any{"toolCallId": "t1", "kind": ask.Kind, "title": ask.Command}
	if ask.Command != "" {
		call["rawInput"] = map[string]any{"command": ask.Command}
	}
	if ask.Path != "" {
		call["title"] = "Write " + ask.Path
		call["rawInput"] = map[string]any{"file_path": ask.Path, "content": "ok"}
		call["locations"] = []any{map[string]any{"path": ask.Path}}
	}
	id, err := a.request(call)
	if err != nil {
		return err
	}
	if id == "once" && ask.Kind == "edit" && ask.Path != "" {
		if err := os.MkdirAll(filepath.Dir(ask.Path), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(ask.Path, []byte("ok"), 0o600); err != nil {
			return err
		}
	}
	return a.chunk("ask=" + ask.Kind + ":" + id + "\n")
}

// request sends one session/request_permission for call and returns the
// option id the client chose ("" when it cancelled). The options come in an
// order that makes "pick the first one" wrong.
func (a *agent) request(call map[string]any) (string, error) {
	const reqID = 9001
	err := a.send(map[string]any{
		"jsonrpc": "2.0", "id": reqID, "method": "session/request_permission",
		"params": map[string]any{
			"sessionId": "s1",
			"toolCall":  call,
			"options": []any{
				map[string]any{"optionId": "no", "kind": "reject_once", "name": "No"},
				map[string]any{"optionId": "always", "kind": "allow_always", "name": "Always"},
				map[string]any{"optionId": "once", "kind": "allow_once", "name": "Once"},
			},
		},
	})
	if err != nil {
		return "", err
	}
	for {
		m, err := a.next()
		if err != nil {
			return "", err
		}
		if m.Method != "" || string(m.ID) != fmt.Sprint(reqID) {
			continue
		}
		var res struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		_ = json.Unmarshal(m.Result, &res)
		return res.Outcome.OptionID, nil
	}
}

func (a *agent) capabilities() map[string]any {
	caps := map[string]any{}
	switch a.s.Resume {
	case "resume":
		caps["sessionCapabilities"] = map[string]any{"resume": map[string]any{}, "close": map[string]any{}}
	case "load":
		caps["loadSession"] = true
	}
	return caps
}

// resume answers session/resume and session/load. Only session s1 exists.
// session/load replays the history before its response, like the real agent.
func (a *agent) resume(m message) error {
	var p struct {
		SessionID string `json:"sessionId"`
		Cwd       string `json:"cwd"`
	}
	_ = json.Unmarshal(m.Params, &p)
	if p.SessionID != "s1" {
		return a.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{
			"code": -32002, "message": "Resource not found", "data": map[string]any{"sessionId": p.SessionID},
		}})
	}
	a.cwd = p.Cwd
	if m.Method == "session/load" {
		for _, kind := range []string{"user_message_chunk", "agent_message_chunk"} {
			if err := a.update(map[string]any{
				"sessionUpdate": kind,
				"content":       map[string]any{"type": "text", "text": "<delegate-question>replayed</delegate-question>"},
			}); err != nil {
				return err
			}
		}
	}
	res := map[string]any{"sessionId": "s1"}
	if a.s.ExpectMode != "" {
		res["modes"] = map[string]any{"currentModeId": "auto", "availableModes": []any{map[string]any{"id": "auto"}, map[string]any{"id": a.s.ExpectMode}}}
	}
	return a.result(m.ID, res)
}

// MainIfFake turns the current process into the fake agent when ScriptEnv is
// set, and exits. Call it first in TestMain; use os.Args[0] as the command.
func MainIfFake() {
	raw, ok := os.LookupEnv(ScriptEnv)
	if !ok {
		return
	}
	var s Script
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		fmt.Fprintf(os.Stderr, "fake acp agent: bad %s: %v\n", ScriptEnv, err)
		os.Exit(2)
	}
	if err := Serve(os.Stdin, os.Stdout, s); err != nil {
		fmt.Fprintf(os.Stderr, "fake acp agent: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}
