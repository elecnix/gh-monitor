package monitor

import (
	"fmt"
	"strings"
)

// CarryForwardShed retains the last-known values for surfaces the current
// snapshot's tier no longer fetches (listed in curr.ShedSurfaces, a typed
// Surfaces vocabulary — see surface.go), so Diff sees "not watched" rather
// than "cleared": a shed review decision must not read as dismissed, shed
// check annotations must not vanish, and shed comments/threads must not
// re-emit as new. Without this, dropping a tier would fire false events — an
// APPROVED review reading as DISMISSED is the worst of them.
//
// It must run before Diff, and only against the consumer's own previous
// snapshot (shed surfaces on the very first poll have nothing to carry).
func CarryForwardShed(prev, curr *PRStatus) {
	if prev == nil || curr == nil || len(curr.ShedSurfaces) == 0 {
		return
	}
	shed := curr.ShedSurfaces
	if shed.Has(SurfaceAnnotations) {
		curr.CheckAnnotations = append([]AnnotationSummary(nil), prev.CheckAnnotations...)
		curr.AnnotationsTruncated = prev.AnnotationsTruncated
		curr.AnnotationsURL = prev.AnnotationsURL
	}
	if shed.Has(SurfaceReviews) {
		curr.ReviewDecision = prev.ReviewDecision
		curr.ReviewAuthor = prev.ReviewAuthor
	}
	if shed.Has(SurfaceReviewThreads) {
		curr.UnresolvedThreads = append([]ThreadSummary(nil), prev.UnresolvedThreads...)
	}
	if shed.Has(SurfaceComments) {
		curr.GeneralComments = append([]GeneralComment(nil), prev.GeneralComments...)
	}
}

// Diff returns the genuinely-new changes between prev and curr.
//
// It records its CI judgement on curr (MissingChecks, GreenWithheld), so curr
// must be the caller's own snapshot and becomes the next call's prev.
//
// First-poll semantics (documented decision): when prev is nil the call is a
// baseline — it establishes state and emits NO events. This mirrors pi's "first
// poll learns state silently" for the commit oid and review decision, and
// extends it to every kind so the first snapshot never spams pre-existing
// comments, threads, failing checks, or conflicts as if they were new. Callers
// that want to surface the current state on first poll should read the PRStatus
// directly rather than relying on Diff.
func Diff(prev *PRStatus, curr *PRStatus) []Event {
	return diffImpl(prev, curr, false)
}

// annotationFilterEvents reports an annotation filter that matches nothing, once:
// on the first poll, and again only if the unmatched set appears or changes. A
// notice every poll would become the noise this filter exists to remove.
func annotationFilterEvents(prev, curr *PRStatus) []Event {
	if len(curr.AnnotationFilterUnmatched) == 0 {
		return nil
	}
	if prev != nil && sameStrings(prev.AnnotationFilterUnmatched, curr.AnnotationFilterUnmatched) {
		return nil
	}
	return []Event{{
		Type: EventDegraded,
		Notice: fmt.Sprintf("⚠️ annotation filter matches no check on this payload: %s not seen; the checks here are %s. Fix --annotation-checks or the annotationChecks preference.",
			strings.Join(curr.AnnotationFilterUnmatched, ", "),
			strings.Join(curr.ObservedChecks, ", ")),
	}}
}

// sameStrings reports whether a and b hold the same names in the same order.
func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// DiffRetrigger is like Diff but diffs the thread and general-comment portions
// against an EMPTY baseline, so every currently-open unresolved thread and
// general comment re-emits on each poll (the retriggerComments preference).
// Checks / CI-green / review / commit / state transitions still diff against the
// real prev so those don't spam. The prev==nil first poll stays silent.
func DiffRetrigger(prev *PRStatus, curr *PRStatus) []Event {
	return diffImpl(prev, curr, true)
}

func diffImpl(prev *PRStatus, curr *PRStatus, retrigger bool) []Event {
	if curr == nil {
		return nil
	}
	// A wrong filter must be reported on the first poll too. The rest of the diff
	// is silent on the first poll because everything would read as new; this is
	// not a change, it is a statement about the configuration, and waiting for a
	// previous poll to compare against would leave the most common case — a typo
	// present from the start — unreported forever.
	if prev == nil {
		return annotationFilterEvents(nil, curr)
	}

	// Under retrigger, threads/comments diff against an empty baseline so open
	// items re-notify every poll; everything else still diffs against prev.
	threadPrev := prev.UnresolvedThreads
	commentPrev := prev.GeneralComments
	if retrigger {
		threadPrev = nil
		commentPrev = nil
	}

	var events []Event

	// Conflict newly appeared.
	if curr.Conflict && !prev.Conflict {
		events = append(events, Event{Type: EventConflict})
	}

	// Checks failing now that were not failing before.
	if newFailing := diffNewStrings(prev.FailingChecks, curr.FailingChecks); len(newFailing) > 0 {
		events = append(events, Event{Type: EventNewFailingChecks, Checks: newFailing})
	}

	// CI went green: prev had work in flight, or owed a green it withheld, and
	// curr shows passed checks on a head an earlier read already saw, with no
	// check missing (issue #239). The judgement is recorded on curr, so the
	// next diff knows what this one withheld.
	j := judgeGreen(prCIView(prev), prCIView(curr))
	curr.MissingChecks, curr.GreenWithheld = j.missing, j.withheld
	if j.green {
		events = append(events, greenEvent(curr.SuccessfulChecks, curr.LastCommit, j.unverified))
	}

	// New or updated unresolved threads.
	if newThreads := diffNewThreads(threadPrev, curr.UnresolvedThreads); len(newThreads) > 0 {
		events = append(events, Event{Type: EventNewUnresolvedThreads, Threads: newThreads})
	}

	// New general comments.
	if newComments := diffNewComments(commentPrev, curr.GeneralComments); len(newComments) > 0 {
		events = append(events, Event{Type: EventNewGeneralComments, Comments: newComments})
	}

	// Review decision transitions (mirrors analyzer.ts formatStatusUpdate).
	if curr.ReviewDecision != prev.ReviewDecision {
		switch {
		case curr.ReviewDecision == "APPROVED":
			events = append(events, Event{Type: EventReviewApproved, ReviewState: curr.ReviewDecision, ReviewAuthor: curr.ReviewAuthor})
		case curr.ReviewDecision == "CHANGES_REQUESTED":
			events = append(events, Event{Type: EventReviewChangesRequested, ReviewState: curr.ReviewDecision, ReviewAuthor: curr.ReviewAuthor})
		case (curr.ReviewDecision == "" || curr.ReviewDecision == "DISMISSED") &&
			prev.ReviewDecision != "" && prev.ReviewDecision != "PENDING" && prev.ReviewDecision != "DISMISSED":
			events = append(events, Event{Type: EventReviewDismissed, ReviewState: curr.ReviewDecision, ReviewAuthor: curr.ReviewAuthor})
		}
	}

	// New head commit.
	if curr.LastCommit.Oid != "" && curr.LastCommit.Oid != prev.LastCommit.Oid {
		commit := curr.LastCommit
		events = append(events, Event{Type: EventNewCommit, Commit: &commit})
	}

	// State transitions.
	if curr.Merged && !prev.Merged {
		events = append(events, Event{Type: EventMerged})
	} else if curr.State == "CLOSED" && prev.State != "CLOSED" {
		events = append(events, Event{Type: EventClosed})
	}

	// New check-run annotations.
	// A filter that matches nothing must say so. Silence and a typo look
	// identical from here otherwise, and the operator's next move — waiting for
	// annotations that can never arrive — is the wrong one.
	events = append(events, annotationFilterEvents(prev, curr)...)

	if newAnn := diffAnnotations(prev.CheckAnnotations, curr.CheckAnnotations); len(newAnn) > 0 {
		evt := Event{Type: EventCheckAnnotations, Annotations: newAnn}
		if curr.AnnotationsTruncated {
			evt.AnnotationsTruncated = true
			evt.AnnotationsURL = curr.AnnotationsURL
		}
		events = append(events, evt)
	}

	return events
}

// diffNewStrings returns items in curr not present in prev, preserving order.
func diffNewStrings(prev, curr []string) []string {
	seen := make(map[string]bool, len(prev))
	for _, p := range prev {
		seen[p] = true
	}
	var out []string
	for _, c := range curr {
		if !seen[c] {
			out = append(out, c)
		}
	}
	return out
}

// diffNewComments returns comments whose ids are absent from prev.
func diffNewComments(prev, curr []GeneralComment) []GeneralComment {
	seen := make(map[string]bool, len(prev))
	for _, p := range prev {
		seen[p.ID] = true
	}
	var out []GeneralComment
	for _, c := range curr {
		if !seen[c.ID] {
			out = append(out, c)
		}
	}
	return out
}

// diffNewThreads returns threads that are "new" per isThreadNew: a thread whose
// id is absent from prev, or that gained a comment id not seen in prev.
func diffNewThreads(prev, curr []ThreadSummary) []ThreadSummary {
	prevIDs := make(map[string]bool, len(prev))
	prevCommentIDs := make(map[string]map[string]bool, len(prev))
	for _, t := range prev {
		prevIDs[t.ID] = true
		ids := make(map[string]bool, len(t.CommentIDs))
		for _, cid := range t.CommentIDs {
			ids[cid] = true
		}
		prevCommentIDs[t.ID] = ids
	}
	var out []ThreadSummary
	for _, t := range curr {
		if isThreadNew(t, prevIDs, prevCommentIDs) {
			out = append(out, t)
		}
	}
	return out
}

// isThreadNew reports whether a thread has content not seen in the previous
// snapshot: it did not exist before, or one of its current comment ids is new.
func isThreadNew(thread ThreadSummary, prevIDs map[string]bool, prevCommentIDs map[string]map[string]bool) bool {
	if !prevIDs[thread.ID] {
		return true
	}
	prevCids, ok := prevCommentIDs[thread.ID]
	if !ok {
		return true
	}
	for _, cid := range thread.CommentIDs {
		if !prevCids[cid] {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// DiffRef — diff two RefStatus snapshots (CI-only monitoring)
// ---------------------------------------------------------------------------

// DiffRef returns genuinely-new CI events between two ref snapshots.
// First-poll (prev == nil) is silent. Like Diff, it records its CI judgement
// on curr.
func DiffRef(prev *RefStatus, curr *RefStatus) []Event {
	if prev == nil || curr == nil {
		return nil
	}

	var events []Event

	// New failing checks.
	if newFailing := diffNewStrings(prev.FailingChecks, curr.FailingChecks); len(newFailing) > 0 {
		events = append(events, Event{Type: EventNewFailingChecks, Checks: newFailing})
	}

	// CI all green, by the same rule as a pull request (issue #239).
	j := judgeGreen(refCIView(prev), refCIView(curr))
	curr.MissingChecks, curr.GreenWithheld = j.missing, j.withheld
	if j.green {
		events = append(events, greenEvent(curr.SuccessfulChecks, CommitSummary{
			Oid:             curr.Oid,
			ShortOid:        curr.ShortOid,
			Author:          curr.Author,
			MessageHeadline: curr.MessageHeadline,
		}, j.unverified))
	}

	// New commit (OID changed).
	if curr.Oid != "" && curr.Oid != prev.Oid {
		commit := CommitSummary{
			Oid:             curr.Oid,
			ShortOid:        curr.ShortOid,
			Author:          curr.Author,
			MessageHeadline: curr.MessageHeadline,
		}
		events = append(events, Event{Type: EventNewCommit, Commit: &commit})
	}

	return events
}

// ---------------------------------------------------------------------------
// DiffIssues — diff two IssueStatus snapshots
// ---------------------------------------------------------------------------

// DiffIssues returns genuinely-new issue events between two snapshots.
// First-poll (prev == nil) is silent.
func DiffIssues(prev *IssueStatus, curr *IssueStatus) []Event {
	if prev == nil || curr == nil {
		return nil
	}

	var events []Event

	// State transitions.
	if curr.State != prev.State {
		switch {
		case curr.State == "CLOSED" && prev.State == "OPEN":
			events = append(events, Event{Type: EventIssueClosed})
		case curr.State == "OPEN" && prev.State == "CLOSED":
			events = append(events, Event{Type: EventIssueReopened})
		}
	}

	// New comments (by ID, same pattern as PR comments).
	prevIDs := make(map[string]bool, len(prev.Comments))
	for _, c := range prev.Comments {
		prevIDs[c.ID] = true
	}
	var newComments []IssueCommentSummary
	for _, c := range curr.Comments {
		if !prevIDs[c.ID] {
			newComments = append(newComments, c)
		}
	}
	if len(newComments) > 0 {
		events = append(events, Event{Type: EventIssueNewComment, IssueComments: newComments})
	}

	return events
}

// ---------------------------------------------------------------------------
// DiffRun — diff two RunStatus snapshots (workflow-run monitoring)
// ---------------------------------------------------------------------------

// DiffRun returns genuinely-new workflow-run events between two snapshots.
// First-poll (prev == nil) is silent. The run reaches a terminal state when
// its status becomes "completed"; the conclusion (success, failure, timed_out,
// cancelled, neutral, action_required, stale, skipped) is carried on the
// run-completed event.
func DiffRun(prev, curr *RunStatus) []Event {
	if prev == nil || curr == nil {
		return nil
	}
	if prev.Status == curr.Status {
		return nil
	}
	switch curr.Status {
	case "completed":
		return []Event{{Type: EventRunCompleted, RunConclusion: curr.Conclusion}}
	case "in_progress":
		return []Event{{Type: EventRunInProgress}}
	case "queued":
		return []Event{{Type: EventRunQueued}}
	default:
		return nil
	}
}

// ---------------------------------------------------------------------------
// DiffRepo — diff two RepoStatus snapshots (repo monitoring)
// ---------------------------------------------------------------------------

// DiffRepo returns genuinely-new PR and issue events between two repo snapshots.
// First-poll (prev == nil) is silent. Items are matched by number; anything in
// curr not present in prev is emitted as a new event (one event per item).
func DiffRepo(prev, curr *RepoStatus) []Event {
	if prev == nil || curr == nil {
		return nil
	}

	prevPRs := make(map[int]bool, len(prev.PRs))
	for _, p := range prev.PRs {
		prevPRs[p.Number] = true
	}
	prevIssues := make(map[int]bool, len(prev.Issues))
	for _, i := range prev.Issues {
		prevIssues[i.Number] = true
	}

	var events []Event
	for _, p := range curr.PRs {
		if !prevPRs[p.Number] {
			events = append(events, Event{Type: EventRepoNewPR, RepoItems: []RepoItemSummary{p}})
		}
	}
	for _, i := range curr.Issues {
		if !prevIssues[i.Number] {
			events = append(events, Event{Type: EventRepoNewIssue, RepoItems: []RepoItemSummary{i}})
		}
	}
	return events
}

// ---------------------------------------------------------------------------
// Annotation types and helpers
// ---------------------------------------------------------------------------

// diffAnnotations returns annotations in curr that are not in prev.
// Annotations are matched by (check_name, path, line, level, title, message).
// Level filtering is performed at snapshot time via AnnotationLevels; the
// diff itself treats every annotation in CheckAnnotations equally.
func diffAnnotations(prev, curr []AnnotationSummary) []AnnotationSummary {
	seen := make(map[string]bool, len(prev))
	for _, a := range prev {
		seen[annotationKey(a)] = true
	}
	var out []AnnotationSummary
	for _, a := range curr {
		if !seen[annotationKey(a)] {
			out = append(out, a)
		}
	}
	return out
}

// annotationKey returns a stable dedup key for an annotation: check,
// path, line, level, title, and message combined.
func annotationKey(a AnnotationSummary) string { return a.Key() }
