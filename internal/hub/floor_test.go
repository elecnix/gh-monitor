package hub

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/internal/ghcli"
	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/elecnix/gh-monitor/internal/resolver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func restHeaders(remaining int, reset time.Time) http.Header {
	h := ghcli.GraphQLHeaders(remaining, 5000, reset)
	h.Set("X-RateLimit-Resource", "core")
	return h
}

// floorHub starts a hub whose budget guard reads store, subscribes to the test
// PR, and counts the fetches the poller makes.
func floorHub(t *testing.T, store *ghcli.RateLimitStore, fetches *int64) (*Hub, <-chan backend.Update) {
	t.Helper()
	guard := monitor.NewBudgetGuard(nil, time.Hour)
	guard.UseObserved(store, "github.com")
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		atomic.AddInt64(fetches, 1)
		return prFixture(nil), nil
	}, nil, time.Hour, guard)
	t.Cleanup(h.Stop)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
	t.Cleanup(cancelSub)
	return h, ch
}

// TestFloor_PausesEveryFetchUntilTheResetThenCatchesUpOnce: with the REST
// budget under the floor, a new watch says it is paused and makes no fetch,
// and a wake does not fetch either. Once a reading from the next window
// arrives, the next wake makes one catch-up read and says polling resumed.
func TestFloor_PausesEveryFetchUntilTheResetThenCatchesUpOnce(t *testing.T) {
	now := time.Now()
	store := ghcli.NewRateLimitStore()
	store.Observe("github.com", restHeaders(120, now.Add(30*time.Minute)), now)
	store.Observe("github.com", ghcli.GraphQLHeaders(4000, 5000, now.Add(30*time.Minute)), now)

	var fetches int64
	h, ch := floorHub(t, store, &fetches)

	got := waitForNotice(t, ch, "polling paused")
	notice, ok := noticeContaining(got, "polling paused")
	require.True(t, ok, "a paused watch must say so, never fall silent")
	assert.Equal(t, monitor.EventDegraded, notice.Event.Type)
	assert.Equal(t, "rate-limit-floor", notice.Event.DegradedSurface)
	assert.Contains(t, notice.Event.Notice, "REST")
	assert.NotEmpty(t, notice.Event.DegradedResetAt)
	assert.Zero(t, atomic.LoadInt64(&fetches), "no fetch while the budget is under the floor")

	require.NoError(t, h.RefreshPR(monitor.IdentityOf(testHubTarget())))
	extra := collectUpdates(ch, 300*time.Millisecond)
	assert.Zero(t, atomic.LoadInt64(&fetches), "a wake does not fetch through the floor")
	_, repeated := noticeContaining(extra, "polling paused")
	assert.False(t, repeated, "the pause is announced once per episode")

	later := time.Now()
	store.Observe("github.com", restHeaders(5000, later.Add(time.Hour)), later)
	require.NoError(t, h.RefreshPR(monitor.IdentityOf(testHubTarget())))
	resumed := waitForNotice(t, ch, "polling resumed")
	resume, ok := noticeContaining(resumed, "polling resumed")
	require.True(t, ok, "the resume is announced")
	assert.Equal(t, notice.Event.DegradedSurface, resume.Event.DegradedSurface)
	resumed = append(resumed, collectUpdates(ch, 300*time.Millisecond)...)
	assert.EqualValues(t, 1, atomic.LoadInt64(&fetches), "one catch-up read after the reset")
	assert.True(t, hasType(resumed, monitor.EventFirstPoll), "the catch-up read is the watch's first poll")
}

// TestFloor_PausedPollersResumeSpreadOverOneInterval: the timer of a paused
// poller is set to the reset plus a random share of its interval, so it
// neither spins nor oversleeps, and the pollers waiting on one reset do not
// all read in the same second after it.
func TestFloor_PausedPollersResumeSpreadOverOneInterval(t *testing.T) {
	now := time.Now()
	reset := now.Add(10 * time.Minute)
	store := ghcli.NewRateLimitStore()
	store.Observe("github.com", restHeaders(10, reset), now)
	guard := monitor.NewBudgetGuard(nil, 5*time.Minute)
	guard.UseObserved(store, "github.com")
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return prFixture(nil), nil
	}, nil, 5*time.Minute, guard)
	t.Cleanup(h.Stop)

	delays := map[time.Duration]bool{}
	for _, p := range addPollers(h, 20, 1) {
		p.fetchOnce()
		d := p.nextDelay()
		assert.GreaterOrEqual(t, d, 9*time.Minute+50*time.Second, "not before the reset")
		assert.Less(t, d, 15*time.Minute, "within one interval after the reset")
		delays[d.Round(time.Second)] = true
	}
	assert.Greater(t, len(delays), 10, "20 pollers resume at different times, not together")
}

// TestPace_ExhaustedBudgetSpreadsTheReadsAfterTheReset: a spent GraphQL
// budget paces every poller to the reset. The pollers must not all fire at
// it: each waits for the reset plus a random share of the interval.
func TestPace_ExhaustedBudgetSpreadsTheReadsAfterTheReset(t *testing.T) {
	now := time.Now()
	reset := now.Add(20 * time.Minute)
	store := ghcli.NewRateLimitStore()
	store.Observe("", ghcli.GraphQLHeaders(0, 5000, reset), now)
	guard := monitor.NewBudgetGuard(nil, 5*time.Minute)
	guard.UseObserved(store, "github.com")
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return prFixture(nil), nil
	}, nil, 5*time.Minute, guard)
	t.Cleanup(h.Stop)

	delays := map[time.Duration]bool{}
	for _, p := range addPollers(h, 20, 1) {
		d := p.nextDelay()
		assert.GreaterOrEqual(t, d, 19*time.Minute+50*time.Second, "not before the reset")
		assert.Less(t, d, 25*time.Minute, "within one interval after the reset")
		delays[d.Round(time.Second)] = true
	}
	assert.Greater(t, len(delays), 10, "20 pollers resume at different times, not together")
}

// TestFloor_GraphQLUnderTheFloorReadsThePROverREST: with only GraphQL under
// the floor, a PR watch leaves GraphQL to the account's other users and reads
// over REST, which still has room, so a merge is still reported.
func TestFloor_GraphQLUnderTheFloorReadsThePROverREST(t *testing.T) {
	now := time.Now()
	store := ghcli.NewRateLimitStore()
	store.Observe("github.com", restHeaders(4000, now.Add(30*time.Minute)), now)
	store.Observe("github.com", ghcli.GraphQLHeaders(300, 5000, now.Add(30*time.Minute)), now)
	guard := monitor.NewBudgetGuard(nil, time.Hour)
	guard.UseObserved(store, "github.com")

	var graphqlCalls, restCalls int64
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		atomic.AddInt64(&graphqlCalls, 1)
		return prFixture(nil), nil
	}, nil, time.Hour, guard, WithRESTFallback(func(context.Context, resolver.Identity, any) (any, error) {
		atomic.AddInt64(&restCalls, 1)
		return mergedPR(), nil
	}))
	t.Cleanup(h.Stop)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
	t.Cleanup(cancelSub)

	got := updatesUntil(t, ch, asyncDeadline, func(u backend.Update) bool { return u.Event.Type == monitor.EventMerged })
	require.True(t, hasType(got, monitor.EventMerged), "the merge is read over REST")
	assert.Zero(t, atomic.LoadInt64(&graphqlCalls), "no GraphQL read under the floor")
	assert.EqualValues(t, 1, atomic.LoadInt64(&restCalls))
	_, paused := noticeContaining(got, "polling paused")
	assert.False(t, paused, "REST has room, so the watch is not paused")
}

// TestWakeDebounce_BurstCostsOneFetchPlusOneTrailing: a CI run posts a burst
// of check events, each waking every poller of the repository. Inside the
// window, the first wake fetches and the rest merge into one trailing fetch
// at the window's end, so the last event is still read.
func TestWakeDebounce_BurstCostsOneFetchPlusOneTrailing(t *testing.T) {
	var fetches int64
	window := 400 * time.Millisecond
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		atomic.AddInt64(&fetches, 1)
		return prFixture(nil), nil
	}, nil, time.Hour, nil, WithWakeDebounce(window))
	t.Cleanup(h.Stop)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
	t.Cleanup(cancelSub)
	require.True(t, hasType(collectUpdates(ch, 200*time.Millisecond), monitor.EventFirstPoll))
	require.EqualValues(t, 1, atomic.LoadInt64(&fetches), "the first poll")

	id := monitor.IdentityOf(testHubTarget())
	for i := 0; i < 10; i++ {
		h.RefreshRepo(id.Owner, id.Repo)
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(window / 4)
	assert.EqualValues(t, 2, atomic.LoadInt64(&fetches), "the burst's first wake fetches at once")

	time.Sleep(window + 200*time.Millisecond)
	assert.EqualValues(t, 3, atomic.LoadInt64(&fetches), "the other nine merge into one trailing fetch")

	time.Sleep(window)
	assert.EqualValues(t, 3, atomic.LoadInt64(&fetches), "no wake, no fetch")
}

// TestSharedPoller_ManyWatchesOnOnePRCostOneFetch: watches on the same PR in
// one daemon share its poller, so a wake costs one read whatever the number
// of watches, and each watch still gets the update.
func TestSharedPoller_ManyWatchesOnOnePRCostOneFetch(t *testing.T) {
	var fetches int64
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		atomic.AddInt64(&fetches, 1)
		return prFixture(nil), nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var chans []<-chan backend.Update
	for i := 0; i < 5; i++ {
		ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
		t.Cleanup(cancelSub)
		chans = append(chans, ch)
	}
	for _, ch := range chans {
		require.True(t, hasType(collectUpdates(ch, 300*time.Millisecond), monitor.EventFirstPoll))
	}
	before := atomic.LoadInt64(&fetches)

	require.NoError(t, h.RefreshPR(monitor.IdentityOf(testHubTarget())))
	time.Sleep(300 * time.Millisecond)
	assert.EqualValues(t, before+1, atomic.LoadInt64(&fetches), "one wake on a PR five watches share costs one read")
}

// TestWakeDebounce_DueTrailingAndAWakeReadOnce: a timer fetch runs past the
// window while a trailing fetch is armed and a wake waits. When the fetch
// returns, both are ready, and the poller must read once, not twice back to
// back. The select between them is random, so the case runs several times.
// The fetch that returns starts at index 2, the timer fetch that held the
// loop, so the gaps after it show whether two fetches ran back to back.
func TestWakeDebounce_DueTrailingAndAWakeReadOnce(t *testing.T) {
	for round := 0; round < 6; round++ {
		window := 400 * time.Millisecond
		var (
			mu     sync.Mutex
			starts []time.Time
		)
		release := make(chan struct{})
		var calls int64
		h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
			n := atomic.AddInt64(&calls, 1)
			mu.Lock()
			starts = append(starts, time.Now())
			mu.Unlock()
			if n == 3 {
				<-release // the timer fetch outlasts the window
			}
			return prFixture(nil), nil
		}, nil, 100*time.Millisecond, nil, WithWakeDebounce(window))
		ctx, cancel := context.WithCancel(context.Background())
		ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
		require.True(t, hasType(collectUpdates(ch, 50*time.Millisecond), monitor.EventFirstPoll))
		id := monitor.IdentityOf(testHubTarget())

		require.NoError(t, h.RefreshPR(id)) // fetch 2, opens the window
		time.Sleep(20 * time.Millisecond)
		require.NoError(t, h.RefreshPR(id)) // arms the trailing fetch
		time.Sleep(window + 100*time.Millisecond)
		require.EqualValues(t, 3, atomic.LoadInt64(&calls), "the timer fetch is running and holds the loop")
		require.NoError(t, h.RefreshPR(id)) // waits beside the due trailing
		time.Sleep(50 * time.Millisecond)
		close(release)
		time.Sleep(window / 2)

		mu.Lock()
		after := append([]time.Time(nil), starts[2:]...)
		mu.Unlock()
		// Timer fetches come about 100 ms apart. The double read starts its
		// second fetch the moment the first returns.
		for i := 1; i < len(after); i++ {
			gap := after[i].Sub(after[i-1])
			assert.GreaterOrEqual(t, gap, 20*time.Millisecond,
				"round %d: fetches %d and %d read back to back", round, i+2, i+3)
		}
		cancelSub()
		cancel()
		h.Stop()
	}
}
