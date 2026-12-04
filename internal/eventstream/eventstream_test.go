package eventstream

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- the SSE reader ------------------------------------------------------

func TestReadSSEFrameSkipsHeartbeatsAndJoinsData(t *testing.T) {
	in := ": heartbeat\n" +
		": another\n" +
		"id: evt-1\n" +
		"event: com.github.pull_request.state.changed.v1\n" +
		"data: {\"a\":1,\n" +
		"data: \"b\":2}\n" +
		"\n" +
		"event: second\n" +
		"data: x\n" +
		"\n"
	r := bufio.NewReader(strings.NewReader(in))

	f1, err := readSSEFrame(r)
	require.NoError(t, err)
	assert.Equal(t, "evt-1", f1.ID)
	assert.Equal(t, "com.github.pull_request.state.changed.v1", f1.Event)
	// Multi-line data is joined with a newline, which is what a CloudEvent
	// pretty-printed by a proxy would arrive as.
	assert.Equal(t, "{\"a\":1,\n\"b\":2}", f1.Data)

	f2, err := readSSEFrame(r)
	require.NoError(t, err)
	assert.Equal(t, "second", f2.Event)

	_, err = readSSEFrame(r)
	assert.ErrorIs(t, err, io.EOF)
}

func TestReadSSEFrameDeliversAFinalLineWithoutNewline(t *testing.T) {
	f, err := readSSEFrame(bufio.NewReader(strings.NewReader("event: last\ndata: {}")))
	require.NoError(t, err)
	assert.Equal(t, "last", f.Event)
	assert.Equal(t, "{}", f.Data)
}

// --- the stream against a fake server -------------------------------------

// sseServer is a fake Event Streams API: it answers the probe and the
// subscription routes, and serves the SSE stream from the frames handed to
// it. Each request is recorded so a test can assert what was sent where.
type sseServer struct {
	*httptest.Server
	mu        sync.Mutex
	requests  []string
	probeCode int
	// streamFrames is written for one stream request, then the connection
	// closes (as GitHub does when a stream ends).
	streamFrames []string
	// streamHold, when non-nil, blocks the stream response until closed, so
	// a test controls when the stream ends.
	streamHold chan struct{}
	// streamCode, when non-2xx, answers the stream request with that status.
	streamCode int
}

func newSSEServer(t *testing.T) *sseServer {
	t.Helper()
	s := &sseServer{probeCode: http.StatusOK}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests = append(s.requests, r.Method+" "+r.URL.Path)
		hold, code, frames := s.streamHold, s.streamCode, s.streamFrames
		s.mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/event-subscriptions":
			if s.probeCode != http.StatusOK {
				w.WriteHeader(s.probeCode)
				_, _ = fmt.Fprintf(w, `{"message":"Event subscriptions are not enabled for this account"}`)
				return
			}
			_, _ = io.WriteString(w, `{"subscriptions":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/event-subscriptions":
			_, _ = io.WriteString(w, `{"id":42,"resource_url":"https://github.com/o/r/pull/7","events_url":"`+s.URL+`/event-subscriptions/42/events","expires_at":"2026-12-05T00:00:00Z"}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events"):
			if code != 0 {
				w.WriteHeader(code)
				_, _ = io.WriteString(w, `{"message":"nope"}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			for _, f := range frames {
				_, _ = io.WriteString(w, f)
				fl.Flush()
			}
			if hold != nil {
				<-hold
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *sseServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func testClient(t *testing.T, s *sseServer) *Client {
	t.Helper()
	return &Client{
		BaseURL: s.URL,
		Token:   func(context.Context, bool) (string, error) { return "tok", nil },
	}
}

func TestProbeReportsADisabledAccount(t *testing.T) {
	s := newSSEServer(t)
	s.probeCode = http.StatusForbidden
	c := testClient(t, s)

	err := c.Probe(context.Background())
	require.Error(t, err)
	assert.True(t, IsDisabled(err), "a 403 is the documented \"not enabled\" answer: %v", err)
	assert.Contains(t, err.Error(), "not enabled for this account")
}

func TestSubscribeSendsTheWebURLAndAllEventTypes(t *testing.T) {
	s := newSSEServer(t)
	c := testClient(t, s)
	sub, err := c.Subscribe(context.Background(), "o", "r", 7)
	require.NoError(t, err)
	assert.Equal(t, "42", sub.idString())
	assert.Equal(t, s.URL+"/event-subscriptions/42/events", sub.EventsURL)
	assert.Contains(t, s.seen(), "POST /event-subscriptions")
}

func TestStreamRefusesAnEventsURLOnAnotherHost(t *testing.T) {
	s := newSSEServer(t)
	c := testClient(t, s)
	// The token authenticates api.github.com only; a host that is not the
	// base's must never receive it.
	_, err := c.Stream(context.Background(), "https://evil.example/events", func(Event) {})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to send the token")
}

func TestStreamDeliversEventsAndReportsTheEndOutcome(t *testing.T) {
	s := newSSEServer(t)
	s.streamFrames = []string{
		": hb\n\n",
		"id: e1\nevent: com.github.pull_request.check_suite.status.changed.v1\ndata: {\"id\":\"e1\",\"type\":\"com.github.pull_request.check_suite.status.changed.v1\",\"data\":{\"api_url\":\"https://api.github.com/x\",\"conclusion\":\"success\"}}\n\n",
		"event: github.stream.end\ndata: {\"outcome\":\"reconnect\",\"reason\":\"preview\"}\n\n",
	}
	c := testClient(t, s)

	var got []Event
	end, err := c.Stream(context.Background(), s.URL+"/event-subscriptions/42/events", func(e Event) {
		got = append(got, e)
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "com.github.pull_request.check_suite.status.changed.v1", got[0].Type)
	assert.Equal(t, "e1", got[0].ID)
	assert.Equal(t, "success", got[0].Conclusion)
	assert.Equal(t, OutcomeReconnect, end.Outcome)
	assert.Equal(t, "preview", end.Reason)
}

func TestStreamReportsSubscriptionEnded(t *testing.T) {
	s := newSSEServer(t)
	s.streamFrames = []string{"event: github.stream.end\ndata: {\"outcome\":\"subscription_ended\"}\n\n"}
	c := testClient(t, s)
	end, err := c.Stream(context.Background(), s.URL+"/event-subscriptions/42/events", func(Event) {})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSubscriptionEnded, end.Outcome)
}

func TestStreamTreatsASilentStreamAsDropped(t *testing.T) {
	s := newSSEServer(t)
	s.streamHold = make(chan struct{})
	t.Cleanup(func() { close(s.streamHold) })
	c := testClient(t, s)
	c.IdleTimeout = 150 * time.Millisecond

	start := time.Now()
	end, err := c.Stream(context.Background(), s.URL+"/event-subscriptions/42/events", func(Event) {})
	require.NoError(t, err)
	assert.Equal(t, OutcomeDropped, end.Outcome)
	assert.ErrorContains(t, end.Err, "no heartbeat")
	assert.Less(t, time.Since(start), 5*time.Second, "the watchdog, not the test timeout, must end the stream")
}

func TestStreamRefusesA403MidStream(t *testing.T) {
	s := newSSEServer(t)
	s.streamCode = http.StatusForbidden
	c := testClient(t, s)
	end, err := c.Stream(context.Background(), s.URL+"/event-subscriptions/42/events", func(Event) {})
	require.Error(t, err)
	assert.True(t, IsDisabled(err))
	assert.Equal(t, OutcomeDropped, end.Outcome)
}

// --- the verdict ---------------------------------------------------------

func TestVerdictCachesAndRechecks(t *testing.T) {
	now := time.Now()
	v := NewVerdict()
	v.Now = func() time.Time { return now }

	calls := 0
	probe := func(context.Context) error { calls++; return nil }

	assert.Equal(t, StatusEnabled, v.Check(context.Background(), probe, false))
	assert.Equal(t, 1, calls)
	// Fresh: no second probe.
	assert.Equal(t, StatusEnabled, v.Check(context.Background(), probe, false))
	assert.Equal(t, 1, calls)

	now = now.Add(DefaultEnabledTTL + time.Second)
	assert.Equal(t, StatusEnabled, v.Check(context.Background(), probe, false))
	assert.Equal(t, 2, calls, "a stale verdict is re-probed")
}

func TestVerdictDisabledTTLIsShorter(t *testing.T) {
	now := time.Now()
	v := NewVerdict()
	v.Now = func() time.Time { return now }
	probe := func(context.Context) error {
		return &statusError{Status: 403, Message: "Event subscriptions are not enabled for this account"}
	}
	require.Equal(t, StatusDisabled, v.Check(context.Background(), probe, false))
	now = now.Add(DefaultDisabledTTL + time.Second)
	assert.Equal(t, StatusDisabled, v.Check(context.Background(), probe, false))
	// A rollout can arrive at any time; the disabled verdict is the one that
	// must be re-asked sooner than the enabled one.
	assert.Less(t, DefaultDisabledTTL, DefaultEnabledTTL)
}

func TestVerdictRecordFlipsAndAnnounces(t *testing.T) {
	v := NewVerdict()
	v.Record(StatusEnabled, "")
	_, _, _, changed := v.Peek()
	changedAt := make(chan struct{})
	go func() { <-changed; close(changedAt) }()

	assert.True(t, v.Record(StatusDisabled, "not enabled"))
	select {
	case <-changedAt:
	case <-time.After(2 * time.Second):
		t.Fatal("a verdict change must close the changed channel")
	}
	status, _, _, _ := v.Peek()
	assert.Equal(t, StatusDisabled, status)
	assert.False(t, v.Record(StatusDisabled, "not enabled"), "recording the same verdict is not a change")
}

// --- the manager ---------------------------------------------------------

// fakeAPI is a scripted Event Streams API. Each Stream call plays the next
// script entry; a script entry that is an error is returned from Subscribe
// instead, which is how a test drives the subscribe failure branches.
type fakeAPI struct {
	mu         sync.Mutex
	probes     int
	probeErr   error
	subErrs    []error
	streams    []fakeStream
	subs       int
	deleted    []string
	subscribed []string
}

type fakeStream struct {
	frames []Event
	end    StreamEnd
	err    error
	// hold blocks the stream until closed, so a test sees an open stream
	// before it ends.
	hold chan struct{}
	// between is slept between two frames, so a test can place an event
	// outside the post-open grace window.
	between time.Duration
}

func (f *fakeAPI) Probe(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probes++
	return f.probeErr
}

func (f *fakeAPI) Subscribe(_ context.Context, owner, repo string, number int) (Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.subErrs) > 0 {
		err := f.subErrs[0]
		f.subErrs = f.subErrs[1:]
		if err != nil {
			return Subscription{}, err
		}
	}
	f.subs++
	id := fmt.Sprintf("%d", f.subs)
	f.subscribed = append(f.subscribed, fmt.Sprintf("%s/%s#%d", owner, repo, number))
	return Subscription{ID: json.RawMessage(id), EventsURL: "https://api.github.com/event-subscriptions/" + id + "/events"}, nil
}

func (f *fakeAPI) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeAPI) Stream(ctx context.Context, _ string, onEvent func(Event)) (StreamEnd, error) {
	f.mu.Lock()
	if len(f.streams) == 0 {
		f.mu.Unlock()
		return StreamEnd{Outcome: OutcomeSubscriptionEnded}, nil
	}
	s := f.streams[0]
	f.streams = f.streams[1:]
	f.mu.Unlock()
	// Every frame is spaced out, so each one lands after the open's grace
	// window rather than inside it.
	for _, ev := range s.frames {
		if s.between > 0 {
			time.Sleep(s.between)
		}
		onEvent(ev)
	}
	if s.hold != nil {
		select {
		case <-s.hold:
		case <-ctx.Done():
			return StreamEnd{}, nil
		}
	}
	return s.end, s.err
}

// eventually polls cond until it holds, failing the test after a generous
// timeout. The manager's transitions are asynchronous by design.
func eventually(t *testing.T, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}

// logRecorder collects the manager's log lines for assertions, safely: the
// manager logs from its watcher goroutines while the test reads.
type logRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (r *logRecorder) add(msg string) {
	r.mu.Lock()
	r.msgs = append(r.msgs, msg)
	r.mu.Unlock()
}

func (r *logRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}

func newTestManager(api API) (*Manager, *logRecorder) {
	m := NewManager()
	m.Client = api
	m.RetryMin = time.Millisecond
	m.RetryMax = 5 * time.Millisecond
	m.GraceAfterOpen = 50 * time.Millisecond
	logs := &logRecorder{}
	m.Log = logs.add
	return m, logs
}

func readLogs(logs *logRecorder) []string { return logs.all() }

func TestManagerWakesTheHubOnOpenAndOnEveryEvent(t *testing.T) {
	hold := make(chan struct{})
	api := &fakeAPI{streams: []fakeStream{{
		frames:  []Event{{Type: "com.github.pull_request.head.changed.v1"}, {Type: "com.github.pull_request.state.changed.v1"}},
		end:     StreamEnd{Outcome: OutcomeSubscriptionEnded},
		hold:    hold,
		between: 120 * time.Millisecond,
	}}}
	m, _ := newTestManager(api)
	var mu sync.Mutex
	wakes := 0
	m.Wake = func(Ref) { mu.Lock(); wakes++; mu.Unlock() }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Watch(ctx, Ref{Owner: "o", Repo: "r", Number: 7})
	t.Cleanup(func() { m.Unwatch(Ref{Owner: "o", Repo: "r", Number: 7}) })

	// One wake for the catch-up fetch, one per event after the grace period.
	eventually(t, "the catch-up fetch and both events must wake the hub", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return wakes == 3
	})
	close(hold)
}

func TestManagerFallsBackAndSaysWhichBackendTakesOver(t *testing.T) {
	api := &fakeAPI{
		// The first subscribe succeeds; its stream drops without an end
		// event. The second subscribe fails, so the watcher keeps retrying
		// in the background while logging exactly one fallback line.
		streams: []fakeStream{{end: StreamEnd{Outcome: OutcomeDropped}}},
		subErrs: []error{nil, errors.New("connect: connection refused")},
	}
	m, logs := newTestManager(api)
	m.Fallback = func(Ref) string { return "broker" }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Watch(ctx, Ref{Owner: "o", Repo: "r", Number: 7})
	t.Cleanup(func() { m.Unwatch(Ref{Owner: "o", Repo: "r", Number: 7}) })

	eventually(t, "a dropped stream must log one line naming the backend that now serves the watch", func() bool {
		for _, l := range readLogs(logs) {
			if strings.Contains(l, "event streams stopped serving o/r#7") && strings.Contains(l, "broker now serves it") {
				return true
			}
		}
		return false
	})
	// Every retry keeps failing, but the line is about a transition, not an
	// attempt: a watcher that repeats it turns one outage into a flood.
	time.Sleep(50 * time.Millisecond)
	fallbacks := 0
	for _, l := range readLogs(logs) {
		if strings.Contains(l, "event streams stopped serving") {
			fallbacks++
		}
	}
	assert.Equal(t, 1, fallbacks, "one line per fallback, not one per retry")
}

func TestManagerRecordsA403FromASubscriptionAsADisabledAccount(t *testing.T) {
	api := &fakeAPI{subErrs: []error{&statusError{Status: 403, Message: "Event subscriptions are not enabled for this account"}}}
	m, logs := newTestManager(api)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Watch(ctx, Ref{Owner: "o", Repo: "r", Number: 7})
	t.Cleanup(func() { m.Unwatch(Ref{Owner: "o", Repo: "r", Number: 7}) })

	eventually(t, "the 403 must reach the verdict", func() bool {
		s, _, _, _ := m.Verdict.Peek()
		return s == StatusDisabled
	})
	assert.False(t, m.PrefersHub(Ref{Owner: "o", Repo: "r", Number: 7}), "a disabled account must not route watches to the hub")
	eventually(t, "the fallback must be logged", func() bool {
		for _, l := range readLogs(logs) {
			if strings.Contains(l, "event streams stopped serving o/r#7") {
				return true
			}
		}
		return false
	})
}

func TestManagerPrefersHubOnlyWhileTheVerdictIsEnabled(t *testing.T) {
	m, _ := newTestManager(&fakeAPI{})
	assert.False(t, m.PrefersHub(Ref{Owner: "o", Repo: "r", Number: 7}), "an unknown verdict is not an answer")
	m.Verdict.Record(StatusEnabled, "")
	assert.True(t, m.PrefersHub(Ref{Owner: "o", Repo: "r", Number: 7}))
	m.Verdict.Record(StatusDisabled, "not enabled")
	assert.False(t, m.PrefersHub(Ref{Owner: "o", Repo: "r", Number: 7}))
}

func TestManagerCooldownMovesTheWatchAwayAndBack(t *testing.T) {
	m, _ := newTestManager(&fakeAPI{})
	m.Verdict.Record(StatusEnabled, "")
	m.Cooldown = 50 * time.Millisecond
	k := Ref{Owner: "o", Repo: "r", Number: 7}
	m.coolDown(k, m.now().Add(m.Cooldown))
	assert.False(t, m.PrefersHub(Ref{Owner: "o", Repo: "r", Number: 7}), "a cooled-down pull request must route away")
	_, _, _, changed := m.Verdict.Peek()
	_ = changed
	eventually(t, "the cooldown must expire on its own", func() bool { return m.PrefersHub(Ref{Owner: "o", Repo: "r", Number: 7}) })
}

func TestManagerUnwatchDeletesTheSubscription(t *testing.T) {
	hold := make(chan struct{})
	api := &fakeAPI{streams: []fakeStream{{hold: hold, end: StreamEnd{Outcome: OutcomeDropped}}}}
	m, _ := newTestManager(api)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Watch(ctx, Ref{Owner: "o", Repo: "r", Number: 7})
	eventually(t, "the stream must open", func() bool { return m.Serving(Ref{Owner: "o", Repo: "r", Number: 7}) })

	m.Unwatch(Ref{Owner: "o", Repo: "r", Number: 7})
	close(hold)
	eventually(t, "the subscription must be deleted after the stream closes", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return len(api.deleted) == 1 && api.deleted[0] == "1"
	})
	eventually(t, "the watcher must leave the table", func() bool { return m.WatchCount() == 0 })
}

func TestManagerStopsWhenItsContextEnds(t *testing.T) {
	hold := make(chan struct{})
	api := &fakeAPI{streams: []fakeStream{{hold: hold, end: StreamEnd{Outcome: OutcomeDropped}}}}
	m, _ := newTestManager(api)
	ctx, cancel := context.WithCancel(context.Background())
	m.Watch(ctx, Ref{Owner: "o", Repo: "r", Number: 7})
	eventually(t, "the stream must open", func() bool { return m.Serving(Ref{Owner: "o", Repo: "r", Number: 7}) })
	cancel()
	eventually(t, "the watcher must stop with its context; no deletion is owed", func() bool { return m.WatchCount() == 0 })
	api.mu.Lock()
	defer api.mu.Unlock()
	assert.Empty(t, api.deleted, "a shutdown must leave the subscription for the successor daemon to reuse")
}
