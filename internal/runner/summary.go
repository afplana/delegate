package runner

import "strings"

const (
	summaryOpenTag   = "<delegate-summary>"
	summaryCloseTag  = "</delegate-summary>"
	questionOpenTag  = "<delegate-question>"
	questionCloseTag = "</delegate-question>"

	// summaryTailLines is how much of the transcript the planner sees when
	// the worker skips the summary block.
	summaryTailLines = 20
)

// WorkerContract is prepended to every task prompt, whatever the CLI: the
// worker runs unattended, so nobody can answer a question, and its work is
// reviewed by the planner before anything leaves the worktree.
const WorkerContract = "You are a delegate worker: an agent running unattended on the plan below, " +
	"in a git worktree made for this task. Nobody will answer questions, so never ask one or wait for input. " +
	"Do what the plan makes unambiguous; when a choice that matters is unclear, do not guess: " +
	"leave that part undone and ask about it in the question block described at the end. " +
	"Stay inside the current directory. " +
	"Do not push, and do not start another delegate run.\n\n"

// AskContract is prepended to an ask's prompt: the agent is a reviewer of
// another agent's plan or idea, not a worker, and changes nothing.
const AskContract = "You are reviewing another agent's plan or idea, which follows. " +
	"Do not change any file and do not run commands that change state. " +
	"Read the code in this directory to check the claims it makes. " +
	"Challenge assumptions, name missing edge cases and failure modes, " +
	"propose simpler or cheaper alternatives, and say plainly what you agree with. " +
	"Answer in at most about 400 words, most important point first, as a numbered list. " +
	"Cite path:line for every claim about code.\n\n"

// FactsContract is prepended instead of AskContract to an `ask --facts`: the
// planner wants to know what the code says, so opinions only cost it tokens.
const FactsContract = "You are answering another agent's question about the code in this directory. The question follows. " +
	"Do not change any file and do not run commands that change state. " +
	"Read the code and answer only what is asked, as briefly as a complete answer allows. " +
	"Use the exact names from the code and cite path:line for every claim. " +
	"If the code does not contain the answer, or you could not check part of it, say so; never guess. " +
	"No introduction, no advice, no opinions, no list of what else you noticed.\n\n"

// DirtyNote follows the contract of an ask whose worktree has a copy of the
// planner's uncommitted work.
const DirtyNote = "The code in this directory includes the planner's uncommitted changes: `git diff HEAD` shows them. " +
	"They are staged only because this is a copy; that says nothing about the planner's checkout.\n\n"

// SummaryInstruction is appended to every task prompt so the worker ends its
// output with a block that ExtractSummary can find.
const SummaryInstruction = "\n\nWhen you are done, end your reply with a short report for a reviewer " +
	"(what you changed, what you did not do, anything uncertain), wrapped exactly like this:\n" +
	summaryOpenTag + "\n...your report...\n" + summaryCloseTag + "\n" +
	"If you left anything undone because a choice that matters was unclear, add one block " +
	"with every question for the planner, wrapped exactly like this:\n" +
	questionOpenTag + "\n...your questions...\n" + questionCloseTag + "\n"

// ExtractSummary returns the short report the planner reads instead of the
// worker's full transcript: the text inside <delegate-summary>...</delegate-summary>,
// or the last summaryTailLines lines when the worker did not write that block.
func ExtractSummary(output string) string {
	_, rest, found := strings.Cut(output, summaryOpenTag)
	if !found {
		return lastLines(output, summaryTailLines)
	}

	inside, _, _ := strings.Cut(rest, summaryCloseTag)
	return strings.TrimSpace(inside)
}

// lastLines returns the last n lines of s, trimmed of surrounding whitespace.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// ExtractQuestion returns what the worker asked the planner: the text inside
// <delegate-question>...</delegate-question>, or up to the end of the output
// when the block was never closed. An empty block is no question.
func ExtractQuestion(output string) (string, bool) {
	_, rest, found := strings.Cut(output, questionOpenTag)
	if !found {
		return "", false
	}
	inside, _, _ := strings.Cut(rest, questionCloseTag)
	question := strings.TrimSpace(inside)
	return question, question != ""
}
