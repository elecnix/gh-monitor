package monitor

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTierSurfaces(t *testing.T) {
	cases := []struct {
		tier     QueryTier
		shed     Surfaces
		comments bool
		reviews  bool
		anns     bool
	}{
		{TierFull, nil, true, true, true},
		{TierNoAnnotations, Surfaces{SurfaceAnnotations}, true, true, false},
		{TierNoReviews, Surfaces{SurfaceAnnotations, SurfaceReviews, SurfaceReviewThreads}, true, false, false},
		{TierStatus, Surfaces{SurfaceAnnotations, SurfaceReviews, SurfaceReviewThreads, SurfaceComments}, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.tier.String(), func(t *testing.T) {
			assert.Equal(t, tc.comments, tc.tier.HasComments())
			assert.Equal(t, tc.reviews, tc.tier.HasReviews())
			assert.Equal(t, tc.anns, tc.tier.HasAnnotations())
			assert.Equal(t, tc.shed, tc.tier.ShedSurfaces())
		})
	}
}

func TestTierForRemaining(t *testing.T) {
	// 5000-point hourly budget; thresholds 20% / 8% / 2%.
	assert.Equal(t, TierFull, TierForRemaining(5000, 5000))
	assert.Equal(t, TierFull, TierForRemaining(1000, 5000)) // exactly 20%
	assert.Equal(t, TierNoAnnotations, TierForRemaining(999, 5000))
	assert.Equal(t, TierNoAnnotations, TierForRemaining(400, 5000)) // exactly 8%
	assert.Equal(t, TierNoReviews, TierForRemaining(399, 5000))
	assert.Equal(t, TierNoReviews, TierForRemaining(100, 5000)) // exactly 2%
	assert.Equal(t, TierStatus, TierForRemaining(99, 5000))
	assert.Equal(t, TierStatus, TierForRemaining(0, 5000))
	// A broken limit must not panic or shed.
	assert.Equal(t, TierFull, TierForRemaining(100, 0))
}

func TestMonitorQuery_Tiers(t *testing.T) {
	full := MonitorQuery(TierFull)
	// The full query must contain every surface.
	for _, frag := range []string{"databaseId", "reviewThreads(last: 25)", "reviews(last: 100)", "comments(last: 25)", "checkSuites(last: 50)", "state", "mergeable"} {
		assert.Contains(t, full, frag, "TierFull must contain %s", frag)
	}

	assert.NotContains(t, full, "annotations", "TierFull asks for run ids only; counts and bodies come from REST and a follow-up")
	assert.Contains(t, full, "pageInfo { hasPreviousPage startCursor }", "the newest page says whether older threads remain")

	noAnns := MonitorQuery(TierNoAnnotations)
	assert.NotContains(t, noAnns, "annotations", "TierNoAnnotations must shed annotations")
	assert.Contains(t, noAnns, "reviewThreads(last: 25)", "TierNoAnnotations keeps review threads")
	assert.Contains(t, noAnns, "reviews(last: 100)", "TierNoAnnotations keeps reviews")
	assert.Contains(t, noAnns, "comments(last: 25)", "TierNoAnnotations keeps comments")
	assert.Contains(t, noAnns, "checkSuites(last: 50)", "checks are never shed")

	noReviews := MonitorQuery(TierNoReviews)
	assert.NotContains(t, noReviews, "reviewThreads", "TierNoReviews sheds review threads")
	assert.NotContains(t, noReviews, "reviews(", "TierNoReviews sheds reviews")
	assert.Contains(t, noReviews, "comments(last: 25)", "TierNoReviews keeps comments")
	assert.Contains(t, noReviews, "checkSuites(last: 50)", "checks are never shed")

	status := MonitorQuery(TierStatus)
	assert.NotContains(t, status, "comments(last: 25)", "TierStatus sheds comments")
	assert.NotContains(t, status, "reviewThreads", "TierStatus sheds review threads")
	assert.NotContains(t, status, "annotations", "TierStatus sheds annotations")
	assert.Contains(t, status, "checkSuites(last: 50)", "TierStatus keeps checks")
	assert.Contains(t, status, "mergeable", "TierStatus keeps PR status")
}

// TestMonitorThreadsPageQuery pins the follow-up that reads older review
// threads (issue #252): the same per-thread shape as the snapshot query, a
// page of 99 (100 nested requests bills as one point), and the backward
// cursor. Every variable it declares is used, or GitHub rejects the query.
func TestMonitorThreadsPageQuery(t *testing.T) {
	q := MonitorThreadsPageQuery()
	assert.Contains(t, q, "MonitorThreadsPage")
	assert.Contains(t, q, "reviewThreads(last: 99, before: $before)")
	assert.Contains(t, q, "pageInfo { hasPreviousPage startCursor }")
	assert.Contains(t, q, "$before: String")
	for _, field := range []string{"id", "isResolved", "isOutdated", "path", "line", "comments(last: 25)", "diffHunk", "reactionGroups"} {
		assert.Contains(t, q, field, "a thread reads the same whichever page it arrived on")
	}
	// The snapshot query stays bounded: paging is the follow-up's job, and
	// adding fields to the snapshot query would raise every poll's cost.
	assert.NotContains(t, MonitorQuery(TierFull), "reviewThreads(last: 99")
}

func TestMonitorQuery_Tiers_WellFormed(t *testing.T) {
	// Each tier's query must balance braces and end cleanly — a malformed
	// query would fail at runtime, not at build time.
	for _, tier := range []QueryTier{TierFull, TierNoAnnotations, TierNoReviews, TierStatus} {
		q := MonitorQuery(tier)
		opens := strings.Count(q, "{")
		closes := strings.Count(q, "}")
		assert.Equal(t, opens, closes, "%s: unbalanced braces", tier)
		assert.True(t, strings.HasSuffix(strings.TrimSpace(q), "}"), "%s: must end with a closing brace", tier)
	}
}

// GitHub rejects a query that declares a variable it never uses, so every
// generated query must declare exactly the variables its body references.
func TestQueries_DeclareOnlyUsedVariables(t *testing.T) {
	declared := regexp.MustCompile(`\$(\w+)\s*:`)
	used := regexp.MustCompile(`\$(\w+)`)
	names := func(re *regexp.Regexp, s string) map[string]bool {
		out := map[string]bool{}
		for _, m := range re.FindAllStringSubmatch(s, -1) {
			out[m[1]] = true
		}
		return out
	}
	builders := map[string]func(QueryTier) string{
		"MonitorQuery":       MonitorQuery,
		"MonitorRefQuery":    MonitorRefQuery,
		"MonitorCommitQuery": MonitorCommitQuery,
	}
	for name, build := range builders {
		for _, tier := range []QueryTier{TierFull, TierNoAnnotations, TierNoReviews, TierStatus} {
			q := build(tier)
			header, body, _ := strings.Cut(q, "{\n")
			decl := names(declared, header)
			refs := names(used, body)
			assert.Equal(t, refs, decl, "%s/%s: declared variables must equal used variables", name, tier)
		}
	}
}

func TestCarryForwardShed(t *testing.T) {
	// A shed surface must keep its last-known value: dropping reviews must
	// not turn APPROVED into a dismissal, dropping annotations must not
	// erase them, and shedding comments/threads must not re-emit them.
	prev := &PRStatus{
		State:             "OPEN",
		ReviewDecision:    "APPROVED",
		ReviewAuthor:      "alice",
		UnresolvedThreads: []ThreadSummary{{ID: "t1"}},
		GeneralComments:   []GeneralComment{{ID: "c1"}},
		CheckAnnotations:  []AnnotationSummary{{CheckName: "ci", Title: "x"}},
	}

	t.Run("no-op when nothing shed", func(t *testing.T) {
		curr := &PRStatus{State: "OPEN"}
		CarryForwardShed(prev, curr)
		assert.Empty(t, curr.ReviewDecision, "nothing shed: snapshot stays as fetched")
	})

	t.Run("annotations carried", func(t *testing.T) {
		curr := &PRStatus{State: "OPEN", ShedSurfaces: Surfaces{SurfaceAnnotations}}
		CarryForwardShed(prev, curr)
		assert.Equal(t, prev.CheckAnnotations, curr.CheckAnnotations, "annotations must be carried forward")
	})

	t.Run("reviews carried", func(t *testing.T) {
		curr := &PRStatus{State: "OPEN", ShedSurfaces: Surfaces{SurfaceReviews}}
		CarryForwardShed(prev, curr)
		assert.Equal(t, "APPROVED", curr.ReviewDecision, "review decision must be carried forward")
		assert.Equal(t, "alice", curr.ReviewAuthor)
	})

	t.Run("threads and comments carried", func(t *testing.T) {
		curr := &PRStatus{State: "OPEN", ShedSurfaces: Surfaces{SurfaceReviewThreads, SurfaceComments}}
		CarryForwardShed(prev, curr)
		assert.Equal(t, prev.UnresolvedThreads, curr.UnresolvedThreads)
		assert.Equal(t, prev.GeneralComments, curr.GeneralComments)
	})

	t.Run("nil prev is a no-op", func(t *testing.T) {
		curr := &PRStatus{State: "OPEN", ShedSurfaces: Surfaces{SurfaceReviews}}
		CarryForwardShed(nil, curr)
		assert.Empty(t, curr.ReviewDecision)
	})
}

func TestCarryForwardShed_PreventsFalseEvents(t *testing.T) {
	// The consumer-visible contract: diffing a shed snapshot against a full
	// one must NOT fire review-dismissed, ci-all-green, or re-emit threads.
	prev := &PRStatus{
		State:             "OPEN",
		ReviewDecision:    "APPROVED",
		ReviewAuthor:      "alice",
		UnresolvedThreads: []ThreadSummary{{ID: "t1"}},
		FailingChecks:     []string{"ci-build"},
	}
	curr := &PRStatus{State: "OPEN", FailingChecks: []string{"ci-build"}, ShedSurfaces: Surfaces{SurfaceReviews, SurfaceReviewThreads}}
	CarryForwardShed(prev, curr)

	events := Diff(prev, curr)
	assert.Empty(t, events, "a shed snapshot must produce no false events")
}
