package monitor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A completed run whose conclusion GitHub has not published yet is not a
// passed check.
//
// Measured on elecnix/bellwether#611 at head 5eecff72d (2026-12-02): the
// watch announced "CI green ... 8 checks passed (build site, deploy site,
// merged-work, typecheck, prose, preflight, cite, pr-body), none failing or
// pending, read 19:24:24Z" while the `test` run on that head had reported a
// terminal status. The check-runs record for the same run shows its
// completed_at as 19:24:16Z and its conclusion FAILURE, and the next poll,
// seconds later, reported the failure. In the read that produced the green,
// the run was present (it is in observed_checks, so the missing-check guard
// had nothing to withhold) but its conclusion was not one the verdict tables
// classify: neither failing, nor pending, nor passed. It fell through every
// net, and a read with eight passed checks and nothing failing read as green.

// completedNoConclusion is a run whose status is terminal while the
// conclusion field is still empty, which is what a read sees after GitHub has
// marked the run completed and before it publishes the conclusion.
func completedNoConclusion(name, completedAt string) CheckRun {
	return CheckRun{Name: name, Status: "COMPLETED", CompletedAt: completedAt}
}

// incidentSuites mirrors the 5eecff72d payload: the Actions workflow suite
// holding prose, typecheck and the `test` run, beside the four suites whose
// eight checks had already passed.
func incidentSuites(test CheckRun) []CheckSuite {
	return []CheckSuite{
		checkSuite("GitHub Actions", "github-actions", "FAILURE",
			greenRun("prose", ts(0)), greenRun("typecheck", ts(0)), test),
		checkSuite("GitHub Actions", "github-actions", "SUCCESS",
			greenRun("build site", ts(0)), greenRun("deploy site", ts(0)),
			greenRun("merged-work", ts(0)), greenRun("pr-body", ts(0)),
			greenRun("preflight", ts(0)), greenRun("cite", ts(0))),
	}
}

var eightPassed = []string{"build site", "deploy site", "merged-work", "pr-body", "preflight", "cite", "prose", "typecheck"}

func TestJudgeCI_CompletedRunWithoutConclusionIsPending(t *testing.T) {
	got := JudgeCI(view(incidentSuites(completedNoConclusion("test", ts(5*time.Minute))), nil), CIVerdictOptions{})

	assert.Contains(t, got.Pending, "test",
		"a terminal run whose conclusion is not published has not settled")
	assert.NotContains(t, got.Failing, "test")
	assert.NotContains(t, got.Successful, "test")
}

func TestJudgeCI_UnknownConclusionIsPending(t *testing.T) {
	// The durable rule: a conclusion this build does not classify cannot
	// settle a check either. Otherwise a value GitHub adds later vanishes
	// exactly the way the empty conclusion did.
	future := CheckRun{Name: "test", Status: "COMPLETED", Conclusion: "SOME_FUTURE_CONCLUSION", CompletedAt: ts(time.Minute)}
	got := JudgeCI(view(incidentSuites(future), nil), CIVerdictOptions{})

	assert.Contains(t, got.Pending, "test")
	assert.NotContains(t, got.Failing, "test")
	assert.NotContains(t, got.Successful, "test")
}

func TestGreenVerdict_CompletedRunWithoutConclusionWithholdsGreen(t *testing.T) {
	head := "5eecff72d"
	// The 19:19:59Z read: the eight checks had passed and test was in flight,
	// so the suite was IN_PROGRESS and the name was pending.
	prev := prCIView(&PRStatus{
		LastCommit:       CommitSummary{Oid: head},
		PendingChecks:    []string{"test"},
		SuccessfulChecks: eightPassed,
		ObservedChecks:   append(append([]string{}, eightPassed...), "test"),
	})

	// The 19:24:24Z read: test reports a terminal status with no published
	// conclusion, so it is present in the payload and absent from every state.
	currVerdict := JudgeCI(view(incidentSuites(completedNoConclusion("test", ts(5*time.Minute))), nil), CIVerdictOptions{})
	curr := prCIView(&PRStatus{
		LastCommit:       CommitSummary{Oid: head},
		FailingChecks:    currVerdict.Failing,
		PendingChecks:    currVerdict.Pending,
		SuccessfulChecks: currVerdict.Successful,
		ObservedChecks:   currVerdict.ObservedChecks,
	})

	j := judgeGreen(prev, curr)
	require.False(t, j.green, "the check is still in flight and must withhold the green")
}

func TestGreenVerdict_NextReadReportsTheFailure(t *testing.T) {
	head := "5eecff72d"
	prev := prCIView(&PRStatus{
		LastCommit:       CommitSummary{Oid: head},
		PendingChecks:    []string{"test"},
		SuccessfulChecks: eightPassed,
		ObservedChecks:   append(append([]string{}, eightPassed...), "test"),
	})
	currVerdict := JudgeCI(view(incidentSuites(failed("test")), nil), CIVerdictOptions{})
	curr := prCIView(&PRStatus{
		LastCommit:       CommitSummary{Oid: head},
		FailingChecks:    currVerdict.Failing,
		PendingChecks:    currVerdict.Pending,
		SuccessfulChecks: currVerdict.Successful,
		ObservedChecks:   currVerdict.ObservedChecks,
	})

	assert.Contains(t, curr.failing, "test")
	assert.False(t, judgeGreen(prev, curr).green, "a failing check never reads green")
}

func TestJudgeCI_OlderUnclassifiedRunDoesNotHoldANamePending(t *testing.T) {
	// A superseded record with no conclusion cannot keep a name pending after
	// its replacement passed. The newest attempt decides, exactly as
	// runIsUnsettled lets a settled attempt outrank an abandoned live one.
	older := CheckRun{Name: "test", Status: "COMPLETED", StartedAt: "2026-12-02T19:19:05Z", CompletedAt: "2026-12-02T19:24:16Z"}
	newer := CheckRun{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS", StartedAt: "2026-12-02T19:30:00Z", CompletedAt: "2026-12-02T19:31:00Z"}
	v := view([]CheckSuite{
		checkSuite("GitHub Actions", "github-actions", "SUCCESS", older, newer),
	}, nil)

	got := JudgeCI(v, CIVerdictOptions{})

	assert.Empty(t, got.Pending)
	assert.Contains(t, got.Successful, "test")
}
