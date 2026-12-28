package mux

import (
	"context"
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
	w := &coverWatch{s: s, ctx: ctx, t: t, opts: opts, out: out, baseline: opts.Baseline, gate: s.newDropGate()}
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

	// gate holds the sub-daemon's own connection notices. heals is the number
	// of recoveries of the sub-daemon's health already read past, and lastDeath
	// is when the sub-daemon last gave the watch up.
	gate      *dropGate
	heals     uint64
	lastDeath time.Time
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
	if b := baselineOf(u); b != "" {
		w.baseline = b
	}
	w.midBatch = u.More
	if !w.send(u) {
		return false
	}
	return !u.Terminal
}

func (w *coverWatch) run() {
	wasOnSub := false
	for w.ctx.Err() == nil {
		changed := w.s.Reg.cov.Changed()
		p, last, onSub := w.route()
		var res phase
		if onSub {
			w.forceHub = false
			w.servedEpoch = w.s.Reg.cov.Epoch(p.Name())
			res = w.serveSubdaemon(p, last, changed)
		} else {
			if wasOnSub {
				w.tellOutage()
			}
			res = w.serveHub(changed)
		}
		wasOnSub = onSub
		switch res {
		case phaseEnded:
			return
		case phaseDied:
			w.forceHub = true
		}
	}
}

// tellOutage announces that the watch left its sub-daemon because the
// sub-daemon has been cut off from its events for the grace period. It says so
// once per episode: the gate stays told until the sub-daemon has held.
func (w *coverWatch) tellOutage() {
	name, since, down := w.s.Reg.cov.Outage(w.t.Owner, w.t.Repo)
	if !down || w.gate.told || w.s.prefersHub(w.t) {
		return
	}
	w.gate.told = true
	w.notice(fmt.Sprintf(
		"⚠️ sub-daemon %s has received no events since %s; the hub polls %s every %ds until it recovers, so a change arrives at the next poll, not as it happens",
		name, since.UTC().Format(time.RFC3339), w.t, int(w.s.HubInterval.Seconds())))
}

// died records that the sub-daemon p gave the watch up. The watcher hears the
// first one. A sub-daemon that keeps taking the watch back and dropping it is
// one episode until it has held for the gate's steady time, so later ones go
// to the daemon's log alone.
func (w *coverWatch) died(p *remote.Provider, reason, msg string) phase {
	w.noteFailover(p.Name(), reason)
	repeat := !w.lastDeath.IsZero() && time.Since(w.lastDeath) < w.gate.steadyAfter
	w.lastDeath = time.Now()
	if repeat {
		_, _ = fmt.Fprintf(w.s.Reg.out, "gh-monitor daemon: %s\n", msg)
	} else {
		w.notice(msg)
	}
	return phaseDied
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
	cov := w.s.Reg.cov
	// The read below covers every drop that has healed by now.
	w.heals = cov.Heals(p.Name())
	w.gate.caughtUp()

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
		return w.died(p, "the backlog fetch produced no observation",
			fmt.Sprintf("⚠️ could not read the backlog of %s; polling it through the hub instead", w.t))
	}

	sctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	rest := w.opts
	rest.Baseline = w.baseline
	stream, err := openSubdaemon(sctx, w.t, rest, p, w.reported)
	if err != nil {
		return w.died(p, fmt.Sprintf("the sub-daemon could not serve the watch: %v", err),
			fmt.Sprintf("⚠️ sub-daemon %s could not serve %s (%v); polling it through the hub instead", p.Name(), w.t, err))
	}

	lastSafety := time.Now()
	timer := time.NewTimer(w.safetyWait(last, lastSafety))
	if w.s.SafetyInterval <= 0 {
		timer.Stop()
	}
	defer timer.Stop()
	// steadyC fires when a sub-daemon that lost this watch to an announced
	// outage may have held long enough to call it recovered.
	var steadyC <-chan time.Time
	if w.gate.told && cov.ReportsHealth(p.Name()) {
		steadyC = time.After(w.gate.steadyAfter)
	}
	pending := false // a change arrived mid-batch
	for {
		catchUpC := w.gate.catchUpC
		if w.midBatch {
			catchUpC = nil
		}
		select {
		case <-w.gate.outageC:
			if cov.ReportsHealth(p.Name()) {
				// The drop arrived before the sub-daemon's first health report.
				// The map has followed the connection since, so it decides.
				w.gate.release()
				continue
			}
			w.send(w.gate.outage())
		case <-w.gate.steadyC:
			w.send(w.gate.recovery())
		case <-steadyC:
			steadyC = nil
			if wait := w.gate.steadyAfter - cov.HealthyFor(p.Name()); wait > 0 {
				steadyC = time.After(wait)
				continue
			}
			w.gate.told = false
			w.notice(fmt.Sprintf("✅ sub-daemon %s receives events again and has held for %s; it serves %s", p.Name(), w.gate.steadyAfter, w.t))
		case <-catchUpC:
			// Serve the watch again from a fresh read: the sub-daemon then
			// starts from the snapshot the read delivered, and neither of them
			// repeats the other.
			return phaseMoved
		case u, ok := <-stream:
			if !ok {
				if w.ctx.Err() != nil {
					return phaseEnded
				}
				w.midBatch = false
				return w.died(p, "the sub-daemon stopped serving the watch before it was done",
					fmt.Sprintf("⚠️ sub-daemon %s stopped serving %s; polling it through the hub instead", p.Name(), w.t))
			}
			if !w.gate.admit(u, cov.ReportsHealth(p.Name())) {
				continue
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
			changed = cov.Changed()
			if n := cov.Heals(p.Name()); n != w.heals {
				w.heals = n
				w.gate.catchUp()
			}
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
			_, lastEvent, ok := cov.Covered(w.t.Owner, w.t.Repo)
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
