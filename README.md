# delegate

Let your strongest model **plan and review**, and a cheaper agent CLI **do the typing**.

`delegate` hands a written plan to a worker agent CLI (Cursor, Claude Code with
Sonnet, ...), runs it in an **isolated git worktree**, and returns **one line of
JSON** instead of the worker's full transcript. The planner reads a few hundred
tokens, not tens of thousands.

It ships with a [Claude Code skill](skills/delegate/SKILL.md) that drives the whole
loop: Claude plans, delegates, reviews the diff, runs the tests and reports back.
You decide what happens next.

```
you ──▶ planner (e.g. Opus) ──plan.md──▶ delegate ──▶ worker CLI (cursor-agent / claude -p)
                ▲                            │               │ edits files in its own worktree
                └──── one line of JSON ◀──────┴───────────────┘
```

## Why

- **Cost:** the expensive model never reads the worker's transcript. It gets status,
  files changed, a diffstat and the worker's own short summary.
- **Safety:** every run gets its own worktree on branch `delegate/<run-id>`. Your
  checkout is untouched until you accept the change.
- **No lock-in:** a worker is just a CLI plus arguments (a *profile*). delegate does
  not know or care which model planned.

## Requirements

- Go 1.26+ (to install), `git`
- At least one worker CLI, logged in: [`cursor-agent`](https://cursor.com/cli) (default) or
  [`claude`](https://docs.anthropic.com/en/docs/claude-code)
- macOS or Linux

## Install

```bash
go install github.com/afplana/delegate/cmd/delegate@latest
delegate doctor
```

`go install` puts the binary in `$(go env GOPATH)/bin` (usually `~/go/bin`). If
`delegate` is not found in a new terminal, add that folder to your `PATH`:

```bash
echo 'export PATH="$HOME/go/bin:$PATH"' >> ~/.zshrc
```

`delegate doctor` should print no `FAIL` line. The skill line warns until you run
`delegate skill install` (below). The default profile's line warns `login not checked`
unless it is an ACP profile: check yourself that its CLI is logged in. For each ACP
profile, doctor checks the login without sending a prompt:

```
ok    git: /usr/bin/git
ok    state dir: /Users/you/.local/state/delegate
WARN  default profile: cursor: /Users/you/.local/bin/cursor-agent; login not checked
WARN  skill: /Users/you/.claude/skills/delegate/SKILL.md is missing or differs from this binary's; run delegate skill install
```

## Use it from Claude Code (recommended)

Install the skill. The binary embeds it, so the skill always matches the
binary you run:

```bash
delegate skill install
```

It writes a plain copy (never a symlink) to `~/.claude/skills/delegate/`, or
under `$CLAUDE_CONFIG_DIR` when set. Re-run it after upgrading delegate: an
untouched copy is upgraded, but a copy with edits delegate didn't make (or one
installed some other way) is left alone unless you pass `--force`.
`delegate doctor` warns when the installed skill differs from the binary's.

Then, in a repo on a feature branch with a clean working tree, ask Claude Code:

```
delegate add a test for the version command
delegate implement TICKET-123 with sonnet
```

Claude writes a self-contained plan, runs `delegate` in the background, reviews
the diff against the plan, runs your tests in the worktree, and reports:

```
Version test: ready to accept — cursor, 68 s, status ok
Changed: 1 file changed, 18 insertions(+) — cmd/delegate/version_test.go
Tests: go test -race ./... → pass · golangci-lint → 0 issues
Findings: none
Options: a) accept  b) fix it yourself  c) another round
```

It does **one round only**. There is no automatic fix loop; you pick the option.

## Use it directly

```bash
delegate run --task plan.md --repo . [--profile cursor|claude-sonnet|claude-haiku] [--timeout 30m] [--in-place] [--verify "go test ./..." ...] [--events] [--n 3]
```

The plan must have non-empty `# Goal`, `# Steps` and `# Acceptance criteria`
sections (any heading level, any case; headings inside code fences don't
count). Otherwise delegate refuses before creating a worktree:
`status: error`, `error: "plan missing sections: Steps, Acceptance criteria"`.

If the profile's CLI isn't installed, delegate also refuses up front and names
the profiles that are, e.g. `default profile "codex": command "codex" not on
PATH; installed profiles: claude-haiku, claude-sonnet, cursor; pass --profile
<name> or set default_profile in ~/.config/delegate/config.yaml`.

An optional `# Files` section lists what the worker may change: one entry per
line, or several backticked entries on one line (`` - `a.go`, `cmd/**` ``; text
outside the backticks is ignored). An entry is an exact path, `dir/` or `dir/**` for a
whole directory, or a one-segment glob like `internal/*_test.go`. Changed files
matching none of them land in `out_of_scope`. No `# Files` section, no check.

`"dirty": true` means the repo had uncommitted or untracked files when the run
started. A new worktree starts from `HEAD`, so the worker never saw them; with
`--in-place`, `files_changed` includes them. Commit first to avoid both.

Output (one line, pretty-printed here):

```json
{
  "run_id": "20261015-085020-f97f3b1c",
  "profile": "cursor",
  "repo": "~/src/delegate",
  "started_at": "2026-10-15T08:50:20Z",
  "status": "ok",
  "exit_code": 0,
  "duration_ms": 68134,
  "workdir": "~/.local/state/delegate/worktrees/20261015-085020-f97f3b1c",
  "branch": "delegate/20261015-085020-f97f3b1c",
  "base": "69d9d67…",
  "files_changed": ["cmd/delegate/version_test.go"],
  "diffstat": "1 file changed, 18 insertions(+)",
  "summary": "Added version_test.go only … acceptance criteria met.",
  "usage": {"input_tokens": 17070, "output_tokens": 412, "cache_read_tokens": 64, "cache_write_tokens": 0},
  "verify": [{"cmd": "go test ./...", "exit": 0, "tail": "ok  …/cmd/delegate 1.2s"}],
  "log_dir": "~/.local/state/delegate/runs/20261015-085020-f97f3b1c"
}
```

| `status` | Meaning | Exit code |
|---|---|---|
| `ok` | worker exited 0 | 0 |
| `needs_input` | worker exited 0 but asked a question in a `<delegate-question>` block (see `question`); the parts it was unsure about are not done | 1 |
| `failed` | worker exited non-zero (partial work is still in the worktree), or an ask got no answer (see `error`, e.g. the CLI's "not logged in" message) | 1 |
| `timeout` | worker was stopped, including its child processes | 1 |
| `error` | delegate itself could not run, or the run was canceled (see `error`; a canceled run still lists its changes) | 1 |

Bad flags print usage to stderr and exit 2. Full output lives in `log_dir`:
`prompt.md`, `stdout.log`, `stderr.log`, `result.json` (and `acp.jsonl` for ACP profiles).

The worker runs with `DELEGATE_RUN_ID=<run-id>` in its environment, and
`delegate run` refuses to start when that is set, so a worker can't start a
worker of its own. Your global `CLAUDE.md` can use it too, e.g. "if
`DELEGATE_RUN_ID` is set, you are a delegate worker: skip my personal workflow
rules".

Profiles can be added or tuned in `~/.config/delegate/config.yaml`; a repo can
set its own `default_profile` and timeouts in `.delegate.yaml`, but never what
runs. Format and rules: [design.md § Config](docs/design.md#config).

```yaml
# ~/.config/delegate/config.yaml
default_profile: claude-sonnet
profiles:
  cursor:
    timeout: 45m          # override one field, keep the rest
  my-agent:               # add a profile
    command: my-agent
    args: ["--headless"]
    prompt_via: stdin     # arg (default: replaces {prompt} in args) | stdin
    output: text          # text | claude-json | cursor-json | codex-json | agy-json
```

Both CLIs run with `--output-format json`: delegate takes the worker's reply
from it (for `summary` and `question`) and fills `usage` with token counts,
plus `cost_usd` for Claude (Cursor reports none). If the output isn't valid
JSON, e.g. the worker crashed early, the raw text is used and `usage` is left
out. Raw output stays in `stdout.log`.

**ACP workers.** A profile with `transport: acp` talks to its agent over the Agent
Client Protocol instead of parsing stdout, and returns the same JSON (plus
`stop_reason`; the message log is `acp.jsonl` in `log_dir`). `transport` and
`acp_meta` (sent as `_meta` on `session/new`) are user-file-only. No built-in ACP
profile ships yet: the adapter is not a standard install.

```yaml
# ~/.config/delegate/config.yaml
profiles:
  claude-acp:
    command: claude-agent-acp
    transport: acp
    timeout: 30m
    acp_mode: default
    acp_meta:
      claudeCode:
        options:
          model: sonnet
          settingSources: ["project"]
          extraArgs: {strict-mcp-config: null}
```

Install the adapter with `npm install -g @agentclientprotocol/claude-agent-acp`;
`delegate doctor` checks that it is on `PATH` and logged in.

`acp_mode: default` makes the Claude adapter ask before shell commands and file writes
(its default mode, `auto`, never asks). delegate answers every request from the
`permissions` policy in your user config (a repo file cannot set it): shell commands must
match an `allow` pattern and no `deny` pattern, compound commands (`;`, `&`, `|`,
redirects, `$(`) are always denied, and file edits outside the worktree are always
denied. Refusals are listed in the result as `denied`. `allow` defaults to the Claude
exec allow-list (`go *`, `make *`, `git commit *`, ...); setting it replaces that list.

```yaml
# ~/.config/delegate/config.yaml
permissions:
  allow: ["go *", "make *", "git status"]
  deny: ["git push *"]
```

Every prompt starts with a short worker contract (unattended, no questions,
stay in the worktree, no push) and the worker is told to end with a
`<delegate-summary>` block; that becomes
`summary`. If it does not, `summary` is the last 20 lines of its output.

`--verify "<cmd>"` (repeatable) runs a shell command in the workdir after the
worker exits, with the same timeout. Each one lands in `verify` with its exit
code and the last 30 lines of combined output (full output in
`verify-<n>.log`). Every command runs even if an earlier one fails. `status`
stays the worker's: a red check does not change it or delegate's exit code, so
read `verify` yourself. Without `--verify` the field is left out.

`--events` prints one JSON line per milestone on stderr while the worker runs
(`started`, `tool_call`, `plan`, `permission_denied`, `compaction`, `finished`),
so you can tell a slow run from a stuck one. stdout is unchanged. Exec profiles
print only `started` and `finished`. Example line:

```json
{"event":"tool_call","tool":"Read","kind":"read","file":"main.go","elapsed_s":12}
```

### Best of several runs: `--n` and a list of profiles

```bash
delegate run --task plan.md --repo . --n 3 --verify "go test ./..."
delegate run --task plan.md --repo . --profile codex,gemini,claude-haiku --verify "go test ./..."
```

Both run the same plan several times, each in its own worktree from the same commit, and print
one group line with the best run first. Up to 8 runs, three at a time. Every run costs its full
tokens. `--verify` is required, because delegate ranks by facts and never judges the code:

1. finished (`ok`) with a change; then runs that ask a question, changed nothing, failed or
   timed out, and last those that could not start
2. fewest failed `--verify` commands
3. fewest `out_of_scope` files
4. fewest changed lines; a change without lines, such as a binary file, goes last

`status` is `ok` only if the first run finished with a change and passed every check. Review
`runs[0]`. The others come without `summary` and `tail`; `delegate status <run_id>` prints all
of one. The group is called `best-of-<number of runs>`, so `delegate status best-of-3` prints the
newest one of that size, from any repo. Profiles that don't exist or aren't installed stop everything before the first
worker starts.

A small diff can still be the wrong one: passing the checks is not a review. Checks also run
at the same time, so they must not share a fixed port or a database.

### Accepting the work

The changes sit uncommitted in `workdir`. To bring them into your branch:

```bash
git -C <workdir> add <files_changed...>
git -C <workdir> commit -m "..."
git merge --ff-only <branch>        # or: git cherry-pick <base>..<branch>
git worktree remove <workdir> && git branch -d <branch>
```

## Commands

| Command | What it does |
|---|---|
| `delegate run` | run one task with one profile, or several times and ranked with `--n` or a list of profiles (above) |
| `delegate resume <run-id> --answer "..." [--verify cmd]... [--timeout d] [--events]` | answer a `needs_input` run: continues in the same worktree and branch, in the same agent session when the ACP agent can resume it (else a new session gets the full plan, question and answer). Prints one result line with `resumed_from`; `stats` counts the chain once. Example: `delegate resume 20261202-114802-69e0 --answer "use blue"` |
| `delegate ask (--question FILE \| --message TEXT) [--facts] [--include-dirty] [--profile p] [--repo dir] [--timeout d] [--events]`, `delegate ask --continue <run-id> (--question FILE \| --message TEXT)` | ask another model to challenge a plan or idea, or with `--facts` to answer a question about the code, read-only (see "Second opinion" below) |
| `delegate fan <manifest.yaml> [--parallel N] [--events]` | one feature across several repos: one run per slice, in parallel, one group result line (see "Several repos" below) |
| `delegate status <run-id\|group>` | print the stored result of a run, or the newest group result |
| `delegate review <run-id> accepted\|needs-fixes\|failed [note]` | record how the review of a run went (`runs/<id>/review.json`; a later verdict replaces it) |
| `delegate stats` | one row per profile: runs per status, accepted/reviewed, median tokens, total cost, tokens and cost per accepted run; lists run dirs it could not read |
| `delegate clean [--days 7] [--logs] [--yes]` | preview, then (with `--yes`) remove worktrees and merged `delegate/*` branches of runs older than N days; never forces, so worktrees with changes and unmerged branches are kept. `--logs` also removes old run logs (which `stats` reads), except those of worktrees that are still there |
| `delegate profiles` | list profiles and whether each binary is on `PATH` |
| `delegate doctor` | check git, the state dir, the default profile's binary, each ACP profile's login (no prompt sent); warn when the default profile's login is not checked (any but ACP) or the installed skill is stale |
| `delegate skill install [--force]` | copy the embedded Claude Code skill into `~/.claude/skills/delegate/` |
| `delegate hook read [--profile claude-haiku] [--max-lines 350]` | opt-in Claude Code hook that sends reads of large files to `delegate ask --facts` (see "Large-read hook" below) |
| `delegate mcp --root <dir>...` | serve delegate to an MCP client over stdin and stdout (see "From any MCP client" below) |
| `delegate version` | print the build version |

### Second opinion: `delegate ask`

`delegate ask --profile <p> --question plan.md` (or `--message "..."`; `--question -`
reads stdin) sends a plan or idea to another model as a read-only reviewer and
prints one JSON line with `"kind": "ask"` and the reviewer's reply in `answer`.
The reviewer runs in a new worktree of `--repo` (never in place, since exec
profiles can write), may read the code and run read-only commands, and every
edit is denied (listed in `denied`). `stats` does not count asks.

`delegate ask --continue <run-id> --message "..."` sends a follow-up in the same
conversation, in the same worktree and profile (`--profile` and `--repo` are
refused). An ACP profile resumes the agent session when it can; otherwise, and
for exec profiles, the prompt replays every earlier question and answer. The
result has `continued_from`. Only an ask with status `ok` can be continued.
An ask that ends with an empty answer is `failed`, with the reason in `error`; to retry
a follow-up, continue the last `ok` ask again.
Treat the answer as input, not a verdict.

`--facts` asks a plain question about the code instead: "which functions write to the
database?". The model answers only that, with exact names and `path:line`, and gives no
advice. Use it so that your main agent doesn't have to load large files. The result has
`"facts": true`, and follow-ups keep the mode (`--facts` is refused with `--continue`).
Read the code itself before you edit it: the answer can be wrong or incomplete.

```bash
delegate ask --facts --profile claude-haiku --message "Which functions take a lock, and which lock?"
```

The model sees the last commit only. If the repo has uncommitted or untracked files, delegate
says so on stderr and sets `"dirty": true`. If the question is about them, add
`--include-dirty`: the reviewer then works on a copy of your files as they are now, and can
see what is new with `git diff HEAD`. Your checkout and staging area don't change.

- Untracked files go to the model too, unless git ignores them. Check `git status` for secrets.
- Files inside submodules and nested repos are not copied, and files you marked
  `assume-unchanged` or `skip-worktree` are copied as git last recorded them.
- The result has `snapshot`, the git tree of the copy, and `files_changed` has only what the
  reviewer changed. `clean` removes the copy, unless something in it changed.

A follow-up works in the same worktree, so it doesn't see what you changed since: start a new
ask for that.

### Large-read hook: `delegate hook read`

Claude Code can forget to use `--facts` and load a large file anyway. This opt-in
[hook](https://code.claude.com/docs/en/hooks) stops that: when Claude reads a whole file of
more than 350 lines, the read is denied and Claude gets the `delegate ask --facts` command
to use instead. To turn it on, add this to `~/.claude/settings.json` (or merge it into the
`hooks` you have):

```json
{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Read",
        "hooks": [
          { "type": "command", "command": "delegate hook read || exit 1", "timeout": 10 }
        ]
      }
    ]
  }
}
```

To turn it off, remove it again. Keep the `|| exit 1`: exit code 2 blocks a read, and that is
what a delegate without this command returns. If Claude Code reports that it can't find
`delegate`, use the full path (`which delegate`).

Claude can always read a part of the file, with `offset` and `limit`, and that is enough to
edit it. These are never blocked either:

- files that the reader would not see as they are on disk: uncommitted changes, untracked or
  ignored files, files with a git filter or encoding, files outside a git repo;
- binary files, PDFs, notebooks, and files over 10 MB;
- reads by a delegate worker, which can't start another delegate;
- any read, when the profile's CLI is missing or the hook fails.

`--profile` chooses the model Claude is told to ask, and `--max-lines` the limit. The model
gets the code it reads, so choose a profile you may send that code to. Files read in the
shell (`cat`, `sed`) are not covered.

Every ask leaves a worktree behind; `delegate clean` removes the old ones.

### Several repos: `delegate fan`

`delegate fan manifest.yaml [--parallel N] [--events]` runs one feature across
repos. Each slice is a normal `delegate run` in its own repo and worktree; the
slices run in parallel and delegate prints one group line.

```yaml
group: add-route-fees          # required, [a-z0-9-]+
contract: contracts/fee.md     # optional: shared by every slice; relative to the manifest
parallel: 3                    # optional, default 3, 1..8 (--parallel overrides)
slices:
  - repo: ../service-a         # relative to the manifest, absolute, or ~/...
    plan: a.md                 # relative to the manifest
    profile: claude-sonnet     # optional (default profile)
    verify: ["make test"]      # optional
    timeout: 45m               # optional
  - repo: ../service-b
    plan: b.md
```

The contract text is added to every slice's prompt (not to its `plan.md`) under
`# Shared contract`; workers are told not to change it and to ask if it is
wrong. Slices are **independent**: there is no ordering or dependency between
them. If repo B needs what A builds, run two fans in order and merge A before
the second one, because every worktree starts from its repo's `HEAD`.

Before any worktree exists delegate checks every slice (plan sections, profile
and its CLI, repo is a git repo, no repo listed twice). One bad slice stops the
whole fan: status `error`, `error` lists every problem, `runs` is empty.

```json
{"group":"add-route-fees","status":"ok","runs":[{"run_id":"...","group":"add-route-fees","status":"ok"}],"duration_ms":91234}
```

`runs` holds the usual result of each slice, in manifest order. `status` is
`error` if any run errored; else `ok` only if every run is `ok` and every verify
command exited 0; else `needs_input` if any run asks a question (answer it with
`delegate resume <run_id>`); else `failed`. Exit code 0 for `ok`, 1 otherwise.
Review and accept each run as usual. Ctrl-C stops every running slice.

### Reading a stored result: `delegate status`

`delegate status <run-id|group>` prints a stored result on one line: a run's
`result.json`, or the newest group line of that group name
(`groups/<group>-<first run id>/group.json` in the state dir). An unknown id
prints `no run or group "x"` and exits 1.

### From any MCP client: `delegate mcp`

`delegate mcp` lets an MCP client (Codex, Cursor, Claude Desktop, ...) hand plans to
workers. The client starts it; `--root` says which folders' repositories it may use:

```bash
codex mcp add delegate -- delegate mcp --root ~/src
```

```bash
claude mcp add --scope user delegate -- delegate mcp --root ~/src
```

In a JSON config, use absolute paths, because desktop apps don't read your shell's `PATH`:

```json
{"mcpServers": {"delegate": {
  "command": "/Users/me/go/bin/delegate",
  "args": ["mcp", "--root", "/Users/me/src"],
  "env": {"PATH": "/Users/me/.local/bin:/opt/homebrew/bin:/usr/bin:/bin"}
}}}
```

| Tool | What it does |
|---|---|
| `delegate_run` | start a worker on a plan (as text) in a new worktree of `repo`; returns a `run_id` at once |
| `delegate_status` | a run's state or result; `wait_seconds` (up to 50) waits for it; without `run_id`, the running runs |
| `delegate_cancel` | stop a run and return what it changed so far |
| `delegate_resume` | answer the question of a `needs_input` run |
| `delegate_diff` | what a finished run changed, in pages when it is long |
| `delegate_ask` | a second opinion from another model, or with `facts` an answer about the code, in its own worktree; `continue` sends a follow-up |
| `delegate_review` | record the verdict on a run |
| `delegate_stats` | compare profiles over the past runs in the allowed repositories |
| `delegate_profiles` | the profiles you configured, and which are installed |

- Runs stop when the client closes the connection; their changes stay in the worktree
  and the result is saved. At most 8 run at once, each for at most 4 hours.
- `--verify`, `--in-place`, `clean` and the config are not available to the client.
- **`--root` is not a sandbox.** It limits which repositories a client can name. The
  worker itself is an agent with your user's rights and its profile's permissions.
- If you also use the client as a worker (a `codex` profile, for example), start that
  profile without MCP servers, so a worker can't start workers.
- The config file is read when the server starts: restart the client after a change.

## Profiles

| Profile | Command | Notes |
|---|---|---|
| `cursor` (default) | `cursor-agent -p --trust --output-format json` | Reports tokens, no cost. No `--force`, so it also works where an admin disabled "Run Everything". Shell commands may be restricted; the planner runs the tests. |
| `claude-sonnet` | `claude -p --model sonnet --permission-mode acceptEdits --setting-sources project --strict-mcp-config --allowedTools <list>` | Your personal Claude settings (output style, hooks) and MCP servers are not loaded; the repo's own settings are. Your global `CLAUDE.md` still is. Edits are allowed, plus `go`, `gofmt`, `make`, `golangci-lint`, `gotestsum`, `which` and `git add/commit/status/diff`. Anything else that would prompt is denied (`git push` included). Claude's "sensitive file" guard (e.g. `.pre-commit-config.yaml`) cannot be lifted by an allow rule: write those files yourself before delegating. |
| `claude-haiku` | `claude -p --model haiku ...` (same args as `claude-sonnet`) | Same permissions as `claude-sonnet`. For fully specified, mechanical work: renames, sweeps, exact edits. |

All three get the prompt on stdin, so plan size has no argv limit, and time out after 30
minutes by default. Custom profiles: see the config file above.

### Codex

Codex is not built in. To use it, log in with `codex login` and add these profiles:

```yaml
# ~/.config/delegate/config.yaml
profiles:
  codex:
    command: codex
    args: ["exec", "--json", "--ignore-user-config", "--sandbox", "workspace-write", "--color", "never", "-"]
    prompt_via: stdin
    output: codex-json
    timeout: 30m

  codex-ask:
    command: codex
    args: ["exec", "--json", "--ignore-user-config", "--sandbox", "read-only", "--color", "never", "-"]
    prompt_via: stdin
    output: codex-json
    timeout: 15m
```

`codex` is for `delegate run`: the commands it runs can write in the worktree and in temporary
folders, and have no network. `codex-ask` is for `delegate ask`: its commands can't write at
all. That sandbox covers commands only: Codex can still search the web with its own tool, and
it saves its sessions in `~/.codex` unless you add `"--ephemeral"`. `--ignore-user-config`
keeps your own Codex settings and MCP servers out, so Codex uses its default model; add
`"-m", "<model>"` to choose one.

`output: codex-json` needs `--json` in `args`. It fills `usage`, without a cost, because Codex
reports none. Codex also reports no tokens for a run that failed or was stopped, for example at
your usage limit, so the token numbers in `delegate stats` leave those runs out. Profiles with `output: text` from an
earlier version still work, without `usage`.

### Gemini

Gemini works through the [Antigravity CLI](https://antigravity.google/docs/getting-started/?tab=cli), `agy`. Log in
with `agy login` and add these profiles:

```yaml
# ~/.config/delegate/config.yaml
profiles:
  gemini:
    command: agy
    args: ["--no-server", "--disable-slash-commands", "--mode", "accept-edits", "--sandbox",
           "--settings", '{"toolPermission":"proceed-in-sandbox","enableTerminalSandbox":true,"permissions":{"deny":["mcp(*)","unsandboxed(*)"]}}',
           "--output-format", "json", "--print", "{prompt}"]
    output: agy-json
    timeout: 30m

  gemini-ask:
    command: agy
    args: ["--no-server", "--disable-slash-commands", "--sandbox",
           "--settings", '{"agentMode":"","toolPermission":"proceed-in-sandbox","enableTerminalSandbox":true,"permissions":{"deny":["write_file(*)","mcp(*)","unsandboxed(*)"]}}',
           "--output-format", "json", "--print", "{prompt}"]
    output: agy-json
    timeout: 15m
```

`gemini` is for `delegate run`: it edits files in the worktree, and the commands it runs are
sandboxed, without network. `gemini-ask` is for `delegate ask`: it can't write files. Add
`"--model", "<name>"` to choose a model (`agy models` lists them).

`agy` can't ask for permission here. When it needs one, for example to read a file outside the
worktree, it stops and still reports success. With `output: agy-json` delegate notices that,
lists the action in `denied` and lets the agent finish without it, up to 5 times. It never
grants a permission. Without a complete answer after that, the run is `failed`.

## Limitations

- New worktrees start from `HEAD`: **commit first**, or uncommitted changes are invisible to the worker.
- `--in-place` works in your checkout instead (refused on `main`/`master`). Use it only with a
  worker you trust: it can change your repo's git config, which can name programs to run.
- No progress output while the worker runs.
- Git filters from your config (`filter.<name>.clean`, for example) run in the checkout you
  started from, so a filter script inside the repo is your version, not the worker's. Git that
  you run yourself in a worker's worktree, `git diff` included, still runs the worker's version:
  if your filters are scripts in the repo, look at `files_changed` for them first.
- Uncommitted edits inside a submodule are not listed in `files_changed` or the diff: looking
  for them would run programs that the submodule's git config names. New commits in it are listed.
- `--verify` commands run with your rights, outside the worker's sandbox, and usually run code
  the worker wrote (its tests, for example). Leave them out for a worker you don't trust.
- The error "`.git` was changed" means that git in that worktree could run programs the worker
  chose. Don't run git there; the message says how to repair it.
- A process that a worker leaves running after its run can still change the worktree, also while
  you review or `clean` it. Stop such processes first if you don't trust the worker.
- Worktrees and logs accumulate under `~/.local/state/delegate/` until you remove them.

## Develop

```bash
make setup   # once: install pre-commit hooks (golangci-lint + secret scan)
make watch   # tests on every save
make check   # tests + lint + secret scan, same as CI
make install # build and install with the current commit as version
```

Design and contracts: [docs/design.md](docs/design.md). What is next, as pick-up
cards: [docs/roadmap.md](docs/roadmap.md). Conventions and the rules that must not
regress, for people and coding agents: [AGENTS.md](AGENTS.md).

## License

MIT
