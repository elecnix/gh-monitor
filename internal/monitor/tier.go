package monitor

import "fmt"

// QueryTier controls how much of the monitoring snapshot a poll fetches. The
// tiers follow the operator's priority order — PR status → GitHub Actions
// outcomes → comments → reviews → annotations — so a watcher under a tight
// GraphQL budget sheds the least valuable surfaces first and keeps the most
// valuable ones (PR state, mergeability, check outcomes) alive in every tier.
//
// A lower tier fetches fewer fields, so each poll costs fewer GraphQL points
// and the watcher's share of the hourly budget lasts longer. Shedding is
// advisory and loud: the tier is selected from the rate limit before each
// poll, and a transition into or out of a shed tier emits a notification
// naming exactly what is no longer being watched (see CarryForwardShed for
// how shed surfaces keep their last-known values instead of reading as
// "cleared").
type QueryTier int

const (
	// TierStatus fetches only PR state + check outcomes. Comments, review
	// threads, reviews, and annotations are shed.
	TierStatus QueryTier = iota
	// TierNoReviews also sheds reviews and review threads (annotations too).
	TierNoReviews
	// TierNoAnnotations sheds only annotations — the dominant per-query cost
	// (the #52 fix cut their nested limits for exactly this reason).
	TierNoAnnotations
	// TierFull fetches everything: the pre-degradation query.
	TierFull
)

// HasComments reports whether the tier still fetches general comments.
func (t QueryTier) HasComments() bool { return t >= TierNoReviews }

// HasReviews reports whether the tier still fetches reviews and review threads.
func (t QueryTier) HasReviews() bool { return t >= TierNoAnnotations }

// HasAnnotations reports whether the tier still fetches check-run annotations.
func (t QueryTier) HasAnnotations() bool { return t >= TierFull }

// String returns a stable name for the tier, used in test names and logs.
func (t QueryTier) String() string {
	switch t {
	case TierFull:
		return "TierFull"
	case TierNoAnnotations:
		return "TierNoAnnotations"
	case TierNoReviews:
		return "TierNoReviews"
	case TierStatus:
		return "TierStatus"
	}
	return fmt.Sprintf("QueryTier(%d)", int(t))
}

// ShedSurfaces names the surfaces the tier does NOT fetch, in the operator's
// priority order (least valuable first). The empty slice means nothing is
// shed. The names are stable identifiers used in notifications and JSON; the
// vocabulary itself lives in surface.go so the tier, the snapshot and
// CarryForwardShed all name the same surfaces.
func (t QueryTier) ShedSurfaces() Surfaces {
	switch t {
	case TierFull:
		return nil
	case TierNoAnnotations:
		return Surfaces{SurfaceAnnotations}
	case TierNoReviews:
		return Surfaces{SurfaceAnnotations, SurfaceReviews, SurfaceReviewThreads}
	case TierStatus:
		return Surfaces{SurfaceAnnotations, SurfaceReviews, SurfaceReviewThreads, SurfaceComments}
	}
	return nil
}

// Lower returns the next tier down (shedding one more surface), clamping at
// TierStatus. It is the fallback target when a query exceeds the per-query
// resource limit: the cheaper query may pass where the richer one failed.
func (t QueryTier) Lower() QueryTier {
	if t <= TierStatus {
		return TierStatus
	}
	return t - 1
}

// TierForRemaining maps an advisory GraphQL budget to a tier. The thresholds
// are deliberately conservative: the watcher starts shedding well before
// exhaustion so its PR-status + checks coverage survives longest.
func TierForRemaining(remaining, limit int) QueryTier {
	if limit <= 0 {
		return TierFull
	}
	pct := float64(remaining) / float64(limit)
	switch {
	case pct >= 0.20:
		return TierFull
	case pct >= 0.08:
		return TierNoAnnotations
	case pct >= 0.02:
		return TierNoReviews
	default:
		return TierStatus
	}
}

// ---------------------------------------------------------------------------
// Tiered query builders
// ---------------------------------------------------------------------------

// monitorPRTemplate has two %s slots: the middle surfaces (comments, review
// threads, reviews) and the annotations block inside checkRuns. The query has
// no '%' characters of its own, so Sprintf is safe.
const monitorPRTemplate = `query MonitorPR($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $number) {
      state
      merged
      mergeable
      mergeStateStatus
%s      commits(last: 1) {
        nodes {
          commit {
            oid
            messageHeadline
            message
            authors(first: 10) { nodes { name user { login } } }
            checkSuites(last: 50) {
              totalCount
              pageInfo { hasPreviousPage startCursor }
              nodes {
                conclusion
                status
                app { name slug }
                workflowRun { url workflow { name } }
                checkRuns(last: 50) {
                  totalCount
                  nodes { name conclusion status startedAt completedAt detailsUrl permalink
%s
                  }
                }
              }
            }
            status { contexts { state context description targetUrl } }
          }
        }
      }
    }
  }
}`

const prCommentsFragment = `      comments(last: 25) {
        nodes {
          id
          body
          author { login }
          createdAt
          reactionGroups { content users { totalCount } }
        }
      }
`

// threadNodeFragment is the per-thread shape shared by the snapshot query's
// newest page and the follow-up that reads older pages, so a thread reads the
// same whichever page it arrived on. Its fields sit two levels under
// reviewThreads; see monitorPRTemplate.
const threadNodeFragment = `        id
        isResolved
        isOutdated
        path
        line
        comments(last: 25) {
          nodes {
            id
            body
            author { login }
            createdAt
            diffHunk
            reactionGroups { content users { totalCount } }
          }
        }
`

// prThreadsFragment reads the newest page of review threads and says whether
// older threads remain (issue #252). The connection has no server-side
// isResolved filter, so "every unresolved thread" means paging the whole
// connection, newest page first, and walking backwards while hasPreviousPage
// is set with MonitorThreadsPage.
const prThreadsFragment = `      reviewThreads(last: 25) {
        pageInfo { hasPreviousPage startCursor }
        nodes {
` + threadNodeFragment + `        }
      }
`

// monitorThreadsPageTemplate reads one older page of review threads, ending at
// the $before cursor. A page of 99 threads of 25 comments each bills as one
// GraphQL point on its own, so the follow-up costs one point per page read;
// that is what ExtraGraphQLPoints reports and the pacer spends. The query
// declares no variable it does not use: a declaration without a reference is
// a GraphQL error.
const monitorThreadsPageTemplate = `query MonitorThreadsPage($owner: String!, $repo: String!, $number: Int!, $before: String) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $number) {
      reviewThreads(last: 99, before: $before) {
        pageInfo { hasPreviousPage startCursor }
        nodes {
` + threadNodeFragment + `        }
      }
    }
  }
}`

const prReviewsFragment = `      reviews(last: 100) {
        nodes { state author { login } submittedAt }
      }
`

// annotationsFragment adds the ids that tie a run to its annotations. GraphQL
// bills a nested connection once per parent, so asking for annotations under
// 50 suites of 50 runs costs 25 points however small the page is. The counts
// come from one REST read and the bodies from a follow-up for the runs whose
// count is new or changed (annotations.go).
const annotationsFragment = `                    id databaseId
`

// MonitorQuery returns the PR snapshot query for the given tier.
func MonitorQuery(tier QueryTier) string {
	var middle string
	if tier.HasComments() {
		middle += prCommentsFragment
	}
	if tier.HasReviews() {
		middle += prThreadsFragment
		middle += prReviewsFragment
	}
	anns := ""
	if tier.HasAnnotations() {
		anns = annotationsFragment
	}
	return fmt.Sprintf(monitorPRTemplate, middle, anns)
}

// monitorRefCommitTemplate is shared by the ref and commit queries, whose only
// shed-able surface is annotations (they carry no comments or reviews). The
// first %s is the operation name (MonitorRef / MonitorCommit), the second the
// variable that selects the target ($ref: String! / $oid: GitObjectID!), the
// third the target fragment. GitHub rejects a variable that is declared but
// unused, so each query declares only its own selector.
const monitorRefCommitTemplate = `query %s($owner: String!, $repo: String!, %s) {
  repository(owner: $owner, name: $repo) {
%s  }
}`

const refCommitTargetFragment = `    ref(qualifiedName: $ref) {
      target {
        oid
        ... on Commit {
          messageHeadline
          authors(first: 10) { nodes { name user { login } } }
          checkSuites(last: 50) {
            totalCount
            pageInfo { hasPreviousPage startCursor }
            nodes {
              conclusion
              status
              app { name slug }
              workflowRun { url workflow { name } }
              checkRuns(last: 50) {
                totalCount
                nodes { name conclusion status startedAt completedAt detailsUrl permalink
%s
                }
              }
            }
          }
          status { contexts { state context description targetUrl } }
        }
      }
    }
`
const commitObjectFragment = `    object(oid: $oid) {
      ... on Commit {
        oid
        messageHeadline
        authors(first: 10) { nodes { name user { login } } }
        checkSuites(last: 50) {
          totalCount
          pageInfo { hasPreviousPage startCursor }
          nodes {
            conclusion
            status
            app { name slug }
            workflowRun { url workflow { name } }
            checkRuns(last: 50) {
              totalCount
              nodes { name conclusion status startedAt completedAt detailsUrl permalink
%s
              }
            }
          }
        }
        status { contexts { state context description targetUrl } }
      }
    }
`

// monitorSuitesPageTemplate reads one older page of a commit's check suites,
// ending at the $before cursor, in the same shape the snapshot query reads.
// A `last: 50` page is the newest 50 suites, so the suites a single-page read
// leaves out are the oldest ones. The follow-up is one point per page, which
// ExtraGraphQLPoints reports and the pacer spends. The query declares no
// variable it does not use: a declaration without a reference is a GraphQL
// error.
const monitorSuitesPageTemplate = `query MonitorSuitesPage($owner: String!, $repo: String!, $oid: GitObjectID!, $before: String) {
  repository(owner: $owner, name: $repo) {
    object(oid: $oid) {
      ... on Commit {
        checkSuites(last: 50, before: $before) {
          totalCount
          pageInfo { hasPreviousPage startCursor }
          nodes {
            conclusion
            status
            app { name slug }
            workflowRun { url workflow { name } }
            checkRuns(last: 50) {
              totalCount
              nodes { name conclusion status startedAt completedAt detailsUrl permalink
%s
              }
            }
          }
        }
      }
    }
  }
}`

// MonitorSuitesPageQuery returns the query that reads one page of check
// suites older than before, at the given tier.
func MonitorSuitesPageQuery(tier QueryTier) string {
	anns := ""
	if tier.HasAnnotations() {
		anns = annotationsFragment
	}
	return fmt.Sprintf(monitorSuitesPageTemplate, anns)
}

// MonitorThreadsPageQuery returns the query that reads one page of review
// threads older than before.
func MonitorThreadsPageQuery() string { return monitorThreadsPageTemplate }

// MonitorRefQuery returns the ref snapshot query for the given tier.
func MonitorRefQuery(tier QueryTier) string {
	anns := ""
	if tier.HasAnnotations() {
		anns = annotationsFragment
	}
	return fmt.Sprintf(monitorRefCommitTemplate, "MonitorRef", "$ref: String!", fmt.Sprintf(refCommitTargetFragment, anns))
}

// MonitorCommitQuery returns the commit snapshot query for the given tier.
func MonitorCommitQuery(tier QueryTier) string {
	anns := ""
	if tier.HasAnnotations() {
		anns = annotationsFragment
	}
	return fmt.Sprintf(monitorRefCommitTemplate, "MonitorCommit", "$oid: GitObjectID!", fmt.Sprintf(commitObjectFragment, anns))
}
