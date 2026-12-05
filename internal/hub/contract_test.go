package hub

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/elecnix/gh-monitor/internal/resolver"
	"github.com/elecnix/gh-monitor/internal/testrec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The contract every wake path must honour: whatever woke the fetch — a timer
// tick, a broker event, or an Event Streams event — the watch sees the same
// updates in the same order, each stamped with the backend that woke it. All
// three paths run the same episode here: the timer is the one a test cannot
// wake by hand, so it runs on a short interval and the episode waits on the
// poller's own lastRefresh rather than on a wake it sent.
// These scenarios are the ones --until watches fire on: ci-all-green,
// new-failing-checks, conflict, new-unresolved-threads, new-general-comments,
// new-commit, merged. The backends themselves are exercised end to end
// elsewhere (the broker in internal/broker, the event stream in
// internal/eventstream); what is pinned here is that the hub does not care
// which of them is talking, and says which one did.

// lifecycleStates is one pull request's life, as the fetches that observe it:
// failing CI, then green, then a conflicting head that carries a comment and
// a review thread, then a new commit, then merged. Every fixture is a state
// the API can actually return — a completed suite, a real thread, a real
// comment — because a payload that cannot occur tests nothing (AGENTS.md).
func lifecycleStates() []*monitor.PullRequest {
	failing := prFixture([]string{"build"})
	green := prPassingFixture("build")
	conflict := prPassingFixture("build")
	conflict.Mergeable = "CONFLICTING"
	// Each later state carries the previous one forward, the way the same
	// pull request accumulates state: a rebuilt fixture would read as the
	// comment being deleted, not posted.
	commented := *conflict
	commented.Comments = monitor.CommentNodes{Nodes: []monitor.Comment{{ID: "c1", Body: "please rebase", CreatedAt: "2026-12-04T00:00:00Z"}}}
	commented.ReviewThreads = monitor.ThreadNodes{Nodes: []monitor.ReviewThread{{
		ID: "t1", Path: "a.go", Line: intPtr(3),
		Comments: monitor.CommentNodes{Nodes: []monitor.Comment{{ID: "c2", Body: "nit", Path: "a.go", Line: intPtr(3), CreatedAt: "2026-12-04T00:01:00Z"}}},
	}}}
	pushed := commented
	pushed.Commits = monitor.CommitNodes{Nodes: []monitor.Commit{mkCommit("bbbbbbb", nil)}}
	merged := pushed
	merged.Merged = true
	return []*monitor.PullRequest{failing, green, conflict, &commented, &pushed, &merged}
}

func intPtr(n int) *int { return &n }

// lifecycleAdvance is what the watch must report as it walks lifecycleStates:
// one entry per state, one fetch per state. The first fetch is the first poll
// and diffs against an empty baseline, so it also reports the failing check.
var lifecycleAdvance = [][]backend.EventType{
	// The first poll diffs against an empty baseline, so the failing check it
	// finds is new on the same fetch.
	{backend.EventFirstPoll, backend.EventNewFailingChecks},
	{backend.EventCIAllGreen},
	{backend.EventConflict},
	{backend.EventNewGeneralComments, backend.EventNewUnresolvedThreads},
	// A pushed head whose checks are already green owes its own ci-all-green:
	// the run on the old head does not vouch for the new one.
	{backend.EventNewCommit, backend.EventCIAllGreen},
	{backend.EventMerged},
}

// runLifecycle drives one hub through lifecycleStates, one state per event in
// lifecycleExpectation, fetching when advance says a fetch is now expected,
// and returns every update the watch delivered before the terminal one.
// advance is the wake path: a broker wake, an Event Streams wake, or waiting
// out the poll interval.
func runLifecycle(t *testing.T, serving string, interval time.Duration, wake func(h *Hub, via string)) []backend.Update {
	t.Helper()
	states := lifecycleStates()
	var n atomic.Int32
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		i := int(n.Load())
		if i >= len(states) {
			i = len(states) - 1
		}
		return states[i], nil
	}, nil, interval, nil)
	t.Cleanup(h.Stop)
	// The daemon names the path serving each watch; the first poll carries
	// it, and the wakes stamp the rest.
	h.SetBackendNamer(func(backend.Target) string { return serving })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
	t.Cleanup(cancelSub)

	var mu sync.Mutex
	var seen []backend.Update
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for u := range ch {
			mu.Lock()
			seen = append(seen, u)
			mu.Unlock()
		}
	}()
	snapshot := func() []backend.Update {
		mu.Lock()
		defer mu.Unlock()
		return append([]backend.Update(nil), seen...)
	}

	// wanted is how many of each event the states walked so far must have
	// produced. Presence alone would read the previous state's conflict as
	// the next state's.
	wanted := map[backend.EventType]int{}
	for _, ty := range lifecycleAdvance[0] {
		wanted[ty]++
	}
	reached := func() bool {
		cur := snapshot()
		for ty, n := range wanted {
			if testrec.CountUpdates(cur, ty) < n {
				return false
			}
		}
		return true
	}
	// lastRefresh is the moment the poller's most recent fetch started. A
	// state is advanced only after a fetch has started at it, so every state
	// is fetched exactly once: a second fetch of one state would report its
	// events again, and the contract is about the sequence, not retries.
	lastRefresh := func() int64 {
		h.mu.Lock()
		p := h.pollers[keyOf(monitor.IdentityOf(testHubTarget()))]
		h.mu.Unlock()
		if p == nil {
			return 0
		}
		return p.lastRefresh.Load()
	}
	require.Eventually(t, reached, 5*time.Second, 2*time.Millisecond, "the first poll must arrive")

	for i := 1; i < len(lifecycleAdvance); i++ {
		for _, ty := range lifecycleAdvance[i] {
			wanted[ty]++
		}
		before := lastRefresh()
		n.Store(int32(i))
		done := make(chan struct{})
		go func() {
			defer close(done)
			// A wake can land while the previous fetch still runs and be
			// dropped; re-wake until the poller fetches the new state,
			// exactly as a retrying caller would.
			if wake == nil {
				return
			}
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
				wake(h, backend.BackendBroker)
				select {
				case <-ctx.Done():
					return
				default:
				}
				if lastRefresh() > before {
					return
				}
			}
		}()
		require.Eventually(t, func() bool { return lastRefresh() > before }, 10*time.Second, 2*time.Millisecond,
			"state %d must be fetched", i)
		require.Eventually(t, reached, 10*time.Second, 2*time.Millisecond, "state %d must produce %s", i, lifecycleAdvance[i])
		<-done
	}

	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the merged update must end the watch")
	}
	mu.Lock()
	defer mu.Unlock()
	return append([]backend.Update(nil), seen...)
}

// typesAndChecks projects an update sequence onto what the contract is about:
// the event kinds and the check names they name. Timestamps, backends and
// statuses are left out, because they are legitimately different per path.
func typesAndChecks(us []backend.Update) []string {
	out := make([]string, len(us))
	for i, u := range us {
		out[i] = string(u.Event.Type)
		if len(u.Event.Checks) > 0 {
			out[i] += ":" + u.Event.Checks[0]
		}
	}
	return out
}

// onlyEventTypes drops the degraded notices that a path may interleave (a
// poller can report a tier change, for instance), keeping the contract
// comparable.
func onlyEventTypes(us []backend.Update) []string {
	out := make([]string, 0, len(us))
	for _, s := range typesAndChecks(us) {
		if s == string(backend.EventDegraded) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// TestBackendContract_EpisodeProducesTheSameSequenceOnEveryWakePath runs one
// pull request episode through all three wake paths — broker events, Event
// Streams events, and the poll timer — and requires the same updates in the
// same order. The only permitted difference is the backend each update names.
func TestBackendContract_EpisodeProducesTheSameSequenceOnEveryWakePath(t *testing.T) {
	polling := runLifecycle(t, backend.BackendPolling, 5*time.Millisecond, nil)
	broker := runLifecycle(t, backend.BackendBroker, time.Hour, func(h *Hub, _ string) {
		h.RefreshRepoVia(backend.BackendBroker, "o", "r")
	})
	streams := runLifecycle(t, backend.BackendEventStreams, time.Hour, func(h *Hub, _ string) {
		require.NoError(t, h.RefreshVia(backend.BackendEventStreams, monitor.IdentityOf(testHubTarget())))
	})

	assert.Equal(t, onlyEventTypes(polling), onlyEventTypes(streams),
		"the same episode must read the same whichever wake path served it")
	assert.Equal(t, onlyEventTypes(broker), onlyEventTypes(streams),
		"the same episode must read the same whichever wake path served it")
	assert.Equal(t, []string{"first-poll", "new-failing-checks:build", "ci-all-green", "conflict",
		"new-unresolved-threads", "new-general-comments", "new-commit", "ci-all-green", "merged"},
		onlyEventTypes(streams),
		"the episode must report every --until class the transition produced (%v vs %v)", onlyEventTypes(broker), onlyEventTypes(streams))

	// The first poll is the fetch Subscribe runs when it attaches the
	// poller: no event woke it, yet it names the path that serves the watch.
	for _, u := range broker[:1] {
		assert.Equal(t, backend.BackendBroker, u.Backend)
	}
	for _, u := range streams[:1] {
		assert.Equal(t, backend.BackendEventStreams, u.Backend)
	}
	for _, u := range broker[1:] {
		assert.Equal(t, backend.BackendBroker, u.Backend, "a broker-woken fetch stamps its updates broker")
	}
	for _, u := range streams[1:] {
		assert.Equal(t, backend.BackendEventStreams, u.Backend, "an event-stream-woken fetch stamps its updates event-streams")
	}
	for _, u := range polling {
		assert.Equal(t, backend.BackendPolling, u.Backend, "a timer fetch stamps its updates polling")
	}
}

// TestBackendContract_FirstPollIsTheSameOnEveryWakePath pins the first-poll
// semantics: one first-poll update, before any delta, whatever the backend —
// it is what the watch's first line and its baseline come from.
func TestBackendContract_FirstPollIsTheSameOnEveryWakePath(t *testing.T) {
	polling := runLifecycle(t, backend.BackendPolling, 5*time.Millisecond, nil)
	broker := runLifecycle(t, backend.BackendBroker, time.Hour, func(h *Hub, _ string) {
		h.RefreshRepoVia(backend.BackendBroker, "o", "r")
	})
	streams := runLifecycle(t, backend.BackendEventStreams, time.Hour, func(h *Hub, _ string) {
		require.NoError(t, h.RefreshVia(backend.BackendEventStreams, monitor.IdentityOf(testHubTarget())))
	})
	require.NotEmpty(t, polling)
	require.NotEmpty(t, broker)
	require.NotEmpty(t, streams)
	assert.Equal(t, backend.EventFirstPoll, polling[0].Event.Type)
	assert.Equal(t, backend.EventFirstPoll, broker[0].Event.Type)
	assert.Equal(t, backend.EventFirstPoll, streams[0].Event.Type)
	assert.Equal(t, 1, testrec.CountUpdates(broker, backend.EventFirstPoll))
	assert.Equal(t, 1, testrec.CountUpdates(streams, backend.EventFirstPoll))
	assert.Equal(t, broker[0].Event.PollMode, streams[0].Event.PollMode,
		"the first-poll text must not depend on the wake path")
}

// TestWatchObserverSeesEveryPollerStartAndStop pins the edge a per-target
// backend hangs its streams on.
func TestWatchObserverSeesEveryPollerStartAndStop(t *testing.T) {
	type edge struct {
		id       resolver.Identity
		watching bool
	}
	var mu sync.Mutex
	var edges []edge
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return prFixture(nil), nil
	}, nil, time.Hour, nil)
	h.SetWatchObserver(func(id resolver.Identity, watching bool) {
		mu.Lock()
		edges = append(edges, edge{id: id, watching: watching})
		mu.Unlock()
	})
	t.Cleanup(h.Stop)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	_, cancelSub := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(edges) == 1 && edges[0].watching
	}, 5*time.Second, time.Millisecond)
	cancelSub()
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(edges) == 2 && !edges[1].watching
	}, 5*time.Second, time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "o", edges[0].id.Owner)
	assert.Equal(t, 7, edges[0].id.Number)
}

// TestSecondWatcherJoinsOnTheServingPath pins the backlog handoff: a
// subscriber that attaches to a running poller is given the last snapshot,
// and that snapshot must name the path serving the watch rather than the path
// that happened to run the last fetch. A watch joining an event-driven PR
// that read "polling" would be told the wrong thing about its own wake path.
func TestSecondWatcherJoinsOnTheServingPath(t *testing.T) {
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return prFixture(nil), nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)
	h.SetBackendNamer(func(backend.Target) string { return backend.BackendEventStreams })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch1, cancel1 := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
	t.Cleanup(cancel1)
	require.Eventually(t, func() bool { return len(collect(ch1, 10*time.Millisecond)) > 0 }, 5*time.Second, time.Millisecond)

	ch2, cancel2 := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
	t.Cleanup(cancel2)
	var second []backend.Update
	require.Eventually(t, func() bool {
		select {
		case u := <-ch2:
			second = append(second, u)
			return u.Event.Type == backend.EventFirstPoll
		case <-time.After(10 * time.Millisecond):
			return false
		}
	}, 5*time.Second, time.Millisecond)
	assert.Equal(t, backend.BackendEventStreams, second[0].Backend,
		"the backlog a second watcher joins must name the path serving the watch")
}
