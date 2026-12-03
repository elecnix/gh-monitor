package hub

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/internal/ghcli"
	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/elecnix/gh-monitor/internal/resolver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPoll_RecordsTheThreadPageCost pins that the follow-up pages a fetch
// spent reading older review threads reach the pacer (issue #252). The pacer
// plans each poller on the cost it last recorded, so a poll that cost three
// points must not be planned as a one-point poll.
func TestPoll_RecordsTheThreadPageCost(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	store := ghcli.NewRateLimitStore()
	store.Observe("", ghcli.GraphQLHeaders(5000, 5000, now.Add(time.Hour)), now)
	guard := monitor.NewBudgetGuard(nil, time.Minute)
	guard.UseObserved(store, "github.com")

	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		pr := prFixture(nil)
		pr.RecordThreadPages(2)
		return pr, nil
	}, nil, time.Minute, guard)
	h.now = func() time.Time { return now }
	t.Cleanup(h.Stop)

	p := newPoller(h, resolver.Identity{Owner: "o", Repo: "r", Number: 7}, h.interval)
	p.started = true
	p.fetchOnce()

	cost := math.Float64frombits(p.lastCost.Load())
	require.NotZero(t, cost, "a poll records what it spent")
	assert.Equal(t, monitor.DefaultPaceConfig.PollCost(monitor.TierFull)+2, cost)
}
