package remote

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/elecnix/gh-monitor/backend"
)

// Provider is a backend reached over a Transport. It registers exactly the
// capabilities and kinds the server declared in its hello — no more, so the
// built-in backend keeps whatever the server left alone.
type Provider struct {
	transport Transport
	hello     Hello
	// revive, when set, is asked to restart the server once reconnect
	// attempts stop making progress. It is how a watch survives the daemon
	// being restarted or killed rather than handed off: without it the
	// watcher retries a socket nobody holds, forever, in silence.
	revive ReviveFunc
}

// ReviveFunc restarts the server a Provider talks to. It returns an error when
// it could not, which is reported and retried on the next attempt.
type ReviveFunc func(ctx context.Context) error

// SetRevive installs the restart hook used when reconnecting stops making
// progress. A Provider without one only ever reconnects, which is right for a
// server somebody else supervises.
func (p *Provider) SetRevive(f ReviveFunc) { p.revive = f }

// reviveAfterAttempts is how many consecutive failed reconnects mean the
// server is not coming back on its own. The first failures cover a handoff
// (the successor is already serving); this many cover a daemon that was
// stopped or crashed.
//
// A restart that succeeds is not proof the server stayed up, so the attempt
// repeats every reviveEvery failures afterwards: a daemon that dies again
// right after being restarted would otherwise leave the watcher reconnecting
// to a socket nobody holds for the rest of the watch.
const (
	reviveAfterAttempts = 5
	reviveEvery         = 10
)

// shouldRevive reports whether the nth consecutive failed reconnect warrants
// another restart attempt: the first at reviveAfterAttempts, then every
// reviveEvery.
func shouldRevive(attempts int) bool {
	return attempts >= reviveAfterAttempts && (attempts-reviveAfterAttempts)%reviveEvery == 0
}

// Connect opens a probe connection, reads the server's hello, and returns a
// Provider describing what that server covers. The probe is closed
// immediately; each Watch and Read opens its own connection.
func Connect(ctx context.Context, tr Transport) (*Provider, error) {
	conn, err := tr.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	hello, err := readHello(ctx, conn, bufio.NewReader(conn))
	if err != nil {
		return nil, fmt.Errorf("read hello from %s: %w", tr, err)
	}
	if err := validateHello(hello); err != nil {
		return nil, fmt.Errorf("%s: %w", tr, err)
	}
	return &Provider{transport: tr, hello: hello}, nil
}

// Name is the name the server gave itself.
func (p *Provider) Name() string { return p.hello.Name }

// Kinds are the target kinds the server covers; nil means every kind.
func (p *Provider) Kinds() []backend.Kind { return p.hello.Kinds }

// Register adds only the capabilities the server declared.
func (p *Provider) Register(r *backend.Registry) error {
	for _, c := range backend.AllCapabilities() {
		if !p.hello.has(c) {
			continue
		}
		b, ok := providerBindings[c]
		if !ok {
			// Unreachable while providerBindings covers every capability,
			// which TestCapabilityBindingsCoverEveryCapability enforces. It
			// stays a loud error rather than a silent skip: registering
			// nothing for a capability the server announced is the failure
			// this table exists to make impossible.
			return fmt.Errorf("server %q declares %s, which this build cannot bind", p.hello.Name, c)
		}
		b.register(r, p.hello.Name, p.hello.Kinds, b.client(p))
	}
	return nil
}

// Watch opens a connection, requests a stream for t, and delivers each update
// the server sends.
//
// The stream ending for any reason other than a clean end-of-stream is
// reported as an EventDegraded update. A watcher that simply went quiet would
// be indistinguishable from a target where nothing is happening, and that is
// the one thing a monitor must never be.
//
// When the server announced itself Resumable, a broken stream is not the end:
// the watcher re-establishes the stream with the same ResumeID with bounded
// backoff for as long as the watch is alive, and the server resumes from the
// baseline it held for that watcher instead of replaying what it already
// delivered. This is what lets a resident watcher ride across a daemon
// upgrade handoff (issue #73) instead of dying of it.
func (p *Provider) Watch(ctx context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, error) {
	conn, br, err := p.openWatch(ctx, t, opts)
	if err != nil {
		return nil, err
	}

	out := make(chan backend.Update, 16)
	go func() {
		defer close(out)
		p.pumpWatch(ctx, t, opts, conn, br, out)
	}()
	return out, nil
}

// openWatch dials the server, reads its hello, and sends the watch request.
func (p *Provider) openWatch(ctx context.Context, t backend.Target, opts backend.WatchOptions) (io.ReadWriteCloser, *bufio.Reader, error) {
	conn, err := p.transport.Open(ctx)
	if err != nil {
		return nil, nil, err
	}
	br := bufio.NewReader(conn)

	hello, err := readHello(ctx, conn, br)
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("read hello from %s: %w", p.transport, err)
	}
	if err := validateHello(hello); err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("%s: %w", p.transport, err)
	}
	if err := writeJSON(conn, Request{Op: OpWatch, Target: t, Options: opts}); err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("send watch request to %s: %w", p.transport, err)
	}
	return conn, br, nil
}

// reconnectBackoff starts and caps the delay between attempts to re-establish
// a dropped stream. The floor is short enough that an upgrade handoff — where
// the successor daemon is already serving — resumes within a beat; the cap
// keeps a daemon that is gone for good from being polled into oblivion.
const (
	reconnectStart = 250 * time.Millisecond
	reconnectCap   = 5 * time.Second
)

// pumpWatch streams frames to out until the watch ends cleanly, the caller
// cancels, or — when the server is not resumable — the stream breaks.
func (p *Provider) pumpWatch(ctx context.Context, t backend.Target, opts backend.WatchOptions, conn io.ReadWriteCloser, br *bufio.Reader, out chan<- backend.Update) {
	emit := func(u backend.Update) bool {
		select {
		case out <- u:
			return true
		case <-ctx.Done():
			return false
		}
	}
	degrade := func(err error) {
		emit(backend.Update{
			Target: t,
			Event: backend.Event{
				Type:            backend.EventDegraded,
				DegradedSurface: "backend",
				DegradedMessage: fmt.Sprintf("%s: %v", p.hello.Name, err),
			},
			At: time.Now(),
		})
	}
	// since is when the current loss began, carried into the restored notice
	// so the gap is stated as one interval rather than two timestamps a
	// reader has to line up. It is also the open-episode mark: a loss starts
	// one, and only resumed delivery ends it. causeOfEpisode records how the
	// episode began, for the restored notice.
	var since, causeOfEpisode string
	// lost is the reader's side of a dropped stream (issue #246). The degrade
	// notice says what happened to a watcher; this one carries the state that
	// decides whether the target reading a consumer holds is still current,
	// and the cause that says whether the server closed the stream on purpose
	// or the transport broke. ending marks a stream nothing will reconnect, so
	// the notice does not claim a reconnect that cannot come.
	//
	// One notice per episode: a server that keeps refusing the watch must not
	// turn one outage into a stream of identical notices. The episode ends at
	// resumed delivery, not at a successful dial, because a server that
	// accepts the watch and then refuses it would otherwise alternate
	// lost/restored forever.
	lost := func(msg, cause string, ending bool) {
		if since != "" {
			return
		}
		since = time.Now().UTC().Format(time.RFC3339)
		causeOfEpisode = cause
		connection := backend.ConnectionLost
		if ending {
			connection = backend.ConnectionGone
		}
		emit(backend.Update{
			Target: t,
			Event: backend.Event{
				Type:            backend.EventDegraded,
				DegradedSurface: "backend",
				DegradedMessage: msg,
				Connection:      connection,
				ConnectionCause: cause,
				ConnectionSince: since,
			},
			At: time.Now(),
		})
	}
	// resumed reports that the stream is delivering again, before the first
	// update of the resumed stream: a reader must never take the last
	// pre-loss state for current, and a watch must never claim it is back
	// while nothing reaches it.
	resumed := func() {
		if since == "" {
			return
		}
		emit(backend.Update{
			Target: t,
			Event: backend.Event{
				Type:            backend.EventDegraded,
				Notice:          fmt.Sprintf("✅ reconnected to %s; resuming the watch from where it left off", p.hello.Name),
				Connection:      backend.ConnectionRestored,
				ConnectionCause: causeOfEpisode,
				ConnectionSince: since,
			},
			At: time.Now(),
		})
		since = ""
	}

	backoff := reconnectStart
	for {
		// Closing the connection is what unblocks the read in stream when the
		// caller cancels, so a watch on a quiet target still stops promptly.
		done := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				_ = conn.Close()
			case <-done:
			}
		}()

		// The first update after a loss is the proof delivery resumed; the
		// restored notice precedes it. Every other stream forwards directly.
		deliver := emit
		if since != "" {
			deliver = func(u backend.Update) bool {
				resumed()
				return emit(u)
			}
		}
		clean, delivered, err := p.stream(ctx, t, br, deliver)
		close(done)
		_ = conn.Close()
		if delivered {
			// A stream that served something resets the retry cadence; a
			// stream that keeps refusing keeps growing the wait.
			backoff = reconnectStart
		}
		if clean || ctx.Err() != nil {
			return
		}
		cause := backend.ConnectionBroken
		var closed closedError
		var refused serverError
		if errors.As(err, &closed) || errors.As(err, &refused) {
			cause = backend.ConnectionClosed
		}
		if !p.hello.Resumable {
			// Nothing will reconnect, so the notice promises none.
			lost(fmt.Sprintf("%s: %v", p.hello.Name, err), cause, true)
			return
		}

		// Loud once per break — then quiet, bounded retrying. A watcher that
		// reappears without a word would look like silence; a watcher that
		// says nothing once it is back would look broken.
		lost(fmt.Sprintf("%s: connection lost (%v); reconnecting", p.hello.Name, err), cause, false)
		attempts := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, reconnectCap)
			reconn, rbr, oerr := p.openWatch(ctx, t, opts)
			if oerr != nil {
				attempts++
				if p.revive != nil && shouldRevive(attempts) {
					// Loud on the first attempt of a streak, and loud again
					// whenever an attempt fails: a watcher must never look
					// quiet while it is failing to reach anybody. A repeat
					// attempt that merely succeeds is not news.
					firstAttempt := attempts == reviveAfterAttempts
					if rerr := p.revive(ctx); rerr != nil {
						degrade(fmt.Errorf("could not restart %s (%v); still retrying", p.hello.Name, rerr))
					} else if firstAttempt {
						degrade(fmt.Errorf("%s was not running; restarting it", p.hello.Name))
					}
				}
				continue
			}
			attempts = 0
			conn, br = reconn, rbr
			break
		}
	}
}

// closedError is a watch stream the server ended on purpose, with the reason
// it gave in the closing frame.
type closedError struct{ reason string }

func (e closedError) Error() string {
	return fmt.Sprintf("daemon closed the stream (%s)", e.reason)
}

// serverError is a watch the server accepted and then refused with an error
// frame. The stream is not finished: a resumable server may be able to serve
// the watch again, so pumpWatch retries it like any other broken stream
// instead of letting the watch end on the refusal.
type serverError struct{ msg string }

func (e serverError) Error() string { return e.msg }

// stream reads frames from an established watch until it ends cleanly
// (end-of-stream, terminal update, or caller cancel — clean=true), the server
// refuses it with an error frame (clean=false, serverError), or the transport
// breaks (clean=false, with the error). delivered reports whether any update
// reached the caller, which is the client's only evidence that a stream is
// actually serving it.
func (p *Provider) stream(ctx context.Context, t backend.Target, br *bufio.Reader, emit func(backend.Update) bool) (clean, delivered bool, err error) {
	for {
		var frame Frame
		if rerr := readJSON(br, &frame); rerr != nil {
			if ctx.Err() != nil {
				return true, delivered, nil // the caller stopped watching; nothing to report
			}
			if errors.Is(rerr, io.EOF) {
				rerr = errors.New("stream ended without an end-of-stream frame")
			}
			return false, delivered, rerr
		}
		switch {
		case frame.Error != "":
			// The server accepted the stream and then refused the watch. A
			// resumable server may recover, so this is a retryable break, not
			// a clean end: ending here would leave the watch dark right after
			// reporting it degraded.
			return false, delivered, serverError{msg: frame.Error}
		case frame.Done:
			return true, delivered, nil
		case frame.Closing != "":
			// The server is giving the watch up on purpose and says why
			// (issue #246): a daemon handing its socket to a successor, or
			// stopping. That is not a broken stream, and the reconnect that
			// follows must say so.
			return false, delivered, closedError{reason: frame.Closing}
		case frame.Update != nil:
			delivered = true
			if !emit(*frame.Update) {
				return true, delivered, nil
			}
			if frame.Update.Terminal {
				return true, delivered, nil
			}
		}
	}
}

// Read opens a connection and asks the server for the target's current status.
func (p *Provider) Read(ctx context.Context, t backend.Target) (backend.Status, error) {
	conn, err := p.transport.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)

	if _, err := readHello(ctx, conn, br); err != nil {
		return nil, fmt.Errorf("read hello from %s: %w", p.transport, err)
	}
	if err := writeJSON(conn, Request{Op: OpRead, Target: t}); err != nil {
		return nil, fmt.Errorf("send read request to %s: %w", p.transport, err)
	}

	var frame Frame
	if err := readJSON(br, &frame); err != nil {
		return nil, fmt.Errorf("read response from %s: %w", p.transport, err)
	}
	if frame.Error != "" {
		return nil, fmt.Errorf("%s: %s", p.hello.Name, frame.Error)
	}
	return backend.DecodeStatus(t.Kind, frame.Status)
}

// HasCoverage reports whether the server declared the coverage capability.
func (p *Provider) HasCoverage() bool { return p.hello.has(backend.CapCoverage) }

// Coverage opens the coverage stream. The channel delivers the server's full
// set first, then each change, and closes when the stream ends for any reason
// or ctx is cancelled. A caller that sees it close treats the server's
// coverage as unknown and reconnects.
func (p *Provider) Coverage(ctx context.Context) (<-chan CoverageEntry, error) {
	if !p.HasCoverage() {
		return nil, fmt.Errorf("%s does not provide coverage", p.hello.Name)
	}
	conn, err := p.transport.Open(ctx)
	if err != nil {
		return nil, err
	}
	br := bufio.NewReader(conn)
	if _, err := readHello(ctx, conn, br); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read hello from %s: %w", p.transport, err)
	}
	if err := writeJSON(conn, Request{Op: OpCoverage}); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("send coverage request to %s: %w", p.transport, err)
	}
	out := make(chan CoverageEntry, 16)
	go func() {
		defer close(out)
		done := make(chan struct{})
		defer close(done)
		defer func() { _ = conn.Close() }()
		go func() {
			select {
			case <-ctx.Done():
				_ = conn.Close()
			case <-done:
			}
		}()
		for {
			var f Frame
			if err := readJSON(br, &f); err != nil || f.Error != "" || f.Done {
				return
			}
			if f.Coverage == nil {
				continue
			}
			select {
			case out <- *f.Coverage:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}
