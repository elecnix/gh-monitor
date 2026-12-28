package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/backend/gh"
	"github.com/elecnix/gh-monitor/backend/remote"
	"github.com/elecnix/gh-monitor/internal/broker"
	"github.com/elecnix/gh-monitor/internal/eventlog"
	"github.com/elecnix/gh-monitor/internal/handoff"
	"github.com/elecnix/gh-monitor/internal/hub"
	"github.com/elecnix/gh-monitor/internal/ipc"
	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/elecnix/gh-monitor/internal/mux"
	"github.com/elecnix/gh-monitor/internal/prefs"
	"github.com/elecnix/gh-monitor/internal/reexec"
	"github.com/elecnix/gh-monitor/internal/resolver"
	"github.com/elecnix/gh-monitor/internal/sdnotify"
	"github.com/elecnix/gh-monitor/internal/subdaemon"
)

// DaemonBackendName is the name the daemon announces itself under, and the
// name to pass to --backend to pin monitoring to it.
const DaemonBackendName = "daemon"

// brokerIdleCapDefault is the daemon's poll-cadence ceiling while the broker
// transport reports healthy — see internal/hub.Hub.SetBrokerIdleCap. 30
// minutes turns polling into a rare safety net (event-driven wakes carry the
// real load) without ever making a watched PR go fully silent even if a
// wake is somehow missed. Override with GH_MONITOR_BROKER_IDLE_CAP (seconds)
// — see broker.IdleCapFromEnv.
const brokerIdleCapDefault = 30 * time.Minute

// newDaemonCommand builds `gh monitor daemon`: a long-lived process that
// multiplexes one fetch loop per PR identity across many `gh monitor` client
// processes, so N agents watching the same PR share a single GitHub fetch
// instead of polling independently (issue #34).
func newDaemonCommand() *cobra.Command {
	var (
		socket   string
		interval int
	)
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run a shared-poller daemon that `gh monitor` clients attach to",
		Long: `Run a long-lived daemon that multiplexes one fetch loop per PR identity.

Client ` + "`gh monitor`" + ` processes detect the daemon via its Unix socket and stream
notifications from the shared poller instead of each polling GitHub. The
shared poller multiplexes every target kind — pull requests, refs, commits,
issues, workflow runs, and whole repositories. Watching requires it: if no
daemon can be attached, the client fails with an error rather than polling
in-process.

The daemon is persistent once started: it has no idle timeout and never exits
for lack of attached clients — a fleet of short-lived watchers never has to
re-bootstrap it. It serves until SIGTERM/SIGINT, or until a successor daemon
completes an upgrade handoff.

The daemon honours $GH_MONITOR_SOCK, $XDG_RUNTIME_DIR, and a per-user cache
dir for the socket path. Send SIGTERM/SIGINT to stop it cleanly.

Set "selfUpdate" in the global preferences file to have the daemon run
"gh extension upgrade gh-monitor" on a cadence and hand off to the new binary
when one lands (issue #82):

  gh monitor prefs set '{"selfUpdate": "30m"}'

The value is a Go duration, or "1"/"true" for the default hourly cadence; it
is off by default. It is a global-only setting: it is read from the operator's
preferences.json and nowhere else, because self-upgrading the installed binary
is a machine-wide act.

The poll cadence is configurable from the same file (issue #90), so scheduled
API spend can be tuned without restart-forgetting-flag discipline:

  gh monitor prefs set '{"pollInterval": "10m", "idlePollCeiling": "6h",
                         "pollWhenBrokerHealthy": false}'

  - pollInterval — the poller's base cadence; overrides --interval. Go
    duration, or ""/"0"/"false" to keep the flag/default.
  - idlePollCeiling — caps the exponential idle backoff for every target,
    broker-healthy or not (replaces the built-in 300s ceiling).
  - pollWhenBrokerHealthy — false suspends timer-driven fetching entirely
    while the broker wake path reports healthy; a degrade resumes polling
    immediately. Default true.

All three are global-only settings beside selfUpdate, read at daemon start.
Run 'gh monitor reload' after changing them: it restarts the daemon through
the state-preserving upgrade handoff, so the new cadence applies without
losing watched targets or watcher baselines.

Self-update works in both daemon configurations, because there is only one:
the daemon always owns the socket and the polling hub. An upgrade hands off
seamlessly over the socket — watched targets and connected watchers carry
over (issue #73) — and the daemon relaunches its configured sub-daemons on
the new binary as it exits.

Sub-daemon backends (issue #88): a daemons.conf that lists entries makes the
daemon launch and supervise those processes as children. They no longer take
over the socket: each child is pointed at its own private socket next to the
daemon's ($GH_MONITOR_SOCK is set for it), gh-monitor discovers which target
kinds each live child serves from its protocol hello, and watches for those
kinds are routed to the child, continuous watches included, while every other
kind is served by the polling hub on the public socket. A child that dies is
restarted by the supervisor. Until then its kinds fall back to hub polling,
and each affected watch gets a notice saying so.

Set $GH_MONITOR_BROKER_ENDPOINT to also subscribe to a GitHub-webhook fan-out
broker: matching events wake the affected PR's fetch immediately instead of
waiting for the next tick, so a quiet PR polls far less often. An endpoint whose
path is /hosts speaks JSON frames with a bearer token from
$GH_MONITOR_BROKER_TOKEN; every other path speaks MQTT. It is purely
additive — a lost broker connection falls back to normal interval polling
within one cycle, and an outage that lasts is announced to every watch. See
the README's "Broker transport" section.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// The daemon is the most resident process gh-monitor runs: keep the
			// installed binary's image unmapped so upgrades can rewrite it, and
			// let an upgraded binary take over via handoff (issue #73).
			if err := maybeReexecFn(); err != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"gh-monitor daemon: could not relaunch from a runtime copy (%v); running from the installed binary\n", err)
			}
			if socket == "" {
				socket = ipc.DefaultSocketPath()
			}
			if interval < 10 {
				// The built-in default (issue #90): a slow trickle that only
				// exists as insurance against event loss.
				interval = 300
			}
			return runDaemon(cmd, socket, time.Duration(interval)*time.Second)
		},
	}
	cmd.Flags().StringVar(&socket, "socket", "", "Unix socket path (default: $GH_MONITOR_SOCK or $XDG_RUNTIME_DIR/gh-monitor.sock)")
	cmd.Flags().IntVar(&interval, "interval", 300, "Polling interval in seconds (min 10)")
	return cmd
}

func runDaemon(cmd *cobra.Command, socket string, interval time.Duration) error {
	// Poll-cadence preferences (issue #90): the config file overrides what the
	// --interval flag selected — the base cadence (pollInterval), the idle
	// backoff ceiling (idlePollCeiling), and whether timer polling runs at all
	// while the broker wake path is healthy (pollWhenBrokerHealthy). A load
	// failure degrades to the flag/default values rather than refusing to
	// start: a broken preferences file must not take down watching.
	daemonPrefs, perr := prefs.Load("")
	if perr != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: ignoring unreadable preferences (%v)\n", perr)
		daemonPrefs = prefs.DefaultPreferences()
	}
	interval, idleCeiling, pauseWhenHealthy := prefs.ResolveDaemonCadence(daemonPrefs, interval)

	// Cancellation and signal handling come first: everything below — the
	// socket bind, the hub, sub-daemon supervision — stops through this ctx,
	// and registering the handler before binding means a client that sees the
	// socket come up can always stop the daemon with SIGTERM.
	// The cancellation carries a cause: a watch whose stream ends because the
	// daemon is stopping has to tell its client why, or the client reports a
	// planned handoff as a broken connection (issue #246).
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-sigCh:
			// A stop the operator asked for is reported as a stop, so
			// `systemctl stop` shows the transition instead of an unannounced
			// disappearance (issue #193). A handoff is not a stop: the
			// predecessor hands the socket over and exits without this.
			_ = sdnotify.Stopping()
			cancel(errDaemonStopped)
		case <-ctx.Done():
		}
	}()

	// The service manager's socket, when there is one, comes first: it decides
	// the path everything below derives from, and it makes a restart invisible
	// to clients (issue #193).
	d := &daemonRuntime{interval: interval, info: daemonInfo{
		invocationID: os.Getenv("INVOCATION_ID"),
		supervised:   daemonSupervised(),
		version:      runningVersion(),
	}}
	d.socket = socket
	if err := d.adoptActivated(ctx, cmd); err != nil {
		return err
	}
	socket = d.socket

	// Sub-daemon backends (issue #88): if the operator configured sub-daemons,
	// the daemon launches and supervises them as children — but it no longer
	// concedes the socket to them (the v1.19.0–v1.22.0 behaviour, which left
	// every non-sub-daemon target kind unservable). Each child is pointed at
	// its own private socket next to the daemon socket, and watches for the
	// kinds a live child serves are routed to it. The polling hub below
	// serves everything else. The config path
	// resolves per-project first: <cwd>/.gh-monitor.conf if it exists, then
	// the operator's <user config dir>/gh-monitor/daemons.conf.
	esc, _ := os.Getwd()
	entries, cfgOK, subErr := subdaemon.Load(subdaemon.ResolveConfigPath(esc))
	if subErr != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: sub-daemon config: %v\n", subErr)
	}
	var routes *mux.Registry
	var coverage *mux.CoverageMap
	var launcherDone <-chan struct{}
	if cfgOK && len(entries) > 0 {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"gh-monitor daemon: launching %d sub-daemon backend(s); gh-monitor owns %s and routes to them\n",
			len(entries), socket)
		routes = mux.NewRegistry(cmd.ErrOrStderr())
		for _, e := range entries {
			tr, terr := remote.ParseEndpoint("unix:" + mux.SocketPath(filepath.Dir(socket), e.Name))
			if terr != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: sub-daemon %q: %v\n", e.Name, terr)
				continue
			}
			routes.Track(e.Name, tr)
		}
		l := subdaemonLauncherFn(entries, cmd.ErrOrStderr(), filepath.Dir(socket))
		done := make(chan struct{})
		launcherDone = done
		go func() {
			defer close(done)
			_ = l.Run(ctx) // returns after every child has been signaled and waited
		}()
		go routes.Run(ctx, mux.ProbeInterval)
	}

	listener, adopted, err := d.openSocket(ctx, cmd)
	if err != nil {
		// This daemon does not serve the socket: the bind failed, or the
		// handoff that lets a successor take it over failed. Either way, the
		// client that spawned it must not assume its own --interval reached
		// the daemon that does serve (issue #170).
		ipc.WriteBindResultTo(ipc.BindResultPathFromEnv(), ipc.BindLost)
		return err
	}
	// This process owns the socket: it is the daemon the client will watch
	// with, and the cadence it runs at is the one the client's --interval
	// asked for.
	ipc.WriteBindResultTo(ipc.BindResultPathFromEnv(), ipc.BindWon)
	if routes != nil {
		coverage = startCoverageMap(ctx, cmd, routes, adopted)
	}
	// Closing the listener is what unblocks Accept when the daemon stops —
	// the signal goroutine above only cancels, because it is registered
	// before the listener exists.
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()
	defer func() { _ = listener.Close() }()
	// Remove the socket on clean shutdown so clients fall back promptly —
	// unless it was handed off to a successor daemon, which now owns the
	// path (issue #73).
	var handedOff atomic.Bool
	defer func() {
		// The record goes after the path: while it names this process, a
		// starter that finds the socket refused keeps its hands off, so it
		// cannot bind a new socket here only to have this exit unlink it.
		defer ipc.ReleaseOwner(d.socket)
		// The path belongs to whoever bound it: a successor after a handoff,
		// and the service manager when the socket was activated. Removing it
		// in either case would take the daemon's door off its hinges.
		if !handedOff.Load() && !d.socketActivated && !d.inheritedActivated {
			_ = os.Remove(d.socket)
		}
	}()

	// One fetch function per identity, dispatching on the identity's target
	// kind (see gh.Fetch). The hub fans the single result out to every
	// subscribed client.
	fetch := gh.Fetch(apiClientFactory)

	// Ruleset function is called once per new PR poller to read the branch
	// ruleset and determine required status checks.
	rulesetFn := gh.Ruleset(apiClientFactory)

	// Budget guard: every poller stretches its cadence as the shared GraphQL
	// budget runs low. Advisory only — rate-limit errors keep their hard
	// backoff. The guard reads the X-RateLimit-* headers of the daemon's own
	// API calls, and GET /rate_limit (over REST: the two budgets exhaust
	// independently) only while no header reading covers the current window.
	budgetSvc := &monitor.Service{API: apiClientFactory("")}
	budget := monitor.NewBudgetGuard(budgetSvc, interval)

	// The daemon's own event log (issue #122): the operator turned it on in
	// the global preferences, so the daemon records what it did — every hub
	// fetch and every failover from a sub-daemon to the hub — alongside the
	// updates the clients log. Without it, the polling cost and the
	// fallbacks are invisible: the client-side log records only what was
	// delivered, so a poll that found nothing changed leaves no trace.
	evlog := openDaemonEventLog(cmd, daemonPrefs)
	if evlog != nil {
		defer func() { _ = evlog.Close() }()
	}

	h := hub.New(fetch, rulesetFn, interval, budget,
		hub.WithFailedRunLogFetcher(gh.FailedRunLogs(apiClientFactory)),
		hub.WithRESTFallback(gh.RESTFallback(apiClientFactory)),
		hub.WithPRReadLog(os.Stderr),
		hub.WithIdleCeiling(idleCeiling),
		hub.WithPauseWhenBrokerHealthy(pauseWhenHealthy),
		hub.WithWakeDebounce(hub.DefaultWakeDebounce))
	defer h.Stop()
	if evlog != nil {
		h.SetFetchObserver(daemonFetchObserver(evlog))
	}
	if adopted != nil {
		if err := h.RestoreState(*adopted); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: ignoring unusable handoff state (%v)\n", err)
		} else {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"gh-monitor daemon: adopted %d watched PR(s) and %d connected watcher(s) from the previous daemon\n",
				len(adopted.Pollers), len(adopted.Resumes))
		}
	}

	// The daemon is persistent once started (issue #69): it has no idle
	// timeout and never exits for lack of attached clients. Auto-start (the
	// first client bootstraps it) only works if the daemon outlives that
	// client — a fleet of short-lived watchers must not bootstrap a fresh
	// daemon on every invocation. It serves until SIGTERM/SIGINT, or until a
	// successor daemon completes an upgrade handoff.
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon listening on %s (interval %s, idle ceiling %s)",
		d.socket, interval, idleCeiling)
	if pauseWhenHealthy {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), ", timer polling pauses for repositories the broker delivers events for")
	} else {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr())
	}
	startBrokerTransport(ctx, cmd, h)
	eventStreams := startEventStreams(ctx, cmd, h, evlog)
	startUpgradeWatcher(ctx, cmd, socket, interval)
	startSelfUpdate(ctx, cmd)

	srv := &daemonServer{
		hub:             h,
		listener:        listener,
		routes:          routes,
		coverage:        coverage,
		interval:        interval,
		safety:          prefs.CoveredSafetyInterval(daemonPrefs.CoveredSafetyInterval),
		pref:            eventStreamsPreference{m: eventStreams},
		handedOff:       &handedOff,
		evlog:           evlog,
		socket:          d.socket,
		socketActivated: d.socketActivated || d.inheritedActivated,
		info:            d.info,
		started:         time.Now(),
		clients:         newClientRegistry(),
		respawn:         d.spawnSuccessor,
		shutdown:        func(reason string) { cancel(errors.New(reason)); _ = listener.Close() },
	}

	// Two wait groups, because a WaitGroup requires every Add to precede the
	// Wait that observes its counter reaching zero. The accept loop calls Add
	// from inside itself, so waiting on that group directly could observe zero
	// between two connections and return while a handler was still being
	// registered. Waiting for the loop to finish first proves no further Add
	// can happen; only then is it safe to wait on the handlers.
	var accepting sync.WaitGroup
	var handlers sync.WaitGroup
	accepting.Add(1)
	go func() {
		defer accepting.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor: accept: %v\n", err)
				continue
			}
			handlers.Add(1)
			go func(c net.Conn) {
				defer handlers.Done()
				defer func() { _ = c.Close() }()
				serveClient(ctx, srv, c)
			}(conn)
		}
	}()

	// Serving now: announce it once clients can actually be answered, which
	// is what a Type=notify unit waits for (issue #193).
	if err := sdnotify.Ready(fmt.Sprintf("serving %s", d.socket)); err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: %v\n", err)
	}

	<-ctx.Done()
	accepting.Wait()
	handlers.Wait()
	// Give the launcher a bounded window to signal and reap its children so a
	// successor (upgrade handoff) or the operator is not left with orphans
	// holding the private sockets. A child that ignores SIGINT for this long
	// is left to die on its own rather than stalling the daemon's exit.
	if launcherDone != nil {
		select {
		case <-launcherDone:
		case <-time.After(5 * time.Second):
		}
	}
	return nil
}

// subdaemonLauncherFn builds the launcher runDaemon runs for configured
// sub-daemon entries. It is a package variable so tests can substitute a
// launcher that does not spawn real processes. sockDir is where the daemon's
// own socket lives: each child's private socket is placed next to it.
var subdaemonLauncherFn = func(entries []subdaemon.Entry, out io.Writer, sockDir string) *subdaemon.Launcher {
	return &subdaemon.Launcher{
		Entries: entries,
		Out:     out,
		// Point the child at its private socket (issue #88): sub-daemons bind
		// $GH_MONITOR_SOCK wherever it points, so this redirects them without
		// any change in the sub-daemon binary. gh-monitor keeps the public
		// socket and routes to these.
		ChildEnv: func(e subdaemon.Entry) []string {
			// NOTIFY_SOCKET is stripped (issue #193): a sub-daemon must not report
			// readiness or a main pid for the unit. The bind result is stripped
			// too: a sub-daemon binds its own private socket and must not report
			// into the file the client that spawned this daemon is waiting on,
			// because that would answer for a bind that has nothing to do with
			// the client's watch (issue #170).
			env := ipc.EnvWithBindResult(sdnotify.WithoutNotifyEnv(os.Environ()), "")
			return append(env, "GH_MONITOR_SOCK="+mux.SocketPath(sockDir, e.Name))
		},
	}
}

// handleHandoffOp serves the upgrade handoff's two protocol extensions
// (issue #73). OpHandoff returns this daemon's transferable watching state to
// the successor. OpHandoffFD — which only arrives after the state has been
// delivered — passes the listening socket itself, then shuts this daemon down
// without removing the socket path, which the successor now owns. The
// successor is serving on the adopted fd before this process exits, so
// clients re-connecting see the same socket, and their watchers resume from
// the baselines the state carried.
func (srv *daemonServer) handleHandoffOp(ctx context.Context, conn io.ReadWriter, req remote.Request) (bool, error) {
	switch req.Op {
	case handoff.OpInfo:
		raw, err := daemonInfoJSON(ctx, srv, srv.started)
		if err != nil {
			_ = remote.WriteFrame(conn, remote.Frame{Error: fmt.Sprintf("encode daemon info: %v", err)})
			return true, nil
		}
		return true, remote.WriteFrame(conn, remote.Frame{Result: raw})

	case handoff.OpReload:
		// The daemon starts its own successor so the successor lands in the
		// same cgroup and carries the same service invocation. A client that
		// spawned it would put it in the client's own cgroup, which under a
		// service manager is a daemon that dies with the unit (issue #193).
		if srv.respawn == nil {
			_ = remote.WriteFrame(conn, remote.Frame{Error: errNoSuccessor.Error()})
			return true, nil
		}
		pid, err := srv.respawn()
		if err != nil {
			_ = remote.WriteFrame(conn, remote.Frame{Error: err.Error()})
			return true, nil
		}
		raw, _ := json.Marshal(struct {
			PID int `json:"pid"`
		}{PID: pid})
		return true, remote.WriteFrame(conn, remote.Frame{Result: raw})

	case handoff.OpHandoff:
		state := srv.hub.ExportState()
		if srv.coverage != nil {
			state.Coverage = srv.coverage.Export()
		}
		raw, err := json.Marshal(state)
		if err != nil {
			_ = remote.WriteFrame(conn, remote.Frame{Error: fmt.Sprintf("encode handoff state: %v", err)})
			return true, nil
		}
		return true, remote.WriteFrame(conn, remote.Frame{Result: raw})

	case handoff.OpHandoffFD:
		uconn, ok := conn.(*net.UnixConn)
		if !ok {
			_ = remote.WriteFrame(conn, remote.Frame{Error: "handoff fd pass requires a Unix socket"})
			return true, nil
		}
		srv.handedOff.Store(true)
		if err := handoff.SendListener(uconn, srv.listener); err != nil {
			_ = remote.WriteFrame(conn, remote.Frame{Error: err.Error()})
			return true, err
		}
		// The successor now holds the listening socket: stop serving. Closing
		// the listener and cancelling ctx ends the accept loop and every
		// client connection; runDaemon's defers skip the socket removal
		// because handedOff is set.
		srv.shutdown(handoffStopped)
		return true, nil
	}
	return false, nil
}

// openDaemonEventLog opens the daemon's event log when the operator turned
// it on in the global preferences. It returns nil when the log is off, and
// reports a failure to open it with one loud line rather than refusing to
// start: the log is a witness, and a daemon that will not start because its
// log directory is unwritable is worse than a daemon that says so.
func openDaemonEventLog(cmd *cobra.Command, p prefs.Preferences) *eventlog.Writer {
	cfg := p.EventLog
	if cfg == nil {
		return nil
	}
	dir := cfg.Dir
	if dir == "" {
		dir = DefaultEventLogDir()
	}
	keep := cfg.KeepDays
	if keep <= 0 {
		keep = prefs.DefaultEventLogKeepDays
	}
	w, err := eventlog.New(dir, keep)
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"gh-monitor daemon: event log disabled (%v) — set a writable eventLog.dir in preferences\n", err)
		return nil
	}
	return w
}

// eventLogSink writes records to the daemon's event log, and reports a write
// failure once before giving up.
//
// Logging is a witness: a daemon that keeps failing to write is a daemon
// that keeps paying for the attempt, so the first failure disables the log
// with one loud line and the watch goes on.
type eventLogSink struct {
	w *eventlog.Writer

	mu     sync.Mutex
	failed bool
}

// log writes one record, unless a previous write already failed.
func (s *eventLogSink) log(record any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed {
		return
	}
	if err := s.w.Log(record); err != nil {
		s.failed = true
		_, _ = fmt.Fprintf(os.Stderr,
			"gh-monitor daemon: event log write failed (%v); logging disabled for this daemon\n", err)
	}
}

// logFetch records one hub fetch: the target, the tier the read ran at, and
// whether it changed anything.
func (s *eventLogSink) logFetch(target backend.Target, tier string, changed bool, backendName string, at time.Time) {
	s.log(eventlog.NewFetchRecord(target, tier, changed, backendName, at))
}

// logFailover records one watch that fell back from a sub-daemon to the
// hub: the watch, the sub-daemon it came from, and why it moved.
func (s *eventLogSink) logFailover(target backend.Target, from, reason string, at time.Time) {
	s.log(eventlog.NewFailoverRecord(target, from, reason, at))
}

// daemonFetchObserver records every hub fetch in the daemon's event log
// (issue #122): the target, the tier it was read at, and whether the read
// changed anything. A poll that found nothing changed delivers no update, so
// only the hub can say that it looked and found nothing.
func daemonFetchObserver(w *eventlog.Writer) hub.FetchObserver {
	sink := newEventLogSink(w)
	if sink == nil {
		return nil
	}
	return func(target backend.Target, tier monitor.QueryTier, changed bool, backendName string, at time.Time) {
		sink.logFetch(target, tier.String(), changed, backendName, at)
	}
}

// daemonFailoverObserver records every failover from a sub-daemon to the hub
// in the daemon's event log (issue #122).
func daemonFailoverObserver(w *eventlog.Writer) mux.FailoverObserver {
	sink := newEventLogSink(w)
	if sink == nil {
		return nil
	}
	return func(target backend.Target, from, reason string, at time.Time) {
		sink.logFailover(target, from, reason, at)
	}
}

// daemonWatchEndObserver records every watch stream that ended: the target,
// why it ended, and the reason the server gave the client when it closed the
// stream itself (issue #223, #246). It is the only place a dropped watch is a
// fact rather than an inference: the client reports the loss it sees, and the
// daemon says what happened at its end.
func daemonWatchEndObserver(w *eventlog.Writer) func(remote.WatchEnd) {
	sink := newEventLogSink(w)
	if sink == nil {
		return nil
	}
	return func(end remote.WatchEnd) {
		sink.log(eventlog.NewWatchEndRecord(end.Target, end.Reason, end.Closing, end.Served, end.At))
	}
}

// newEventLogSink returns a sink writing to w, or nil when the log is off.
func newEventLogSink(w *eventlog.Writer) *eventLogSink {
	if w == nil {
		return nil
	}
	return &eventLogSink{w: w}
}

// hubSource adapts the shared poller to backend.Source, so the daemon serves
// the same protocol as any other out-of-process backend.
type hubSource struct{ hub *hub.Hub }

// startBrokerTransport wires the optional broker-backed transport (see
// internal/broker) into the daemon's hub, if configured via
// GH_MONITOR_BROKER_ENDPOINT. It is a no-op — logged once, loudly, so a
// user can always tell which transport is answering — when the variable is
// unset, which is the default for every gh-monitor install that has never
// heard of this feature.
//
// Wiring is deliberately thin: a wake only ever triggers an existing
// RefreshPR/RefreshRepo fetch through the hub, never derives PR state
// itself, and every connection-state transition flows straight into
// h.SetBrokerHealth so a lost connection falls back to normal interval polling
// within one poll cycle. An outage that lasts is announced to every watch (see
// transportObserver), per the "absence is not success" guidance in the broker's
// own operator documentation.
//
// A wake also records coverage for the repository it names. That record, not
// the connection's health, is what lets the hub reduce or suspend a target's
// polling: one broker connection carries whichever repositories its webhooks
// publish, and repositories outside that set must keep being polled however
// healthy the socket looks. See hub.BrokerCoverage.
func startBrokerTransport(ctx context.Context, cmd *cobra.Command, h *hub.Hub) {
	cfg, ok := broker.ConfigFromEnv()
	if !ok {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(),
			"gh-monitor daemon: broker transport not configured (set GH_MONITOR_BROKER_ENDPOINT to enable) — polling only")
		return
	}

	h.SetBrokerIdleCap(broker.IdleCapFromEnv(brokerIdleCapDefault))

	// Coverage is what actually licenses skipping a poll — see
	// hub.BrokerCoverage. It starts empty and fills in as events arrive, so a
	// freshly started daemon polls every target normally until the broker has
	// proved, repository by repository, that it carries their events.
	coverage := broker.NewCoverage(broker.CoverageTTLFromEnv(broker.DefaultCoverageTTL))
	h.SetBrokerCoverage(coverage)

	w := broker.NewWatcher(cfg)
	// The transport log (issue #223) is the daemon's own record of this
	// connection: every attempt, every state change, and the outage and
	// recovered notices. A detached daemon has nowhere else to write them.
	tlog := openTransportLog(cmd)
	w.OnTransition = transportObserver(h, tlog, cmd.ErrOrStderr())
	w.OnState = func(state broker.State, err error) {
		detail := ""
		if err != nil {
			// A connect error can quote the presigned URL, which is a
			// credential.
			detail = broker.Redact(err.Error())
		}
		h.SetBrokerHealth(state == broker.StateHealthy)
		switch state {
		case broker.StateHealthy:
			// Say which wire is answering, and by the name that wire uses for
			// its destination: the frames path has no topic to subscribe to, and
			// naming one would be a log line about a session that does not exist.
			if cfg.Frames() {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: broker transport connected (JSON frames at %s)\n", cfg.Endpoint)
			} else {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: broker transport connected (topic %s)\n", cfg.Topic)
			}
		case broker.StateDegraded:
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: broker transport degraded (%s) — falling back to interval polling\n", detail)
		}
	}
	w.OnWake = func(owner, repo string, prNumber int) {
		// Every delivered event is evidence that this repository reaches us,
		// whether or not anything is watching it right now. Announce the first
		// one per repository so an operator can see which repositories the
		// wake path has actually taken over — and, by omission, which are
		// still being polled.
		if coverage.Note(owner, repo) {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"gh-monitor daemon: broker covers %s/%s — its watches now lean on wake events, polling stays the safety net for repositories not listed here\n",
				owner, repo)
		}
		if prNumber > 0 {
			_ = h.RefreshVia(backend.BackendBroker, resolver.Identity{Owner: owner, Repo: repo, Number: prNumber})
			return
		}
		// No PR number on the event (e.g. check_run/check_suite, which key
		// off a commit SHA): refresh every PR this daemon currently watches
		// for that repository rather than guess which one changed.
		h.RefreshRepoVia(backend.BackendBroker, owner, repo)
	}

	go func() {
		if err := w.Run(ctx); err != nil && ctx.Err() == nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: broker watcher stopped: %v\n", err)
		}
		if tlog != nil {
			_ = tlog.Close()
		}
	}()

	if cfg.Frames() {
		// The frames path subscribes to nothing: the Hub fans out to authenticated
		// sockets, so naming a topic filter here would describe a subscription that
		// does not exist.
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: broker transport enabled (JSON frames at %s)\n", cfg.Endpoint)
	} else {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: broker transport enabled (endpoint %s, topic %s)\n", cfg.Endpoint, cfg.Topic)
	}
	if tlog != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: broker transport log at %s\n", tlog.Path())
	}
}

func (s hubSource) Watch(ctx context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, error) {
	var ch <-chan backend.Update
	if opts.Once {
		// One-shot read: a single fetch + emit through the hub, no poller.
		// The returned channel closes after the current state is delivered.
		ch = s.hub.Once(ctx, t, opts)
	} else {
		// Subscribe detaches the consumer on its own when ctx is cancelled,
		// so the cancel function is deliberately dropped here: calling it
		// when Watch returns would detach before the caller reads anything.
		ch, _ = s.hub.Subscribe(ctx, t, opts)
	}
	if opts.Timeout <= 0 {
		return ch, nil
	}
	// A watch stops after the caller's timeout. The hub itself has no notion
	// of one (a shared poller outlives any single subscriber), so the
	// boundary enforces it: relay until the source closes or the timeout
	// fires, then close — a client reading the channel sees a clean EOF
	// either way.
	out := make(chan backend.Update, 16)
	timer := time.NewTimer(opts.Timeout)
	go func() {
		defer close(out)
		defer timer.Stop()
		for {
			select {
			case u, ok := <-ch:
				if !ok {
					return
				}
				select {
				case out <- u:
				case <-timer.C:
					return
				}
			case <-timer.C:
				return
			}
		}
	}()
	return out, nil
}

// The reasons a daemon gives a watch it is closing itself (issue #246). They
// reach the client in the closing frame, and the client repeats them in the
// notice it raises, so an operator reads why the watch reconnected instead of
// a bare "connection lost".
// errDaemonStopped is a daemon that was asked to stop: SIGTERM, SIGINT, or a
// service restart.
var errDaemonStopped = errors.New("the daemon was stopped")

// handoffStopped is the reason a daemon that handed its socket to a successor
// gives the watches it leaves behind: they reconnect to the successor.
const handoffStopped = "handing the socket to its successor"

// daemonServer carries what serving one connection needs beyond the hub: the
// listener (for the upgrade handoff's fd pass), the shutdown hook that lets a
// successor daemon take over mid-flight (issue #73), and — when sub-daemons
// are configured — the registry that routes kinds to them (issue #88).
type daemonServer struct {
	hub      *hub.Hub
	listener net.Listener
	routes   *mux.Registry
	coverage *mux.CoverageMap // per-repository coverage; nil without sub-daemons
	interval time.Duration    // the hub's polling cadence, quoted in first-poll messages
	safety   time.Duration    // coveredSafetyInterval; 0 turns the safety fetch off
	// pref is the router's wake-path preference: the hub serves a pull
	// request when an Event Streams stream can carry it, and a sub-daemon
	// otherwise.
	pref      mux.Preference
	handedOff *atomic.Bool
	evlog     *eventlog.Writer // the daemon's event log; nil when it is off
	shutdown  func(reason string)
	// socket and info describe this daemon start to a successor and to
	// `gh monitor doctor`; clients is what it is serving right now; respawn
	// starts this daemon's successor for a supervised reload (issue #193).
	socket          string
	socketActivated bool
	info            daemonInfo
	clients         *clientRegistry
	respawn         func() (int, error)
	started         time.Time
}

// serveClient handles one client connection with the shared backend protocol.
func serveClient(ctx context.Context, srv *daemonServer, conn net.Conn) {
	// The hub shares a fetch; it does not read, mutate, or render. Declaring
	// only what it does is what lets a client fall back to the built-in backend
	// for everything else.
	var src backend.Source = hubSource{hub: srv.hub}
	if srv.routes != nil {
		// Sub-daemon kinds go to their owning sub-daemon, and the hub serves
		// everything else (issue #114 routes resumable watches too).
		src = mux.RoutingSource{
			Reg: srv.routes, Fallback: hubSource{hub: srv.hub},
			SafetyInterval: srv.safety, HubInterval: srv.interval,
			Pref:       srv.pref,
			OnFailover: daemonFailoverObserver(srv.evlog),
		}
	}
	// Record what this connection asks for, so the daemon can report what it
	// serves (OpInfo) instead of an operator having to guess.
	entry := srv.clients.add(handoff.PeerPID(conn))
	defer srv.clients.remove(entry)
	ctx = withClientEntry(ctx, entry)
	src = recordingSource{inner: src, reg: srv.clients, entry: entry}

	cfg := remote.ServerConfig{
		Name:   DaemonBackendName,
		Kinds:  backend.AllKinds(),
		Source: src,
		// Watchers survive a daemon upgrade: the hello announces that a
		// dropped stream can be re-established with the same ResumeID, and
		// the handoff ops below transfer this daemon's state to its
		// successor when an upgraded daemon starts (issue #73).
		Resumable: true,
		// Every watch that ends is a fact worth keeping: a client that
		// reconnects cannot say whether the stream ended at the proxy in
		// front of this daemon or at the daemon itself, and the daemon's own
		// stdout goes to /dev/null when it is detached (issue #223).
		OnWatchEnd: daemonWatchEndObserver(srv.evlog),
		HandleOp: func(ctx context.Context, conn io.ReadWriter, req remote.Request) (bool, error) {
			return srv.handleHandoffOp(ctx, conn, req)
		},
	}
	// A read inside Serve is not context-aware, so closing the connection is
	// what unblocks one when the daemon shuts down. The close waits for Serve
	// to return: an attached watch is told why the stream is ending in a
	// closing frame, and closing the connection first would turn that planned
	// stop back into the bare EOF this change exists to remove (issue #246).
	served := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			select {
			case <-served:
			case <-time.After(closingWriteGrace):
				_ = conn.Close()
			}
		case <-served:
		}
	}()

	serr := remote.Serve(ctx, conn, cfg)
	close(served)
	if serr != nil && ctx.Err() == nil && !isDisconnect(serr) {
		_, _ = fmt.Fprintf(os.Stderr, "gh-monitor: serve client: %v\n", serr)
	}
}

// closingWriteGrace is how long a connection whose Serve has not returned is
// given to finish writing its closing frame after the daemon stops. Only a
// connection blocked reading is closed by force, and a stopped daemon has
// nothing left to wait for.
const closingWriteGrace = time.Second

// isDisconnect reports whether err is a client hanging up. Clients probe the
// socket to see whether a daemon is live and then close, so this is the
// common case, not a fault — logging it would bury real errors in noise.
func isDisconnect(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET)
}

// spawnDaemonFn spawns a detached daemon bound to socket. It is a package
// variable so tests can substitute an in-process server instead of re-exec'ing
// the real binary.
var spawnDaemonFn = spawnDaemon

// autostartEnv names the variable that turns daemon auto-start off.
const autostartEnv = "GH_MONITOR_AUTOSTART"

// daemonAutostart reports whether `gh monitor` clients should spawn a daemon
// when none is running. Default true; opt out with GH_MONITOR_AUTOSTART=0.
func daemonAutostart() bool {
	return os.Getenv(autostartEnv) != "0"
}

// autostartDaemon spawns a daemon (if none is listening) and waits for it to
// accept connections. It is race-safe: if several clients autostart at once,
// ipc.Listen's liveness probe ensures only one daemon binds the socket, and
// every client's WaitReady still succeeds against the winner.
//
// The returned bool says whether THIS invocation's own daemon won the socket.
// When it is false, the daemon serving the watch is somebody else's, so the
// caller's --interval never reached it (issue #170). An unknown outcome — the
// spawned daemon reported nothing, because it predates the report or died
// before it could — is reported as true: the previous behaviour, in which a
// client that spawned a daemon assumed the daemon was its own.
func autostartDaemon(ctx context.Context, socket string, interval time.Duration) (bool, error) {
	// The policy lives here rather than at each caller: this function starts a
	// daemon without being asked to, which is exactly what
	// GH_MONITOR_AUTOSTART=0 forbids — including when the daemon a watch was
	// riding on has crashed and the client is the only thing left to notice.
	if !daemonAutostart() {
		return false, fmt.Errorf("%s=0: not starting a daemon on %s", autostartEnv, socket)
	}
	// The spawned daemon reports the bind outcome through this file, because
	// it is detached with its stdio on /dev/null and cannot answer on a pipe
	// the parent still holds. Each spawn gets its own file, so two clients
	// cold-starting the same socket never read each other's answer.
	resultPath, err := ipc.NewBindResultPath()
	if err != nil {
		// Without a place to put the answer, fall back to the old behaviour:
		// spawn the daemon and assume it is the one serving.
		resultPath = ""
	}
	defer ipc.RemoveBindResult(resultPath)

	if err := spawnDaemonFn(socket, interval, resultPath); err != nil {
		return false, err
	}
	if err := ipc.WaitReady(ctx, socket, 8*time.Second); err != nil {
		return false, err
	}

	if resultPath == "" {
		return true, nil
	}
	// The socket can answer before the daemon's report lands: it binds, then
	// writes down that it won. Wait briefly for the answer rather than read
	// once and mistake the gap for an unknown outcome.
	outcome, err := ipc.WaitForBindResult(resultPath, bindResultWait)
	if err != nil {
		// Unknown: assume the daemon this invocation started is the one
		// serving. A missing report must never break the watch.
		return true, nil
	}
	return outcome == ipc.BindWon, nil
}

// bindResultWait bounds how long a client waits for the spawned daemon to
// report its bind outcome. The daemon writes the file within milliseconds of
// binding, so this only covers the gap between the socket becoming
// answerable and the report landing. It is short on purpose: an unreported
// outcome falls back to the previous behaviour, and a watch must not wait on
// a report that is never coming.
const bindResultWait = 2 * time.Second

// spawnDaemon re-executes the current binary as a detached `gh monitor daemon`
// that outlives the client. Stdio is redirected to /dev/null and the process
// is detached from the parent terminal (setsid on Unix, CREATE_NEW_PROCESS_GROUP
// | DETACHED_PROCESS on Windows) so it survives the client exiting.
//
// bindResultPath, when not empty, is where the spawned daemon reports whether
// it won the socket. The client needs the answer: a daemon that lost the bind
// race serves nothing, and the client must not assume its own --interval
// reached the daemon that does serve (issue #170).
func spawnDaemon(socket string, interval time.Duration, bindResultPath string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate executable: %w", err)
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", os.DevNull, err)
	}
	defer func() { _ = devnull.Close() }()

	cmd := exec.Command(exe, "daemon", "--socket", socket, "--interval", strconv.Itoa(int(interval.Seconds())))
	cmd.Stdin = devnull
	cmd.Stdout = devnull
	cmd.Stderr = devnull
	// A freshly started daemon begins its own re-exec chain. It also reports
	// its bind outcome into bindResultPath; an empty path strips any inherited
	// report file so a nested spawn never answers for another client.
	cmd.Env = ipc.EnvWithBindResult(reexec.ChildEnv(), bindResultPath)
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("spawn daemon: %w", err)
	}
	// Release the child so it is not reaped when this client exits.
	_ = cmd.Process.Release()
	return nil
}

// coverageFile is where the daemon keeps the coverage map between runs:
// $GH_MONITOR_COVERAGE_FILE, else coverage.json in the user cache directory.
func coverageFile() string {
	if p := os.Getenv("GH_MONITOR_COVERAGE_FILE"); p != "" {
		return p
	}
	base, err := os.UserCacheDir()
	if err != nil {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".cache")
	}
	return filepath.Join(base, "gh-monitor", "coverage.json")
}

// startCoverageMap builds the per-repository coverage map for a daemon with
// sub-daemons: it loads what the last run (or the predecessor daemon, over
// the upgrade handoff) knew, hands it to the registry, and saves it again
// whenever it changes. A map that cannot be read starts empty, which fails
// towards polling.
func startCoverageMap(ctx context.Context, cmd *cobra.Command, routes *mux.Registry, adopted *hub.State) *mux.CoverageMap {
	m := mux.NewCoverageMap(broker.CoverageTTLFromEnv(broker.DefaultCoverageTTL), mux.DefaultDegradedGrace)
	path := coverageFile()
	if err := m.Load(path); err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: ignoring unreadable coverage map %s (%v)\n", path, err)
	}
	if adopted != nil {
		m.Import(adopted.Coverage)
	}
	if n := len(m.Snapshot()); n > 0 {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: %d repositories had sub-daemon coverage before this start; they route to it until it reports otherwise\n", n)
	}
	routes.SetCoverage(m)
	go func() {
		save := func() {
			if err := m.Save(path); err != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "gh-monitor daemon: could not save the coverage map (%v)\n", err)
			}
		}
		for {
			changed := m.Changed()
			select {
			case <-ctx.Done():
				save()
				return
			case <-changed:
				time.Sleep(time.Second) // coalesce a burst, such as a full set arriving
				save()
			}
		}
	}()
	return m
}
