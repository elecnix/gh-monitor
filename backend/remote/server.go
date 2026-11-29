package remote

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/elecnix/gh-monitor/backend"
)

// ServerConfig describes the backend being served. Leave Reader nil to serve
// notifications only — gh-monitor then keeps reads with its built-in backend,
// which is usually what a backend that is told about changes wants.
type ServerConfig struct {
	// Name identifies this backend to gh-monitor.
	Name string
	// Kinds are the target kinds served. Empty means every kind, which is a
	// strong claim: gh-monitor will route everything here.
	Kinds []backend.Kind
	// Source serves watch requests. Optional.
	Source backend.Source
	// Reader serves read requests. Optional.
	Reader backend.Reader
	// The mutation capabilities. Each is optional and independent: leave one
	// nil and gh-monitor keeps that verb with its built-in backend.
	Threads   backend.ThreadActor
	Review    backend.ReviewActor
	Comments  backend.CommentActor
	Draft     backend.DraftActor
	Reactions backend.ReactionActor
	// Coverage serves the coverage stream. Optional; declaring it is what
	// lets the daemon route by repository instead of by kind.
	Coverage CoverageSource
	Report   backend.ReportActor
	// Resumable is announced in the hello: a dropped watch stream may be
	// re-established by re-sending the request with the same ResumeID.
	Resumable bool
	// HandleOp serves protocol extensions beyond the standard ops. Return
	// handled=false to let Serve answer "unsupported op" as usual. The
	// shared-poller daemon uses this for its upgrade handoff (issue #73).
	HandleOp func(ctx context.Context, conn io.ReadWriter, req Request) (handled bool, err error)
	// OnWatchEnd, when set, is called once for every watched stream that
	// ends, with why it ended and the reason the server gave the client
	// when it closed the stream itself. The daemon uses it to record the
	// ending in its event log, so a dropped watch is a fact on disk rather
	// than a guess (issue #223, #246).
	OnWatchEnd func(WatchEnd)
}

// Why a watch stream ended, as reported to ServerConfig.OnWatchEnd.
const (
	// WatchEndFinished is the source closing its channel: the target is done,
	// or the source has nothing more to say and the client should stop.
	WatchEndFinished = "finished"
	// WatchEndClientGone is the client hanging up, which is the ordinary end
	// of a watch somebody stopped.
	WatchEndClientGone = "client-gone"
	// WatchEndServerClosing is the server stopping while the watch was
	// attached: a shutdown, a reload, or a socket handoff to a successor.
	WatchEndServerClosing = "server-closing"
	// WatchEndWriteFailed is the server failing to write a frame it had, so
	// the connection is gone even though the client has not hung up yet.
	WatchEndWriteFailed = "write-failed"
)

// WatchEnd is one watch stream that ended. It never crosses a wire: the daemon
// turns it into an eventlog.WatchEndRecord, which carries the duration in
// milliseconds because a time.Duration marshals as its nanosecond count.
//
// It exists because the client is the only party that sees a dropped stream:
// the daemon's own log recorded nothing, so whether a stream ended at the
// proxy or at the daemon could not be answered after the fact (issue #223).
// The reason separates a client that left from a daemon that stopped, and the
// closing reason is what the server told the client.
type WatchEnd struct {
	// Target is what the watch was about.
	Target backend.Target
	// Reason is one of the WatchEnd constants.
	Reason string
	// Closing is the reason the server gave the client in its closing frame,
	// empty when the stream ended without one.
	Closing string
	// Served is how long the stream lived.
	Served time.Duration
	// At is when the stream ended.
	At time.Time
}

// CoverageSource streams a server's coverage entries: its full set first,
// then a change each time a repository gains or loses coverage. The channel
// closes when ctx is cancelled or the source ends.
type CoverageSource interface {
	Coverage(ctx context.Context) (<-chan CoverageEntry, error)
}

// capabilities returns the capabilities this configuration serves, in
// canonical order so the hello reads the same way on every build.
func (c ServerConfig) capabilities() ([]backend.Capability, error) {
	var caps []backend.Capability
	for _, name := range backend.AllCapabilities() {
		b, ok := providerBindings[name]
		if !ok {
			// Unreachable while providerBindings covers every capability,
			// which TestCapabilityBindingsCoverEveryCapability enforces.
			return nil, fmt.Errorf("serve %q: no remote binding for capability %q", c.Name, name)
		}
		if b.server(c) != nil {
			caps = append(caps, name)
		}
	}
	return caps, nil
}

// WriteFrame writes one response frame. Exported for in-module protocol
// extensions served through ServerConfig.HandleOp, which answer with the same
// framing Serve itself uses.
func WriteFrame(w io.Writer, f Frame) error { return writeJSON(w, f) }

// Serve handles one client connection: it announces the backend, reads the
// single request, and streams the answer. It returns when the request is
// finished, the connection drops, or ctx is cancelled.
//
// This is the whole server side. A Go backend implements backend.Source
// and/or backend.Reader, accepts connections, and hands each one to Serve.
func Serve(ctx context.Context, conn io.ReadWriter, cfg ServerConfig) error {
	caps, err := cfg.capabilities()
	if err != nil {
		return err
	}
	if len(caps) == 0 {
		return fmt.Errorf("serve %q: no capabilities configured", cfg.Name)
	}
	if cfg.Name == "" {
		return fmt.Errorf("serve: the backend must name itself")
	}

	if err := writeJSON(conn, Hello{
		Protocol:     Protocol,
		Name:         cfg.Name,
		Capabilities: caps,
		Kinds:        cfg.Kinds,
		Resumable:    cfg.Resumable,
	}); err != nil {
		return fmt.Errorf("write hello: %w", err)
	}

	br := bufio.NewReader(conn)
	var req Request
	if err := readJSON(br, &req); err != nil {
		return fmt.Errorf("read request: %w", err)
	}

	// The client sends nothing after its request, so anything further on the
	// connection means it has gone away. Watching for that is what releases a
	// long watch when the client stops caring — without it, a shared poller
	// would keep fetching for a process that has already exited.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, br)
		cancel()
	}()

	switch req.Op {
	case OpWatch:
		return serveWatch(ctx, conn, cfg, req)
	case OpRead:
		return serveRead(ctx, conn, cfg, req)
	case OpCoverage:
		return serveCoverage(ctx, conn, cfg)
	}
	if cfg.HandleOp != nil {
		if handled, err := cfg.HandleOp(ctx, conn, req); handled {
			return err
		}
	}
	if handled, err := serveMutation(ctx, conn, cfg, req); handled {
		return err
	}
	return writeJSON(conn, Frame{Error: fmt.Sprintf("unsupported op %q", req.Op)})
}

func serveWatch(ctx context.Context, conn io.Writer, cfg ServerConfig, req Request) error {
	if cfg.Source == nil {
		return writeJSON(conn, Frame{Error: fmt.Sprintf("backend %q does not provide a source", cfg.Name)})
	}
	started := time.Now()
	ch, err := cfg.Source.Watch(ctx, req.Target, req.Options)
	if err != nil {
		return writeJSON(conn, Frame{Error: err.Error()})
	}
	end := func(reason, closing string) {
		if cfg.OnWatchEnd == nil {
			return
		}
		cfg.OnWatchEnd(WatchEnd{
			Target:  req.Target,
			Reason:  reason,
			Closing: closing,
			Served:  time.Since(started),
			At:      time.Now(),
		})
	}
	for {
		// The check comes before the select: when the server stops, the
		// client's own hang-up (the connection closing) and the source
		// closing its channel can both be ready at the same instant, and the
		// client must be told the server stopped rather than see a bare EOF
		// (issue #246).
		if ctx.Err() != nil {
			cause := context.Cause(ctx)
			if errors.Is(cause, context.Canceled) {
				// The client hung up: nothing to tell it, and nothing broke.
				end(WatchEndClientGone, "")
				return ctx.Err()
			}
			// The watch itself is not finished: the server is stopping, and
			// it says why. A bare close reads to the client as a crash, which
			// is what made a planned handoff undiagnosable (issue #246).
			closing := "daemon stopping"
			if cause != nil {
				closing = cause.Error()
			}
			_ = writeJSON(conn, Frame{Closing: closing})
			end(WatchEndServerClosing, closing)
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			// The check above owns this case; loop to it.
		case u, open := <-ch:
			if !open {
				// The end-of-stream frame is what tells the client the watch
				// finished rather than broke.
				end(WatchEndFinished, "")
				return writeJSON(conn, Frame{Done: true})
			}
			update := u
			if err := writeJSON(conn, Frame{Update: &update}); err != nil {
				end(WatchEndWriteFailed, "")
				return err
			}
		}
	}
}

func serveRead(ctx context.Context, conn io.Writer, cfg ServerConfig, req Request) error {
	if cfg.Reader == nil {
		return writeJSON(conn, Frame{Error: fmt.Sprintf("backend %q does not provide a reader", cfg.Name)})
	}
	st, err := cfg.Reader.Read(ctx, req.Target)
	if err != nil {
		return writeJSON(conn, Frame{Error: err.Error()})
	}
	var raw json.RawMessage
	if st != nil {
		b, err := json.Marshal(st)
		if err != nil {
			return writeJSON(conn, Frame{Error: fmt.Sprintf("encode status: %v", err)})
		}
		raw = b
	}
	return writeJSON(conn, Frame{Status: raw})
}

func serveCoverage(ctx context.Context, conn io.Writer, cfg ServerConfig) error {
	if cfg.Coverage == nil {
		return writeJSON(conn, Frame{Error: fmt.Sprintf("backend %q does not provide coverage", cfg.Name)})
	}
	ch, err := cfg.Coverage.Coverage(ctx)
	if err != nil {
		return writeJSON(conn, Frame{Error: err.Error()})
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e, open := <-ch:
			if !open {
				return writeJSON(conn, Frame{Done: true})
			}
			entry := e
			if err := writeJSON(conn, Frame{Coverage: &entry}); err != nil {
				return err
			}
		}
	}
}
