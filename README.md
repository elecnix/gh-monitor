# gh-monitor

[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/elecnix/gh-monitor)

A GitHub CLI extension for inline PR review comments, thread inspection, and live PR monitoring in the terminal — built to be driven by coding agents such as Claude Code.

This fork of [agynio/gh-pr-review](https://github.com/agynio/gh-pr-review) adds features for developers, DevOps teams, and AI systems that need complete pull request review context.

## Contributors

This repository incorporates contributions from the upstream project's pull requests, which appeared to be unmaintained. The following contributors authored the original work that has been integrated: [@casey-brooks](https://github.com/casey-brooks) [@rowan-stein](https://github.com/rowan-stein) [@Benkovichnikita](https://github.com/Benkovichnikita) [@highb](https://github.com/highb) [@EurFelux](https://github.com/EurFelux) [@rileychh](https://github.com/rileychh) [@player3](https://github.com/player3) [@squirrel289](https://github.com/squirrel289)

Pull requests are welcome.

**Blog post:** [gh-pr-review: LLM-friendly PR review workflows in your CLI](https://agyn.io/blog/gh-pr-review-cli-agent-workflows)

## Features

GitHub's built-in `gh` tool does not show inline comments, review threads, or thread grouping. This extension adds:

- View inline review threads with file context
- Reply to comments from the terminal
- Resolve threads programmatically
- Group and inspect threads with `threads view`
- Export structured JSON for LLMs and automation
- Manage pull request draft status (mark as draft/ready for review)
- List all draft pull requests in a repository
- Continuously monitor a PR and stream one event per change (`monitor`) — designed to be wrapped by [Claude Code](https://claude.com/claude-code)'s persistent `Monitor` tool for live, agent-driven PR notifications
- Swap the monitoring backend for your own, as a Go library or a separate process ([docs/BACKENDS.md](docs/BACKENDS.md))
- Let GitHub Event Streams wake a pull-request watch as changes happen, falling back to a webhook broker and then polling without any configuration

## Installation

```sh
gh extension install elecnix/gh-monitor
gh extension upgrade elecnix/gh-monitor  # Update existing installation
```

### Agent Skill

Register with your AI agent using the [SKILL.md](skills/gh-monitor/SKILL.md) definition:

```bash
npx skills add elecnix/gh-monitor
```

## Commands

| Command                         | Description                                                                          |
| ------------------------------- | ------------------------------------------------------------------------------------ |
| _(default)_                     | Continuously watch a PR, streaming one event per change (NDJSON)                     |
| `monitor` / `watch`             | Continuously watch a PR, streaming one event per change (NDJSON)                     |
| `monitor --run-id <id>`         | Watch a single GitHub Actions workflow run until it completes (NDJSON)               |
| `monitor -R owner/repo`         | Watch a repository for new PRs and issues (NDJSON)                                   |
| `monitor -R owner/repo --once`  | Repo-wide merge-readiness view: which PRs can be merged now, and by whom             |
| `draft status`                  | Check if a pull request is a draft                                                   |
| `draft mark`                    | Mark a pull request as draft                                                         |
| `draft ready`                   | Mark a pull request as ready for review                                              |
| `draft list`                    | List all draft pull requests in the repository                                       |
| `review --start`                | Opens a pending review                                                               |
| `review --add-comment`          | Adds inline comment (requires `PRR_…` review node ID)                                |
| `review --edit-comment`         | Updates a comment in a pending review                                                |
| `review --delete-comment`       | Deletes a comment from a pending review                                              |
| `review view`                   | Aggregates reviews, inline comments, and replies                                     |
| `review --submit`               | Finalizes a pending review                                                           |
| `comments reply`                | Replies to a review thread                                                           |
| `react`                         | Adds a reaction to any GitHub node (comments, reviews, etc.)                         |
| `threads list`                  | Lists review threads for the pull request                                            |
| `threads view`                  | View full conversation for specific threads by ID                                    |
| `threads resolve` / `unresolve` | Resolves or unresolves review threads                                                |
| `prefs`                         | View and edit notification preference templates (get/set/set from file/reset/path)   |
| `daemon`                        | Run a shared-poller daemon so multiple `monitor` processes share one fetch           |
| `reload`                        | Restart the resident daemon so it re-reads preferences (watching state carries over) |
| `doctor`                        | Report the daemon and every running watcher, and flag any polling outside it         |
| `instances list`                | List all named instance cursors                                                      |
| `instances reset <name>`        | Reset a cursor so the next run replays from the beginning                            |
| `backends`                      | List the monitoring backends and the target kinds they cover                         |
| `version` / `--version`         | Print the running binary's version, VCS revision, and build time                     |

### Filters

| Flag                        | Purpose                                                                                      |
| --------------------------- | -------------------------------------------------------------------------------------------- |
| `--reviewer <login>`        | Only include reviews by specified user (case-insensitive)                                    |
| `--states <list>`           | Comma-separated states: `APPROVED`, `CHANGES_REQUESTED`, `COMMENTED`, `DISMISSED`, `PENDING` |
| `--unresolved`              | Keep only unresolved threads                                                                 |
| `--not_outdated`            | Exclude threads marked as outdated                                                           |
| `--tail <n>`                | Retain only last `n` replies per thread (0 = all)                                            |
| `--include-comment-node-id` | Add comment node identifiers to parent comments and replies                                  |
| `--author <login>`          | Filter threads to those containing a comment by this author login (case-insensitive)         |
| `--include-resolved`        | Include resolved threads (overrides --unresolved)                                            |
| `--mine`                    | Show only threads involving or resolvable by the viewer (threads list only)                  |

### Backend selection

| Flag                       | Purpose                                                                            |
| -------------------------- | ---------------------------------------------------------------------------------- |
| `--backend <name>`         | Pin monitoring to a named backend                                                  |
| `--backend-endpoint <uri>` | Connect an external backend: `unix:<path>`, `tcp:<host:port>`, or `exec:<command>` |

**Note**: Commands accepting `--body` also support `--body-file <path>` to read from a file. Use `--body-file -` to read from stdin. These flags are mutually exclusive.

See [skills/references/USAGE.md](skills/references/USAGE.md) for detailed usage. See [docs/SCHEMAS.md](docs/SCHEMAS.md) for JSON response schemas. See [docs/BACKENDS.md](docs/BACKENDS.md) for writing a monitoring backend.

## Usage

Basic workflow:

1. Start a review: `gh monitor review --start`
2. Add comments: `gh monitor review --add-comment --review-id <ID> --path <file> --line <N> --body "<msg>"`
3. Submit review: `gh monitor review --submit --review-id <ID> --event APPROVE`
4. Resolve threads: `gh monitor threads resolve --thread-id <ID>`

### Adding Reactions

Add reactions to any GitHub node (comments, reviews, etc.):

```sh
gh monitor react <comment_id> --type thumbs_up
```

Valid reaction types: `thumbs_up`, `thumbs_down`, `laugh`, `hooray`, `confused`, `heart`, `rocket`, `eyes`

When inside a git repository, `-R owner/repo` and PR number are inferred automatically.

### Viewing Reviews

`gh monitor review view` shows all reviews, inline comments, and replies:

```sh
gh monitor review view -R owner/repo --pr 3
```

Common filters:

- `--unresolved` — Show only unresolved threads
- `--reviewer <user>` — Filter by reviewer
- `--states APPROVED,CHANGES_REQUESTED` — Filter by review state

Reply to threads using the `thread_id` from the view output:

```sh
gh monitor comments reply --thread-id <ID> --body "<msg>"
```

### Managing Threads

List and resolve threads:

```sh
# List unresolved threads
gh monitor threads list --unresolved

# List only your threads
gh monitor threads list --mine

# Resolve a thread
gh monitor threads resolve --thread-id <ID>

# View full conversation for specific threads
gh monitor threads view <thread_id> <thread_id>
```

### Managing Draft Status

Check and manage pull request draft status:

```sh
# Check if PR is a draft
gh monitor draft status --repo owner/repo --pr 123

# Mark PR as draft
gh monitor draft mark --repo owner/repo --pr 123

# Mark PR as ready for review
gh monitor draft ready --repo owner/repo --pr 123

# List all draft PRs in repository
gh monitor draft list --repo owner/repo
```

### Deleting Comments

Delete a comment from a pending review:

```sh
gh monitor review --delete-comment --comment-id <comment_id>
```

This only works on comments in pending reviews. Once a review is submitted, comments cannot be deleted.

### Monitoring a PR (streaming)

The default command — invoked as `gh monitor <selector> [flags]` without a subcommand — watches a PR continuously. The `monitor` and `watch` subcommands are also available as explicit forms.

`monitor` runs continuously and emits **one event per genuinely-new change** — new review threads, general comments, failing/green CI, merge conflicts, review decisions, new commits, and merge/close. Each event is one NDJSON line on stdout, so a persistent watcher can surface each line as it arrives. The loop auto-stops when the PR is merged or closed, and idle polling backs off exponentially (capped at 5 minutes).

```sh
# Default: stream events until the PR is merged/closed (NDJSON, one event per line)
gh monitor -R owner/repo 42

# Human-readable rendered messages instead of JSON
gh monitor --text -R owner/repo 42

# One-shot: emit the current actionable state and exit
gh monitor --once -R owner/repo 42
```

**The pull request selector.** Every command that takes a pull request accepts three forms:

| Form                   | Example                                     | Notes                                           |
| ---------------------- | ------------------------------------------- | ----------------------------------------------- |
| `owner/repo#number`    | `gh monitor owner/repo#42`                  | Names its own repository, so no `-R` is needed  |
| a number with `--repo` | `gh monitor -R owner/repo 42`               | The repository comes from the flag              |
| a pull request URL     | `gh monitor https://github.com/o/r/pull/42` | Carries its own host, which wins over `GH_HOST` |

The `owner/repo#number` shorthand is the same cross-reference form GitHub's own UI uses, and the same form this tool prints in its `pr_label` field. It carries no host: it names a repository on the host the command is already talking to (`GH_HOST`, `github.com` by default). A URL carries its own host and wins over `GH_HOST`. Combining the shorthand with `--pr` follows the same rule as a URL: `owner/repo#42 --pr 42` is accepted and `--pr 7` is rejected.

**Monitor flags:**

- `--interval <seconds>` - Base polling interval (default: 300, min 10). Sets the cadence of a shared poller **this command starts**; a daemon that is already running keeps its own cadence (see [Shared poller daemon](#shared-poller-daemon))
- `--timeout <seconds>` - Maximum watch time (default: 0 = until merged/closed)
- `--ignored-bots <a,b>` - Author logins whose general comments are ignored
- `--events <kind,kind>` (alias `--only-events`) - Allowlist of event kinds to emit; suppresses every other kind. Omit to emit everything (the default). Unknown kinds are rejected so a typo fails loudly instead of silently muting what you wanted.
- `--until <kind,kind>` - Comma-separated event kinds, or `any` for the first event of any kind; exit 0 the first time one fires, not counting the replay of existing state that a watch with no baseline emits on its first poll (exit 2 if the watch ends first). A restored `--instance` cursor and a `--once` read have a baseline or are a single read, so their first batch counts. Same syntax and validation as `--events`.
- `--annotation-levels <level,level>` - Annotation levels to surface: `notice`, `warning`, `failure`, or `none`. Default: `warning,failure`. Case-insensitive; unknown values are rejected. `none` drops all annotation events.
- `--annotation-checks <check,check>` - Check names whose annotations to surface. Default: every check. Case-insensitive, matched on the whole check name. `none` drops all annotation events. The flag overrides the `annotationChecks` preference.
- `--annotation-exclude-checks <check,check>` - Check names whose annotations to suppress. Applied before the allow list, so it wins even when the same name is allowed: "everything except this" does not depend on getting the allow list right.
- `--once` - Fetch once, emit the current actionable state, and exit
- `--text` - Emit the rendered message per event instead of NDJSON

#### Watches end when their launcher exits

A monitor that outlives the process that started it polls a finished pull request forever, and a pile of such monitors shares one API budget with the sessions that are still alive ([#129](https://github.com/elecnix/gh-monitor/issues/129)). Two safeguards close that gap, both on by default:

- **The orphan guard.** A continuous watch resolves its launcher every 5 seconds and compares it with the one it captured at start. The launcher is the first ancestor that is not a wrapper: `gh` forks the extension and waits for it, so the watch's own parent never changes, and the walk looks past it to the shell, editor or agent that asked for the watch. The walk reads `/proc` on Linux and the `kern.proc.pid` sysctl on macOS. When the launcher exits, the OS reparents the wrapper (to `init`, `launchd`, or the user service manager), the resolved pid changes, and the watch ends the way a Ctrl-C ends it: exit 0, no error, no notification. A chain that ends at the system init, `init`, `systemd` or `launchd`, means the launcher has already exited, so a watch that starts or is found in that state ends on its next tick. Inside a container, pid 1 is whatever started the watch, such as the entrypoint shell or agent, or `tini` under `docker run --init`. The guard treats that pid 1 as a live launcher and waits on it, so a watch run as a container's main process keeps going until the container stops. The guard never touches the network. Set `GH_MONITOR_ORPHAN_GUARD=0` to opt out, the same convention as `GH_MONITOR_REEXEC`.
- **A dead output consumer ends the watch.** A watch whose stdout is a pipe with no reader gets `EPIPE` on its next notification; the watch treats that failed write as its exit and returns an error (exit 1) instead of streaming into the void. A caller that keeps reading is unaffected.

`--timeout <seconds>` remains the way to bound a watch's lifetime explicitly; the orphan guard covers the case where no bound was passed and the launcher disappeared.

#### The timeout is a hard deadline

The daemon's relays enforce `--timeout` on their side of the wire, and the client enforces it too ([#127](https://github.com/elecnix/gh-monitor/issues/127)): a backend that stops answering the deadline — the observed case is a sub-daemon whose broker connection dropped and that then held its watch open — cannot keep a bounded watch running past the deadline. When the client's deadline fires while the stream is still open, the watch stops, and its last NDJSON line is a `timeout` notice: the deadline that passed and, when the watch was degraded at the time, that degraded state with a pointer to read the target over REST. A stream that closed before the deadline is not a timeout and carries no such line.

`timeout` is a loop-level kind like `first-poll` and `all-clear`: it can be named in `--events`, but not in `--until` — `--timeout` is a maximum watch time, never a completion condition, and a `--until timeout` member is rejected at parse time.

#### Reducing notification noise with `--events`

By default `gh monitor` emits a notification for every event kind: every CI transition, every comment, every review, every new commit, plus the merge-blocking ones. An orchestrator or automation caller that only wants to act on a subset can pass `--events` (alias `--only-events`) with a comma-separated allowlist; events whose kind is not in the list are suppressed before they reach stdout.

```sh
# Only act on merge conflicts, newly-failing checks, and the terminal merge/close:
gh monitor -R owner/repo 42 --events conflict,new-failing-checks,merged,closed

# Watch a workflow run but only notify on completion (skip queued/in-progress):
gh monitor --run-id 30433642 -R owner/repo --events run-completed
```

The recognised event kinds are the notification template keys: `new-unresolved-threads`, `new-general-comments`, `conflict`, `new-failing-checks`, `ci-all-green`, `review-approved`, `review-changes-requested`, `review-dismissed`, `new-commit`, `merged`, `closed`, `first-poll`, `all-clear`, `timeout`, `issue-closed`, `issue-reopened`, `issue-new-comment`, `issue-mention`, `run-queued`, `run-in-progress`, `run-completed`, `repo-new-pr`, `repo-new-issue`, `check-annotations`, `degraded`. Matching is case-insensitive. An empty allowlist suppresses everything; omit the flag to emit everything.

#### Narrowing check-run annotations to the checks you care about

`check-annotations` reports the annotations a pull request's check runs posted. Two filters narrow that set, and they apply together — an annotation survives only when its level **and** its check name pass.

`--annotation-levels` filters by severity: `notice`, `warning`, `failure`, or `none`. It defaults to `warning,failure`.

`--annotation-checks` filters by check name: a comma-separated allowlist, matched case-insensitively on the whole name. Omit it and every check's annotations are reported.

```sh
# Wake only when the dupdelta check posts a new duplication finding:
gh monitor -R owner/repo 42 --annotation-checks dupdelta --annotation-levels warning
```

Without the check-name filter, that watch wakes on every annotation any check posted — and a pull request that runs the same job six times posts the same deprecation warning six times, which buries the one finding the consumer wanted. The check name is already part of the snapshot, so filtering it costs nothing extra to fetch.

The filter can also be set in the preferences file, which is where a standing preference belongs:

```sh
gh monitor prefs set '{"annotationChecks": ["dupdelta"]}'
```

`--annotation-checks` overrides the stored value when it is set, the way every other flag in the command does; an empty stored list means "every check". `none` drops all annotations, and `gh monitor prefs set '{"annotationChecks": null}'` clears the stored list.

`--annotation-exclude-checks` (preference `annotationExcludeChecks`) is the deny list, and it composes with the allow list rather than replacing it: an excluded check is dropped whatever the allow list says. It exists because an allow list is a single point of failure — one typo in a check name and the watch goes silent, with nothing to distinguish that from a quiet pull request.

So the mistake is reported instead of hidden. When an allow-listed name matches no check run in the payload, the watch emits one `degraded` notice naming the names that matched nothing and the checks that were actually seen:

```
⚠️ annotation filter matches no check on this payload: tst (node 20) not seen;
the checks here are lint, dupdelta. Fix --annotation-checks or the annotationChecks preference.
```

It is said once per watch, not every poll, and `none` is not reported — a deliberate mute is not a typo.

Both filters are applied when the snapshot is built, not when the event is emitted, so a filtered-out annotation never reaches the diff and never re-fires as "new" on a later poll.

The snapshot query carries no annotation counts, so the daemon reads them over REST from the commit's check runs. It reads when a run appears, changes status or conclusion, or completes, and otherwise once every five minutes, so an idle target costs at most 12 REST calls an hour instead of one per poll. A late annotation on a run that already completed is reported within five minutes. A count read that fails, including a 403 or 429 for a spent REST budget, keeps the previous counts and the watch alive, and the next poll reads again.

#### Exiting when a condition fires with `--until`

`--events` shapes what is streamed; `--until` turns the watch itself into an await: it takes the same comma-separated set of event kinds (validated identically, so a typo fails loudly) and ends the watch the FIRST time any member fires — any member, not all of them. The triggering event is always written to stdout before exiting, even when `--events` would have suppressed it, so the caller can tell what woke the watch.

An await waits for a change. A watch with no stored position announces the target's current state on its first poll, and that announcement never satisfies `--until`: a fresh `--until ci-all-green` on an already-green pull request keeps watching rather than exiting on the state it started in. A watch restored from a named `--instance` cursor has a real baseline, so a change in its first batch does satisfy `--until`. When the question is "is it green right now", read once instead of waiting.

```sh
# Wake as soon as CI turns all green or starts failing, for at most 30 minutes:
gh monitor -R owner/repo 42 --until ci-all-green,new-failing-checks --timeout 1800

# Exit the moment the PR merges:
gh monitor -R owner/repo 42 --until merged

# Wake on anything at all, including kinds added in later releases:
gh monitor -R owner/repo 42 --until any
```

The keyword `any` (alias `any-event`) means "the first event of any kind", so the caller needs no hand-written kind list that goes stale. It combines with named kinds without harm. Unlike a named member, `any` counts only events that `--events` lets through, so `--events` and `--until any` compose: `--events merged,closed --until any` wakes on the first merge or close.

The exit code carries the answer: **0** means the condition was met (the triggering event was reported, then the watch exited), and **2** means the watch ended without the condition firing — the `--timeout` deadline passed or the target stream closed. A deadline that passed while the watch was still open ends with a `timeout` line saying so (see [The timeout is a hard deadline](#the-timeout-is-a-hard-deadline)). `--timeout` stays a maximum watch time, never a completion condition. A Ctrl-C is still just a cancel and exits 0. With `--once`, the single snapshot is the whole watch: exit 0 if a set member is present in that snapshot, else 2.

The flag is applied at the consumer layer, so it behaves identically whichever transport serves the watch — the shared-poller daemon, an out-of-process backend, or the in-process `--once` path.

A continuous watch counts only changes that happen after it starts ([#232](https://github.com/elecnix/gh-monitor/issues/232)). Its first poll reports the state that was already true as one batch of events, starting with `first-poll`. The watch prints that batch, but the batch does not end the watch. `--until ci-all-green` on a pull request that is already green waits for the next green transition. `--until merged` on a pull request that is already merged prints `merged` and exits 2 when the stream closes. `first-poll` itself never ends a watch, under a named member or under `any`.

A watch that resumes from a named `--instance` cursor has a baseline, so its source sends no replay. Its first batch contains what changed since the cursor, and that batch counts. A `--once` read asks for the current state, so its one batch counts too. To act on the current state and then wait for a change, read the state with `--once` first, then start the watch.

`degraded` reports that an API surface (graphql or rest) could not be read. It is emitted per **episode**, not per failed poll, so an outage costs a consumer a handful of notifications instead of one per poll: once when a surface degrades, once more if the error message changes while it stays degraded, and once — a ✅ recovery notice — when the next successful poll shows it is back. The recovery notice **declares the gap** ([#99](https://github.com/elecnix/gh-monitor/issues/99)): events missed during the blind window are not replayed afterwards — the cursor contract advances only on successful fetches — so the notice carries `degraded_from`/`degraded_to` RFC 3339 timestamps of the blind window and says events between them were not observed and will not be replayed. A caller that knows it has a hole can backfill from REST; a caller that does not know it has a hole cannot. The notice names what the failed read stopped **delivering**, not just which API failed: a PR's check outcomes, head commit, and mergeability ride the same GraphQL query as its comments and reviews, so a failed PR query can suppress check outcomes even though the tier system never sheds them ([#98](https://github.com/elecnix/gh-monitor/issues/98)). When a degraded read stops watching some surfaces, the event lists them in `degraded_surfaces`, the built-in sentence appends `; no longer delivering: …`, and custom templates interpolate the list as `{degradedSurfaces}`. Like every other kind it has a preferences template key (rewordable in the preferences file) and can be included in or excluded from `--events`; leaving it out of an allowlist mutes the warnings entirely.

`ci-all-green` means every check named in `passed_checks` passed on commit `head_sha` when the rollup was read at `timestamp`, with none failing or pending. A check is judged by its newest run: a re-run of a check that is still in flight beside the completed attempt it replaced reads as pending, never as passed, and a cancelled attempt whose suite can still post its replacement reads as pending, never as failing. A cancellation with no newer run of the name stays a failure ([#209](https://github.com/elecnix/gh-monitor/issues/209), [#243](https://github.com/elecnix/gh-monitor/issues/243), [#244](https://github.com/elecnix/gh-monitor/issues/244)). A check that a rerun or a push removed from the rollup counts as not passed, and the verdict never arrives in the same read as the push that set that head; on a read whose suite list is truncated, a vanished check may instead have fallen out of the readable window, so that read reports the verdict unverified rather than withholding it. A `ci-all-green` that names no passed check, such as one from a sub-daemon built before this rule, is still delivered, with `green_unverified: true` and a message ending in `⚠ unverified`. Treat it as "nothing failed among the checks the sender could read", not as a pass ([#239](https://github.com/elecnix/gh-monitor/issues/239)). Every check suite on the head commit is read, not only the newest 50: the read pages backwards up to 500 suites. A read that is still truncated at that limit reports the green, with `green_unverified: true` and a message that names the truncation, so a watch on such a head gets a verdict it can judge instead of waiting for one that cannot arrive.

A workflow run that ends in `startup_failure` creates a check suite with no check runs, so the PR's check rollup shows only the other workflows. `gh monitor` reports it as a `new-failing-checks` entry that names the workflow and the run URL and says the workflow never started, so its checks and comments will not arrive. A watcher that stops on failures stops on it, `ci-all-green` does not fire while it stands, and each run is reported once.

When GitHub rate-limits a PR watch's GraphQL query, the watch reads the PR over REST until GraphQL answers again ([#123](https://github.com/elecnix/gh-monitor/issues/123)). The REST and GraphQL budgets are separate, so REST usually has room left. The REST read covers state, merge, head commit, mergeability and check outcomes, so `merged`, `closed`, `new-commit`, `conflict`, `new-failing-checks` and `ci-all-green` still fire and `--until merged` still exits on the merge. Comments, review threads, reviews and annotations need GraphQL. They keep their last-known values while REST mode lasts, and the `degraded` notice that starts REST mode lists them in `degraded_surfaces`. That notice says "reading PR state over REST because GraphQL is exhausted until HH:MM" and carries `degraded_surface: "rest-mode"` and the reset time in `degraded_reset_at`. Its `degraded_from` is the last successful GraphQL read. A second notice says when the watch reads over GraphQL again and closes the window with `degraded_from`/`degraded_to`, like the recovery notice above. The first GraphQL read after REST mode reports comments and threads still present, late. Changes that began and ended inside the window, and anything past the query's last 25 comments or threads, need a REST backfill. A merge or close read over REST ends the watch before GraphQL answers again, so no catch-up read runs. A caller that needs comments and reviews from that span reads them over REST starting at `degraded_from`. The daemon takes the budget from the `X-RateLimit-*` headers of its own API responses, because `GET /rate_limit` has reported a full GraphQL budget while real calls failed. For the tier decisions, it reads that endpoint only when no response of the current window gave a reading. The rate-limit floor accepts only a reading younger than a minute.

REST mode spends the account's REST budget, which the people and tools on the account need too, so a poll costs two calls: the pull request and one page of check runs. A failing or running check run already rules out green, so the poll stops there.

Once every run has passed, the read confirms green with the combined commit status and one page of 100 check suites, once for each head commit and set of check runs. It pays both calls. The check-runs endpoint lists neither a queued or failed third-party suite without runs nor a failing commit status, and either one holds CI back.

A listing that stops short of its total marks the green `green_unverified`, as a GraphQL read does.

A later poll of the same head whose runs are unchanged reuses that confirmation for five minutes. The read it reuses found every suite completed without failing and every status final and passing. After that window the next poll pays the confirmation calls again, so the watch reports a status re-posted at the same head within five minutes.

The next poll reads again when the confirmation found a failure, because a retried external check can post a new status at the same head without changing any check run. A new head costs one more call, for its commit message.

The daemon stops polling before it spends the account's last requests. When the REST budget or the GraphQL budget has fewer than 500 requests left, every watch leaves that budget alone. Under the REST floor every watch pauses. Under the GraphQL floor a PR watch reads over REST, as in REST mode, while REST stays above its floor, and a watch on any other target that needs GraphQL pauses.

Each paused watch gets one `degraded` notice with `degraded_surface: "rate-limit-floor"` and the reset time in `degraded_reset_at`. A floor pause sheds nothing, so that notice leaves out the `degraded_surfaces` list, and its timer and its wakes both wait for that reset. The first read after the reset is the catch-up read, announced by a notice that says polling resumed. For each budget, the daemon reads the headers of responses no older than a minute. Without one, it asks `GET /rate_limit`, which costs no budget, at most once a minute for all watches together.

A watch that waits for a budget reset resumes at a random point within one interval after it. That holds for a pause under the floor and for a wait set by a spent GraphQL budget, so the daemons on an account don't all read in the same second when the window opens.

A broker `check_run` or `check_suite` event names a repository and no pull request, so it wakes every watch on that repository, and one CI run posts dozens of them. The daemon lets each watch fetch on a wake at most once per 30 seconds. Wakes inside that window merge into one fetch at its end. That fetch reads the last event.

`new-unresolved-threads` and `new-general-comments` events carry a rich `detail` body — the thread/comment location, author, text, a diff excerpt centered on the anchored line, and the exact commands to reply/resolve or 👍-acknowledge — so a consumer can act without extra API calls. In `--text` mode the PR label and commit SHA are wrapped in OSC-8 hyperlinks (clickable in supporting terminals, plain text elsewhere) and any `detail` body is printed, indented, beneath the message.

Set `retriggerComments: true` in the preferences file to re-emit every open unresolved thread and general comment on _each_ poll (instead of only genuinely-new ones). This is chatty and effectively disables the idle backoff, so pair it with a longer `--interval`. Check/CI/review/commit/state events still de-duplicate normally.

Notification wording is templated and user-overridable via `${XDG_CONFIG_HOME:-~/.config}/gh-monitor/preferences.json`. Use the [`prefs`](#managing-preferences) command to view and edit it without touching the file by hand.

#### Use with Claude Code

`monitor` is designed to be wrapped by [Claude Code](https://claude.com/claude-code)'s persistent `Monitor` tool: each NDJSON line becomes a session notification, so the agent reacts to review comments, CI failures, conflicts, and new commits as they happen. The command handles polling and change-detection; the harness handles delivery and turn-batching (events that arrive mid-turn are queued and flushed when the turn ends).

In practice you don't write the tool call yourself — you ask Claude Code in plain language, e.g.:

> Monitor PR 42 in this repo and address review comments as they come in.

Claude then registers a persistent monitor whose command is this tool:

```
Monitor({
  command: "gh monitor -R owner/repo 42",
  persistent: true,
  description: "PR owner/repo#42 events",
})
```

The watch runs in the background while Claude works, and **auto-stops** when the PR is merged or closed. To stop it earlier, tell Claude to stop monitoring (it calls `TaskStop`). Because 👍-acknowledged comments are dropped from the stream, the loop-breaker is: reply/fix, then resolve the thread or react 👍 — that item won't notify again.

See [docs/CLAUDE_CODE.md](docs/CLAUDE_CODE.md) for the full guide, the event→reaction mapping, template customization, and a hook that auto-suggests monitoring right after `gh pr create`.

### Monitoring a branch (ref watch)

Use `--ref <branch>` to watch a remote branch's head: each poll fetches the ref's current OID, author, headline, and CI state, emitting `new-commit` when someone pushes, plus `new-failing-checks` and `ci-all-green` for that branch's checks. This is the counterpart to PR watching for shared branches — most often "tell me when `main` moves so I know to rebase."

```sh
gh monitor -R owner/repo --ref main
```

The first poll normally establishes the baseline silently: whatever the branch points at when the watch starts is treated as already-seen. That is correct for a standing watch but wrong when the caller last looked at the branch _before_ starting it — a push landing in that gap is silently absorbed into the baseline and never reported. `--baseline <oid>` closes this race: pass the commit OID you actually observed (never re-derive it at watch time), and the first poll diffs against it instead.

```sh
# The agent observes the branch, sees this output, then passes the OID verbatim:
git fetch origin && git rev-parse origin/main
# → 3f9c2ab1def0123456789abcdef0123456789ab
gh monitor -R owner/repo --ref main --baseline 3f9c2ab1def0123456789abcdef0123456789ab
```

The OID is resolved through GitHub at startup, so a short SHA expands to the exact full form the API reports and a typo'd or inaccessible SHA fails loudly instead of silently never matching; check state at observation time is captured too, so only _newly_ failing checks surface. `--baseline` requires `--ref` and cannot be combined with `--instance`, whose stored cursor already provides a baseline.

### Monitoring a workflow run

Use `--run-id <id>` to watch a **single GitHub Actions workflow run** until it reaches a terminal conclusion. This works for any non-PR run — deploy workflows on `main`, `workflow_dispatch` runs, scheduled runs, etc. — and is the counterpart to PR CI watching: instead of polling a PR for check suites, it polls the run's `status`/`conclusion` and emits one event per genuinely-new transition (`run-queued`, `run-in-progress`, `run-completed`). The loop **auto-stops** when the run's status becomes `completed`.

The run id is the numeric id in a run's URL: `…/actions/runs/<id>` (also `databaseId` from `gh run list`).

```sh
# Watch run 30433642 until it completes (NDJSON, one event per line)
gh monitor --run-id 30433642 -R owner/repo

# One-shot: emit the current state (e.g. a run already finished) and exit
gh monitor --run-id 30433642 -R owner/repo --once

# Human-readable rendered messages instead of JSON
gh monitor --run-id 30433642 -R owner/repo --text
```

The `run-completed` event carries the run's `conclusion` (`success`, `failure`, `timed_out`, `cancelled`, `neutral`, `action_required`, `stale`, `skipped`) as structured JSON, plus `run_id`, the run URL, and the head commit. When the conclusion is a failure variant (`failure`, `timed_out`, `cancelled`, `action_required`), the event also carries a `detail` body holding the **last** 50 lines of the failed-job logs (`gh run view <run-id> --log-failed` puts the error at the end), so an agent can diagnose the failure without an extra turn. A longer log is truncated explicitly: the body's first line says how many earlier lines were dropped and names the exact command that fetches the whole failed-step log — `gh run view <run-id> --repo <owner>/<repo> --log-failed` — so nothing about the failure is out of reach. A run watch polls about once a minute and does not back off while the run is quiet; a shorter `--interval` lowers that. The same `--interval`, `--timeout`, `--once`, `--text`, and `-R` flags apply. `--run-id` is mutually exclusive with the PR selector and `--ref`/`--commit`/`--issue`.

### Monitoring a repository (merge-readiness view)

Use `--repo` alone (without a PR number, ref, commit, issue, or run-id) for a **repo-wide merge-readiness view**: one aggregate line per cycle showing which PRs are ready to merge and what every blocked PR is waiting for. This replaces the previous per-PR event stream — which answered "what appeared?" — with the answer to "what can I merge right now, and what is each blocked PR waiting on?"

```sh
# One-shot: show the merge-readiness snapshot and exit
gh monitor -R owner/repo --once

# Continuous: poll on the configured interval
gh monitor -R owner/repo --interval 60

# Human-readable rendered messages instead of JSON
gh monitor -R owner/repo --once --text

# Classify readiness as a specific viewer
gh monitor -R owner/repo --once --viewer octocat
```

**Output format** — one line per cycle:

```
staging=success open=9 ready=[959 957] not-ready=[958(needs-codeowner) 956(awaiting:review) 828(red:gofmt)] others=[953@dependabot:red 573@octocat:ready]
```

**Buckets:**

- **ready** — authored by the viewer, mergeable, all required checks present and green
- **not-ready** — authored by the viewer, with a reason (`CONFLICTS`, `red:<check>`, `pending:<check>`, `awaiting:<check>`, `needs-codeowner`, `changes-requested`, `no-ci`, `mergeability-unknown`, `truncated`, `ruleset:<error>`)
- **others** — authored by someone else; reason always included. Non-viewer PRs that would be \"ready\" appear as `others` with reason `ready` — the viewer can review and merge them.
- **unknown** — surfaced explicitly rather than silently dropped (indicates a bug)

Every open PR appears in exactly one bucket and the counts reconcile against the open total. A degraded API read produces `staging=degraded` rather than silently omitting or guessing.

**`--viewer <login>`** sets whose perspective to classify from (default: authenticated user, resolved from the `gh` CLI). This determines:

- `BLOCKED` + viewer's own PR → `needs-codeowner` (GitHub never counts self-approval; needs a different code owner)
- `BLOCKED` + someone else's PR → `awaiting:review` (the viewer can review and merge)

**Flags:**

- `--viewer <login>` - GitHub login to classify readiness by (default: authenticated user)
- `--interval <seconds>` - Polling interval (default: 300, min 10)
- `--timeout <seconds>` - Maximum watch time (default: 0 = run forever)
- `--once` - Fetch once, emit the current readiness snapshot, and exit
- `--text` - Emit the formatted line instead of NDJSON

#### Named instances with resumable cursors

`--instance <name>` enables a per-instance cursor so a restart resumes from where it left off. For **repo targets**, the cursor is an item-creation timestamp — only items created after the cursor are emitted. For **PR and issue targets**, the cursor stores the last-delivered snapshot, so a restart re-diffs from that stored baseline and delivers everything that changed while offline (CI going red, reviews landing, comments arriving).

Without a named instance, every restart replays the full backlog as "New PR" — correct on first run but a flood on every subsequent restart.

```sh
# Named instances: each maintains its own independent cursor
gh monitor -R owner/repo --instance orchestrator    # resumes from its cursor
gh monitor -R owner/repo --instance agent-pr-957    # independent cursor
gh monitor -R owner/repo 42 --instance agent-pr-42  # PR monitoring with resume

# A brand-new instance starts at "now" — no pre-existing items are emitted
gh monitor -R owner/repo --instance fresh-watcher

# Opt into the backlog with --from-beginning
gh monitor -R owner/repo --instance fresh-watcher --from-beginning

# Manage cursors: list and reset
gh monitor instances list                # id, repo, cursor position, last seen
gh monitor instances reset orchestrator  # replay from the beginning next run
gh monitor instances reset --all         # delete every cursor
```

Cursors are independent — advancing one instance's cursor never affects another. The unnamed invocation (no `--instance`) keeps today's stateless behaviour exactly. Cursor files live under `~/.config/gh-monitor/instances/` and are written atomically (temp file + rename) so a crash mid-write leaves the previous state intact. Two processes using the same instance name observe last-writer-wins semantics.

### Shared poller daemon

When many agents watch the same target (an orchestrator plus each agent watching the PR it owns), polling from each process is N independent fetches for the same data. The `daemon` command runs a long-lived process that maintains **one fetch loop per watched target** and fans each fetched snapshot out to every attached `monitor` client, so N processes share a single fetch ([#34](https://github.com/elecnix/gh-monitor/issues/34)). Every watch is served by that daemon, which a `monitor` command starts on demand if none is listening ([#76](https://github.com/elecnix/gh-monitor/issues/76)).

```sh
# Start the daemon (runs until SIGTERM/SIGINT)
gh monitor daemon --interval 60

# Now any number of `gh monitor` clients watching the same PR share one fetch
gh monitor -R owner/repo 42
gh monitor -R owner/repo 42 --text
```

The poller's cadence belongs to the daemon, not to the watching client: one poller is shared by every watcher on a target, so its rate cannot be per-watch. `gh monitor --interval N` therefore only takes effect when **that same command** starts the daemon — it is passed down as the daemon's own `--interval`. Against a daemon that is already running, the value is not applied and the command says so on stderr; set the running daemon's cadence with the `pollInterval` preference, or restart it with `gh monitor daemon --interval`. The one exception is the repo-wide readiness view (`gh monitor -R owner/repo` with no target), which polls in-process and honours `--interval` directly.

A `monitor` client detects the daemon via its Unix socket and streams from it instead of polling. When no daemon is running, `monitor` **auto-starts** one (a detached background process) and then connects, so you get shared polling without a manual `daemon` step. Each client keeps its **own baseline** snapshot, so consumption by one client never suppresses delivery to another — the core requirement behind [#32](https://github.com/elecnix/gh-monitor/issues/32).

Since [#76](https://github.com/elecnix/gh-monitor/issues/76) the daemon is the single watch code path: it multiplexes every target kind (pull requests, refs, commits, issues, workflow runs, whole repositories), and watching **requires** it — if no daemon can be attached, the client fails with an error naming the fix rather than silently polling in-process. The in-process polling loops were deleted. `--once` is the exception: it is a single fetch, answered in-process by the built-in backend (through the same one-shot hub path the daemon serves), so a one-shot read never spawns or requires a daemon.

Concurrent auto-starts are race-safe: at most one daemon binds a socket (a second `Listen` refuses to steal a live daemon's socket), so several clients starting at once share a single fetch loop rather than each spawning their own.

The daemon is **persistent once started** ([#69](https://github.com/elecnix/gh-monitor/issues/69)): it has no idle timeout and never exits for lack of attached clients. Auto-start only works if the daemon outlives the client that bootstrapped it — a fleet of short-lived watchers must not spawn a fresh daemon on every invocation. It serves until SIGTERM/SIGINT, or until a successor daemon completes an upgrade handoff.

#### Self-update

A resident daemon can also keep itself current. Set `selfUpdate` in the global preferences file (`gh monitor prefs set '{"selfUpdate": "30m"}'`) and the daemon periodically runs `gh extension upgrade gh-monitor` itself. The value is a Go duration (`"30m"`, `"2h"`), or `"1"`/`"true"` for the default hourly cadence; `""`, `"0"`, `"false"`, or null disables it (the default). When an upgrade lands, the existing handoff machinery takes over seamlessly — connected watchers ride across with no replay and no lost polling state.

Self-update is a **global-only setting** ([#82](https://github.com/elecnix/gh-monitor/issues/82)): it is read from the operator's `preferences.json` and nowhere else — not from any per-project config — because upgrading the installed binary is a machine-wide act that no single checkout should decide. A value that does not parse is rejected at set time rather than becoming a silent no-op, and the removed `GH_MONITOR_SELFUPDATE` environment variable is no longer honored: a daemon that still sees it set says so loudly and points at the new location.

It works identically whether or not sub-daemons are configured ([#84](https://github.com/elecnix/gh-monitor/issues/84), [#88](https://github.com/elecnix/gh-monitor/issues/88)): there is one daemon process owning the socket and the polling hub either way. An upgrade hands off seamlessly over the socket — watched targets and connected watchers ride across with no replay and no lost polling state — and the daemon relaunches its configured sub-daemon children on the new binary as it exits.

It only runs when the daemon was launched through its runtime copy (otherwise the installed file could not be rewritten anyway), and a failed check is logged and retried — never fatal, never disruptive to serving.

#### Poll cadence

The daemon poller's cadence is configurable from the global preferences file ([#90](https://github.com/elecnix/gh-monitor/issues/90)), so scheduled API spend can be tuned without restart-forgetting-flag discipline. The operating policy these settings express: **scheduled polling is a slow trickle that only exists as insurance against event loss** — timely updates arrive via a broker wake or a new subscriber's initial fetch, never from a timer.

```sh
gh monitor prefs set '{"pollInterval": "10m", "idlePollCeiling": "6h", "pollWhenBrokerHealthy": false}'
```

- `pollInterval` — the poller's base cadence, overriding `--interval`. A Go duration (`"10m"`), or `""`/`"0"`/`"false"` to keep the flag/built-in default (5 minutes as of [#90](https://github.com/elecnix/gh-monitor/issues/90)). This governs busy targets and the first few no-change polls.
- `idlePollCeiling` — caps the exponential idle backoff for every target, busy or quiet, broker-healthy or not, replacing the built-in 300s ceiling. A Go duration (`"6h"`).
- `pollWhenBrokerHealthy` — default `true`. Set to `false` and timer-driven fetching suspends for the repositories the broker has actually been delivering events for; the moment the broker degrades, an immediate fetch resumes (the transition itself wakes every poller), and a `degraded` notice follows if the broker stays down for two minutes. Repositories the broker does not carry keep polling on the normal cadence regardless — see [broker coverage](#broker-coverage-is-per-repository). Requires the broker transport below.

All three are global-only settings beside `selfUpdate`, read at daemon start; invalid values are rejected at set time. `gh monitor prefs set` says so when a daemon-read key changes, and `gh monitor reload` applies the change immediately: it swaps in a successor daemon through the same in-memory handoff an upgrade uses, so watched targets, poller state, and connected watchers carry across — a reload, not a cold restart.

The socket path honours `$GH_MONITOR_SOCK`, then `$XDG_RUNTIME_DIR/gh-monitor.sock`, then `~/.cache/gh-monitor/daemon.sock`. Set `GH_MONITOR_AUTOSTART=0` to keep auto-start off (a client then fails with a clear error when no daemon is running, instead of spawning one). An explicitly configured external backend (`--backend-endpoint` / `$GH_MONITOR_BACKEND_ENDPOINT`) skips daemon attachment entirely — it is an authoritative operator choice for whatever kinds it declares.

#### Eyes on notification

By default every comment a delivered notification is about gets a 👀 reaction — the thread's first comment, general PR comments, and issue comments — so humans on the PR can see an agent received the notification. It is evidence of delivery, not of action: a wedged agent's 👀 still shows, and the loop-breaker remains the 👍 the consumer adds after acting. The hook fires through the same `--events` boundary as the notification itself, so a suppressed kind is never acknowledged, and a failed reaction costs one stderr line, never the watch. Turn it off with:

```sh
gh monitor prefs set '{"reactOnNotify": false}'
```

#### Upgrading while watchers run

`gh extension upgrade` rewrites the installed binary in place, which Linux refuses with "text file busy" while any process has it mapped — and the daemon's whole job is to stay resident. Upgrades are therefore seamless end to end ([#73](https://github.com/elecnix/gh-monitor/issues/73)):

- **The installed file is never busy.** A resident command — the daemon, or a continuous `monitor` watch — launches from a runtime copy of the binary (`$XDG_RUNTIME_DIR/gh-monitor/`, falling back to the user cache dir) instead of the installed file, so the installed file is only ever exec'd for the instant of launch and the upgrade can rewrite it in place. The copy's name is derived from the binary's identity (`gh-monitor-<key>`), so two builds launched at the same time can never overwrite each other's copy — a shared "current copy" path made a launch able to exec a different build than its own. Copies are written once and pruned after a day when unused. Set `GH_MONITOR_REEXEC=0` to disable the relaunch and run from the installed path (the pre-#73 behaviour; upgrades then require stopping the daemon first).
- **The daemon adopts the new version by itself.** A resident daemon watches the installed binary; when an upgrade lands, it spawns the new binary, which performs an **in-memory handoff**: over the existing socket it receives the old daemon's watching state — every watched PR's last snapshot, backoff state, query tier, cached ruleset, and each connected watcher's baseline — and then the listening socket itself (passed as a file descriptor, so the socket path is never unbound). The old daemon exits cleanly; the new one serves in its place. No state file is written, and the takeover is seamless by construction:
  - **Watchers survive.** A connected `monitor` process sees its stream end, says so loudly once, reconnects to the same socket, and resumes from the baseline it was last shown — no second first-poll, no replay of what it already reported. Only what actually changed during the switchover is delivered. The daemon closes the stream with `{"closing":"handing the socket to its successor"}` before it goes, so the watch says the daemon closed the stream and why, instead of reporting a connection that broke ([#246](https://github.com/elecnix/gh-monitor/issues/246)).
  - **No polling state is lost.** The successor continues each PR's poll continuity instead of starting cold, so an upgrade does not re-fetch storm GitHub or re-notify watchers.
  - **No gap.** The successor serves on the adopted listening socket before the predecessor exits, so clients that probe the socket during the upgrade always find a daemon. A successor that fails to take over is announced loudly, and the old daemon keeps serving.

If the running daemon predates the handoff protocol, the new start fails with the ordinary "socket in use" error and clients keep using the old daemon — stop it by hand to complete that one upgrade. Watchers running a build older than the reconnect support still end their watch on a daemon change, as they always did.

#### Running under a service manager

A service manager that supervises the daemon (`Type=simple`, `Restart=always`, `KillMode=control-group`) used to make the choice above impossible: with the relaunch enabled the handoff _lost a race_ — the successor adopted the socket inside the unit's cgroup, the predecessor exited, systemd read that as the service exiting and killed the successor too, and `Restart=always` started a cold daemon. Every upgrade was then a restart that discarded watchers and state. Running with `GH_MONITOR_REEXEC=0` avoided that but kept the installed file mapped, so upgrades failed with `text file busy` instead.

That is fixed ([#193](https://github.com/elecnix/gh-monitor/issues/193)). Ship [`contrib/systemd/gh-monitor-daemon.service`](contrib/systemd/gh-monitor-daemon.service) and [`contrib/systemd/gh-monitor.socket`](contrib/systemd/gh-monitor.socket):

```sh
install -Dm0644 contrib/systemd/gh-monitor.socket contrib/systemd/gh-monitor-daemon.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now gh-monitor.socket gh-monitor-daemon.service
```

What each piece does:

- **`Type=notify` + `NotifyAccess=all`.** The daemon reports `READY=1` once it serves, and an upgrade successor sends `MAINPID=<itself>` _before_ it asks for the listening socket, so systemd already knows the service's main process when the predecessor exits. A `STOPPING=1` is sent on SIGTERM, so `systemctl --user stop` reports a stop instead of a disappearance. Nothing is sent when `$NOTIFY_SOCKET` is unset, so an unsupervised daemon behaves exactly as before. Nothing is sent either by a daemon outside the unit's service cgroup, such as one started from a shell that inherited `$NOTIFY_SOCKET`: the manager accepts a main-pid change only for a process it supervises, so the daemon decides from its own cgroup membership. The socket's peer credentials would not do, because a handoff inherits the listening socket and the kernel keeps naming the daemon that created it. Sub-daemons are launched without `$NOTIFY_SOCKET`, so none can speak for the unit.
- **Socket activation.** With `gh-monitor.socket`, systemd holds the listening socket for the whole session. A restart, crash, or upgrade no longer has to move the socket, and a client's `connect()` never finds it missing. The daemon adopts the passed descriptor and never unlinks that path. Without the socket unit it binds the path itself, as before.
- **Reload spawns from inside the daemon.** `gh monitor reload` (and `systemctl --user reload`) asks the _daemon_ to start its successor, so the successor inherits the unit's cgroup and `INVOCATION_ID`. A successor started by a client would land outside the unit and be killed with it, so a daemon reports that it is being asked to hand off to a process from a different service instance and **refuses** — one healthy daemon keeps serving instead of two daemons taking turns dying.
- **The relaunch stays on.** `GH_MONITOR_REEXEC` is not set in the unit: the daemon runs from its content-addressed copy, so the installed file is writable and self-update works under systemd.

##### When two daemons hold the path

A daemon that binds the path while the socket unit is serving it unlinks the manager's socket, and from then on two processes each believe they own it. Wake events stop, because the broker connection belongs to the process nobody can reach, and `doctor` names whichever daemon it dialed. The bind refuses a path whose liveness probe did not prove the daemon is gone, and a socket-activated daemon records itself as the path's owner, so a start on a loaded machine can no longer read a slow probe as a crashed daemon ([#250](https://github.com/elecnix/gh-monitor/issues/250)). When it has still happened, `doctor` reports the split: it compares the listening sockets the kernel says are bound to the path with the `MainPID` systemd reports for `gh-monitor-daemon.service`, and fails instead of printing `ok`.

Recover in the reverse of the natural order. Restarting the socket unit first fails with `Socket service gh-monitor-daemon.service already active, refusing`, and leaves the socket unit inactive:

```sh
systemctl --user stop gh-monitor-daemon    # 1. the unit's daemon stops
kill <pid doctor named>                    # 2. the daemon that is not the unit's
systemctl --user restart gh-monitor.socket # 3. the manager binds the path again
systemctl --user start gh-monitor-daemon   # 4. the daemon serves the path
```

Step 3 is a `restart` because a socket unit that is still active has kept the listening socket it bound before the path was taken, so it has to rebind the path; on a socket unit that failed, `restart` starts it.

#### Watching the fleet: `gh monitor doctor`

Polling belongs to the daemon alone. A `monitor` process that cannot reach its daemon reports an error and asks for the daemon to be restarted — it never falls back to polling by itself, because a watcher outside the daemon is invisible to the daemon's log, unaffected by broker coverage, immune to upgrades, and spending the same GitHub quota as everybody else. Enough of them exhaust the account's GraphQL budget and break unrelated `gh` commands.

`gh monitor doctor` makes that state visible:

```sh
gh monitor doctor            # report; exit non-zero if any watcher polls alone
gh monitor doctor --reap     # also stop unattached watchers older than --min-age (default 5m)
```

It lists the resident daemon (pid, socket, whether it is supervised or socket-activated, and every connected client with the targets it watches), scans the machine for every running `gh-monitor` watcher, and says which ones the daemon is not serving. It also joins the kernel's socket table to the service manager: every listening socket bound to the path, with the processes holding each one, and the `MainPID` of `gh-monitor-daemon.service`. Two listening sockets on one path, or a daemon that answered under a pid other than `MainPID`, is a split, and `doctor` names the pids instead of printing `ok` ([#250](https://github.com/elecnix/gh-monitor/issues/250)). A watcher younger than `--min-age` is reported as _just started_, not as an orphan, so reaping never races a client that is still connecting. The process scan and the socket-owner scan need Linux `/proc`; the daemon's own report works everywhere.

#### GitHub Event Streams (automatic)

Pull-request watches are served by GitHub Event Streams when the token's account has the preview. An Event Streams subscription pushes a change over Server-Sent Events as it happens, so a review, a check suite finishing, a push, a merge conflict or a state change wakes the daemon's authoritative fetch instead of waiting for the next tick. Nothing is configured and no flag changes: the daemon probes once, caches the answer, and falls down the chain when the answer is no or the stream breaks. The chain is Event Streams first, the [broker transport](#broker-transport-optional) next when one is configured and carries the repository, and interval polling as the safety net. See [Using GitHub Event Streams](https://docs.github.com/en/integrations/how-tos/using-github-event-streams) for the API this uses. The preview is GitHub.com only, and a token from another host is never offered the subscription.

**Detection is one cached probe.** At startup the daemon reads the account's active subscription list, the cheapest read the API offers, and treats `403` (`Event subscriptions are not enabled for this account`) as "not enabled". The verdict is cached for six hours when enabled and one hour when disabled, because a preview rollout can enable an account without notice. Event Streams that is enabled but unreachable is re-probed every ten minutes. A `403` seen on a real subscription call flips the cached verdict at once, so every watcher falls back together rather than each one finding out alone. Set `GH_MONITOR_EVENT_STREAMS=off` to skip the probe entirely, or `on` to re-probe past a cached refusal at startup; neither forces a stream onto an account GitHub refuses.

**A stream is a wake path, never a source of state.** An event says that something changed and names an `api_url`; it does not say what changed, and a stream delivers nothing that happened while it was closed, because there is no replay. Every event therefore wakes one fetch through the hub's existing GraphQL/REST path, and every update's content comes from that fetch. This is the same split the broker transport makes, for the same reason: a watcher that inferred state from a stream would read an event missed during a reconnect as "nothing changed". Opening a stream is preceded by one catch-up fetch, which is what closes the gap a reconnect leaves behind.

**A stream that drops says so once.** A dropped stream, a refused subscription, or GitHub answering `subscription_ended` at expiry falls back within the same watch: the broker takes it if it covers the repository, polling otherwise, and the daemon writes one line naming the backend that took over — at once for a stream that had been serving, and once the retries add up for one that never stayed open. A retry that keeps failing does not repeat that line; the line is about a transition. When a stream opens again for the same pull request the daemon writes the recovery line and the watch moves back. Each move is also recorded in the event log as a `backend-switch` record ([#86](https://github.com/elecnix/gh-monitor/issues/86)), so a detached daemon's move survives its `/dev/null` stderr. A pull request whose stream keeps failing or cannot be read at all stays off the Event Streams path for a cooldown (five minutes after three failed attempts, an hour when the subscription is not found), so the router does not hand it back to a stream that will fail again.

**Every update says which backend served it.** The event log's update envelopes and the daemon's `hub-fetch` records now carry a `backend` field — `event-streams`, `broker`, or `polling` — naming the wake path that made the fetch behind that update run. The first poll of a watch names the path serving the watch, so a reader can tell an event-driven watch from a polled one before the first change arrives. The `--until` events, the first-poll text, and the per-watcher baselines are identical on every backend: the contract tests in `internal/hub/contract_test.go` run one pull request episode through broker wakes, Event Streams wakes and the poll timer, and require the same updates in the same order.

**What Event Streams does not carry.** GitHub sends no event for a pull request's conversation-tab comments, and check-suite events do not cover commit statuses created through the REST API. Event Streams therefore does not by itself justify stretching the idle-poll ceiling the way the broker does: the safety-net poll keeps its ordinary cadence, so a conversation comment still arrives within the usual interval. Review comments, review threads, reviews, and check suites are all event-driven. A broker that covers the repository still stretches the ceiling under its own rules, because a webhook does carry conversation comments.

Under a sub-daemon deployment the router prefers the hub while Event Streams can serve a pull request, because the stream lives there. That preference moves a coverage-routed watch between the hub and the sub-daemon as the capability comes and goes; a watch routed by kind stays where it was placed until it ends.

#### Broker transport (optional)

The daemon can subscribe to an external GitHub-webhook fan-out broker (AWS IoT Core MQTT, or any broker publishing the same normalized event envelope) and treat each event as a wake signal that triggers an immediate fetch, instead of waiting for the next tick. It is entirely opt-in and additive: no `monitor` client, skill, or workflow changes — the daemon still fetches ground truth through the exact same GraphQL/REST path either way; a broker event only ever decides _when_ that fetch runs, never what it returns. A watcher never derives PR or CI state from the event stream itself, because that stream can drop messages across a long disconnect with no reliable replay.

Enable it by setting the endpoint before starting the daemon:

```sh
export GH_MONITOR_BROKER_ENDPOINT=your-iot-endpoint.iot.us-east-1.amazonaws.com
export GH_MONITOR_BROKER_TOPIC=github/+/+/+       # default; narrow to your org/repo if your broker's IAM policy is scoped
export GH_MONITOR_BROKER_REGION=us-east-1         # default
export GH_MONITOR_BROKER_IDLE_CAP=1800            # seconds; default 1800 (30m)
export GH_MONITOR_BROKER_COVERAGE_TTL=21600       # seconds; default 21600 (6h) — see broker coverage below
export GH_MONITOR_BROKER_TOKEN=...                 # only for an endpoint at /hosts, below

gh monitor daemon
```

A broker that is not AWS IoT Core, such as a webhook relay on your own machine, takes a URL instead of a host name: `GH_MONITOR_BROKER_ENDPOINT=ws://127.0.0.1:9001`. A `ws://` or `wss://` endpoint is dialled as given, unsigned, with `/mqtt` as the default path, so you need no AWS credentials. The daemon passes its environment to every sub-daemon child, so a placeholder credential set for the daemon would reach a child that signs with real ones. A URL avoids that.

This transport and a sub-daemon that declares the `coverage` capability work side by side. Each covers its own repositories: the sub-daemon serves the ones it vouches for, and the hub serves the rest, with a slower timer for the ones this transport delivers events for. When the transport drops, polling resumes at once for the watches it covers, and they get a `degraded` notice if it stays down for two minutes. Watches a sub-daemon serves see no change.

The connection is authenticated the same way the AWS CLI is (`AWS_PROFILE`, an assumed role, etc.) via SigV4-presigned WebSocket credentials — nothing broker-specific to configure beyond the four variables above. The event envelope this transport expects:

```json
{
  "source": "github",
  "repository_owner": "my-org",
  "repository_name": "my-repo",
  "event_type": "pull_request",
  "pr_number": 42
}
```

**The path decides the protocol.** An endpoint whose path is `/hosts` speaks JSON frames instead of MQTT: one text frame per delivery, a host token from `GH_MONITOR_BROKER_TOKEN` sent as a bearer header on the handshake, and a `{"type":"ping"}` heartbeat the far end answers without waking. Every other path, `/mqtt` included, keeps speaking MQTT, so one host can move to an HTTP-based fan-out while the rest stay pointed at mosquitto. The frame wire is documented once, by the receiver, in `docs/HUB.md` of the `private-webhooks` repository; both ends are required to read it, because two implementations inventing a frame is how a transport fails. A host that sends no token to a `/hosts` endpoint is refused before a socket is opened, with a message naming the variable, rather than being dialled and answered `401` — which would read exactly like a revoked token.

**A drop is quiet, an outage is loud.** For a repository the broker is actually delivering events for (see [broker coverage](#broker-coverage-is-per-repository) — connection health alone is never enough), a quiet PR's idle-poll ceiling stretches from the default 300s up to `GH_MONITOR_BROKER_IDLE_CAP`; polling becomes a rare safety net because a real change now arrives as an immediate wake. The moment the connection drops, every watch reads its target once and the ceiling reverts to the default. When the connection is back, the watches it covers read once more, so a change made during the drop still arrives. A drop that heals produces no notification, and one that lasts two minutes does (see [outage notices](#transport-log-and-outage-notices)). A subscriber that only ever reads "no event arrived" as "nothing changed" would be trading tonight's failure mode for a new transport instead of fixing it, so this transport is built to make that impossible: by default it always keeps polling underneath, just less often for the repositories the broker is demonstrably carrying. With `pollWhenBrokerHealthy: false` in preferences (see [Poll cadence](#poll-cadence)), that default becomes stricter still: covered repositories get no timer polling at all, and it returns the instant the transport degrades or their coverage lapses. Uncovered repositories keep the ordinary cadence under either setting.

An event that names a repository but no `pr_number` (check-run/check-suite events, which key off a commit SHA rather than a PR) wakes every PR this daemon is currently watching for that repository, rather than guessing which one changed.

##### Transport log and outage notices

The daemon records its own broker connection in `transport.jsonl` in the user cache directory, next to `coverage.json` ([#223](https://github.com/elecnix/gh-monitor/issues/223)). A daemon started detached has `/dev/null` for its standard streams, so the reconnect loop's attempts, delays and errors had nowhere else to go. Each line is one record: a connect attempt, a connected session, a session that ended with its error and the delay before the next attempt, or one of the two episode notices below. The file is capped at 1 MiB and rotated once to `transport.jsonl.1`, so a transport that fails every second cannot fill the disk. `GH_MONITOR_TRANSPORT_LOG` moves it.

```jsonc
{"at":"2026-11-10T17:04:57Z","event":"degraded","host":"abc123.iot.us-east-1.amazonaws.com","attempt":1,"error_class":"websocket-close-1006","error":"connection lost: websocket: close 1006 (abnormal closure): unexpected EOF","retry_in":"2s","since":"2026-11-10T17:04:57Z"}
{"at":"2026-11-10T17:04:59Z","event":"connecting","host":"abc123.iot.us-east-1.amazonaws.com","attempt":2}
```

A record carries the endpoint's host, the error's class and its message. The message is redacted before it is written: any URL in it keeps its scheme and host only, with no userinfo, path or query, and an authorization header, a bearer token or a `token=`, `signature=` or `X-Amz-*=` pair loses its value. A SigV4-presigned URL is a credential, and a connect error can quote one. Event payloads are never recorded. The same redaction applies to the outage notice the clients receive.

`gh monitor doctor` reads the log and adds the connection's state to its report: the state and how long it has held, the attempt and the delay while reconnecting, when the transport was last healthy, the last error, and whether an outage notice is open. The lines describe the daemon's own connection. A sub-daemon's connection is its own.

```
broker transport: degraded for 30s (host abc123.iot.us-east-1.amazonaws.com, attempt 8), retrying in 1m0s
broker transport: last healthy 1h0m0s ago (2026-11-10T16:04:57Z)
broker transport: last error 30s ago (connect): connect: network Error : dial tcp: i/o timeout
broker transport: down for 9m0s; the watches were told and are served by polling
```

A watch's own stream carries its state in the notice it raises when the stream ends: `connection` is `lost` while it reconnects, `restored` once it is back, and `gone` when the stream ended and the watch ended with it (a backend that cannot resume, so no restored notice follows); `connection_cause` is `closed` when the serving daemon said why it was closing (a handoff, a stop) and `broken` when it ended without a word, and `connection_since` is when the loss began, repeated on the restored notice. A consumer that keeps a target reading has no other way to know the reading stopped being refreshed, which is how a merged pull request can read as open ([#246](https://github.com/elecnix/gh-monitor/issues/246)).

A single lost connection is normal and produces a log record, not a notice ([#268](https://github.com/elecnix/gh-monitor/issues/268)). A transport that stays down for two minutes is a different case, and every watch receives one `degraded` notice: how long the transport has been down, how many reconnect attempts failed, the last error, and that a comment or review posted while it is down arrives at the next poll rather than as it happens. A connection that comes back and drops again within five minutes continues the same episode. Once it has held for five minutes, one `recovered` notice closes the episode. A connection that flaps for hours without ever staying down for two minutes produces no notice, because the reads on both ends of each drop deliver what the events would have. At most one of those reads runs every 30 seconds for each target. `gh monitor doctor` and the log still show the flapping. A session reading the stream can tell "this watch is current" from "this watch is served by polling until the transport recovers" by those two notices alone.

##### Broker coverage is per-repository

**A connected broker does not mean every repository is covered.** One connection carries whichever repositories your webhooks publish to it, so if your webhook is installed on one organisation, watches on repositories outside it have no wake path at all — however healthy the socket looks. Reducing or suspending their polling on the strength of the connection alone would leave them with neither a wake nor a poll, which is the failure this transport exists to prevent, not to relocate.

The daemon therefore tracks coverage per repository, from positive evidence only: **a repository counts as covered once an event for it has actually been delivered here**, and stays covered until `GH_MONITOR_BROKER_COVERAGE_TTL` passes with no further event. Only covered repositories get the extended idle ceiling or the `pollWhenBrokerHealthy: false` pause. Everything else keeps polling normally.

Two consequences worth expecting:

- **A freshly started daemon polls everything normally** until events arrive, because a restart starts with no evidence. Coverage re-establishes itself on the first event per repository, which is also when polling would otherwise be most expensive — a dead-quiet repository is already at the cheap end of its backoff curve, so little is lost.
- **Coverage expires.** A webhook removed from a repository stops producing evidence, and that repository is back on the normal cadence within a TTL rather than muted forever on the strength of last week's event. The daemon logs one line per repository the first time it sees coverage, so `journalctl`/stderr tells you which repositories the wake path has taken over — and by omission, which are still being polled.

The subscription filter (`GH_MONITOR_BROKER_TOPIC`) deliberately plays no part in this. It says which events the broker is _willing_ to forward, never whether any are being _produced_, so it cannot tell a repository with a webhook apart from one without.

One caveat this design does not close: coverage is per repository, not per event type. A webhook configured to deliver only some events (say `push` but not `pull_request_review`) still reads as covered. On the default `pollWhenBrokerHealthy: true` the safety-net poll absorbs that gap; set it to `false` and you are trusting your webhook's event selection to be complete.

#### Sub-daemons (optional)

The daemon can launch and supervise **sub-daemon** processes configured by the operator. Each sub-daemon is a separate process — typically a backend that speaks the `backend/remote` protocol — that the daemon keeps alive with exponential backoff (reset after a stable run). The launcher is generic: it reads a list and launches processes. It does not know what a sub-daemon does or which protocol it speaks, so a proprietary backend can be started from this public repo without carrying any proprietary code.

**gh-monitor owns the socket; sub-daemons are routed sources** ([#88](https://github.com/elecnix/gh-monitor/issues/88)). Earlier releases (v1.19.0–v1.22.0) conceded `$GH_MONITOR_SOCK` to whichever sub-daemon bound it, which left every target kind that sub-daemon did not serve unservable. Now the daemon always binds the public socket itself and runs the polling hub; each child is launched with `GH_MONITOR_SOCK` pointed at a private per-entry socket (`<daemon-socket dir>/subdaemon-<name>.sock`, so no change is needed in the sub-daemon binary), the daemon discovers which kinds each live child serves from its protocol hello, and watches for those kinds are routed to the child while every other kind — and every resumable watch, whose history lives in the hub — is served by the polling hub on the public socket. A child that dies is restarted by the supervisor, and while it is down its kinds fall back to hub polling: degraded-but-covered instead of unmonitored.

##### Sub-daemon coverage is per-repository ([#173](https://github.com/elecnix/gh-monitor/issues/173))

A webhook-driven sub-daemon only hears about repositories whose webhooks reach it, so routing a whole kind to it leaves a pull request in any other repository without updates after its backlog. A sub-daemon that declares the `coverage` capability in its hello is routed by repository instead (the protocol is in [`docs/BACKENDS.md`](docs/BACKENDS.md#coverage)):

- A repository starts uncovered, and the hub polls it at the normal cadence.
- It becomes covered when the sub-daemon reports it, after any event for it or when its source declares it registered. The watch then moves to the sub-daemon with one catch-up fetch, and the hub stops polling it.
- It loses coverage when the sub-daemon withdraws it, stays `degraded` for two minutes, or exits. The watch moves back to the hub with one catch-up fetch.
- A covered repository with no event for `coveredSafetyInterval` (default `30m`, `0` turns it off) gets one safety fetch per active watch. Any event resets the timer, so a busy repository never triggers one.
- The daemon saves the coverage map to `coverage.json` in the user cache directory, and passes it to a successor over the upgrade handoff. Entries older than `GH_MONITOR_BROKER_COVERAGE_TTL` (default 6 hours) are dropped on load. A stale entry delays a watch by at most the safety interval.

The first-poll message says which mode serves the watch, such as `(webhook via broker-subscriber, safety check every 30m)` or `(polling every 300s, repository has no webhook coverage)`. A sub-daemon without the capability keeps per-kind routing.

A sub-daemon reports each time it loses its own connection. The daemon holds that report for two minutes. If the connection comes back first, the watch reads its target once and the watcher hears nothing. Otherwise the watcher gets one `degraded` notice, and one recovery notice after the connection has held for five minutes. A sub-daemon that keeps ending its watches is announced once in the same way.

Configure it with a line-delimited file, one sub-daemon per line (`<name> <executable> [args...]`, `#` comments and blank lines ignored, double-quoted fields may contain spaces):

```sh
# ~/.config/gh-monitor/daemons.conf
# Each line: <name> <executable> [args...]
broker-subscriber /usr/local/bin/broker-subscriber daemon --repo my-org/my-repo
```

The config path resolves in precedence order — an explicit env override, then a per-project file, then the operator's global config:

1. `$GH_MONITOR_SUBDAEMONS`, if set (an admin override)
2. `./.gh-monitor.conf` in the current working directory → a **project** can pin its own sub-daemons
3. `<user config dir>/gh-monitor/daemons.conf` (the global default)

Precedence is replacement, not merge: the first existing file is used whole. To pin a repository, drop a `daemons.conf`-format `.gh-monitor.conf` in its root. When no file exists, the daemon works exactly as it does today (pure polling). When the resolved file exists and lists at least one entry, the daemon launches the configured sub-daemons alongside the polling hub as described above. A sub-daemon that fails to start (binary not found) is logged once and not retried; one that crashes restarts with backoff, and after repeated rapid crashes the launcher settles into a slow retry at the backoff cap instead of giving up — a configured sub-daemon is the daemon's event-driven wake path, and abandoning it would silently fall back to polling-only (the shared-GraphQL-burn defect that a permanent give-up caused). The retry is cheap and self-heals the moment the transient condition clears.

```sh
# Override the config path
export GH_MONITOR_SUBDAEMONS=/etc/gh-monitor/daemons.conf
gh monitor daemon
```

### Managing preferences

`gh monitor prefs` views and edits the notification templates and config stored in `~/.config/gh-monitor/preferences.json` (the legacy `~/.config/gh-pr-monitor/preferences.json` is read as a fallback). Editing via `prefs` always writes to the canonical path, so it migrates a legacy config on first use.

```sh
# Print the effective preferences (built-in defaults merged with file overrides)
gh monitor prefs            # or: gh monitor prefs get

# Merge overrides and save (a null template resets that key to its default)
gh monitor prefs set '{"templates":{"conflict":"⚠️ {prLabel} conflict!"}}'
gh monitor prefs set '{"templates":{"merged":null},"ignoredBots":["dependabot"]}'

# Read overrides from a file or stdin
gh monitor prefs set --file overrides.json
echo '{"retriggerComments":true}' | gh monitor prefs set --file -

# Reset everything to the built-in defaults
gh monitor prefs reset

# Show the preferences file path
gh monitor prefs path
```

The document shape is `{ "templates": {"<event-kind>": "<template>" | null}, "ignoredBots": ["login", …], "annotationChecks": ["check", …], "annotationExcludeChecks": ["check", …], "retriggerComments": false, "selfUpdate": "30m" | "1" | "" | null, "pollInterval": "10m" | "" | null, "idlePollCeiling": "6h" | "" | null, "pollWhenBrokerHealthy": true | false | null, "reactOnNotify": true | false | null, "eventLog": {"dir": "/path", "keepDays": 10} | null }`. Event kinds and template tokens are listed in `gh monitor prefs --help`. A `--config-dir <dir>` flag overrides the config location (handy for testing).

#### Optional template segments

A template clause may be wrapped in `[[…]]` to make it optional. The segment is dropped when every `{token}` inside it renders empty, and kept otherwise. That is how the built-in `new-commit` message names the commit's co-authors without ever rendering a dangling clause:

```
📝 New commit abc1234 pushed to owner/repo#42 by alice, co-authored by bob. Review the PR description to ensure it still reflects the latest changes.
📝 New commit abc1234 pushed to owner/repo#42 by alice. Review the PR description to ensure it still reflects the latest changes.
```

The `by <author>` clause and the `, co-authored by <names>` clause are both optional: the first is dropped when the author is unknown, the second when the commit carries no `Co-authored-by:` trailer.

The `[[…]]` markers only mean anything around a recognized `{token}`. A `[[…]]` holding no recognized token is literal text, markers included, so a template that merely mentions brackets keeps reading the way its author wrote it. A segment holding an unknown token is kept, so a typo stays visible instead of silently vanishing, and a segment that is opened but never closed is rejected when the preferences file is read.

#### Event log

Every backend event a watch consumes — from the built-in `gh` backend, the shared daemon, or an out-of-process broker sub-daemon — can be recorded to daily append-only JSONL files ([#86](https://github.com/elecnix/gh-monitor/issues/86)). Logging happens above the backend layer: each line is the raw update envelope exactly as the backend delivered it, before rendering and before notification preferences apply.

```sh
gh monitor prefs set '{"eventLog": {}}'                          # on, defaults
gh monitor prefs set '{"eventLog": {"dir": "/var/log/gh-monitor", "keepDays": 30}}'
```

Both fields are optional: `dir` defaults to the user cache dir's `gh-monitor/events`, and `keepDays` defaults to 10. Rotation is a filename change (`events-YYYY-MM-DD.jsonl`), never a rewrite — a new day means a new file, and files older than the retention window are pruned when the day rolls over. It is off by default; a write failure disables logging for that watch with one loud line and never interrupts watching.

Each logged update carries the serving path that produced it in a `source` field: `hub` for an update the shared poller delivered, or the sub-daemon's name for one a sub-daemon delivered ([#122](https://github.com/elecnix/gh-monitor/issues/122)). The two cost very differently — a hub-served update was paid for with an API poll, a sub-daemon-served one arrived through a webhook — so the log says which one it was.

The daemon writes its own activity into the same log, so the polling itself is visible rather than inferred:

- `{"kind":"hub-fetch", ...}` — one hub fetch: the target, the `tier` it was read at, `changed`, whether the read found anything different, and `backend`, the wake path that made the fetch run. A poll that changes nothing delivers no update, so only the hub can say that it looked and found nothing.
- `{"kind":"backend-switch", ...}` — one target moving between wake paths: `from`, `to`, and why. It is the record behind the one line a watch prints when its stream drops and a lower backend takes over, kept where a detached daemon's `/dev/null` stderr cannot lose it.
- `{"kind":"hub-failover", ...}` — a watch that fell back from a sub-daemon to the hub: the target, the sub-daemon it came from (`from`), and why. The fallback is not free — the sub-daemon served the watch at no API cost, and the hub takes over with a poll.
- `{"kind":"watch-end", ...}` — a watch stream that ended: the target, `reason`, the `closing` sentence the daemon gave the client when it closed the stream itself, and `served_ms`, how long the stream lived. `reason` separates `client-gone` (the client hung up) from `server-closing` (the daemon stopped, reloaded, or handed its socket to a successor) and `write-failed` (a frame it could not deliver). A client that reconnects reports only that its stream ended, so this is the record that says whether the stream ended at the proxy in front of the daemon or at the daemon itself ([#223](https://github.com/elecnix/gh-monitor/issues/223)).

The daemon also writes one line to stderr for each successful PR read, even with the event log off. It names the PR, the query tier and the number of unresolved threads before filtering. `unresolved_threads=unread` means the read omitted review threads. A detached daemon discards stderr.

### Checking which build is running

After an upgrade, ask the binary itself:

```sh
gh monitor --version
gh monitor version      # same output
```

```
gh monitor v1.17.0 (55d9154, 2026-08-11T15:24:54Z, go1.22.12)
```

`gh extension list` reports the install **manifest** instead. That is whatever the installer wrote there; it is not derived from the executable and does not change if the executable is replaced by a local build, a partially-applied upgrade, or a manual copy. `--version` reads the running binary's own stamp, so it is the one that answers "did my upgrade actually land?".

Reading the output:

- The version is stamped at release time. A locally built binary prints `(devel)` rather than a tag.
- The revision is the short commit the binary was built from, suffixed `-dirty` when the working tree was not clean.
- `unknown revision` means the build stripped its VCS metadata — `go build -buildvcs=false`, which is what a build inside a linked worktree needs.

### Additional Flags

**Review start:**

- `--commit <sha>` - Pin the pending review to a specific commit (defaults to current head)

**Add comment:**

- `--side <LEFT|RIGHT>` - Diff side for inline comment (default: RIGHT)
- `--start-line <n>` - Start line for multi-line comments
- `--start-side <LEFT|RIGHT>` - Start side for multi-line comments

**Comments reply:**

- `--review-id <ID>` - GraphQL review identifier when replying inside a pending review

See [skills/references/USAGE.md](skills/references/USAGE.md) for detailed usage examples.

## Development

Run tests and linters locally with CGO disabled (matching release build):

```sh
CGO_ENABLED=0 go test ./...
CGO_ENABLED=0 golangci-lint run
```

Releases use the [`cli/gh-extension-precompile`](https://github.com/cli/gh-extension-precompile) workflow to publish binaries for macOS, Linux, and Windows.

Release descriptions are updated by an AI agent using a template and git commands to generate commit-based changelogs.

Release note template:

```markdown
## What's Changed

### New Features

- feat: <description> ([commit_hash](<[%3Chash%3E](%3Ccommit_url%3E)>))

### Bug Fixes

- fix: <description> ([commit_hash](<[%3Chash%3E](%3Ccommit_url%3E)>))

### Chores

- chore/docs/test: <description> ([commit_hash](<[%3Chash%3E](%3Ccommit_url%3E)>))
```

Git log command:

```sh
git log <previous_tag>..<current_tag> --pretty=format:"- %s ([%h](<commit_url>))"
```
