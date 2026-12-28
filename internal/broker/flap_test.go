package broker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// timerSet stands in for the watcher's clock timers. The test fires the
// newest live one by hand, and learns the delay it was armed with.
type timerSet struct {
	mu   sync.Mutex
	live []*armedTimer
}

type armedTimer struct {
	delay time.Duration
	fn    func()
}

func (s *timerSet) start(d time.Duration, fn func()) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := &armedTimer{delay: d, fn: fn}
	s.live = append(s.live, a)
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, x := range s.live {
			if x == a {
				s.live = append(s.live[:i], s.live[i+1:]...)
				return
			}
		}
	}
}

// armed reports how many live timers were armed with delay d.
func (s *timerSet) armed(d time.Duration) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, a := range s.live {
		if a.delay == d {
			n++
		}
	}
	return n
}

// fire runs and removes the live timers armed with delay d.
func (s *timerSet) fire(d time.Duration) {
	s.mu.Lock()
	var due []*armedTimer
	var rest []*armedTimer
	for _, a := range s.live {
		if a.delay == d {
			due = append(due, a)
		} else {
			rest = append(rest, a)
		}
	}
	s.live = rest
	s.mu.Unlock()
	for _, a := range due {
		a.fn()
	}
}

// flapRig drives a Watcher whose connection the test opens and drops.
type flapRig struct {
	t      *testing.T
	timers *timerSet
	log    *transitionLog
	mu     sync.Mutex
	up     bool
	drop   chan struct{}
}

const (
	flapOutage = 2 * time.Minute
	flapStable = 5 * time.Minute
)

func newFlapRig(t *testing.T) *flapRig {
	t.Helper()
	r := &flapRig{t: t, timers: &timerSet{}, log: &transitionLog{}, up: true, drop: make(chan struct{})}
	w := &Watcher{
		initialBackoff: time.Millisecond,
		maxBackoff:     time.Millisecond,
		outageAfter:    flapOutage,
		stableAfter:    flapStable,
		startTimer:     r.timers.start,
	}
	w.OnTransition = r.log.record
	w.connect = func(ctx context.Context, _ Config, onConnect func(), _ func(Event)) error {
		r.mu.Lock()
		up := r.up
		r.mu.Unlock()
		if !up {
			return errors.New("connect: refused")
		}
		onConnect()
		select {
		case <-r.drop:
			return errors.New("connection lost: websocket: close 1005 (no status)")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = w.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, func() bool { return r.log.count(TransitionHealthy) == 1 }, "first connect")
	return r
}

// down drops the connection and keeps it down.
func (r *flapRig) down() {
	r.t.Helper()
	r.mu.Lock()
	r.up = false
	r.mu.Unlock()
	n := r.log.count(TransitionDegraded)
	r.drop <- struct{}{}
	waitFor(r.t, func() bool { return r.log.count(TransitionDegraded) > n }, "drop recorded")
}

// restore lets the connection come back.
func (r *flapRig) restore() {
	r.t.Helper()
	n := r.log.count(TransitionHealthy)
	r.mu.Lock()
	r.up = true
	r.mu.Unlock()
	waitFor(r.t, func() bool { return r.log.count(TransitionHealthy) > n }, "reconnected")
}

func (r *flapRig) notices() (outages, recoveries int) {
	return r.log.count(TransitionOutage), r.log.count(TransitionRecovered)
}

// TestWatcher_ShortDropsRaiseNoNotice: any number of drops that each heal
// before the threshold raise nothing, and leave no threshold timer armed.
func TestWatcher_ShortDropsRaiseNoNotice(t *testing.T) {
	r := newFlapRig(t)
	for i := 0; i < 20; i++ {
		r.down()
		r.restore()
	}
	waitFor(t, func() bool { return r.timers.armed(flapOutage) == 0 }, "threshold disarmed")
	outages, recoveries := r.notices()
	assert.Zero(t, outages)
	assert.Zero(t, recoveries)
}

// TestWatcher_FlappingAfterAnOutageIsOneNotice: once an outage was raised,
// a connection that keeps coming back and dropping stays the same episode.
// The recovery is raised once, when the connection has held.
func TestWatcher_FlappingAfterAnOutageIsOneNotice(t *testing.T) {
	r := newFlapRig(t)
	r.down()
	r.timers.fire(flapOutage)
	for i := 0; i < 10; i++ {
		r.restore()
		r.down()
		r.timers.fire(flapOutage) // a long drop inside the same episode
	}
	outages, recoveries := r.notices()
	assert.Equal(t, 1, outages, "one episode, one outage notice")
	assert.Zero(t, recoveries, "a connection that drops again has not recovered")

	r.restore()
	waitFor(t, func() bool { return r.timers.armed(flapStable) == 1 }, "waiting for the connection to hold")
	r.timers.fire(flapStable)
	outages, recoveries = r.notices()
	assert.Equal(t, 1, outages)
	require.Equal(t, 1, recoveries, "the connection held, so the episode closes once")

	// The next long outage is news again.
	r.down()
	r.timers.fire(flapOutage)
	outages, _ = r.notices()
	assert.Equal(t, 2, outages)
}

// TestWatcher_OutageCarriesItsCause: the outage is now the first thing a
// reader hears about a drop, so it says what broke.
func TestWatcher_OutageCarriesItsCause(t *testing.T) {
	r := newFlapRig(t)
	r.down()
	r.timers.fire(flapOutage)
	for _, tr := range r.log.snapshot() {
		if tr.Kind == TransitionOutage {
			require.Error(t, tr.Err)
			return
		}
	}
	t.Fatal("no outage raised")
}
