package monitor

import (
	"errors"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/internal/ghcli"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rateLimitAPI returns a fake API whose REST endpoint serves rate_limit with
// the given GraphQL remaining/limit.
func rateLimitAPI(graphqlRemaining, graphqlLimit int) *fakeAPI {
	return &fakeAPI{
		restFunc: func(method, path string, params map[string]string, body interface{}, result interface{}) error {
			if path != "rate_limit" {
				return errors.New("unexpected REST path: " + path)
			}
			rl := rateLimitResponse{}
			rl.Resources.GraphQL.Remaining = graphqlRemaining
			rl.Resources.GraphQL.Limit = graphqlLimit
			rl.Resources.Core.Remaining = 4900
			rl.Resources.Core.Limit = 5000
			rl.Resources.Core.Reset = time.Now().Add(30 * time.Minute).Unix()
			rl.Resources.GraphQL.Reset = time.Now().Add(30 * time.Minute).Unix()
			return assign(result, rl)
		},
	}
}

func TestBudgetGuard_HealthyNoStretch(t *testing.T) {
	svc := &Service{API: rateLimitAPI(4900, 5000)}
	g := NewBudgetGuard(svc, 60*time.Second)

	st := g.Stretch(time.Now())
	assert.False(t, st.Low, "a healthy budget must not stretch")
	assert.Zero(t, st.Extra)
	assert.Equal(t, 4900, st.Remaining)
	assert.Equal(t, 5000, st.Limit)
	// No transition on a healthy first read — nothing to report.
	assert.False(t, st.Changed)
}

func TestBudgetGuard_LowStretches(t *testing.T) {
	svc := &Service{API: rateLimitAPI(300, 5000)} // 6% < 10% threshold
	g := NewBudgetGuard(svc, 60*time.Second)

	st := g.Stretch(time.Now())
	assert.True(t, st.Low, "budget below the threshold must stretch")
	assert.Greater(t, st.Extra, time.Duration(0), "stretch must add delay")
	// Threshold = 500; remaining 300 → deficit 0.4 → extra = 60s*3*0.4 = 72s.
	assert.Equal(t, 72*time.Second, st.Extra)
	assert.True(t, st.Changed, "entering the low state is a transition")
}

func TestBudgetGuard_ExhaustedStretchCapped(t *testing.T) {
	svc := &Service{API: rateLimitAPI(0, 5000)}
	g := NewBudgetGuard(svc, 60*time.Second)

	st := g.Stretch(time.Now())
	assert.True(t, st.Low)
	// deficit = 1 → 180s, within the 300s cap.
	assert.Equal(t, 180*time.Second, st.Extra)
}

func TestBudgetGuard_TransitionTracking(t *testing.T) {
	api := rateLimitAPI(300, 5000)
	svc := &Service{API: api}
	g := NewBudgetGuard(svc, 60*time.Second)
	now := time.Now()

	st := g.Stretch(now)
	require.True(t, st.Changed, "first low read must report the transition")

	st = g.Stretch(now)
	assert.False(t, st.Changed, "a second low read is not a transition")

	// Recovery: swap the served budget back to healthy and advance past the
	// refresh window.
	api.restFunc = func(method, path string, params map[string]string, body interface{}, result interface{}) error {
		rl := rateLimitResponse{}
		rl.Resources.GraphQL.Remaining = 4900
		rl.Resources.GraphQL.Limit = 5000
		return assign(result, rl)
	}
	st = g.Stretch(now.Add(61 * time.Second))
	assert.False(t, st.Low)
	assert.True(t, st.Changed, "recovery must report the transition")
	assert.Zero(t, st.Extra)
}

func TestBudgetGuard_RefreshRateLimited(t *testing.T) {
	// The rate-limit endpoint is read at most once per checkEvery; between
	// refreshes the guard answers from the cache without another REST call.
	calls := 0
	api := &fakeAPI{
		restFunc: func(method, path string, params map[string]string, body interface{}, result interface{}) error {
			calls++
			rl := rateLimitResponse{}
			rl.Resources.GraphQL.Remaining = 300
			rl.Resources.GraphQL.Limit = 5000
			return assign(result, rl)
		},
	}
	svc := &Service{API: api}
	g := NewBudgetGuard(svc, 60*time.Second)
	now := time.Now()

	_, _, ok := g.GraphQLRemaining(now)
	require.True(t, ok)
	_, _, ok = g.GraphQLRemaining(now.Add(5 * time.Second))
	require.True(t, ok)
	assert.Equal(t, 1, calls, "a second read inside checkEvery must use the cache")
}

func TestBudgetGuard_BlindOnRateLimitError(t *testing.T) {
	// When the rate-limit endpoint itself cannot be read, the guard must not
	// guess: no stretch, no transition.
	api := &fakeAPI{restFunc: func(method, path string, params map[string]string, body interface{}, result interface{}) error {
		return errors.New("gh api failed")
	}}
	svc := &Service{API: api}
	g := NewBudgetGuard(svc, 60*time.Second)

	st := g.Stretch(time.Now())
	assert.False(t, st.Low)
	assert.Zero(t, st.Extra)
	assert.False(t, st.Changed)
}

// TestBudgetGuard_HeadersOverrideRateLimitEndpoint reproduces issue #123:
// GET /rate_limit reported used 0 while the X-RateLimit-* headers of a real
// GraphQL call in the same minute read 5000 of 5000. The guard must decide
// from the headers.
func TestBudgetGuard_HeadersOverrideRateLimitEndpoint(t *testing.T) {
	now := time.Now()
	store := ghcli.NewRateLimitStore()
	store.Observe("github.com", ghcli.GraphQLHeaders(0, 5000, now.Add(20*time.Minute)), now)

	g := NewBudgetGuard(&Service{API: rateLimitAPI(5000, 5000)}, 60*time.Second)
	g.UseObserved(store, "github.com")

	remaining, limit, ok := g.GraphQLRemaining(now)
	require.True(t, ok)
	assert.Equal(t, 0, remaining, "the header reading wins over /rate_limit")
	assert.Equal(t, 5000, limit)
	assert.True(t, g.Stretch(now).Low)

	resetAt, exhausted := g.GraphQLExhausted("", now)
	assert.True(t, exhausted)
	_, exhausted = g.GraphQLExhausted("ghe.example.com", now)
	assert.False(t, exhausted, "another host has its own budget")
	assert.Equal(t, now.Add(20*time.Minute).Unix(), resetAt.Unix())
}

// TestBudgetGuard_StaleHeadersFallBackToRateLimitEndpoint: once the reset in
// the last reading has passed, that reading describes a spent window, so the
// guard asks /rate_limit until a new response arrives.
func TestBudgetGuard_StaleHeadersFallBackToRateLimitEndpoint(t *testing.T) {
	now := time.Now()
	store := ghcli.NewRateLimitStore()
	store.Observe("github.com", ghcli.GraphQLHeaders(0, 5000, now.Add(-time.Minute)), now.Add(-10*time.Minute))

	g := NewBudgetGuard(&Service{API: rateLimitAPI(4800, 5000)}, 60*time.Second)
	g.UseObserved(store, "github.com")

	remaining, _, ok := g.GraphQLRemaining(now)
	require.True(t, ok)
	assert.Equal(t, 4800, remaining)
	_, exhausted := g.GraphQLExhausted("", now)
	assert.False(t, exhausted)
}

// TestBudgetGuard_NoRateLimitCallWhileHeadersAreFresh: /rate_limit is the
// last resort, so a fresh header reading answers without calling it.
func TestBudgetGuard_NoRateLimitCallWhileHeadersAreFresh(t *testing.T) {
	now := time.Now()
	store := ghcli.NewRateLimitStore()
	store.Observe("github.com", ghcli.GraphQLHeaders(3000, 5000, now.Add(20*time.Minute)), now)

	api := &fakeAPI{restFunc: func(string, string, map[string]string, interface{}, interface{}) error {
		t.Fatal("GET /rate_limit called although a fresh header reading exists")
		return nil
	}}
	g := NewBudgetGuard(&Service{API: api}, 60*time.Second)
	g.UseObserved(store, "github.com")

	remaining, _, ok := g.GraphQLRemaining(now)
	require.True(t, ok)
	assert.Equal(t, 3000, remaining)
}

// TestBudgetGuard_NilServiceAnswersNothing: a guard built without a service
// has no header store either, and its readers answer ok=false without
// panicking.
func TestBudgetGuard_NilServiceAnswersNothing(t *testing.T) {
	g := NewBudgetGuard(nil, 60*time.Second)
	now := time.Now()
	_, _, ok := g.GraphQLRemaining(now)
	assert.False(t, ok)
	_, exhausted := g.GraphQLExhausted("", now)
	assert.False(t, exhausted)
	assert.Equal(t, BudgetState{}, g.Stretch(now))
}

// TestBudgetGuard_UseObservedWhileStretching runs UseObserved beside Stretch,
// so `go test -race` catches an unguarded read of the store.
func TestBudgetGuard_UseObservedWhileStretching(t *testing.T) {
	g := NewBudgetGuard(nil, 60*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			g.UseObserved(ghcli.NewRateLimitStore(), "github.com")
		}
	}()
	for i := 0; i < 100; i++ {
		g.Stretch(time.Now())
	}
	<-done
}

// rateLimitCounter serves GET /rate_limit with the given core and GraphQL
// remaining counts, both resetting at reset, and counts the calls.
func rateLimitCounter(core, graphql int, reset time.Time, calls *int) *fakeAPI {
	return &fakeAPI{restFunc: func(method, path string, _ map[string]string, _ interface{}, result interface{}) error {
		if path != "rate_limit" {
			return errors.New("unexpected REST path: " + path)
		}
		*calls++
		rl := rateLimitResponse{}
		rl.Resources.Core = RateLimitResource{Limit: 5000, Remaining: core, Reset: reset.Unix()}
		rl.Resources.GraphQL = RateLimitResource{Limit: 5000, Remaining: graphql, Reset: reset.Unix()}
		return assign(result, rl)
	}}
}

func coreHeaders(remaining int, reset time.Time) map[string][]string {
	h := ghcli.GraphQLHeaders(remaining, 5000, reset)
	h.Set("X-RateLimit-Resource", "core")
	return h
}

// TestBudgetGuard_FloorPausesBelowFiveHundredOnEitherBudget: a fresh header
// reading under the floor, on the REST (core) budget or on GraphQL, marks that
// budget low until its reset. At the floor itself, the budget is not low.
func TestBudgetGuard_FloorPausesBelowFiveHundredOnEitherBudget(t *testing.T) {
	now := time.Now()
	reset := now.Add(20 * time.Minute).Truncate(time.Second)
	for _, tc := range []struct {
		name                string
		core, graphql       int
		coreLow, graphqlLow bool
	}{
		{"both ample", 4000, 4000, false, false},
		{"core under the floor", 499, 4000, true, false},
		{"graphql under the floor", 4000, 120, false, true},
		{"both under the floor", 3, 0, true, true},
		{"exactly the floor", 500, 500, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := ghcli.NewRateLimitStore()
			store.Observe("github.com", coreHeaders(tc.core, reset), now)
			store.Observe("github.com", ghcli.GraphQLHeaders(tc.graphql, 5000, reset), now)
			calls := 0
			g := NewBudgetGuard(&Service{API: rateLimitCounter(5000, 5000, reset, &calls)}, time.Minute)
			g.UseObserved(store, "github.com")

			st := g.FloorPause("github.com", now)
			assert.Equal(t, tc.coreLow, st.Core.Low)
			assert.Equal(t, tc.graphqlLow, st.GraphQL.Low)
			for _, r := range []FloorReading{st.Core, st.GraphQL} {
				if r.Low {
					assert.True(t, r.Until.Equal(reset), "low until the reset, got %v", r.Until)
				}
			}
			assert.Zero(t, calls, "fresh headers answer without GET /rate_limit")
		})
	}
}

// TestBudgetGuard_FloorReadsRateLimitAtMostOncePerMinute: without a fresh
// header reading, the floor asks GET /rate_limit, and every caller within the
// same minute shares that one answer.
func TestBudgetGuard_FloorReadsRateLimitAtMostOncePerMinute(t *testing.T) {
	now := time.Now()
	calls := 0
	g := NewBudgetGuard(&Service{API: rateLimitCounter(300, 4000, now.Add(30*time.Minute), &calls)}, time.Minute)
	g.UseObserved(ghcli.NewRateLimitStore(), "github.com")

	for i := 0; i < 40; i++ {
		st := g.FloorPause("github.com", now.Add(time.Duration(i)*time.Second))
		require.True(t, st.Core.Low)
		assert.False(t, st.GraphQL.Low)
	}
	assert.Equal(t, 1, calls, "40 pollers within one minute share one GET /rate_limit")

	g.FloorPause("github.com", now.Add(61*time.Second))
	assert.Equal(t, 2, calls, "the answer is read again after a minute")
}

// TestBudgetGuard_FloorLiftsAtTheReset: once the reset time passes, the
// spent reading no longer describes the window and polling resumes. The
// reset comes 30 s after the reading, so the reading is still fresh when it
// passes: the reset alone lifts the floor.
func TestBudgetGuard_FloorLiftsAtTheReset(t *testing.T) {
	now := time.Now()
	reset := now.Add(30 * time.Second)
	store := ghcli.NewRateLimitStore()
	store.Observe("github.com", coreHeaders(0, reset), now)
	calls := 0
	g := NewBudgetGuard(&Service{API: rateLimitCounter(5000, 5000, now.Add(time.Hour), &calls)}, time.Minute)
	g.UseObserved(store, "github.com")

	require.True(t, g.FloorPause("github.com", now).Core.Low)
	assert.False(t, g.FloorPause("github.com", reset.Add(time.Second)).Core.Low)
}

// TestBudgetGuard_NilGuardNeverPauses: a hub without a guard polls as before.
func TestBudgetGuard_NilGuardNeverPauses(t *testing.T) {
	var g *BudgetGuard
	assert.Equal(t, FloorState{}, g.FloorPause("github.com", time.Now()))
}

// TestBudgetGuard_FloorReadsRateLimitOnceAfterAFailedRead: a failed
// GET /rate_limit must not re-arm the gate. The attempt closes the minute
// for every budget, so two FloorPause calls issue one request, not two per
// call, and answer no floor rather than a guess.
func TestBudgetGuard_FloorReadsRateLimitOnceAfterAFailedRead(t *testing.T) {
	now := time.Now()
	calls := 0
	api := &fakeAPI{restFunc: func(string, string, map[string]string, interface{}, interface{}) error {
		calls++
		return errors.New("rate_limit unavailable")
	}}
	g := NewBudgetGuard(&Service{API: api}, time.Minute)
	g.UseObserved(ghcli.NewRateLimitStore(), "github.com")

	assert.False(t, g.FloorPause("github.com", now).Core.Low)
	assert.False(t, g.FloorPause("github.com", now.Add(10*time.Second)).Core.Low)
	assert.Equal(t, 1, calls, "one failed attempt closes the minute for both budgets")

	g.FloorPause("github.com", now.Add(61*time.Second))
	assert.Equal(t, 2, calls, "the next minute tries again")
}
