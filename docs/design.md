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
delegate run --task plan.md [--profile claude-sonnet] [--repo .] [--in-place] [--timeout 30m] [--verify <cmd>]...   # v1
delegate review <run-id> accepted|needs-fixes|failed [note...]                            # writes runs/<id>/review.json
delegate stats                                                                            # per-profile runs, statuses, accept rate, median tokens, cost, tokens/cost per accepted run
delegate clean [--days 7] [--logs] [--yes]                                                # preview by default; never --force / -D
delegate version                                                                          # v1
delegate profiles                                                                         # v1: list profiles and whether their binary is on PATH
delegate doctor                                                                           # check git, state dir, default profile's binary; WARN on a stale skill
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
`text` (default for new profiles), `claude-json`, `cursor-json`.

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

Codex and Gemini have no built-in profile: they cannot be run on the work laptop, and a
built-in needs flags that were really run. Add them in the user file once verified.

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
key. Permission requests are answered with the first `allow_once` (else `allow_always`)
option until card 30 adds a policy. When the profile timeout fires, delegate sends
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

### ACP transport spike (card 29, 2026-11-30)

Ran `@agentclientprotocol/claude-agent-acp` 0.108.0 (Claude Code 2.1.322, Haiku) by hand
over stdio: `initialize` → `session/new` → `session/prompt` in a temp git repo, every
message logged. The worker answered three isolation questions and wrote one file.

- **Outcome.** Success is the `session/prompt` response with `stopReason: "end_turn"`.
  The spec also defines `max_tokens`, `max_turn_requests`, `refusal` and `cancelled`;
  none were seen. Planned mapping: `end_turn` → `ok` (then the `<delegate-summary>` /
  `<delegate-question>` blocks decide `needs_input`, as today), `cancelled` after our own
  `session/cancel` → `timeout`, the other three → `failed`.
- **Auth.** Not logged in fails as JSON-RPC error `-32000 Authentication required`, not a
  `stopReason`. Before any prompt the adapter already sends
  `auth/status_update {"state":"unauthenticated"}`, and `initialize` offers no
  `authMethods`: delegate cannot log in, but can fail fast after `session/new` and before
  sending the plan.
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
  "run_id": "20261013-142900-ab12",
  "profile": "cursor",
  "repo": "<absolute path of --repo>",
  "started_at": "2026-10-13T14:29:00Z",
  "status": "ok | failed | timeout | error",
  "exit_code": 0,
  "duration_ms": 412000,
  "workdir": "~/.local/state/delegate/worktrees/20261013-142900-ab12",
  "branch": "delegate/20261013-142900-ab12",
  "base": "<commit the worker started from>",
  "dirty": true,
  "files_changed": ["internal/x.go"],
  "out_of_scope": ["only changed files the plan's # Files section does not allow"],
  "diffstat": "3 files changed, 40 insertions(+), 2 deletions(-)",
  "summary": "worker's own summary, extracted from its output",
  "usage": {"input_tokens": 120, "output_tokens": 45, "cache_read_tokens": 9000, "cache_write_tokens": 300, "cost_usd": 0.0123},
  "verify": [{"cmd": "go test ./...", "exit": 0, "timed_out": false, "tail": "last 30 lines"}],
  "log_dir": "~/.local/state/delegate/runs/20261013-142900-ab12",
  "question": "only when the worker asked one in a <delegate-question> block",
  "error": "only when status is error"
}
```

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

`verify` appears only with `--verify`: one entry per command, run with `sh -c` in
the workdir after the worker, in order, all of them even after a failure, with
the worker's timeout. `timed_out` is omitted when false. It never changes
`status`, which stays the worker's outcome. Full output: `verify-<n>.log`.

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
