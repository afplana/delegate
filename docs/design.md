# delegate — design

## Goal

Let a strong "planner" model hand a written plan to a cheaper "worker" agent CLI,
and get back a **compact, structured result** instead of the worker's full transcript.

`delegate` is role-agnostic: it does not know or care who planned the task.
It runs one task with one configured **profile** and reports what happened.
Plan with Opus and code with Sonnet, plan with Opus and code with Cursor — same tool.

## Non-goals

- Planning, reviewing or judging the work. The caller does that.
- Retrying or looping. One task in, one result out. Fix-up rounds are the caller's decision.
- Storing credentials. Each backend CLI uses its own login.

## Concepts

| Term | Meaning |
|---|---|
| **Profile** | How to invoke one agent CLI: command, args, how the prompt is passed, timeout. Pure config. |
| **Task** | The prompt (usually a plan file) plus the directory to work in. |
| **Run** | One execution of a task with a profile. Has an ID, a log dir, and a result. |
| **Result** | The compact JSON contract returned to the caller. |

## CLI surface

```
delegate run --task plan.md [--profile claude-sonnet] [--repo .] [--in-place] [--timeout 30m] [--verify <cmd>]... [--events]   # v1
delegate run --task plan.md (--n N|--profile a,b,c) --verify <cmd>... [...]               # #42: several runs of one plan, ranked
delegate resume <run-id> --answer "..." [--verify <cmd>]... [--timeout 30m] [--events]    # card 32: answer a needs_input run in the same worktree
delegate ask (--question FILE|--message TEXT) [--facts] [--include-dirty] [--profile p] [--repo .] [--timeout d] [--events]   # #38: read-only second opinion
delegate ask --continue <run-id> (--question FILE|--message TEXT) [--timeout d] [--events]        # follow-up in the same conversation
delegate fan <manifest.yaml> [--parallel N] [--events]                                    # #39: one run per repo, in parallel, one group result
delegate status <run-id|group>                                                            # print a stored run or group result
delegate review <run-id> accepted|needs-fixes|failed [note...]                            # writes runs/<id>/review.json
delegate stats                                                                            # per-profile runs, statuses, accept rate, median tokens, cost, tokens/cost per accepted run
delegate clean [--days 7] [--logs] [--yes]                                                # preview by default; never --force / -D
delegate mcp --root <dir> [--root <dir>]...                                               # #40: MCP server on stdin/stdout
delegate version                                                                          # v1
delegate profiles                                                                         # v1: list profiles and whether their binary is on PATH
delegate doctor                                                                           # check git, state dir, default profile's binary, each ACP profile's login (no prompt sent); WARN on an unchecked login or a stale skill
delegate hook read [--profile p] [--max-lines N]   # #62: Claude Code PreToolUse hook, opt-in
delegate skill install [--force]                                                          # copy the embedded skill into ~/.claude/skills (copy, never symlink)
```

Exit codes: 0 = status ok, 1 = any other status (JSON still printed), 2 = bad flags (usage on stderr).

## Config

The `cursor` (default), `claude-sonnet` and `claude-haiku` profiles are built in (`internal/config`).
Two optional files are merged over them, in this order:

1. **User file** `$XDG_CONFIG_HOME/delegate/config.yaml` (else `~/.config/delegate/config.yaml`).
   Trusted: may add profiles and set `command`, `args`, `timeout`, `output`, `prompt_via`,
   `default_profile`.
2. **Repo file** `<repo root>/.delegate.yaml`. Not trusted to choose what runs (a cloned repo
   could otherwise run any program): only `default_profile` and the `timeout` of existing
   profiles. Any other key is an error naming the file and key.

A file can override one field of a profile and keep the rest. Unknown keys, bad durations,
an unknown `output` or `prompt_via`, a new profile without `command`, an `arg` profile without
`{prompt}`, a `stdin` profile with `{prompt}` and an unknown `default_profile` are errors
naming the file. `output` picks the stdout parser:
`text` (default for new profiles), `claude-json`, `cursor-json`, `codex-json`, `agy-json`.

```yaml
default_profile: cursor
profiles:
  cursor:
    command: cursor-agent
    args: ["-p", "--trust", "--output-format", "json"]   # parsed: reply + token usage
    prompt_via: stdin
    timeout: 30m
  claude-sonnet:
    command: claude
    # --allowedTools is variadic, so it stays last
    # project-only settings and no MCP keep the user's personal setup out
    args: ["-p", "--model", "sonnet", "--permission-mode", "acceptEdits",
           "--setting-sources", "project", "--strict-mcp-config",
           "--allowedTools", "Bash(go *)", "Bash(make *)", "Bash(git commit *)", "..."]
    prompt_via: stdin
    timeout: 30m
```

`prompt_via` says how the prompt reaches the worker: `arg` (default for new profiles) replaces
`{prompt}` in `args`; `stdin` writes it to the worker's stdin. The built-ins use `stdin`
(verified 2026-11-10: `cursor-agent -p` and `claude -p` both read it) because the prompt
(contract + plan) has no size limit there: Linux refuses one argument over 128 KiB and macOS
caps argv plus env at 1 MiB. A 2 MiB plan ran through delegate this way. It also keeps the
prompt out of `ps`. Arg profiles get an empty stdin, so a worker that reads it never blocks.

Codex and Gemini have no built-in profile. The README has Codex profiles to copy (issue #52),
run for real with codex-cli 0.180.0 on 2027-01-01:

- `codex` (`--sandbox workspace-write`): fixed a bug and passed `--verify`. In the sandbox a
  write to the home folder failed with "Operation not permitted", and `curl` could not resolve
  the host.
- `codex-ask` (`--sandbox read-only`): answered a `--facts` question. With the same flags, run
  directly, `touch` in the current folder failed with "Operation not permitted".

`output: codex-json` reads the events of `codex exec --json` (`runner.ParseCodexJSON`). Facts from
the source of codex-cli 0.180.0 (`exec_events.rs`, `protocol.rs`). A real `run` and a real `ask` on
2027-01-02 confirmed the reply and the token counts:

- The reply is the last `agent_message` item. Codex prints the same message without `--json`.
- `turn.completed` has the tokens of the run. `input_tokens` includes `cached_input_tokens`, so
  delegate subtracts them: its `input_tokens` are the ones that were not cached, as for Claude.
- `turn.failed` has the reason, which goes in `error`, and no tokens. An `error` event can be a
  retry, so it only counts when Codex does not go on after it.

Gemini runs through the Antigravity CLI with `output: agy-json` (issue #51, `runner.runAgy`).
Facts from agy 1.6.4, checked in real runs on 2027-01-01:

- In print mode an action that would need a permission is denied and ends the turn, with exit 0,
  `"status":"SUCCESS"`, often an empty `response`, and the action in `denied_actions`. delegate
  continues that conversation (`--conversation <id>` before the profile's own args) with a prompt
  to finish without the action, at most 5 times. All turns share the profile's timeout.
- `usage` counts the whole conversation, so the last turn's numbers are the run's. There is no cost.
- Errors have `"status":"ERROR"` and the reason in `error`.
- The README's profiles ran as they are. `gemini` fixed a bug and passed `--verify`, `gemini-ask`
  answered a question; both were denied a file outside the worktree and finished in a second turn.
  In the sandbox, a write to the home folder (`gemini`) or to the current folder (`gemini-ask`)
  failed with "Operation not permitted", and `curl` was refused by policy.

A run that ends with denied actions, another status, no reply or no JSON is `failed`, with the
reason in `error`. `stdout.log` has the JSON of every turn. This is not a `ParseFunc`, because
continuing needs a second process. `agy acp` is not used: it sends a command as `CommandLine`, which
`internal/acp` doesn't read, so every command would be refused.

### `transport` and `acp_meta` (card 29)

`transport` is `exec` (default, everything above) or `acp` (unknown values are an error
listing both). With `acp`, `command` and `args` start an ACP agent and delegate speaks
JSON-RPC 2.0 to it over stdin/stdout (`internal/acp`): `initialize` → `session/new` →
`session/prompt`. The reply is the concatenated `agent_message_chunk` text; usage comes
from `result.usage` and `cost_usd` from the last USD `usage_update`. `prompt_via`,
`output` and a `{prompt}` placeholder in `args` are errors with `acp`: the prompt and
reply travel in the protocol. `acp_meta` (only with `acp`) is sent as `_meta` in
`session/new`, e.g. to isolate the Claude adapter from the user's setup. `transport` and
`acp_meta` are user-file-only: a repo file that sets them is an error naming the file and
key. Permission requests are answered from the `permissions` policy (below). When the
profile timeout fires, delegate sends
`session/cancel`, waits up to 2 s, then kills the agent's process group.

```yaml
profiles:
  claude-acp:
    command: claude-agent-acp
    transport: acp
    timeout: 30m
    acp_meta:
      claudeCode:
        options:
          model: sonnet
          settingSources: ["project"]
          extraArgs: {strict-mcp-config: null}
```

### `acp_mode` and `permissions` (card 30)

`acp_mode` (only with `acp`, user file only) is sent as `session/set_mode` right after
`session/new`. Without `acp_mode: default` the Claude adapter starts in mode `auto` and
never asks, so the policy would never run. Setting `permissionMode` through `acp_meta` does
**not** change the mode (verified 2026-12-01, claude-agent-acp 0.108.0); only
`session/set_mode` does. When the agent lists `modes.availableModes` and the mode is not
among them, the run fails naming the available ids.

`permissions` (top level, user file only; a repo file that sets it is an error naming the
file and key) answers every `session/request_permission` from one policy:

```yaml
permissions:
  allow: ["go *", "make *", "git status"]
  deny: ["git push *"]
```

- Shell commands (`kind: execute`): denied when empty, or when they contain any of
  `; & | `` ` `` `$(` `<` `>` or a newline (compound or redirected command, always denied);
  then denied when a `deny` pattern matches (deny wins), allowed when an `allow` pattern
  matches, else denied. A pattern is matched against the whole trimmed command: `*` matches
  any run of characters (spaces and `/` included), everything else is literal, so `go *`
  matches `go test ./...` but not `gofmt -l .`, and `git status` matches only itself.
- File edits (`edit`, `delete`, `move`): allowed only when every path is inside the workdir
  (relative paths resolve against it; symlinks are resolved on both sides, because the agent
  reports resolved paths). Writes outside the workdir are denied whatever the policy says.
  Writes to `.git` are always denied too (reason `writes to git metadata: <path>`): a path
  whose relative path, after symlink resolution, has `.git` as any component, in any case
  (macOS and Windows file systems ignore case, so `.GIT/hooks` is `.git/hooks`) (`.git`,
  `.git/hooks/pre-commit`, `sub/.git/config`). With `--in-place` the workdir is the user's
  own repo, and a hook written there runs on their next commit. `gitignore.txt` and
  `.github/` are not `.git`.
  A write through a symlink that does not resolve is denied too (reason `writes through a
  symlink that does not resolve: <path>`): a repo can commit `notes.md -> ../../.zshenv` or
  `hook -> .git/hooks/pre-commit` while the target does not exist yet, and a write follows
  the link and creates the target outside the workdir or in `.git`. Any path component that
  exists but cannot be resolved (missing target, loop, unreadable directory) is refused,
  including a link to a missing file inside the workdir.
- Without `acp_mode` on an ACP profile, delegate prints one line to stderr
  (`delegate: profile "<name>" has transport acp but no acp_mode: ...`) because the agent
  then decides permissions itself and this policy is not applied.
- A subagent (the Agent tool) is reported as kind `think` and allowed, and its own tool
  calls still come to delegate as permission requests (verified 2026-12-01,
  claude-agent-acp 0.108.0: a subagent's `touch` outside the allow list was denied).
- `read`, `search`, `think` are allowed. Every other kind (`fetch`, `switch_mode`, `other`)
  is denied.
- Default `allow`: the shell patterns of the Claude exec allow-list (`claudeAllowedTools`
  without `Bash(`...`)`), no `deny`. A set `allow` or `deny` in the user file replaces that
  list; an empty pattern is an error naming the key.
- The policy only sees what the agent asks about: read-only commands such as `ls -la` ran
  without any request (verified 2026-12-01), so they are outside the policy.
- Allowed requests get the `allow_once` option (else `allow_always`); denied ones get
  `reject_once` (else `reject_always`, else outcome `cancelled`), and each is listed in the
  result as `denied` (see Result contract).

### ACP transport spike (card 29, 2026-11-30)

Ran `@agentclientprotocol/claude-agent-acp` 0.108.0 (Claude Code 2.1.322, Haiku) by hand
over stdio: `initialize` → `session/new` → `session/prompt` in a temp git repo, every
message logged. The worker answered three isolation questions and wrote one file.

- **Outcome.** Success is the `session/prompt` response with `stopReason: "end_turn"`.
  The spec also defines `max_tokens`, `max_turn_requests`, `refusal` and `cancelled`;
  none were seen. Planned mapping: `end_turn` → `ok` (then the `<delegate-summary>` /
  `<delegate-question>` blocks decide `needs_input`, as today), `cancelled` after our own
  `session/cancel` → `timeout`, or `error` when the user canceled the run, the other three → `failed`.
- **Auth.** Not logged in fails as JSON-RPC error `-32000 Authentication required`, not a
  `stopReason`. Before any prompt the adapter already sends
  `auth/status_update {"state":"unauthenticated"}`, and `initialize` offers no
  `authMethods`: delegate cannot log in, but can fail fast after `session/new` and before
  sending the plan.
  Verified 2026-12-01 with `claude-agent-acp` 0.108.0, no prompt sent: logged in, the agent
  sends `{"method":"auth/status_update","params":{"state":"authenticated","accounts":[{"label":"Claude Enterprise","active":true,"email":"...","organization":"...","_meta":{...}}]}}`
  (twice) before the `session/new` response. Not logged in (empty `CLAUDE_CONFIG_DIR`) it
  sends `{"state":"unauthenticated"}` before the `session/new` response, and `session/new`
  still succeeds. `initialize` returns `authMethods: []`. The agent also sends
  `_auth/status_update`; delegate ignores it. `delegate doctor` uses this: for each ACP
  profile it plays `initialize` and `session/new` only, keeps the last `state` and the active
  account's `label` (never the email) and reports `logged in`, `not logged in` or, when the
  agent sent nothing, a warning.
- **Tokens** come in the prompt response, `result.usage` (a standard ACP field):
  `inputTokens`, `outputTokens`, `cachedReadTokens`, `cachedWriteTokens`, `totalTokens`.
  Caching dominates: one run had 4 uncached input tokens against 31 983 cached reads.
  `result._meta.quota.model_usage` reports about 2 000 more tokens than `result.usage`
  (likely the session-title side call; unverified).
- **Cost** is only in `session/update` `usage_update` notifications, as
  `cost: {"amount": 0.00276, "currency": "USD"}` on the last one, not in the response.
  Whether it is cumulative over several prompts is unverified (one prompt per run).
- **Isolation.** By default the adapter loads user settings, skills and plugins
  (`settingSources` user, project, local) and uses Opus. `session/new` can override its
  SDK options through `_meta.claudeCode.options`; with
  `{"model": "haiku", "settingSources": ["project"], "extraArgs": {"strict-mcp-config": null}}`
  the worker saw no output style, no `mcp__` tools, no user CLAUDE.md and 0 user skills.
  Organization-level instructions still reach it (account-side, not a setting). The
  override is specific to this adapter, so each ACP profile carries its own.
- **Permissions.** Default permission mode is `auto`: the write ran without a
  `session/request_permission`. Card 30 sets the mode explicitly instead of relying on it.
- **Updates seen:** `agent_message_chunk`, `tool_call` / `tool_call_update` (with `kind`,
  e.g. `edit`, and `locations[].path`), `usage_update` (context `used`/`size`, rate-limit
  state in `_meta`), `session_info_update` (title), `available_commands_update`.
- The adapter also supports `loadSession` and session resume (card 32).

## Result contract

```json
{
  "run_id": "20261013-142900-ab12cd34",
  "profile": "cursor",
  "repo": "<absolute path of --repo>",
  "started_at": "2026-10-13T14:29:00Z",
  "status": "ok | failed | timeout | error",
  "exit_code": 0,
  "duration_ms": 412000,
  "workdir": "~/.local/state/delegate/worktrees/20261013-142900-ab12cd34",
  "branch": "delegate/20261013-142900-ab12cd34",
  "base": "<commit the worker started from>",
  "git_dir": "<the worktree's git directory, recorded before the worker ran; absent for --in-place in your own checkout>",
  "dirty": true,
  "files_changed": ["internal/x.go"],
  "out_of_scope": ["only changed files the plan's # Files section does not allow"],
  "diffstat": "3 files changed, 40 insertions(+), 2 deletions(-)",
  "summary": "worker's own summary, extracted from its output",
  "usage": {"input_tokens": 120, "output_tokens": 45, "cache_read_tokens": 9000, "cache_write_tokens": 300, "cost_usd": 0.0123},
  "denied": [{"tool": "curl x | sh", "input": "curl x | sh", "reason": "compound or redirected command"}],
  "verify": [{"cmd": "go test ./...", "exit": 0, "timed_out": false, "tail": "last 30 lines"}],
  "log_dir": "~/.local/state/delegate/runs/20261013-142900-ab12cd34",
  "question": "only when the worker asked one in a <delegate-question> block",
  "error": "when status is error, or failed because the agent did not finish"
}
```

`run_id` is the UTC start time plus 8 random hex characters (4 in runs from older
versions; both stay readable). The log dir and a fan's group dir are created
exclusively, never reused. If a run's log dir cannot be created, or its id is already
taken, the run stops with status `error` and an empty `run_id`, before a new worktree
is created or a worker starts. There is no retry: start the run again.

Printed as one line. `log_dir` holds `prompt.md`, `stdout.log`, `stderr.log`,
`result.json` and, for ACP profiles, `acp.jsonl` (every protocol message, one
`{"dir":"out"|"in","msg":...}` line each). `stop_reason` appears for ACP profiles: the
prompt's `stopReason`; anything other than `end_turn` makes `status` `failed` (after
`timeout` and a non-zero exit, before `needs_input`). The caller reads them only when needed. `files_changed` and
`diffstat` compare the workdir with `base`, so they include commits the worker made
and new untracked files.

`dirty` appears only when the repo had uncommitted or untracked files at start
(`git status --porcelain` non-empty): invisible to a worker in a new worktree,
mixed into `files_changed` with `--in-place`.

`out_of_scope` appears only when the plan has a `# Files` section and some
changed file matches none of its entries (exact path, `dir/` or `dir/**`, or a
`path.Match` glob). Like `verify`, it never changes `status`.

`denied` appears for `agy-json` profiles (only `tool` and `reason` are known) and for ACP
profiles, when the `permissions` policy refused a request:
`tool` is the request's title (or its kind), `input` the command or the paths, `reason`
why. By itself it doesn't change `status`: the planner reads it to see why a worker
could not run something. Only an `agy` run that still has no complete answer after its
continues is `failed`.

`verify` appears only with `--verify`: one entry per command, run with `sh -c` in
the workdir after the worker, in order, all of them even after a failure, with
the worker's timeout. `timed_out` is omitted when false. It never changes
`status`, which stays the worker's outcome. Full output: `verify-<n>.log`.

### Events (card 31)

With `run --events`, delegate prints one compact JSON line per milestone on
stderr while the worker runs, so a planner can tell a slow run from a stuck one.
The result line on stdout does not change, and without `--events` nothing new
is printed. Every line has `event` and `elapsed_s` (whole seconds since the run
started):

| `event` | Extra fields |
|---|---|
| `started` | `run_id`; printed right before the worker starts (earlier failures print none) |
| `tool_call` | `tool`, `kind`, `file` (relative to the workdir when inside it, else as given; left out for e.g. Bash) |
| `plan` | `steps` (entries), `done` (completed); skipped when both equal the last `plan` line |
| `permission_denied` | `kind` (the request's tool kind, e.g. `execute`), `reason`; no tool name, no input (an execute title is the command) |
| `compaction` | none |
| `finished` | `status` of the result; printed on every return after `started`, including `error` |

One `tool_call` line per tool call: it is printed once the call has an input or
a location, or when it completes without one. Command text, message text and
tool output never appear. Exec profiles print only `started` and `finished`.

Events go through a buffered channel (256) to one writer goroutine, so a slow
or stuck stderr never stalls the worker. When the buffer is full an event is
dropped and counted; at the end delegate prints `{"event":"dropped","count":N}`.

Protocol facts (`claude-agent-acp` 0.108.0, 2026-12-01):

- Tool-call shapes were checked in a real run on 2026-12-01. The tool name is
  `name`, else `_meta.claudeCode.toolName`, else empty: never `title`, which for
  an execute call is the command. `content` is an array
  (`[{"type":"content","content":{"type":"text","text":...}}]`), so the tracker
  reads the raw update and does not depend on the typed decode of the text and
  cost fields.
- From a real run: a tool call starts as `tool_call` with `name`, `title`, `kind`,
  `status: pending`, empty `rawInput`, `content` and `locations`; the input arrives in a
  `tool_call_update` (`rawInput`, `locations`, a better `title`); later updates
  carry `status` `completed`/`failed` and `rawOutput`. A call can get several
  updates.
- From the adapter source, not seen in a run: a client without plan operations
  gets `{"sessionUpdate":"plan","entries":[{content,priority,status}]}`
  (`dist/plans.js:27`); a client without the `session.compaction` capability
  gets compaction as a `tool_call` titled `Compact conversation`, kind `think`,
  then updates for the same id (`dist/tool-calls/reporters/compaction.js`).
  Delegate matches that title. UNVERIFIED against a live run.

## Resume (card 32)

`delegate resume <run-id> --answer "..."` continues a `needs_input` run in the
same worktree and branch and prints one result line, with the same contract as
`run` plus `"resumed_from": "<run-id>"` and `"resumed_session"` (true when the
agent session was resumed; omitted when a new session or process got the full
prompt). One answer per call; delegate never answers on its own.

**Saved state.** Every run saves `plan.md` (the plan as given) in its log dir;
an ACP run also saves `session.json` (`{"session_id": "..."}`), the session its
prompt ran in. A run without `plan.md` predates resume and is refused.

**Flow.** The run id is the first argument; a missing id or empty `--answer`
prints usage and exits 2. Refusals print one result line with status `error`
and exit 1: nested inside a worker; no such run (ids are checked like
`review`'s, so no path-like ids); the run's status is not `needs_input`; no
`plan.md`; a run that resumed this id and did not error already exists (a
child that asks again is named: resume it instead; any other status, such as
`ok`, is named with its status and the advice to start a new run); the workdir
is gone or no longer on the saved branch. A child that ended in `error` does
not block: its question is still open, so resuming this id again is allowed. The profile is always the original one (there is no `--profile`, and
delegate never switches); the repo's `.delegate.yaml` applies as in `run`.
The new run gets its own run id and log dir but uses the saved workdir, branch
and the ORIGINAL base, so `files_changed` and `diffstat` cover the whole chain.
`--verify` commands default to the original result's; passing `--verify`
replaces them.

**Prompts.**

- ACP profile with `session.json`: the agent session is resumed and only the
  answer is sent: `The planner answers your question:\n<answer>\n\nContinue the
  task in this worktree.\n` plus the summary instruction.
- Exec profile, ACP without `session.json`, or the fallback: a full prompt, the
  worker contract + plan + `# Earlier question` + `# Planner's answer` + "Your
  earlier work is already in this worktree; continue from it." + summary
  instruction. No session memory, but no lost work.
- The new run writes its own `prompt.md`, `plan.md` and `session.json`, so a
  run that asks again can be resumed again.

**Fallback.** `session/resume` is preferred; if the agent only advertises
`loadSession`, `session/load` is used and every `session/update` that arrives
before its response is dropped (it is the replayed history: no text, no events;
the transcript still logs it). If the agent supports neither, or the request
fails or returns no `sessionId`, `acp.Run` returns an error matching
`acp.ErrResumeFailed` before any prompt is sent. delegate then prints
`delegate: could not resume the agent session (...); starting a new session with
the full plan` on stderr and runs again with the full prompt in a new session
(`resumed_session` omitted). The failed attempt's transcript is kept as
`acp-resume-failed.jsonl`.

**Chain counting.** `stats` counts a chain of resumed runs once: the chain's
status and profile are those of its last run (the one nobody resumed), the
verdict is the last run's, falling back to the latest reviewed run in the
chain, and tokens and cost are summed over the chain. A parent belongs to one
child only: its greatest-id child that did not error (or its greatest-id child
when all errored), so an errored resume followed by a retry counts the parent
once, and an errored child is a run on its own with its own usage. A run whose
predecessor's logs were cleaned counts as the start of its chain.

## Ask

`delegate ask` (issue #38) sends a question, usually a plan or an idea, to
another model and returns its answer in the one-line result: `"kind": "ask"`,
`"answer"`, and `"continued_from"` on a follow-up. It reuses `work()`.

- **Contract.** `runner.AskContract` makes the agent a reviewer, not a worker:
  change nothing, read the code to check claims, challenge assumptions, name
  edge cases and failure modes, propose simpler options, at most about 400
  words, numbered, `path:line` for code claims. No summary block is requested;
  the parsed reply is the answer.
- **Facts.** `--facts` (issue #63) sends `runner.FactsContract` instead: answer only the
  question, exact names, `path:line`, say when the code has no answer, no advice. The
  planner pays for every line of the answer, and advice nobody asked for has to be sorted
  from the facts. The mode is in the result (`"facts": true`) and a follow-up takes it from
  the run it continues, so the replay prompt and the resumed session keep it. Everything
  else is the same as for a review. Results without the field are reviews.
  Tried on this repo with `claude-haiku` on 2026-12-29, one run each: the `lock.go` question
  took 649 characters instead of 2579, and listing the flags of three files 1443 instead of
  2494. Both facts answers were correct and gave no advice.
- **Large-read hook.** `delegate hook read` (issue #62) is a Claude Code `PreToolUse` hook: a
  skill can only suggest `--facts`, a hook can refuse the full read. Decisions:
  - *Only files the reader sees as they are.* The blob in `HEAD` must equal the file on disk,
    compared by object id with `--no-filters` and without fetching: a hook runs on every read,
    in any repo, so nothing from that repo's config may run. A file with a git filter or
    a `working-tree-encoding` counts as different, because a checkout changes it. Line endings
    are not compared, and attributes come from the checkout, not from `HEAD`. Anything else is allowed, so an
    untracked secret is never suggested for another model, and a file being edited is not
    answered from its old version.
  - *Never in the way.* Every mistake exits 1, because Claude Code blocks on 2. A missing CLI,
    `DELEGATE_RUN_ID` or an unreadable file allows the read.
  - *Limit 350.* `acp.go` cost about 14 tokens a line and an `ask` answer about 1,600 tokens
    (benchmark in #59), so tokens break even near 120 lines. An ask also takes 10 to 45
    seconds; at 350 lines it saves about two thirds.
  - *A snippet, not an installer.* The entry goes in the user's own settings file, which
    delegate does not edit.
  - *Editing works.* Checked with Claude Code 2.1.358 on 2027-01-01: after the denial, a `Read`
    with `offset` and `limit` was enough for `Edit`. In a real run on this repo Claude
    ran the suggested command for a question, and read 40 lines for an edit.
- **Uncommitted changes are not seen.** The worktree is made from `HEAD`. On a dirty repo
  delegate warns on stderr and sets `dirty` (issue #60), because unlike a run there is no
  diff afterwards that would show the mismatch. A follow-up reuses the worktree, so it
  repeats both.
- **`--include-dirty`** (issue #60) copies the uncommitted work into the new worktree.
  `Repo.writeSnapshot` writes it as a git tree, through a copy of the index, so the user's checkout
  and staging area stay as they are. Starting from the index keeps ignored files that were
  added on purpose, and sparse checkouts. Untracked files are included, ignored ones are not,
  and nothing runs inside nested repos. `LoadSnapshot` then puts the tree in the worktree,
  staged but not committed: `git diff HEAD` shows the reviewer what is new, and the branch has
  no commit that could be pushed by accident. The tree id is `snapshot` in the result;
  `files_changed` and `delegate_diff` compare with it instead of `base`. Before `clean`
  removes such a worktree it takes the copy out again, but only if nothing differs from
  `snapshot`, staged or not, and with a `read-tree -m` that refuses to overwrite a file saved in
  that moment. Otherwise git refuses to remove the worktree, as for any other change. The
  copied contents stay in the repo's object store until `git gc` drops them.
- **No answer is `failed`.** When the agent ends normally but the reply is empty, the
  status is `failed` and `error` says so, for every profile: some CLIs exit 0 when they
  stopped early (issue #51). Only an empty reply is detected, not an unfinished one
  ("let me check that..."). A timeout or other stop reason keeps its own status without
  `error`. A `run` is not checked: its result is the diff, and `--verify` judges that.
- **A non-zero exit is `failed`, with the message in `error`.** What the CLI printed then
  is usually why it failed ("Not logged in"), so it never goes in `answer`, where it would
  read as an opinion (issue #61). If it printed nothing, `error` gives the exit code and
  points to `log_dir`. `usage` and `stdout.log` are kept.
- **Policy.** `acp.Policy{Allow: acp.ReadOnlyAllow, Deny: <config deny>, ReadOnly: true}`:
  every edit, delete and move is refused with "read-only: ask does not change
  files"; shell commands must match `ReadOnlyAllow` (git status/diff/log/show,
  `ls`, `cat`, `head`, `tail`, `wc`, `grep`). `find`, `git grep` and `rg` are
  left out on purpose (`-exec`, `-delete`, and flags that run programs); searches
  go through the agent's read/search tools. Flags that write or run programs
  are denied (`ReadOnlyDeny`: `--output`, `--pre`, `-O`, `--open-files-in-pager`,
  `--ext-diff`). Exec profiles cannot be policed, so if files change
  anyway delegate prints `ask changed files despite read-only: ...` on stderr and
  still lists them in `files_changed`.
- **Why a worktree.** Exec profiles can write; a new worktree on a
  `delegate/<run-id>` branch keeps the user's repo safe. An ask never runs in place.
- **Logs.** `question.md` holds the turn's new message only (no `plan.md`);
  `prompt.md` is what was sent; `session.json` as for runs. No plan check, no
  `--verify`, no out-of-scope check.
- **Continue.** `--continue <id>` needs a result with `kind: ask` and status `ok`.
  It keeps the profile and reuses the worktree (`workspace.Existing`). The
  `continued_from` chain is walked back to the root, reading each run's
  `question.md` and `answer`. An ACP profile with a `session.json` resumes the
  session and sends only the follow-up; if the agent cannot resume, `work()`'s
  fallback starts a new session with the **replay prompt** (the contract, every
  earlier turn oldest first, then the follow-up). Exec profiles always get the
  replay prompt.
- **Stats.** `history.Summarize` skips runs with `kind: ask`; they are not
  worker runs. A later card can report them.

**Protocol facts** (`claude-agent-acp` 0.108.0, from a real run on 2026-12-02):

- `initialize` returns `agentCapabilities.loadSession: true` and
  `agentCapabilities.sessionCapabilities` with a `resume` key (also close,
  delete, fork, list, ...).
- In a NEW agent process, `session/resume`
  `{"sessionId":"<id>","cwd":"<dir>","mcpServers":[]}` returns `sessionId`,
  `modes`, `configOptions` with no history replay, and the next `session/prompt`
  remembered the earlier turn.
- `session/load` (same params) first REPLAYS the whole history as
  `user_message_chunk` and `agent_message_chunk` updates (including the earlier
  `<delegate-question>` text) before its response; then the prompt works and
  remembers.
- An unknown session id makes `session/resume` fail with JSON-RPC error
  `{"code":-32002,"message":"Resource not found","data":{"sessionId":"..."}}`.

The fake agent (`acptest`) follows these facts: `Script.Resume` is `"resume"`
(advertises `sessionCapabilities.resume`), `"load"` (advertises `loadSession`)
or empty (neither); `session/resume` and `session/load` accept only session `s1`
and answer -32002 otherwise, and `session/load` replays a `<delegate-question>`
first.

## Fan (#39)

`delegate fan manifest.yaml` runs one feature across repos: each manifest slice
(repo, plan, optional profile, verify, timeout) goes through the same `execute`
as `delegate run`, in its own repo and worktree, at most `parallel` (default 3,
max 8) at a time. A shared `contract` file is appended to each slice's prompt
under `# Shared contract` (not to `plan.md`). `execute` also stamps each result
with `group`.

Before any worktree exists the manifest is validated (group charset, no repo
twice by resolved path, plan and contract exist, parallel 1..8) and every slice
is checked (plan sections, profile and CLI, git repo). Any problem returns one
group result with status `error` listing all of them, and nothing starts.

Group result: `{"group","status","runs":[result...],"error","duration_ms"}`,
saved as `groups/<group>-<first run id>/group.json`; `delegate status <group>`
prints the newest one. Status: `error` if any run errored; `ok` only if every
run is `ok` and every verify exit is 0; else `needs_input` if any run asks;
else `failed`. Exit 0 for `ok`, else 1, as `emit` does.

Decisions:

- **Slices are independent; there is no dependency graph.** When B needs what A
  builds, run two fans in order with a merge between them, because every
  worktree starts from the repo's `HEAD`.
- **Rejected: `depends_on` inside delegate.** delegate would then decide when to
  wait and what to retry when A fails, which goes against "one task in, one
  result out". The planner owns the ordering.
- **A buffered-channel semaphore plus `sync.WaitGroup`, not `errgroup`**: no new
  dependency, and a failing slice must not cancel the others.
- **No nested fan**: a worker (`DELEGATE_RUN_ID` set) is refused, as for `run`.

## Best of several runs (#42)

`--n N` or `--profile a,b,c` runs one plan several times (at most 8) and prints a group result
like `fan`'s, named `best-of-<n>`, with the runs ranked best first. The plan, the repo and every
profile are checked before any worktree exists. All worktrees are made before the first worker
starts, so a run that waits for its turn (three run at a time) has the same base as the others.

Order: how the run ended, failed checks, `out_of_scope` files, changed lines (a change
without lines, such as a binary file, last). Ties keep the order of the command line.

Decisions:

- **Facts only.** delegate does not judge the code; the caller still reviews the first run.
- **`--verify` is required.** Without a check the smallest diff would win, right or wrong.
- **A run that changed nothing ranks below every run that did.** When the checks already passed
  before the run, doing nothing would be the smallest diff.
- **The caller names every run up front.** delegate never adds one, so "one task in, one result
  out" holds: one group line, and no retry.
- **Only the first run keeps `summary` and `tail`**, since the caller pays for every token.
  `result.json` keeps both for each run.
- **Not in `delegate mcp` yet**: its tools return one run.

## MCP server (#40)

`delegate mcp --root <dir>...` serves `run`, `status`, `cancel`, `resume`, `diff`,
`ask`, `review`, `stats` and `profiles` as `delegate_*` tools over stdio, with the official Go SDK
(`github.com/modelcontextprotocol/go-sdk`). `cmd/delegate/mcp.go` has the runs, `mcp_review.go` the tools around them.

**Approaches considered.** A run takes minutes to hours; clients drop a tool call after
about one.
- *Runs in the server's background, polled with `delegate_status`* (chosen): works with
  every client today. Runs end with the client.
- *One blocking call per run*: simplest, but clients time out.
- *Detached workers that outlive the client*: nobody would enforce their timeout or
  collect their result.
- *MCP Tasks*: the right shape, but the Go SDK lacks it (#41).

**Lifecycle.**
- `delegate_run` and `delegate_resume` do everything before the worker starts
  (`prepareRun`, `prepareResume`) while the client waits, so a bad plan, repo or profile
  is the tool's own error. The worker then runs on the server's context, not the
  request's. A request canceled during preparation starts no worker.
- `result.json` is saved before the run leaves the table, so `status` always finds one.
- End of stdin, SIGTERM, SIGHUP and Ctrl-C cancel every run and wait until their results
  are saved. SIGPIPE is caught, not ignored: children inherit an ignored signal. After a
  SIGKILL, workers keep running and their runs have no result.

**Safety.** The caller is a model that may have read hostile text, so:
- `--root` is required. A repo is resolved through symlinks and must be inside a root, as
  must the top of its working tree and its git directory. So a linked worktree or a
  submodule of an outside repo is refused. Runs of other repos look like unknown ids. This
  limits which repos can be named; it is not a sandbox for the worker.
- No `verify`: it would hand the client a shell. `delegate_resume` also drops the
  original run's stored commands and says so in `note`. They are kept in `verify_skipped`, and a
  later `delegate resume` in the terminal runs them.
- No in-place runs, `clean` or config changes. A resume of an in-place run is refused.
- A repo inside delegate's own worktrees is refused, as is `delegate mcp` started inside a
  worker: a worker must not start workers. It looks at `DELEGATE_RUN_ID` and at the
  current folder, because some clients start servers without the environment (Codex 0.180 does). A client
  that drops both gets past this, so don't add delegate to the MCP servers of an agent
  you also use as a worker.
- At most 8 runs at once, each at most 4 h, also when a profile sets no timeout.

**Reviewing.**
- `delegate_diff` exists because some clients have no shell. It returns plain text, at
  most 40 kB per call, cut at a line end; `offset` continues and `path` narrows. External
  diff programs and text conversion are off.
- `delegate_ask` runs in the background and counts toward the limits like a run. A client
  does not see the stderr warning about uncommitted changes, only `dirty`. `include_dirty` is `--include-dirty`.
- `delegate_stats` counts only runs in repos the client may use, so its figures can
  differ from `delegate stats`. Runs of deleted repos are left out too.
- `delegate_review` replaces an earlier verdict, as the CLI does.
- `fan` is not served: a client can start several runs itself.

**A worker's worktree is not trusted.** A sandboxed worker can still write every file in
it, and delegate runs git outside that sandbox. So `internal/workspace`:
- finds the git directory from delegate's own record (`git_dir` in `result.json`, or `origin.json`
  if delegate was killed, else from
  the main repo's side), never through the worktree's `.git` file. A rewritten one could
  show files from any folder, or name a repo whose config runs programs. This also holds
  for `clean`, and for `--repo <workdir>` in a follow-up round (`workspace.Store.Open`);
- reports a run as `error`, and skips its `--verify`, when the worker changed that file:
  the reviewer runs git there next. Such a worktree is refused as `--repo` and by `resume`
  and `clean`;
- does not protect `--in-place` in your own checkout: that worker can write your repo's git
  config, so it is trusted;
- never runs `git status` inside nested repos, whose config can name programs: diffs use
  `--ignore-submodules=dirty --submodule=short`, and new files are listed and added by name, because
  `git add --all` does it too. Hooks and `core.fsmonitor` are off. The price: uncommitted
  edits inside a submodule are not listed, only new commits.

**Known limit: processes that outlive the run.** These checks look at `.git` once. A
process the worker left running can change it afterwards, just before you run git there or
between `clean`'s check and `git worktree remove`, which reads that file itself. Closing the
`clean` case needs `--force` after our own check, which this project rules out.

**Git filters.** Filters from the user's own git config, such as Git LFS, still run: without
them every filtered file would look changed. git runs them in the worktree, where
`filter.x.clean = ./clean.sh` is the worker's file, outside its sandbox. So for a worker's
worktree delegate overrides each `clean`, `smudge` and `process` command with the same one
run in the user's checkout, and unsets the variables that point back to the worktree
(`internal/workspace/filter.go`).
- All filters, because the text of a command doesn't tell which files it uses
  (`python3 -m tool` looks in the current folder too).
- The checkout is where the run, or the first one of a chain of runs, was started, by delegate's
  record. If it is gone, filters run in the main repo's git directory: a script isn't found
  there, and git then uses the file as it is or, for a `required` filter, fails.
- A filter that opens the file `%f` instead of reading stdin gets the user's file. git's
  documentation rules that out.
- A change the worker makes to the script has no effect on what delegate lists.
- Not covered: git that a person or an agent runs in the worktree, and a worker that can write
  outside its worktree, because it can change the config itself.

**Workdir lock.** Every run and ask holds a non-blocking `flock` on its worktree until
the result is saved, so two processes never work in it at once and `clean` keeps it. This
covers the CLI too.

## Stats

`stats` reads every `result.json` and `review.json` under the runs dir. Besides the
counts it prints **tokens per accepted run** and **cost per accepted run**: the tokens
(input + output) or cost of every run, including failed and fix-up runs, divided by the
accepted runs. That is the number that says whether a cheap worker is cheaper per result.
Each ratio only counts runs that have its data (tokens: runs with `usage`; cost: runs
with `cost_usd`, which Cursor never reports), so old runs without usage don't make a
profile look cheaper. `-` means no accepted run has that data yet.

Known gap: the planner's own tokens (writing the plan, reviewing the diff) are spent
outside delegate and are not counted.

## Error model

- `error` from `Run` = delegate could not do its job (binary missing, bad config, git failure).
  The CLI reports it as `status: error` with an `error` message, so the caller always gets JSON.
- A worker that runs and exits non-zero is **not** an error: it is a `Result` with `status: failed`.
  Only an ask then also sets `error`, to what the CLI printed (see Ask).
- Ctrl-C, SIGTERM and SIGHUP cancel a run: the worker's process group is killed, the
  result is still saved and printed, and `files_changed` lists what the worker did so
  far (git gets up to 30 s for that). The status is `error` with
  `error: "canceled before the worker finished"`. A cancel during `--verify` turns `ok`
  into `error` ("canceled during --verify; the worker had finished"); `needs_input`,
  `failed` and `timeout` stay. Checks that never started are listed with exit -1 and
  `not run: canceled`. SIGHUP stays ignored under `nohup`. SIGKILL cannot be caught, so
  it leaves the worker running.
- A worker that exits 0 but writes a non-empty `<delegate-question>` block gets
  `status: needs_input` and `question`. `failed` and `timeout` win over a question
  (the question is still reported).
- A plan without non-empty `Goal`, `Steps` and `Acceptance criteria` sections is refused
  before any worktree exists: `status: error`, `error: "plan missing sections: ..."`
  (`internal/plan`).
- A profile whose command is not on PATH is refused the same way, before any worktree exists.
  The error names the profiles whose commands are installed and how to pick one
  (`--profile`, or `default_profile` when it was the default); `doctor` prints the same.
  delegate never switches profile itself: cost, model and permissions differ.

## Isolation

By default each run gets its own git worktree on branch `delegate/<run-id>`.
`--in-place` runs in the given directory instead. Never runs on `main`/`master` in place.

The worker's environment gets `DELEGATE_RUN_ID=<run-id>`. `delegate run` refuses to
start when that variable is set and non-empty (`status: error`,
`error: "nested delegate run inside run <id>"`), so a worker can never start a worker.

## Packages

| Package | Responsibility | Test seam |
|---|---|---|
| `internal/runner` | Build the command from a profile, execute it, capture output and exit code | `runner.Run` against real processes (`echo`, `sh`) — no mocks |
| `internal/config` | Built-in profiles and lookup (YAML later) | `config.Lookup(config.Builtin(), name)` |
| `internal/workspace` | Create worktree, compute files changed and diffstat | Real temp git repos (`internal/gittest`) |
| `cmd/delegate` | Flag parsing, wiring, JSON output | `runCommands(ctx, args, stdout, stderr, profiles) int` with a fake `sh` worker — no binary build needed |

## Slices (TDD order)

1. ✅ scaffold — `runner.Run` passes `{prompt}` to a command and captures stdout
2. ✅ non-zero exit → `Result.ExitCode`, not an error; missing binary → error
3. ✅ timeout via `context` → `Result.TimedOut` (mapped to `status: timeout` in slice 8)
4. ✅ stderr captured (log dir moved to slice 8, where the run id exists)
5. ✅ summary extraction (`<delegate-summary>` block, fallback: last 20 lines)
6. ✅ built-in profiles + lookup (YAML moved to after v1)
7. ✅ `workspace`: worktree + diffstat
8. ✅ `cmd/delegate run` end-to-end with JSON output, run id, log dir
9. `profiles`, `doctor`, `skill install` (after v1)
10. ✅ Claude Code skill (`skills/delegate/SKILL.md`)

Remaining work, as pick-up cards: [roadmap.md](roadmap.md).
