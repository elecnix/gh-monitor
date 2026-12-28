package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/backend/remote"
	"github.com/elecnix/gh-monitor/internal/ghcli"
	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// greenPR builds a monitor GraphQL payload for an open PR whose single check
// run is already green and which carries no comments, threads, or conflicts —
// the shape whose first poll fires exactly one ci-all-green and nothing else.
func greenPR() obj {
	return obj{
		"repository": obj{
			"pullRequest": obj{
				"state":     "OPEN",
				"merged":    false,
				"mergeable": "MERGEABLE",
				"commits": obj{"nodes": []interface{}{obj{"commit": obj{
					"oid": "abcdef1234",
					"checkSuites": obj{"nodes": []interface{}{obj{
						"app":       obj{"name": "CI"},
						"checkRuns": obj{"nodes": []interface{}{obj{"name": "build", "conclusion": "SUCCESS"}}},
					}}},
				}}}},
			},
		},
	}
}

// untilNotification is the subset of a rendered notification the --until
// tests assert on.
type untilNotification struct {
	Type string `json:"type"`
}

// notificationTypes parses the NDJSON lines of a monitor run's stdout into the
// ordered list of notification types.
func notificationTypes(t *testing.T, stdout string) []string {
	t.Helper()
	var types []string
	for _, ln := range strings.Split(strings.TrimSpace(stdout), "\n") {
		if ln == "" {
			continue
		}
		var n untilNotification
		require.NoError(t, json.Unmarshal([]byte(ln), &n), "line not valid json: %s", ln)
		types = append(types, n.Type)
	}
	return types
}

// TestMonitorUntilFiresAndReportsTheTriggeringEvent is the exit-0 path: the
// first event in the stream whose kind is in the --until set is reported and
// the watch stops at the end of its batch. Neither update sets More, so each
// is a batch of its own and the second never prints.
func TestMonitorUntilFiresAndReportsTheTriggeringEvent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GH_HOST", "")

	at := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	endpoint := serveTestBackend(t, remote.ServerConfig{
		Name:  "relay",
		Kinds: []backend.Kind{backend.KindPR},
		Source: &staticSource{
			updates: []backend.Update{
				{
					Event: backend.Event{Type: backend.EventNewFailingChecks, Checks: []string{"build"}},
					At:    at,
				},
				{
					Event: backend.Event{Type: backend.EventNewUnresolvedThreads},
					At:    at,
				},
			},
		},
	})
	t.Setenv(backendEndpointEnv, endpoint)
	originalFactory := apiClientFactory
	defer func() { apiClientFactory = originalFactory }()
	apiClientFactory = func(string) ghcli.API { return &commandFakeAPI{} }

	root := newRootCommand()
	stdout := &bytes.Buffer{}
	root.SetOut(stdout)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"7", "-R", "o/r", "--until", "ci-all-green,new-failing-checks"})
	require.NoError(t, root.Execute())

	types := notificationTypes(t, stdout.String())
	// The triggering event is reported, then the watch stops: the second
	// update belongs to the next batch.
	require.Equal(t, []string{"new-failing-checks"}, types)
}

// TestMonitorUntilNotMetWhenStreamCoversNoMember is the exit-2 sentinel path:
// the stream ends without any member of the --until set firing, so the caller
// must be able to tell "condition met" (0) from "the watch ended first" (2).
func TestMonitorUntilNotMetWhenStreamCoversNoMember(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GH_HOST", "")

	at := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	endpoint := serveTestBackend(t, remote.ServerConfig{
		Name:  "relay",
		Kinds: []backend.Kind{backend.KindPR},
		Source: &staticSource{
			updates: []backend.Update{
				{
					Event: backend.Event{Type: backend.EventNewFailingChecks, Checks: []string{"build"}},
					At:    at,
				},
				{
					Event:    backend.Event{Type: backend.EventMerged},
					At:       at,
					Terminal: true,
				},
			},
		},
	})
	t.Setenv(backendEndpointEnv, endpoint)
	originalFactory := apiClientFactory
	defer func() { apiClientFactory = originalFactory }()
	apiClientFactory = func(string) ghcli.API { return &commandFakeAPI{} }

	root := newRootCommand()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"7", "-R", "o/r", "--until", "ci-all-green"})
	err := root.Execute()
	require.Error(t, err)
	require.ErrorIs(t, err, errUntilNotMet)
}

// TestMonitorUntilAlreadyGreenPRExitsZero pins the --once interaction: a
// --once read asks for the current state, so the ci-all-green its one poll
// reports for a green PR satisfies --until ci-all-green. A continuous watch
// ignores that replay (issue #232).
func TestMonitorUntilAlreadyGreenPRExitsZero(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GH_HOST", "")
	originalFactory := apiClientFactory
	defer func() { apiClientFactory = originalFactory }()

	fake := &commandFakeAPI{graphqlFunc: func(query string, variables map[string]interface{}, result interface{}) error {
		return assignJSON(result, greenPR())
	}}
	apiClientFactory = func(string) ghcli.API { return fake }

	root := newRootCommand()
	stdout := &bytes.Buffer{}
	root.SetOut(stdout)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"7", "-R", "o/r", "--once", "--until", "ci-all-green"})
	require.NoError(t, root.Execute())

	assert.Contains(t, notificationTypes(t, stdout.String()), "ci-all-green",
		"the triggering event must be reported before exiting")
}

// TestMonitorUntilMultiMemberSetFiresOnFirstMatchingMember: a multi-member
// set exits on the FIRST member to fire in the stream, not on any fixed
// member order.
func TestMonitorUntilMultiMemberSetFiresOnFirstMatchingMember(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GH_HOST", "")

	at := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	endpoint := serveTestBackend(t, remote.ServerConfig{
		Name:  "relay",
		Kinds: []backend.Kind{backend.KindPR},
		Source: &staticSource{
			updates: []backend.Update{
				{
					Event: backend.Event{Type: backend.EventNewFailingChecks, Checks: []string{"build"}},
					At:    at,
				},
				{
					Event: backend.Event{Type: backend.EventConflict},
					At:    at,
				},
				// Below the trigger: must never be reported.
				{
					Event: backend.Event{Type: backend.EventNewUnresolvedThreads},
					At:    at,
				},
			},
		},
	})
	t.Setenv(backendEndpointEnv, endpoint)
	originalFactory := apiClientFactory
	defer func() { apiClientFactory = originalFactory }()
	apiClientFactory = func(string) ghcli.API { return &commandFakeAPI{} }

	root := newRootCommand()
	stdout := &bytes.Buffer{}
	root.SetOut(stdout)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"7", "-R", "o/r", "--until", "ci-all-green,conflict"})
	require.NoError(t, root.Execute())

	types := notificationTypes(t, stdout.String())
	// new-failing-checks is emitted (it is not a member) and conflict is the
	// first member to fire; the next batch is never replayed.
	require.Equal(t, []string{"new-failing-checks", "conflict"}, types)
}

// blockingSource opens a watch that never delivers an update and never
// closes: the stream stays alive until the client gives up.
type blockingSource struct {
	watched chan backend.Target
}

func (s *blockingSource) Watch(ctx context.Context, t backend.Target, _ backend.WatchOptions) (<-chan backend.Update, error) {
	if s.watched != nil {
		select {
		case s.watched <- t:
		default:
		}
	}
	// Block until the server context ends (the client hung up), then close,
	// so the transport-level stream ends the way a real quiet target does.
	ch := make(chan backend.Update)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

// TestMonitorUntilCtrlCIsNotConditionNotMet pins the Ctrl-C contract: a
// SIGINT during a watch whose --until set never fired is neither "condition
// met" nor "the watch ended on its own" — it is the user cancelling, so the
// command must exit as before (nil from Execute, exit 0 from ExecuteOrExit)
// and never report errUntilNotMet.
func TestMonitorUntilCtrlCIsNotConditionNotMet(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GH_HOST", "")

	src := &blockingSource{watched: make(chan backend.Target, 1)}
	endpoint := serveTestBackend(t, remote.ServerConfig{
		Name:   "relay",
		Kinds:  []backend.Kind{backend.KindPR},
		Source: src,
	})
	t.Setenv(backendEndpointEnv, endpoint)
	originalFactory := apiClientFactory
	defer func() { apiClientFactory = originalFactory }()
	apiClientFactory = func(string) ghcli.API { return &commandFakeAPI{} }

	root := newRootCommand()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"7", "-R", "o/r", "--until", "ci-all-green"})

	done := make(chan error, 1)
	go func() { done <- root.Execute() }()

	// The signal handler is installed before the backend is attached, so once
	// the watch request reaches the source, SIGINT is guaranteed to cancel the
	// command's context instead of killing the test process.
	select {
	case <-src.watched:
	case <-time.After(10 * time.Second):
		t.Fatal("watch never started")
	}
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))

	select {
	case err := <-done:
		require.NoError(t, err)
		require.NotErrorIs(t, err, errUntilNotMet)
	case <-time.After(10 * time.Second):
		t.Fatal("watch did not end after SIGINT")
	}
}

// TestMonitorUntilRejectsUnknownKind mirrors TestMonitorEventsRejectsUnknownKind:
// a typo in --until is a loud error, not a condition that never fires.
func TestMonitorUntilRejectsUnknownKind(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GH_HOST", "")
	originalFactory := apiClientFactory
	defer func() { apiClientFactory = originalFactory }()
	apiClientFactory = func(string) ghcli.API { return &commandFakeAPI{} }

	root := newRootCommand()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"7", "-R", "o/r", "--once", "--until", "ci-all-green,not-a-real-kind"})
	err := root.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not-a-real-kind")
}

// redPRWithBacklog builds an OPEN PR whose only check run failed and which
// already carries an unresolved review thread and a general comment. Its first
// poll diffs against an empty baseline, so the batch replays that backlog, and
// the diff orders new-failing-checks ahead of the thread and the comment.
func redPRWithBacklog() obj {
	comment := func(id string) obj {
		return obj{"id": id, "body": "fix this", "author": obj{"login": "reviewer"}, "createdAt": "2026-01-01T00:00:00Z", "reactionGroups": []interface{}{}}
	}
	return obj{
		"repository": obj{
			"pullRequest": obj{
				"state":     "OPEN",
				"merged":    false,
				"mergeable": "MERGEABLE",
				"comments":  obj{"nodes": []interface{}{comment("IC_general1")}},
				"reviewThreads": obj{"nodes": []interface{}{obj{
					"id": "PRRT_1", "isResolved": false, "isOutdated": false, "path": "main.go",
					"comments": obj{"nodes": []interface{}{comment("PRRC_first")}},
				}}},
				"commits": obj{"nodes": []interface{}{obj{"commit": obj{
					"oid": "abcdef1234",
					"checkSuites": obj{"nodes": []interface{}{obj{
						"app":       obj{"name": "CI"},
						"status":    "COMPLETED",
						"checkRuns": obj{"nodes": []interface{}{obj{"name": "build", "status": "COMPLETED", "conclusion": "FAILURE"}}},
					}}},
				}}}},
			},
		},
	}
}

// TestMonitorUntilPrintsTheWholeFirstPollBatch is issue #116: a --until
// member that fires partway through the first poll's batch must not drop the
// events the diff orders after it. The watch prints the whole batch, then
// exits on that same poll.
func TestMonitorUntilPrintsTheWholeFirstPollBatch(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GH_HOST", "")
	originalFactory := apiClientFactory
	defer func() { apiClientFactory = originalFactory }()

	fake := &commandFakeAPI{graphqlFunc: func(query string, variables map[string]interface{}, result interface{}) error {
		if strings.Contains(query, "addReaction") {
			return nil
		}
		return assignJSON(result, redPRWithBacklog())
	}}
	apiClientFactory = func(string) ghcli.API { return fake }

	root := newRootCommand()
	stdout := &bytes.Buffer{}
	root.SetOut(stdout)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"7", "-R", "o/r", "--once", "--until", "new-failing-checks"})
	require.NoError(t, root.Execute())

	types := notificationTypes(t, stdout.String())
	require.Contains(t, types, "new-failing-checks")
	assert.Contains(t, types, "new-unresolved-threads",
		"the thread follows the trigger in the same batch and must still print")
	assert.Contains(t, types, "new-general-comments",
		"the comment follows the trigger in the same batch and must still print")
}

// CI goes green in the same read that first sees the thread. Both
// updates must reach stdout even if the first one satisfies --until.
func TestMonitorGreenAndNewThreadInOnePoll(t *testing.T) {
	consumer := monitor.NewPRConsumer(monitor.RunOptions{})
	var updates []backend.Update
	poll := func(status *monitor.PRStatus) {
		add, flush := backend.Batch(func(u backend.Update) { updates = append(updates, u) })
		consumer.Consume(status, add)
		flush()
	}
	head := backend.CommitSummary{Oid: "abcdef1"}
	poll(&monitor.PRStatus{State: "OPEN", LastCommit: head, PendingChecks: []string{"build"}})
	poll(&monitor.PRStatus{
		State: "OPEN", LastCommit: head, SuccessfulChecks: []string{"build"},
		UnresolvedThreads: []backend.ThreadSummary{{ID: "t1", Path: "a.go", CommentIDs: []string{"c1"}}},
	})
	for _, args := range [][]string{nil, {"--until", "ci-all-green,new-unresolved-threads"}} {
		out, err := runUntilAny(t, updates, args...)
		require.NoError(t, err)
		assert.Equal(t, []string{"first-poll", "ci-all-green", "new-unresolved-threads"}, notificationTypes(t, out))
	}
}

// TestMonitorUntilExitsAtTheEndOfTheTriggeringBatch pins where the watch
// stops: every update the source marks as part of the trigger's batch
// (Update.More) prints, and the next batch never does.
func TestMonitorUntilExitsAtTheEndOfTheTriggeringBatch(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GH_HOST", "")

	at := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	endpoint := serveTestBackend(t, remote.ServerConfig{
		Name:  "relay",
		Kinds: []backend.Kind{backend.KindPR},
		Source: &staticSource{
			updates: []backend.Update{
				// First batch: the trigger, then two events after it.
				{Event: backend.Event{Type: backend.EventNewFailingChecks, Checks: []string{"build"}}, At: at, More: true},
				{Event: backend.Event{Type: backend.EventNewUnresolvedThreads}, At: at, More: true},
				{Event: backend.Event{Type: backend.EventCheckAnnotations}, At: at},
				// Second batch: must never be reported.
				{Event: backend.Event{Type: backend.EventNewGeneralComments}, At: at},
			},
		},
	})
	t.Setenv(backendEndpointEnv, endpoint)
	originalFactory := apiClientFactory
	defer func() { apiClientFactory = originalFactory }()
	apiClientFactory = func(string) ghcli.API { return &commandFakeAPI{} }

	root := newRootCommand()
	stdout := &bytes.Buffer{}
	root.SetOut(stdout)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"7", "-R", "o/r", "--until", "new-failing-checks"})
	require.NoError(t, root.Execute())

	require.Equal(t, []string{"new-failing-checks", "new-unresolved-threads", "check-annotations"},
		notificationTypes(t, stdout.String()))
}

// untilAnyUpdates is a stream whose first event is new-failing-checks and
// whose second is merged, each in a batch of its own.
func untilAnyUpdates() []backend.Update {
	at := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	return []backend.Update{
		{Event: backend.Event{Type: backend.EventNewFailingChecks, Checks: []string{"build"}}, At: at},
		{Event: backend.Event{Type: backend.EventMerged}, At: at, Terminal: true},
	}
}

func runUntilAny(t *testing.T, updates []backend.Update, args ...string) (string, error) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GH_HOST", "")
	endpoint := serveTestBackend(t, remote.ServerConfig{
		Name:   "relay",
		Kinds:  []backend.Kind{backend.KindPR},
		Source: &staticSource{updates: updates},
	})
	t.Setenv(backendEndpointEnv, endpoint)
	originalFactory := apiClientFactory
	t.Cleanup(func() { apiClientFactory = originalFactory })
	apiClientFactory = func(string) ghcli.API { return &commandFakeAPI{} }

	root := newRootCommand()
	stdout := &bytes.Buffer{}
	root.SetOut(stdout)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs(append([]string{"7", "-R", "o/r"}, args...))
	err := root.Execute()
	return stdout.String(), err
}

// TestMonitorUntilAnyExitsOnTheFirstEventOfAnyKind: `any` is the whole
// spelling of "wake me on anything".
func TestMonitorUntilAnyExitsOnTheFirstEventOfAnyKind(t *testing.T) {
	for _, spelling := range []string{"any", "any-event", "ANY"} {
		t.Run(spelling, func(t *testing.T) {
			out, err := runUntilAny(t, untilAnyUpdates(), "--until", spelling)
			require.NoError(t, err)
			require.Equal(t, []string{"new-failing-checks"}, notificationTypes(t, out))
		})
	}
}

// TestMonitorUntilAnyCombinesWithOtherValues: `any` next to a named kind
// changes nothing; the first event still wakes the watch.
func TestMonitorUntilAnyCombinesWithOtherValues(t *testing.T) {
	out, err := runUntilAny(t, untilAnyUpdates(), "--until", "merged,any")
	require.NoError(t, err)
	require.Equal(t, []string{"new-failing-checks"}, notificationTypes(t, out))
}

// TestMonitorUntilAnyIgnoresEventsTheEventsFilterDrops: an event that
// --events suppresses does not count, so --until any waits for the next one.
func TestMonitorUntilAnyIgnoresEventsTheEventsFilterDrops(t *testing.T) {
	out, err := runUntilAny(t, untilAnyUpdates(), "--until", "any", "--events", "merged")
	require.NoError(t, err)
	require.Equal(t, []string{"merged"}, notificationTypes(t, out))
}

// TestMonitorUntilAnyNotMetWhenTheWatchEndsFirst: the exit-2 contract is the
// same as for a list.
func TestMonitorUntilAnyNotMetWhenTheWatchEndsFirst(t *testing.T) {
	_, err := runUntilAny(t, untilAnyUpdates(), "--until", "any", "--events", "conflict")
	require.ErrorIs(t, err, errUntilNotMet)
}

// firstPollReplay is the batch a watch with no baseline receives first: the
// first-poll marker, then the state that was already true reported as an
// event. The source marks every update but the last with More.
func firstPollReplay(replayed backend.Event) []backend.Update {
	at := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	return []backend.Update{
		{Event: backend.Event{Type: backend.EventFirstPoll}, At: at, More: true},
		{Event: replayed, At: at},
	}
}

// replayedMembers lists the kinds issue #232 names: each is a state the first
// poll replays, and each can also change later in the watch.
func replayedMembers() []backend.Event {
	return []backend.Event{
		{Type: backend.EventCIAllGreen},
		{Type: backend.EventNewFailingChecks, Checks: []string{"build"}},
		{Type: backend.EventNewGeneralComments},
	}
}

// TestMonitorUntilIgnoresTheFirstPollReplay is issue #232: a watch with no
// baseline replays the state that was already true, and that replay must not
// satisfy --until. The same kind reported by a later poll is a change, so it
// ends the watch, and the batch after it never prints.
func TestMonitorUntilIgnoresTheFirstPollReplay(t *testing.T) {
	at := time.Date(2026, 8, 16, 12, 5, 0, 0, time.UTC)
	for _, member := range replayedMembers() {
		t.Run(string(member.Type), func(t *testing.T) {
			updates := append(firstPollReplay(member),
				backend.Update{Event: member, At: at},
				// The batch after the trigger: must never be reported.
				backend.Update{Event: backend.Event{Type: backend.EventNewUnresolvedThreads}, At: at},
			)
			out, err := runUntilAny(t, updates, "--until", string(member.Type))
			require.NoError(t, err)
			require.Equal(t, []string{"first-poll", string(member.Type), string(member.Type)}, notificationTypes(t, out))
		})
	}
}

// TestMonitorUntilNotMetWhenOnlyTheReplayCarriesTheMember: a watch that ends
// after its first-poll batch never saw a change, so it reports "the watch
// ended first" (exit 2) even though the replay carried a member.
func TestMonitorUntilNotMetWhenOnlyTheReplayCarriesTheMember(t *testing.T) {
	for _, member := range replayedMembers() {
		t.Run(string(member.Type), func(t *testing.T) {
			out, err := runUntilAny(t, firstPollReplay(member), "--until", string(member.Type))
			require.ErrorIs(t, err, errUntilNotMet)
			require.Equal(t, []string{"first-poll", string(member.Type)}, notificationTypes(t, out),
				"the replay still prints; it only stops counting toward --until")
		})
	}
}

// TestMonitorUntilRestoredWatchExitsOnItsFirstBatch: a watch restored from a
// cursor has a baseline, so its source sends no first-poll and its first batch
// is a change since the cursor. That batch satisfies --until, and it prints
// whole before the watch ends.
func TestMonitorUntilRestoredWatchExitsOnItsFirstBatch(t *testing.T) {
	at := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	updates := []backend.Update{
		{Event: backend.Event{Type: backend.EventCIAllGreen}, At: at, More: true},
		{Event: backend.Event{Type: backend.EventNewGeneralComments}, At: at},
		// The next batch: must never be reported.
		{Event: backend.Event{Type: backend.EventNewUnresolvedThreads}, At: at},
	}
	out, err := runUntilAny(t, updates, "--until", "ci-all-green")
	require.NoError(t, err)
	require.Equal(t, []string{"ci-all-green", "new-general-comments"}, notificationTypes(t, out))
}

// TestMonitorUntilFirstPollNeverSatisfiesIt: first-poll reports that the watch
// started, which is not a change, so neither naming it nor `any` ends the
// watch on it.
func TestMonitorUntilFirstPollNeverSatisfiesIt(t *testing.T) {
	at := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	quietFirstPoll := []backend.Update{{Event: backend.Event{Type: backend.EventFirstPoll}, At: at}}
	for _, until := range []string{"first-poll", "any", "first-poll,ci-all-green"} {
		t.Run(until, func(t *testing.T) {
			out, err := runUntilAny(t, quietFirstPoll, "--until", until)
			require.ErrorIs(t, err, errUntilNotMet)
			require.Equal(t, []string{"first-poll"}, notificationTypes(t, out))
		})
	}
}

// TestMonitorUntilAnySkipsTheReplayAndExitsOnTheNextEvent: `any` waits past
// the first-poll batch like a named member does.
func TestMonitorUntilAnySkipsTheReplayAndExitsOnTheNextEvent(t *testing.T) {
	at := time.Date(2026, 8, 16, 12, 5, 0, 0, time.UTC)
	updates := append(firstPollReplay(backend.Event{Type: backend.EventCIAllGreen}),
		backend.Update{Event: backend.Event{Type: backend.EventNewGeneralComments}, At: at},
		backend.Update{Event: backend.Event{Type: backend.EventNewUnresolvedThreads}, At: at},
	)
	out, err := runUntilAny(t, updates, "--until", "any")
	require.NoError(t, err)
	require.Equal(t, []string{"first-poll", "ci-all-green", "new-general-comments"}, notificationTypes(t, out))
}

// TestMonitorWithoutUntilPrintsEveryBatch: a watch run without --until reads
// the stream to its end, first-poll batch included.
func TestMonitorWithoutUntilPrintsEveryBatch(t *testing.T) {
	at := time.Date(2026, 8, 16, 12, 5, 0, 0, time.UTC)
	updates := append(firstPollReplay(backend.Event{Type: backend.EventCIAllGreen}),
		backend.Update{Event: backend.Event{Type: backend.EventNewGeneralComments}, At: at},
		backend.Update{Event: backend.Event{Type: backend.EventNewUnresolvedThreads}, At: at},
	)
	out, err := runUntilAny(t, updates)
	require.NoError(t, err)
	require.Equal(t, []string{"first-poll", "ci-all-green", "new-general-comments", "new-unresolved-threads"},
		notificationTypes(t, out))
}

// TestMonitorUntilTruncatedSuiteListStillExitsZero: a head commit with more
// check suites than one page holds used to leave every read truncated, so a
// --until ci-all-green watch on it never exited. The read now pages to its
// cap, and what still goes unread past the cap is reported as a
// ci-all-green flagged green_unverified rather than withheld.
func TestMonitorUntilTruncatedSuiteListStillExitsZero(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GH_HOST", "")
	originalFactory := apiClientFactory
	defer func() { apiClientFactory = originalFactory }()

	// 600 green suites on the head: the newest 50 in the snapshot query, and
	// nine older pages of 50 before the cap, which leaves 100 unread.
	const total = 600
	fake := &commandFakeAPI{graphqlFunc: func(query string, variables map[string]interface{}, result interface{}) error {
		end := total
		if before, ok := variables["before"].(string); ok && before != "" {
			_, _ = fmt.Sscanf(before, "cursor-%d", &end)
		}
		start := max(0, end-50)
		nodes := make([]interface{}, 0, end-start)
		for i := start; i < end; i++ {
			nodes = append(nodes, obj{
				"status": "COMPLETED", "conclusion": "SUCCESS",
				"app": obj{"name": "CI", "slug": "ci"},
				"checkRuns": obj{"nodes": []interface{}{obj{
					"name": fmt.Sprintf("job-%03d", i), "status": "COMPLETED", "conclusion": "SUCCESS",
				}}},
			})
		}
		commit := obj{
			"oid": "abcdef1234", "messageHeadline": "headline",
			"checkSuites": obj{
				"totalCount": total,
				"nodes":      nodes,
				"pageInfo":   obj{"hasPreviousPage": start > 0, "startCursor": fmt.Sprintf("cursor-%d", start)},
			},
		}
		if strings.Contains(query, "MonitorSuitesPage") {
			return assignJSON(result, obj{"repository": obj{"object": commit}})
		}
		return assignJSON(result, obj{"repository": obj{"pullRequest": obj{
			"state": "OPEN", "mergeable": "MERGEABLE",
			"commits": obj{"nodes": []interface{}{obj{"commit": commit}}},
		}}})
	}}
	apiClientFactory = func(string) ghcli.API { return fake }

	root := newRootCommand()
	stdout := &bytes.Buffer{}
	root.SetOut(stdout)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"7", "-R", "o/r", "--once", "--until", "ci-all-green"})
	require.NoError(t, root.Execute(), "the truncated green must satisfy --until, not leave the watch waiting")

	var green map[string]interface{}
	for _, ln := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		var n map[string]interface{}
		require.NoError(t, json.Unmarshal([]byte(ln), &n))
		if n["type"] == "ci-all-green" {
			green = n
		}
	}
	require.NotNil(t, green)
	assert.Equal(t, true, green["green_unverified"], "the green says the suite list was truncated")
	assert.Contains(t, green["message"], "unverified")
}
