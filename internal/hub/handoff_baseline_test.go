package hub

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/elecnix/gh-monitor/internal/resolver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// prWithHead builds an open PR whose head commit is oid.
func prWithHead(oid string) *monitor.PullRequest {
	return &monitor.PullRequest{
		State:   "OPEN",
		Commits: monitor.CommitNodes{Nodes: []monitor.Commit{mkCommit(oid, nil)}},
	}
}

// statusWithHead encodes the distilled status a seeded baseline carries.
func statusWithHead(t *testing.T, oid string) string {
	t.Helper()
	b, err := json.Marshal(&monitor.PRStatus{
		State:      "OPEN",
		LastCommit: monitor.CommitSummary{Oid: oid, ShortOid: oid},
	})
	require.NoError(t, err)
	return string(b)
}

// TestAFresherBaselineWinsOverAStaleResumeStash pins the continuity contract
// where it broke on 2026-12-04: the stash this daemon held was written while
// the PR was at an older head, the watcher had since been shown the new head
// through the covered sub-daemon path, and the reconnect was reseeded with
// that newer state. Restoring the older stash reported the unchanged head as
// a new commit. The caller's baseline is the watcher's last known state and
// must win.
func TestAFresherBaselineWinsOverAStaleResumeStash(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	stale := statusWithHead(t, "old")
	fresh := statusWithHead(t, "new")
	state := State{
		Version: StateVersion,
		Resumes: []ResumeState{{
			ResumeID: "watcher-1",
			Target:   testHubTarget(),
			Options:  testHubOpts(),
			Baseline: json.RawMessage(stale),
		}},
	}

	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return prWithHead("new"), nil
	}, nil, 20*time.Millisecond, nil)
	t.Cleanup(h.Stop)
	require.NoError(t, h.RestoreState(state))

	opts := testHubOpts()
	opts.ResumeID = "watcher-1"
	opts.Baseline = fresh
	ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), opts)
	t.Cleanup(cancelSub)

	got := collect(ch, 300*time.Millisecond)
	assert.NotContains(t, got, "new-commit",
		"a head the watcher was already shown is not new, whatever an older stash says")
	assert.NotContains(t, got, "first-poll",
		"a watcher reseeded with its last known state resumes, it does not first-poll")
}

// TestAHeadlessBaselineStartsAFreshFirstPoll pins the other half of the
// contract: a baseline that carries no observation (no head sha) is not a
// baseline. Restoring it would diff the first fetch against an empty status
// and report the unchanged head as a new commit; the watch must instead run
// its first poll, which is not an event.
func TestAHeadlessBaselineStartsAFreshFirstPoll(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return prWithHead("new"), nil
	}, nil, 20*time.Millisecond, nil)
	t.Cleanup(h.Stop)

	opts := testHubOpts()
	opts.Baseline = `{"state":"OPEN"}` // decodes, but observed nothing
	ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), opts)
	t.Cleanup(cancelSub)

	got := collect(ch, 300*time.Millisecond)
	assert.Contains(t, got, "first-poll", "a headless baseline must start a first poll")
	assert.NotContains(t, got, "new-commit", "a first poll is not an event")
}

var _ backend.Status = (*monitor.PRStatus)(nil)

// TestARunWatchKeepsItsStashWhenItsConsumerIgnoresTheBaseline pins the kind
// boundary Cite raised on PR #262: the run and repo diff engines are not
// seeded from WatchOptions.Baseline, so a non-empty one there must not
// displace the resume stash. The resumed run watch diffs against the stash
// rather than starting with a first poll.
func TestARunWatchKeepsItsStashWhenItsConsumerIgnoresTheBaseline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	baseline, err := json.Marshal(runFixture("completed", "success"))
	require.NoError(t, err)
	state := State{
		Version: StateVersion,
		Resumes: []ResumeState{{
			ResumeID: "run-watcher",
			Target:   targetOf(backend.KindRun),
			Options:  testHubOpts(),
			Baseline: baseline,
		}},
	}

	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return runFixture("completed", "success"), nil
	}, nil, 20*time.Millisecond, nil)
	t.Cleanup(h.Stop)
	require.NoError(t, h.RestoreState(state))

	opts := testHubOpts()
	opts.ResumeID = "run-watcher"
	opts.Baseline = string(baseline) // a baseline this kind's consumer never applies
	ch, cancelSub := h.Subscribe(ctx, targetOf(backend.KindRun), opts)
	t.Cleanup(cancelSub)

	got := collect(ch, 300*time.Millisecond)
	assert.NotContains(t, got, "first-poll",
		"a resumed run watch resumes from its stash even though its consumer ignores WatchOptions.Baseline")
}

// TestACachedSnapshotDoesNotRaceAFresherBaseline pins the second half of the
// handoff continuity contract: a watch rejoining a restored poller carries a
// baseline newer than the poller's cached snapshot (the watch was served by
// another path in between). Delivering the cache diffs older state against the
// newer baseline and re-reports a head the watcher already saw as a new
// commit. The next fetch is the first observation this subscription needs.
func TestACachedSnapshotDoesNotRaceAFresherBaseline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	old, err := json.Marshal(prWithHead("old"))
	require.NoError(t, err)
	state := State{
		Version: StateVersion,
		Pollers: []PollerState{{
			Identity: monitor.IdentityOf(testHubTarget()),
			Latest:   old,
		}},
	}

	h := New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return prWithHead("new"), nil
	}, nil, 20*time.Millisecond, nil)
	t.Cleanup(h.Stop)
	require.NoError(t, h.RestoreState(state))

	opts := testHubOpts()
	opts.Baseline = statusWithHead(t, "new")
	ch, cancelSub := h.SubscribePR(ctx, testHubTarget(), opts)
	t.Cleanup(cancelSub)

	got := collect(ch, 300*time.Millisecond)
	assert.NotContains(t, got, "new-commit",
		"a cached snapshot older than the watcher's baseline is not a change")
}
