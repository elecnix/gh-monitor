package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/elecnix/gh-monitor/internal/resolver"
)

// floodNotices is more notices than the subscriber's buffers hold while its
// consumer is not reading, so a lossy fan-out would drop some of them.
const floodNotices = 40

// drainUntilQuiet reads ch until no update arrives for quiet.
func drainUntilQuiet(t *testing.T, ch <-chan backend.Update, quiet time.Duration) []backend.Update {
	t.Helper()
	var got []backend.Update
	deadline := time.After(10 * time.Second)
	for {
		select {
		case u, ok := <-ch:
			if !ok {
				return got
			}
			got = append(got, u)
		case <-time.After(quiet):
			return got
		case <-deadline:
			t.Fatal("the subscription never went quiet")
		}
	}
}

// TestPoller_SlowConsumerStillReceivesEveryDegradedNotice covers issue #264.
// A consumer that is not reading fills its buffers, and a fetch fails while
// they are full. The degradation ledger announces an episode once, so a
// notice dropped then is never sent again and the blind window stays
// undeclared. The consumer must receive the declaration exactly once when it
// reads again, then the recovery exactly once, before the snapshot that
// follows it.
func TestPoller_SlowConsumerStillReceivesEveryDegradedNotice(t *testing.T) {
	var failing atomic.Bool
	var recovered atomic.Bool
	var calls atomic.Int32
	h := New(func(ctx context.Context, _ resolver.Identity, _ monitor.QueryTier) (any, error) {
		calls.Add(1)
		if failing.Load() {
			return nil, errors.New("gh api failed: exit status 1")
		}
		if recovered.Load() {
			// A new head, so the snapshot after the recovery is news.
			return &monitor.PullRequest{
				State:   "OPEN",
				Commits: monitor.CommitNodes{Nodes: []monitor.Commit{mkCommit("bbbbbbb", nil)}},
			}, nil
		}
		return prFixture(nil), nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), testHubOpts())
	t.Cleanup(cancelSub)
	id := monitor.IdentityOf(testHubTarget())

	// The first fetch succeeds, so the failure below opens a blind window.
	require.Eventually(t, func() bool { return calls.Load() >= 1 },
		asyncDeadline, 5*time.Millisecond, "the first fetch must run")
	_ = drainUntilQuiet(t, ch, 100*time.Millisecond)

	// The consumer stops reading. Fill its buffers, then fail twice with the
	// same error: the second failure is the same episode and announces
	// nothing, so only the first can declare the window.
	for i := 0; i < floodNotices; i++ {
		h.BroadcastNotice(fmt.Sprintf("flood %d", i))
	}
	failing.Store(true)
	for want := int32(2); want <= 3; want++ {
		require.NoError(t, h.RefreshPR(id))
		require.Eventually(t, func() bool { return calls.Load() >= want },
			asyncDeadline, 5*time.Millisecond, "failing fetch %d must run", want)
	}

	got := drainUntilQuiet(t, ch, 300*time.Millisecond)
	var floods, declarations int
	for _, u := range got {
		switch {
		case strings.HasPrefix(u.Event.Notice, "flood "):
			floods++
		case u.Event.Type == monitor.EventDegraded && u.Event.DegradedSurface != "":
			declarations++
			assert.Equal(t, backend.SourceHub, u.Source, "a notice names the hub as its source")
		}
	}
	assert.Equal(t, floodNotices, floods, "no notice may be dropped while the consumer is slow")
	assert.Equal(t, 1, declarations,
		"the blind window must be declared exactly once, even though the consumer was not reading when it opened")

	// The consumer stops reading again. The recovery must not be lost either,
	// and it must reach the consumer before the snapshot it precedes.
	for i := 0; i < floodNotices; i++ {
		h.BroadcastNotice(fmt.Sprintf("flood %d", i))
	}
	failing.Store(false)
	recovered.Store(true)
	require.NoError(t, h.RefreshPR(id))
	require.Eventually(t, func() bool { return calls.Load() >= 4 },
		asyncDeadline, 5*time.Millisecond, "the recovering fetch must run")

	got = drainUntilQuiet(t, ch, 300*time.Millisecond)
	floods = 0
	recoveryAt, snapshotAt := -1, -1
	recoveries := 0
	for i, u := range got {
		switch {
		case strings.HasPrefix(u.Event.Notice, "flood "):
			floods++
		case u.Event.Type == monitor.EventDegraded && strings.Contains(u.Event.Notice, "recovered"):
			recoveries++
			recoveryAt = i
			assert.NotEmpty(t, u.Event.DegradedFrom, "the recovery declares where the window opened")
		case u.Event.Type != monitor.EventDegraded && snapshotAt < 0:
			snapshotAt = i
		}
	}
	assert.Equal(t, floodNotices, floods, "no notice may be dropped while the consumer is slow")
	assert.Equal(t, 1, recoveries, "the recovery must be announced exactly once")
	require.GreaterOrEqual(t, snapshotAt, 0, "the new head must be reported")
	assert.Less(t, recoveryAt, snapshotAt, "the recovery must precede the snapshot that follows it")
}
