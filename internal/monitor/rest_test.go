package monitor

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/internal/ghcli"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restPRAPI serves the REST endpoints FetchPRViaREST reads. The payloads use
// the field names and lower-case enum values GitHub's REST API returns.
func restPRAPI(t *testing.T, pull map[string]any, served map[string]int) *fakeAPI {
	t.Helper()
	return &fakeAPI{
		graphqlFunc: func(string, map[string]interface{}, interface{}) error {
			t.Fatal("the REST read must not call GraphQL")
			return nil
		},
		restFunc: func(method, path string, _ map[string]string, _ interface{}, result interface{}) error {
			if method != "GET" {
				return fmt.Errorf("unexpected method %s", method)
			}
			key := path
			if i := strings.IndexByte(key, '?'); i >= 0 {
				key = key[:i]
			}
			served[key]++
			switch key {
			case "repos/o/r/pulls/7":
				return assign(result, pull)
			case "repos/o/r/commits/bbbbbbb/check-runs":
				return assign(result, map[string]any{
					"total_count": 2,
					"check_runs": []map[string]any{
						{
							"name": "build", "status": "completed", "conclusion": "failure",
							"started_at": "2026-09-24T10:00:00Z", "completed_at": "2026-09-24T10:05:00Z",
							"details_url": "https://example.test/build", "html_url": "https://github.com/o/r/runs/1",
							"app":         map[string]any{"name": "GitHub Actions", "slug": "github-actions"},
							"check_suite": map[string]any{"id": 11},
						},
						{
							"name": "lint", "status": "completed", "conclusion": "success",
							"started_at": "2026-09-24T10:00:00Z", "completed_at": "2026-09-24T10:01:00Z",
							"app":         map[string]any{"name": "GitHub Actions", "slug": "github-actions"},
							"check_suite": map[string]any{"id": 11},
						},
						{
							"name": "e2e", "status": "in_progress", "conclusion": nil,
							"app":         map[string]any{"name": "Other CI", "slug": "other-ci"},
							"check_suite": map[string]any{"id": 12},
						},
					},
				})
			case "repos/o/r/commits/bbbbbbb/check-suites":
				return assign(result, map[string]any{
					"total_count": 2,
					"check_suites": []map[string]any{
						{"id": 11, "status": "completed", "conclusion": "failure",
							"app": map[string]any{"name": "GitHub Actions", "slug": "github-actions"}},
						{"id": 12, "status": "in_progress", "conclusion": nil,
							"app": map[string]any{"name": "Other CI", "slug": "other-ci"}},
					},
				})
			case "repos/o/r/commits/bbbbbbb/status":
				return assign(result, map[string]any{
					"state": "failure",
					"statuses": []map[string]any{
						{"state": "failure", "context": "ext-ci", "description": "broke", "target_url": "https://ci.example.test"},
					},
				})
			case "repos/o/r/commits/bbbbbbb":
				return assign(result, map[string]any{
					"sha": "bbbbbbb",
					"commit": map[string]any{
						"message": "Fix the parser\n\nCo-authored-by: Ada <ada@example.test>",
						"author":  map[string]any{"name": "Nick"},
					},
					"author": map[string]any{"login": "nick"},
				})
			}
			return fmt.Errorf("unexpected REST path %s", path)
		},
	}
}

func TestFetchPRViaREST_ReportsMergeHeadAndChecks(t *testing.T) {
	served := map[string]int{}
	api := restPRAPI(t, map[string]any{
		"state": "closed", "merged": true, "merged_at": "2026-09-24T10:10:00Z",
		"merge_commit_sha": "mmmmmmm", "mergeable": nil, "mergeable_state": "unknown",
		"head": map[string]any{"sha": "bbbbbbb"},
	}, served)
	svc := &Service{API: api}

	pr, err := svc.FetchPRViaREST("o", "r", 7, nil)
	require.NoError(t, err)
	assert.Equal(t, "MERGED", pr.State, "REST reports a merged PR as closed+merged; GraphQL calls it MERGED")
	assert.True(t, pr.Merged)
	assert.Equal(t, "UNKNOWN", pr.Mergeable)

	st := Snapshot(pr, SnapshotOptions{Tier: TierStatus})
	assert.True(t, st.Merged)
	assert.Equal(t, []string{"build"}, st.FailingChecks,
		"a failing run already rules out green, so the commit statuses are not read")
	assert.NotEmpty(t, st.PendingChecks, "the in-progress run keeps CI pending")
	assert.Contains(t, st.SuccessfulChecks, "lint")
	assert.Zero(t, served["repos/o/r/commits/bbbbbbb/check-suites"])
	assert.Zero(t, served["repos/o/r/commits/bbbbbbb/status"])
	assert.Equal(t, "bbbbbbb", st.LastCommit.Oid)
	assert.Equal(t, "Fix the parser", st.LastCommit.MessageHeadline)
	assert.Equal(t, "nick", st.LastCommit.Author)
	assert.Equal(t, []string{"Ada"}, st.LastCommit.Coauthors)
	assert.Equal(t, 1, served["repos/o/r/commits/bbbbbbb"], "a new head is read once for its message")
}

func TestFetchPRViaREST_ReusesKnownHeadCommit(t *testing.T) {
	served := map[string]int{}
	api := restPRAPI(t, map[string]any{
		"state": "open", "merged": false, "mergeable": false, "mergeable_state": "dirty",
		"head": map[string]any{"sha": "bbbbbbb"},
	}, served)
	svc := &Service{API: api}

	prev := &PullRequest{State: "OPEN", Commits: CommitNodes{Nodes: []Commit{{Commit: CommitDetails{
		Oid: "bbbbbbb", MessageHeadline: "known headline", Message: "known headline",
	}}}}}
	pr, err := svc.FetchPRViaREST("o", "r", 7, prev)
	require.NoError(t, err)
	assert.Equal(t, "OPEN", pr.State)
	assert.Equal(t, "CONFLICTING", pr.Mergeable)
	assert.Equal(t, "DIRTY", pr.MergeState)
	assert.True(t, Snapshot(pr, SnapshotOptions{}).Conflict)
	assert.Equal(t, "known headline", pr.Commits.Nodes[0].Commit.MessageHeadline)
	assert.Zero(t, served["repos/o/r/commits/bbbbbbb"], "an unchanged head needs no commit read")
}

func TestIsRateLimitError(t *testing.T) {
	assert.True(t, IsRateLimitError(&ghcli.GraphQLError{Errors: []ghcli.GraphQLErrorEntry{{Message: "API rate limit already exceeded for user ID 1."}}}))
	assert.True(t, IsRateLimitError(&ghcli.APIError{StatusCode: 403, Message: "API rate limit exceeded for user ID 1."}))
	assert.True(t, IsRateLimitError(&ghcli.APIError{StatusCode: 429, Message: "Too Many Requests"}))
	assert.False(t, IsRateLimitError(&ghcli.APIError{StatusCode: 404, Message: "Not Found"}))
	assert.False(t, IsRateLimitError(fmt.Errorf("exit status 1")))
	assert.False(t, IsRateLimitError(nil))
}

// checksAPI serves an open PR whose head is ccccccc, with the given check
// suites and check runs. runsTotal is the total_count the check-runs endpoint
// reports; runs are served 100 per page from the runs slice.
func checksAPI(t *testing.T, suites []map[string]any, runs []map[string]any, runsTotal int) *fakeAPI {
	t.Helper()
	return &fakeAPI{restFunc: func(method, path string, _ map[string]string, _ interface{}, result interface{}) error {
		base, query, _ := strings.Cut(path, "?")
		page := 1
		for _, kv := range strings.Split(query, "&") {
			if v, ok := strings.CutPrefix(kv, "page="); ok {
				_, _ = fmt.Sscanf(v, "%d", &page)
			}
		}
		switch base {
		case "repos/o/r/pulls/7":
			return assign(result, map[string]any{"state": "open", "merged": false, "mergeable": true,
				"mergeable_state": "clean", "head": map[string]any{"sha": "ccccccc"}})
		case "repos/o/r/commits/ccccccc/check-suites":
			if page > 1 {
				return assign(result, map[string]any{"total_count": len(suites), "check_suites": []any{}})
			}
			return assign(result, map[string]any{"total_count": len(suites), "check_suites": suites})
		case "repos/o/r/commits/ccccccc/check-runs":
			lo, hi := (page-1)*100, page*100
			if lo > len(runs) {
				lo = len(runs)
			}
			if hi > len(runs) {
				hi = len(runs)
			}
			return assign(result, map[string]any{"total_count": runsTotal, "check_runs": runs[lo:hi]})
		case "repos/o/r/commits/ccccccc/status":
			return assign(result, map[string]any{"state": "success", "statuses": []any{}})
		}
		return fmt.Errorf("unexpected REST path %s", path)
	}}
}

func knownHead() *PullRequest {
	return &PullRequest{State: "OPEN", Commits: CommitNodes{Nodes: []Commit{{Commit: CommitDetails{Oid: "ccccccc", MessageHeadline: "h"}}}}}
}

func suite(id int64, app, slug, status string, conclusion any) map[string]any {
	return map[string]any{"id": id, "status": status, "conclusion": conclusion,
		"app": map[string]any{"name": app, "slug": slug}}
}

func actionsRun(name string, suiteID int64) map[string]any {
	return map[string]any{"name": name, "status": "completed", "conclusion": "success",
		"app":         map[string]any{"name": "GitHub Actions", "slug": "github-actions"},
		"check_suite": map[string]any{"id": suiteID}}
}

// TestFetchPRViaREST_RunlessQueuedSuitesAreNotPending: two third-party suites
// are queued and have no check runs, beside green GitHub Actions suites. An
// App that never posts a run leaves its suite queued forever, so such a suite
// carries no verdict and must not hold CI out of green (see #203). The
// check-suites endpoint still lists them, so a REST read matches GraphQL.
func TestFetchPRViaREST_RunlessQueuedSuitesAreNotPending(t *testing.T) {
	api := checksAPI(t, []map[string]any{
		suite(1, "silent-app", "silent-app", "queued", nil),
		suite(2, "Quiet", "quiet", "queued", nil),
		suite(3, "GitHub Actions", "github-actions", "completed", "success"),
		suite(4, "GitHub Actions", "github-actions", "completed", "success"),
	}, []map[string]any{actionsRun("test", 3), actionsRun("lint", 3), actionsRun("build", 4)}, 3)

	pr, err := (&Service{API: api}).FetchPRViaREST("o", "r", 7, knownHead())
	require.NoError(t, err)
	curr := Snapshot(pr, SnapshotOptions{Tier: TierStatus})
	assert.Empty(t, curr.PendingChecks)
}

// TestFetchPRViaREST_FailingRunlessSuiteFails: a non-container suite that
// concluded failure without check runs is a failing check, as over GraphQL.
func TestFetchPRViaREST_FailingRunlessSuiteFails(t *testing.T) {
	api := checksAPI(t, []map[string]any{
		suite(1, "Lint App", "lint-app", "completed", "failure"),
		suite(3, "GitHub Actions", "github-actions", "completed", "success"),
	}, []map[string]any{actionsRun("test", 3)}, 1)

	pr, err := (&Service{API: api}).FetchPRViaREST("o", "r", 7, knownHead())
	require.NoError(t, err)
	assert.Equal(t, []string{"Lint App"}, Snapshot(pr, SnapshotOptions{}).FailingChecks)
}

// TestFetchPRViaREST_TruncatedRunsMarkTheSnapshot: when the read stops at its
// page cap with runs still unread, the snapshot says it is truncated. The
// verdict is still reported as green, flagged unverified, because withholding
// it left a watch on such a commit silent forever.
func TestFetchPRViaREST_TruncatedRunsMarkTheSnapshot(t *testing.T) {
	runs := make([]map[string]any, 0, 600)
	for i := 0; i < 600; i++ {
		runs = append(runs, actionsRun(fmt.Sprintf("job-%d", i), 3))
	}
	api := checksAPI(t, []map[string]any{suite(3, "GitHub Actions", "github-actions", "completed", "success")}, runs, 600)

	pr, err := (&Service{API: api}).FetchPRViaREST("o", "r", 7, knownHead())
	require.NoError(t, err)
	st := Snapshot(pr, SnapshotOptions{})
	assert.True(t, st.TruncatedSuites, "100 of 600 runs read is an incomplete payload")
	assert.True(t, ciAllGreen(st), "green as far as the read went, and reported unverified, not withheld")
}

// TestFetchPRViaREST_StartupFailureNamesTheWorkflow: the elecnix/your-attention
// shape (2026-11-16). Suite 118867855981 is completed, startup_failure, with no
// check runs, beside a green suite. The suite does not name its workflow, so the
// read asks the head commit's workflow runs, and only when such a suite exists.
func TestFetchPRViaREST_StartupFailureNamesTheWorkflow(t *testing.T) {
	api := checksAPI(t, []map[string]any{
		suite(118867855981, "GitHub Actions", "github-actions", "completed", "startup_failure"),
		suite(3, "GitHub Actions", "github-actions", "completed", "success"),
	}, []map[string]any{actionsRun("test", 3)}, 1)
	checks := api.restFunc
	asked := 0
	api.restFunc = func(method, path string, h map[string]string, b interface{}, result interface{}) error {
		if base, _, _ := strings.Cut(path, "?"); base == "repos/o/r/actions/runs" {
			asked++
			assert.Contains(t, path, "head_sha=ccccccc")
			return assign(result, map[string]any{"total_count": 2, "workflow_runs": []map[string]any{
				{"name": "Cite review", "html_url": startupRunURL, "check_suite_id": 118867855981, "conclusion": "startup_failure"},
				{"name": "CI", "html_url": "https://github.com/o/r/actions/runs/1", "check_suite_id": 3, "conclusion": "success"},
			}})
		}
		return checks(method, path, h, b, result)
	}

	pr, err := (&Service{API: api}).FetchPRViaREST("o", "r", 7, knownHead())
	require.NoError(t, err)
	failing := Snapshot(pr, SnapshotOptions{}).FailingChecks
	require.Len(t, failing, 1)
	assert.Contains(t, failing[0], "Cite review")
	assert.Contains(t, failing[0], startupRunURL)
	assert.Equal(t, 1, asked)
}

// TestFetchPRViaREST_NoEmptyFailedSuiteSkipsTheRunsRead: a PR without a suite
// that never started costs no extra request.
func TestFetchPRViaREST_NoEmptyFailedSuiteSkipsTheRunsRead(t *testing.T) {
	api := checksAPI(t, []map[string]any{
		suite(3, "GitHub Actions", "github-actions", "completed", "success"),
	}, []map[string]any{actionsRun("test", 3)}, 1)
	_, err := (&Service{API: api}).FetchPRViaREST("o", "r", 7, knownHead())
	require.NoError(t, err) // the fake errors on any actions/runs path
}

// TestFetchPRViaREST_StartupFailureSurvivesAFailedNaming: the workflow-runs read
// errors, and the suite is still reported, unnamed.
func TestFetchPRViaREST_StartupFailureSurvivesAFailedNaming(t *testing.T) {
	api := checksAPI(t, []map[string]any{
		suite(118867855981, "GitHub Actions", "github-actions", "completed", "startup_failure"),
	}, nil, 0)
	checks := api.restFunc
	api.restFunc = func(method, path string, h map[string]string, b interface{}, result interface{}) error {
		if strings.Contains(path, "/actions/runs") {
			return fmt.Errorf("rate limited")
		}
		return checks(method, path, h, b, result)
	}
	pr, err := (&Service{API: api}).FetchPRViaREST("o", "r", 7, knownHead())
	require.NoError(t, err)
	failing := Snapshot(pr, SnapshotOptions{}).FailingChecks
	require.Len(t, failing, 1)
	assert.Contains(t, failing[0], "never started")
}

func totalReads(served map[string]int) int {
	n := 0
	for _, c := range served {
		n += c
	}
	return n
}

// TestFetchPRViaREST_UnfinishedChecksCostTwoReads: while a check run fails or
// is still running, CI cannot be green, so a poll reads the pull request and
// one page of check runs, and nothing else. REST mode runs on the account's
// shared REST budget, which other tools need for merges and pull requests.
func TestFetchPRViaREST_UnfinishedChecksCostTwoReads(t *testing.T) {
	served := map[string]int{}
	api := restPRAPI(t, map[string]any{
		"state": "open", "merged": false, "mergeable": true, "mergeable_state": "clean",
		"head": map[string]any{"sha": "bbbbbbb"},
	}, served)
	prev := &PullRequest{State: "OPEN", Commits: CommitNodes{Nodes: []Commit{{Commit: CommitDetails{Oid: "bbbbbbb"}}}}}

	pr, err := (&Service{API: api}).FetchPRViaREST("o", "r", 7, prev)
	require.NoError(t, err)
	assert.Equal(t, 2, totalReads(served), "reads: %v", served)
	assert.Equal(t, 1, served["repos/o/r/pulls/7"])
	assert.Equal(t, 1, served["repos/o/r/commits/bbbbbbb/check-runs"])
	assert.Contains(t, Snapshot(pr, SnapshotOptions{}).FailingChecks, "build")
}

// greenRunsAPI serves an open PR at head ccccccc whose check runs all passed,
// with a failing commit status that only the status endpoint reveals.
func greenRunsAPI(t *testing.T, served map[string]int) *fakeAPI {
	t.Helper()
	return &fakeAPI{restFunc: func(method, path string, _ map[string]string, _ interface{}, result interface{}) error {
		base, _, _ := strings.Cut(path, "?")
		served[base]++
		switch base {
		case "repos/o/r/pulls/7":
			return assign(result, map[string]any{"state": "open", "merged": false, "mergeable": true,
				"mergeable_state": "clean", "head": map[string]any{"sha": "ccccccc"}})
		case "repos/o/r/commits/ccccccc":
			return assign(result, map[string]any{"commit": map[string]any{"message": "h", "author": map[string]any{"name": "N"}}})
		case "repos/o/r/commits/ccccccc/check-runs":
			return assign(result, map[string]any{"total_count": 2, "check_runs": []map[string]any{
				actionsRun("test", 3), actionsRun("lint", 3)}})
		case "repos/o/r/commits/ccccccc/check-suites":
			return assign(result, map[string]any{"total_count": 1, "check_suites": []map[string]any{
				suite(3, "GitHub Actions", "github-actions", "completed", "success")}})
		case "repos/o/r/commits/ccccccc/status":
			return assign(result, map[string]any{"state": "success", "statuses": []map[string]any{
				{"state": "success", "context": "ext-ci", "description": "", "target_url": "https://ci.example.test"}}})
		}
		return fmt.Errorf("unexpected REST path %s", path)
	}}
}

// TestFetchPRViaREST_GreenRunsAreConfirmedOncePerHead: when every check run
// passed, the read confirms green with the check suites and the commit
// statuses. The next poll of the same head with the same runs reuses that
// confirmation and costs two reads again.
func TestFetchPRViaREST_GreenRunsAreConfirmedOncePerHead(t *testing.T) {
	served := map[string]int{}
	svc := &Service{API: greenRunsAPI(t, served)}

	first, err := svc.FetchPRViaREST("o", "r", 7, knownHead())
	require.NoError(t, err)
	assert.Equal(t, 4, totalReads(served), "pull, runs, suites and statuses: %v", served)
	assert.Empty(t, Snapshot(first, SnapshotOptions{}).FailingChecks)

	clear(served)
	second, err := svc.FetchPRViaREST("o", "r", 7, first)
	require.NoError(t, err)
	assert.Equal(t, 2, totalReads(served), "an unchanged green head reuses its confirmation: %v", served)
	assert.Empty(t, Snapshot(second, SnapshotOptions{}).FailingChecks, "the reused statuses still pass CI")
}

// TestFetchPRViaREST_ChangedRunsConfirmAgain: a previous payload for the same
// head that settled green, but over a different set of check runs, is no
// confirmation for the current runs. prev is confirmed and every suite in it
// completed, so the changed runs are the only reason to read again.
func TestFetchPRViaREST_ChangedRunsConfirmAgain(t *testing.T) {
	served := map[string]int{}
	prev := knownHead()
	prev.Commits.Nodes[0].Commit.CheckSuites = SuiteNodes{TotalCount: 1, Nodes: []CheckSuite{{
		Status: "COMPLETED", Conclusion: "SUCCESS",
		CheckRuns: RunNodes{TotalCount: 1, Nodes: []CheckRun{
			{Name: "test", Status: "COMPLETED", Conclusion: "SUCCESS"},
		}},
	}}}
	prev.Commits.Nodes[0].Commit.restConfirmedAt = time.Now()
	_, err := (&Service{API: greenRunsAPI(t, served)}).FetchPRViaREST("o", "r", 7, prev)
	require.NoError(t, err)
	assert.Equal(t, 1, served["repos/o/r/commits/ccccccc/check-suites"], "the runs now include lint, so green is confirmed again")
	assert.Equal(t, 1, served["repos/o/r/commits/ccccccc/status"])
}

// TestFetchPRViaREST_UnsettledConfirmationIsReadAgain: green runs beside a
// third-party suite that is still queued, or a commit status still pending,
// settle nothing. The next poll reads the suites and statuses again, so a
// suite that later fails without runs is reported.
func TestFetchPRViaREST_UnsettledConfirmationIsReadAgain(t *testing.T) {
	served := map[string]int{}
	suiteState := map[string]any{"status": "queued", "conclusion": nil}
	statusState := "pending"
	api := greenRunsAPI(t, served)
	green := api.restFunc
	api.restFunc = func(method, path string, h map[string]string, b interface{}, result interface{}) error {
		base, _, _ := strings.Cut(path, "?")
		switch base {
		case "repos/o/r/commits/ccccccc/check-suites":
			served[base]++
			return assign(result, map[string]any{"total_count": 2, "check_suites": []map[string]any{
				suite(3, "GitHub Actions", "github-actions", "completed", "success"),
				suite(9, "Third Party", "third-party", suiteState["status"].(string), suiteState["conclusion"]),
			}})
		case "repos/o/r/commits/ccccccc/status":
			served[base]++
			return assign(result, map[string]any{"state": statusState, "statuses": []map[string]any{
				{"state": statusState, "context": "ext-ci", "description": "", "target_url": "https://ci.example.test"}}})
		}
		return green(method, path, h, b, result)
	}
	svc := &Service{API: api}

	first, err := svc.FetchPRViaREST("o", "r", 7, knownHead())
	require.NoError(t, err)
	assert.True(t, first.Commits.Nodes[0].Commit.restConfirmedAt.IsZero(), "a queued suite or pending status settles nothing")

	suiteState["status"], suiteState["conclusion"] = "completed", "failure"
	statusState = "success"
	clear(served)
	second, err := svc.FetchPRViaREST("o", "r", 7, first)
	require.NoError(t, err)
	assert.Equal(t, 1, served["repos/o/r/commits/ccccccc/check-suites"], "the unsettled read is read again")
	assert.Equal(t, []string{"Third Party"}, Snapshot(second, SnapshotOptions{}).FailingChecks)
	assert.True(t, second.Commits.Nodes[0].Commit.restConfirmedAt.IsZero(), "a failing suite is read again too")
}

// TestFetchPRViaREST_FailingStatusIsReadAgainUntilItPasses: a retried
// external check posts a new commit status at the same head without creating
// a check run, so the run set alone cannot say the head is unchanged. While
// the confirmation found a failure it is read again every poll, and the pass
// that follows is reported.
func TestFetchPRViaREST_FailingStatusIsReadAgainUntilItPasses(t *testing.T) {
	served := map[string]int{}
	state := "failure"
	api := greenRunsAPI(t, served)
	green := api.restFunc
	api.restFunc = func(method, path string, h map[string]string, b interface{}, result interface{}) error {
		if base, _, _ := strings.Cut(path, "?"); base == "repos/o/r/commits/ccccccc/status" {
			served[base]++
			return assign(result, map[string]any{"state": state, "statuses": []map[string]any{
				{"state": state, "context": "ext-ci", "description": "", "target_url": "https://ci.example.test"}}})
		}
		return green(method, path, h, b, result)
	}
	svc := &Service{API: api}

	first, err := svc.FetchPRViaREST("o", "r", 7, knownHead())
	require.NoError(t, err)
	assert.Equal(t, []string{"ext-ci"}, Snapshot(first, SnapshotOptions{}).FailingChecks)
	assert.True(t, first.Commits.Nodes[0].Commit.restConfirmedAt.IsZero(), "a failing confirmation is not reused")

	clear(served)
	second, err := svc.FetchPRViaREST("o", "r", 7, first)
	require.NoError(t, err)
	assert.Equal(t, 1, served["repos/o/r/commits/ccccccc/status"], "the failing status is read again")

	state = "success"
	third, err := svc.FetchPRViaREST("o", "r", 7, second)
	require.NoError(t, err)
	assert.Empty(t, Snapshot(third, SnapshotOptions{}).FailingChecks, "the retried check passed")
	assert.False(t, third.Commits.Nodes[0].Commit.restConfirmedAt.IsZero())
}

// TestFetchPRViaREST_StaleConfirmationIsReadAgain: a green confirmation
// stands for restConfirmTTL. After it, the next read pays the suites and
// statuses again, so a status re-posted at the same head is seen.
func TestFetchPRViaREST_StaleConfirmationIsReadAgain(t *testing.T) {
	served := map[string]int{}
	svc := &Service{API: greenRunsAPI(t, served)}
	first, err := svc.FetchPRViaREST("o", "r", 7, knownHead())
	require.NoError(t, err)

	prev := first
	prev.Commits.Nodes[0].Commit.restConfirmedAt = time.Now().Add(-restConfirmTTL - time.Second)
	clear(served)
	_, err = svc.FetchPRViaREST("o", "r", 7, prev)
	require.NoError(t, err)
	assert.Equal(t, 1, served["repos/o/r/commits/ccccccc/check-suites"], "a stale confirmation is read again")
	assert.Equal(t, 1, served["repos/o/r/commits/ccccccc/status"])
}

// TestFetchPRViaREST_ReuseDoesNotRenewTheConfirmation: a poll that reuses the
// confirmation carries its original time, so repeated polls inside the
// window cannot hold it open past restConfirmTTL.
func TestFetchPRViaREST_ReuseDoesNotRenewTheConfirmation(t *testing.T) {
	served := map[string]int{}
	svc := &Service{API: greenRunsAPI(t, served)}
	first, err := svc.FetchPRViaREST("o", "r", 7, knownHead())
	require.NoError(t, err)
	stamp := first.Commits.Nodes[0].Commit.restConfirmedAt
	require.False(t, stamp.IsZero())

	clear(served)
	second, err := svc.FetchPRViaREST("o", "r", 7, first)
	require.NoError(t, err)
	assert.Equal(t, stamp, second.Commits.Nodes[0].Commit.restConfirmedAt,
		"a reuse keeps the time of the read that confirmed")
	assert.Equal(t, 2, totalReads(served), "the second poll reuses: %v", served)
}
