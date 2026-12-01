package acp

import (
	"bytes"
	"encoding/json"
)

// Event names.
const (
	EventStarted          = "started"
	EventToolCall         = "tool_call"
	EventPlan             = "plan"
	EventPermissionDenied = "permission_denied"
	EventCompaction       = "compaction"
	EventFinished         = "finished"
)

// compactionTitle is how the adapter reports compaction to a client without
// the session.compaction capability.
const compactionTitle = "Compact conversation"

// Event is one progress milestone. It never carries message text, command
// text or tool output.
type Event struct {
	Event    string `json:"event"`
	Tool     string `json:"tool,omitempty"`
	Kind     string `json:"kind,omitempty"`
	File     string `json:"file,omitempty"`
	Steps    *int   `json:"steps,omitempty"`
	Done     *int   `json:"done,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Status   string `json:"status,omitempty"`
	RunID    string `json:"run_id,omitempty"`
	ElapsedS *int64 `json:"elapsed_s,omitempty"`
}

// callState is what a tracker knows about one toolCallId.
type callState struct {
	emitted    bool
	compaction bool
	name       string
	metaName   string
	kind       string
	file       string
}

// tracker turns session/update objects into events. It is not safe for
// concurrent use; the caller serializes.
type tracker struct {
	workdir string
	calls   map[string]*callState
	// lastSteps and lastDone are the last plan event's, valid when hasPlan.
	lastSteps, lastDone int
	hasPlan             bool
}

func newTracker(workdir string) *tracker {
	return &tracker{workdir: workdir, calls: map[string]*callState{}}
}

type updateObject struct {
	SessionUpdate string          `json:"sessionUpdate"`
	ToolCallID    string          `json:"toolCallId"`
	Name          string          `json:"name"`
	Title         string          `json:"title"`
	Kind          string          `json:"kind"`
	Status        string          `json:"status"`
	RawInput      json.RawMessage `json:"rawInput"`
	Locations     []struct {
		Path string `json:"path"`
	} `json:"locations"`
	Meta struct {
		ClaudeCode struct {
			ToolName string `json:"toolName"`
		} `json:"claudeCode"`
	} `json:"_meta"`
	Entries []struct {
		Status string `json:"status"`
	} `json:"entries"`
}

// update reads one session/update object and returns the events it produces.
func (t *tracker) update(raw json.RawMessage) []Event {
	var u updateObject
	if err := json.Unmarshal(raw, &u); err != nil {
		return nil
	}
	switch u.SessionUpdate {
	case "tool_call", "tool_call_update":
		return t.toolCall(u)
	case "plan":
		return t.plan(u)
	}
	return nil
}

func (t *tracker) plan(u updateObject) []Event {
	if len(u.Entries) == 0 {
		return nil
	}
	steps, done := len(u.Entries), 0
	for _, e := range u.Entries {
		if e.Status == "completed" {
			done++
		}
	}
	if t.hasPlan && steps == t.lastSteps && done == t.lastDone {
		return nil
	}
	t.hasPlan, t.lastSteps, t.lastDone = true, steps, done
	return []Event{{Event: EventPlan, Steps: &steps, Done: &done}}
}

func (t *tracker) toolCall(u updateObject) []Event {
	if u.ToolCallID == "" {
		return nil
	}
	st := t.calls[u.ToolCallID]
	if st == nil {
		st = &callState{}
		t.calls[u.ToolCallID] = st
	}
	if u.Title == compactionTitle && !st.compaction {
		st.compaction = true
		return []Event{{Event: EventCompaction}}
	}
	if st.compaction || st.emitted {
		return nil
	}
	if st.name == "" {
		st.name = u.Name
	}
	if st.metaName == "" {
		st.metaName = u.Meta.ClaudeCode.ToolName
	}
	if u.Kind != "" {
		st.kind = u.Kind
	}
	if st.file == "" {
		st.file = fileOf(u)
	}
	hasInput := nonEmptyJSON(u.RawInput)
	hasLoc := len(u.Locations) > 0
	finished := u.Status == "completed" || u.Status == "failed"
	if !hasInput && !hasLoc && !finished {
		return nil
	}
	st.emitted = true
	tool := st.name
	if tool == "" {
		tool = st.metaName
	}
	ev := Event{Event: EventToolCall, Tool: tool, Kind: st.kind}
	if st.file != "" {
		ev.File = st.file
		if rel, why := relInside(t.workdir, st.file); why == "" {
			ev.File = rel
		}
	}
	return []Event{ev}
}

// fileOf picks the first location path, else a path field of the input.
func fileOf(u updateObject) string {
	for _, l := range u.Locations {
		if l.Path != "" {
			return l.Path
		}
	}
	if !nonEmptyJSON(u.RawInput) {
		return ""
	}
	var in struct {
		FilePath     string `json:"file_path"`
		Path         string `json:"path"`
		NotebookPath string `json:"notebook_path"`
	}
	if err := json.Unmarshal(u.RawInput, &in); err != nil {
		return ""
	}
	for _, p := range []string{in.FilePath, in.Path, in.NotebookPath} {
		if p != "" {
			return p
		}
	}
	return ""
}

func nonEmptyJSON(raw json.RawMessage) bool {
	switch string(bytes.TrimSpace(raw)) {
	case "", "null", "{}", "[]", `""`:
		return false
	}
	return true
}
