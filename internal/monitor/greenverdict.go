package monitor

import "sort"

// The green verdict (issue #239).
//
// "Nothing failing or pending among the checks this read could see" is not
// the same sentence as "every check passed". A rerun removes the old check run
// before GitHub creates the new one, and a push moves the head to a commit
// whose check suites do not exist yet: in both windows the rollup is missing
// a check rather than reporting it, and an absent check is neither failing
// nor pending. This file holds the rule that tells the two sentences apart,
// shared by the pull-request and ref/commit diffs.

// Reasons a read with nothing failing or pending is still not green. The
// reason is stored on the snapshot, so the next read knows a green was owed
// even though this one looked clean.
const (
	// GreenWithheldMissing: a check that an earlier read of the same head
	// commit listed is absent from this read.
	GreenWithheldMissing = "missing"
	// GreenWithheldEmpty: the rollup names no passed check at all.
	GreenWithheldEmpty = "empty"
	// GreenWithheldNewHead: this read is the first one of a new head commit.
	// A verdict in the same breath as a push is the case that fooled #239.
	GreenWithheldNewHead = "new-head"
)

// GreenUnverifiedTruncated is the reason an otherwise green read still says
// it was truncated: the payload held more check suites than the read could
// fetch, or a suite held more check runs, so a check in the unread part may be
// failing or still running. The verdict is reported, not withheld, and its
// message names what is unread: withholding it left a watch on such a head
// silent forever.
const GreenUnverifiedTruncated = "the check suite or check run list was truncated"

// ciView is the part of one CI read that the green verdict depends on.
type ciView struct {
	head       string
	failing    []string
	pending    []string
	successful []string
	awaiting   []string
	// observed names every check run in the payload, whatever its state, so
	// a run that is in progress counts as present.
	observed []string
	// blocked is set when the read cannot vouch for completeness because the
	// ruleset is unreadable, so even the set of required checks is unknown.
	blocked bool
	// truncated is set when the suite list held more suites than the read
	// could fetch, so the verdict can only cover the suites it saw.
	truncated bool
	// missing and withheld are what the previous judgement recorded.
	missing  []string
	withheld string
}

// quiet reports whether nothing in the read is failing or pending. Quiet is
// necessary for green, never sufficient.
//
// Awaiting checks are absent required checks. On a complete read their absence
// is a fact; on a truncated one the check may sit in a suite the read could not
// fetch, and holding the verdict over that guess is what left a watch silent
// forever. A truncated read therefore counts as quiet, and the judgement
// reports the verdict unverified instead.
func (v *ciView) quiet() bool {
	if v.blocked {
		return false
	}
	if len(v.failing) > 0 || len(v.pending) > 0 {
		return false
	}
	return v.truncated || len(v.awaiting) == 0
}

// greenJudgement is the outcome of judging one read against the previous one.
type greenJudgement struct {
	// missing names the checks an earlier read of this head listed and this
	// read does not. They carry forward until they reappear.
	missing []string
	// withheld is one of the GreenWithheld* reasons when the read is quiet
	// but not green, and empty otherwise.
	withheld string
	// unverified is the GreenUnverified* reason when the read is green but
	// part of the payload went unread, and empty otherwise.
	unverified string
	// green is true when CI just turned green: the previous read had work in
	// flight, or owed a green it withheld, and this read is green.
	green bool
}

// judgeGreen decides whether curr is a green CI transition from prev.
//
// Pending checks are reported by suite while finished ones are reported by
// run, so a vanished check is looked for among the names a read lists as
// failing, passed or as any check run, never among the pending suite names:
// a suite that finished is replaced by its runs' names, not lost.
func judgeGreen(prev, curr *ciView) greenJudgement {
	var j greenJudgement
	sameHead := prev != nil && prev.head == curr.head
	if sameHead {
		present := map[string]bool{}
		for _, list := range [][]string{curr.failing, curr.pending, curr.successful, curr.awaiting, curr.observed} {
			for _, name := range list {
				present[name] = true
			}
		}
		seen := map[string]bool{}
		for _, list := range [][]string{prev.failing, prev.successful, prev.observed, prev.missing} {
			for _, name := range list {
				if !present[name] && !seen[name] {
					seen[name] = true
					j.missing = append(j.missing, name)
				}
			}
		}
	}
	if !curr.quiet() {
		return j
	}
	switch {
	case len(j.missing) > 0 && !curr.truncated:
		// On a complete read a vanished check is the rerun window #239
		// guarded. On a truncated one it may simply have fallen out of the
		// readable window, so the absence proves nothing and the verdict is
		// reported unverified instead of withheld.
		j.withheld = GreenWithheldMissing
	case len(curr.successful) == 0:
		j.withheld = GreenWithheldEmpty
	case prev != nil && prev.head != "" && !sameHead:
		j.withheld = GreenWithheldNewHead
	}
	if curr.truncated {
		j.unverified = GreenUnverifiedTruncated
	}
	prevOwed := prev != nil && (!prev.quiet() || prev.withheld != "")
	j.green = j.withheld == "" && prevOwed
	return j
}

func prCIView(s *PRStatus) *ciView {
	if s == nil {
		return nil
	}
	return &ciView{
		head:       s.LastCommit.Oid,
		failing:    s.FailingChecks,
		pending:    s.PendingChecks,
		successful: s.SuccessfulChecks,
		awaiting:   s.AwaitingChecks,
		observed:   s.ObservedChecks,
		blocked:    s.RulesetError != "",
		truncated:  s.TruncatedSuites,
		missing:    s.MissingChecks,
		withheld:   s.GreenWithheld,
	}
}

func refCIView(s *RefStatus) *ciView {
	if s == nil {
		return nil
	}
	return &ciView{
		head:       s.Oid,
		failing:    s.FailingChecks,
		pending:    s.PendingChecks,
		successful: s.SuccessfulChecks,
		observed:   s.ObservedChecks,
		truncated:  s.TruncatedSuites,
		missing:    s.MissingChecks,
		withheld:   s.GreenWithheld,
	}
}

// greenEvent builds the ci-all-green event with its evidence: the checks the
// read saw pass, by name, and the head commit the verdict belongs to.
// unverified is the reason the verdict covers only part of the payload, and
// is empty when it covers it all.
func greenEvent(passed []string, head CommitSummary, unverified string) Event {
	commit := head
	// The rollup read can hand the names back in any order, and a map
	// iteration upstream can vary between runs. Sort a copy so one read
	// always renders one sentence: a message that reorders itself is a test
	// that fails once and passes on rerun.
	names := append([]string(nil), passed...)
	sort.Strings(names)
	return Event{
		Type:         EventCIAllGreen,
		PassedChecks: names,
		Commit:       &commit,
		Unverified:   unverified,
	}
}
