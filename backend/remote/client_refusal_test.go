package remote

import (
	"bufio"
	"context"
	"encoding/json"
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

// refusingWatchServer answers the first watch request with an error frame —
// the server accepted the connection and then refused the watch, the shape of
// a backend whose upstream cannot be read right now — and every later one
// with one update and a clean end-of-stream.
type refusingWatchServer struct {
	ln       net.Listener
	accepted int32
}

func startRefusingWatchServer(t *testing.T) *refusingWatchServer {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ghm-refuse-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	s := &refusingWatchServer{ln: ln}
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

func (s *refusingWatchServer) serve(conn net.Conn) {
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
		return // a probe: Connect dials, reads the hello, and hangs up
	}
	if atomic.AddInt32(&s.accepted, 1) == 1 {
		_ = writeJSON(conn, Frame{Error: "upstream unavailable"})
		return
	}
	update := backend.Update{Target: prTarget(), Event: backend.Event{Type: "update-recovered"}}
	_ = writeJSON(conn, Frame{Update: &update})
	_ = writeJSON(conn, Frame{Done: true})
}

// TestWatchRetriesAfterAServerErrorAndSaysResumedOnlyWithDelivery pins both
// halves of the refusal contract: a resumable server that refuses the watch
// does not end it — the watcher keeps retrying with backoff — and it does not
// claim the watch is back until delivery actually resumes, so a monitor can
// never read as live while it is not.
func TestWatchRetriesAfterAServerErrorAndSaysResumedOnlyWithDelivery(t *testing.T) {
	srv := startRefusingWatchServer(t)
	tr, err := ParseEndpoint("unix:" + srv.ln.Addr().String())
	require.NoError(t, err)
	p, err := Connect(context.Background(), tr)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := p.Watch(ctx, prTarget(), backend.WatchOptions{ResumeID: "w-427"})
	require.NoError(t, err)

	var got []backend.Update
	deadline := time.After(5 * time.Second)
	for len(got) < 3 {
		select {
		case u, ok := <-ch:
			if !ok {
				t.Fatalf("the watch ended after the refusal; got %d update(s): %v", len(got), summaries(got))
			}
			got = append(got, u)
		case <-deadline:
			t.Fatalf("timed out waiting for the resumed delivery; got %v", summaries(got))
		}
	}

	assert.Equal(t, backend.EventDegraded, got[0].Event.Type, "the refusal must be reported")
	assert.Equal(t, backend.ConnectionLost, got[0].Event.Connection,
		"the refusal is a lost stream the watcher is retrying, not a final end")
	assert.Contains(t, got[0].Event.DegradedMessage, "upstream unavailable")

	assert.Equal(t, backend.EventDegraded, got[1].Event.Type, "the restored notice must come before the update")
	assert.Equal(t, backend.ConnectionRestored, got[1].Event.Connection)
	assert.Contains(t, got[1].Event.Notice, "resuming the watch")

	assert.Equal(t, backend.EventType("update-recovered"), got[2].Event.Type,
		"delivery must resume after the refusal")
}

func summaries(us []backend.Update) []string {
	out := make([]string, len(us))
	for i, u := range us {
		switch {
		case u.Event.Notice != "":
			out[i] = "notice:" + u.Event.Notice
		case u.Event.DegradedMessage != "":
			out[i] = "degraded:" + u.Event.DegradedMessage
		default:
			out[i] = string(u.Event.Type)
		}
	}
	return out
}
