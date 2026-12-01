package acp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTracker(t *testing.T) {
	workdir := t.TempDir()
	abs := workdir + "/a.txt"
	tests := []struct {
		name    string
		updates []string
		want    []Event
	}{
		{
			name: "placeholder then input gives one tool_call",
			updates: []string{
				`{"sessionUpdate":"tool_call","toolCallId":"t1","name":"Read","title":"Read File","kind":"read","status":"pending","rawInput":{},"locations":[],"_meta":{"claudeCode":{"toolName":"Read"}}}`,
				`{"sessionUpdate":"tool_call_update","toolCallId":"t1","rawInput":{"file_path":"` + abs + `"},"title":"Read a.txt","locations":[{"path":"` + abs + `","line":1}]}`,
			},
			want: []Event{{Event: "tool_call", Tool: "Read", Kind: "read", File: "a.txt"}},
		},
		{
			name: "bash has no file",
			updates: []string{
				`{"sessionUpdate":"tool_call","toolCallId":"t1","name":"Bash","title":"Terminal","kind":"execute","status":"pending","rawInput":{},"locations":[]}`,
				`{"sessionUpdate":"tool_call_update","toolCallId":"t1","rawInput":{"command":"ls -la"}}`,
			},
			want: []Event{{Event: "tool_call", Tool: "Bash", Kind: "execute"}},
		},
		{
			name: "completes without input",
			updates: []string{
				`{"sessionUpdate":"tool_call","toolCallId":"t1","name":"Glob","kind":"search","status":"pending","rawInput":{}}`,
				`{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed","rawOutput":"x"}`,
			},
			want: []Event{{Event: "tool_call", Tool: "Glob", Kind: "search"}},
		},
		{
			name: "several updates for one id give one event",
			updates: []string{
				`{"sessionUpdate":"tool_call","toolCallId":"t1","name":"Read","kind":"read","rawInput":{}}`,
				`{"sessionUpdate":"tool_call_update","toolCallId":"t1","rawInput":{"file_path":"` + abs + `"}}`,
				`{"sessionUpdate":"tool_call_update","toolCallId":"t1","rawInput":{"file_path":"` + abs + `"},"locations":[{"path":"` + abs + `"}]}`,
				`{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed"}`,
			},
			want: []Event{{Event: "tool_call", Tool: "Read", Kind: "read", File: "a.txt"}},
		},
		{
			name: "tool name falls back to meta, never to title",
			updates: []string{
				`{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Edit","_meta":{"claudeCode":{"toolName":"Edit"}},"rawInput":{"path":"b.go"}}`,
				`{"sessionUpdate":"tool_call","toolCallId":"t2","title":"Do thing","rawInput":{"x":1}}`,
			},
			want: []Event{
				{Event: "tool_call", Tool: "Edit", File: "b.go"},
				{Event: "tool_call"},
			},
		},
		{
			name: "execute call without a name does not leak its title",
			updates: []string{
				`{"sessionUpdate":"tool_call","toolCallId":"t1","title":"rm -rf x","kind":"execute","rawInput":{"command":"rm -rf x"}}`,
			},
			want: []Event{{Event: "tool_call", Kind: "execute"}},
		},
		{
			name: "compaction is one compaction and no tool_call",
			updates: []string{
				`{"sessionUpdate":"tool_call","toolCallId":"c1","title":"Compact conversation","kind":"think","status":"in_progress"}`,
				`{"sessionUpdate":"tool_call_update","toolCallId":"c1","title":"Compact conversation","rawInput":{"a":1}}`,
				`{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}`,
			},
			want: []Event{{Event: "compaction"}},
		},
		{
			name: "plan counts entries",
			updates: []string{
				`{"sessionUpdate":"plan","entries":[{"content":"a","status":"completed"},{"content":"b","status":"in_progress"},{"content":"c","status":"pending"}]}`,
			},
			want: []Event{{Event: "plan", Steps: new(3), Done: new(1)}},
		},
		{
			name: "same plan again gives nothing",
			updates: []string{
				`{"sessionUpdate":"plan","entries":[{"status":"completed"},{"status":"pending"},{"status":"pending"}]}`,
				`{"sessionUpdate":"plan","entries":[{"status":"completed"},{"status":"pending"},{"status":"pending"}]}`,
			},
			want: []Event{{Event: "plan", Steps: new(3), Done: new(1)}},
		},
		{
			name:    "empty plan gives nothing",
			updates: []string{`{"sessionUpdate":"plan","entries":[]}`},
		},
		{
			name: "messages and usage give nothing",
			updates: []string{
				`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}`,
				`{"sessionUpdate":"usage_update","used":1,"size":2}`,
			},
		},
		{
			name: "path outside the workdir is kept as given",
			updates: []string{
				`{"sessionUpdate":"tool_call","toolCallId":"t1","name":"Read","kind":"read","rawInput":{"file_path":"/etc/hosts"}}`,
			},
			want: []Event{{Event: "tool_call", Tool: "Read", Kind: "read", File: "/etc/hosts"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newTracker(workdir)
			var got []Event
			for _, u := range tt.updates {
				got = append(got, tr.update(json.RawMessage(u))...)
			}
			require.Equal(t, tt.want, got)
		})
	}
}
