package hub

import (
	"context"
	"net/http"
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
	_, ok = noticeContaining(resumed, "polling resumed")
	require.True(t, ok, "the resume is announced")
	resumed = append(resumed, collectUpdates(ch, 300*time.Millisecond)...)
	assert.EqualValues(t, 1, atomic.LoadInt64(&fetches), "one catch-up read after the reset")
	assert.True(t, hasType(resumed, monitor.EventFirstPoll), "the catch-up read is the watch's first poll")
}

// TestFloor_PausedPollerWaitsForTheReset: the timer of a paused poller is set
// to the reset, not to its interval, so it neither spins nor oversleeps.
func TestFloor_PausedPollerWaitsForTheReset(t *testing.T) {
	now := time.Now()
	store := ghcli.NewRateLimitStore()
	store.Observe("github.com", restHeaders(10, now.Add(10*time.Minute)), now)
	guard := monitor.NewBudgetGuard(nil, time.Hour)
	guard.UseObserved(store, "github.com")
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return prFixture(nil), nil
	}, nil, time.Hour, guard)
	t.Cleanup(h.Stop)
	p := addPollers(h, 1, 1)[0]

	p.fetchOnce()
	d := p.nextDelay()
	assert.Greater(t, d, 9*time.Minute)
	assert.LessOrEqual(t, d, 11*time.Minute)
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
