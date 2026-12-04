package monitor

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/elecnix/gh-monitor/internal/prefs"
	"github.com/elecnix/gh-monitor/internal/resolver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// suiteServer fakes GitHub's checkSuites connection on one commit the way the
// API pages it: suites are in creation order, `last: N` returns the newest N
// before the `before` cursor, totalCount is every suite on the commit, and
// pageInfo says whether older suites remain. The page size is read from the
// query text, so the fake answers whatever the query asks for and no more.
type suiteServer struct {
	oid     string
	suites  []fakeSuite
	queries []string
	vars    []map[string]interface{}
}

type fakeSuite struct {
	job        string
	status     string
	conclusion string
}

var suitesLastRE = regexp.MustCompile(`checkSuites\(last: (\d+)`)

func newSuiteServer(n int) *suiteServer {
	s := &suiteServer{oid: "head53"}
	for i := 0; i < n; i++ {
		s.suites = append(s.suites, fakeSuite{job: fmt.Sprintf("job-%02d", i), status: "COMPLETED", conclusion: "SUCCESS"})
	}
	return s
}

// page answers one checkSuites read: the newest pageSize suites before the
// cursor in vars, oldest first, as GitHub returns a `last:` page.
func (s *suiteServer) page(query string, vars map[string]interface{}) (map[string]any, error) {
	m := suitesLastRE.FindStringSubmatch(query)
	if m == nil {
		return nil, fmt.Errorf("query reads no check suites")
	}
	pageSize, _ := strconv.Atoi(m[1])
	end := len(s.suites)
	if before, ok := vars["before"].(string); ok && before != "" {
		end, _ = strconv.Atoi(strings.TrimPrefix(before, "cursor-"))
	}
	start := max(0, end-pageSize)
	nodes := []map[string]any{}
	for i := start; i < end; i++ {
		su := s.suites[i]
		run := map[string]any{"name": su.job, "status": su.status}
		suite := map[string]any{"status": su.status, "app": map[string]any{"name": "GitHub Actions", "slug": "github-actions"}}
		if su.conclusion != "" {
			run["conclusion"] = su.conclusion
			suite["conclusion"] = su.conclusion
		}
		suite["workflowRun"] = map[string]any{"url": "https://example.invalid/run/" + su.job, "workflow": map[string]any{"name": "wf-" + su.job}}
		suite["checkRuns"] = map[string]any{"nodes": []map[string]any{run}}
		nodes = append(nodes, suite)
	}
	return map[string]any{
		"totalCount": len(s.suites),
		"nodes":      nodes,
		"pageInfo":   map[string]any{"hasPreviousPage": start > 0, "startCursor": cursorOf(start)},
	}, nil
}

func (s *suiteServer) api() *fakeAPI {
	return &fakeAPI{graphqlFunc: func(query string, vars map[string]interface{}, result interface{}) error {
		s.queries = append(s.queries, query)
		s.vars = append(s.vars, vars)
		suites, err := s.page(query, vars)
		if err != nil {
			return err
		}
		commit := map[string]any{"oid": s.oid, "messageHeadline": "headline", "checkSuites": suites}
		switch {
		case strings.Contains(query, "query MonitorPR("):
			return assign(result, map[string]any{"repository": map[string]any{"pullRequest": map[string]any{
				"state": "OPEN", "mergeable": "MERGEABLE",
				"commits": map[string]any{"nodes": []map[string]any{{"commit": commit}}},
			}}})
		case strings.Contains(query, "query MonitorRef("):
			return assign(result, map[string]any{"repository": map[string]any{"ref": map[string]any{"target": commit}}})
		default: // the commit query and the older-suites page both read repository.object
			return assign(result, map[string]any{"repository": map[string]any{"object": commit}})
		}
	}}
}

// olderSuitePages counts the follow-up reads of older check suites.
func (s *suiteServer) olderSuitePages() int {
	n := 0
	for _, q := range s.queries {
		if strings.Contains(q, "MonitorSuitesPage") {
			n++
		}
	}
	return n
}

func pollSuites(t *testing.T, svc *Service) (*PullRequest, *PRStatus) {
	t.Helper()
	resp, err := svc.FetchWithTier(&resolver.Identity{Owner: "o", Repo: "r"}, 7, TierNoAnnotations)
	require.NoError(t, err)
	pr := resp.Repository.PullRequest
	return pr, Snapshot(pr, SnapshotOptions{Tier: TierNoAnnotations})
}

// TestSuitePaging_ReadsEverySuiteOfA53SuiteHead: the snapshot query reads the
// newest 50 check suites. A head commit with 53 suites used to leave three
// unread, so every read was truncated and the watch never went green.
func TestSuitePaging_ReadsEverySuiteOfA53SuiteHead(t *testing.T) {
	srv := newSuiteServer(53)
	svc := &Service{API: srv.api()}

	pr, status := pollSuites(t, svc)
	suites := pr.Commits.Nodes[0].Commit.CheckSuites
	require.Len(t, suites.Nodes, 53, "every suite on the head reaches the payload")
	assert.Equal(t, 53, suites.TotalCount)
	assert.Equal(t, "job-00", suites.Nodes[0].CheckRuns.Nodes[0].Name, "the oldest suite comes first")
	assert.Equal(t, "job-52", suites.Nodes[52].CheckRuns.Nodes[0].Name, "the newest page stays last")
	assert.Equal(t, 1, srv.olderSuitePages())
	assert.Equal(t, 1.0, pr.ExtraGraphQLPoints(), "the older page is one more point for the pacer")
	assert.Equal(t, srv.oid, srv.vars[1]["oid"], "the older page is read from the head commit")

	assert.False(t, status.TruncatedSuites)
	assert.True(t, ciAllGreen(status))
}

// TestWatch_GreenAfterARerunOnA53SuiteHead is the reproduction: a watch arms
// while a re-run is in progress on a head with 53 suites, and the re-run
// finishes green. The watch must report ci-all-green, verified.
func TestWatch_GreenAfterARerunOnA53SuiteHead(t *testing.T) {
	srv := newSuiteServer(53)
	srv.suites[1] = fakeSuite{job: "job-01", status: "IN_PROGRESS"} // one of the three oldest suites
	svc := &Service{API: srv.api()}

	_, prev := pollSuites(t, svc)
	require.Contains(t, prev.PendingChecks, "GitHub Actions", "the re-run in the oldest page is seen in flight")
	assert.False(t, ciAllGreen(prev))

	srv.suites[1] = fakeSuite{job: "job-01", status: "COMPLETED", conclusion: "SUCCESS"}
	_, curr := pollSuites(t, svc)

	events := Diff(prev, curr)
	require.Len(t, events, 1)
	require.Equal(t, EventCIAllGreen, events[0].Type)

	opts := greenOpts()
	n := Render(opts.update(curr, events[0]), prefs.DefaultPreferences(), 0)
	assert.False(t, n.GreenUnverified)
	assert.NotContains(t, n.Message, "truncated")
	assert.Contains(t, n.PassedChecks, "job-01")
}

// TestSuitePaging_StopsAtTheCapAndReportsTruncation: the read stops after
// nine older pages, 500 suites in all, as many as the REST fallback reads.
// What it could not read is still reported as a truncated payload.
func TestSuitePaging_StopsAtTheCapAndReportsTruncation(t *testing.T) {
	srv := newSuiteServer(600)
	svc := &Service{API: srv.api()}

	pr, status := pollSuites(t, svc)
	assert.Len(t, pr.Commits.Nodes[0].Commit.CheckSuites.Nodes, 500)
	assert.Equal(t, 9, srv.olderSuitePages())
	assert.Equal(t, 9.0, pr.ExtraGraphQLPoints())
	assert.True(t, status.TruncatedSuites, "100 unread suites are an incomplete payload")
}

// TestSuitePaging_AFailedPageFailsThePoll: a page that cannot be read is a
// failed read, not a shorter list. The suites read so far would be a
// truncated payload that looks complete to no one, and the previous snapshot
// is the better answer.
func TestSuitePaging_AFailedPageFailsThePoll(t *testing.T) {
	srv := newSuiteServer(53)
	api := srv.api()
	inner := api.graphqlFunc
	api.graphqlFunc = func(query string, vars map[string]interface{}, result interface{}) error {
		if strings.Contains(query, "MonitorSuitesPage") {
			return fmt.Errorf("resource limits exceeded")
		}
		return inner(query, vars, result)
	}
	_, err := (&Service{API: api}).FetchWithTier(&resolver.Identity{Owner: "o", Repo: "r"}, 7, TierNoAnnotations)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "older check suites")
}

// TestSuitePaging_ACursorThatDoesNotAdvanceFailsThePoll: reading the same
// page forever would spend the budget and never reach the oldest suite.
func TestSuitePaging_ACursorThatDoesNotAdvanceFailsThePoll(t *testing.T) {
	srv := newSuiteServer(53)
	api := srv.api()
	inner := api.graphqlFunc
	api.graphqlFunc = func(query string, vars map[string]interface{}, result interface{}) error {
		if strings.Contains(query, "MonitorSuitesPage") {
			vars = map[string]interface{}{} // answer the newest page again
		}
		return inner(query, vars, result)
	}
	_, err := (&Service{API: api}).FetchWithTier(&resolver.Identity{Owner: "o", Repo: "r"}, 7, TierNoAnnotations)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not advance")
}

// TestSuitePaging_RefAndCommitReadsPageToo: the ref and commit queries carry
// the same checkSuites(last: 50) read, so they page the same way.
func TestSuitePaging_RefAndCommitReadsPageToo(t *testing.T) {
	srv := newSuiteServer(53)
	svc := &Service{API: srv.api()}

	ref, err := svc.FetchRefWithTier("o", "r", "refs/heads/main", TierNoAnnotations)
	require.NoError(t, err)
	assert.Len(t, ref.Repository.Ref.Target.CheckSuites.Nodes, 53)

	commit, err := svc.FetchCommitWithTier("o", "r", srv.oid, TierNoAnnotations)
	require.NoError(t, err)
	assert.Len(t, commit.Repository.Object.CheckSuites.Nodes, 53)
}

// TestSuitePaging_TheOlderPageAsksForTheSameSuiteShape: a suite read on an
// older page must carry everything a suite on the newest page does, or the
// verdict would judge the two differently. At a tier that reads annotations,
// that includes the run ids the annotation read keys on.
func TestSuitePaging_TheOlderPageAsksForTheSameSuiteShape(t *testing.T) {
	for _, tier := range []QueryTier{TierFull, TierNoAnnotations} {
		page := MonitorSuitesPageQuery(tier)
		for _, frag := range []string{"checkSuites(last: 50, before: $before)", "totalCount", "pageInfo { hasPreviousPage startCursor }", "workflowRun { url workflow { name } }", "checkRuns(last: 50)", "detailsUrl permalink"} {
			assert.Contains(t, page, frag)
		}
		assert.Equal(t, tier.HasAnnotations(), strings.Contains(page, "databaseId"))
	}
	for _, q := range []string{MonitorQuery(TierFull), MonitorRefQuery(TierFull), MonitorCommitQuery(TierFull), MonitorSuitesPageQuery(TierFull)} {
		assert.Contains(t, q, "pageInfo { hasPreviousPage startCursor }", "the query says whether older suites remain")
		assert.Contains(t, q, "checkRuns(last: 50) {\n", "the run read is bounded")
		assert.Regexp(t, `checkRuns\(last: 50\) \{\s*totalCount`, q, "the run count is read, so a suite with more runs than one page is detectable")
	}
}

// TestSuitePaging_RefAndCommitPagesReachThePacer: the ref and commit reads
// page older suites too, and their follow-up pages must reach the pacer the
// same way a pull request's do, or a ref watch on a big tip is planned as a
// one-point poll while costing several.
func TestSuitePaging_RefAndCommitPagesReachThePacer(t *testing.T) {
	srv := newSuiteServer(150) // the newest 50 and two older pages
	svc := &Service{API: srv.api()}

	ref, err := svc.FetchRefWithTier("o", "r", "refs/heads/main", TierNoAnnotations)
	require.NoError(t, err)
	assert.Equal(t, 2.0, ref.ExtraGraphQLPoints())

	commit, err := svc.FetchCommitWithTier("o", "r", srv.oid, TierNoAnnotations)
	require.NoError(t, err)
	assert.Equal(t, 2.0, commit.ExtraGraphQLPoints())
}
