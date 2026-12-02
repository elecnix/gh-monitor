package monitor

import (
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// The CI verdict.
//
// Every rule that answers "is CI green" lives here, over one reader-neutral
// input. Before this module the rules were spread across three call sites and
// three shapes: the PR classifiers took a *PullRequest, so a reader holding
// only a commit had to fabricate one (commitChecks), and each transport had
// to produce a GraphQL-shaped payload before it could be judged at all
// (restCheckSuites upper-cased every enum so the classifiers could not tell
// REST from GraphQL).
//
// A HeadCommitView is the thing every transport can actually produce: the
// check suites attached to the commit under test, with their runs, plus the
// commit's old-style status contexts. GraphQL, REST and the bare-commit
// reader all adapt into it, and JudgeCI is the single entry point over it.
// ---------------------------------------------------------------------------

// CommitChecks is the CI payload of one commit: its check suites (with their
// runs) and its old-style status contexts.
type CommitChecks struct {
	Suites SuiteNodes
	Status *CommitStatus
}

// HeadCommitView is the CI payload a verdict is read from. It carries one
// entry per commit in the payload; every reader in this package populates it
// with the head commit alone (the GraphQL queries all ask for
// commits(last: 1)), and the slice exists so the view does not have to
// re-derive which commit is the head.
type HeadCommitView struct {
	Commits []CommitChecks
}

// HeadCommitViewOf adapts a pull-request payload into the view. This is the
// GraphQL reader's adapter.
func HeadCommitViewOf(pr *PullRequest) HeadCommitView {
	if pr == nil {
		return HeadCommitView{}
	}
	v := HeadCommitView{Commits: make([]CommitChecks, 0, len(pr.Commits.Nodes))}
	for i := range pr.Commits.Nodes {
		c := &pr.Commits.Nodes[i].Commit
		v.Commits = append(v.Commits, CommitChecks{Suites: c.CheckSuites, Status: c.Status})
	}
	return v
}

// HeadCommitViewOfSuites adapts a bare commit's suite/status payload into the
// view. This is the ref and commit readers' adapter — the one that previously
// had to build a synthetic *PullRequest to reach the classifiers.
func HeadCommitViewOfSuites(suites SuiteNodes, status *CommitStatus) HeadCommitView {
	return HeadCommitView{Commits: []CommitChecks{{Suites: suites, Status: status}}}
}

// CIVerdictOptions configures JudgeCI.
type CIVerdictOptions struct {
	// AnnotationLevels filters which check-run annotation levels are
	// collected. A nil value uses the default (warning + failure); an empty
	// filter ("none") drops all annotations.
	AnnotationLevels *AnnotationLevels

	// AnnotationChecks filters which check runs' annotations are collected.
	// A nil value collects every check; a non-nil filter keeps only the
	// annotations whose check name it allows, matched case-insensitively on
	// the whole name.
	AnnotationChecks *AnnotationChecks

	// RequiredChecks are the branch-ruleset contexts that must exist for
	// CI to be green. Empty means the ruleset was not available to this
	// reader and no awaiting set is computed.
	RequiredChecks []string
}

// CIVerdict is the complete CI answer for one head commit: which checks are
// red, which are in flight, which are the positive evidence CI ran, which
// required ones have not been created yet, and how complete the payload was.
type CIVerdict struct {
	Failing    []string
	Pending    []string
	Successful []string
	Awaiting   []string

	// Truncated is true when the payload dropped suites or runs, so the
	// verdict is incomplete and must not be read as "nothing else ran".
	Truncated bool

	Annotations          []AnnotationSummary
	AnnotationsTruncated bool
	AnnotationsURL       string

	// ObservedChecks are the check-run names this payload carried, whatever the
	// filter did with them, and AnnotationFilterUnmatched are the allow-listed
	// names that matched none of them. An empty unmatched list is silence; a
	// non-empty one means the filter is wrong, and saying so is the difference
	// between a quiet watch and a blind one.
	ObservedChecks            []string
	AnnotationFilterUnmatched []string
}

// JudgeCI computes the CI verdict for a head-commit view. It is the single
// entry point: every classifier below is reached only from here, so no reader
// can apply a different version of "is CI green".
func JudgeCI(v HeadCommitView, opts CIVerdictOptions) CIVerdict {
	anns, truncated, url, observed := extractAnnotations(v, opts.AnnotationLevels, opts.AnnotationChecks)
	return CIVerdict{
		Failing:              failingChecks(v),
		Pending:              pendingChecks(v),
		Successful:           successfulChecks(v),
		Awaiting:             awaitingChecks(v, opts.RequiredChecks),
		Truncated:            truncatedSuites(v),
		Annotations:          anns,
		AnnotationsTruncated: truncated,
		AnnotationsURL:       url,

		ObservedChecks: observed,
		// Only a complete payload may accuse the filter of matching nothing: when
		// the payload is truncated, the matching check may simply be in the part
		// that was cut off, and a false accusation sends the operator to fix a
		// filter that is correct.
		AnnotationFilterUnmatched: unmatchedUnless(truncated || suitesDropped(v), opts.AnnotationChecks, observed),
	}
}

// ---------------------------------------------------------------------------
// Verdict tables
//
// These are GitHub wire enums, normalised to the upper-case form every
// transport in this package stores. They are the ONLY place a conclusion or a
// check status is classified, so a value added to GitHub's enums is one line
// in one file rather than a grep across the tree.
// ---------------------------------------------------------------------------

var failureConclusions = map[string]bool{
	"FAILURE": true, "ERROR": true, "TIMED_OUT": true, "CANCELLED": true, "ACTION_REQUIRED": true,
}

// nonVerdictConclusions are terminal conclusions that are NOT results: the run was
// superseded or deliberately not executed, so it never overrides a verdict, whichever
// is newer. Measured 2026-08-18: a name carrying a cancelled run beside a successful
// one was reported as FAILING — the cancelled row was classified per-run instead of
// per name. The mirror trap (a newer skipped hiding an older failure) is the fleet's
// laundered-red case. One rule covers both signs: a non-verdict never overrides a
// verdict, in either direction.
var nonVerdictConclusions = map[string]bool{
	"SKIPPED": true, "CANCELLED": true, "STALE": true,
}

// successConclusions are the terminal conclusions that count as "this check
// passed" — SKIPPED and NEUTRAL are not failures and nothing more will happen
// to them, so they settle the check just as SUCCESS does.
var successConclusions = map[string]bool{
	"SUCCESS": true, "NEUTRAL": true, "SKIPPED": true,
}

// pendingStatuses covers every CheckStatusState except COMPLETED (plus the
// legacy STARTUP_FAILURE entry). A suite matching neither this map nor
// failureConclusions reads as settled, so omitting a non-terminal status here
// reports CI as passing while it is still queued.
var pendingStatuses = map[string]bool{
	"IN_PROGRESS": true, "QUEUED": true, "WAITING": true, "REQUESTED": true, "PENDING": true,
	"STARTUP_FAILURE": true,
}

var failureCommitStates = map[string]bool{"FAILURE": true, "ERROR": true}

var pendingCommitStates = map[string]bool{"PENDING": true, "EXPECTED": true}

var successCommitStates = map[string]bool{"SUCCESS": true}

// isFailureVerdict reports whether a VERDICT conclusion is a failure. CANCELLED is
// deliberately absent: it is a non-verdict (superseded attempt), used only as a
// fallback when the name has no verdict at all.
func isFailureVerdict(c string) bool {
	switch c {
	case "FAILURE", "ERROR", "TIMED_OUT", "ACTION_REQUIRED":
		return true
	}
	return false
}

func isFailureConclusion(c string) bool { return failureConclusions[c] }
func isSuccessConclusion(c string) bool { return successConclusions[c] }
func isPendingStatus(s string) bool     { return pendingStatuses[s] }

// runInFlight reports whether a run can still produce a verdict: its status is
// a CheckStatusState other than COMPLETED. Any such value is still in flight
// (AGENTS.md), and a run carrying no status at all is not a state the API
// reports, so it is left to the verdict step to read.
func runInFlight(r *CheckRun) bool {
	return r.Status != "" && r.Status != "COMPLETED"
}

// runIsUnsettled reports whether a run of a name is the newest record for that
// name and has not produced a verdict yet, which makes the NAME pending.
//
// A live run that started before every completed run of the same name cannot
// be the newest, so a runner still holding it has an abandoned attempt, and
// the settled attempt is the check's state. Without that comparison a stale
// attempt would hold a check out of green for as long as it existed.
//
// Newest is decided by when each attempt STARTED, never by when one ended:
// `cancel-in-progress` records the superseded attempt's cancellation after the
// replacement has already begun, so a replacement's start is routinely earlier
// than the cancellation it caused. A run whose start time is missing or
// unparseable cannot prove it is older, and neither can a live run be proven
// older by a completed attempt that has no start time, so in both cases the
// live run keeps its claim. A false green is the failure this rule exists to
// stop.
func runIsUnsettled(r *CheckRun, runs []CheckRun) bool {
	if !runInFlight(r) {
		return false
	}
	started, err := time.Parse(time.RFC3339, r.StartedAt)
	if err != nil {
		return true
	}
	older := false
	for i := range runs {
		other := &runs[i]
		if other.Status != "COMPLETED" {
			continue
		}
		startedThere, err := time.Parse(time.RFC3339, other.StartedAt)
		if err != nil {
			// A completed attempt with no start time cannot prove this one older.
			return true
		}
		if !started.Before(startedThere) {
			// This live run started at or after a completed attempt, so it can be
			// the newest and the name has not settled.
			return true
		}
		older = true
	}
	// A live run that started before every completed attempt is abandoned; one
	// with no completed attempt to compare against keeps its claim.
	return !older
}

// runVerdict selects the newest VERDICT among a name's runs. A non-verdict
// (skipped/cancelled/stale) never overrides a verdict, whichever is newer; AMONG
// VERDICTS the latest wins, so a re-review that found a defect is the real verdict,
// not the earlier green. A run lacking a parseable completion time sorts oldest (it
// cannot prove it is newer), and document order breaks ties.
func runVerdict(runs []CheckRun) (CheckRun, bool) {
	var best CheckRun
	found := false
	var bestT time.Time
	for i := range runs {
		r := &runs[i]
		if r.Status != "COMPLETED" || nonVerdictConclusions[r.Conclusion] {
			continue
		}
		t, err := time.Parse(time.RFC3339, r.CompletedAt)
		if err != nil {
			t = time.Time{} // unparseable cannot prove it is newer
		}
		if !found || t.After(bestT) {
			best = *r
			bestT = t
			found = true
		}
	}
	return best, found
}

// ---------------------------------------------------------------------------
// Suite shape
// ---------------------------------------------------------------------------

// suiteName resolves a display name for a check suite.
func suiteName(s *CheckSuite) string {
	if s.App.Name != "" {
		return s.App.Name
	}
	return s.App.Slug
}

// suiteCarriesRuns reports whether a suite has at least one check run attached.
//
// A suite with NO runs is never a verdict on its own. GitHub leaves runs
// attached to the suite that created them, and keeps that suite's conclusion —
// a superseded attempt's suite reads CANCELLED only when the attempt had no
// runs to conclude, i.e. it is the empty container suite the GitHub Actions app
// materialises per workflow. Those suites all share the container app name, so
// reading one as a result manufactures a check named "GitHub Actions" that no
// run backs and that never clears. Classifying by the app name is the same
// phantom #96 fixed for the with-runs shape; this is the empty-suite shape of
// it (measured live 2026-09-22: 7 empty CANCELLED "GitHub Actions" suites, every
// run SUCCESS or SKIPPED, and the monitor still reported a failing check).
//
// The cost is the opposite phantom, accepted deliberately: a cancelled required
// check that never produced a run reads as absent rather than red, which lands
// it in AwaitingChecks and still holds CI out of green.
func suiteCarriesRuns(s *CheckSuite) bool { return len(s.CheckRuns.Nodes) > 0 }

// suiteHasRuns is suiteCarriesRuns widened to the API's run count, so a suite
// whose runs were all cut off by the page size still counts as having runs.
func suiteHasRuns(s *CheckSuite) bool {
	return suiteCarriesRuns(s) || s.CheckRuns.TotalCount > 0
}

// containerApps are the apps GitHub uses as a CONTAINER for check runs, never
// as the check itself: the app runs workflows and each run carries its own job
// name. A suite from one of these that carries no runs has nothing to report,
// so its own conclusion is not a result. Matched on slug and name, because the
// tests build suites by name and the API offers both.
var containerApps = map[string]bool{
	"github-actions": true,
	"github actions": true,
}

func isContainerApp(s *CheckSuite) bool {
	return containerApps[strings.ToLower(s.App.Slug)] || containerApps[strings.ToLower(s.App.Name)]
}

// suiteNeverStarted reports whether a suite is the husk of a workflow run that
// never started. When a run ends in startup_failure (a broken workflow file, an
// unavailable action, a quota), GitHub creates its check suite, completes it
// and attaches no check runs. Nothing the workflow would have posted, checks or
// review comments, will ever arrive, and the PR rollup shows only the other
// workflows, green (2026-11-16, elecnix/your-attention run 43908747360).
//
// Any app's completed suite with no runs and a STARTUP_FAILURE conclusion is
// one. The Actions container suite is held to the same standard when it is
// empty and failed: it is the container GitHub creates per workflow run, and a
// failed one with nothing under it cannot have run anything. CANCELLED stays
// out on purpose, because an empty cancelled container is a superseded attempt
// (#96, #113). Non-container apps keep their existing rule, which already
// reports an empty failed suite.
func suiteNeverStarted(s *CheckSuite) bool {
	if s.Status != "COMPLETED" || suiteHasRuns(s) {
		return false
	}
	if s.Conclusion == "STARTUP_FAILURE" {
		return true
	}
	return isContainerApp(s) && isFailureVerdict(s.Conclusion)
}

// neverStartedLabel is the check name reported for a suite that never started.
// It names the workflow and the run and says what it means for the watcher. The
// run URL is part of the name, so each run is reported once and a rerun that
// fails again is a new report.
func neverStartedLabel(s *CheckSuite) string {
	name := suiteName(s)
	url := ""
	if wr := s.WorkflowRun; wr != nil {
		if wr.Workflow.Name != "" {
			name = wr.Workflow.Name
		}
		url = wr.URL
	}
	label := name + " (workflow never started: startup_failure, so its checks and comments will not arrive"
	if url != "" {
		label += "; run " + url
	}
	return label + ")"
}

// ---------------------------------------------------------------------------
// The five classifiers
// ---------------------------------------------------------------------------

// verdictPredicates is the set of classifiers one side of the failing/
// successful mirror uses. The two sides are not symmetric in every predicate:
// the suite-level step and the status-context step differ, the run-verdict
// step differs, and the fallback step uses a DIFFERENT predicate set again
// (failure uses isFailureVerdict, which excludes CANCELLED; success uses
// isSuccessConclusion, which includes SKIPPED). A single parameterised helper
// therefore needs one predicate per step, not one for the whole function.
type verdictPredicates struct {
	// suiteConclusion classifies a suite's OWN conclusion, used when the
	// suite carries no runs and is not the container app.
	suiteConclusion func(string) bool
	// commitState classifies an old-style status context's state.
	commitState func(string) bool
	// verdict classifies the winning run's conclusion.
	verdict func(string) bool
	// fallback classifies a run's conclusion when the name has no verdict at
	// all. Deliberately distinct from verdict.
	fallback func(string) bool
	// neverStarted claims a workflow run that ended before it created any check
	// run. It is a failure, and only a failure: no side reads it as success.
	neverStarted bool
}

// failingPredicates classify the red side of the mirror.
//
// The two sides are declared as ONE table rather than two constructors, because
// two constructors over the same four fields are themselves a duplicate pair:
// the table keeps the symmetry visible in a single place, and each row names
// its own side.
var verdictPredicateTable = []struct {
	side string
	p    verdictPredicates
}{
	{"failure", verdictPredicates{
		suiteConclusion: isFailureConclusion,
		commitState:     func(s string) bool { return failureCommitStates[s] },
		verdict:         isFailureVerdict,
		fallback:        isFailureConclusion,
		neverStarted:    true,
	}},
	{"success", verdictPredicates{
		suiteConclusion: isSuccessConclusion,
		commitState:     func(s string) bool { return successCommitStates[s] },
		verdict:         isSuccessConclusion,
		fallback:        isSuccessConclusion,
	}},
}

// predicatesFor returns the predicate set for one side of the mirror.
func predicatesFor(side string) verdictPredicates {
	for _, row := range verdictPredicateTable {
		if row.side == side {
			return row.p
		}
	}
	panic("unknown verdict side: " + side)
}

// checkNameRuns is one check name's runs across the payload, plus the fact a
// name's verdict needs beyond the runs themselves.
type checkNameRuns struct {
	// Runs is every run of the name, in payload order, across every suite. A
	// rerun gets a suite of its own, so the superseded attempt and its
	// replacement sit under different suites on the same head commit.
	Runs []CheckRun
	// SuiteOpen is true when a run of the name sits in a suite that has not
	// concluded. Such a suite can still post another run of the name, which is
	// the replacement a superseded attempt is waiting for.
	SuiteOpen bool
}

// classifiedChecks collects the names that one side of the failing/successful
// mirror claims: a suite's own conclusion when the suite carries no runs and
// is not the container app, an old-style status context in a matching state,
// and a run name whose winning verdict matches.
//
// The two sides share this body because the RULES are the same rules read
// through different classifiers: classification is per NAME across all runs,
// never per run (measured 2026-08-18), and a name whose latest verdict does
// not match is not claimed at all.
func classifiedChecks(v HeadCommitView, p verdictPredicates) []string {
	var out []string
	seen := map[string]bool{}
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	// The suite rules run before the name rules, so the order a verdict renders
	// names its checks in stays stable from one read to the next.
	walkSuites(v, func(suite *CheckSuite) {
		// A suite's own conclusion is a result ONLY when the suite carries no
		// runs — a lone non-container check (e.g. the "CI" app) that concluded
		// CANCELLED and produced nothing. Where runs exist, classification
		// defers to them per name; where the app is the container, an empty
		// suite is not a check at all (see suiteCarriesRuns).
		if p.suiteConclusion(suite.Conclusion) && !suiteCarriesRuns(suite) && !isContainerApp(suite) {
			add(suiteName(suite))
		}
		if p.neverStarted && suiteNeverStarted(suite) {
			add(neverStartedLabel(suite))
		}
	})
	for _, c := range v.Commits {
		if c.Status == nil {
			continue
		}
		for _, ctx := range c.Status.Contexts {
			if p.commitState(ctx.State) {
				add(ctx.Context)
			}
		}
	}
	byName, order := checkRunsByName(v)
	for _, name := range order {
		e := byName[name]
		// A name whose newest attempt has not settled is PENDING, whichever side
		// is asking: the newest attempt is the one that decides, and it has not
		// reached a verdict (issues #209, #243, #244). It belongs to
		// pendingChecks and must not be claimed here — neither as green on the
		// strength of a superseded attempt, nor as red for a cancellation a
		// replacement took over.
		if namePending(e) {
			continue
		}
		if ver, ok := runVerdict(e.Runs); ok {
			if p.verdict(ver.Conclusion) {
				add(name)
			}
			continue
		}
		// No verdict at all: fall back to any failure-shaped conclusion (a cancelled
		// suite that ran and was the only record still reads red, never green).
		for _, r := range e.Runs {
			if p.fallback(r.Conclusion) {
				add(name)
				break
			}
		}
	}
	return out
}

// walkSuites invokes fn once per check suite in the payload, in payload order.
func walkSuites(v HeadCommitView, fn func(suite *CheckSuite)) {
	for _, c := range v.Commits {
		for j := range c.Suites.Nodes {
			fn(&c.Suites.Nodes[j])
		}
	}
}

// checkRunsByName groups every check run in the view by its check NAME, in the
// order the payload first named them. Iterating the grouping map directly
// would make a result — and therefore the sentence a green verdict renders,
// and the passed_checks a client reads — differ from one read of the same
// commit to the next, which is a coin flip in a message, not a preference.
func checkRunsByName(v HeadCommitView) (map[string]*checkNameRuns, []string) {
	byName := map[string]*checkNameRuns{}
	var order []string
	walkSuites(v, func(suite *CheckSuite) {
		open := isPendingStatus(suite.Status)
		for i := range suite.CheckRuns.Nodes {
			run := &suite.CheckRuns.Nodes[i]
			name := checkRunName(suite, run)
			if name == "" {
				continue
			}
			e := byName[name]
			if e == nil {
				e = &checkNameRuns{}
				byName[name] = e
				order = append(order, name)
			}
			e.Runs = append(e.Runs, *run)
			if open {
				e.SuiteOpen = true
			}
		}
	})
	return byName, order
}

// checkRunName is the name a check run is classified under: its own name, or
// the suite's name for the rare run that carries none.
func checkRunName(suite *CheckSuite, run *CheckRun) string {
	if run.Name != "" {
		return run.Name
	}
	return suiteName(suite)
}

// namePending reports whether a check name's newest attempt can still produce a
// verdict, which makes the name pending rather than failing or passing.
//
// A run that has not finished can still produce a verdict. And when no attempt
// ever produced one, a suite that has not concluded can still post another run
// of the name, which is the replacement a superseded attempt waits for. That
// second reading is measured, not hypothetical: on a head read on 2026-11-28 a
// job concluded CANCELLED at 22:42:28 while its suite stayed in progress, the
// replacement run started 28 seconds later, and a watch that read in between
// reported the cancellation as the check's verdict.
func namePending(e *checkNameRuns) bool {
	for i := range e.Runs {
		// A terminal run whose conclusion is not one the verdict tables
		// classify has not settled either. GitHub reports the run's status as
		// COMPLETED a moment before its conclusion is published, and a read in
		// that window carries the run (so it is in ObservedChecks and the
		// missing-check guard has nothing to withhold) while the conclusion
		// matches neither side. Measured on elecnix/bellwether#611 on
		// 2026-12-02: eight checks passed, `test` had completed in the API's
		// record with conclusion FAILURE at 19:24:16Z, the read at 19:24:24Z
		// saw the run with no conclusion yet, and ci-all-green fired over it.
		// The same guard covers a conclusion value added to GitHub's enum after
		// this build: an unclassified value must hold the check out of green
		// rather than vanish from every list.
		//
		// An attempt a later one provably replaced is not the check's state:
		// a superseded record with no conclusion must not hold a name pending
		// after its replacement passed. The newest-run rule is the same one
		// runIsUnsettled applies to a live attempt (issues #209, #243, #244).
		if r := &e.Runs[i]; r.Status == "COMPLETED" && !conclusionSettles(r.Conclusion) && !runSupersededByLaterAttempt(r, e.Runs) {
			return true
		}
	}
	if _, ok := runVerdict(e.Runs); !ok && e.SuiteOpen {
		return true
	}
	return namesUnsettled(e.Runs)
}

// runSupersededByLaterAttempt reports whether another run of the same name
// started after r, which makes r a superseded record rather than the check's
// state. A run whose start time is missing or unparseable cannot prove its
// replacement came later, so it keeps its claim; the conservative side is the
// one that withholds a green rather than one that publishes a false one.
func runSupersededByLaterAttempt(r *CheckRun, runs []CheckRun) bool {
	started, err := time.Parse(time.RFC3339, r.StartedAt)
	if err != nil {
		return false
	}
	for i := range runs {
		other := &runs[i]
		if other == r {
			continue
		}
		otherStarted, err := time.Parse(time.RFC3339, other.StartedAt)
		if err != nil {
			continue
		}
		if otherStarted.After(started) {
			return true
		}
	}
	return false
}

// conclusionSettles reports whether a check-run conclusion is one the verdict
// tables classify. SUCCESS and its non-failing siblings settle a check as
// passed; FAILURE, ERROR, TIMED_OUT and ACTION_REQUIRED settle it as failed;
// SKIPPED, CANCELLED and STALE are non-verdicts that settle it as neither. Any
// other value, including an empty conclusion while GitHub publishes it, means
// the run has not reached a verdict this build can read.
func conclusionSettles(c string) bool {
	return isFailureConclusion(c) || nonVerdictConclusions[c] || successConclusions[c]
}

// namesUnsettled reports whether a name carries a run that can still produce a
// verdict, which makes the name pending rather than failing or passing.
func namesUnsettled(runs []CheckRun) bool {
	for i := range runs {
		if runIsUnsettled(&runs[i], runs) {
			return true
		}
	}
	return false
}

// failingChecks collects names of failing check suites/runs plus old-style
// status contexts in FAILURE/ERROR states.
func failingChecks(v HeadCommitView) []string {
	return classifiedChecks(v, predicatesFor("failure"))
}

// successfulChecks collects names of check suites/runs that finished without
// failing, plus old-style status contexts in the SUCCESS state.
//
// This is the positive evidence that CI ran: failingChecks and pendingChecks
// are both empty whether every check passed or no check has been created yet,
// and only the former should be reported as green.
func successfulChecks(v HeadCommitView) []string {
	return classifiedChecks(v, predicatesFor("success"))
}

// pendingChecks collects names of pending check suites plus old-style status
// contexts in PENDING/EXPECTED states. It also reports a check whose newest
// attempt is still in flight under a suite that reads COMPLETED, which the
// suite's own status misses (issues #209, #243).
func pendingChecks(v HeadCommitView) []string {
	var out []string
	seen := map[string]bool{}
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	// covered names the checks whose own suite already reports the pending
	// state, so the name pass does not repeat what the suite pass said.
	covered := map[string]bool{}
	walkSuites(v, func(suite *CheckSuite) {
		// A suite with no runs carries no verdict, whichever app owns it.
		// GitHub creates one suite per installed App on every push, and an
		// App that never posts a run leaves its suite queued forever, so
		// counting it would hold the pull request out of green for good.
		// Where the suite DOES carry runs, the app name is reported — the
		// run is genuinely in flight and the suite clears when it concludes.
		if !isPendingStatus(suite.Status) || !suiteHasRuns(suite) {
			return
		}
		add(suiteName(suite))
		for i := range suite.CheckRuns.Nodes {
			covered[checkRunName(suite, &suite.CheckRuns.Nodes[i])] = true
		}
	})
	byName, order := checkRunsByName(v)
	for _, name := range order {
		if covered[name] {
			continue
		}
		// A name whose newest attempt has not settled is in flight (#209, #243):
		// a rerun starts under a suite whose own status still reads COMPLETED,
		// so the suite pass above cannot see it.
		if namePending(byName[name]) {
			add(name)
		}
	}
	for _, c := range v.Commits {
		if c.Status == nil {
			continue
		}
		for _, ctx := range c.Status.Contexts {
			if pendingCommitStates[ctx.State] {
				add(ctx.Context)
			}
		}
	}
	return out
}

// ChecksInFlight reports whether the view carries a check that has not
// finished. It IS the pending verdict, read as a yes-or-no answer, so a caller
// cannot hold a different definition from the one the watch reports: a run
// that is live but provably older than a settled attempt of its name is an
// abandoned attempt, and neither reader counts it.
func ChecksInFlight(v HeadCommitView) bool {
	return len(pendingChecks(v)) > 0
}

// truncatedSuites reports whether the check-suites payload was truncated —
// the API reported more suites than were returned in nodes. When true, the
// verdict is degraded: awaiting checks may report checks as absent that
// actually ran in the dropped suites.
func truncatedSuites(v HeadCommitView) bool {
	for _, c := range v.Commits {
		if c.Suites.TotalCount > len(c.Suites.Nodes) {
			return true
		}
		for j := range c.Suites.Nodes {
			suite := &c.Suites.Nodes[j]
			if suite.CheckRuns.TotalCount > len(suite.CheckRuns.Nodes) {
				return true
			}
		}
	}
	return false
}

// allPresentCheckNames collects every check name visible in the payload —
// suite names, individual run names, and old-style status context names.
func allPresentCheckNames(v HeadCommitView) map[string]bool {
	names := map[string]bool{}
	for _, c := range v.Commits {
		for j := range c.Suites.Nodes {
			suite := &c.Suites.Nodes[j]
			if sn := suiteName(suite); sn != "" {
				names[sn] = true
			}
			for _, run := range suite.CheckRuns.Nodes {
				if run.Name != "" {
					names[run.Name] = true
				}
			}
		}
		if c.Status != nil {
			for _, ctx := range c.Status.Contexts {
				if ctx.Context != "" {
					names[ctx.Context] = true
				}
			}
		}
	}
	return names
}

// awaitingChecks returns required context names that are entirely absent from
// the check-suites/status payload. A check that is present but not successful
// is still tracked by failingChecks / pendingChecks — awaiting means the check
// has not been created at all.
func awaitingChecks(v HeadCommitView, required []string) []string {
	present := allPresentCheckNames(v)
	var out []string
	seen := map[string]bool{}
	for _, ctx := range required {
		if present[ctx] {
			continue
		}
		if !seen[ctx] {
			seen[ctx] = true
			out = append(out, ctx)
		}
	}
	return out
}

// extractAnnotations collects annotations from all check runs across all
// check suites of the head commit, filtered by levels and by check name. It
// also detects truncation: when any check run has totalCount >= 10 (the
// per-step GitHub cap) or totalCount > len(nodes) (our first: 50 page is
// full), the returned truncated flag is true and the URL points to the first
// such run's permalink.
//
// The check-name filter runs next to the level filter because both are
// snapshot-time decisions: an annotation the operator does not want must
// never reach the snapshot, or it would show up as a "new" annotation in the
// diff on every poll.
// suitesDropped reports whether the payload carried fewer suites than GitHub
// said it had, which means some check runs never reached us. It is the same
// fact as Truncated for this purpose: an absent check cannot prove a filter
// wrong, because the check that matches may be in the part that was cut off. The
// two are separate conditions — Truncated covers runs and annotations within a
// suite, this covers whole suites — and a filter can be falsely accused by
// either.
func suitesDropped(v HeadCommitView) bool {
	for _, c := range v.Commits {
		if c.Suites.TotalCount > len(c.Suites.Nodes) {
			return true
		}
	}
	return false
}

// unmatchedUnless suppresses the unmatched-filter report when the payload that
// would prove it is incomplete.
func unmatchedUnless(incomplete bool, filter *AnnotationChecks, observed []string) []string {
	if incomplete {
		return nil
	}
	return filter.Unmatched(observed)
}

func extractAnnotations(v HeadCommitView, levels *AnnotationLevels, checks *AnnotationChecks) (annotations []AnnotationSummary, truncated bool, url string, observed []string) {
	var out []AnnotationSummary
	seen := map[string]bool{}
	// Every run name is recorded before the filter runs, so a filter that
	// matches nothing can be told what it failed to match.
	seenChecks := map[string]bool{}
	for _, c := range v.Commits {
		for j := range c.Suites.Nodes {
			suite := &c.Suites.Nodes[j]
			for _, run := range suite.CheckRuns.Nodes {
				// The filter runs first: a check the operator excluded cannot make
				// the payload "truncated", or a muted check would keep warning that
				// annotations may be missing from a set nobody asked for.
				if run.Name != "" && !seenChecks[strings.ToLower(run.Name)] {
					seenChecks[strings.ToLower(run.Name)] = true
					observed = append(observed, run.Name)
				}
				if !checks.Allows(run.Name) {
					continue
				}
				runAnns := run.Annotations
				if runAnns.TotalCount >= 10 && !truncated {
					truncated = true
					url = run.Permalink
				}
				if runAnns.TotalCount > len(runAnns.Nodes) && !truncated {
					truncated = true
					if url == "" {
						url = run.Permalink
					}
				}
				for _, ann := range runAnns.Nodes {
					if !levels.Allows(ann.Level) {
						continue
					}
					s := AnnotationSummary{
						CheckName: run.Name,
						Path:      ann.Path,
						Line:      ann.Location.Start.Line,
						Level:     ann.Level,
						Title:     ann.Title,
						Message:   ann.Message,
					}
					key := annotationKey(s)
					if !seen[key] {
						seen[key] = true
						out = append(out, s)
					}
				}
			}
		}
	}
	return out, truncated, url, observed
}
