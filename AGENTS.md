# AGENTS.md

Operating notes for coding agents working in this repository. Each rule below
exists because getting it wrong has already cost a broken release or a failed
command — the linked documentation is authoritative, this file is the index.

## Invoking the extension

There is **no `monitor` subcommand.** Monitoring is the default command, so the
PR number is the only positional argument:

```sh
gh monitor -R owner/repo 42            # correct
gh monitor monitor -R owner/repo 42    # fails: "accepts at most 1 arg(s), received 2"
```

Run `gh monitor --help` for the real subcommand list (`comments`, `draft`,
`prefs`, `react`, `review`, `threads`). Trust `--help` over any prose, including
this file.

## Daemon socket ownership

**gh-monitor owns `$GH_MONITOR_SOCK`. Sub-daemons never bind it.** This was
not always true — v1.19.0–v1.22.0 conceded the socket to whichever sub-daemon
bound it first, which left every target kind that sub-daemon did not serve
(workflow runs, repos, issues) with no serving path and cost a long debugging
session. Since the routing rework ([#88](https://github.com/elecnix/gh-monitor/issues/88),
[#89](https://github.com/elecnix/gh-monitor/pull/89)) the topology is:

```mermaid
flowchart LR
    subgraph clients [gh monitor clients]
        C1[watch pr #7]
        C2[watch --run-id 99]
    end

    S((($GH_MONITOR_SOCK\nowned by gh-monitor)))

    subgraph daemon [gh-monitor daemon — one process]
        RS[mux.RoutingSource\nroute by target kind]
        HUB[polling hub\nserves every kind\nholds resume state]
        REG[mux.Registry\nprobe hellos → kinds]
        L[subdaemon.Launcher\nsupervise + restart]
    end

    B[[broker-subscriber\nprivate socket:\nsubdaemon-broker-subscriber.sock\nserves: pr]]

    C1 --> S
    C2 --> S
    S --> RS
    RS -- "kind served by a live child" --> B
    RS -- "other kinds, pr backlog,\ndead-child fallback" --> HUB
    L -- "launches, sets GH_MONITOR_SOCK\nto the private path" --> B
    REG -- "remote.Connect probe" --> B
    REG -. "kinds discovered from hello" .-> RS
```

Practical consequences when debugging or extending the daemon:

- broker-subscriber serves a continuous `pr` watch after its first poll. The
  child knows a PR only from the webhook events it saw, so it has no record of
  comments, threads or failing checks from before the watch. The hub fetches
  the PR once at the full tier and sends that first-poll batch, which is the
  backlog. Then the child serves the rest of the watch, with its baseline set
  to the hub's snapshot, and the router drops the child's own first poll
  ([#119](https://github.com/elecnix/gh-monitor/issues/119)). The hub never
  creates a poller for the watch. Continuous watches carry a `ResumeID` and
  route to the child too
  ([#114](https://github.com/elecnix/gh-monitor/issues/114)). Polling for `pr`
  happens only as a fallback: the child's dial fails or it ends a watch early.
  The watch then gets a notice that states the child's name, and the daemon log records it.
- A `--once` read is the backlog, so the hub answers it with one fetch and the
  child never sees it. The read uses a daemon that is already listening and
  never spawns one.
- Sub-daemon children bind private sockets next to the daemon socket
  (`subdaemon-<name>.sock`); the launcher redirects them via
  `GH_MONITOR_SOCK`. If you see one bound to the public path, something is
  running an old binary.
- "watching requires the shared-poller daemon" means no daemon owns the
  public socket — not that a sub-daemon is missing.
- Every update carries the serving path that produced it in `Update.Source`:
  `hub` for one the polling hub delivered, or the sub-daemon's name for one a
  sub-daemon delivered ([#122](https://github.com/elecnix/gh-monitor/issues/122)).
  The daemon's event log also records the polling itself: one
  `hub-fetch` record per hub fetch (target, tier, and whether it changed
  anything), one `hub-failover` record per watch that fell back from a
  sub-daemon to the hub, and one `watch-end` record per watch stream that
  ended, with why (client gone, server closing, write failed) and the closing
  sentence the daemon gave the client. A log of delivered updates alone cannot show how
  often the hub polls, or which watches gave up a sub-daemon's free serving.
- The daemon's own broker connection is recorded in `transport.jsonl` in the
  user cache directory ([#223](https://github.com/elecnix/gh-monitor/issues/223)):
  one record per connect attempt, state change, outage notice and recovery,
  written through `internal/transportlog`. `gh monitor doctor` reads it. A
  detached daemon writes its stderr to `/dev/null`, so this file is the only
  place a reconnect loop's attempts, delays and errors can be read after the
  fact. Error messages go through `broker.Redact` before they are written or
  sent to a client, because a connect error can quote the presigned URL.
- A lost connection is a record, never a notice ([#268](https://github.com/elecnix/gh-monitor/issues/268)).
  A watcher hears of an outage after two minutes and of its end once the
  connection has held for five. That holds for the daemon's own transport
  (`broker.Watcher`) and for a sub-daemon's (`mux.dropGate`). Both pay for the
  silence with a read when the connection is back. Never remove that read:
  without it a change made during a silent drop is lost.

## Supervision and the daemon handoff

A watched target is served by the daemon or by nobody: no client polls on its
own. A handoff moves watching state between daemons over the socket
(`internal/handoff`), and under a service manager it must also move the
service's identity, or systemd kills the successor with the predecessor's
cgroup. The rules that follow from that:

- **`MAINPID` goes before the fd pass** (`cmd/daemon_supervision.go`). The
  successor announces itself while the predecessor still serves; a notification
  sent after the socket changed hands races systemd's `SIGCHLD` handling, and
  losing that race is the cgroup kill ([#193](https://github.com/elecnix/gh-monitor/issues/193)).
  If the fd pass then fails, `AbortFD` sends the predecessor's pid back.
- **A successor from another service instance is refused.** Same-empty
  `INVOCATION_ID` on both sides means "no service manager in play" and hands off
  as before; a predecessor that has one and a successor that does not is the
  cgroup case, so it refuses and the predecessor keeps serving.
- **`gh monitor reload` asks the daemon to spawn its successor** (`OpReload`).
  A client-spawned successor lands in the client's cgroup. The client falls back
  to spawning only for a daemon too old to answer.
- **A resident watch replaces itself on an upgrade** (`cmd/clientreplace.go`).
  It stats the installed binary on the same 15 s tick the daemon uses, requires
  the change to be stable across two ticks, and re-execs between polls after the
  batch in flight is handled. It passes its ResumeID in
  `GH_MONITOR_WATCH_RESUME_ID`. The hub stashes a watcher's baseline after every
  batch, so the reconnecting watch resumes without a second first poll. A watch
  that has nothing to report adopts the upgrade at its next batch end, and a
  chain caps its self-replacements through `GH_MONITOR_CLIENT_REPLACE_COUNT`.
  The stat, which includes the inode change time, only finds a candidate. The
  watch then compares SHA-256 sums of the candidate and of its own image, and
  replaces itself only when they differ. A repo watch without `--instance`
  never replaces itself, because its cursor exists only in memory.
- **Socket activation outranks binding** (`internal/activation`). An activated
  socket's path belongs to the service manager: the daemon must not unlink it.
  A connect on an activated path succeeds even with no daemon running, so
  liveness is an answered hello, never a successful `connect()`.
- **Runtime copies are content-addressed** (`internal/reexec`). A shared
  "current copy" path let one launch rewrite the file another was about to
  exec; a two-day-old watcher reported a build two weeks older than itself.
  Never reintroduce a fixed copy path.
- **The orphan guard resolves past wrappers** (`internal/orphan/launcher.go`).
  `gh` forks the extension and waits, so the watch's own parent never changes
  when the session exits — watching `os.Getppid()` alone missed every watch
  started through the CLI.
- **`gh monitor doctor` is the fleet's source of truth.** A daemon's log can
  only describe its own pollers; anything polling outside them is invisible
  everywhere else. It also joins the kernel's socket table to the service
  manager: the listening sockets bound to the path, with every process holding
  each one, against `gh-monitor-daemon.service`'s `MainPID`. Two listening
  sockets on one path, or an answering daemon that is not `MainPID`, is a
  split, and doctor fails rather than printing `ok` ([#250](https://github.com/elecnix/gh-monitor/issues/250)).
  The recovery order is the reverse of the natural one; the README's
  "When two daemons hold the path" has it.
- **A bind proves death before reclaiming a path.** `ipc.Listen` reclaims a
  socket path only when two witnesses agree: the liveness probe was refused,
  found no socket at the path, or found the path gone
  (`internal/ipc/probe_unix.go`), and no live owner record names a running
  process (`internal/ipc/owner.go`). A probe that timed out, or that the
  kernel turned away because the accept queue was full, is a live daemon, and
  the path is left to it. Every daemon claims the owner record, a
  socket-activated one included.

## The backend wake chain

A pull-request watch is served by the first backend that works, in this order:
GitHub Event Streams, the broker transport, interval polling. The order lives
in the router's preference (`mux.RoutingSource.Pref`, fed by
`eventstream.Manager`), not in any one backend, and every backend only ever
decides **when** the hub's authoritative fetch runs — never what it returns.
Two rules follow, and breaking either reintroduces the failure the chain
exists to remove:

- **An event is never state.** Event Streams has no replay, and a broker's
  stream can drop messages; an update must always come from a fetch. A wake is
  a non-blocking send plus a recorded backend name, nothing more.
- **Every delivered update names its backend.** `Update.Backend` is set from
  the wake path that made the fetch run (`hub.fetchWithVia`, `RefreshVia`,
  `RefreshRepoVia`), and the first poll of a watch names the path serving the
  watch (`hub.SetBackendNamer`). A backend that delivers an update without one
  leaves a log that cannot answer "did an event wake this, or a timer?".

The pieces, and what each owns:

- `internal/eventstream` — the probe (one cached `GET /event-subscriptions`;
  a 403 is "not enabled"), the SSE client (heartbeats, `github.stream.end`
  outcomes, an idle watchdog), and the per-PR `Manager` (one stream per watched
  pull request, a cooldown when a PR keeps failing, one log line per backend
  switch). It never imports `internal/hub`: the daemon wires `Wake`,
  `Fallback` and `Switch` to the hub and the event log.
- the hub's watch observer (`SetWatchObserver`) — the only place that knows
  when a target gains its first consumer and loses its last. The daemon starts
  and stops the stream there. `SetBackendNamer` labels the first poll; subscribe hands a new
  consumer the poller's last snapshot, stamped with the serving path, so a
  second watcher does not read "polling" while an event stream carries it.
- `internal/mux.Preference` — what lets the hub outrank a sub-daemon. The
  coverage-routed path re-asks it (`coverWatch.prefChanged`) and moves the
  watch; the kind-routed path asks once at placement. A sub-daemon's own
  updates are stamped `broker` in `stampSource` when it did not stamp itself.
- `cmd/eventstreams.go` — the probe at startup, `GH_MONITOR_EVENT_STREAMS`
  (`auto` | `off` | `on`), and the `backend-switch` event-log record. The
  daemon's stderr goes to `/dev/null` when detached, so the record is the
  only place a detached daemon's switch survives.

Contract tests live in `internal/hub/contract_test.go`: one PR episode (failing
CI, green, conflict, comment and thread, a push, a merge) must produce the
same updates in the same order whether broker wakes, Event Streams wakes or the
poll timer run the fetches, with only `Update.Backend` differing. A new backend joins the chain
by adding a driver to those tests, not by writing its own idea of the first
poll.

## Releasing

Read [`.github/workflows/release.yml`](.github/workflows/release.yml) before
cutting a release. The rules that matter:

1. **A tag-push run uses the workflow file _at the tagged commit_, not the one
   on `main`.** Tagging before a workflow fix has merged runs the old, broken
   workflow. Merge the fix first, then tag. See
   [GitHub Actions: events that trigger workflows](https://docs.github.com/en/actions/writing-workflows/choosing-when-your-workflow-runs/events-that-trigger-workflows#push).
2. **Tags are lightweight and match `v*`.** Pushing the tag is what triggers the
   release — there is no manual release step:
   ```sh
   git tag v1.13.0 <sha> && git push origin v1.13.0
   ```
3. **`workflow_dispatch` does not work for releases.** The job derives the tag
   from `github.ref_name`, which is the branch name on a manual dispatch.
4. **Moving a tag needs a force push, which agents are typically denied.** If
   you tag the wrong commit, expect to cut the next patch version rather than
   re-point the tag. Tag only once the commit you want is on `main`.
5. **Verify before announcing.** A green run is not the same as a published
   release:
   ```sh
   gh release view v1.13.0 --json tagName,isDraft,assets
   ```
   Expect five assets: `darwin-amd64`, `darwin-arm64`, `linux-amd64`,
   `linux-arm64`, `windows-amd64.exe`, built by
   [`script/build.sh`](script/build.sh) via
   [`cli/gh-extension-precompile`](https://github.com/cli/gh-extension-precompile).
6. **Confirm the upgrade against the binary, not the manifest.**
   `gh extension list` prints the install manifest's `tag:`, which is not
   derived from the executable. Ask the binary:
   ```sh
   gh monitor --version
   # gh monitor v1.17.0 (55d9154, 2026-08-11T15:24:54Z, go1.22.12)
   ```
   The tag comes from an `-ldflags -X` stamp that
   [`script/build.sh`](script/build.sh) applies;
   `cli/gh-extension-precompile` passes the release tag to the override script
   as `$1`, so the release workflow needs no version plumbing of its own. The
   revision and build time come from the Go toolchain's own VCS stamp.

### Self-hosted runner constraints

CI and releases run on `arc-runners`, **not** `ubuntu-latest`. The image is
minimal: no `gh`, no `wget`. `apt-get` and `curl` are available.

Any step installing tooling must `set -euo pipefail`. Without it a failed
download still writes an empty file and the job fails later with an unrelated
message — a missing `wget` surfaced as
`NO_PUBKEY … repository is not signed`, which sent two releases' worth of
debugging in the wrong direction. Follow the official
[gh install instructions for Debian/Ubuntu](https://github.com/cli/cli/blob/trunk/docs/install_linux.md#debian-ubuntu-linux-apt).

## Quality gates

CI is [`.github/workflows/ci.yml`](.github/workflows/ci.yml). Run all three
locally before opening a PR:

```sh
npx --yes prettier --check "*.md" "docs/*.md" "skills/**/*.md"
go test ./...
golangci-lint run --timeout=5m
```

- **Prettier covers root-level Markdown**, so `README.md` and this file are
  checked. Formatting drift fails the build. Configuration is
  [Prettier's defaults](https://prettier.io/docs/options) — there is no
  `.prettierrc`.
- **`golangci-lint` has pre-existing findings** in `internal/prefs` and
  `internal/monitor/detail.go`. They are on `main` and CI tolerates them. Fix
  what you touch; do not go chasing the rest.
- **`gofmt` is not enforced by CI** and a few files are unformatted on `main`.
  Format your own changes; leave the others.

## Building inside a worktree

`go build` and `go test` fail in a linked worktree with:

```
error obtaining VCS status: exit status 128
```

Pass `-buildvcs=false`. This affects local runs only — CI checks out normally
and is unaffected. See [`go help build`](https://pkg.go.dev/cmd/go#hdr-Compile_packages_and_dependencies).

```sh
go test -buildvcs=false ./...
```

`-buildvcs=false` also strips the VCS stamp, so a worktree-built binary reports
`unknown revision` from `gh monitor --version`. That is expected and is why the
release version comes from an explicit `-ldflags -X` stamp rather than from VCS
metadata alone. To exercise the revision path locally, build from a normal
clone rather than a linked worktree.

## Pull requests

- Open as **draft**; mark ready once CI is green.
- Titles follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/)
  (`fix(monitor):`, `docs(skill):`, `ci:`).
- PRs are **squash-merged**, so a branch's individual commits never appear on
  `main`. Use `git cherry main <branch>` rather than `git log main..<branch>`
  when deciding whether a branch is safe to delete — ancestry checks report
  merged work as unmerged.
- Reply to each review thread separately and resolve it; never bundle replies.
- Fix CI failures silently — push the fix, do not comment about CI status.

## Testing conventions

Follow red, green, refactor, and make fixtures mirror states the API actually
returns. A `CheckSuite` with a blank `status` and blank `conclusion` does not
exist in GitHub's API; a fixture like that passes "is CI clean?" for the same
accidental reason a _missing_ suite does, so the test proves nothing. Use real
terminal values (`COMPLETED` / `SUCCESS`) and cover the empty case explicitly.

`CheckStatusState` has six values — `COMPLETED`, `IN_PROGRESS`, `PENDING`,
`QUEUED`, `REQUESTED`, `WAITING`. Anything that is not `COMPLETED` is still in
flight. See the
[GraphQL API reference](https://docs.github.com/en/graphql/reference/enums#checkstatusstate).
