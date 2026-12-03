package monitor

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/elecnix/gh-monitor/internal/resolver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// threadServer fakes GitHub's reviewThreads connection the way the API pages
// it: threads are in creation order, `last: N` returns the newest N before the
// `before` cursor, and pageInfo says whether older threads remain. Each
// thread's comments are capped the same way by `comments(last: M)`. The fake
// reads the page sizes from the query text, so it answers whatever the query
// asks for and no more.
type threadServer struct {
	threads []fakeThread
	queries []string
	vars    []map[string]interface{}
}

type fakeThread struct {
	id       string
	resolved bool
	comments []string // comment ids, oldest first
}

var (
	threadsLastRE  = regexp.MustCompile(`reviewThreads\(last: (\d+)`)
	commentsLastRE = regexp.MustCompile(`reviewThreads\([^)]*\) \{[\s\S]*?comments\(last: (\d+)\)`)
)

func cursorOf(i int) string { return "cursor-" + strconv.Itoa(i) }

func (s *threadServer) api() *fakeAPI {
	return &fakeAPI{graphqlFunc: func(query string, vars map[string]interface{}, result interface{}) error {
		s.queries = append(s.queries, query)
		s.vars = append(s.vars, vars)
		m := threadsLastRE.FindStringSubmatch(query)
		if m == nil {
			return fmt.Errorf("query reads no review threads")
		}
		pageSize, _ := strconv.Atoi(m[1])
		perThread := 1 << 30
		if c := commentsLastRE.FindStringSubmatch(query); c != nil {
			perThread, _ = strconv.Atoi(c[1])
		}
		end := len(s.threads)
		if before, ok := vars["before"].(string); ok && before != "" {
			end, _ = strconv.Atoi(strings.TrimPrefix(before, "cursor-"))
		}
		start := max(0, end-pageSize)
		nodes := []map[string]any{}
		for i := start; i < end; i++ {
			th := s.threads[i]
			cs := th.comments[max(0, len(th.comments)-perThread):]
			comments := []map[string]any{}
			for _, cid := range cs {
				comments = append(comments, map[string]any{
					"id": cid, "body": "body of " + cid, "author": map[string]any{"login": "reviewer"},
					"diffHunk": "@@ -1,1 +1,1 @@\n+x",
				})
			}
			nodes = append(nodes, map[string]any{
				"id": th.id, "isResolved": th.resolved, "path": "a.go", "line": i + 1,
				"comments": map[string]any{"nodes": comments},
			})
		}
		return assign(result, map[string]any{
			"repository": map[string]any{"pullRequest": map[string]any{
				"state": "OPEN",
				"reviewThreads": map[string]any{
					"nodes":    nodes,
					"pageInfo": map[string]any{"hasPreviousPage": start > 0, "startCursor": cursorOf(start)},
				},
			}},
		})
	}}
}

func newThreadServer(n int) *threadServer {
	s := &threadServer{}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("T%02d", i)
		s.threads = append(s.threads, fakeThread{id: id, comments: []string{id + "-c0"}})
	}
	return s
}

func pollThreads(t *testing.T, svc *Service) *PRStatus {
	t.Helper()
	resp, err := svc.FetchWithTier(&resolver.Identity{Owner: "o", Repo: "r"}, 7, TierFull)
	require.NoError(t, err)
	return Snapshot(resp.Repository.PullRequest, SnapshotOptions{Tier: TierFull})
}

// TestWatch_ReplyOnAThreadOlderThanTheNewest25Notifies is the regression for
// issue #252: the snapshot query read only the newest 25 review threads, so a
// reply on an older one changed nothing the diff could see and no
// notification was produced.
func TestWatch_ReplyOnAThreadOlderThanTheNewest25Notifies(t *testing.T) {
	srv := newThreadServer(30)
	svc := &Service{API: srv.api()}

	prev := pollThreads(t, svc)
	assert.Len(t, prev.UnresolvedThreads, 30, "every unresolved thread reaches the snapshot")

	srv.threads[0].comments = append(srv.threads[0].comments, "T00-c1")
	curr := pollThreads(t, svc)

	events := Diff(prev, curr)
	require.Len(t, events, 1)
	assert.Equal(t, EventNewUnresolvedThreads, events[0].Type)
	require.Len(t, events[0].Threads, 1)
	got := events[0].Threads[0]
	assert.Equal(t, "T00", got.ID)
	assert.Equal(t, "T00-c1", got.CommentIDs[len(got.CommentIDs)-1], "the newest comment id is the one to react to")
	assert.Contains(t, threadDetail(got), "--thread-id T00", "the rendered thread still names its id")
}

// TestWatch_ReplyDeepInsideALongThreadNotifies covers the comments(last: 25)
// window inside the same fragment: a reply is always the newest comment of
// its thread, so it stays inside the window however long the thread, and the
// reply's id is the one the detail body tells the reader to react to.
func TestWatch_ReplyDeepInsideALongThreadNotifies(t *testing.T) {
	srv := newThreadServer(1)
	for i := 1; i <= 29; i++ {
		srv.threads[0].comments = append(srv.threads[0].comments, fmt.Sprintf("T00-c%d", i))
	}
	svc := &Service{API: srv.api()}

	prev := pollThreads(t, svc)
	require.Len(t, prev.UnresolvedThreads, 1)

	srv.threads[0].comments = append(srv.threads[0].comments, "T00-c30")
	curr := pollThreads(t, svc)

	events := Diff(prev, curr)
	require.Len(t, events, 1)
	require.Len(t, events[0].Threads, 1)
	assert.Equal(t, "T00-c30", events[0].Threads[0].CommentIDs[len(events[0].Threads[0].CommentIDs)-1])
	assert.Contains(t, threadDetail(events[0].Threads[0]), "gh monitor react T00-c30")
}

// TestThreadPaging_ReadsEveryPageAndCountsTheCost drives a PR whose thread
// count needs two follow-up pages: the snapshot carries every thread in
// creation order, and the pull request reports the two points the pages cost.
func TestThreadPaging_ReadsEveryPageAndCountsTheCost(t *testing.T) {
	srv := newThreadServer(200) // 25 + 99 + 76
	svc := &Service{API: srv.api()}

	resp, err := svc.FetchWithTier(&resolver.Identity{Owner: "o", Repo: "r"}, 7, TierFull)
	require.NoError(t, err)
	pr := resp.Repository.PullRequest
	require.Len(t, pr.ReviewThreads.Nodes, 200)
	assert.Equal(t, "T00", pr.ReviewThreads.Nodes[0].ID, "the oldest thread stays first")
	assert.Equal(t, "T199", pr.ReviewThreads.Nodes[199].ID, "the newest page stays last")
	assert.Equal(t, 2.0, pr.ExtraGraphQLPoints())

	status := Snapshot(pr, SnapshotOptions{Tier: TierFull})
	assert.Len(t, status.UnresolvedThreads, 200, "thread order reaches the diff unchanged")
}

// TestThreadPaging_AFailedPageFailsThePoll: a page that cannot be read is a
// failed read, not a shorter list. Returning the threads read so far would
// let the next diff present the missing ones as resolved.
func TestThreadPaging_AFailedPageFailsThePoll(t *testing.T) {
	srv := newThreadServer(30)
	fail := false
	api := srv.api()
	inner := api.graphqlFunc
	api.graphqlFunc = func(query string, vars map[string]interface{}, result interface{}) error {
		if fail && strings.Contains(query, "MonitorThreadsPage") {
			return fmt.Errorf("resource limits exceeded")
		}
		return inner(query, vars, result)
	}
	svc := &Service{API: api}
	fail = true

	_, err := svc.FetchWithTier(&resolver.Identity{Owner: "o", Repo: "r"}, 7, TierFull)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "older review threads")
}

// TestThreadPaging_ACursorThatDoesNotAdvanceFailsThePoll: reading the same
// page forever is worse than failing — the watch would spend the whole budget
// and still never see the oldest thread.
func TestThreadPaging_ACursorThatDoesNotAdvanceFailsThePoll(t *testing.T) {
	srv := newThreadServer(30)
	api := &fakeAPI{graphqlFunc: func(query string, vars map[string]interface{}, result interface{}) error {
		if strings.Contains(query, "MonitorThreadsPage") {
			return assign(result, map[string]any{
				"repository": map[string]any{"pullRequest": map[string]any{
					"reviewThreads": map[string]any{
						"nodes":    []map[string]any{{"id": "T00", "comments": map[string]any{"nodes": []any{}}}},
						"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "cursor-0"},
					},
				}},
			})
		}
		return srv.api().graphqlFunc(query, vars, result)
	}}
	svc := &Service{API: api}

	_, err := svc.FetchWithTier(&resolver.Identity{Owner: "o", Repo: "r"}, 7, TierFull)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not advance")
}
