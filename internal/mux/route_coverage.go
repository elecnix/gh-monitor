package mux

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/backend/remote"
)

// coverageWatch serves a continuous watch whose sub-daemon declares the
// coverage capability. The repository decides who serves it:
//
//   - uncovered: the hub polls it at the normal cadence;
//   - covered: the sub-daemon serves it, the hub does not poll it, and the
//     hub fetches it once only when the repository has been quiet for the
//     safety interval.
//
// A change of coverage moves the watch with one fetch. The watch keeps the
// last status it delivered and passes it to the new source as its baseline,
// so a change made in between still reaches the watcher and nothing is
// reported twice.
func (s RoutingSource) coverageWatch(ctx context.Context, t backend.Target, opts backend.WatchOptions) <-chan backend.Update {
	out := make(chan backend.Update, 16)
	w := &coverWatch{s: s, ctx: ctx, t: t, opts: opts, out: out, baseline: opts.Baseline}
	go func() {
		defer close(out)
		w.run()
	}()
	return out
}

type coverWatch struct {
	s    RoutingSource
	ctx  context.Context
	t    backend.Target
	opts backend.WatchOptions
	out  chan backend.Update

	baseline string // JSON of the last status delivered
	reported bool   // a first poll has been delivered
	midBatch bool   // the last update delivered carried More; a move waits for the batch to end

	// forceHub is set when the sub-daemon ended the watch. The watch stays on
	// the hub until the repository loses coverage or the sub-daemon sends a
	// new full set (servedEpoch is the epoch it ended the watch under).
	forceHub    bool
	servedEpoch uint64
}

// outcome of one serving phase.
type phase int

const (
	phaseMoved phase = iota // coverage changed; re-route
	phaseEnded              // the watch is over (terminal update, cancel, or failure)
	phaseDied               // the sub-daemon ended a live watch early
)

func (w *coverWatch) send(u backend.Update) bool {
	select {
	case w.out <- u:
		return true
	case <-w.ctx.Done():
		return false
	}
}

// deliver forwards u and tracks the baseline. It reports false when the
// watch is over.
func (w *coverWatch) deliver(u backend.Update, mode string) bool {
	if u.Event.Type == backend.EventFirstPoll {
		w.reported = true
		if u.Event.PollMode == "" {
			u.Event.PollMode = mode
		}
	}
	if u.Status != nil {
		if b, err := json.Marshal(u.Status); err == nil {
			w.baseline = string(b)
		}
	} else if len(u.RawStatus) > 0 {
		w.baseline = string(u.RawStatus)
	}
	w.midBatch = u.More
	if !w.send(u) {
		return false
	}
	return !u.Terminal
}

func (w *coverWatch) run() {
	for w.ctx.Err() == nil {
		changed := w.s.Reg.cov.Changed()
		p, last, onSub := w.route()
		var res phase
		if onSub {
			w.forceHub = false
			w.servedEpoch = w.s.Reg.cov.Epoch(p.Name())
			res = w.serveSubdaemon(p, last, changed)
		} else {
			res = w.serveHub(changed)
		}
		switch res {
		case phaseEnded:
			return
		case phaseDied:
			w.forceHub = true
		}
	}
}

// prefChanged is the preference's change signal, or a channel that never
// fires when no preference is configured.
func (w *coverWatch) prefChanged() <-chan struct{} {
	if w.s.Pref == nil {
		return nil
	}
	return w.s.Pref.Changed()
}

// route reads coverage and reports whether the watch belongs on the
// sub-daemon p.
func (w *coverWatch) route() (p *remote.Provider, lastEvent time.Time, onSubdaemon bool) {
	if w.s.prefersHub(w.t) {
		// The preference outranks coverage, but it does not undo the guard a
		// dead sub-daemon set: forceHub stays until the sub-daemon reports a
		// new epoch, even if the preference lapses back in the meantime.
		return w.s.Reg.Provider(w.t.Kind), time.Time{}, false
	}
	p, covered, last, _ := w.s.Reg.coverageRoute(w.t)
	if !covered {
		w.forceHub = false
		return p, last, false
	}
	if w.forceHub && w.s.Reg.cov.Epoch(p.Name()) == w.servedEpoch {
		return p, last, false
	}
	return p, last, true
}

// stillHere reports whether the watch belongs where it is. A change that
// moves another repository leaves this watch alone.
func (w *coverWatch) stillHere(onSubdaemon bool) bool {
	_, _, sub := w.route()
	return sub == onSubdaemon
}

func (w *coverWatch) serveHub(changed <-chan struct{}) phase {
	mode := fmt.Sprintf("polling every %ds, repository has no webhook coverage", int(w.s.HubInterval.Seconds()))
	hctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	o := w.opts
	o.Baseline = w.baseline
	ch, err := w.s.Fallback.Watch(hctx, w.t, o)
	if err != nil {
		w.send(noticeUpdate(w.t, fmt.Sprintf("⚠️ the hub could not serve %s (%v)", w.t, err)))
		return phaseEnded
	}
	pending := false // a change arrived mid-batch
	for {
		select {
		case u, ok := <-ch:
			if !ok {
				return phaseEnded
			}
			if !w.deliver(u, mode) {
				return phaseEnded
			}
			if pending && !w.midBatch {
				pending = false
				if !w.stillHere(false) {
					return phaseMoved
				}
			}
		case <-changed:
			changed = w.s.Reg.cov.Changed()
			if w.midBatch {
				pending = true
			} else if !w.stillHere(false) {
				return phaseMoved
			}
		case <-w.prefChanged():
			if w.midBatch {
				pending = true
			} else if !w.stillHere(false) {
				return phaseMoved
			}
		case <-w.ctx.Done():
			return phaseEnded
		}
	}
}

func (w *coverWatch) serveSubdaemon(p *remote.Provider, last time.Time, changed <-chan struct{}) phase {
	mode := fmt.Sprintf("webhook via %s, %s", p.Name(), w.safetyText())

	// One fetch: the backlog on the first move, a catch-up against the
	// delivered baseline afterwards.
	seeded, seedFailed := w.fetchOnce(mode)
	if !seeded {
		return phaseEnded
	}
	if w.ctx.Err() != nil {
		return phaseEnded
	}
	if seedFailed && w.baseline == "" {
		// The seeding read reported degraded and carried no observation. A
		// sub-daemon has no baseline to serve from and nothing would retry
		// the read, so the watch would go dark. Stay on the hub, which polls
		// until the read recovers.
		w.noteFailover(p.Name(), "the backlog fetch produced no observation")
		w.notice(fmt.Sprintf("⚠️ could not read the backlog of %s; polling it through the hub instead", w.t))
		return phaseDied
	}

	sctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	rest := w.opts
	rest.Baseline = w.baseline
	stream, err := p.Watch(sctx, w.t, rest)
	if err != nil {
		w.noteFailover(p.Name(), fmt.Sprintf("the sub-daemon could not serve the watch: %v", err))
		w.notice(fmt.Sprintf("⚠️ sub-daemon %s could not serve %s (%v); polling it through the hub instead", p.Name(), w.t, err))
		return phaseDied
	}
	// Everything the sub-daemon delivers is marked with its name, so a log
	// says which serving path produced each update (issue #122).
	stream = stampSource(sctx, stream, p.Name())
	if w.reported {
		stream = skipFirstPoll(sctx, stream)
	}

	lastSafety := time.Now()
	timer := time.NewTimer(w.safetyWait(last, lastSafety))
	if w.s.SafetyInterval <= 0 {
		timer.Stop()
	}
	defer timer.Stop()
	pending := false // a change arrived mid-batch
	for {
		select {
		case u, ok := <-stream:
			if !ok {
				if w.ctx.Err() != nil {
					return phaseEnded
				}
				w.midBatch = false
				w.noteFailover(p.Name(), "the sub-daemon stopped serving the watch before it was done")
				w.notice(fmt.Sprintf("⚠️ sub-daemon %s stopped serving %s; polling it through the hub instead", p.Name(), w.t))
				return phaseDied
			}
			if !w.deliver(u, mode) {
				return phaseEnded
			}
			if pending && !w.midBatch {
				pending = false
				if !w.stillHere(true) {
					return phaseMoved
				}
			}
		case <-changed:
			changed = w.s.Reg.cov.Changed()
			if w.midBatch {
				pending = true
			} else if !w.stillHere(true) {
				return phaseMoved
			}
		case <-w.prefChanged():
			if w.midBatch {
				pending = true
			} else if !w.stillHere(true) {
				return phaseMoved
			}
		case <-timer.C:
			_, lastEvent, ok := w.s.Reg.cov.Covered(w.t.Owner, w.t.Repo)
			if !ok {
				continue // a coverage change is on its way
			}
			if wait := w.safetyWait(lastEvent, lastSafety); wait > 0 {
				timer.Reset(wait)
				continue
			}
			// Quiet for the whole interval: read the target once, in case the
			// webhook stopped delivering or never carried the event we need.
			if ok, _ := w.fetchOnce(mode); !ok {
				return phaseEnded
			}
			lastSafety = time.Now()
			timer.Reset(w.s.SafetyInterval)
		case <-w.ctx.Done():
			return phaseEnded
		}
	}
}

// safetyWait is how long until the safety fetch is due: the interval after
// the later of the last event and the last fetch.
func (w *coverWatch) safetyWait(lastEvent, lastFetch time.Time) time.Duration {
	if w.s.SafetyInterval <= 0 {
		return 0
	}
	ref := lastEvent
	if lastFetch.After(ref) {
		ref = lastFetch
	}
	return max(time.Until(ref.Add(w.s.SafetyInterval)), 0)
}

func (w *coverWatch) safetyText() string {
	if w.s.SafetyInterval <= 0 {
		return "no safety check"
	}
	return "safety check every " + w.s.SafetyInterval.String()
}

// fetchOnce reads the target through the hub once against the baseline and
// delivers what changed. It reports false when the watch is over, and
// separately whether the read reported degraded: a one-shot read has no next
// poll to recover on, so that flag is how the caller learns the read failed.
func (w *coverWatch) fetchOnce(mode string) (ok, degraded bool) {
	o := w.opts
	o.Once = true
	o.Timeout = 0
	o.Baseline = w.baseline
	ch, err := w.s.Fallback.Watch(w.ctx, w.t, o)
	if err != nil {
		// The caller decides where the watch goes next: with no baseline it
		// moves to the hub, so only a read against an existing baseline may
		// promise that sub-daemon updates continue (Cite, PR #261).
		msg := fmt.Sprintf("⚠️ could not fetch %s (%v)", w.t, err)
		if w.baseline != "" {
			msg += "; sub-daemon updates continue from the last known state"
		}
		w.notice(msg)
		return true, true
	}
	for u := range ch {
		if u.Event.Type == backend.EventDegraded {
			degraded = true
		}
		if !w.deliver(u, mode) {
			return false, degraded
		}
	}
	return true, degraded
}

// noteFailover records that the watch moved from a sub-daemon to the hub
// (issue #122).
func (w *coverWatch) noteFailover(from, reason string) {
	if w.s.OnFailover == nil {
		return
	}
	w.s.OnFailover(w.t, from, reason, time.Now())
}

// notice logs a routing diagnostic and tells the watcher.
func (w *coverWatch) notice(msg string) {
	_, _ = fmt.Fprintf(w.s.Reg.out, "gh-monitor daemon: %s\n", msg)
	w.send(noticeUpdate(w.t, msg))
}
