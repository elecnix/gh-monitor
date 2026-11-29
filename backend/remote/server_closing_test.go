package remote

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sourceFunc is a Source that serves a channel the test controls.
type sourceFunc func(ctx context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, error)

func (f sourceFunc) Watch(ctx context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, error) {
	return f(ctx, t, opts)
}

// socketPair returns two connected Unix stream sockets.
func socketPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ghm-close-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "p.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	type result struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan result, 1)
	go func() {
		c, aerr := ln.Accept()
		accepted <- result{c, aerr}
	}()
	cli, err := net.Dial("unix", path)
	require.NoError(t, err)
	res := <-accepted
	require.NoError(t, res.err)
	return res.conn, cli
}

// serveOnce runs Serve on one end of a socketpair and returns the client end.
func serveOnce(t *testing.T, ctx context.Context, cfg ServerConfig) net.Conn {
	t.Helper()
	srv, cli := socketPair(t)
	go func() {
		_ = Serve(ctx, srv, cfg)
		_ = srv.Close()
	}()
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

// readHelloAndWatch reads the hello and sends a watch request.
func readHelloAndWatch(t *testing.T, conn net.Conn, br *bufio.Reader) {
	t.Helper()
	var hello Hello
	require.NoError(t, readJSON(br, &hello))
	require.NoError(t, writeJSON(conn, Request{Op: OpWatch, Target: prTarget()}))
}

// TestServe_WatchSaysWhyTheServerStopped: a daemon that stops while a watch
// is attached says so in a closing frame instead of dropping the connection
// without a word (issue #246). A client that sees a bare EOF cannot tell a
// planned stop from a crash, and the notice it raises calls the stream
// broken.
func TestServe_WatchSaysWhyTheServerStopped(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	updates := make(chan backend.Update)
	conn := serveOnce(t, ctx, ServerConfig{
		Name:  "daemon",
		Kinds: []backend.Kind{backend.KindPR},
		Source: sourceFunc(func(context.Context, backend.Target, backend.WatchOptions) (<-chan backend.Update, error) {
			return updates, nil
		}),
	})
	br := bufio.NewReader(conn)
	readHelloAndWatch(t, conn, br)

	cancel(errors.New("handing the socket to its successor"))

	var frame Frame
	require.NoError(t, readJSON(br, &frame), "the server must write a closing frame before it closes the connection")
	assert.Equal(t, "handing the socket to its successor", frame.Closing)
	assert.False(t, frame.Done, "a closing frame is not a clean end of stream")
}

// TestServe_WatchReportsWhyItEnded: the daemon can only log why a stream
// ended if the server tells it, so every ending carries a reason — the watch
// finishing, the client leaving, and the server stopping are three different
// facts (issue #246).
func TestServe_WatchReportsWhyItEnded(t *testing.T) {
	cases := []struct {
		name    string
		run     func(updates chan backend.Update, conn net.Conn, cancel context.CancelCauseFunc)
		reason  string
		closing string
	}{
		{
			name:   "the watch finished",
			run:    func(updates chan backend.Update, _ net.Conn, _ context.CancelCauseFunc) { close(updates) },
			reason: WatchEndFinished,
		},
		{
			name:   "the client went away",
			run:    func(_ chan backend.Update, conn net.Conn, _ context.CancelCauseFunc) { _ = conn.Close() },
			reason: WatchEndClientGone,
		},
		{
			name: "the server stopped",
			run: func(_ chan backend.Update, _ net.Conn, cancel context.CancelCauseFunc) {
				cancel(errors.New("stopping"))
			},
			reason:  WatchEndServerClosing,
			closing: "stopping",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)

			ch := make(chan backend.Update, 1)
			ends := make(chan WatchEnd, 1)
			conn := serveOnce(t, ctx, ServerConfig{
				Name:  "daemon",
				Kinds: []backend.Kind{backend.KindPR},
				Source: sourceFunc(func(context.Context, backend.Target, backend.WatchOptions) (<-chan backend.Update, error) {
					return ch, nil
				}),
				OnWatchEnd: func(end WatchEnd) { ends <- end },
			})
			br := bufio.NewReader(conn)
			readHelloAndWatch(t, conn, br)

			tc.run(ch, conn, cancel)

			select {
			case end := <-ends:
				assert.Equal(t, tc.reason, end.Reason)
				assert.Equal(t, prTarget(), end.Target)
				if tc.closing != "" {
					var frame Frame
					require.NoError(t, readJSON(br, &frame))
					assert.Equal(t, tc.closing, frame.Closing)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the server must report why the watch ended")
			}
		})
	}
}

// TestServe_WatchEndCarriesTheDuration: a record of a watch that ended says
// how long it was served, so a reader can tell a watch that broke after a
// second from one that broke after an hour.
func TestServe_WatchEndCarriesTheDuration(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	updates := make(chan backend.Update)
	ends := make(chan WatchEnd, 1)
	conn := serveOnce(t, ctx, ServerConfig{
		Name:  "daemon",
		Kinds: []backend.Kind{backend.KindPR},
		Source: sourceFunc(func(context.Context, backend.Target, backend.WatchOptions) (<-chan backend.Update, error) {
			return updates, nil
		}),
		OnWatchEnd: func(end WatchEnd) { ends <- end },
	})
	br := bufio.NewReader(conn)
	readHelloAndWatch(t, conn, br)

	time.Sleep(30 * time.Millisecond)
	close(updates)

	select {
	case end := <-ends:
		assert.GreaterOrEqual(t, end.Served, 30*time.Millisecond)
	case <-time.After(5 * time.Second):
		t.Fatal("the server must report why the watch ended")
	}
}

// brokenWriter is a server connection whose writes fail after allow writes,
// the shape of a client that vanished mid-stream when the server was already
// writing a frame it had.
type brokenWriter struct {
	net.Conn
	allow int
	wrote int
}

func (w *brokenWriter) Write(b []byte) (int, error) {
	if w.wrote >= w.allow {
		return 0, errors.New("write: broken pipe")
	}
	w.wrote++
	return w.Conn.Write(b)
}

// TestServe_WatchReportsAFailedWrite: a frame the server could not deliver is
// its own reason, because the client may still be attached and merely cut off
// by something between the two ends.
func TestServe_WatchReportsAFailedWrite(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	updates := make(chan backend.Update, 1)
	ends := make(chan WatchEnd, 1)
	srv, cli := socketPair(t)
	t.Cleanup(func() { _ = cli.Close() })
	w := &brokenWriter{Conn: srv, allow: 2} // the hello and the first update
	go func() {
		_ = Serve(ctx, w, ServerConfig{
			Name:  "daemon",
			Kinds: []backend.Kind{backend.KindPR},
			Source: sourceFunc(func(context.Context, backend.Target, backend.WatchOptions) (<-chan backend.Update, error) {
				return updates, nil
			}),
			OnWatchEnd: func(end WatchEnd) { ends <- end },
		})
		_ = srv.Close()
	}()
	br := bufio.NewReader(cli)
	readHelloAndWatch(t, cli, br)

	updates <- backend.Update{Target: prTarget(), Event: backend.Event{Type: backend.EventNewCommit}}
	updates <- backend.Update{Target: prTarget(), Event: backend.Event{Type: backend.EventNewCommit}}

	select {
	case end := <-ends:
		assert.Equal(t, WatchEndWriteFailed, end.Reason)
	case <-time.After(5 * time.Second):
		t.Fatal("a failed write must be reported as such")
	}
}
