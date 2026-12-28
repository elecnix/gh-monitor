package hub

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/elecnix/gh-monitor/internal/resolver"
)

// TestHub_BrokerFlappingTellsNobodyAndLosesNothing covers issue #268. The
// connection dropping and coming back is not a notice, however often it
// happens. The silence is only honest if nothing is missed, so a change made
// while the connection was down must arrive after the reconnect, with the
// timer paused and no event to wake the watch.
func TestHub_BrokerFlappingTellsNobodyAndLosesNothing(t *testing.T) {
	var fetches atomic.Int64
	var moved atomic.Bool
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		fetches.Add(1)
		if moved.Load() {
			return &monitor.PullRequest{
				State:   "OPEN",
				Commits: monitor.CommitNodes{Nodes: []monitor.Commit{mkCommit("bbbbbbb", nil)}},
			}, nil
		}
		return prFixture(nil), nil
	}, nil, time.Hour, nil, WithPauseWhenBrokerHealthy(true), WithWakeDebounce(30*time.Millisecond))
	t.Cleanup(h.Stop)
	h.SetBrokerCoverage(coverAll{})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
	t.Cleanup(cancelSub)
	_ = collect(ch, 100*time.Millisecond) // the first poll

	h.SetBrokerHealth(true)
	settled := fetches.Load()
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, settled, fetches.Load(), "the first connect follows the first poll, so it reads nothing again")

	for i := 0; i < 20; i++ {
		h.SetBrokerHealth(false)
		h.SetBrokerHealth(true)
	}
	assert.NotContains(t, collect(ch, 150*time.Millisecond), string(monitor.EventDegraded),
		"a drop that heals wakes nobody")

	// A drop whose immediate read sees nothing, then a push, then the reconnect.
	before := fetches.Load()
	h.SetBrokerHealth(false)
	require.Eventually(t, func() bool { return fetches.Load() > before }, asyncDeadline, time.Millisecond,
		"losing the connection reads the target at once")
	moved.Store(true)
	h.SetBrokerHealth(true)
	got := collect(ch, 300*time.Millisecond)
	assert.Equal(t, 1, strings.Count(strings.Join(got, " "), string(monitor.EventNewCommit)),
		"a push made during the drop arrives once, after the reconnect; got %v", got)
	assert.NotContains(t, got, string(monitor.EventDegraded))
}

// TestHub_ReconnectReadsOnlyCoveredTargets: a repository the broker does not
// carry missed no event, so a reconnect costs it no request.
func TestHub_ReconnectReadsOnlyCoveredTargets(t *testing.T) {
	var fetches atomic.Int64
	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		fetches.Add(1)
		return prFixture(nil), nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)
	h.SetBrokerHealth(true)
	h.SetBrokerHealth(false)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
	t.Cleanup(cancelSub)
	_ = collect(ch, 100*time.Millisecond)

	before := fetches.Load()
	h.SetBrokerHealth(true)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, before, fetches.Load())
}
