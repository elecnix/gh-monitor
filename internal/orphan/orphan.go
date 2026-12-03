// Package orphan stops a resident gh-monitor watch whose launcher has exited.
//
// The monitor's contract is to poll until the target merges or closes, or
// until it is stopped explicitly. Nothing connected a watch to the process
// that started it, so a coding-agent session that exited — or a pane that
// closed, or a session that was replaced — left its monitor reparented and
// still polling (issue #129). Thirty such orphans share one GitHub API budget
// and starve the sessions that are still alive.
//
// A watch whose launcher was already gone when the guard started cannot be
// tied to a session at all: every coding-agent tool call runs through a
// shell that exits before the backgrounded child is scheduled, so the child
// is adopted by init immediately. Such a watch is never ended by the guard;
// a failed write to its consumer ends it instead. Only a watch with an
// identified launcher can be stopped when that launcher exits.
//
// The visible signature of a launcher that exited is a changed parent pid:
// the OS reassigns the child to a new parent (init, launchd, or the user
// service manager) when the old parent exits. A goroutine polls the launcher
// pid and closes Done when it differs from the pid captured at start, or when
// the walk reports LauncherGone: a chain that ends at init has already lost
// its launcher, and init never changes. The launcher is resolved past wrapper
// processes — `gh` forks
// the extension and waits, so the watch's own parent never changes and
// watching os.Getppid() alone missed every watch started through the CLI (see
// launcher.go). Polling rather than prctl(PR_SET_PDEATHSIG, SIGTERM) is
// deliberate: PDEATHSIG observes the parent's main thread, which a
// multi-threaded launcher (Node, .NET) exits long before its process ends, so
// it would stop healthy watches. A few process-table reads per tick are the
// whole cost.
package orphan

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// OptOutEnv disables the orphan guard when set to "0". Every other value,
// including unset, keeps it on. It mirrors GH_MONITOR_REEXEC so an operator
// who opted out of one resident-process behaviour can reason about the other
// with the same convention.
const OptOutEnv = "GH_MONITOR_ORPHAN_GUARD"

// DefaultInterval is how often the guard re-reads the parent pid. It is short
// next to the watch's own minimum poll interval (10s), so detection never
// dominates the latency, and one integer read per tick costs nothing.
const DefaultInterval = 5 * time.Second

// Guard watches for the launcher's exit and reports it through Done.
type Guard struct {
	// ppid is the parent pid captured when polling started. It is written
	// once in Start and read by String, potentially from any goroutine, so
	// it is an atomic: the field has no other writer, and an atomic is the
	// cheapest thing that makes every read safe.
	ppid atomic.Int64
	// ppidFn returns the current parent pid. Tests inject their own so a
	// reparenting needs no real process.
	ppidFn func() int
	// interval is the poll cadence.
	interval time.Duration
	// aliveFn reports whether a pid still runs. The poll consults it when the
	// walk reports LauncherGone but the resolved launcher has not exited.
	aliveFn func(int) bool
	// resolvedFn reports whether the current pid came from the same source as
	// the baseline: the walk, not the parent-pid fallback.
	resolvedFn func() bool
	// done closes when the launcher is gone.
	done chan struct{}
	// stopc and stopOnce back Stop, which tests use to release the poll
	// goroutine. startOnce makes Start single-use. A production guard lives
	// exactly as long as its process and never calls Stop.
	stopOnce  sync.Once
	startOnce sync.Once
	stopc     chan struct{}
}

// New builds a guard that polls ppidFn at interval. It does not poll until
// Start; the indirection exists so a test can wire a fake poller before
// anything reads it.
func New(interval time.Duration, ppidFn func() int) *Guard {
	return &Guard{
		ppidFn: ppidFn,
		// An injected poller has one source by construction, so by default every
		// reading is comparable to the baseline. Start overrides this with the
		// check that matters in production.
		resolvedFn: func() bool { return true },
		interval:   interval,
		done:       make(chan struct{}),
		stopc:      make(chan struct{}),
	}
}

// Start polls the launcher pid for its change: the first non-wrapper ancestor
// of this process, or the immediate parent when the walk cannot be done.
func Start(interval time.Duration) *Guard {
	g := New(interval, LauncherPID)
	g.aliveFn = processAlive
	// Only a walk that still resolves yields a pid comparable to the baseline.
	// A walk that has started failing yields the parent-pid fallback, which is a
	// different question and must not be read as "my launcher exited".
	g.resolvedFn = func() bool {
		return ResolveLauncherArgs(os.Getpid(), procParentOf, procArgsOf) > 0
	}
	return g.Start()
}

// LauncherPID is the pid whose exit means the launcher that started this
// watch is gone. It falls back to the immediate parent whenever the process
// tree cannot be inspected, which is the guard's behaviour without the walk.
//
// Callers must compare like with like: a walk that succeeds once and fails
// later switches pid sources, and the guard would read that switch as "my
// launcher exited" and stop a healthy watch. Guard.Start captures the baseline
// through this function and keeps it; the poll only reports a change when the
// walk still resolves, so a transient unreadable /proc is silence rather than a
// stop.
func LauncherPID() int {
	if pid := ResolveLauncherArgs(os.Getpid(), procParentOf, procArgsOf); pid > 0 || pid == LauncherGone {
		return pid
	}
	return os.Getppid()
}

// Start captures the parent pid and launches the poll loop. The first read
// is the baseline every later poll compares against. A baseline or a later
// reading of LauncherGone means the launcher has already exited, so the guard
// fires on that tick without waiting for pid 1 to change. A guard is
// single-use: a second Start on the same guard is a no-op, not a second poll
// loop racing the first for the done channel.
func (g *Guard) Start() *Guard {
	g.startOnce.Do(func() {
		if g.ppidFn == nil {
			// A guard without a poller has nothing to watch; disable it the
			// same way a zero baseline does.
			return
		}
		baseline := g.ppidFn()
		g.ppid.Store(int64(baseline))
		// A baseline of 0 is not a usable parent pid: the poll condition
		// (a different, non-zero parent) can then never be true, so the
		// guard would hold every watch forever. A failed read disables the
		// guard for this process — fail-safe in the direction of the
		// launcher still being present, never in the direction of a
		// permanently unwatchable process.
		if baseline == 0 {
			return
		}
		go func(ppid int) {
			ticker := time.NewTicker(g.interval)
			defer ticker.Stop()
			for {
				select {
				case <-g.stopc:
					return
				case <-ticker.C:
					cur := g.ppidFn()
					// Init adopted this process or its wrapper. That is the
					// launcher's exit only when the launcher itself is gone: a
					// short-lived wrapper shell exits while the session above it
					// still runs, and the watch must outlive that shell.
					if cur == LauncherGone {
						alive := ppid > 0 && g.aliveFn != nil && g.aliveFn(ppid)
						if alive {
							continue
						}
						// A baseline of LauncherGone is a watch whose launcher
						// exited before the guard started: the short-lived
						// shell of a tool call that backgrounded it. No pid
						// identifies its session, so the guard has nothing to
						// watch and must not end it; a failed write ends the
						// watch when its consumer is gone.
						if ppid == LauncherGone {
							continue
						}
						close(g.done)
						return
					}
					// A read that fails, or a walk that suddenly cannot resolve,
					// yields a pid from a different source than the baseline. That
					// is not evidence the launcher left, so it is skipped rather
					// than compared.
					if cur == 0 || cur == ppid {
						continue
					}
					if !g.resolvedFn() {
						continue
					}
					close(g.done)
					return
				}
			}
		}(baseline)
	})
	return g
}

// Stop releases the poll goroutine. A production guard never calls it: its
// process exiting is the release. Tests call it so they leave no goroutine
// ticking. Like Done, it tolerates a nil guard, so a caller's defer needs no
// conditional.
//
// Stop never closes Done. A closed Done means the launcher exited — the one
// signal this package reports — so a caller selecting on Done can never
// mistake a Stop for a reparenting. (Tests use Stop only to release the
// goroutine of a guard whose Done nobody selects on afterwards.)
func (g *Guard) Stop() {
	if g == nil {
		return
	}
	g.stopOnce.Do(func() { close(g.stopc) })
}

// Done closes when the launcher has exited (the parent pid changed). A nil
// guard's Done blocks forever, so a caller can select on it unconditionally:
// Done() on a nil *Guard is a nil channel receive, which never fires. That is
// what makes the disabled case free for callers.
func (g *Guard) Done() <-chan struct{} {
	if g == nil {
		return nil
	}
	return g.done
}

// envEnabled reports whether the guard is enabled: any value for
// GH_MONITOR_ORPHAN_GUARD except "0".
func envEnabled() bool {
	return os.Getenv(OptOutEnv) != "0"
}

// MaybeStart returns a started guard for this process, or nil when the guard
// is disabled. The nil is safe for callers: Done() on it never fires.
func MaybeStart() *Guard {
	if !envEnabled() {
		return nil
	}
	return Start(DefaultInterval)
}

// String renders the guard's baseline ppid for diagnostics.
func (g *Guard) String() string {
	if g == nil {
		return "guard disabled"
	}
	if g.ppid.Load() == LauncherGone {
		return "launcher gone"
	}
	return "ppid " + fmt.Sprintf("%d", g.ppid.Load())
}
