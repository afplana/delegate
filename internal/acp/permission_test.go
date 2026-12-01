package acp_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/afplana/delegate/internal/acp"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecide(t *testing.T) {
	base := t.TempDir()
	workdir := filepath.Join(base, "real")
	require.NoError(t, os.Mkdir(workdir, 0o750))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(workdir, link))
	// Committed symlinks whose target does not exist yet: a write follows the
	// link and creates the target, wherever it points.
	require.NoError(t, os.MkdirAll(filepath.Join(workdir, ".git", "hooks"), 0o750))
	require.NoError(t, os.Symlink("../missing.md", filepath.Join(workdir, "notes.md")))
	require.NoError(t, os.Symlink(".git/hooks/pre-commit", filepath.Join(workdir, "hook")))
	require.NoError(t, os.Symlink(filepath.Join(base, "missing-dir"), filepath.Join(workdir, "out")))
	require.NoError(t, os.WriteFile(filepath.Join(base, "secret"), nil, 0o600))
	require.NoError(t, os.Symlink(filepath.Join(base, "secret"), filepath.Join(workdir, "secret.md")))
	policy := acp.Policy{
		Allow: []string{"go *", "git status", "make *"},
		Deny:  []string{"make deploy*"},
	}
	exec := func(cmd string) acp.Request { return acp.Request{Kind: "execute", Command: cmd} }
	edit := func(paths ...string) acp.Request { return acp.Request{Kind: "edit", Paths: paths} }

	tests := []struct {
		name       string
		workdir    string
		req        acp.Request
		allow      bool
		wantReason string
	}{
		{name: "allowed command", req: exec("go test ./..."), allow: true},
		{name: "surrounding spaces are trimmed", req: exec("  go version  "), allow: true},
		{name: "deny beats allow", req: exec("make deploy prod"), wantReason: "deny pattern"},
		{name: "unmatched command", req: exec("rm -rf x"), wantReason: "no allow pattern matches"},
		{name: "exact pattern matches itself", req: exec("git status"), allow: true},
		{name: "exact pattern does not match more", req: exec("git status -s"), wantReason: "no allow pattern matches"},
		{name: "star does not stop at slash", req: exec("go test ./internal/..."), allow: true},
		{name: "go star is not gofmt", req: exec("gofmt -l ."), wantReason: "no allow pattern matches"},
		{name: "semicolon", req: exec("go version; rm x"), wantReason: "compound or redirected command"},
		{name: "ampersand", req: exec("go version && rm x"), wantReason: "compound or redirected command"},
		{name: "pipe", req: exec("go version | sh"), wantReason: "compound or redirected command"},
		{name: "backtick", req: exec("go `rm x`"), wantReason: "compound or redirected command"},
		{name: "command substitution", req: exec("go $(rm x)"), wantReason: "compound or redirected command"},
		{name: "input redirect", req: exec("go run < x"), wantReason: "compound or redirected command"},
		{name: "output redirect", req: exec("go env > x"), wantReason: "compound or redirected command"},
		{name: "newline", req: exec("go version\nrm x"), wantReason: "compound or redirected command"},
		{name: "empty command", req: exec("  "), wantReason: "empty command"},
		{name: "edit inside", req: edit(filepath.Join(workdir, "a", "b.go")), allow: true},
		{name: "edit relative", req: edit("a.go"), allow: true},
		{name: "edit outside", req: edit(filepath.Join(base, "other.go")), wantReason: "writes outside the workdir"},
		{name: "edit escapes with ..", req: edit(filepath.Join(workdir, "..", "other.go")), wantReason: "writes outside the workdir"},
		{name: "edit with no paths", req: edit(), wantReason: "writes outside the workdir"},
		{name: "one of two paths outside", req: edit(filepath.Join(workdir, "a.go"), filepath.Join(base, "b.go")), wantReason: "writes outside the workdir"},
		{name: "edit through a symlinked workdir", workdir: link, req: edit(filepath.Join(workdir, "new.go")), allow: true},
		{name: "delete outside", req: acp.Request{Kind: "delete", Paths: []string{base}}, wantReason: "writes outside the workdir"},
		{name: "move inside", req: acp.Request{Kind: "move", Paths: []string{filepath.Join(workdir, "m.go")}}, allow: true},
		{name: "edit git hook", req: edit(filepath.Join(workdir, ".git", "hooks", "pre-commit")), wantReason: "writes to git metadata: "},
		{name: "edit .git itself relative", req: edit(".git"), wantReason: "writes to git metadata: .git"},
		{name: "edit nested .git config", req: edit("sub/.git/config"), wantReason: "writes to git metadata: sub/.git/config"},
		{name: "delete git metadata", req: acp.Request{Kind: "delete", Paths: []string{".git/HEAD"}}, wantReason: "writes to git metadata"},
		{name: "move git metadata", req: acp.Request{Kind: "move", Paths: []string{"a.go", ".git/config"}}, wantReason: "writes to git metadata"},
		// macOS and Windows file systems ignore case by default: .GIT is .git.
		{name: "edit git hook in another case", req: edit(".GIT/hooks/pre-commit"), wantReason: "writes to git metadata: .GIT/hooks/pre-commit"},
		{name: "symlink to an existing file outside", req: edit("secret.md"), wantReason: "writes outside the workdir: secret.md"},
		{name: "symlink to a missing file outside", req: edit("notes.md"), wantReason: "writes through a symlink that does not resolve: notes.md"},
		{name: "symlink to a missing git hook", req: edit(filepath.Join(workdir, "hook")), wantReason: "writes through a symlink that does not resolve"},
		{name: "file under a dangling directory symlink", req: edit("out/x.go"), wantReason: "writes through a symlink that does not resolve: out/x.go"},
		{name: "gitignore.txt is not git metadata", req: edit("gitignore.txt"), allow: true},
		{name: ".github is not git metadata", req: edit(".github/workflows/ci.yml"), allow: true},
		{name: "read", req: acp.Request{Kind: "read"}, allow: true},
		{name: "search", req: acp.Request{Kind: "search"}, allow: true},
		{name: "think", req: acp.Request{Kind: "think"}, allow: true},
		{name: "fetch", req: acp.Request{Kind: "fetch"}, wantReason: "not allowed"},
		{name: "unknown kind", req: acp.Request{Kind: "other"}, wantReason: "not allowed"},
		{name: "no kind", req: acp.Request{}, wantReason: "not allowed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := tt.workdir
			if dir == "" {
				dir = workdir
			}

			allow, reason := acp.Decide(policy, dir, tt.req)

			assert.Equal(t, tt.allow, allow, reason)
			if tt.allow {
				assert.Empty(t, reason)
			} else {
				assert.Contains(t, reason, tt.wantReason)
			}
		})
	}
}

func TestDecide_EditPolicyCannotWidenWrites(t *testing.T) {
	workdir := t.TempDir()

	allow, _ := acp.Decide(acp.Policy{Allow: []string{"*"}}, workdir, acp.Request{Kind: "edit", Paths: []string{"/etc/passwd"}})

	assert.False(t, allow)
}
