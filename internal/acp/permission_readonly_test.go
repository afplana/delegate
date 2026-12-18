package acp_test

import (
	"path/filepath"
	"testing"

	"github.com/afplana/delegate/internal/acp"

	"github.com/stretchr/testify/assert"
)

func TestDecide_ReadOnly(t *testing.T) {
	workdir := t.TempDir()
	policy := acp.Policy{
		Allow:    acp.ReadOnlyAllow,
		Deny:     append([]string{"git log --stat*"}, acp.ReadOnlyDeny...),
		ReadOnly: true,
	}
	exec := func(cmd string) acp.Request { return acp.Request{Kind: "execute", Command: cmd} }
	tests := []struct {
		name       string
		req        acp.Request
		allow      bool
		wantReason string
	}{
		{name: "edit inside the workdir", req: acp.Request{Kind: "edit", Paths: []string{filepath.Join(workdir, "a.go")}}, wantReason: "read-only: ask does not change files"},
		{name: "delete inside the workdir", req: acp.Request{Kind: "delete", Paths: []string{"a.go"}}, wantReason: "read-only"},
		{name: "move inside the workdir", req: acp.Request{Kind: "move", Paths: []string{"a.go"}}, wantReason: "read-only"},
		{name: "read", req: acp.Request{Kind: "read"}, allow: true},
		{name: "git diff", req: exec("git diff HEAD~1"), allow: true},
		{name: "git grep is not allowed", req: exec("git grep foo"), wantReason: "no allow pattern matches"},
		{name: "rg is not allowed", req: exec("rg -n foo"), wantReason: "no allow pattern matches"},
		{name: "git grep -n is not allowed", req: exec("git grep -n foo"), wantReason: "no allow pattern matches"},
		{name: "go test is not read-only", req: exec("go test ./..."), wantReason: "no allow pattern matches"},
		{name: "find is left out", req: exec("find . -delete"), wantReason: "no allow pattern matches"},
		{name: "deny beats allow", req: exec("git log --stat"), wantReason: "deny pattern"},
		{name: "git diff --output writes a file", req: exec("git diff --output=/tmp/x"), wantReason: "deny pattern"},
		{name: "git log --output writes a file", req: exec("git log --output=/tmp/x"), wantReason: "deny pattern"},
		{name: "git diff --ext-diff runs an external diff", req: exec("git diff --ext-diff"), wantReason: "deny pattern"},
		{name: "git diff HEAD~1 stays allowed", req: exec("git diff HEAD~1"), allow: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allow, reason := acp.Decide(policy, workdir, tt.req)

			assert.Equal(t, tt.allow, allow, reason)
			if tt.allow {
				assert.Empty(t, reason)
			} else {
				assert.Contains(t, reason, tt.wantReason)
			}
		})
	}
}
