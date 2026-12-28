package mux

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/backend/remote"
)

// RoutingSource sends each watch to whichever source owns the target's kind:
// a live sub-daemon when one serves it, the fallback (the polling hub)
// otherwise. It is what lets event-driven sub-daemons and polled kinds
// coexist behind gh-monitor's single socket.
//
// A watch with a ResumeID routes like any other (issue #114). Every
// continuous CLI watch carries one, so excluding them kept sub-daemons from
// ever serving a watch. The ID travels to the sub-daemon; one that cannot
// resume starts the stream afresh after a daemon handoff, and the client's
// own reconnect notices cover the gap.
//
// A sub-daemon may know a target only from the events it saw since it
// started, so it cannot report what was posted before the watch (issue
// #119). The backlog therefore always comes from the fallback: a --once read
// is served by the fallback alone, and a continuous watch starts with one
// fallback fetch whose snapshot seeds the sub-daemon's baseline. The
// sub-daemon then serves the changes after it.
//
// A routed watch moves to the fallback in two cases, and says so in the
// stream each time:
//
//   - The dial fails, e.g. because the sub-daemon crashed a moment ago.
//   - The sub-daemon ends a continuous watch whose target is not done, e.g.
//     because it restarted or rejected the target.
//
// Hub polling keeps the target monitored in both cases. The notice tells the
// operator that the watch now spends the API budget the sub-daemon would
// have saved.
type RoutingSource struct {
	// Reg is the sub-daemon registry. Nil means "no sub-daemons configured";
	// every watch goes to the fallback unchanged.
	Reg *Registry
	// Fallback serves everything no live sub-daemon covers: the hubSource.
	Fallback backend.Source
	// SafetyInterval is how long a covered repository may go without an
	// event before the hub fetches an active watch on it once. Zero turns
	// the safety fetch off.
	SafetyInterval time.Duration
	// HubInterval is the hub's polling cadence, quoted in the first-poll
	// message of a watch the hub serves.
	HubInterval time.Duration
	// Pref, when set, decides whether the hub should serve a pull request
	// before a sub-daemon does, and announces a change of mind. It is how
	// Event Streams outranks a broker: the hub is where the daemon holds the
	// event streams, and the sub-daemon is the broker path. A watch already
	// routed by coverage moves when the answer changes; one routed by kind
	// stays where the first answer put it until it ends, because moving a
	// healthy stream serves nobody.
	Pref Preference
	// OnFailover observes every watch that falls back from a sub-daemon to
	// the hub (issue #122). It is nil when nobody is watching.
	//
	// The fallback is not free: a sub-daemon serves a watch through a
	// webhook at no API cost, and the hub that takes over spends a poll on
	// it. A log that shows only delivered updates cannot say which watches
	// gave that saving up, or how often.
	OnFailover FailoverObserver
	// OutageAfter, SteadyAfter and CatchUpEvery tune what a watch hears when
	// its sub-daemon's connection drops; see dropGate. Zero means
	// DefaultDegradedGrace, DefaultSteadyAfter and DefaultCatchUpEvery.
	OutageAfter  time.Duration
	SteadyAfter  time.Duration
	CatchUpEvery time.Duration
}

// Preference answers whether the hub should serve a watch a sub-daemon could
// otherwise take. Prefer must not block — the router asks on its own
// goroutine — and Changed returns a channel closed on the next change of
// mind.
type Preference interface {
	Prefer(target backend.Target) bool
	Changed() <-chan struct{}
}

// prefersHub reports whether the hub outranks a sub-daemon for this target.
func (s RoutingSource) prefersHub(t backend.Target) bool {
	return s.Pref != nil && s.Pref.Prefer(t)
}

// FailoverObserver is notified when a watch moves from a sub-daemon to the
// hub (issue #122). It reports the watch's target, the sub-daemon that
// stopped serving it, and why the watch moved.
//
// The observer runs on the router's goroutine, so an implementation must not
// block: the daemon's writes to the event log are a single append under a
// lock, and a slow disk slows the router down.
//
// An observer must be safe for concurrent use: several watches fail over at
// once.
type FailoverObserver func(target backend.Target, from, reason string, at time.Time)

// Watch implements backend.Source with the routing described above.
func (s RoutingSource) Watch(ctx context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, error) {
	if s.Reg != nil && !opts.Once {
		if s.Reg.routesByCoverage(t) {
			// The coverage path re-asks the preference itself, so a watch
			// placed on the hub by it can still move to the sub-daemon when
			// the hub's own wake path stops working, and back.
			ch := s.coverageWatch(ctx, t, opts)
			if opts.Timeout > 0 {
				ch = relayWithTimeout(ctx, ch, opts.Timeout)
			}
			return ch, nil
		}
		if s.prefersHub(t) {
			// A higher-priority wake path serves this target from the hub.
			return s.fallback(ctx, t, opts, "")
		}
	}
	if s.Reg != nil {
		if p := s.Reg.Provider(t.Kind); p != nil && !opts.Once {
			ch := s.handOff(ctx, t, opts, p)
			if opts.Timeout > 0 {
				ch = relayWithTimeout(ctx, ch, opts.Timeout)
			}
			return ch, nil
		}
	}
	return s.fallback(ctx, t, opts, "")
}

// handOff serves a continuous watch in two parts. The fallback fetches the
// target once and delivers that first-poll batch, which is the backlog.
// Then the sub-daemon serves the rest of the watch, seeded with the
// snapshot the batch carried so it reports only what changed after it.
func (s RoutingSource) handOff(ctx context.Context, t backend.Target, opts backend.WatchOptions, p *remote.Provider) <-chan backend.Update {
	out := make(chan backend.Update, 16)
	go func() {
		defer close(out)
		send := func(u backend.Update) bool {
			select {
			case out <- u:
				return true
			case <-ctx.Done():
				return false
			}
		}
		forward := func(src <-chan backend.Update) {
			for u := range src {
				if !send(u) {
					return
				}
			}
		}

		first := opts
		first.Once = true
		first.Timeout = 0
		rest := opts
		reported := false
		backlogFailed := false
		backlog, err := s.Fallback.Watch(ctx, t, first)
		if err != nil {
			notice := fmt.Sprintf("⚠️ could not fetch the backlog of %s (%v); sub-daemon %s reports only later changes", t, err, p.Name())
			_, _ = fmt.Fprintf(s.Reg.out, "gh-monitor daemon: %s\n", notice)
			if !send(noticeUpdate(t, notice)) {
				return
			}
		} else {
			for u := range backlog {
				if !send(u) {
					return
				}
				if u.Terminal {
					return
				}
				if u.Event.Type == backend.EventFirstPoll {
					reported = true
				}
				if u.Event.Type == backend.EventDegraded && u.Status == nil {
					backlogFailed = true
				}
				if u.Status != nil {
					if b, err := json.Marshal(u.Status); err == nil {
						rest.Baseline = string(b)
					}
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		if backlogFailed && rest.Baseline == "" {
			// The backlog read reported degraded and carried no observation.
			// A sub-daemon has no baseline to serve from, and nothing would
			// retry the failed read, so the watch would go dark after the
			// degraded notice. Keep it on the hub, whose poller retries with
			// backoff and announces the recovery, and say why.
			s.noteFailover(t, p.Name(), "the backlog fetch produced no observation")
			notice := fmt.Sprintf("⚠️ could not read the backlog of %s; polling it through the hub until it recovers", t)
			fb, ferr := s.fallback(ctx, t, rest, notice)
			if ferr == nil {
				forward(fb)
			}
			return
		}

		ch, err := s.watchThroughDrops(ctx, t, rest, p, reported)
		if err != nil {
			s.noteFailover(t, p.Name(), fmt.Sprintf("the sub-daemon could not serve the watch: %v", err))
			fb, err := s.fallback(ctx, t, rest, fmt.Sprintf(
				"⚠️ sub-daemon %s could not serve %s (%v); polling it through the hub instead", p.Name(), t, err))
			if err == nil {
				forward(fb)
			}
			return
		}
		forward(s.failover(ctx, t, rest, p.Name(), ch))
	}()
	return out
}

// openSubdaemon starts a watch on the sub-daemon p. Everything it delivers is
// marked with the sub-daemon's name, so a log says which serving path produced
// each update (issue #122). reported drops the stream's first poll, for a
// watch that already had one.
func openSubdaemon(ctx context.Context, t backend.Target, opts backend.WatchOptions, p *remote.Provider, reported bool) (<-chan backend.Update, error) {
	ch, err := p.Watch(ctx, t, opts)
	if err != nil {
		return nil, err
	}
	ch = stampSource(ctx, ch, p.Name())
	if reported {
		ch = skipFirstPoll(ctx, ch)
	}
	return ch, nil
}

// watchThroughDrops serves a kind-routed watch from the sub-daemon p and puts
// its connection notices through a dropGate. After a drop it reads the target
// once through the fallback and opens the watch again from that snapshot, so
// what happened during the drop arrives once. The channel closes when the
// sub-daemon ends the watch.
func (s RoutingSource) watchThroughDrops(ctx context.Context, t backend.Target, opts backend.WatchOptions, p *remote.Provider, reported bool) (<-chan backend.Update, error) {
	sctx, cancel := context.WithCancel(ctx)
	stream, err := openSubdaemon(sctx, t, opts, p, reported)
	if err != nil {
		cancel()
		return nil, err
	}
	out := make(chan backend.Update, 16)
	go func() {
		defer close(out)
		defer func() { cancel() }()
		gate := s.newDropGate()
		gate.caughtUp() // the backlog was read a moment ago
		midBatch := false
		// deliver forwards u and keeps its status as the next baseline. It
		// reports false when the watch is over.
		deliver := func(u backend.Update) bool {
			if b := baselineOf(u); b != "" {
				opts.Baseline = b
			}
			midBatch = u.More
			select {
			case out <- u:
				return !u.Terminal
			case <-ctx.Done():
				return false
			}
		}
		for {
			catchUpC := gate.catchUpC
			if midBatch {
				catchUpC = nil
			}
			select {
			case u, ok := <-stream:
				if !ok {
					return
				}
				if gate.admit(u, false) && !deliver(u) {
					return
				}
			case <-gate.outageC:
				deliver(gate.outage())
			case <-gate.steadyC:
				deliver(gate.recovery())
			case <-catchUpC:
				gate.caughtUp()
				if opts.Baseline == "" {
					// Nothing to compare a read with, so it would replay the
					// target's whole state as news.
					continue
				}
				cancel()
				once := opts
				once.Once = true
				once.Timeout = 0
				ch, err := s.Fallback.Watch(ctx, t, once)
				if err != nil {
					deliver(noticeUpdate(t, fmt.Sprintf(
						"⚠️ could not read %s after sub-daemon %s reconnected (%v); a change made during the drop may be missing", t, p.Name(), err)))
				} else {
					for u := range ch {
						if !deliver(u) {
							return
						}
					}
				}
				midBatch = false
				sctx, cancel = context.WithCancel(ctx)
				stream, err = openSubdaemon(sctx, t, opts, p, true)
				if err != nil {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// baselineOf returns the status u carries as a baseline for a later read, or
// "" when it carries none.
func baselineOf(u backend.Update) string {
	if u.Status != nil {
		if b, err := json.Marshal(u.Status); err == nil {
			return string(b)
		}
		return ""
	}
	return string(u.RawStatus)
}

// skipFirstPoll drops the sub-daemon's first-poll batch when the fallback
// already reported the watch's first poll, so one watch reports one. A
// sub-daemon that starts with something else passes through unchanged.
func skipFirstPoll(ctx context.Context, in <-chan backend.Update) <-chan backend.Update {
	out := make(chan backend.Update, 16)
	go func() {
		defer close(out)
		skipping, started := false, false
		for u := range in {
			if !started {
				started = true
				skipping = u.Event.Type == backend.EventFirstPoll && !u.Terminal
			}
			if skipping {
				skipping = u.More
				continue
			}
			select {
			case out <- u:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// fallback serves the watch from the hub. A non-empty notice is delivered
// first, as a degraded update, so the client learns why the hub serves it.
func (s RoutingSource) fallback(ctx context.Context, t backend.Target, opts backend.WatchOptions, notice string) (<-chan backend.Update, error) {
	ch, err := s.Fallback.Watch(ctx, t, opts)
	if err != nil {
		return nil, err
	}
	if notice != "" {
		_, _ = fmt.Fprintf(s.Reg.out, "gh-monitor daemon: %s\n", notice)
		ch = prepend(ctx, noticeUpdate(t, notice), ch)
	}
	if opts.Timeout > 0 {
		// Deadline ownership (see backend.WatchOptions.Timeout): the hub has
		// no notion of one — a shared poller outlives any single subscriber —
		// so each relay boundary enforces it as the stream is forwarded. This
		// is one such boundary; hubSource.Watch is another, and the client loop
		// is the last. Applying it more than once is harmless: every
		// implementation closes the channel on expiry, and a reader cannot
		// tell a relay's EOF from the source's own.
		ch = relayWithTimeout(ctx, ch, opts.Timeout)
	}
	return ch, nil
}

// failover relays a routed continuous watch and, when the sub-daemon ends it
// early, hands the rest of the watch to the fallback. The stream is finished,
// not broken, when the caller cancelled, a terminal update arrived, or the
// watch's own timeout has passed.
func (s RoutingSource) failover(ctx context.Context, t backend.Target, opts backend.WatchOptions, name string, in <-chan backend.Update) <-chan backend.Update {
	out := make(chan backend.Update, 16)
	started := time.Now()
	go func() {
		defer close(out)
		forward := func(src <-chan backend.Update) (terminal bool) {
			for u := range src {
				if b := baselineOf(u); b != "" {
					// The fallback takes over from what was delivered.
					opts.Baseline = b
				}
				select {
				case out <- u:
				case <-ctx.Done():
					return false
				}
				if u.Terminal {
					return true
				}
			}
			return false
		}
		if forward(in) || ctx.Err() != nil {
			return
		}
		if opts.Timeout > 0 && time.Since(started) >= opts.Timeout {
			return
		}
		notice := fmt.Sprintf("⚠️ sub-daemon %s stopped serving %s; polling it through the hub instead", name, t)
		_, _ = fmt.Fprintf(s.Reg.out, "gh-monitor daemon: %s\n", notice)
		s.noteFailover(t, name, "the sub-daemon stopped serving the watch before it was done")
		ch, err := s.Fallback.Watch(ctx, t, opts)
		if err != nil {
			notice = fmt.Sprintf("⚠️ sub-daemon %s stopped serving %s, and the hub could not take over (%v)", name, t, err)
		}
		select {
		case out <- noticeUpdate(t, notice):
		case <-ctx.Done():
			return
		}
		if err == nil {
			forward(ch)
		}
	}()
	return out
}

// stampSource marks every update on the channel with the name of the
// serving path that produced it (issue #122). The channel closes when the
// input closes or ctx is cancelled.
func stampSource(ctx context.Context, in <-chan backend.Update, name string) <-chan backend.Update {
	out := make(chan backend.Update, 16)
	go func() {
		defer close(out)
		for {
			select {
			case u, open := <-in:
				if !open {
					return
				}
				u.Source = name
				if u.Backend == "" {
					// A sub-daemon is a webhook listener: an update it did
					// not stamp was woken by the broker path.
					u.Backend = backend.BackendBroker
				}
				select {
				case out <- u:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// noteFailover records that a watch moved from a sub-daemon to the hub
// (issue #122). It is a witness: a failure to observe the fallback must not
// take the watch down.
func (s RoutingSource) noteFailover(t backend.Target, from, reason string) {
	if s.OnFailover == nil {
		return
	}
	s.OnFailover(t, from, reason, time.Now())
}

// noticeUpdate is a degraded update that carries a routing diagnostic.
func noticeUpdate(t backend.Target, notice string) backend.Update {
	return backend.Update{
		Target: t,
		Event: backend.Event{
			Type:   backend.EventDegraded,
			Notice: notice,
		},
		At: time.Now(),
	}
}

// prepend delivers first, then everything from in.
func prepend(ctx context.Context, first backend.Update, in <-chan backend.Update) <-chan backend.Update {
	out := make(chan backend.Update, 16)
	go func() {
		defer close(out)
		select {
		case out <- first:
		case <-ctx.Done():
			return
		}
		for u := range in {
			select {
			case out <- u:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// relayWithTimeout stops the watch after timeout: the source channel closes
// when the timeout fires even if the backend itself would keep streaming —
// a client reading the channel sees a clean EOF either way. The hub enforces
// the same boundary for its own watches; routed watches need it here.
func relayWithTimeout(ctx context.Context, in <-chan backend.Update, timeout time.Duration) <-chan backend.Update {
	out := make(chan backend.Update, 16)
	timer := time.NewTimer(timeout)
	go func() {
		defer close(out)
		defer timer.Stop()
		for {
			select {
			case u, ok := <-in:
				if !ok {
					return
				}
				select {
				case out <- u:
				case <-timer.C:
					return
				case <-ctx.Done():
					return
				}
			case <-timer.C:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}
