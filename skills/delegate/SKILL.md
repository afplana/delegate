---
name: delegate
description: >-
  Plan a coding task yourself, hand the plan to a cheaper worker agent CLI
  (Cursor, Claude Sonnet, ...) through the `delegate` CLI, then review the
  worker's diff, run the tests and report back — exactly one round, no
  auto-fix loop. Use when the user says "delegate", "delegate TICKET-123",
  "have cursor/sonnet implement this", "hand this plan to a worker", or asks
  to implement something cheaply with a worker agent while you plan and review.
---

# delegate — plan, hand off, review, report

You are the **planner and reviewer**. A worker agent does the typing.
`delegate` runs the worker in an isolated git worktree and prints **one line of
JSON**. You never read the worker's full transcript unless something went wrong.

One round only: plan → delegate → review → report. **Never** start a second
worker round or fix the worker's code yourself unless the user asks for it.
The user decides what happens with the result.

## 0. Preflight (30 seconds)

1. `delegate version` — if not found: tell the user to run `make install` in the
   delegate repo (or `go install github.com/afplana/delegate/cmd/delegate@latest`)
   and stop.
2. `git -C <repo> status --porcelain` — the worktree starts from **HEAD**, so
   uncommitted changes are **not** visible to the worker. If the repo is dirty,
   tell the user and ask: commit first, or run with `--in-place` (only on a
   feature branch; delegate refuses `main`/`master`).

## 1. Plan

Gather context the way you normally would: the ticket (via whatever tracker
connector is available), the code paths involved, the repo's conventions
(`AGENTS.md`, `CLAUDE.md`, `CONTRIBUTING.md`, lint config).

The worker has **none of your context**. Write a self-contained plan file to
your scratchpad (or `$TMPDIR`), named `delegate-<ticket-or-slug>.md`:

```markdown
# Goal
One or two sentences: the behaviour that must exist when done.

# Context
- Repo conventions the worker must follow (test framework, lint, naming).
- Relevant code as `path:start-end — why it matters`, one per line. The
  worker reads the files itself, so don't paste code it will re-read. Paste a
  few lines only when the worker must not read past them (one function in a
  huge file).

# Steps
1. Concrete, ordered edits. Name files and functions.
2. ...

# Acceptance criteria
- Exact commands that must pass, e.g. `go test -race ./...`, `make lint`.
- Observable behaviour, e.g. "`Foo("")` returns ErrEmpty".

# Files
- `path/to/file.go`, `path/to/dir/**`, `path/*_test.go` — everything the
  worker may change. delegate lists any other changed file in `out_of_scope`.

# Constraints
- Do not commit. Do not push. Do not add dependencies unless listed here.
- Do not touch: <files or areas out of scope>.
```

`Goal`, `Steps` and `Acceptance criteria` are required and must not be empty:
`delegate run` refuses the plan otherwise. The other sections are optional, but
always fill `# Files` when you know the scope.

Keep it as short as it can be while staying unambiguous. Ambiguity is the main
reason workers drift. Do not add a worker contract ("don't ask questions, stay
in the worktree") or the summary-block instruction: `delegate` adds both.

## 2. Delegate

Pick the profile: `cursor` (default), `claude-sonnet`, or `claude-haiku` for
fully specified, mechanical work (renames, sweeps, exact edits). Use what the
user named; otherwise the default.

Run it with the Bash tool **in the background** (`run_in_background: true`):
a worker can take up to 30 minutes and a foreground Bash call times out at 10.

```bash
delegate run --task <plan-file> --repo <repo> --profile <profile> \
  --verify "<acceptance command 1>" --verify "<acceptance command 2>"
```

Pass every command from the plan's acceptance criteria as a `--verify` (one
flag each). Optional flags: `--timeout 45m` (default 30m), `--in-place`,
`--events` (progress lines as JSON on stderr; read the tail of the background
output only when a run looks stuck, never poll it).

Wait for the completion notification, then read the single JSON line:

| Field | Use it for |
|---|---|
| `status` | `ok` / `needs_input` (worker asked something — see `question`) / `failed` (non-zero exit, or the agent stopped without finishing — see `error`) / `timeout` / `error` (delegate itself failed — see `error`) |
| `workdir`, `branch`, `base` | where the work is, and the commit it started from |
| `files_changed`, `diffstat` | scope check before reading any code |
| `dirty` | the repo had uncommitted files: the worker didn't see them (worktree), or `files_changed` includes them (`--in-place`). Say so in the report |
| `out_of_scope` | changed files outside the plan's `# Files`; review these first. Absent when everything is in scope or the plan had no `# Files` |
| `summary` | the worker's own report (or the last 20 lines if it skipped the block) |
| `usage` | worker tokens (and `cost_usd` for Claude); mention them in the report. Absent if the CLI output couldn't be parsed |
| `verify` | per `--verify` command: `exit` and the last 30 lines in `tail` (full output in `verify-<n>.log`). Independent of `status` |
| `log_dir` | `prompt.md`, `stdout.log`, `stderr.log`, `result.json` — read only when needed |

- `error`: report the `error` text and stop. Nothing ran or nothing was diffed.
  Exception: `... .git was changed ...` means the worker finished, but git in
  `workdir` could now run programs it chose. Don't run git or any command there;
  report it to the user as suspicious.
  Exception: `canceled ...` means someone stopped the run. What the worker had
  done is in `workdir` and `files_changed`; it is unfinished or unverified.
  Exception: `plan missing sections: ...` is your own plan's fault. Add the
  sections and run again without asking.
  Exception: `... not on PATH; installed profiles: ...` means that CLI isn't
  installed here. Don't pick another one yourself (cost, model and permissions
  differ): ask the user which of the listed installed profiles to use, with
  your recommendation, then run again with `--profile`. Nothing was created.
- `timeout` or `failed`: still review — partial work may be useful. Read the
  tail of `stderr.log` before guessing why.
- `needs_input`: the worker stopped short on purpose; `question` says why.
  Review what it did as usual. Answer from the code or the ticket if you can
  and say so in the report; a product or business choice goes to the user.
  Answer with `delegate resume <run_id> --answer "..."` (§ 5, "Another
  round"): it continues in the same worktree, with one answer per call.

## Second opinion

When you want a plan or an idea challenged before you commit to it, ask another
model: `delegate ask --profile <other> --question <file>` (the profile should
not be the model that wrote the plan). It runs read-only in its own worktree
and prints one JSON line; read `answer`. Any status but `ok` means there is no
usable opinion: say so with the reason in `error` (e.g. the CLI is not logged
in), or the status if there is none, and never report it as agreement. If a point is wrong, push back with
`delegate ask --continue <run_id> --message "..."`, citing the code that shows
it. Then decide yourself: the answer is input, never a verdict.

The reviewer sees the last commit only. When the question is about work that is
not committed, add `--include-dirty`, after checking with `git status` that no
untracked file holds secrets: it goes to that model too. If the result has
`"dirty": true` without `snapshot`, uncommitted changes were left out: say so,
and don't trust the answer for them.

## Reading large files cheaply

To learn something from large files without loading them, ask a cheap model:
`delegate ask --facts --profile claude-haiku --message "Which functions write to
the database?"`. The answer has only facts, with `path:line`; `--continue` works
as above. Use it when the files are long and the question can be stated exactly.
Read the code yourself when the files are small, and for debugging,
architecture or safety-critical code. Always read the real lines before you
edit them or build on a claim that matters.

If a `Read` is denied with a `delegate ask --facts` command, the user has turned on
delegate's large-read hook. Run that command with your question in it, or call `Read` with
`offset` and `limit` when you need the text itself. Don't get around it with `cat`.

## Several tries at one plan

Only when the user asks for it, since every try costs a full run: `delegate run --n 3 ...` (one
profile) or `--profile a,b,c` (one run each), with the plan's acceptance commands as `--verify`
(required). It prints one group line with `runs` ranked best first by checks, scope and diff
size. Review `runs[0]` as usual (§ 3): first place means it passed the checks, not that it is
right. If it has a real problem, look at `runs[1]` before you report
(`delegate status <run_id>` has its `summary` and `tail`). It still counts as one round.

## Several repos

When one feature spans repos, write the shared contract first (the API, event
or schema every repo builds against), then one plan per repo, then a manifest
(see the README, "Several repos") and run `delegate fan manifest.yaml`. It
prints one group line; read `status` and each entry of `runs`, and review every
run as usual (§ 3). Slices are independent: if repo B needs what A builds,
accept and merge A first, then run a second fan. Answer a `needs_input` slice
with `delegate resume <run_id> --answer "..."`. `delegate status <run_id|group>`
prints a stored result again.

## 3. Review

1. Diff against the start commit (delegate makes new files visible to diff):
   `git -C <workdir> diff --ignore-submodules=dirty --submodule=short <base>`
2. Check it against the plan, not against taste:
   - Every acceptance criterion met?
   - Files outside the plan touched? Tests deleted, skipped or weakened?
   - Hardcoded values, swallowed errors, secrets, debug leftovers?
   - Repo conventions followed (imports, test style, naming)?
3. Run the acceptance commands **in the workdir** and keep the real output.
   Never claim tests pass without having just run them. If `verify` already
   shows a non-zero `exit`, start from its `tail`: the run is not accepted as
   is, so skip the line-by-line style review and report the failure.

## 4. Report

Lead with the verdict, then evidence. Keep it short:

```markdown
**<ticket>: <ready to accept | needs fixes | failed>** — profile <p>, <duration>, status <status>

**Changed:** <diffstat> — <files>
**Tests:** `<command>` → <pass/fail, with the failing line if any>

**Findings** (most severe first, file:line):
1. blocker — ...
2. should-fix — ...

**Worker said:** <one or two lines from summary>

**Options:**
a) Accept — I bring the changes into your branch.
b) You fix the findings yourself in <workdir>.
c) Another delegate round with a follow-up plan for the findings.
```

Then stop and wait. Do not pick an option for the user.

## 5. After the user decides

Record the outcome first, so `delegate stats` can compare profiles:
`delegate review <run_id> accepted|needs-fixes|failed "<one-line reason>"`.

- **Accept**: commit in the worktree (stage the `files_changed` paths, not
  `-A`), then bring it over. Show the commands first:
  ```bash
  git -C <workdir> add <files_changed...>
  git -C <workdir> commit -m "<message following the repo's convention>"
  ```
  - If the user's branch is still at `base` (`git -C <repo> rev-parse HEAD`
    equals `base`), fast-forward. The commit keeps its SHA:
    `git -C <repo> merge --ff-only <branch>`
  - Otherwise cherry-pick: `git -C <repo> cherry-pick <base>..<branch>`
- **Cleanup** (deletes the worktree and its branch — confirm first):
  ```bash
  git -C <repo> worktree remove <workdir>
  git -C <repo> branch -d <branch>
  ```
  After a cherry-pick, `-d` refuses because the SHAs differ. Prove the work
  landed with `git -C <repo> cherry -v HEAD <branch>`: every line starting
  with `-` is already in. Only then use `-D`, or ask the user to run it if a
  hook blocks force-deletes.
- **Old runs** pile up as worktrees (hundreds of MB). Suggest
  `delegate clean` (a preview) when the user asks; only run `--yes` on their OK.
- **Answering a `needs_input` run**: run `delegate resume <run_id> --answer "..."`
  instead of writing a new plan. It continues in the same worktree and branch
  and returns one result (with `resumed_from`); each run can be resumed once,
  and a resumed run that asks again is resumed with its own `run_id`. Only on
  the user's choice, as for any round; one answer per call.
- **Another round** (fixes after a review): write a new plan containing only the findings to fix, and
  run `delegate run` again with `--repo <workdir> --in-place`, so it builds on
  the same branch.
