// Package testrec provides a concurrency-safe recorder for the observations
// a test collects from a callback.
//
// It exists so the tests that watch a callback — a hub's fetch observer, a
// router's failover observer — do not each write the same "a mutex, a slice,
// an append, and a copy-on-read accessor" helper. The recorder is generic
// over the observation type, so each test still names its own shape.
//
// It lives in its own package so several packages' test suites can share it
// without an import cycle, the same reason internal/mux/muxtest exists.
package testrec

import (
	"sync"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
)

// Eventually polls cond until it holds, failing the test after a generous
// timeout. It is the one wait several test suites need — a watcher's
// transitions are asynchronous by design — so it lives here rather than being
// copied into each suite's own file.
func Eventually(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// CountUpdates counts the updates of one event type. The contract and routing
// tests both ask "how many times did this event arrive?", and one counting
// rule keeps their answers comparable.
func CountUpdates(us []backend.Update, ty backend.EventType) int {
	n := 0
	for _, u := range us {
		if u.Event.Type == ty {
			n++
		}
	}
	return n
}

// Recorder collects observations in the order they arrive. It is safe for
// concurrent use: several pollers or several watches report at once.
//
// A Recorder holds a mutex, so it is used through a pointer: a test that
// embeds one embeds a *Recorder.
type Recorder[T any] struct {
	mu    sync.Mutex
	items []T
}

// Add records one observation.
func (r *Recorder[T]) Add(item T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, item)
}

// All returns the recorded observations, oldest first. The caller gets its
// own copy, so it can read it while more observations arrive.
func (r *Recorder[T]) All() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]T(nil), r.items...)
}

// Len returns how many observations have been recorded.
func (r *Recorder[T]) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.items)
}

// New returns a recorder and the callback that feeds it.
//
// The callback takes the arguments the watched callback takes and turns
// them into an observation with build. Five arguments is what the widest
// watched callback needs: a hub fetch observer gets the target, the tier,
// whether the read changed anything, the backend that woke it, and when. A test hands the callback straight
// to the thing it watches, so it never writes a one-line wrapper of its
// own — and two tests that watch different callbacks do not write the
// same wrapper twice.
func New[T any, A, B, C, D any](build func(A, B, C, D) T) (*Recorder[T], func(A, B, C, D)) {
	r, feed := New5(func(a A, b B, c C, d D, _ struct{}) T { return build(a, b, c, d) })
	return r, func(a A, b B, c C, d D) { feed(a, b, c, d, struct{}{}) }
}

// New5 is New for a watched callback that takes five arguments: a hub fetch
// observer gets the target, the tier, whether the read changed anything, the
// backend that woke it, and when.
func New5[T any, A, B, C, D, E any](build func(A, B, C, D, E) T) (*Recorder[T], func(A, B, C, D, E)) {
	r := &Recorder[T]{}
	return r, func(a A, b B, c C, d D, e E) {
		r.Add(build(a, b, c, d, e))
	}
}
