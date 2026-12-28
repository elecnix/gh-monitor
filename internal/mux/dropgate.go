package mux

import (
	"fmt"
	"strings"
	"time"

	"github.com/elecnix/gh-monitor/backend"
)

// DefaultSteadyAfter is how long a sub-daemon's event source must hold after
// an announced outage before the watch is told that it recovered.
const DefaultSteadyAfter = 5 * time.Minute

// DefaultCatchUpEvery is the least time between two catch-up reads of one
// watch, so a connection that flaps every few seconds cannot spend the API
// budget. It matches the hub's wake debounce.
const DefaultCatchUpEvery = 30 * time.Second

// brokerSurface is the DegradedSurface a sub-daemon names when it loses the
// connection its events arrive on.
const brokerSurface = "broker"

// dropGate decides what one watch hears about its sub-daemon's connection to
// its event source. A sub-daemon reports every drop, and most heal within a
// second or two, so relaying them turned one flapping connection into a
// notice per drop on every watch (issue #268).
//
// The rules:
//
//   - A drop is held. It is announced once, when nothing has reported the
//     connection back for outageAfter.
//   - After an announced outage, further drops belong to the same episode. The
//     recovery is announced once, when the connection has held for steadyAfter.
//   - The watch reads its target when the connection is back, because the
//     sub-daemon heard nothing in between and the watcher was not told.
//
// Only the broker surface is held. Any other degraded update, such as a failed
// GraphQL read, is relayed at once.
//
// A gate belongs to one watch and outlives the sub-daemon streams that serve
// it. The goroutine that serves the watch is its only user, so it has no lock.
type dropGate struct {
	outageAfter  time.Duration
	steadyAfter  time.Duration
	catchUpEvery time.Duration

	held *backend.Update // the first drop of an episode not announced yet
	back *backend.Update // the latest sign of recovery from an announced outage
	told bool            // the watcher was told of an outage and not of its end

	lastCatchUp time.Time

	// The timers' channels are nil while nothing is pending.
	outageC  <-chan time.Time
	steadyC  <-chan time.Time
	catchUpC <-chan time.Time
}

// newDropGate returns the gate for one watch.
func (s RoutingSource) newDropGate() *dropGate {
	return &dropGate{
		outageAfter:  orDefault(s.OutageAfter, DefaultDegradedGrace),
		steadyAfter:  orDefault(s.SteadyAfter, DefaultSteadyAfter),
		catchUpEvery: orDefault(s.CatchUpEvery, DefaultCatchUpEvery),
	}
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// isBrokerDrop reports whether u is a sub-daemon saying that it lost the
// connection its events arrive on.
func isBrokerDrop(u backend.Update) bool {
	return u.Event.Type == backend.EventDegraded && u.Event.Notice == "" && u.Event.DegradedSurface == brokerSurface
}

// isBrokerRecovery reports whether u says that connection is back. A recovery
// is a notice that carries ✅, the mark every recovery notice has, and it names
// the broker in its surface or its text.
func isBrokerRecovery(u backend.Update) bool {
	return u.Event.Type == backend.EventDegraded && strings.Contains(u.Event.Notice, "✅") &&
		(u.Event.DegradedSurface == brokerSurface || strings.Contains(strings.ToLower(u.Event.Notice), brokerSurface))
}

// admit reports whether u goes to the watcher now, and records what it says
// about the connection. mapped is true when the sub-daemon reports its health
// on its coverage stream: the coverage map then decides, and the same news on
// the watch stream is dropped.
func (g *dropGate) admit(u backend.Update, mapped bool) bool {
	switch {
	case isBrokerDrop(u):
		if !mapped {
			g.dropped(u)
		}
		return false
	case isBrokerRecovery(u):
		if !mapped {
			g.recovered(u)
		}
		return false
	}
	return true
}

func (g *dropGate) dropped(u backend.Update) {
	g.back, g.steadyC = nil, nil
	switch {
	case g.told:
	case g.held == nil:
		g.held = &u
		g.outageC = time.After(g.outageAfter)
	default:
		// A second drop with no recovery between: the sub-daemon does not
		// announce reconnects, or this is a failed retry. The threshold keeps
		// running from the first drop, and a read covers the gap.
		g.catchUp()
	}
}

func (g *dropGate) recovered(u backend.Update) {
	if !g.told && g.held == nil {
		return
	}
	g.held, g.outageC = nil, nil
	if g.told {
		g.back = &u
		g.steadyC = time.After(g.steadyAfter)
	}
	g.catchUp()
}

// catchUp schedules a read of the target, at once or as soon as the spacing
// allows. A read already scheduled covers this one.
func (g *dropGate) catchUp() {
	if g.catchUpC == nil {
		g.catchUpC = time.After(max(0, time.Until(g.lastCatchUp.Add(g.catchUpEvery))))
	}
}

// caughtUp records that the scheduled read is about to run.
func (g *dropGate) caughtUp() {
	g.catchUpC = nil
	g.lastCatchUp = time.Now()
}

// release forgets a held drop without announcing it.
func (g *dropGate) release() {
	g.held, g.outageC = nil, nil
}

// outage returns the notice for a drop that reached the threshold, when
// outageC fires.
func (g *dropGate) outage() backend.Update {
	u := *g.held
	u.Event.DegradedMessage += fmt.Sprintf(" (no recovery reported %s after the drop)", g.outageAfter)
	u.At = time.Now()
	g.held, g.outageC = nil, nil
	g.told = true
	g.catchUp()
	return u
}

// recovery returns the notice that closes an announced outage, when steadyC
// fires.
func (g *dropGate) recovery() backend.Update {
	u := *g.back
	u.At = time.Now()
	g.back, g.steadyC = nil, nil
	g.told = false
	return u
}
