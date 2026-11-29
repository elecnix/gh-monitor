package remote

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawWatchServer is a hand-rolled server for stream-break tests: it speaks
// the hello/watch framing directly, so a test can drop a connection mid-watch
// the way a daemon restart does.
type rawWatchServer struct {
	ln        net.Listener
	requests  chan Request
	accepted  int32
	resumable bool
}

func startRawWatchServer(t *testing.T, resumable bool) *rawWatchServer {
	t.Helper()
	// A short directory, not t.TempDir(): darwin's TMPDIR is a long
	// /var/folders/... path and a Unix socket path is capped at 104 bytes there,
	// so the bind fails with EINVAL rather than anything about length.
	dir, err := os.MkdirTemp("/tmp", "ghm-remote-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	s := &rawWatchServer{ln: ln, requests: make(chan Request, 4), resumable: resumable}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

// serve answers the first connection with one update and an abrupt close —
// the shape of a daemon dying mid-watch — and every later connection with a
// second update and a clean end-of-stream.
func (s *rawWatchServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	hello := Hello{
		Protocol:     Protocol,
		Name:         "daemon",
		Capabilities: []backend.Capability{backend.CapSource},
		Kinds:        []backend.Kind{backend.KindPR},
		Resumable:    s.resumable,
	}
	if err := writeJSON(conn, hello); err != nil {
		return
	}
	var req Request
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&req); err != nil {
		return // a probe: Connect dials, reads the hello, and hangs up
	}
	n := atomic.AddInt32(&s.accepted, 1)
	s.requests <- req

	typ := "update-two"
	if n == 1 {
		typ = "update-one"
	}
	update := backend.Update{Target: prTarget(), Event: backend.Event{Type: backend.EventType(typ)}}
	if err := writeJSON(conn, Frame{Update: &update}); err != nil {
		return
	}
	if n == 1 {
		return // abrupt close: no end-of-stream, the transport just dies
	}
	_ = writeJSON(conn, Frame{Done: true})
}

// collectTypes drains ch, labelling degraded frames by their message so the
// test can tell the break notice from the reconnect notice.
func collectTypes(t *testing.T, ch <-chan backend.Update) []string {
	t.Helper()
	var out []string
	deadline := time.After(5 * time.Second)
	for {
		select {
		case u, ok := <-ch:
			if !ok {
				return out
			}
			switch {
			case u.Event.Type == backend.EventDegraded && u.Event.Notice != "":
				out = append(out, "notice:"+u.Event.Notice)
			case u.Event.Type == backend.EventDegraded:
				out = append(out, "degraded:"+u.Event.DegradedMessage)
			default:
				out = append(out, string(u.Event.Type))
			}
		case <-deadline:
			t.Fatalf("timed out collecting events, got %v", out)
		}
	}
}

// TestWatchReconnectsAcrossABrokenStream is the watcher's side of the upgrade
// handoff (issue #73): a resumable backend's stream breaks, the watcher says
// so loudly once, re-establishes the stream with the same ResumeID, and keeps
// delivering — instead of ending the watch.
func TestWatchReconnectsAcrossABrokenStream(t *testing.T) {
	srv := startRawWatchServer(t, true)
	tr, err := ParseEndpoint("unix:" + srv.ln.Addr().String())
	require.NoError(t, err)
	p, err := Connect(context.Background(), tr)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := p.Watch(ctx, prTarget(), backend.WatchOptions{ResumeID: "watcher-1"})
	require.NoError(t, err)

	got := collectTypes(t, ch)

	assert.Equal(t, []string{
		"update-one",
		"degraded:daemon: connection lost (stream ended without an end-of-stream frame); reconnecting",
		"notice:✅ reconnected to daemon; resuming the watch from where it left off",
		"update-two",
	}, got, "the watch must ride across the broken stream")

	// Both connections must carry the same ResumeID, so the server can find
	// the watcher's carried baseline.
	close(srv.requests)
	var seen []string
	for req := range srv.requests {
		seen = append(seen, req.Options.ResumeID)
	}
	assert.Equal(t, []string{"watcher-1", "watcher-1"}, seen,
		"both connections must carry the same ResumeID")
}

// TestWatchEndsWhenBackendIsNotResumable pins today's behaviour for backends
// that did not announce resumability: a broken stream degrades and ends the
// watch rather than retrying a backend that may simply be gone.
func TestWatchEndsWhenBackendIsNotResumable(t *testing.T) {
	srv := startRawWatchServer(t, false)
	tr, err := ParseEndpoint("unix:" + srv.ln.Addr().String())
	require.NoError(t, err)
	p, err := Connect(context.Background(), tr)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := p.Watch(ctx, prTarget(), backend.WatchOptions{})
	require.NoError(t, err)

	var updates []backend.Update
	deadline := time.After(5 * time.Second)
	for open := true; open; {
		select {
		case u, ok := <-ch:
			if !ok {
				open = false
				break
			}
			updates = append(updates, u)
		case <-deadline:
			t.Fatalf("timed out collecting events, got %v", updates)
		}
	}
	require.Len(t, updates, 2, "a non-resumable backend's broken stream ends the watch after degrading")
	assert.Equal(t, "update-one", string(updates[0].Event.Type))
	assert.Equal(t, "daemon: stream ended without an end-of-stream frame", updates[1].Event.DegradedMessage)
	// The notice must not claim a reconnect that cannot come (gh-monitor#246).
	assert.Equal(t, backend.ConnectionGone, updates[1].Event.Connection,
		"nothing reconnects after a non-resumable stream ends, so the loss is final")
}

// TestWatch_RevivesAServerThatIsNotComingBack is the client half of "a watcher
// never polls on its own and never sits silent": when reconnecting stops
// making progress, the watch asks for the server to be restarted, and says so.
// A watcher that only retried would be indistinguishable from a quiet target
// (issue #193).
func TestWatch_RevivesAServerThatIsNotComingBack(t *testing.T) {
	srv := startRawWatchServer(t, true)
	tr, err := ParseEndpoint("unix:" + srv.ln.Addr().String())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	p, err := Connect(ctx, tr)
	require.NoError(t, err)

	revived := make(chan struct{}, 4)
	p.SetRevive(func(context.Context) error {
		select {
		case revived <- struct{}{}:
		default:
		}
		return nil
	})

	// The server accepts one connection, streams, then drops it. Every later
	// attempt is refused by closing the listener, so reconnecting cannot make
	// progress.
	ch, err := p.Watch(ctx, backend.Target{Kind: backend.KindPR, Owner: "o", Repo: "r", Number: 7, Host: "github.com"},
		backend.WatchOptions{Interval: time.Hour, ResumeID: "r1"})
	require.NoError(t, err)
	_ = srv.ln.Close()

	select {
	case <-revived:
	case <-time.After(10 * time.Second):
		t.Fatal("a watch that cannot reconnect must ask for the server to be restarted")
	}
	// Drain so the goroutine is not left blocked on the channel.
	cancel()
	for range ch { //nolint:revive // drain until closed
	}
}

// TestShouldRevive covers the restart cadence: the first attempt comes after
// reviveAfterAttempts failed reconnects, and it repeats, because a restart
// that succeeds is not proof the server stayed up. Firing once per streak left
// a watcher reconnecting to a socket nobody held for the rest of the watch —
// the outcome revive exists to prevent.
func TestShouldRevive(t *testing.T) {
	for _, tc := range []struct {
		attempts int
		want     bool
	}{
		{1, false}, {4, false},
		{5, true}, // first attempt of a streak
		{6, false}, {14, false},
		{15, true}, // a second attempt, ten failures later
		{25, true},
		{26, false},
	} {
		assert.Equal(t, tc.want, shouldRevive(tc.attempts), "attempt %d", tc.attempts)
	}
}

// closingWatchServer answers the first watch connection with a closing frame
// that names a reason, the way a daemon that is handing its socket to a
// successor does, and every later one with one update and a clean end.
type closingWatchServer struct {
	ln       net.Listener
	reason   string
	accepted int32
}

func startClosingWatchServer(t *testing.T, reason string) *closingWatchServer {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ghm-closing-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	s := &closingWatchServer{ln: ln, reason: reason}
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *closingWatchServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	hello := Hello{
		Protocol:     Protocol,
		Name:         "daemon",
		Capabilities: []backend.Capability{backend.CapSource},
		Kinds:        []backend.Kind{backend.KindPR},
		Resumable:    true,
	}
	if err := writeJSON(conn, hello); err != nil {
		return
	}
	var req Request
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&req); err != nil {
		return // a probe
	}
	n := atomic.AddInt32(&s.accepted, 1)
	if n == 1 {
		// The probe closes before sending a request, so the first connection
		// that asks for a watch is the watch itself.
		_ = writeJSON(conn, Frame{Closing: s.reason})
		return
	}
	// The reconnected watch stays open, as a resumed watch does: the test
	// cancels it at the end.
	_, _ = io.Copy(io.Discard, conn)
}

// TestWatch_SaysTheServerClosedTheStreamNotThatItBroke is the client half of
// the closing frame (issue #246): a daemon hands its socket to a successor by
// stopping, and the watch says the daemon closed the stream and why, instead
// of reporting a connection lost without an end-of-stream frame — which reads
// as a crash to whoever has to diagnose it.
func TestWatch_SaysTheServerClosedTheStreamNotThatItBroke(t *testing.T) {
	srv := startClosingWatchServer(t, "handing the socket to its successor")
	tr, err := ParseEndpoint("unix:" + srv.ln.Addr().String())
	require.NoError(t, err)
	p, err := Connect(context.Background(), tr)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := p.Watch(ctx, prTarget(), backend.WatchOptions{ResumeID: "watcher-1"})
	require.NoError(t, err)

	var lost backend.Update
	deadline := time.After(5 * time.Second)
	for lost.Event.Connection != backend.ConnectionLost {
		select {
		case u, ok := <-ch:
			require.True(t, ok, "the watch must not end on a stream the server closed on purpose")
			if u.Event.Connection == backend.ConnectionLost {
				lost = u
			}
		case <-deadline:
			t.Fatal("a closed stream must raise the connection-lost notice the reader sees")
		}
	}

	assert.Equal(t, backend.ConnectionClosed, lost.Event.ConnectionCause,
		"the server said why it closed the stream, so the client must not call it broken")
	assert.Contains(t, lost.Event.DegradedMessage, "handing the socket to its successor",
		"the notice must carry the server's reason")
	assert.Contains(t, lost.Event.DegradedMessage, "daemon closed the stream",
		"the notice must say the server closed it, not that it broke")
	assert.NotEmpty(t, lost.Event.ConnectionSince, "the notice must say when the stream was lost")

	cancel()
	for range ch { //nolint:revive // drain until closed
	}
}

// TestWatch_ReportsABrokenStreamAsBroken pins the other half: a stream that
// ends without a word keeps the broken cause, so the two outcomes stay
// distinguishable.
func TestWatch_ReportsABrokenStreamAsBroken(t *testing.T) {
	srv := startRawWatchServer(t, true)
	tr, err := ParseEndpoint("unix:" + srv.ln.Addr().String())
	require.NoError(t, err)
	p, err := Connect(context.Background(), tr)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := p.Watch(ctx, prTarget(), backend.WatchOptions{ResumeID: "watcher-1"})
	require.NoError(t, err)

	var lost, restored backend.Update
	deadline := time.After(5 * time.Second)
	for restored.Event.Connection != backend.ConnectionRestored {
		select {
		case u, ok := <-ch:
			require.True(t, ok)
			switch u.Event.Connection {
			case backend.ConnectionLost:
				lost = u
			case backend.ConnectionRestored:
				restored = u
			}
		case <-deadline:
			t.Fatal("the watch must reconnect across a broken stream")
		}
	}

	assert.Equal(t, backend.ConnectionBroken, lost.Event.ConnectionCause)
	assert.Equal(t, backend.ConnectionRestored, restored.Event.Connection,
		"the reconnect notice must say the stream is back")
	assert.Equal(t, lost.Event.ConnectionSince, restored.Event.ConnectionSince,
		"the restored notice must state the same gap the lost notice opened")
}
