package monitor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The newest run per name decides the check (issues #209, #243, #244).
//
// A workflow under `concurrency: cancel-in-progress` puts more than one run of
// the same check name on one head commit: the superseded attempt and the
// replacement. GitHub reports the replacement's suite as COMPLETED as soon as
// it has a run, so a suite-level reading misses it, and a reading that takes
// the completed attempt as the check's state announces a verdict the
// replacement has not reached yet. These tests pin the rule down for all three
// shapes: a live replacement beside a cancelled attempt, a live rerun beside a
// completed success, and an attempt that is provably abandoned.

func cancelledRun(name, completedAt string) CheckRun {
	return CheckRun{Name: name, Status: "COMPLETED", Conclusion: "CANCELLED", CompletedAt: completedAt}
}

func inProgressRun(name, startedAt string) CheckRun {
	return CheckRun{Name: name, Status: "IN_PROGRESS", StartedAt: startedAt}
}

func TestJudgeCI_CancelledRunBesideALiveReplacementIsPending(t *testing.T) {
	// #209: a cancelled superseded run beside a live replacement is a check
	// in flight, not a failing one.
	v := view([]CheckSuite{
		checkSuite("CI", "ci-app", "", cancelledRun("test", ts(0))),
		checkSuite("CI", "ci-app", "", inProgressRun("test", ts(time.Minute))),
	}, nil)

	got := JudgeCI(v, CIVerdictOptions{})

	assert.Empty(t, got.Failing, "the replacement decides, and it has not finished")
	assert.NotContains(t, got.Successful, "test")
	assert.Equal(t, []string{"test"}, got.Pending)
}

func TestJudgeCI_LiveRerunBesideACompletedSuccessIsPending(t *testing.T) {
	// #243: a description edit re-ran the checks on an unchanged head. The
	// completed success from the first run is beside the new attempt, which is
	// the one that decides.
	v := view([]CheckSuite{
		checkSuite("CI", "ci-app", "", greenRun("test", ts(0))),
		checkSuite("CI", "ci-app", "", inProgressRun("test", ts(time.Minute))),
	}, nil)

	got := JudgeCI(v, CIVerdictOptions{})

	assert.Empty(t, got.Failing)
	assert.NotContains(t, got.Successful, "test", "the run still in flight has not passed")
	assert.Equal(t, []string{"test"}, got.Pending)
}

func TestJudgeCI_LiveRerunUnderACompletedSuiteIsPending(t *testing.T) {
	// The failing case #243 narrows the defect to: one name with a completed
	// success and a newer run in progress, both attached to the SAME suite,
	// whose own status reads COMPLETED / SUCCESS. The new-suite shape is
	// already pending through the suite, so this is the half that read green.
	suite := checkSuite("CI", "ci-app", "SUCCESS",
		greenRun("build", ts(0)),
		inProgressRun("build", ts(time.Minute)))
	v := view([]CheckSuite{suite}, nil)

	got := JudgeCI(v, CIVerdictOptions{})

	assert.Empty(t, got.Failing)
	assert.NotContains(t, got.Successful, "build", "the newer run has not completed")
	assert.Equal(t, []string{"build"}, got.Pending)
	assert.True(t, ChecksInFlight(v), "the two readers must agree on this payload")
}

func TestJudgeCI_OlderLiveRunThatCannotBeNewestIsAbandoned(t *testing.T) {
	// A run that started before every completed attempt for its name cannot be
	// the newest, so a runner still holds a stale attempt and the settled
	// attempt is the check's state. Without this the check would read pending
	// for as long as the stale attempt exists. Newest is decided by when each
	// attempt STARTED: an attempt can end long after a newer one began.
	stale := greenRun("test", ts(2*time.Minute))
	stale.StartedAt = ts(time.Minute)
	v := view([]CheckSuite{
		checkSuite("CI", "ci-app", "",
			inProgressRun("test", ts(0)),
			stale),
	}, nil)

	got := JudgeCI(v, CIVerdictOptions{})

	assert.Empty(t, got.Pending, "an attempt that started first is not the newest")
	assert.Equal(t, []string{"test"}, got.Successful)
	assert.False(t, ChecksInFlight(v), "the two readers must agree on an abandoned attempt")
}

func TestJudgeCI_ReplacementStartedBeforeTheCancellationWasRecorded(t *testing.T) {
	// `cancel-in-progress` records the superseded attempt's cancellation after
	// the replacement has already started, so comparing the replacement's start
	// with the cancellation's completion time makes the replacement look older
	// than the attempt it replaced. The replacement is still the newest attempt,
	// and the name is pending, not failing.
	superseded := cancelledRun("post body", ts(5*time.Minute))
	superseded.StartedAt = ts(0)
	v := view([]CheckSuite{
		checkSuite("CI", "ci-app", "", superseded),
		checkSuite("CI", "ci-app", "",
			inProgressRun("post body", ts(4*time.Minute))),
	}, nil)

	got := JudgeCI(v, CIVerdictOptions{})

	assert.Empty(t, got.Failing, "the replacement decides, and it started last")
	assert.Equal(t, []string{"post body"}, got.Pending)
	assert.True(t, ChecksInFlight(v))
}

func TestJudgeCI_SupersededRunWithNoReplacementYetIsAFailure(t *testing.T) {
	// The one case the issue leaves to the existing rule: no younger run of
	// the name exists, so the cancellation is the defect it looks like. The
	// rule must not turn every permanent cancellation into a check in flight.
	v := view([]CheckSuite{
		checkSuite("CI", "ci-app", "", cancelledRun("test", ts(0))),
	}, nil)

	got := JudgeCI(v, CIVerdictOptions{})

	assert.Equal(t, []string{"test"}, got.Failing)
	assert.Empty(t, got.Pending)
}

func TestDiff_LiveRerunBesideAGreenRunIsNotGreen(t *testing.T) {
	// #243 end to end: a head that read green, then a re-run on the same head.
	// The rerun's verdict is not in yet, so the watch must not fire
	// ci-all-green on the strength of the earlier run.
	prev := &PRStatus{SuccessfulChecks: []string{"test"}, LastCommit: CommitSummary{Oid: "ccc"}, State: "OPEN"}

	rerun := mkChecksPR("ccc", greenRun("test", ts(0)), inProgressRun("test", ts(time.Minute)))
	curr := Snapshot(rerun, SnapshotOptions{})
	curr.LastCommit = CommitSummary{Oid: "ccc"}
	curr.State = "OPEN"

	assert.Empty(t, curr.FailingChecks)
	assert.NotContains(t, curr.SuccessfulChecks, "test", "the rerun has not passed yet")
	assert.NotEmpty(t, curr.PendingChecks, "the rerun is still in flight")
	assert.False(t, ciAllGreen(curr), "a check with a newer run in flight is not green")
	assert.Nil(t, findEvent(Diff(prev, curr), EventCIAllGreen))
}

func TestPRConsumer_FirstPollWithALiveRerunIsNotGreen(t *testing.T) {
	// `ciAllGreen` is the first-poll path, and it announces green to a watch
	// that has just started. A completed success beside a newer run still in
	// flight must keep it quiet, or the watch reports a verdict the newest run
	// has not reached.
	pr := mkChecksPR("ccc", greenRun("test", ts(0)), inProgressRun("test", ts(time.Minute)))
	pr.State = "OPEN"
	pr.Commits.Nodes[0].Commit.Oid = "ccc"

	s := Snapshot(pr, SnapshotOptions{})
	require.NotEmpty(t, s.PendingChecks, "the rerun is still in flight")
	assert.NotContains(t, s.SuccessfulChecks, "test")
	assert.False(t, ciAllGreen(s))
}

// ---------------------------------------------------------------------------
// The shapes a real head carried (2026-11-28, elecnix/your-attention; names
// and times invented). Four watches reported a check as failing while the
// commit's own runs showed it superseded, so these are the fixtures the rule
// is measured against.
// ---------------------------------------------------------------------------

func TestJudgeCI_CancelledRunInALiveSuiteWaitsForItsReplacement(t *testing.T) {
	// A queued job is cancelled at 22:42:28 and the workflow re-runs it at
	// 22:42:56. Between those two moments the only run of the name is the
	// cancelled one, but its suite is still in progress and can post the
	// replacement, so the check is pending, not failing.
	v := view([]CheckSuite{
		{Status: "IN_PROGRESS", Conclusion: "", App: AppInfo{Name: "GitHub Actions", Slug: "github-actions"},
			CheckRuns: RunNodes{Nodes: []CheckRun{
				greenRun("guard", ts(0)),
				{Name: "post body", Status: "COMPLETED", Conclusion: "CANCELLED", CompletedAt: ts(time.Minute)},
			}}},
	}, nil)

	got := JudgeCI(v, CIVerdictOptions{})

	assert.Empty(t, got.Failing, "a live suite can still post the replacement")
	assert.NotEmpty(t, got.Pending, "the check waits for the replacement the suite can still post")
	assert.NotContains(t, got.Successful, "post body")
}

func TestJudgeCI_ReplacementBesideTheCancelledRunSettlesTheName(t *testing.T) {
	// Twenty-eight seconds later the replacement ran to success in the same
	// suite. The cancelled attempt stays in the payload, and the name is green.
	v := view([]CheckSuite{
		{Status: "COMPLETED", Conclusion: "SUCCESS", App: AppInfo{Name: "GitHub Actions", Slug: "github-actions"},
			CheckRuns: RunNodes{Nodes: []CheckRun{
				greenRun("guard", ts(0)),
				{Name: "post body", Status: "COMPLETED", Conclusion: "CANCELLED", CompletedAt: ts(time.Minute)},
				greenRun("post body", ts(2*time.Minute)),
			}}},
	}, nil)

	got := JudgeCI(v, CIVerdictOptions{})

	assert.Empty(t, got.Failing)
	assert.Empty(t, got.Pending)
	assert.Equal(t, []string{"guard", "post body"}, got.Successful)
}

func TestJudgeCI_TwoLiveRunsOfOneNameArePending(t *testing.T) {
	// A reviewer app posts the same check twice: one run in progress, one
	// queued behind it. Neither has a verdict, and neither may read as passed.
	v := view([]CheckSuite{
		checkSuite("review", "review-app", "", inProgressRun("cite", ts(0))),
		checkSuite("review", "review-app", "", CheckRun{Name: "cite", Status: "QUEUED", StartedAt: ts(time.Minute)}),
	}, nil)

	got := JudgeCI(v, CIVerdictOptions{})

	assert.Empty(t, got.Failing)
	assert.NotContains(t, got.Successful, "cite")
	assert.Equal(t, []string{"cite"}, got.Pending)
}

func TestDiff_CancelledRunInALiveSuiteIsNotANewFailingCheck(t *testing.T) {
	// The alert this rule removes: the watch read a head whose only completed
	// record of the check was a cancellation inside a suite still running, and
	// woke the operator for a failure that did not exist.
	after := view([]CheckSuite{
		{Status: "IN_PROGRESS", App: AppInfo{Name: "GitHub Actions", Slug: "github-actions"},
			CheckRuns: RunNodes{Nodes: []CheckRun{
				greenRun("guard", ts(0)),
				{Name: "post body", Status: "COMPLETED", Conclusion: "CANCELLED", CompletedAt: ts(time.Minute)},
			}}},
	}, nil)

	got := JudgeCI(after, CIVerdictOptions{})

	assert.Empty(t, got.Failing, "the cancellation is not a verdict while its suite can replace it")
	assert.NotEmpty(t, got.Pending, "the check waits for the replacement")
	assert.NotContains(t, got.Successful, "post body")
}

func TestSnapshot_RerunInItsOwnSuiteIsNotGreenOnTheFirstPoll(t *testing.T) {
	// #243 exactly: an edit re-ran four jobs on an unchanged head commit, so
	// GitHub created a second suite for each workflow. The first suite holds
	// the completed success, the second the run that is in flight, and a watch
	// that started after the edit announced green on its first poll.
	pr := &PullRequest{State: "OPEN", Commits: CommitNodes{Nodes: []Commit{{Commit: CommitDetails{
		Oid: "e47201d",
		CheckSuites: SuiteNodes{Nodes: []CheckSuite{
			checkSuite("GitHub Actions", "github-actions", "", greenRun("post body", ts(0))),
			{Status: "IN_PROGRESS", App: AppInfo{Name: "GitHub Actions", Slug: "github-actions"},
				CheckRuns: RunNodes{Nodes: []CheckRun{inProgressRun("post body", ts(time.Minute))}}},
		}},
	}}}}}

	s := Snapshot(pr, SnapshotOptions{})

	assert.NotContains(t, s.SuccessfulChecks, "post body", "the newer run has not passed")
	assert.NotEmpty(t, s.PendingChecks, "the newer run is in flight")
	assert.False(t, ciAllGreen(s), "a watch must not announce green for a run it has not seen finish")
}

func TestSnapshot_RerunUnderACompletedSuiteIsNotGreen(t *testing.T) {
	// The end-to-end failing case #243 names: the suite has already concluded,
	// the newer run sits under it, and `ciAllGreen` returned true on the older
	// success while `ChecksInFlight` returned true on the payload. Both must say
	// not green.
	suite := checkSuite("GitHub Actions", "github-actions", "SUCCESS",
		greenRun("build", ts(0)),
		inProgressRun("build", ts(time.Minute)))
	pr := &PullRequest{State: "OPEN", Commits: CommitNodes{Nodes: []Commit{{Commit: CommitDetails{
		Oid: "e47201d", CheckSuites: SuiteNodes{Nodes: []CheckSuite{suite}},
	}}}}}

	s := Snapshot(pr, SnapshotOptions{})

	assert.NotContains(t, s.SuccessfulChecks, "build")
	assert.NotEmpty(t, s.PendingChecks, "the newer run is in flight")
	assert.False(t, ciAllGreen(s))
	assert.True(t, ChecksInFlight(HeadCommitViewOf(pr)))
}
