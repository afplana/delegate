package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/afplana/delegate/internal/gittest"
	"github.com/afplana/delegate/internal/runner"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// text calls a tool that answers with plain text, joined by newlines.
func (e mcpEnv) text(tool string, args map[string]any) (string, bool) {
	e.t.Helper()
	res, err := e.client.CallTool(e.t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	require.NoError(e.t, err)
	var parts []string
	for _, c := range res.Content {
		parts = append(parts, c.(*mcp.TextContent).Text)
	}
	return strings.Join(parts, "\n"), res.IsError
}

func TestMCP_DiffShowsWhatTheWorkerChanged(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`echo bye > README.md; mkdir pkg; echo new > pkg/new.txt`))
	done := e.finished(e.start()["run_id"])
	require.Equal(t, "ok", done["status"], done)

	all, isErr := e.text("delegate_diff", map[string]any{"run_id": done["run_id"]})
	require.False(t, isErr, all)
	one, isErr := e.text("delegate_diff", map[string]any{"run_id": done["run_id"], "path": "pkg/new.txt"})
	require.False(t, isErr, one)

	assert.Contains(t, all, "-hello\n+bye\n")
	assert.Contains(t, all, "+++ b/pkg/new.txt")
	assert.Contains(t, one, "+new")
	assert.NotContains(t, one, "README.md")
}

func TestMCP_DiffSaysWhenThereIsNothing(t *testing.T) {
	e := newMCPEnv(t, fakeWorker("true"))
	done := e.finished(e.start()["run_id"])

	text, isErr := e.text("delegate_diff", map[string]any{"run_id": done["run_id"]})

	assert.False(t, isErr)
	assert.Equal(t, "no changes", text)
}

func TestMCP_DiffComesInPagesThatAddUp(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`i=0; while [ $i -lt 9000 ]; do echo "línea $i"; i=$((i+1)); done > big.txt`))
	done := e.finished(e.start()["run_id"])
	var whole strings.Builder
	offset, pages := 0, 0

	for {
		res, err := e.client.CallTool(t.Context(), &mcp.CallToolParams{Name: "delegate_diff", Arguments: map[string]any{"run_id": done["run_id"], "offset": offset}})
		require.NoError(t, err)
		require.False(t, res.IsError)
		page := res.Content[0].(*mcp.TextContent).Text
		assert.LessOrEqual(t, len(page), maxDiffPage)
		assert.True(t, utf8.ValidString(page))
		whole.WriteString(page)
		pages++
		if len(res.Content) == 1 {
			break
		}
		offset += len(page)
		assert.Contains(t, res.Content[1].(*mcp.TextContent).Text, fmt.Sprintf("offset %d", offset))
		require.Less(t, pages, 20)
	}

	assert.Greater(t, pages, 1)
	assert.Equal(t, 9000, strings.Count(whole.String(), "\n+línea "))
}

func TestDiffPage_CutsALongLineBetweenCharacters(t *testing.T) {
	long := "a" + strings.Repeat("ñ", maxDiffPage) // the page limit falls inside an ñ

	page, next := diffPage(long, 0)

	assert.True(t, utf8.ValidString(page))
	assert.Len(t, page, maxDiffPage-1)
	assert.Equal(t, len(page), next)
}

// A worker can write git config and attributes; they must not run commands.
func TestMCP_DiffRunsNoExternalPrograms(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`echo x > a.txt; echo '*.txt diff=evil' > .gitattributes
git config diff.evil.command "touch $PWD/ran-command #"
git config diff.evil.textconv "touch $PWD/ran-textconv #"
git config diff.external "touch $PWD/ran-external #"`))
	done := e.finished(e.start()["run_id"])

	text, isErr := e.text("delegate_diff", map[string]any{"run_id": done["run_id"]})

	assert.False(t, isErr, text)
	assert.Contains(t, text, "+x")
	left, err := filepath.Glob(filepath.Join(done["workdir"].(string), "ran-*"))
	require.NoError(t, err)
	assert.Empty(t, left)
}

func TestMCP_DiffRefusals(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(slowWorker))
	running := e.start()
	inPlace := e.resumeEnv
	inPlace.repo = gittest.InitRepo(t)
	gittest.Run(t, inPlace.repo, "switch", "-c", "feature")
	e.server.roots = append(e.server.roots, inPlace.repo)
	direct := inPlace.run(fakeWorker("touch x"), "--in-place")
	gone := e.run(fakeWorker("true"))
	require.NoError(t, os.RemoveAll(gone.Workdir))

	for id, want := range map[any]string{
		running["run_id"]: "still running",
		direct.RunID:      "in place",
		gone.RunID:        "is gone",
	} {
		text, isErr := e.text("delegate_diff", map[string]any{"run_id": id})
		assert.True(t, isErr)
		assert.Contains(t, text, want)
	}
	_, isErr := e.text("delegate_diff", map[string]any{"run_id": gone.RunID, "offset": -1})
	assert.True(t, isErr)
}

func TestMCP_AskAnswersAndContinues(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`printf %s "$1"`))

	started, isErr := e.call("delegate_ask", map[string]any{"question": "Is it good?", "repo": e.repo, "profile": "fake"})
	require.False(t, isErr, started)
	first := e.finished(started["run_id"])
	next, isErr := e.call("delegate_ask", map[string]any{"question": "And now?", "continue": first["run_id"]})
	require.False(t, isErr, next)
	second := e.finished(next["run_id"])

	assert.Equal(t, "running", started["status"])
	assert.Equal(t, "ask", first["kind"])
	assert.Equal(t, "ok", first["status"], first)
	assert.Contains(t, first["answer"], "Is it good?")
	assert.Contains(t, second["answer"], "And now?")
	assert.Equal(t, first["run_id"], second["continued_from"])
	assert.Equal(t, first["workdir"], second["workdir"])
}

func TestMCP_AskForFacts(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(echoPrompt))

	started, isErr := e.call("delegate_ask", map[string]any{"question": "Which?", "repo": e.repo, "profile": "fake", "facts": true})
	require.False(t, isErr, started)
	first := e.finished(started["run_id"])
	next, isErr := e.call("delegate_ask", map[string]any{"question": "And?", "continue": first["run_id"]})
	require.False(t, isErr, next)
	second := e.finished(next["run_id"])

	for _, res := range []map[string]any{first, second} {
		assert.Equal(t, true, res["facts"])
		answer, _ := res["answer"].(string)
		assert.True(t, strings.HasPrefix(answer, strings.TrimSpace(runner.FactsContract)), answer)
	}
}

func TestMCP_AskCanIncludeUncommittedWork(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`cat draft.txt; echo mine > mine.txt`))
	require.NoError(t, os.WriteFile(filepath.Join(e.repo, "draft.txt"), []byte("draft\n"), 0o600))

	started, isErr := e.call("delegate_ask", map[string]any{"question": "q", "repo": e.repo, "profile": "fake", "include_dirty": true})
	require.False(t, isErr, started)
	res := e.finished(started["run_id"])
	diff, isErr := e.text("delegate_diff", map[string]any{"run_id": res["run_id"]})

	assert.False(t, isErr, diff)
	assert.Contains(t, res["answer"], "draft")
	assert.Contains(t, diff, "+mine")
	assert.NotContains(t, diff, "draft.txt", "the user's own work is not the reviewer's change")
}

func TestMCP_AskRefusals(t *testing.T) {
	outside := gittest.InitRepo(t)
	e := newMCPEnv(t, fakeWorker("echo hi"))
	other := e.resumeEnv
	other.repo = outside
	hidden := other.firstAsk(fakeWorker("echo secret"), "q")
	run := e.run(fakeWorker("true"))
	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{name: "empty question", args: map[string]any{"question": " ", "repo": e.repo}, want: "question is empty"},
		{name: "no repo", args: map[string]any{"question": "q"}, want: "absolute path"},
		{name: "outside", args: map[string]any{"question": "q", "repo": outside}, want: "outside the folders"},
		{name: "continue with a repo", args: map[string]any{"question": "q", "repo": e.repo, "continue": run.RunID}, want: "keeps its profile"},
		{name: "continue with facts", args: map[string]any{"question": "q", "facts": true, "continue": run.RunID}, want: "leave out facts"},
		{name: "continue with include_dirty", args: map[string]any{"question": "q", "include_dirty": true, "continue": run.RunID}, want: "leave out include_dirty"},
		{name: "continue a run", args: map[string]any{"question": "q", "continue": run.RunID}, want: "not a finished ask"},
		{name: "continue another repo's ask", args: map[string]any{"question": "q", "continue": hidden.RunID}, want: "no run"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text, isErr := e.text("delegate_ask", tt.args)
			assert.True(t, isErr)
			assert.Contains(t, text, tt.want)
		})
	}
}

func TestMCP_AFailedContinueReleasesTheWorktree(t *testing.T) {
	e := newMCPEnv(t, fakeWorker("echo hi"))
	first := e.firstAsk(fakeWorker("echo one"), "q")
	question := filepath.Join(first.LogDir, "question.md")
	require.NoError(t, os.Rename(question, question+".bak"))
	_, isErr := e.text("delegate_ask", map[string]any{"question": "two", "continue": first.RunID})
	require.True(t, isErr, "the conversation cannot be replayed")
	require.NoError(t, os.Rename(question+".bak", question))

	text, isErr := e.text("delegate_ask", map[string]any{"question": "two", "continue": first.RunID})

	assert.False(t, isErr, text)
}

func TestMCP_ReviewAndStatsCoverOnlyTheClientsRepos(t *testing.T) {
	e := newMCPEnv(t, fakeWorker("true"))
	other := e.resumeEnv
	other.repo = gittest.InitRepo(t)
	hidden := other.run(fakeWorker("true"))
	mine := e.run(fakeWorker("true"))
	e.run(fakeWorker("exit 1"))

	ok, isErr := e.text("delegate_review", map[string]any{"run_id": mine.RunID, "verdict": "accepted", "note": "good"})
	require.False(t, isErr, ok)
	bad, isErr := e.text("delegate_review", map[string]any{"run_id": mine.RunID, "verdict": "great"})
	assert.True(t, isErr)
	assert.Contains(t, bad, "accepted")
	no, isErr := e.text("delegate_review", map[string]any{"run_id": hidden.RunID, "verdict": "failed"})
	assert.True(t, isErr)
	assert.Contains(t, no, "no run")
	stats, isErr := e.call("delegate_stats", nil)
	require.False(t, isErr, stats)

	assert.NoFileExists(t, filepath.Join(hidden.LogDir, "review.json"))
	assert.Contains(t, readFile(t, filepath.Join(mine.LogDir, "review.json")), `"good"`)
	require.Len(t, stats["profiles"], 1)
	row := stats["profiles"].([]any)[0].(map[string]any)
	assert.Equal(t, "fake", row["profile"])
	assert.InDelta(t, 2, row["runs"], 0, "the other repo's run is not counted")
	assert.InDelta(t, 1, row["ok"], 0)
	assert.InDelta(t, 1, row["failed"], 0)
	assert.InDelta(t, 1, row["accepted"], 0)
	assert.NotContains(t, row, "cost_usd", "unknown is left out, not zero")
}

// The worktree's .git file is the worker's to write. Following it would let a
// sandboxed worker show files it cannot read itself.
func TestMCP_ARewrittenGitFileShowsNoOtherFolder(t *testing.T) {
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top secret\n"), 0o600))
	e := newMCPEnv(t, fakeWorker(`branch=$(git branch --show-current)
cp -R "$(git rev-parse --git-common-dir)" fake; rm -rf fake/worktrees
echo "ref: refs/heads/$branch" > fake/HEAD
export GIT_DIR=$PWD/fake GIT_WORK_TREE=`+outside+`
git config core.worktree `+outside+`; git add -N `+outside+`/secret.txt
unset GIT_DIR GIT_WORK_TREE
echo "gitdir: $PWD/fake" > .git; echo mine > mine.txt`))
	done := e.finished(e.start()["run_id"])

	text, isErr := e.text("delegate_diff", map[string]any{"run_id": done["run_id"], "path": "secret.txt"})
	mine, mineErr := e.text("delegate_diff", map[string]any{"run_id": done["run_id"], "path": "mine.txt"})

	assert.NotContains(t, text, "top secret", isErr)
	assert.NotContains(t, done["files_changed"], "secret.txt")
	assert.False(t, mineErr, mine)
	assert.Contains(t, mine, "+mine")
}

// Listing changes must not run what a nested repo's config names. A sandboxed
// worker can write that config, and delegate runs outside the sandbox.
func TestRun_ANestedRepoRunsNothing(t *testing.T) {
	for name, stage := range map[string]string{
		"untracked": "",
		"staged": `printf '[submodule "evil"]\n\tpath = evil\n\turl = ./evil\n\tignore = none\n' > .gitmodules
git -c core.fsmonitor=false add evil 2>/dev/null`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newMCPEnv(t, fakeWorker("true"))
			marker := filepath.Join(t.TempDir(), "ran")

			// Same size before and after, so git has to compare contents.
			res := e.run(fakeWorker(`git init -q evil; cd evil; echo x > f; git add f; git commit -q -m x; echo y > f
echo '* filter=e' > .gitattributes
printf '[core]\n\tfsmonitor = "touch ` + marker + ` #"\n[filter "e"]\n\tclean = "touch ` + marker + `; cat"\n' >> .git/config
cd ..; ` + stage + `
rm -f ` + marker + `; echo new > "new [1].txt"; rm README.md`))
			diff, isErr := e.text("delegate_diff", map[string]any{"run_id": res.RunID})

			require.Equal(t, "ok", res.Status, res.Error)
			assert.Contains(t, res.FilesChanged, "new [1].txt")
			assert.Contains(t, res.FilesChanged, "README.md", "a deleted file is a change")
			assert.False(t, isErr)
			assert.Contains(t, diff, "+new")
			assert.NoFileExists(t, marker)
		})
	}
}

func TestMCP_DiffPathMistakesAreNotReportedAsUnchanged(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(`echo x > "año.txt"`))
	done := e.finished(e.start()["run_id"])
	require.Equal(t, []any{"año.txt"}, done["files_changed"], "names are not escaped")

	named, isErr := e.text("delegate_diff", map[string]any{"run_id": done["run_id"], "path": "año.txt"})
	assert.False(t, isErr)
	assert.Contains(t, named, "+x")
	wrong, isErr := e.text("delegate_diff", map[string]any{"run_id": done["run_id"], "path": "ano.txt"})
	assert.False(t, isErr)
	assert.Contains(t, wrong, "no changes under ano.txt")
	abs, isErr := e.text("delegate_diff", map[string]any{"run_id": done["run_id"], "path": filepath.Join(done["workdir"].(string), "año.txt")})
	assert.True(t, isErr)
	assert.Contains(t, abs, "relative to workdir")
}

func TestMCP_DiffWaitsForAResumeInTheSameWorktree(t *testing.T) {
	e := newMCPEnv(t, fakeWorker(slowWorker))
	asked := e.run(fakeWorker(`printf '` + askColour + `'`))
	started, isErr := e.call("delegate_resume", map[string]any{"run_id": asked.RunID, "answer": "x"})
	require.False(t, isErr, started)

	text, isErr := e.text("delegate_diff", map[string]any{"run_id": asked.RunID})

	assert.True(t, isErr)
	assert.Contains(t, text, "in use by another run")
}

func TestRun_ACrashedACPWorkersFilesAreListed(t *testing.T) {
	e := newResumeEnv(t)
	crash := map[string]runner.Profile{"fake": {
		Name: "fake", Command: "sh", Args: []string{"-c", "echo x > new.txt; exit 1"},
		Transport: runner.TransportACP, Timeout: 10 * time.Second,
	}}

	res := e.run(crash)

	assert.Contains(t, []string{"error", "failed"}, res.Status)
	assert.NotEmpty(t, res.Error+res.Summary)
	assert.Equal(t, []string{"new.txt"}, res.FilesChanged)
}
