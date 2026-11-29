package cmd

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/backend/gh"
	"github.com/elecnix/gh-monitor/backend/remote"
	"github.com/elecnix/gh-monitor/internal/activation"
	"github.com/elecnix/gh-monitor/internal/handoff"
	"github.com/elecnix/gh-monitor/internal/hub"
	"github.com/elecnix/gh-monitor/internal/ipc"
	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/elecnix/gh-monitor/internal/mux"
	"github.com/elecnix/gh-monitor/internal/mux/muxtest"
	"github.com/elecnix/gh-monitor/internal/prefs"
	"github.com/elecnix/gh-monitor/internal/resolver"
	"github.com/elecnix/gh-monitor/internal/subdaemon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// init keeps tests away from a real user's daemon socket on a developer
// machine. Unsetting the variable is not enough: the default path is the real
// daemon's, and a --once read attaches to any daemon already listening there
// (issue #114). Tests that want a daemon set their own with t.Setenv.
func init() {
	dir, err := os.MkdirTemp(shortTmpDir(), "ghmon-nodaemon-*")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("GH_MONITOR_SOCK", filepath.Join(dir, "never-bound.sock"))
}

// closedPR builds a CLOSED PR whose single check suite is COMPLETED/SUCCESS —
// a real terminal CI state (see AGENTS.md). A closed PR makes the daemon
// stream terminate naturally, so single-client tests get a clean end.
func closedPR() *monitor.PullRequest {
	suite := monitor.CheckSuite{Status: "COMPLETED", Conclusion: "SUCCESS", App: monitor.AppInfo{Name: "ci"}}
	return &monitor.PullRequest{
		State: "CLOSED",
		Commits: monitor.CommitNodes{Nodes: []monitor.Commit{{Commit: monitor.CommitDetails{
			Oid: "aaaaaaa", CheckSuites: monitor.SuiteNodes{Nodes: []monitor.CheckSuite{suite}},
		}}}},
	}
}

// openPR builds an OPEN PR with a green check suite. An open PR never settles,
// so the daemon stream stays open — used by the two-client sharing test to
// avoid the poller being torn down between subscribers.
func openPR() *monitor.PullRequest {
	suite := monitor.CheckSuite{Status: "COMPLETED", Conclusion: "SUCCESS", App: monitor.AppInfo{Name: "ci"}}
	return &monitor.PullRequest{
		State: "OPEN",
		Commits: monitor.CommitNodes{Nodes: []monitor.Commit{{Commit: monitor.CommitDetails{
			Oid: "aaaaaaa", CheckSuites: monitor.SuiteNodes{Nodes: []monitor.CheckSuite{suite}},
		}}}},
	}
}

func daemonTarget() backend.Target {
	return backend.Target{Kind: backend.KindPR, Owner: "o", Repo: "r", Number: 7, Host: "github.com"}
}

// shortSocket returns a socket path under a short directory: macOS caps Unix
// socket paths near 104 bytes, and t.TempDir() is already most of that.
func shortSocket(t *testing.T, prefix string) string {
	t.Helper()
	// /tmp explicitly, not os.MkdirTemp(""): on darwin TMPDIR is a long
	// /var/folders/... path and a Unix socket path is capped at 104 bytes, so
	// the bind answered EINVAL with no hint about length.
	dir, err := os.MkdirTemp(shortTmpDir(), prefix)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "d.sock")
}

// shortTmpDir is where short-lived sockets are created: a directory whose path
// is short enough to hold one on every platform.
func shortTmpDir() string {
	if dir := "/tmp"; dir != "" {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return dir
		}
	}
	return os.TempDir()
}

// unusedBuiltin is a built-in backend that fails if consulted, so a test
// expecting the daemon to serve cannot pass by silently falling back.
func unusedBuiltin(reg *backend.Registry) {
	reg.RegisterSource(gh.Name, nil, backend.SourceFunc(
		func(context.Context, backend.Target, backend.WatchOptions) (<-chan backend.Update, error) {
			return nil, errors.New("built-in backend was consulted")
		}))
}

// bindTestServer starts an in-process daemon (hub + accept loop) bound to
// socket. It is the test substitute for the real spawnDaemon re-exec.
func bindTestServer(t *testing.T, ctx context.Context, h *hub.Hub, socket string) *daemonServer {
	t.Helper()
	l, err := ipc.Listen(socket)
	require.NoError(t, err)
	return bindTestServerOn(t, ctx, h, l)
}

// bindTestServerOn is bindTestServer for an already-bound listener — the
// shape a handoff successor has after adopting its predecessor's socket.
func bindTestServerOn(t *testing.T, ctx context.Context, h *hub.Hub, l net.Listener) *daemonServer {
	return bindTestServerOnWithRoutes(t, ctx, h, l, nil)
}

// startFakeSubdaemon serves the remote protocol on sockPath as a sub-daemon
// binary would after the launcher points it at a private socket. It delegates
// to the shared muxtest helper.
func startFakeSubdaemon(t *testing.T, ctx context.Context, sockPath string, kinds []backend.Kind, src backend.Source) {
	t.Helper()
	muxtest.StartFakeBackend(t, ctx, sockPath, kinds, src)
}

// bindTestServerOnWithRoutes is bindTestServerOn for a daemon that also routes
// kinds to discovered sub-daemons (issue #88).
func bindTestServerOnWithRoutes(t *testing.T, ctx context.Context, h *hub.Hub, l net.Listener, routes *mux.Registry) *daemonServer {
	t.Helper()
	return bindTestServerConfigured(t, ctx, h, l, routes, nil)
}

// bindTestServerConfigured is bindTestServerOnWithRoutes with a hook that runs
// before the server starts accepting, so a test can shape what the daemon
// reports (socket activation, supervision) without racing a client that is
// already talking to it.
func bindTestServerConfigured(t *testing.T, ctx context.Context, h *hub.Hub, l net.Listener, routes *mux.Registry, configure func(*daemonServer)) *daemonServer {
	t.Helper()
	// A derived context is what makes a handoff complete: the successor's fd
	// pass triggers shutdown, which must close every client connection — the
	// signal watchers use to reconnect to the successor.
	serveCtx, cancel := context.WithCancelCause(ctx)
	var handedOff atomic.Bool
	srv := &daemonServer{
		hub:       h,
		listener:  l,
		routes:    routes,
		handedOff: &handedOff,
		shutdown:  func(reason string) { cancel(errors.New(reason)); _ = l.Close() },
		// The real daemon fills these in; the in-process test server does too,
		// so OpInfo and the client registry are exercised rather than stubbed.
		socket:  listenerPath(l),
		clients: newClientRegistry(),
		started: time.Now(),
		info:    daemonInfo{version: runningVersion()},
	}
	if configure != nil {
		configure(srv)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel(errors.New("test finished"))
		_ = l.Close()
		wg.Wait()
	})
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() { _ = c.Close() }()
				serveClient(serveCtx, srv, c)
			}(conn)
		}
	}()
	return srv
}

// listenerPath is the path a Unix listener is bound to, for tests that build a
// daemonServer by hand.
func listenerPath(l net.Listener) string {
	if ul, ok := l.(*net.UnixListener); ok {
		return ul.Addr().String()
	}
	return ""
}

// startTestDaemon wires a hub with a counting fake fetcher to a real Unix
// socket. prFn supplies each fetch's PR payload.
func startTestDaemon(t *testing.T, ctx context.Context, prFn func() *monitor.PullRequest) (socket string, fetches *int64) {
	t.Helper()
	var calls int64
	fetcher := func(_ context.Context, _ resolver.Identity, _ monitor.QueryTier) (any, error) {
		atomic.AddInt64(&calls, 1)
		return prFn(), nil
	}
	h := hub.New(fetcher, nil, time.Hour, nil)
	t.Cleanup(h.Stop)

	sock := shortSocket(t, "ghmon-*.d")
	bindTestServer(t, ctx, h, sock)
	return sock, &calls
}

// collectUntil streams updates until it sees want, returning every event type
// it saw. It fails the test rather than blocking forever.
func collectUntil(t *testing.T, ch <-chan backend.Update, want backend.EventType) []string {
	t.Helper()
	var got []string
	deadline := time.After(5 * time.Second)
	for {
		select {
		case u, open := <-ch:
			if !open {
				return got
			}
			got = append(got, string(u.Event.Type))
			if u.Event.Type == want {
				return got
			}
		case <-deadline:
			t.Fatalf("never saw %q; got %v", want, got)
			return got
		}
	}
}

// TestDaemon_TwoClientsShareOneFetch is the end-to-end acceptance test for
// issue #34: two `gh monitor` client processes connecting to the daemon must
// both receive the first-poll update while the daemon makes exactly one fetch
// — proving the shared poller works across a real Unix socket.
//
// It uses an OPEN PR so neither stream ends early: a closed PR would let the
// first client finish and tear down the poller before the second subscribes.
func TestDaemon_TwoClientsShareOneFetch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sock, fetches := startTestDaemon(t, ctx, openPR)
	t.Setenv("GH_MONITOR_SOCK", sock)

	reg := backend.NewRegistry()
	unusedBuiltin(reg)
	_, err := attachDaemon(ctx, reg, daemonTarget(), time.Minute)
	require.NoError(t, err)

	source, name, err := reg.SourceFor(daemonTarget())
	require.NoError(t, err)
	require.Equal(t, DaemonBackendName, name, "the daemon must serve a pull request when it is running")

	// Both clients must be subscribed at once: the poller stops when its last
	// consumer leaves, so tearing the first down before the second attaches
	// would legitimately cost a second fetch.
	cctx, ccancel := context.WithCancel(ctx)
	defer ccancel()

	channels := make([]<-chan backend.Update, 2)
	for i := range channels {
		ch, err := source.Watch(cctx, daemonTarget(), backend.WatchOptions{Interval: time.Minute})
		require.NoError(t, err)
		channels[i] = ch
	}
	for i, ch := range channels {
		assert.Contains(t, collectUntil(t, ch, backend.EventFirstPoll), "first-poll",
			"client %d saw first-poll", i)
	}

	assert.Equal(t, int64(1), atomic.LoadInt64(fetches),
		"two daemon clients must share a single fetch")
}

// TestDaemon_ClientRendersWithItsOwnTemplates is the point of replacing the old
// protocol: the daemon ships events, and the process the operator ran turns
// them into text with that operator's templates.
func TestDaemon_ClientRendersWithItsOwnTemplates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sock, _ := startTestDaemon(t, ctx, closedPR)
	t.Setenv("GH_MONITOR_SOCK", sock)

	reg := backend.NewRegistry()
	unusedBuiltin(reg)
	_, err := attachDaemon(ctx, reg, daemonTarget(), time.Minute)
	require.NoError(t, err)

	source, _, err := reg.SourceFor(daemonTarget())
	require.NoError(t, err)
	ch, err := source.Watch(ctx, daemonTarget(), backend.WatchOptions{Interval: time.Minute})
	require.NoError(t, err)

	custom := prefs.DefaultPreferences()
	custom.Templates["first-poll"] = "WATCHING {owner}/{repo}#{number}"

	var messages []string
	for u := range ch {
		messages = append(messages, monitor.Render(u, custom, time.Minute).Message)
	}

	assert.Contains(t, messages, "WATCHING o/r#7",
		"the client's own template must be what the operator sees")
}

// TestDaemon_NotUsedWhenSocketAbsent verifies that with no daemon listening and
// autostart off, attaching is a hard error — watch mode requires the shared
// poller (issue #76), so a missing daemon must never silently degrade to
// in-process polling.
func TestDaemon_NotUsedWhenSocketAbsent(t *testing.T) {
	t.Setenv("GH_MONITOR_AUTOSTART", "0")
	t.Setenv("GH_MONITOR_SOCK", shortSocket(t, "ghmon-absent-*.d")) // never bound

	reg := backend.NewRegistry()
	reg.RegisterSource(gh.Name, nil, backend.SourceFunc(
		func(context.Context, backend.Target, backend.WatchOptions) (<-chan backend.Update, error) {
			return nil, nil
		}))
	_, err := attachDaemon(context.Background(), reg, daemonTarget(), time.Minute)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gh monitor daemon",
		"the error must name the fix")
}

// TestDaemon_ServesEveryTargetKind verifies the shared poller multiplexes all
// target kinds (issue #76): a daemon that is running is registered for an
// issue, a ref, and a run just as it is for a pull request.
func TestDaemon_ServesEveryTargetKind(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sock, _ := startTestDaemon(t, ctx, openPR)
	t.Setenv("GH_MONITOR_SOCK", sock)

	reg := backend.NewRegistry()
	unusedBuiltin(reg)
	_, err := attachDaemon(ctx, reg, daemonTarget(), time.Minute)
	require.NoError(t, err)

	for _, kind := range []backend.Kind{backend.KindIssue, backend.KindRef, backend.KindCommit, backend.KindRun, backend.KindRepo} {
		target := backend.Target{Kind: kind, Owner: "o", Repo: "r", Number: 3, Ref: "main", SHA: "abc", RunID: 9}
		_, name, err := reg.SourceFor(target)
		require.NoError(t, err, kind)
		assert.Equal(t, DaemonBackendName, name, "the daemon must serve %s targets", kind)
	}
}

// TestAutoStart_SpawnsDaemonWhenAbsent verifies the autostart wiring: when no
// daemon is listening, attachDaemon spawns one via the injectable
// spawnDaemonFn and registers it.
func TestAutoStart_SpawnsDaemonWhenAbsent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	h := hub.New(func(_ context.Context, _ resolver.Identity, _ monitor.QueryTier) (any, error) {
		return closedPR(), nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)

	t.Setenv("GH_MONITOR_SOCK", shortSocket(t, "ghmon-autostart-*.d"))

	var spawned int64
	orig := spawnDaemonFn
	spawnDaemonFn = func(socket string, _ time.Duration, _ string) error {
		atomic.AddInt64(&spawned, 1)
		bindTestServer(t, ctx, h, socket)
		return nil
	}
	t.Cleanup(func() { spawnDaemonFn = orig })

	reg := backend.NewRegistry()
	unusedBuiltin(reg)
	_, err := attachDaemon(ctx, reg, daemonTarget(), time.Minute)
	require.NoError(t, err)

	assert.Equal(t, int64(1), atomic.LoadInt64(&spawned), "autostart spawned the daemon once")
	_, name, err := reg.SourceFor(daemonTarget())
	require.NoError(t, err)
	assert.Equal(t, DaemonBackendName, name)
}

// TestAutoStart_SkipsSpawnWhenDaemonRunning verifies autostart does not spawn a
// second daemon when one is already listening.
func TestAutoStart_SkipsSpawnWhenDaemonRunning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sock, _ := startTestDaemon(t, ctx, closedPR)
	t.Setenv("GH_MONITOR_SOCK", sock)

	var spawned int64
	orig := spawnDaemonFn
	spawnDaemonFn = func(string, time.Duration, string) error {
		atomic.AddInt64(&spawned, 1)
		return nil
	}
	t.Cleanup(func() { spawnDaemonFn = orig })

	reg := backend.NewRegistry()
	unusedBuiltin(reg)
	_, err := attachDaemon(ctx, reg, daemonTarget(), time.Minute)
	require.NoError(t, err)

	assert.Equal(t, int64(0), atomic.LoadInt64(&spawned), "must not spawn when a daemon is already running")
	_, name, err := reg.SourceFor(daemonTarget())
	require.NoError(t, err)
	assert.Equal(t, DaemonBackendName, name)
}

// TestAutoStart_DisabledByEnv verifies GH_MONITOR_AUTOSTART=0 suppresses
// spawning. Since #76 watch mode requires the shared poller, so attaching is
// a hard error naming the fix — never a silent fall back to in-process
// polling.
func TestAutoStart_DisabledByEnv(t *testing.T) {
	t.Setenv("GH_MONITOR_AUTOSTART", "0")
	t.Setenv("GH_MONITOR_SOCK", shortSocket(t, "ghmon-disabled-*.d")) // never bound

	var spawned int64
	orig := spawnDaemonFn
	spawnDaemonFn = func(string, time.Duration, string) error {
		atomic.AddInt64(&spawned, 1)
		return nil
	}
	t.Cleanup(func() { spawnDaemonFn = orig })

	reg := backend.NewRegistry()
	reg.RegisterSource(gh.Name, nil, backend.SourceFunc(
		func(context.Context, backend.Target, backend.WatchOptions) (<-chan backend.Update, error) {
			return nil, nil
		}))
	_, err := attachDaemon(context.Background(), reg, daemonTarget(), time.Minute)
	require.Error(t, err)

	assert.Equal(t, int64(0), atomic.LoadInt64(&spawned), "must not spawn when autostart is disabled")
	_, name, err := reg.SourceFor(daemonTarget())
	require.NoError(t, err)
	assert.Equal(t, gh.Name, name)
}

// startDaemonCommand runs `gh monitor daemon` in the background against sock
// and returns a stop function. The daemon registers its SIGTERM handler before
// it binds the socket, so once the socket answers, SIGTERM terminates the
// daemon — and only the daemon, the test process keeps running.
func startDaemonCommand(t *testing.T, sock string, interval string) (stop func(), done <-chan struct{}) {
	t.Helper()
	cmd := newDaemonCommand()
	cmd.SetArgs([]string{"--socket", sock, "--interval", interval})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_ = cmd.Execute()
	}()
	return func() {
		require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
		select {
		case <-doneCh:
		case <-time.After(30 * time.Second):
			// A daemon stop is a cycle, not an event: the accept loop closes, the
			// launcher gets up to five seconds to reap its children, and clients
			// drain. Ten seconds held on an idle machine and not on a loaded one.
			t.Fatal("daemon did not stop within 30s of SIGTERM")
		}
	}, doneCh
}

// probeDaemonHello connects to sock like a client would and returns the
// backend name and kinds the daemon advertises.
func probeDaemonHello(t *testing.T, sock string) (string, []backend.Kind) {
	t.Helper()
	ctx := context.Background()
	tr, err := remote.ParseEndpoint("unix:" + sock)
	require.NoError(t, err)
	deadline := time.Now().Add(8 * time.Second)
	for {
		p, err := remote.Connect(ctx, tr)
		if err == nil {
			return p.Name(), p.Kinds()
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon never advertised on %s: %v", sock, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// TestDaemon_SubdaemonConfig_OwnsSocketAndServes verifies the issue #88
// contract: with sub-daemons configured, gh-monitor itself binds the daemon
// socket and serves the full protocol on it — the sub-daemons get private
// sockets and gh-monitor routes to them. The old behaviour (v1.19.0–v1.22.0)
// conceded the public socket to the sub-daemons, which served only their own
// kinds and left every other target unservable.
func TestDaemon_SubdaemonConfig_OwnsSocketAndServes(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "daemons.conf")
	require.NoError(t, os.WriteFile(cfgPath, []byte("broker-subscriber /no/such/binary daemon\n"), 0o644))
	t.Setenv("GH_MONITOR_SUBDAEMONS", cfgPath)
	sock := shortSocket(t, "ghmon-owns-*.d")
	t.Setenv("GH_MONITOR_SOCK", sock)

	orig := subdaemonLauncherFn
	t.Cleanup(func() { subdaemonLauncherFn = orig })
	subdaemonLauncherFn = func(entries []subdaemon.Entry, out io.Writer, sockDir string) *subdaemon.Launcher {
		// Instant, no-real-process launcher: the entry's binary is missing, so
		// superviseOne logs once and returns without spawning anything.
		require.Equal(t, filepath.Dir(sock), sockDir,
			"sub-daemon private sockets live next to the daemon socket")
		return &subdaemon.Launcher{
			Entries:       entries,
			Out:           out,
			MinBackoff:    time.Millisecond,
			MaxBackoff:    time.Millisecond,
			MaxRapidFails: 1,
			Sleep:         func(time.Duration) {},
		}
	}

	stop, _ := startDaemonCommand(t, sock, "10")
	name, kinds := probeDaemonHello(t, sock)
	stop()

	assert.Equal(t, DaemonBackendName, name, "gh-monitor must own the socket and announce itself")
	assert.ElementsMatch(t, backend.AllKinds(), kinds,
		"gh-monitor must serve every kind even with sub-daemons configured")
}

// TestDaemon_SubdaemonConfig_ProjectFileOwnsSocket verifies the same contract
// when the sub-daemon config comes from a per-project .gh-monitor.conf.
func TestDaemon_SubdaemonConfig_ProjectFileOwnsSocket(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gh-monitor.conf"), []byte("broker-subscriber /no/such/binary daemon\n"), 0o644))
	t.Setenv("GH_MONITOR_SUBDAEMONS", "")
	t.Chdir(dir)
	sock := shortSocket(t, "ghmon-proj-*.d")
	t.Setenv("GH_MONITOR_SOCK", sock)

	orig := subdaemonLauncherFn
	t.Cleanup(func() { subdaemonLauncherFn = orig })
	subdaemonLauncherFn = func(entries []subdaemon.Entry, out io.Writer, sockDir string) *subdaemon.Launcher {
		return &subdaemon.Launcher{
			Entries:       entries,
			Out:           out,
			MinBackoff:    time.Millisecond,
			MaxBackoff:    time.Millisecond,
			MaxRapidFails: 1,
			Sleep:         func(time.Duration) {},
		}
	}

	stop, _ := startDaemonCommand(t, sock, "10")
	name, kinds := probeDaemonHello(t, sock)
	stop()

	assert.Equal(t, DaemonBackendName, name)
	assert.ElementsMatch(t, backend.AllKinds(), kinds)
}

// TestDaemon_RoutesSubdaemonKinds pins the end-to-end multiplexing contract
// (issue #88): a client watching a kind a live sub-daemon serves gets the
// sub-daemon's updates through the daemon socket, while the hub fetches the
// target only once, for the backlog (issue #119) — and gh-monitor still owns
// and advertises the socket.
func TestDaemon_RoutesSubdaemonKinds(t *testing.T) {
	serveCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sock := shortSocket(t, "ghmon-route-*.d")
	brokerSock := shortSocket(t, "ghmon-route-broker-*.d")

	// The fake sub-daemon: a pr-only backend/remote server on its private
	// socket that sends a first-poll update and holds the watch open. A
	// stream that ended at once would move the watch to the hub (issue #114).
	sub := &holdingSubdaemonSource{resumeIDs: make(chan string, 1)}
	startFakeSubdaemon(t, serveCtx, brokerSock, []backend.Kind{backend.KindPR}, sub)

	// The hub under the daemon's routing layer counts its fetches: the
	// backlog read is the only one a pr watch may cost.
	var hubFetches atomic.Int64
	h := hub.New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		hubFetches.Add(1)
		return openPR(), nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)

	reg := mux.NewRegistry(io.Discard)
	tr, err := remote.ParseEndpoint("unix:" + brokerSock)
	require.NoError(t, err)
	reg.Track("broker", tr)
	reg.Probe(serveCtx)
	require.NotNil(t, reg.Provider(backend.KindPR), "fake sub-daemon must be discovered before serving")

	l, err := ipc.Listen(sock)
	require.NoError(t, err)
	bindTestServerOnWithRoutes(t, serveCtx, h, l, reg)
	t.Setenv("GH_MONITOR_SOCK", sock)

	clientReg := backend.NewRegistry()
	unusedBuiltin(clientReg)
	ctx, cancelClient := context.WithTimeout(serveCtx, 15*time.Second)
	t.Cleanup(cancelClient)
	_, err = attachDaemon(ctx, clientReg, daemonTarget(), time.Minute)
	require.NoError(t, err)

	src, name, err := clientReg.SourceFor(daemonTarget())
	require.NoError(t, err)
	assert.Equal(t, DaemonBackendName, name)

	ch, err := src.Watch(ctx, daemonTarget(), backend.WatchOptions{})
	require.NoError(t, err)
	select {
	case got := <-ch:
		if got.Event.Type != backend.EventFirstPoll {
			t.Fatalf("got %q, want the backlog's first-poll", got.Event.Type)
		}
	case <-ctx.Done():
		t.Fatal("the first poll never reached the client through the daemon socket")
	}
	select {
	case <-sub.resumeIDs:
	case <-ctx.Done():
		t.Fatal("the sub-daemon never received the watch")
	}
	assert.Equal(t, int64(1), sub.watches.Load(), "the sub-daemon serves the watch after the backlog")
	assert.Equal(t, int64(1), hubFetches.Load(), "the hub fetches a kind the sub-daemon serves only for the backlog")
}

// TestDaemon_NoConfigFallsBackToPolling verifies that with no sub-daemon config
// file, the daemon's sub-daemon loader is a no-op and the polling path is
// unchanged. This is a guard against a regression that reads the config even
// when the file is absent and accidentally enters sub-daemon mode.
func TestDaemon_NoConfigFallsBackToPolling(t *testing.T) {
	// Point the config path at a path that does not exist.
	t.Setenv("GH_MONITOR_SUBDAEMONS", filepath.Join(t.TempDir(), "absent.conf"))

	loaded, ok, err := subdaemon.Load(subdaemon.DefaultConfigPath())
	require.NoError(t, err)
	assert.False(t, ok, "absent config must read as not-configured, not an error")
	assert.Empty(t, loaded)
}

// changedOpenPR is openPR plus one new general comment — the delta an
// upgraded daemon's first fetch surfaces to a watcher that already saw the
// plain open PR.
func changedOpenPR() *monitor.PullRequest {
	pr := openPR()
	pr.Comments = monitor.CommentNodes{Nodes: []monitor.Comment{{
		ID:   "c1",
		Body: "a brand new comment",
	}}}
	pr.Comments.Nodes[0].Author.Login = "reviewer"
	return pr
}

// TestDaemon_UpgradeHandoff is the acceptance test for issue #73: while a
// watcher is connected, an upgraded daemon starts on the same socket, adopts
// the running daemon's state and listening socket, and the old daemon exits —
// and the watcher rides across, seeing the break notice, the reconnect, and
// then only what changed. No replay, no restart, no gap on the socket path.
func TestDaemon_UpgradeHandoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sock, _ := startTestDaemon(t, ctx, openPR) // the "old" daemon

	// A watcher connects to the old daemon and sees its first poll.
	tr, err := remote.ParseEndpoint("unix:" + sock)
	require.NoError(t, err)
	provider, err := remote.Connect(ctx, tr)
	require.NoError(t, err)
	opts := backend.WatchOptions{Interval: time.Hour, ResumeID: "watcher-1"}
	ch, err := provider.Watch(ctx, daemonTarget(), opts)
	require.NoError(t, err)
	first := collectUntil(t, ch, backend.EventFirstPoll)
	require.Contains(t, first, "first-poll")

	// An upgraded daemon starts on the same socket and performs the handoff.
	// This is what runDaemon does on finding the socket held by a live
	// predecessor; doing it directly keeps the test on the seam.
	l2, state, err := listenOrAdopt(ctx, sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l2.Close() })
	require.NotNil(t, state, "the successor must adopt handoff state")
	require.Len(t, state.Pollers, 1, "the watched PR must travel")
	require.Len(t, state.Resumes, 1, "the connected watcher's baseline must travel")

	h2 := hub.New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return changedOpenPR(), nil
	}, nil, 20*time.Millisecond, nil)
	t.Cleanup(h2.Stop)
	require.NoError(t, h2.RestoreState(*state))
	bindTestServerOn(t, ctx, h2, l2)

	// The watcher must ride across: a loud break, a reconnect, and then only
	// the delta — never a replay of the state it was already shown.
	var sawDegraded, sawReconnect, sawReplay, sawDelta bool
	var breakNotice backend.Update
	// Generous, because this is a daemon cycle: a socket handoff, a client
	// noticing the break, and three reconnect attempts with backoff. Ten seconds
	// is enough on an idle machine and not on a loaded one — which is where it
	// was found, at exactly 10.00s.
	deadline := time.After(30 * time.Second)
	for done := false; !done; {
		select {
		case u, open := <-ch:
			if !open {
				done = true
				break
			}
			switch {
			case u.Event.Type == backend.EventDegraded && u.Event.Notice != "":
				sawReconnect = true
			case u.Event.Type == backend.EventDegraded:
				sawDegraded = true
				if breakNotice.Event.Connection == "" {
					breakNotice = u
				}
			case u.Event.Type == backend.EventFirstPoll:
				sawReplay = true
			case u.Event.Type == backend.EventNewGeneralComments:
				sawDelta = true
				done = true
			}
		case <-deadline:
			// Name the stage that was reached, so "slow" and "never" do not look
			// the same: without this the message was identical for a watcher that
			// never noticed the break and one that reconnected but saw no delta.
			t.Fatalf("handoff did not complete within 30s — reached: break-loud=%v reconnected=%v delta=%v replay=%v; "+
				"the daemon last reported %d client(s)",
				sawDegraded, sawReconnect, sawDelta, sawReplay, len(lastClients(sock)))
		}
	}
	assert.True(t, sawDegraded, "the break must be loud, never silent")
	// A handoff is a planned close, and the watcher must be able to say so: a
	// notice that calls it a broken connection is the undiagnosable case this
	// test exists for (issue #246).
	assert.Equal(t, backend.ConnectionLost, breakNotice.Event.Connection)
	assert.Equal(t, backend.ConnectionClosed, breakNotice.Event.ConnectionCause,
		"a handoff closes the stream on purpose, so it is not a break")
	assert.Contains(t, breakNotice.Event.DegradedMessage, handoffStopped,
		"the notice must carry the daemon's reason for closing the stream")
	assert.True(t, sawReconnect, "the watcher must announce it reconnected")
	assert.True(t, sawDelta, "the watcher must receive the change the new daemon fetched")
	assert.False(t, sawReplay, "the watcher must not see a second first poll")
}

// lastClients reports what the daemon on sock says it is serving, for failure
// messages that must distinguish a stalled handoff from an absent one.
func lastClients(sock string) []handoff.ClientInfo {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	info, err := handoff.Info(ctx, sock)
	if err != nil {
		return nil
	}
	return info.Clients
}

// TestDaemon_ReexecsFromRuntimeCopy verifies the daemon command relaunches
// itself from a runtime copy of the binary before doing anything else
// (issue #73): an upgrade must be able to rewrite the installed file in place,
// which requires the resident image to map some other inode.
func TestDaemon_ReexecsFromRuntimeCopy(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "daemons.conf")
	require.NoError(t, os.WriteFile(cfgPath, []byte("broker-subscriber /no/such/binary daemon\n"), 0o644))
	t.Setenv("GH_MONITOR_SUBDAEMONS", cfgPath)
	sock := shortSocket(t, "ghmon-reexec-*.d")

	var calls int
	orig := maybeReexecFn
	t.Cleanup(func() { maybeReexecFn = orig })
	maybeReexecFn = func() error { calls++; return nil }

	// The relaunch happens in RunE's preamble, before the socket comes up — so
	// once the socket answers, exactly one attempt has been made.
	stop, _ := startDaemonCommand(t, sock, "10")
	probeDaemonHello(t, sock)
	stop()
	assert.Equal(t, 1, calls, "daemon must attempt the relaunch from a runtime copy exactly once")
}

// TestDaemon_ReexecFailureIsNotFatal verifies a failed relaunch only logs and
// the daemon still starts (in place) rather than refusing to run.
func TestDaemon_ReexecFailureIsNotFatal(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "daemons.conf")
	require.NoError(t, os.WriteFile(cfgPath, []byte("broker-subscriber /no/such/binary daemon\n"), 0o644))
	t.Setenv("GH_MONITOR_SUBDAEMONS", cfgPath)
	sock := shortSocket(t, "ghmon-reexfail-*.d")

	orig := maybeReexecFn
	t.Cleanup(func() { maybeReexecFn = orig })
	maybeReexecFn = func() error { return errors.New("boom") }

	stop, _ := startDaemonCommand(t, sock, "10")
	name, _ := probeDaemonHello(t, sock) // serving in place despite the failed relaunch
	stop()
	assert.Equal(t, DaemonBackendName, name)
}

// TestMonitor_ReexecSkippedForOnce verifies a one-shot read never relaunches:
// it exits immediately, so it never keeps the installed image mapped.
func TestMonitor_ReexecSkippedForOnce(t *testing.T) {
	var calls int
	orig := maybeReexecFn
	t.Cleanup(func() { maybeReexecFn = orig })
	maybeReexecFn = func() error { calls++; return nil }

	root := newRootCommand()
	root.SetArgs([]string{"--once", "-R", "owner/repo", "1"})
	// The run itself may fail on network/credentials; only the hook matters.
	_ = root.Execute()
	assert.Equal(t, 0, calls, "--once must not relaunch from a runtime copy")
}

// TestDaemon_NeverShutsDownOnIdle is the explicit guarantee issue #69 asks
// for: once started, the daemon has no idle timeout — it keeps serving with
// zero attached clients, so a fleet of short-lived watchers never has to
// re-bootstrap it. The test leaves the daemon completely idle for a window,
// then attaches a client as if it were a brand-new watcher and expects to be
// served immediately.
func TestDaemon_NeverShutsDownOnIdle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sock, fetches := startTestDaemon(t, ctx, openPR)
	t.Setenv("GH_MONITOR_SOCK", sock)

	// Idle window: no client attaches. If the daemon had an idle timeout —
	// even one much longer than this wait — the design would be broken; the
	// point is that nothing in the accept loop or hub teardown references
	// connected-client count.
	time.Sleep(150 * time.Millisecond)
	assert.Equal(t, int64(0), atomic.LoadInt64(fetches), "an idle daemon must not poll GitHub")

	reg := backend.NewRegistry()
	unusedBuiltin(reg)
	_, err := attachDaemon(ctx, reg, daemonTarget(), time.Minute)
	require.NoError(t, err)

	source, name, err := reg.SourceFor(daemonTarget())
	require.NoError(t, err)
	require.Equal(t, DaemonBackendName, name, "the daemon must still be listening after idling")

	ch, err := source.Watch(ctx, daemonTarget(), backend.WatchOptions{Interval: time.Minute})
	require.NoError(t, err)
	assert.Contains(t, collectUntil(t, ch, backend.EventFirstPoll), "first-poll",
		"a client attaching after an idle window must be served immediately")
}

// TestDaemon_ActivatedSocketIsUsedAndKept is the socket-activation contract:
// the daemon serves the descriptor the service manager passed, at the path the
// service manager chose, and never unlinks that path — the unit is still
// listening on it.
func TestDaemon_ActivatedSocketIsUsedAndKept(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	dir, err := os.MkdirTemp(shortTmpDir(), "ghm-activated-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "activated.sock")
	l, err := net.Listen("unix", path)
	require.NoError(t, err)
	ul, ok := l.(*net.UnixListener)
	require.True(t, ok)
	ul.SetUnlinkOnClose(false)

	f, err := ul.File() // what systemd passes: an inherited descriptor
	require.NoError(t, err)
	require.NoError(t, l.Close())

	before := os.Getenv(activation.FDsEnv)
	t.Cleanup(func() { _ = os.Setenv(activation.FDsEnv, before) })

	d := &daemonRuntime{socket: filepath.Join(dir, "default.sock")}
	// The test cannot claim fd 3 in a running test binary, so the descriptor
	// is injected and the environment only has to make Listeners run.
	origFile := activationProcessFile
	activationProcessFile = func(uintptr, string) *os.File { return f }
	t.Cleanup(func() { activationProcessFile = origFile })
	t.Setenv(activation.FDsEnv, "1")
	t.Setenv(activation.PIDEnv, "")

	root := newRootCommand()
	require.NoError(t, d.adoptActivated(ctx, root))
	require.NotNil(t, d.activated, "an activated listener must be adopted")
	assert.True(t, d.socketActivated)
	assert.Equal(t, path, d.socket, "the path must come from the listener, not the flag")

	// The owner record is the witness a later start has when its probe cannot
	// complete, and it has to name this daemon: without it a start whose probe
	// timed out on a loaded machine reads the refusal as a crashed daemon and
	// binds the path the activated socket is serving (issue #250).
	raw, err := os.ReadFile(ipc.OwnerPath(path))
	require.NoError(t, err, "an activated daemon must record itself as the socket's owner")
	assert.Equal(t, strconv.Itoa(os.Getpid()), strings.TrimSpace(string(raw)))
}

// TestAutostart_RespectsOptOut is the policy a review found could be bypassed:
// the client's revive hook called autostartDaemon directly, so a crash of the
// daemon let a client spawn a replacement even with auto-start forbidden. The
// check lives in autostartDaemon now, so every caller inherits it.
func TestAutostart_RespectsOptOut(t *testing.T) {
	t.Setenv("GH_MONITOR_AUTOSTART", "0")

	origSpawn := spawnDaemonFn
	t.Cleanup(func() { spawnDaemonFn = origSpawn })
	spawned := 0
	spawnDaemonFn = func(string, time.Duration, string) error { spawned++; return nil }

	_, err := autostartDaemon(context.Background(), shortSocket(t, "ghmon-noauto-*.d"), time.Minute)
	require.Error(t, err, "auto-start is forbidden by the environment")
	assert.Contains(t, err.Error(), "GH_MONITOR_AUTOSTART")
	assert.Zero(t, spawned, "nothing may be spawned when auto-start is off")
}

// A daemon may announce itself to a service manager only when one listens and
// the daemon sits in that manager's service cgroup. A daemon an operator
// started from a shell (`gh monitor reload` spawns one) can inherit
// $NOTIFY_SOCKET and still not belong to the unit; naming it would take the
// unit away from the daemon the manager supervises (issue #193).
func TestDaemonSupervised(t *testing.T) {
	cases := []struct {
		name       string
		notify     string
		inCgroup   bool
		supervised bool
	}{
		{"no manager", "", true, false},
		{"manager, inside the service cgroup", "/run/notify", true, true},
		{"manager's variable inherited by a shell-started daemon", "/run/notify", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NOTIFY_SOCKET", tc.notify)
			prev := sdSupervisedFn
			sdSupervisedFn = func() bool { return tc.inCgroup }
			t.Cleanup(func() { sdSupervisedFn = prev })
			assert.Equal(t, tc.supervised, daemonSupervised())
		})
	}
}

// Sub-daemons are launched without the notification socket, so none can report
// readiness or a main pid for the unit.
func TestSubdaemonChildEnvDropsNotifySocket(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "/run/notify")
	l := subdaemonLauncherFn(nil, io.Discard, t.TempDir())
	env := l.ChildEnv(subdaemon.Entry{Name: "broker-subscriber"})
	for _, kv := range env {
		assert.False(t, strings.HasPrefix(kv, "NOTIFY_SOCKET="), "child inherited %q", kv)
	}
}

// TestDaemon_ShutdownClosesAConnectionThatNeverAsked pins the other side of
// the closing frame (issue #246): a client that connects and sends nothing is
// blocked in a read Serve cannot interrupt, so the daemon has to close the
// connection itself when it stops. Without it, shutting down would wait on a
// connection that will never speak.
func TestDaemon_ShutdownClosesAConnectionThatNeverAsked(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	h := hub.New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return openPR(), nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)

	srv := bindTestServer(t, ctx, h, shortSocket(t, "ghmon-silent-*.d"))

	// A liveness probe that connected and stopped, or a client that died
	// between its connect and its request.
	conn, err := net.Dial("unix", listenerPath(srv.listener))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	// The server greets every connection, then waits for a request that this
	// one will never send.
	br := bufio.NewReader(conn)
	_, err = br.ReadString('\n')
	require.NoError(t, err, "the server greets a connection before it waits for a request")
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	srv.shutdown("handing the socket to its successor")

	_, rerr := br.ReadString('\n')
	assert.ErrorIs(t, rerr, io.EOF,
		"a connection that never sent a request must be closed when the daemon stops")
}
