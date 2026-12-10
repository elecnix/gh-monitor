package monitor

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/elecnix/gh-monitor/internal/ghcli"
)

// IsRateLimitError reports whether err is GitHub refusing a call because the
// budget for its resource is spent: a GraphQL "rate limit" error, a REST
// error whose message says so, or HTTP 429.
func IsRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	var gqlErr *ghcli.GraphQLError
	if errors.As(err, &gqlErr) {
		return strings.Contains(strings.ToLower(gqlErr.Error()), "rate limit")
	}
	var apiErr *ghcli.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == 429 || apiErr.ContainsLower("rate limit")
	}
	return false
}

// restPull is the part of GET /repos/{owner}/{repo}/pulls/{n} a REST read uses.
type restPull struct {
	State          string `json:"state"` // open, closed
	Merged         bool   `json:"merged"`
	Mergeable      *bool  `json:"mergeable"` // null while GitHub computes it
	MergeableState string `json:"mergeable_state"`
	Head           struct {
		Sha string `json:"sha"`
	} `json:"head"`
}

type restCheckRuns struct {
	TotalCount int            `json:"total_count"`
	CheckRuns  []restCheckRun `json:"check_runs"`
}

type restCheckRun struct {
	Name        string  `json:"name"`
	Status      string  `json:"status"`
	Conclusion  *string `json:"conclusion"`
	StartedAt   string  `json:"started_at"`
	CompletedAt string  `json:"completed_at"`
	DetailsURL  string  `json:"details_url"`
	HTMLURL     string  `json:"html_url"`
	App         struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	} `json:"app"`
	CheckSuite struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
}

type restCheckSuites struct {
	TotalCount  int              `json:"total_count"`
	CheckSuites []restCheckSuite `json:"check_suites"`
}

type restCheckSuite struct {
	ID         int64   `json:"id"`
	Status     string  `json:"status"`
	Conclusion *string `json:"conclusion"`
	App        struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	} `json:"app"`
}

// restWorkflowRuns is the workflow-runs listing of one commit. It is read only
// to name a suite that never started, which carries no check runs to name it.
type restWorkflowRuns struct {
	TotalCount   int `json:"total_count"`
	WorkflowRuns []struct {
		Name         string `json:"name"`
		HTMLURL      string `json:"html_url"`
		CheckSuiteID int64  `json:"check_suite_id"`
	} `json:"workflow_runs"`
}

type restCombinedStatus struct {
	Statuses []struct {
		State       string `json:"state"`
		Context     string `json:"context"`
		Description string `json:"description"`
		TargetURL   string `json:"target_url"`
	} `json:"statuses"`
}

type restCommit struct {
	Commit struct {
		Message string `json:"message"`
		Author  struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commit"`
	Author *struct {
		Login string `json:"login"`
	} `json:"author"`
}

// maxCheckPages bounds the pages of check-run annotation counts one read
// fetches. The REST fallback's own reads stop at one page each (restChecks).
const maxCheckPages = 5

// FetchPRViaREST reads a PR's state, mergeability, head commit and check
// outcomes over REST, for when the GraphQL budget is spent (issue #123). The
// REST and GraphQL budgets are separate, so REST usually still has room.
//
// The result has the shape of a TierStatus GraphQL fetch: comments, review
// threads, reviews and annotations are left empty, and the caller reports them
// as shed. prev is the last payload of this PR, if any. When its head commit
// matches, the read reuses that commit's message and authors and skips the
// commit read.
func (s *Service) FetchPRViaREST(owner, repo string, number int, prev *PullRequest) (*PullRequest, error) {
	var pull restPull
	if err := s.API.REST("GET", fmt.Sprintf("repos/%s/%s/pulls/%d", owner, repo, number), nil, nil, &pull); err != nil {
		return nil, fmt.Errorf("read pull request over REST: %w", err)
	}
	pr := &PullRequest{
		State:      strings.ToUpper(pull.State),
		Merged:     pull.Merged,
		Mergeable:  "UNKNOWN",
		MergeState: strings.ToUpper(pull.MergeableState),
	}
	if pull.Merged {
		pr.State = "MERGED"
	}
	if pull.Mergeable != nil {
		if *pull.Mergeable {
			pr.Mergeable = "MERGEABLE"
		} else {
			pr.Mergeable = "CONFLICTING"
		}
	}
	if pull.Head.Sha == "" {
		return pr, nil
	}

	details := CommitDetails{Oid: pull.Head.Sha}
	if known, ok := headCommit(prev); ok && known.Oid == pull.Head.Sha {
		details.MessageHeadline = known.MessageHeadline
		details.Message = known.Message
		details.Authors = known.Authors
	} else {
		var c restCommit
		if err := s.API.REST("GET", fmt.Sprintf("repos/%s/%s/commits/%s", owner, repo, pull.Head.Sha), nil, nil, &c); err != nil {
			return nil, fmt.Errorf("read head commit over REST: %w", err)
		}
		details.Message = c.Commit.Message
		details.MessageHeadline, _, _ = strings.Cut(c.Commit.Message, "\n")
		actor := GitActor{Name: c.Commit.Author.Name}
		if c.Author != nil && c.Author.Login != "" {
			actor.User = &struct {
				Login string `json:"login"`
			}{Login: c.Author.Login}
		}
		details.Authors.Nodes = []GitActor{actor}
	}

	suites, status, confirmedAt, err := s.restChecks(owner, repo, pull.Head.Sha, prev)
	if err != nil {
		return nil, err
	}
	details.CheckSuites = suites
	details.Status = status
	details.restConfirmedAt = confirmedAt

	pr.Commits.Nodes = []Commit{{Commit: details}}
	return pr, nil
}

// restChecks reads the head commit's check outcomes over REST at the least
// cost that keeps the CI verdict honest. REST mode spends the account's REST
// budget, which every other tool on the account shares, so a poll reads one
// page of check runs and nothing more while those runs rule green out: a run
// that failed or is still running settles that CI is not green.
//
// When every run passed, green is still not settled. A third-party suite with
// no runs, or a commit status, can still hold CI pending or fail it (review of
// #124). So the read confirms with one page of check suites and the combined
// commit status, once per head commit: a later poll whose runs match those
// of prev, the last payload for the same head, reuses its suites and
// statuses, provided that read found every suite completed and every status
// final (settled). A suite or status that appears after that confirmation,
// with the runs unchanged, waits for the next GraphQL read.
//
// The page cap is one page of 100 for each read. When a read stops before its
// total_count, the result's TotalCount is set above the number of suites read,
// so the snapshot reports TruncatedSuites.
// The third result is when the green confirmation it returns was made: the
// previous read's time on a reuse, now on a fresh confirmation, and zero
// when the read confirmed nothing.
func (s *Service) restChecks(owner, repo, sha string, prev *PullRequest) (suites SuiteNodes, status *CommitStatus, confirmedAt time.Time, err error) {
	var out SuiteNodes
	index := map[int64]int{}

	var runs restCheckRuns
	path := fmt.Sprintf("repos/%s/%s/commits/%s/check-runs?per_page=100", owner, repo, sha)
	if err := s.API.REST("GET", path, nil, nil, &runs); err != nil {
		return SuiteNodes{}, nil, time.Time{}, fmt.Errorf("read check runs over REST: %w", err)
	}
	for _, r := range runs.CheckRuns {
		i, ok := index[r.CheckSuite.ID]
		if !ok {
			i = len(out.Nodes)
			index[r.CheckSuite.ID] = i
			out.Nodes = append(out.Nodes, CheckSuite{
				Status: "COMPLETED",
				App:    AppInfo{Name: r.App.Name, Slug: r.App.Slug},
			})
		}
		run := CheckRun{
			Name:        r.Name,
			Status:      strings.ToUpper(r.Status),
			StartedAt:   r.StartedAt,
			CompletedAt: r.CompletedAt,
			DetailsURL:  r.DetailsURL,
			Permalink:   r.HTMLURL,
		}
		if r.Conclusion != nil {
			run.Conclusion = strings.ToUpper(*r.Conclusion)
		}
		if run.Status != "COMPLETED" {
			// A suite built from its runs is open while any of them is.
			out.Nodes[i].Status = run.Status
		}
		out.Nodes[i].CheckRuns.Nodes = append(out.Nodes[i].CheckRuns.Nodes, run)
	}
	for i := range out.Nodes {
		out.Nodes[i].CheckRuns.TotalCount = len(out.Nodes[i].CheckRuns.Nodes)
	}
	runsTruncated := len(runs.CheckRuns) < runs.TotalCount
	finish := func(suitesTotal int) SuiteNodes {
		out.TotalCount = len(out.Nodes)
		if suitesTotal > out.TotalCount {
			out.TotalCount = suitesTotal
		}
		if runsTruncated && out.TotalCount <= len(out.Nodes) {
			// The unread runs may belong to suites this read never saw.
			out.TotalCount = len(out.Nodes) + 1
		}
		return out
	}

	if !runsAllowGreen(runs.CheckRuns) {
		return finish(0), nil, time.Time{}, nil
	}
	if known, knownStatus, confirmedAt, ok := confirmedChecks(prev, sha, out, time.Now()); ok {
		if runsTruncated && known.TotalCount <= len(known.Nodes) {
			known.TotalCount = len(known.Nodes) + 1
		}
		return known, knownStatus, confirmedAt, nil
	}

	var listing restCheckSuites
	path = fmt.Sprintf("repos/%s/%s/commits/%s/check-suites?per_page=100", owner, repo, sha)
	if err := s.API.REST("GET", path, nil, nil, &listing); err != nil {
		return SuiteNodes{}, nil, time.Time{}, fmt.Errorf("read check suites over REST: %w", err)
	}
	for _, cs := range listing.CheckSuites {
		suite := CheckSuite{
			Status: strings.ToUpper(cs.Status),
			App:    AppInfo{Name: cs.App.Name, Slug: cs.App.Slug},
		}
		if cs.Conclusion != nil {
			suite.Conclusion = strings.ToUpper(*cs.Conclusion)
		}
		if i, ok := index[cs.ID]; ok {
			// The listing is the suite's own word on its status; keep the
			// runs already attached.
			suite.CheckRuns = out.Nodes[i].CheckRuns
			out.Nodes[i] = suite
			continue
		}
		index[cs.ID] = len(out.Nodes)
		out.Nodes = append(out.Nodes, suite)
	}
	// Naming is best effort: the suite is reported either way, and this read is
	// the rate-limit fallback, so a failure here must not sink the whole read.
	_ = s.nameStartupFailures(owner, repo, sha, &out, index)
	suites = finish(listing.TotalCount)

	var combined restCombinedStatus
	if err := s.API.REST("GET", fmt.Sprintf("repos/%s/%s/commits/%s/status", owner, repo, sha), nil, nil, &combined); err != nil {
		return SuiteNodes{}, nil, time.Time{}, fmt.Errorf("read commit status over REST: %w", err)
	}
	if len(combined.Statuses) > 0 {
		status = &CommitStatus{}
		for _, st := range combined.Statuses {
			status.Contexts = append(status.Contexts, StatusContext{
				State:       strings.ToUpper(st.State),
				Context:     st.Context,
				Description: st.Description,
				TargetURL:   st.TargetURL,
			})
		}
	}
	if confirmsGreen(suites, status) {
		return suites, status, time.Now(), nil
	}
	return suites, status, time.Time{}, nil
}

// confirmsGreen reports whether a confirmation read may be reused for the
// same check runs: every suite completed without failing, and every commit
// status final and passing. A queued suite without runs, a pending status or
// a failing one can change without touching any check run, so a reused read
// would keep reporting the state it first saw. A retried external check can
// post a new status at the same head, and the watch has to see that pass.
func confirmsGreen(suites SuiteNodes, status *CommitStatus) bool {
	for _, s := range suites.Nodes {
		if s.Status != "COMPLETED" {
			return false
		}
		switch s.Conclusion {
		case "", "SUCCESS", "NEUTRAL", "SKIPPED":
		default:
			return false
		}
	}
	if status != nil {
		for _, c := range status.Contexts {
			if c.State != "SUCCESS" {
				return false
			}
		}
	}
	return true
}

// runsAllowGreen reports whether every check run finished with a conclusion
// that lets CI be green. No runs at all leaves green possible too: run-less
// suites and commit statuses then decide it.
func runsAllowGreen(runs []restCheckRun) bool {
	for _, r := range runs {
		if r.Status != "completed" || r.Conclusion == nil {
			return false
		}
		switch *r.Conclusion {
		case "success", "neutral", "skipped":
		default:
			return false
		}
	}
	return true
}

// restConfirmTTL bounds how long a green confirmation stands. A commit
// status or a runless suite can change at the same head without any check
// run changing, so a reused confirmation is blind to that; once the window
// ends, the next read pays the confirmation calls again.
const restConfirmTTL = 5 * time.Minute

// freshConfirmation reports whether a confirmation made at at still stands.
func freshConfirmation(at, now time.Time) bool {
	return !at.IsZero() && now.Sub(at) < restConfirmTTL
}

// confirmedChecks returns prev's check suites and commit status when prev is
// a REST payload for the same head commit that confirmed green within
// restConfirmTTL, and whose check runs match fresh's: the same names,
// statuses and conclusions. Such a payload already read the suites and
// statuses this head's green depends on.
func confirmedChecks(prev *PullRequest, sha string, fresh SuiteNodes, now time.Time) (SuiteNodes, *CommitStatus, time.Time, bool) {
	known, ok := headCommit(prev)
	if !ok || known.Oid != sha || !freshConfirmation(known.restConfirmedAt, now) {
		return SuiteNodes{}, nil, time.Time{}, false
	}
	if !sameRuns(known.CheckSuites, fresh) {
		return SuiteNodes{}, nil, time.Time{}, false
	}
	return known.CheckSuites, known.Status, known.restConfirmedAt, true
}

// sameRuns compares the check runs of two suite lists as multisets of name,
// status and conclusion.
func sameRuns(a, b SuiteNodes) bool {
	count := map[[3]string]int{}
	n := 0
	for _, s := range a.Nodes {
		for _, r := range s.CheckRuns.Nodes {
			count[[3]string{r.Name, r.Status, r.Conclusion}]++
			n++
		}
	}
	for _, s := range b.Nodes {
		for _, r := range s.CheckRuns.Nodes {
			k := [3]string{r.Name, r.Status, r.Conclusion}
			if count[k] == 0 {
				return false
			}
			count[k]--
			n--
		}
	}
	return n == 0
}

// nameStartupFailures attaches the workflow run to each suite that never
// started. A suite does not name its workflow, and without runs it has nothing
// else to name it by, so the commit's workflow runs are read, once, and only
// when such a suite exists. A suite the listing does not cover is still
// reported, unnamed. The read stops at one page, like the others.
func (s *Service) nameStartupFailures(owner, repo, sha string, out *SuiteNodes, index map[int64]int) error {
	wanted := map[int64]int{}
	for id, i := range index {
		if suiteNeverStarted(&out.Nodes[i]) {
			wanted[id] = i
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	var resp restWorkflowRuns
	path := fmt.Sprintf("repos/%s/%s/actions/runs?head_sha=%s&per_page=100", owner, repo, sha)
	if err := s.API.REST("GET", path, nil, nil, &resp); err != nil {
		return fmt.Errorf("read workflow runs over REST: %w", err)
	}
	for _, r := range resp.WorkflowRuns {
		if i, ok := wanted[r.CheckSuiteID]; ok {
			ref := &WorkflowRunRef{URL: r.HTMLURL}
			ref.Workflow.Name = r.Name
			out.Nodes[i].WorkflowRun = ref
		}
	}
	return nil
}

// headCommit returns the head commit of a PR payload, if it has one.
func headCommit(pr *PullRequest) (CommitDetails, bool) {
	if pr == nil || len(pr.Commits.Nodes) == 0 {
		return CommitDetails{}, false
	}
	return pr.Commits.Nodes[0].Commit, true
}
