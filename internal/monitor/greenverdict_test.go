package monitor

import (
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/internal/prefs"
	"github.com/elecnix/gh-monitor/internal/resolver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The green verdict must rest on checks the watch saw pass, on a head commit
// it had already read (issue #239). A check that a rerun or a push removed
// from the rollup is neither failing nor pending, and before this fix that
// absence read as a pass.

// mkRun builds one check run in a state GitHub actually reports.
func mkRun(name, status, conclusion string) CheckRun {
	return CheckRun{Name: name, Status: status, Conclusion: conclusion}
}

func passed(name string) CheckRun  { return mkRun(name, "COMPLETED", "SUCCESS") }
func failed(name string) CheckRun  { return mkRun(name, "COMPLETED", "FAILURE") }
func running(name string) CheckRun { return mkRun(name, "IN_PROGRESS", "") }

// mkChecksPR builds an open PR whose head commit oid carries one completed
// Actions suite holding runs. With no runs it has no suite at all: that is
// what GitHub reports for a commit whose check suites do not exist yet.
func mkChecksPR(oid string, runs ...CheckRun) *PullRequest {
	commit := mkCommit(oid, nil)
	if len(runs) == 0 {
		commit.Commit.CheckSuites = SuiteNodes{}
	} else {
		suite := &commit.Commit.CheckSuites.Nodes[0]
		suite.CheckRuns = RunNodes{Nodes: runs}
		suite.Conclusion = ""
		for _, r := range runs {
			if r.Status != "COMPLETED" {
				suite.Status = "IN_PROGRESS"
			}
		}
	}
	return &PullRequest{State: "OPEN", Commits: CommitNodes{Nodes: []Commit{commit}}}
}

var greenReadAt = time.Date(2026, 11, 27, 9, 45, 37, 0, time.UTC)

func greenOpts() RunOptions {
	return RunOptions{
		Identity: resolver.Identity{Owner: "o", Repo: "r", Number: 190},
		Prefs:    prefs.DefaultPreferences(),
		Now:      func() time.Time { return greenReadAt },
	}
}

// consumePolls feeds each payload to one consumer, in order, and returns the
// updates of each poll after the first.
func consumePolls(t *testing.T, polls ...*PullRequest) [][]backend.Update {
	t.Helper()
	c := NewPRConsumer(greenOpts())
	var out [][]backend.Update
	for i, pr := range polls {
		var got []backend.Update
		c.Consume(Snapshot(pr, SnapshotOptions{}), func(u backend.Update) { got = append(got, u) })
		if i > 0 {
			out = append(out, got)
		}
	}
	return out
}

func greenIn(updates []backend.Update) *backend.Update {
	for i := range updates {
		if updates[i].Event.Type == EventCIAllGreen {
			return &updates[i]
		}
	}
	return nil
}

func TestGreenVerdict_VanishedCheckIsNotAPass(t *testing.T) {
	polls := consumePolls(t,
		mkChecksPR("2b0aa6e1", passed("build"), failed("cite")),
		// `gh run rerun --failed` removed cite's run; the new one is not created yet.
		mkChecksPR("2b0aa6e1", passed("build")),
		mkChecksPR("2b0aa6e1", passed("build"), running("cite")),
		mkChecksPR("2b0aa6e1", passed("build"), passed("cite")),
	)
	assert.Nil(t, greenIn(polls[0]), "a check that vanished must not read as passed")
	assert.Nil(t, greenIn(polls[1]), "cite is back and still running")
	g := greenIn(polls[2])
	require.NotNil(t, g, "green once cite reports a pass")
	assert.Equal(t, []string{"build", "cite"}, g.Event.PassedChecks)
}

func TestGreenVerdict_VanishedCheckThatReturnsPassedStillGoesGreen(t *testing.T) {
	// The rerun finished between two polls: the watch never saw cite pending.
	polls := consumePolls(t,
		mkChecksPR("2b0aa6e1", passed("build"), failed("cite")),
		mkChecksPR("2b0aa6e1", passed("build")),
		mkChecksPR("2b0aa6e1", passed("build"), passed("cite")),
	)
	assert.Nil(t, greenIn(polls[0]))
	require.NotNil(t, greenIn(polls[1]), "the green withheld for the missing check arrives once it passes")
}

func TestGreenVerdict_EmptyRollupIsNotAPass(t *testing.T) {
	polls := consumePolls(t,
		mkChecksPR("aaaa1111", running("build")),
		mkChecksPR("aaaa1111"),
		mkChecksPR("aaaa1111", passed("build")),
	)
	assert.Nil(t, greenIn(polls[0]), "a rollup with no checks at all is not green")
	require.NotNil(t, greenIn(polls[1]))
}

func TestGreenVerdict_NotInTheSamePollAsAPush(t *testing.T) {
	// The verdict belongs to the commit it was computed on. A poll that is the
	// first to read a new head reports new-commit, not a green for that head.
	polls := consumePolls(t,
		mkChecksPR("aaaa1111", passed("build"), failed("cite")),
		mkChecksPR("bbbb2222", passed("build"), passed("cite")),
		mkChecksPR("bbbb2222", passed("build"), passed("cite")),
	)
	types := func(us []backend.Update) []backend.EventType {
		var ts []backend.EventType
		for _, u := range us {
			ts = append(ts, u.Event.Type)
		}
		return ts
	}
	assert.Contains(t, types(polls[0]), EventNewCommit)
	assert.Nil(t, greenIn(polls[0]), "no green in the same breath as a push")
	g := greenIn(polls[1])
	require.NotNil(t, g, "green on the next read of the same head")
	require.NotNil(t, g.Event.Commit)
	assert.Equal(t, "bbbb2222", g.Event.Commit.Oid)
}

func TestGreenVerdict_OrdinaryGreenNamesChecksCommitAndReadTime(t *testing.T) {
	polls := consumePolls(t,
		mkChecksPR("2b0aa6e1c0ffee", passed("build"), running("lint")),
		mkChecksPR("2b0aa6e1c0ffee", passed("build"), passed("lint")),
	)
	g := greenIn(polls[0])
	require.NotNil(t, g)
	assert.Equal(t, []string{"build", "lint"}, g.Event.PassedChecks)

	n := Render(*g, prefs.DefaultPreferences(), 0)
	assert.Equal(t, "✅ CI green on o/r#190 at 2b0aa6e: 2 checks passed (build, lint), none failing or pending, read 2026-11-27T09:45:37Z", n.Message)
	assert.Equal(t, []string{"build", "lint"}, n.PassedChecks)
	assert.Equal(t, "2b0aa6e1c0ffee", n.HeadSHA)
	assert.Equal(t, greenReadAt, n.Timestamp)
}

func TestGreenVerdict_FirstPollGreenNamesItsEvidence(t *testing.T) {
	c := NewPRConsumer(greenOpts())
	var got []backend.Update
	c.Consume(Snapshot(mkChecksPR("2b0aa6e1", passed("build")), SnapshotOptions{}), func(u backend.Update) { got = append(got, u) })
	g := greenIn(got)
	require.NotNil(t, g)
	assert.Equal(t, []string{"build"}, g.Event.PassedChecks)
	require.NotNil(t, g.Event.Commit)
	assert.Equal(t, "2b0aa6e1", g.Event.Commit.Oid)
}

func TestGreenVerdict_RefWatch(t *testing.T) {
	ref := func(oid string, failing, pending, successful []string) *RefStatus {
		return &RefStatus{Oid: oid, ShortOid: oid, FailingChecks: failing, PendingChecks: pending, SuccessfulChecks: successful}
	}
	t.Run("vanished check", func(t *testing.T) {
		prev := ref("a", []string{"cite"}, nil, []string{"build"})
		mid := ref("a", nil, nil, []string{"build"})
		assert.Nil(t, findEvent(DiffRef(prev, mid), EventCIAllGreen))
		last := ref("a", nil, nil, []string{"build", "cite"})
		e := findEvent(DiffRef(mid, last), EventCIAllGreen)
		require.NotNil(t, e)
		assert.Equal(t, []string{"build", "cite"}, e.PassedChecks)
	})
	t.Run("empty rollup after a push", func(t *testing.T) {
		prev := ref("a", nil, []string{"build"}, nil)
		curr := ref("b", nil, nil, nil)
		assert.Nil(t, findEvent(DiffRef(prev, curr), EventCIAllGreen))
	})
}

func TestGreenVerdict_RenderAnEventWithoutEvidence(t *testing.T) {
	// A sub-daemon built before issue #239 sends a bare ci-all-green.
	target := TargetOf(greenOpts().Identity)
	t.Run("filled from the status it carries", func(t *testing.T) {
		u := backend.Update{Target: target, At: greenReadAt, Event: Event{Type: EventCIAllGreen},
			Status: &PRStatus{SuccessfulChecks: []string{"build"}, LastCommit: CommitSummary{Oid: "2b0aa6e1c0ffee", ShortOid: "2b0aa6e"}}}
		n := Render(u, prefs.DefaultPreferences(), 0)
		assert.Equal(t, []string{"build"}, n.PassedChecks)
		assert.Equal(t, "2b0aa6e1c0ffee", n.HeadSHA)
		assert.Contains(t, n.Message, "1 checks passed (build)")
		assert.False(t, n.GreenUnverified)
	})
	t.Run("says so when nothing names a passed check", func(t *testing.T) {
		u := backend.Update{Target: target, At: greenReadAt, Event: Event{Type: EventCIAllGreen}}
		n := Render(u, prefs.DefaultPreferences(), 0)
		assert.Empty(t, n.PassedChecks)
		assert.True(t, n.GreenUnverified)
		assert.Contains(t, n.Message, "unverified")
	})
}

// The green verdict's evidence is the sentence a person reads and the
// passed_checks a client stores, so two reads of the same commit must say the
// same thing. Neither a map's iteration order nor the rollup's own order can
// promise that, so the evidence is sorted (#241). The names here sort the other
// way round from the payload on purpose: an implementation that keeps the
// payload's order reads ["zeta", "alpha"] and fails this test, while the sorted
// one cannot drift between reads.
func TestGreenVerdict_EvidenceOrderIsStableAcrossReads(t *testing.T) {
	polls := consumePolls(t,
		mkChecksPR("2b0aa6e1c0ffee", running("zeta"), running("alpha")),
		mkChecksPR("2b0aa6e1c0ffee", passed("zeta"), passed("alpha")),
	)
	g := greenIn(polls[0])
	require.NotNil(t, g)
	assert.Equal(t, []string{"alpha", "zeta"}, g.Event.PassedChecks)
	// Repeated readings of the same commit must say the same thing: map iteration
	// order is randomised per run, so a bare map here fails about half the time.
	for i := 0; i < 32; i++ {
		again := greenIn(consumePolls(t,
			mkChecksPR("2b0aa6e1c0ffee", running("zeta"), running("alpha")),
			mkChecksPR("2b0aa6e1c0ffee", passed("zeta"), passed("alpha")),
		)[0])
		require.NotNil(t, again)
		assert.Equal(t, []string{"alpha", "zeta"}, again.Event.PassedChecks)
	}
}

// mkTruncatedGreenPR builds a head whose newest 50 check suites all passed
// but which reports 60 on the commit: the shape a read still has after paging
// hit its cap, or after the paging was unavailable. The unread suites are the
// oldest ones, and nothing in the payload can say what they hold.
func mkTruncatedGreenPR(oid string) *PullRequest {
	pr := mkChecksPR(oid, passed("build"))
	suites := &pr.Commits.Nodes[0].Commit.CheckSuites
	suites.TotalCount = 60
	return pr
}

// TestGreenVerdict_ATruncatedReadReportsAnUnverifiedGreen is the reproduction:
// a watch armed on a head whose suite list is truncated must not sit silent
// forever. Every visible check passed, so it reports ci-all-green, flagged
// unverified and saying why, instead of withholding the verdict.
func TestGreenVerdict_ATruncatedReadReportsAnUnverifiedGreen(t *testing.T) {
	// The watch first sees a check in flight, then the same visible checks
	// pass. The head's suite list is truncated through both reads.
	first := mkTruncatedGreenPR("head1")
	first.Commits.Nodes[0].Commit.CheckSuites.Nodes[0].Status = "IN_PROGRESS"
	polls := consumePolls(t,
		first,
		mkTruncatedGreenPR("head1"),
	)
	got := greenIn(polls[0])
	require.NotNil(t, got, "a truncated read with every visible check passed still reports the green")

	n := Render(*got, prefs.DefaultPreferences(), 0)
	assert.True(t, n.GreenUnverified)
	assert.Contains(t, n.Message, "unverified")
	assert.Contains(t, n.Message, "truncated")
	assert.Contains(t, n.PassedChecks, "build", "the green still names the checks it saw pass")
}

// TestGreenVerdict_AFirstPollOnATruncatedReadReportsTheSameGreen: a --once
// read or a watch armed on such a head takes the first-poll path, which must
// report the same flagged green.
func TestGreenVerdict_AFirstPollOnATruncatedReadReportsTheSameGreen(t *testing.T) {
	var got []backend.Update
	c := NewPRConsumer(greenOpts())
	c.Consume(Snapshot(mkTruncatedGreenPR("head1"), SnapshotOptions{}), func(u backend.Update) {
		got = append(got, u)
	})
	green := greenIn(got)
	require.NotNil(t, green)
	n := Render(*green, prefs.DefaultPreferences(), 0)
	assert.True(t, n.GreenUnverified)
	assert.Contains(t, n.Message, "truncated")
}

// TestGreenVerdict_ARequiredCheckInTheUnreadPartDoesNotHoldTheVerdictBack: the
// ruleset's required check is absent from a truncated payload, but it may
// simply sit in a suite the read could not see. Withholding the verdict over
// that guess is what kept the watch silent; the green is reported unverified
// instead, and a complete read still withholds it.
func TestGreenVerdict_ARequiredCheckInTheUnreadPartDoesNotHoldTheVerdictBack(t *testing.T) {
	required := &RulesetChecks{Contexts: []string{"required-build"}}

	truncated := Snapshot(mkTruncatedGreenPR("head1"), SnapshotOptions{RulesetChecks: required})
	require.Contains(t, truncated.AwaitingChecks, "required-build")
	assert.True(t, ciAllGreen(truncated), "an absent required check on a truncated read is unverified, not withheld")

	complete := Snapshot(mkChecksPR("head1", passed("build")), SnapshotOptions{RulesetChecks: required})
	require.Contains(t, complete.AwaitingChecks, "required-build")
	assert.False(t, ciAllGreen(complete), "an absent required check on a complete read still withholds the green")
}

// TestGreenVerdict_AGreenWithoutTheReasonOverATruncatedStatusRendersUnverified:
// a green event that arrives without the truncation reason, such as one from a
// backend built before it, is still a green over a truncated payload when its
// status says so. It must not render as a verified green.
func TestGreenVerdict_AGreenWithoutTheReasonOverATruncatedStatusRendersUnverified(t *testing.T) {
	status := Snapshot(mkTruncatedGreenPR("head1"), SnapshotOptions{})
	ev := Event{Type: EventCIAllGreen, PassedChecks: []string{"build"}}

	opts := greenOpts()
	n := Render(opts.update(status, ev), prefs.DefaultPreferences(), 0)
	assert.True(t, n.GreenUnverified)
	assert.Contains(t, n.Message, "truncated")
}

// TestGreenVerdict_ATruncatedReadDoesNotWithholdOnAVanishedCheck: on a
// truncated read a check an earlier read listed can vanish because it fell
// out of the readable window, not because a rerun removed it. The missing gate
// of #239 guarded the rerun window on a complete read; on a truncated one it
// would withhold the verdict forever, the same silence the truncation fix
// removed. The truncated read reports the green unverified, and a complete
// read still withholds it.
func TestGreenVerdict_ATruncatedReadDoesNotWithholdOnAVanishedCheck(t *testing.T) {
	busy := func() *PullRequest {
		pr := mkTruncatedGreenPR("head1")
		suite := &pr.Commits.Nodes[0].Commit.CheckSuites.Nodes[0]
		suite.CheckRuns = RunNodes{Nodes: []CheckRun{passed("build"), running("extra")}}
		suite.Status, suite.Conclusion = "IN_PROGRESS", ""
		return pr
	}
	polls := consumePolls(t, busy(), mkTruncatedGreenPR("head1"))
	got := greenIn(polls[0])
	require.NotNil(t, got, "a vanished check on a truncated read is not proof the check is still to come")
	n := Render(*got, prefs.DefaultPreferences(), 0)
	assert.True(t, n.GreenUnverified)
	assert.Contains(t, n.Message, "truncated")

	complete := consumePolls(t,
		mkChecksPR("head1", passed("build"), running("extra")),
		mkChecksPR("head1", passed("build")),
	)
	assert.Nil(t, greenIn(complete[0]), "a complete read still treats a vanished check as work in flight")
}

// TestGreenVerdict_AGreenOwedAcrossATruncatedReadIsNotLost answers a review
// question: relaxing quiet() for a truncated read does not let a green owed
// from before it go missing. The truncated read that is quiet fires the green
// itself, so the complete read after it has nothing left to report; the green
// moved earlier, it did not vanish.
func TestGreenVerdict_AGreenOwedAcrossATruncatedReadIsNotLost(t *testing.T) {
	polls := consumePolls(t,
		mkChecksPR("head1", passed("build"), running("extra")),
		mkTruncatedGreenPR("head1"),
		mkChecksPR("head1", passed("build")),
	)
	got := greenIn(polls[0])
	require.NotNil(t, got, "the green owed after the pending read arrives at the truncated read")
	n := Render(*got, prefs.DefaultPreferences(), 0)
	assert.True(t, n.GreenUnverified)
	assert.Nil(t, greenIn(polls[1]), "the complete read after it has no second green to report")
}

// TestGreenVerdict_AFirstPollOnATruncatedRunListReportsUnverified: the reason
// a first-poll green is flagged unverified is TruncatedSuites, which
// truncatedSuites() sets when a suite held more check runs than the read could
// fetch as well as when the suite list itself was short. A green over either
// truncation must not claim a complete read.
func TestGreenVerdict_AFirstPollOnATruncatedRunListReportsUnverified(t *testing.T) {
	pr := mkChecksPR("head1", passed("build"))
	pr.Commits.Nodes[0].Commit.CheckSuites.Nodes[0].CheckRuns.TotalCount = 51

	var got []backend.Update
	c := NewPRConsumer(greenOpts())
	c.Consume(Snapshot(pr, SnapshotOptions{}), func(u backend.Update) { got = append(got, u) })

	g := greenIn(got)
	require.NotNil(t, g)
	n := Render(*g, prefs.DefaultPreferences(), 0)
	assert.True(t, n.GreenUnverified)
	assert.Contains(t, n.Message, "truncated")
}

// TestGreenVerdict_RefWatchOnATruncatedReadReportsUnverified: the truncation
// rule was carried by the pull-request status only, so a ref or commit watch
// on a truncated suite list still rendered a plain green. The ref snapshot
// carries the same flag, and the ref diff and renderer apply the same rule.
func TestGreenVerdict_RefWatchOnATruncatedReadReportsUnverified(t *testing.T) {
	target := RefTarget{}
	target.Target.Oid = "abcdef1234"
	target.Target.CheckSuites = SuiteNodes{
		TotalCount: 60,
		Nodes: []CheckSuite{{
			Status: "COMPLETED", Conclusion: "",
			CheckRuns: RunNodes{Nodes: []CheckRun{passed("build")}},
		}},
	}
	curr := SnapshotRef(&target)
	require.True(t, curr.TruncatedSuites, "the ref status carries the truncation")

	prev := *curr
	prev.SuccessfulChecks, prev.PendingChecks = nil, []string{"CI"}
	curr.MissingChecks = nil

	events := DiffRef(&prev, curr)
	require.Len(t, events, 1)
	require.Equal(t, EventCIAllGreen, events[0].Type)

	opts := greenOpts()
	opts.Identity = resolver.Identity{Target: string(backend.KindRef), Owner: "o", Repo: "r", Ref: "refs/heads/main"}
	n := Render(opts.update(curr, events[0]), prefs.DefaultPreferences(), 0)
	assert.True(t, n.GreenUnverified)
	assert.Contains(t, n.Message, "truncated")
}
