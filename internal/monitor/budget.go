package monitor

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/elecnix/gh-monitor/internal/ghcli"
)

// BudgetGuard provides advisory awareness of the shared GitHub GraphQL
// budget. GitHub resets the GraphQL quota hourly; when many watchers consume
// it continuously, it exhausts before the reset and stays exhausted because
// consumption is continuous. The guard lets a caller stretch its cadence as
// the GraphQL budget runs low, so the watcher contributes less instead of
// failing wholesale at the boundary.
//
// The guard reads the X-RateLimit-* headers of the latest real GraphQL
// response (see ghcli.RateLimitStore). GET /rate_limit is the last resort,
// used only while no reading covers the current window: that endpoint has
// reported used 0 while the headers of a real call in the same minute read
// 5000 of 5000 (issue #123).
//
// Advisory by design: /rate_limit cannot see secondary rate limits (GitHub
// throttles request rate and concurrency separately from the published
// quota), so a 403 body remains authoritative. The guard only slows cadence;
// it never assumes a healthy-looking quota means a request will succeed.
// Rate-limit errors keep their existing hard backoff path.
type BudgetGuard struct {
	svc *Service

	// checkEvery bounds how often the guard re-reads rate_limit: at most
	// once a minute, shared by every poller in the process.
	checkEvery time.Duration

	// base is the watcher's normal poll interval; the stretch is derived from
	// it so a fast watcher slows proportionally.
	base time.Duration

	// thresholdFraction is the fraction of the GraphQL limit below which the
	// budget counts as low (default 10%: stretch when under a tenth remains).
	thresholdFraction float64

	// maxStretch caps the extra delay a single stretch can add (default
	// maxIdleInterval, matching the idle-backoff ceiling).
	maxStretch time.Duration

	// observed supplies the header readings, for host. Nil means the guard
	// only has /rate_limit.
	observed *ghcli.RateLimitStore
	host     string

	pacer *Pacer

	mu        sync.Mutex
	lastCheck time.Time
	cached    *rateLimitResponse
	wasLow    bool // last known low state, for transition notices
}

// NewBudgetGuard builds a guard reading rate_limit through svc. base is the
// watcher's poll interval (used to scale the stretch); nil svc yields a guard
// that never stretches (safe for tests that do not exercise the budget).
func NewBudgetGuard(svc *Service, base time.Duration) *BudgetGuard {
	g := &BudgetGuard{
		svc:               svc,
		checkEvery:        time.Minute,
		base:              base,
		thresholdFraction: 0.10,
		maxStretch:        maxIdleInterval,
		pacer:             NewPacer(DefaultPaceConfig),
	}
	if svc != nil {
		g.observed = ghcli.Observed
		g.host = "github.com"
	}
	if g.base <= 0 {
		g.base = defaultInterval
	}
	return g
}

// BudgetState is the result of one Stretch call.
type BudgetState struct {
	// Remaining and Limit are the last-known GraphQL budget values (zero when
	// the rate-limit endpoint could not be read).
	Remaining int
	Limit     int

	// Low is true when the advisory budget is below the threshold.
	Low bool

	// Extra is the delay to add to the next poll when Low (zero otherwise).
	Extra time.Duration

	// Changed is true when Low differs from the previous Stretch — a
	// transition into or out of the low state. Callers emit a loud notice on
	// transitions so a stretched cadence is never silently applied or
	// silently lifted.
	Changed bool
}

// Stretch returns the advisory delay adjustment for the next poll. It
// refreshes the cached rate limit at most once per checkEvery; between
// refreshes it answers from the cache. When the rate-limit endpoint itself
// cannot be read, it returns a no-op state (Low=false, Extra=0) — a blind
// guard must not guess.
func (g *BudgetGuard) Stretch(now time.Time) BudgetState {
	st := BudgetState{}
	if g == nil {
		return st
	}
	g.mu.Lock()
	blind := g.svc == nil && g.observed == nil
	g.mu.Unlock()
	if blind {
		return st
	}
	remaining, limit, ok := g.GraphQLRemaining(now)
	if !ok {
		return st
	}
	st.Remaining = remaining
	st.Limit = limit

	threshold := int(float64(limit) * g.thresholdFraction)
	if limit <= 0 {
		return st
	}
	if remaining >= threshold {
		st.Low = false
	} else {
		st.Low = true
		deficit := float64(threshold-remaining) / float64(threshold)
		if deficit > 1 {
			deficit = 1
		}
		st.Extra = time.Duration(float64(g.base) * 3 * deficit)
		if st.Extra > g.maxStretch {
			st.Extra = g.maxStretch
		}
	}

	g.mu.Lock()
	st.Changed = st.Low != g.wasLow
	g.wasLow = st.Low
	g.mu.Unlock()
	return st
}

// Pace returns the poll interval the shared budget allows each of pollers
// pollers that spend cost points per poll on average, and whether it exceeds
// base (the cadence is stretched). Without a current header reading it
// returns base: a blind guard must not guess. See Pacer for the formula.
func (g *BudgetGuard) Pace(now time.Time, base time.Duration, pollers int, cost float64) (time.Duration, bool) {
	if g == nil {
		return base, false
	}
	g.mu.Lock()
	var r ghcli.RateLimitReading
	ok := g.observed != nil
	if ok {
		r, ok = g.currentReading("", now)
	}
	g.mu.Unlock()
	if !ok {
		return base, false
	}
	g.pacer.Observe(r)
	d := g.pacer.Interval(now, r, base, pollers, cost)
	return d, d > base
}

// Spend records points this daemon spent on a poll, so Pace does not count
// them as another consumer's.
func (g *BudgetGuard) Spend(tier QueryTier) {
	if g == nil {
		return
	}
	g.pacer.Spend(g.pacer.cfg.PollCost(tier))
}

// SpendPoints records points one poll spent beyond its tier's base cost, such
// as the follow-up pages that read review threads older than the newest 25
// (issue #252). They are this daemon's spend, not another consumer's.
func (g *BudgetGuard) SpendPoints(points float64) {
	if g == nil || points <= 0 {
		return
	}
	g.pacer.Spend(points)
}

// PollCost estimates the points one poll at tier spends.
func (g *BudgetGuard) PollCost(tier QueryTier) float64 {
	if g == nil {
		return DefaultPaceConfig.CheapTierCost
	}
	return g.pacer.cfg.PollCost(tier)
}

// UseObserved makes the guard read response headers from store, for host,
// in place of the process-wide ghcli.Observed.
func (g *BudgetGuard) UseObserved(store *ghcli.RateLimitStore, host string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.observed = store
	g.host = host
}

// currentReading returns the latest GraphQL header reading for host (the
// guard's own host when empty) while it still describes the current window:
// its reset time is in the future. After the reset the budget has refilled
// and the reading is out of date.
func (g *BudgetGuard) currentReading(host string, now time.Time) (ghcli.RateLimitReading, bool) {
	if host == "" {
		host = g.host
	}
	r, ok := g.observed.Latest(host, "graphql")
	if !ok || r.Reset.IsZero() || !now.Before(r.Reset) {
		return ghcli.RateLimitReading{}, false
	}
	return r, true
}

// GraphQLExhausted reports whether the latest GraphQL response from host (the
// guard's own host when empty) said the budget is spent, and when it resets.
// Each host has its own budget, and a GitHub Enterprise client records its
// readings under its own host. Only header readings count: a guess from
// /rate_limit could send a watcher to REST for nothing.
func (g *BudgetGuard) GraphQLExhausted(host string, now time.Time) (resetAt time.Time, exhausted bool) {
	if g == nil {
		return time.Time{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.currentReading(host, now)
	if !ok || r.Remaining > 0 {
		return time.Time{}, false
	}
	return r.Reset, true
}

// GraphQLResetAt returns the reset of the current GraphQL window from the
// latest header reading, when one describes the current window.
func (g *BudgetGuard) GraphQLResetAt(now time.Time) (time.Time, bool) {
	if g == nil {
		return time.Time{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.currentReading("", now)
	if !ok {
		return time.Time{}, false
	}
	return r.Reset, true
}

// GraphQLRemaining returns the last-known GraphQL remaining/limit. A header
// reading for the current window answers first. Otherwise the guard reads
// GET /rate_limit, at most once per checkEvery. ok=false when neither source
// has an answer (e.g. REST also degraded).
func (g *BudgetGuard) GraphQLRemaining(now time.Time) (remaining, limit int, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r, ok := g.currentReading("", now); ok {
		return r.Remaining, r.Limit, true
	}
	if g.svc == nil {
		return 0, 0, false
	}
	g.refreshRateLimitLocked(now)
	if g.cached == nil {
		return 0, 0, false
	}
	return g.cached.Resources.GraphQL.Remaining, g.cached.Resources.GraphQL.Limit, true
}

// IsQueryCostError reports whether err is a GraphQL resource-limit rejection —
// the signal that the next poll should back off rather than retry at full tier.
func IsQueryCostError(err error) bool {
	var gqlErr *ghcli.GraphQLError
	if errors.As(err, &gqlErr) {
		msg := strings.ToLower(gqlErr.Error())
		return strings.Contains(msg, "resource limits") ||
			(strings.Contains(msg, "query") && strings.Contains(msg, "exceeded"))
	}
	return false
}

// RateFloor is the remaining count, on the REST (core) or the GraphQL budget,
// below which every poller stops. Both budgets belong to the whole account:
// the agents and people who merge, open pull requests and push share them with
// the monitor. A fleet of watchers that polls a budget down to zero locks
// them out until the reset, so the monitor stops first and leaves them this
// much.
const RateFloor = 500

// floorFreshness is how old a header reading may be and still stand for the
// account's budget. Other tools spend the same budget, so an old reading from
// the monitor's own calls can overstate what is left.
const floorFreshness = time.Minute

// FloorReading is one budget's standing against RateFloor.
type FloorReading struct {
	// Low is true while the budget is under RateFloor.
	Low bool
	// Remaining is the budget's last-known remaining count.
	Remaining int
	// Until is the budget's reset, when Low lifts.
	Until time.Time
}

// FloorState is the answer of FloorPause: the REST (core) budget and the
// GraphQL budget, each against RateFloor.
type FloorState struct {
	Core    FloorReading
	GraphQL FloorReading
}

// FloorPause reports, for host (the guard's own host when empty), whether
// the REST budget and the GraphQL budget are under RateFloor, and when each
// resets. A caller makes no read that spends a budget under the floor.
//
// A header reading of the current window, no older than floorFreshness,
// answers first. Without one, the guard reads GET /rate_limit, which no
// budget counts, at most once per checkEvery for every caller together, and
// only for its own host. A budget with neither answer is not low: a blind
// guard must not guess.
func (g *BudgetGuard) FloorPause(host string, now time.Time) FloorState {
	if g == nil {
		return FloorState{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		host = g.host
	}
	read := func(resource string) FloorReading {
		remaining, reset, ok := g.floorReadingLocked(host, resource, now)
		if !ok || remaining >= RateFloor || !now.Before(reset) {
			return FloorReading{}
		}
		return FloorReading{Low: true, Remaining: remaining, Until: reset}
	}
	return FloorState{Core: read("core"), GraphQL: read("graphql")}
}

// floorReadingLocked returns the remaining count and reset of one budget, from
// a fresh header reading or from the shared GET /rate_limit answer. The
// caller holds g.mu.
func (g *BudgetGuard) floorReadingLocked(host, resource string, now time.Time) (int, time.Time, bool) {
	if g.observed != nil {
		r, ok := g.observed.Latest(host, resource)
		if ok && !r.Reset.IsZero() && now.Before(r.Reset) && now.Sub(r.ObservedAt) < floorFreshness {
			return r.Remaining, r.Reset, true
		}
	}
	if g.svc == nil || host != g.host {
		return 0, time.Time{}, false
	}
	g.refreshRateLimitLocked(now)
	if g.cached == nil {
		return 0, time.Time{}, false
	}
	rr := g.cached.Resources.Core
	if resource == "graphql" {
		rr = g.cached.Resources.GraphQL
	}
	if rr.Reset == 0 {
		return 0, time.Time{}, false
	}
	return rr.Remaining, time.Unix(rr.Reset, 0), true
}

// refreshRateLimitLocked reads GET /rate_limit into the cache unless the
// cache is younger than checkEvery. The caller holds g.mu.
func (g *BudgetGuard) refreshRateLimitLocked(now time.Time) {
	if !g.lastCheck.IsZero() && now.Sub(g.lastCheck) < g.checkEvery {
		return
	}
	// The attempt closes the minute even when it fails: a retry would not
	// answer either, and FloorPause asks once per budget.
	g.lastCheck = now
	rl, err := g.svc.fetchRateLimit()
	if err == nil && rl != nil {
		g.cached = rl
	}
}
