---
name: gh-monitor
description: View, reply, and resolve inline GitHub PR review comments from the terminal. Monitor PRs for new comments, CI failures, conflicts, and other events — built for coding agents.
---

# gh-monitor

A GitHub CLI extension built for coding agents (Claude Code, pi, etc.) — inline PR review comments, thread management, live monitoring with streaming NDJSON events, and structured JSON output.

## When to Use

Use when you need to interact with a PR: view/reply/resolve review threads, create reviews with inline comments, manage draft status, add reactions, or continuously monitor for events (`monitor`). Use `monitor --once` for a one-shot check.

## Installation

```sh
gh extension install elecnix/gh-monitor
```

## Core Commands

All commands accept `-R owner/repo`. IDs use GraphQL format (`PRR_*`, `PRRT_*`, `PRRC_*`). Use `--body-file -` for stdin input.

**Pull request selector.** Any command that takes a pull request accepts `owner/repo#number` (`gh monitor owner/repo#42`), a number with `-R owner/repo` (`gh monitor -R owner/repo 42`), or a pull request URL. The shorthand names its own repository, so it needs no `-R`; it carries no host, so it uses `GH_HOST` (`github.com` by default), while a URL carries its own host.

### View Reviews & Threads

```sh
gh monitor review view -R owner/repo --pr <number>
```

Key filters: `--unresolved`, `--not_outdated`, `--tail 1`, `--reviewer <login>`, `--include-comment-node-id`.

### Reply to Threads

```sh
gh monitor comments reply <pr-number> -R owner/repo --thread-id <id> --body "..."
```

### List / View / Resolve Threads

```sh
gh monitor threads list -R owner/repo <pr> --unresolved --mine
gh monitor threads view <thread_id> [<thread_id> ...]
gh monitor threads resolve -R owner/repo <pr> --thread-id <id>
gh monitor threads unresolve -R owner/repo <pr> --thread-id <id>
```

### Reactions

```sh
gh monitor react <comment_id> --type thumbs_up
```

Valid types: `thumbs_up`, `thumbs_down`, `laugh`, `hooray`, `confused`, `heart`, `rocket`, `eyes`.

### Draft Status

```sh
gh monitor draft status -R owner/repo <pr>
gh monitor draft mark -R owner/repo <pr>
gh monitor draft ready -R owner/repo <pr>
gh monitor draft list -R owner/repo
```

### Create & Submit Reviews

Start a pending review, add inline comments, then submit:

```sh
gh monitor review --start -R owner/repo <pr>
gh monitor review --add-comment -R owner/repo <pr> --review-id <id> --path <file> --line <n> --body "..."
gh monitor review --submit -R owner/repo <pr> --review-id <id> --event <APPROVE|REQUEST_CHANGES|COMMENT> --body "..."
```

Edit or delete pending comments: `--edit-comment` / `--delete-comment` with `--comment-id`. Pin start to a commit with `--commit <sha>`.

### Monitor a PR

Monitor is the default command — just pass the PR selector directly. Continuously stream one NDJSON event per genuinely-new change until merge/close:

```sh
gh monitor -R owner/repo <pr>            # Default command
gh monitor --text -R owner/repo <pr>     # Human-readable
gh monitor --once -R owner/repo <pr>     # One-shot, then exit
```

Flags: `--interval` (default 300s, min 10), `--timeout` (default 0 = forever; a hard deadline — see the `timeout` event below), `--ignored-bots <a,b>`, `--events <kind,kind>` (emit only these kinds), `--until <kind,kind>` (exit 0 the first time one fires, 2 if the watch ends first; a continuous watch counts only changes after its first poll, so state that was already true never ends it), `--annotation-levels <a,b>` and `--annotation-checks <a,b>` (which check-run annotations to surface — see below).

**Annotation filters:** the `check-annotations` event reports the annotations a PR's check runs posted. Two filters narrow it, and they apply together: `--annotation-levels` (`notice`, `warning`, `failure`, `none`; default `warning,failure`) by severity, and `--annotation-checks` by check name (default: every check). The check name is matched on the whole name, case-insensitively. Use them to make `check-annotations` a usable wake trigger: a PR that runs the same job six times posts the same warning six times, and a consumer that only wants one check's findings says so.

```sh
gh monitor -R owner/repo <pr> --annotation-checks dupdelta --annotation-levels warning
```

The same allowlist can be stored as a standing preference with `gh monitor prefs set '{"annotationChecks": ["dupdelta"]}'`; the flag overrides the stored value when it is set.

**Eyes-on-notify (default on):** every comment a delivered notification is about gets a 👀 reaction — the thread's first comment, general PR comments, and issue comments — so humans on the PR can see the notification was received. It is evidence of delivery, not of action. Turn it off with `gh monitor prefs set '{"reactOnNotify": false}'`. A failed reaction costs one stderr line; the watch continues.

**Event types:**

| Type                       | Description                                                                                                                                                                                                                                                                                                                                                                           |
| -------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `new-unresolved-threads`   | New review threads                                                                                                                                                                                                                                                                                                                                                                    |
| `new-general-comments`     | New general PR comments                                                                                                                                                                                                                                                                                                                                                               |
| `new-failing-checks`       | Newly failing CI                                                                                                                                                                                                                                                                                                                                                                      |
| `ci-all-green`             | Every check in `passed_checks` passed on commit `head_sha`, as read at `timestamp`. A missing check does not count as passed. With `green_unverified: true` the sender named no passed check, or its check suite or check run list was truncated, so do not treat it as a pass. Compare `head_sha` with the head you expect before you act                                            |
| `conflict`                 | Merge conflicts                                                                                                                                                                                                                                                                                                                                                                       |
| `review-approved`          | PR approved                                                                                                                                                                                                                                                                                                                                                                           |
| `review-changes-requested` | Changes requested                                                                                                                                                                                                                                                                                                                                                                     |
| `review-dismissed`         | Review dismissed                                                                                                                                                                                                                                                                                                                                                                      |
| `new-commit`               | New commit pushed                                                                                                                                                                                                                                                                                                                                                                     |
| `merged`                   | PR merged                                                                                                                                                                                                                                                                                                                                                                             |
| `closed`                   | PR closed                                                                                                                                                                                                                                                                                                                                                                             |
| `timeout`                  | The watch's `--timeout` deadline passed while the backend kept the stream open (issue #127): the watch ended on the clock, and the line says whether it was degraded at the time — fall back to a REST read when it was. Never a stream that closed early, and never a `--until` member                                                                                               |
| `degraded`                 | API surface unreadable (one per episode: degrade, error change, recovery). Recovery declares the blind window (`degraded_from`/`degraded_to`): events missed during it are never replayed, so backfill from REST if completeness matters. Names what the failed read stopped delivering — e.g. check outcomes and head commit on a failed PR query, which the tier system never sheds |

**Claude Code integration:** Wrap in a persistent `Monitor` tool — each NDJSON line becomes a session notification:

```
Monitor({ command: "gh monitor -R owner/repo 42", persistent: true })
```

**Adaptive backoff:** After 3 no-change polls, interval grows exponentially (cap 5min), resets on any change. Transient errors retry with doubling backoff — the loop doesn't crash. Poll delays are jittered (±20%) so concurrent watchers don't burst requests in phase.

**GraphQL-budget aware:** the watcher reads the budget from the `X-RateLimit-*` headers of its own API responses (falling back to `rate_limit` only without a current reading) and stretches its cadence as the shared GraphQL budget runs low (below ~10% of the limit), slowing instead of contributing to wholesale exhaustion. Transitions into/out of the low state emit a `degraded` notification. When the budget is very low the snapshot query sheds low-priority surfaces in order — annotations, then reviews, then comments — keeping PR status and check outcomes alive in every tier; each shed is announced loudly, and shed surfaces keep their last-known values (a shed review never reads as dismissed). When GraphQL is rate limited, a PR watch reads state, merge, head commit, mergeability and check outcomes over REST, so `--until merged` still fires. A `degraded` notice announces the switch to REST and the switch back. A REST poll costs two calls, the pull request and one page of check runs, plus a confirmation of green with two more calls. It runs once for each head commit and set of check runs. Later polls repeat it while any suite or status is unsettled or failing, and at least every five minutes.

**Broker connection:** a drop that heals is not reported. A connection that stays down for two minutes gives one `degraded` notice, and one recovery notice once it has held for five minutes.

**Rate-limit floor:** the watcher leaves each budget a floor of 500 requests. Under the REST floor, every watch pauses until the reset with a `degraded` notice (`degraded_surface: "rate-limit-floor"`), then makes one catch-up read. Under the GraphQL floor, a PR watch keeps reading over REST as above, and a watch on any other target that needs GraphQL pauses the same way.

**Wake debounce:** reads after a reset spread over one interval, and each watch fetches on broker wakes at most once per 30 seconds, with later wakes merged into one fetch at the end of the window.

**One-shot check:** `gh monitor --once -R owner/repo <pr>` emits current actionable state and exits (replaces the removed `await` command).

### Monitor a workflow run

Watch a **single GitHub Actions workflow run** until it completes — for any non-PR run (deploy workflows on `main`, `workflow_dispatch`, scheduled runs). The run id is the numeric id in `…/actions/runs/<id>` (`databaseId` from `gh run list`). The loop auto-stops when the run's status becomes `completed`.

```sh
gh monitor --run-id <id> -R owner/repo          # Watch until complete
gh monitor --run-id <id> -R owner/repo --once  # One-shot state
gh monitor --run-id <id> -R owner/repo --text  # Human-readable
```

Same flags as PR monitoring (`--interval`, `--timeout`, `--once`, `--text`, `-R`). `--run-id` is mutually exclusive with the PR selector and `--ref`/`--commit`/`--issue`.

**Run event types:**

| Type              | Description                                           |
| ----------------- | ----------------------------------------------------- |
| `run-queued`      | Run transitioned to `queued`                          |
| `run-in-progress` | Run transitioned to `in_progress`                     |
| `run-completed`   | Run finished — `conclusion` field carries the outcome |

The `run-completed` event's `conclusion` is one of: `success`, `failure`, `timed_out`, `cancelled`, `neutral`, `action_required`, `stale`, `skipped`. Each event includes `run_id`, the run URL (`pr_url`), and the head commit. For a failure conclusion (`failure`, `timed_out`, `cancelled`, `action_required`), the event also includes a `detail` body with the last 50 lines of the failed-job logs (`gh run view <run-id> --log-failed`), so an agent can diagnose without an extra API call. When the log is longer than those 50 lines, the body's first line says how many lines were dropped and spells out the command that fetches the whole failed-step log (e.g. `gh run view 30433642 --repo owner/repo --log-failed`) — run that rather than guessing the run id or repository.

## Critical Workflows

### Claim a Thread Before Working on It

Add an 👀 reaction to the **first** comment in a thread to signal you're working on it — prevents duplicate effort from other agents:

```sh
gh monitor react <comment_node_id> --type eyes
```

A reaction does NOT resolve a thread. After addressing, reply then resolve with `threads resolve`.

### Reply to All Unresolved Comments

1. List: `gh monitor threads list --unresolved -R owner/repo <pr>`
2. Reply: `gh monitor comments reply <pr> -R owner/repo --thread-id <id> --body "..."`
3. Resolve: `gh monitor threads resolve <pr> -R owner/repo --thread-id <id>`

If non-actionable, resolve with a brief reply explaining why.

### Create Review with Inline Comments

1. `gh monitor review --start -R owner/repo <pr>`
2. `gh monitor review --add-comment ...`
3. `gh monitor review --submit -R owner/repo <pr> --review-id <id> --event REQUEST_CHANGES --body "Summary"`

### Get Actionable Unresolved Comments

```sh
gh monitor review view --unresolved --not_outdated --tail 1 -R owner/repo --pr $(gh pr view --json number -q .number)
```

## Key Notes

- Comments can only be edited/deleted while the review is pending (before submit).
- Numeric review IDs are rejected — always use GraphQL node IDs (`PRR_*`).
- Monitor notification templates are overridable via `${XDG_CONFIG_HOME:-~/.config}/gh-monitor/preferences.json`. A clause wrapped in `[[…]]` in a template is optional: it is dropped when every `{token}` inside it renders empty. The built-in `new-commit` message uses it to name the commit's co-authors, and to omit the clause entirely when the commit has none. The markers only mean anything around a recognized `{token}`; anything else stays literal text.
- All commands return structured JSON with consistent field names, no nulls, pre-joined thread replies.

## References

- [docs/SCHEMAS.md](../../docs/SCHEMAS.md) — JSON schemas
- [skills/references/USAGE.md](../references/USAGE.md) — Detailed usage
- [docs/CLAUDE_CODE.md](../../docs/CLAUDE_CODE.md) — Claude Code integration guide
- Fork of [agynio/gh-pr-review](https://github.com/agynio/gh-pr-review).
