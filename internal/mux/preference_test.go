package mux

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/backend/remote"
	"github.com/elecnix/gh-monitor/internal/testrec"
)

// flipPref is a controllable Preference: it answers with whatever flip sets,
// and each change closes the channel the router waits on.
type flipPref struct {
	mu      sync.Mutex
	hub     bool
	changed chan struct{}
}

func newFlipPref(hub bool) *flipPref {
	return &flipPref{hub: hub, changed: make(chan struct{})}
}

func (p *flipPref) Prefer(backend.Target) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hub
}

func (p *flipPref) Changed() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.changed
}

func (p *flipPref) flip(hub bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hub == hub {
		return
	}
	p.hub = hub
	close(p.changed)
	p.changed = make(chan struct{})
}

// TestPreferenceSendsAKindRoutedWatchToTheHub pins the ordering Event Streams
// needs for a sub-daemon without the coverage capability: a live sub-daemon
// serving the target's kind would otherwise take the watch, and the hub —
// where the event stream lives — would never see it.
func TestPreferenceSendsAKindRoutedWatchToTheHub(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	// A sub-daemon with no coverage capability keeps the per-kind routing:
	// every watch on its kinds goes to it unless something outranks it.
	hub := &scriptHub{}
	sub := &subSource{}
	reg := probedRegistry(t, ctx, shortSock(t, "pref.sock"), []backend.Kind{backend.KindPR}, sub)
	reg.SetCoverage(NewCoverageMap(time.Hour, time.Minute))
	pref := newFlipPref(false)
	rs := RoutingSource{Reg: reg, Fallback: hub, SafetyInterval: time.Minute, Pref: pref}

	ch, err := rs.Watch(ctx, covTarget, backend.WatchOptions{ResumeID: "w1"})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for range ch {
		}
	}()
	testrec.Eventually(t, "the sub-daemon serves the watch by kind", func() bool { return sub.watchCalls() == 1 })

	// A second watch, now that the hub outranks the sub-daemon, must go to
	// the hub and never reach the sub-daemon.
	pref.flip(true)
	ch2, err := rs.Watch(ctx, covTarget, backend.WatchOptions{ResumeID: "w2"})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for range ch2 {
		}
	}()
	testrec.Eventually(t, "the hub serves the second watch", func() bool {
		_, cont, _ := hub.counts()
		return cont == 1
	})
	if got := sub.watchCalls(); got != 1 {
		t.Fatalf("a watch the hub outranks must not be handed to the sub-daemon; calls = %d", got)
	}
}

// TestPreferenceMovesACoveredWatchBetweenHubAndSubdaemon pins the recovery
// half of the chain on the coverage-routed path: when the hub's higher wake
// path stops working, the watch moves to the sub-daemon that already carries
// its repository — and back when the higher path recovers.
func TestPreferenceMovesACoveredWatchBetweenHubAndSubdaemon(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rig := newCovRig(t, ctx, time.Hour, func(m *CoverageMap) {
		m.Apply("broker", remote.CoverageEntry{Repo: "o/r", Covered: true, LastEvent: time.Now()})
	})
	pref := newFlipPref(true)
	rig.rs.Pref = pref
	_, seen := rig.watch(t, ctx)

	// Preferred: the hub serves it, even though the repository is covered.
	testrec.Eventually(t, "the hub serves the covered watch while preferred", func() bool {
		_, cont, active := rig.hub.counts()
		return cont >= 1 && active == 1
	})
	if got := rig.sub.watchCalls(); got != 0 {
		t.Fatalf("a preferred watch must not be handed to the sub-daemon; calls = %d", got)
	}

	// The higher path stops working: the watch moves to the sub-daemon.
	pref.flip(false)
	testrec.Eventually(t, "the sub-daemon takes the watch over", func() bool {
		return rig.sub.watchCalls() >= 1
	})
	testrec.Eventually(t, "the hub stops serving it", func() bool {
		_, _, active := rig.hub.counts()
		return active == 0
	})

	// And recovers: back to the hub.
	pref.flip(true)
	testrec.Eventually(t, "the hub takes the watch back", func() bool {
		_, _, active := rig.hub.counts()
		return active == 1
	})
	_ = seen
}

// TestSubdaemonUpdatesAreStampedBroker pins the backend stamp for the
// broker's serving path: an update a sub-daemon did not stamp itself came
// through a webhook, so a log says "broker" rather than leaving it blank. An
// update that already names a backend keeps it.
func TestSubdaemonUpdatesAreStampedBroker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	in := make(chan backend.Update, 2)
	in <- backend.Update{Event: backend.Event{Type: backend.EventAllClear}}
	in <- backend.Update{Event: backend.Event{Type: backend.EventNewCommit}, Backend: backend.BackendEventStreams}
	close(in)

	var got []backend.Update
	for u := range stampSource(ctx, in, "fakebroker") {
		got = append(got, u)
	}
	cancel()

	if len(got) != 2 {
		t.Fatalf("stampSource dropped an update; got %d", len(got))
	}
	if got[0].Source != "fakebroker" || got[0].Backend != backend.BackendBroker {
		t.Fatalf("an unstamped sub-daemon update must read as broker; got source=%q backend=%q", got[0].Source, got[0].Backend)
	}
	if got[1].Backend != backend.BackendEventStreams {
		t.Fatalf("a stamp the sub-daemon set itself must survive; got backend=%q", got[1].Backend)
	}
}

// TestPreferenceFlipDoesNotReviveADeadSubdaemon pins the guard's lifetime: a
// sub-daemon that ended a watch stays out until it reports a new coverage
// epoch, even if the hub preference lapses in between. Clearing the guard on
// a preference flip would hand the watch back to a sub-daemon that had just
// dropped it.
func TestPreferenceFlipDoesNotReviveADeadSubdaemon(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rig := newCovRig(t, ctx, time.Hour, func(m *CoverageMap) {
		m.Apply("broker", remote.CoverageEntry{Repo: "o/r", Covered: true, LastEvent: time.Now()})
	})
	rig.sub.endFirst = true
	pref := newFlipPref(false)
	rig.rs.Pref = pref
	_, seen := rig.watch(t, ctx)

	// The sub-daemon ends its first watch; the hub takes over under the same
	// coverage epoch.
	eventually(t, "the sub-daemon to end its watch", func() bool {
		return rig.sub.watchCalls() >= 1
	})
	eventually(t, "the hub to serve the watch", func() bool {
		_, _, active := rig.hub.counts()
		return active == 1
	})

	// The preference moves to the hub, is observed there, and moves back. The
	// dead sub-daemon must not be asked again: only a new coverage epoch may
	// do that. The pause between the flips lets the watch observe each one;
	// two flips inside one scheduling window coalesce into the placement it
	// already has.
	pref.flip(true)
	time.Sleep(100 * time.Millisecond)
	pref.flip(false)
	time.Sleep(300 * time.Millisecond)
	if got := rig.sub.watchCalls(); got != 1 {
		t.Fatalf("a preference round trip revived a dead sub-daemon; watch calls = %d", got)
	}
	_, _, active := rig.hub.counts()
	if active != 1 {
		t.Fatalf("the hub must keep serving the watch; active = %d", active)
	}
	_ = seen
}
