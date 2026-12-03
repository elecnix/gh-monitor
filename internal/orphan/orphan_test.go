package orphan

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestGuardExitsWhenPPIDChanges is the orphan-detection contract: the guard
// captures the parent pid it starts with, then a poll that observes a
// different parent pid closes Done. A changed ppid is the only visible
// signature of a launcher that exited while its child kept running.
func TestGuardExitsWhenPPIDChanges(t *testing.T) {
	// A guard wired to a stable poller never fires, however long it polls.
	// The atomic is what lets the test reparent the fake launcher while the
	// poll goroutine reads the same variable.
	var current atomic.Int64
	current.Store(4242)
	g := New(20*time.Millisecond, func() int { return int(current.Load()) }).Start()
	defer g.Stop()
	select {
	case <-g.Done():
		t.Fatal("guard fired while the parent pid stayed the same")
	case <-time.After(100 * time.Millisecond):
	}

	// Simulate reparenting: a launcher that exited leaves the child with a
	// parent pid it did not start with.
	current.Store(4243)
	select {
	case <-g.Done():
		// The expected path: the changed parent stops the watch.
	case <-time.After(2 * time.Second):
		t.Fatal("guard did not fire after the parent pid changed")
	}
}

// TestStartDoesNotFireWhileTheParentLives pins the real-process path: Start
// captures this test process's own parent (the go test driver) and a watch
// against it must hold for at least a couple of polls.
func TestStartDoesNotFireWhileTheParentLives(t *testing.T) {
	g := Start(20 * time.Millisecond)
	defer g.Stop()
	select {
	case <-g.Done():
		t.Fatal("guard fired while the real parent is still alive")
	case <-time.After(150 * time.Millisecond):
	}
}

// TestNilGuardDoneNeverFires pins the disabled-case contract: a nil guard's
// Done() never fires, so a caller can select on it unconditionally.
func TestNilGuardDoneNeverFires(t *testing.T) {
	var g *Guard
	select {
	case <-g.Done():
		t.Fatal("a nil guard's Done must never fire")
	case <-time.After(20 * time.Millisecond):
	}
	assertEqual(t, "guard disabled", g.String())
}

// TestEnvEnabled pins the opt-out: GH_MONITOR_ORPHAN_GUARD=0 must disable the
// guard, and every other value (including unset) must keep it on.
func TestEnvEnabled(t *testing.T) {
	t.Setenv("GH_MONITOR_ORPHAN_GUARD", "0")
	if envEnabled() {
		t.Fatal("GH_MONITOR_ORPHAN_GUARD=0 must disable the guard")
	}
	t.Setenv("GH_MONITOR_ORPHAN_GUARD", "1")
	if !envEnabled() {
		t.Fatal("GH_MONITOR_ORPHAN_GUARD=1 must enable the guard")
	}
	t.Setenv("GH_MONITOR_ORPHAN_GUARD", "")
	if !envEnabled() {
		t.Fatal("an unset GH_MONITOR_ORPHAN_GUARD must enable the guard")
	}
}

// TestMaybeStartHonoursOptOut wires the public entry point to the env var.
func TestMaybeStartHonoursOptOut(t *testing.T) {
	t.Setenv("GH_MONITOR_ORPHAN_GUARD", "0")
	if g := MaybeStart(); g != nil {
		g.Stop()
		t.Fatal("MaybeStart must return nil when the guard is disabled")
	}
}

// assertEqual is a tiny local assertion keeping this package free of testify
// while the rest of the repo keeps its own conventions.
func assertEqual(t *testing.T, want, got string) {
	t.Helper()
	if want != got {
		t.Fatalf("want %q, got %q", want, got)
	}
}

// TestNilGuardStopToleratesNil pins the deferred-call contract: a caller that
// wires `defer guard.Stop()` around a maybe-nil guard must not panic in the
// disabled case.
func TestNilGuardStopToleratesNil(t *testing.T) {
	var g *Guard
	g.Stop()
}

// TestStartIsSingleUse pins the single-use contract from review: a second
// Start on the same guard must not spawn a second poll loop that races the
// first for the done channel (a double close panics). One Start wins; a
// later reparenting is still detected by the surviving loop.
func TestStartIsSingleUse(t *testing.T) {
	var current atomic.Int64
	current.Store(4242)
	g := New(20*time.Millisecond, func() int { return int(current.Load()) })
	g.Start()
	g.Start() // must be a no-op, not a panic waiting to happen
	defer g.Stop()
	current.Store(4243)
	select {
	case <-g.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("guard did not fire after the parent pid changed")
	}
}

// TestZeroPPIDBaselineDisablesTheGuard pins the zero-baseline contract from
// review: a baseline read of 0 is not a usable parent pid (the poll
// condition could then never be true), so the guard disables itself rather
// than holding the watch forever.
func TestZeroPPIDBaselineDisablesTheGuard(t *testing.T) {
	g := New(20*time.Millisecond, func() int { return 0 }).Start()
	defer g.Stop()
	select {
	case <-g.Done():
		t.Fatal("a zero baseline must not produce a firing guard")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestNilPPIDFnDisablesTheGuard pins the nil-poller contract from review:
// New with a nil ppidFn must yield a disabled guard (Done never fires), not
// a panic on the first poll.
func TestNilPPIDFnDisablesTheGuard(t *testing.T) {
	g := New(20*time.Millisecond, nil).Start()
	defer g.Stop()
	select {
	case <-g.Done():
		t.Fatal("a nil ppidFn must not produce a firing guard")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestResolveLauncherWalksPastGh is the shape that leaked pollers: the watch's
// parent is `gh`, which forks the extension and waits, so `gh` is what gets
// reparented when the session exits — and watching the watch's own parent
// reported "launcher alive" forever.
func TestResolveLauncherWalksPastGh(t *testing.T) {
	// 100 = watch, 200 = gh (wrapper), 300 = the session that asked for it.
	tree := map[int]struct {
		ppid int
		comm string
	}{
		100: {200, "gh-monitor"},
		200: {300, "gh"},
		300: {1, "pi"},
	}
	parentOf := func(pid int) (int, string, bool) {
		e, ok := tree[pid]
		return e.ppid, e.comm, ok
	}
	if got := ResolveLauncher(100, parentOf); got != 300 {
		t.Fatalf("ResolveLauncher = %d, want the session 300 (not the wrapper)", got)
	}
}

// TestResolveLauncherDirectParent covers a direct invocation: the shell that
// started the watch is its launcher, resolved on the first hop — the guard's
// behaviour before wrappers were considered.
func TestResolveLauncherDirectParent(t *testing.T) {
	parentOf := func(pid int) (int, string, bool) {
		switch pid {
		case 100:
			return 50, "gh-monitor", true
		case 50:
			return 1, "bash", true
		}
		return 0, "", false
	}
	if got := ResolveLauncher(100, parentOf); got != 50 {
		t.Fatalf("ResolveLauncher = %d, want 50", got)
	}
}

func TestResolveLauncherUnknownIsZero(t *testing.T) {
	parentOf := func(int) (int, string, bool) { return 0, "", false }
	if got := ResolveLauncher(100, parentOf); got != 0 {
		t.Fatalf("ResolveLauncher = %d, want 0 when the tree is unreadable", got)
	}
	if got := ResolveLauncher(100, nil); got != 0 {
		t.Fatalf("ResolveLauncher with no reader = %d, want 0", got)
	}
}

// TestLauncherPIDIsReadable pins the fallback on this platform: the guard must
// always have a usable baseline pid, even when the walk finds nothing.
func TestLauncherPIDIsReadable(t *testing.T) {
	if got := LauncherPID(); got <= 0 {
		t.Fatalf("LauncherPID = %d, want a positive pid", got)
	}
}

// TestResolveLauncherChainEndingAtInit is the shape of a leaked watch after
// its session exited: the wrapper was reparented to init, so the walk ends
// there. Init is not a launcher that can exit, so the walk must report the
// launcher as gone rather than as a pid to wait on forever.
func TestResolveLauncherChainEndingAtInit(t *testing.T) {
	for _, initComm := range []string{"launchd", "systemd", "init"} {
		tree := map[int]struct {
			ppid int
			comm string
		}{
			100: {200, "gh-monitor"},
			200: {1, "gh"},
			1:   {0, initComm},
		}
		parentOf := func(pid int) (int, string, bool) {
			e, ok := tree[pid]
			return e.ppid, e.comm, ok
		}
		if got := ResolveLauncher(100, parentOf); got != LauncherGone {
			t.Fatalf("ResolveLauncher = %d under %s, want LauncherGone", got, initComm)
		}
	}
}

// TestResolveLauncherUninspectableInitIsGone covers a hardened /proc where
// pid 1 cannot be read: it is still init, so the launcher is still gone.
func TestResolveLauncherUninspectableInitIsGone(t *testing.T) {
	parentOf := func(pid int) (int, string, bool) {
		switch pid {
		case 100:
			return 200, "gh-monitor", true
		case 200:
			return 1, "gh", true
		}
		return 0, "", false
	}
	if got := ResolveLauncher(100, parentOf); got != LauncherGone {
		t.Fatalf("ResolveLauncher = %d, want LauncherGone when init cannot be inspected", got)
	}
}

// TestResolveLauncherContainerEntrypointIsAlive pins the container case: the
// pid 1 of a namespace that started the watch itself is a live launcher,
// whether it is the entrypoint shell or agent, or tini under `docker run
// --init`, which spawns the command rather than adopting it. Its exit ends
// the namespace, so the guard waits on it like any other launcher instead of
// stopping the watch at once.
func TestResolveLauncherContainerEntrypointIsAlive(t *testing.T) {
	for _, entry := range []string{"sh", "bash", "node", "tini", "docker-init", "dumb-init"} {
		tree := map[int]struct {
			ppid int
			comm string
		}{
			100: {200, "gh-monitor"},
			200: {1, "gh"},
			1:   {0, entry},
		}
		parentOf := func(pid int) (int, string, bool) {
			e, ok := tree[pid]
			return e.ppid, e.comm, ok
		}
		if got := ResolveLauncher(100, parentOf); got != 1 {
			t.Fatalf("ResolveLauncher = %d under entrypoint %s, want the live pid 1", got, entry)
		}
	}
}

// A watch whose launcher exited before the guard started cannot be tied to a
// session: that is the shape of a tool call that backgrounded the watch and
// returned, and ending it there is the exit-after-first-poll bug. The guard
// must leave it running.
func TestGuardDefersWhenTheLauncherIsGoneAtStart(t *testing.T) {
	g := New(20*time.Millisecond, func() int { return LauncherGone }).Start()
	defer g.Stop()
	select {
	case <-g.Done():
		t.Fatal("guard fired on a watch whose launcher was already gone at start")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestGuardDoesNotFireOnALivePidOne pins the container case end to end: a
// launcher that is pid 1 and alive is an ordinary stable baseline.
func TestGuardDoesNotFireOnALivePidOne(t *testing.T) {
	g := New(20*time.Millisecond, func() int { return 1 }).Start()
	defer g.Stop()
	select {
	case <-g.Done():
		t.Fatal("guard fired on a live launcher that happens to be pid 1")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestGuardFiresWhenReparentedToInit covers the walk's view after the session
// exits: the resolved launcher goes from the session's pid to gone.
func TestGuardFiresWhenReparentedToInit(t *testing.T) {
	var current atomic.Int64
	current.Store(300)
	g := New(20*time.Millisecond, func() int { return int(current.Load()) }).Start()
	defer g.Stop()
	select {
	case <-g.Done():
		t.Fatal("guard fired while the launcher was alive")
	case <-time.After(100 * time.Millisecond):
	}
	current.Store(LauncherGone)
	select {
	case <-g.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("guard did not fire after init adopted the wrapper")
	}
}

// A coding agent runs each Bash tool call through a short-lived `zsh -c`
// shell. A watch that call leaves in the background must outlive the call:
// the launcher is the agent session above that shell, not the shell.
func TestResolveLauncherWalksPastOneShotShell(t *testing.T) {
	chain := map[int]struct {
		ppid int
		comm string
	}{
		100: {90, "gh-monitor"},
		90:  {80, "gh"},
		80:  {70, "zsh"},
		70:  {1, "claude"},
	}
	parentOf := func(pid int) (int, string, bool) {
		e, ok := chain[pid]
		return e.ppid, e.comm, ok
	}
	argsOf := func(pid int) (string, bool) {
		if pid == 80 {
			return "zsh -c source /tmp/snapshot && eval 'gh monitor --ref main'", true
		}
		return "", false
	}
	if got := ResolveLauncherArgs(100, parentOf, argsOf); got != 70 {
		t.Fatalf("launcher = %d, want 70 (the agent above the one-shot shell)", got)
	}
}

// An interactive shell is a launcher: closing that terminal must end the
// watch, exactly as before.
func TestResolveLauncherKeepsAnInteractiveShell(t *testing.T) {
	chain := map[int]struct {
		ppid int
		comm string
	}{
		100: {90, "gh-monitor"},
		90:  {80, "gh"},
		80:  {70, "zsh"},
		70:  {1, "claude"},
	}
	parentOf := func(pid int) (int, string, bool) {
		e, ok := chain[pid]
		return e.ppid, e.comm, ok
	}
	argsOf := func(pid int) (string, bool) { return "zsh", pid == 80 }
	if got := ResolveLauncherArgs(100, parentOf, argsOf); got != 80 {
		t.Fatalf("launcher = %d, want 80 (the interactive shell)", got)
	}
}

// When the one-shot shell exits, the watch is reparented and the walk reports
// LauncherGone. The guard must keep watching while the resolved launcher —
// the agent session — still runs, and fire only when it is gone.
func TestGuardWaitsForALiveLauncherAfterReparenting(t *testing.T) {
	var tick atomic.Int32
	launcherAlive := atomic.Bool{}
	launcherAlive.Store(true)
	g := New(10*time.Millisecond, func() int {
		if tick.Add(1) == 1 {
			return 70
		}
		return LauncherGone
	})
	g.aliveFn = func(pid int) bool { return pid == 70 && launcherAlive.Load() }
	g.Start()
	defer g.Stop()
	select {
	case <-g.Done():
		t.Fatal("guard fired while the launcher (the agent session) still runs")
	case <-time.After(80 * time.Millisecond):
	}
	launcherAlive.Store(false)
	select {
	case <-g.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("guard never fired after the launcher exited")
	}
}
