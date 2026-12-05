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

	"github.com/elecnix/gh-monitor/internal/testrec"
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
	requests  testrec.Recorder[string]
	probeCode int
	// streamFrames is written for one stream request, then the connection
	// closes (as GitHub does when a stream ends).
	streamFrames []string
	// streamHold, when non-nil, blocks the stream response until closed, so
	// a test controls when the stream ends.
	streamHold chan struct{}
	// streamCode, when non-2xx, answers the stream request with that status.
	streamCode int
	// heartbeat, when non-zero, sends a comment line that often until the
	// stream is cancelled, and sends no event at all.
	heartbeat time.Duration
}

func newSSEServer(t *testing.T) *sseServer {
	t.Helper()
	s := &sseServer{probeCode: http.StatusOK}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests.Add(r.Method + " " + r.URL.Path)
		hold, code, frames := s.streamHold, s.streamCode, s.streamFrames
		heartbeat, probeCode := s.heartbeat, s.probeCode
		s.mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/event-subscriptions":
			if probeCode != http.StatusOK {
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
			var holdCh <-chan struct{}
			if hold != nil {
				holdCh = hold
			}
			if heartbeat > 0 {
				t := time.NewTicker(heartbeat)
				defer t.Stop()
				for {
					select {
					case <-r.Context().Done():
						return
					case <-holdCh:
						return
					case <-t.C:
						_, _ = io.WriteString(w, ": heartbeat\n\n")
						fl.Flush()
					}
				}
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

func (s *sseServer) seen() []string { return s.requests.All() }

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

// TestClientRefreshesTheTokenOnceOn401 pins the documented answer to an
// expired credential: refresh, retry once. A second 401 is the answer.
func TestClientRefreshesTheTokenOnceOn401(t *testing.T) {
	var mu sync.Mutex
	var bearers []string
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		bearers = append(bearers, r.Header.Get("Authorization"))
		if r.Method != http.MethodPost {
			_, _ = io.WriteString(w, `{"subscriptions":[]}`)
			return
		}
		posts++
		if posts == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":7,"events_url":"`+srvURL(r)+`/event-subscriptions/7/events"}`)
	}))
	t.Cleanup(srv.Close)

	c := &Client{
		BaseURL: srv.URL,
		Token: func(_ context.Context, fresh bool) (string, error) {
			if fresh {
				return "tok-fresh", nil
			}
			return "tok-stale", nil
		},
	}
	_, err := c.Subscribe(context.Background(), "o", "r", 7)
	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bearers, 2, "a 401 must be retried once, with a fresh token")
	assert.Equal(t, "Bearer tok-stale", bearers[0])
	assert.Equal(t, "Bearer tok-fresh", bearers[1])
}

// srvURL recovers the server's own URL from a request, since the handler is
// built before the server exists.
func srvURL(r *http.Request) string {
	return "http://" + r.Host
}

func TestClientGivesUpOnASecond401(t *testing.T) {
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
	}))
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, Token: func(context.Context, bool) (string, error) { return "tok", nil }}
	_, err := c.Subscribe(context.Background(), "o", "r", 7)
	require.Error(t, err)
	assert.Equal(t, 2, posts, "one retry with a refreshed token, and no more")
}

// TestStreamRefreshesTheTokenOnceOn401 pins the refresh on the stream's own
// handshake: a token can expire while the daemon idles between reconnects.
func TestStreamRefreshesTheTokenOnceOn401(t *testing.T) {
	var mu sync.Mutex
	var bearers []string
	streams := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		bearers = append(bearers, r.Header.Get("Authorization"))
		streams++
		first := streams == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: github.stream.end\ndata: {\"outcome\":\"subscription_ended\"}\n\n")
	}))
	t.Cleanup(srv.Close)
	c := &Client{
		BaseURL: srv.URL,
		Token: func(_ context.Context, fresh bool) (string, error) {
			if fresh {
				return "tok-fresh", nil
			}
			return "tok-stale", nil
		},
	}
	end, err := c.Stream(context.Background(), srv.URL+"/event-subscriptions/7/events", func(Event) {})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSubscriptionEnded, end.Outcome)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bearers, 2)
	assert.Equal(t, "Bearer tok-fresh", bearers[1])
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

// TestStreamSurvivesAHeartbeatOnlyQuietStretch pins the watchdog's clock: a
// stream that says nothing but heartbeats for longer than the idle timeout is
// alive, and must not be declared dead. GitHub sends a comment at least every
// fifteen seconds precisely so a client can tell a quiet stream from a broken
// one; resetting the watchdog only on events would reconnect every quiet pull
// request once a minute.
func TestStreamSurvivesAHeartbeatOnlyQuietStretch(t *testing.T) {
	s := newSSEServer(t)
	s.streamHold = make(chan struct{})
	s.heartbeat = 20 * time.Millisecond
	t.Cleanup(func() { close(s.streamHold) })
	c := testClient(t, s)
	c.IdleTimeout = 200 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var end StreamEnd
	var err error
	go func() {
		defer close(done)
		end, err = c.Stream(ctx, s.URL+"/event-subscriptions/42/events", func(Event) {})
	}()
	// Four idle timeouts' worth of heartbeats only.
	time.Sleep(800 * time.Millisecond)
	select {
	case <-done:
		t.Fatalf("a heartbeating stream was declared dead after %v: end=%+v err=%v", 800*time.Millisecond, end, err)
	default:
	}
	cancel()
	<-done
	require.NoError(t, err)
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
// instead, which is how a test drives the subscribe failure branches. An
// empty script repeats its last entry, so a test can model a stream that
// always ends the same way.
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
	if len(f.streams) > 1 {
		f.streams = f.streams[1:]
	}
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

func newTestManager(api API) (*Manager, *testrec.Recorder[string]) {
	m := NewManager()
	m.Client = api
	m.RetryMin = time.Millisecond
	m.RetryMax = 5 * time.Millisecond
	m.GraceAfterOpen = 50 * time.Millisecond
	logs := &testrec.Recorder[string]{}
	m.Log = logs.Add
	return m, logs
}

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
	testrec.Eventually(t, "the catch-up fetch and both events must wake the hub", func() bool {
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

	testrec.Eventually(t, "a dropped stream must log one line naming the backend that now serves the watch", func() bool {
		for _, l := range logs.All() {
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
	for _, l := range logs.All() {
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

	testrec.Eventually(t, "the 403 must reach the verdict", func() bool {
		s, _, _, _ := m.Verdict.Peek()
		return s == StatusDisabled
	})
	assert.False(t, m.PrefersHub(Ref{Owner: "o", Repo: "r", Number: 7}), "a disabled account must not route watches to the hub")
	testrec.Eventually(t, "the fallback must be logged", func() bool {
		for _, l := range logs.All() {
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
	testrec.Eventually(t, "the cooldown must expire on its own", func() bool { return m.PrefersHub(Ref{Owner: "o", Repo: "r", Number: 7}) })
}

func TestManagerUnwatchDeletesTheSubscription(t *testing.T) {
	hold := make(chan struct{})
	api := &fakeAPI{streams: []fakeStream{{hold: hold, end: StreamEnd{Outcome: OutcomeDropped}}}}
	m, _ := newTestManager(api)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Watch(ctx, Ref{Owner: "o", Repo: "r", Number: 7})
	testrec.Eventually(t, "the stream must open", func() bool { return m.Serving(Ref{Owner: "o", Repo: "r", Number: 7}) })

	m.Unwatch(Ref{Owner: "o", Repo: "r", Number: 7})
	close(hold)
	testrec.Eventually(t, "the subscription must be deleted after the stream closes", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return len(api.deleted) == 1 && api.deleted[0] == "1"
	})
	testrec.Eventually(t, "the watcher must leave the table", func() bool { return m.WatchCount() == 0 })
}

// TestManagerDoesNotSpinOnAStreamThatEndsInstantly pins the resubscribe rule:
// a stream that ends with subscription_ended is the documented lifecycle and
// is reopened at once, but one that ends before it ever opened counts as a
// failure and backs off. Without that, a pull request whose access is gone
// subscribes, ends, and subscribes again in a hot loop, spending the account's
// subscription calls for nothing.
func TestManagerDoesNotSpinOnAStreamThatEndsInstantly(t *testing.T) {
	api := &fakeAPI{streams: []fakeStream{{end: StreamEnd{Outcome: OutcomeSubscriptionEnded}}}}
	m, _ := newTestManager(api)
	m.Cooldown = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Watch(ctx, Ref{Owner: "o", Repo: "r", Number: 7})
	t.Cleanup(func() { m.Unwatch(Ref{Owner: "o", Repo: "r", Number: 7}) })

	// Wait for the verdict to resolve and the quick failures to cool the
	// pull request down: a cooldown is only meaningful once the account is
	// known to be enabled, since an unresolved verdict already reads as "no".
	testrec.Eventually(t, "the pull request to be cooled down", func() bool {
		status, _, _, _ := m.Verdict.Peek()
		return status == StatusEnabled && !m.PrefersHub(Ref{Owner: "o", Repo: "r", Number: 7})
	})
	api.mu.Lock()
	subs := api.subs
	api.mu.Unlock()
	// Three failures put it on cooldown; the retries in between are bounded
	// by the backoff, not by the number of loops a CPU can run.
	if subs > 50 {
		t.Fatalf("a stream that ends instantly was resubscribed %d times; the retries must back off", subs)
	}
}

// TestManagerStopsOnASubscribeErrorItCannotFix pins the stop classification: a
// request GitHub documents as invalid (a 422 on the resource URL or event
// types) is a bug in this package, not a property of the pull request, and
// retrying it forever only burns subscription calls. The watcher ends, the
// pull request is cooled down so the router serves it elsewhere, and nothing
// retries.
func TestManagerStopsOnASubscribeErrorItCannotFix(t *testing.T) {
	api := &fakeAPI{subErrs: []error{&statusError{Status: 422, Message: "Validation Failed"}}}
	// The fake repeats its last subscribe error, so a watcher that kept
	// retrying would keep failing here.
	m, _ := newTestManager(api)
	m.Cooldown = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Watch(ctx, Ref{Owner: "o", Repo: "r", Number: 7})
	t.Cleanup(func() { m.Unwatch(Ref{Owner: "o", Repo: "r", Number: 7}) })

	testrec.Eventually(t, "the watcher to stop", func() bool { return m.WatchCount() == 0 })
	testrec.Eventually(t, "the pull request to route away", func() bool {
		status, _, _, _ := m.Verdict.Peek()
		return status == StatusEnabled && !m.PrefersHub(Ref{Owner: "o", Repo: "r", Number: 7})
	})
}

func TestManagerStopsWhenItsContextEnds(t *testing.T) {
	hold := make(chan struct{})
	api := &fakeAPI{streams: []fakeStream{{hold: hold, end: StreamEnd{Outcome: OutcomeDropped}}}}
	m, _ := newTestManager(api)
	ctx, cancel := context.WithCancel(context.Background())
	m.Watch(ctx, Ref{Owner: "o", Repo: "r", Number: 7})
	testrec.Eventually(t, "the stream must open", func() bool { return m.Serving(Ref{Owner: "o", Repo: "r", Number: 7}) })
	cancel()
	testrec.Eventually(t, "the watcher must stop with its context; no deletion is owed", func() bool { return m.WatchCount() == 0 })
	api.mu.Lock()
	defer api.mu.Unlock()
	assert.Empty(t, api.deleted, "a shutdown must leave the subscription for the successor daemon to reuse")
}

// TestManagerLogsAServedDropImmediately pins the other half of the line
// policy: a stream that served and then dropped is a real move off the path,
// and the reader hears about it at once, not after three retries.
func TestManagerLogsAServedDropImmediately(t *testing.T) {
	hold := make(chan struct{})
	api := &fakeAPI{streams: []fakeStream{{hold: hold, end: StreamEnd{Outcome: OutcomeDropped}}}}
	m, logs := newTestManager(api)
	m.Fallback = func(Ref) string { return "broker" }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Watch(ctx, Ref{Owner: "o", Repo: "r", Number: 7})
	t.Cleanup(func() { m.Unwatch(Ref{Owner: "o", Repo: "r", Number: 7}) })
	testrec.Eventually(t, "the stream to open", func() bool {
		return m.Serving(Ref{Owner: "o", Repo: "r", Number: 7})
	})
	// Past the grace window, the stream counts as having served.
	time.Sleep(80 * time.Millisecond)
	close(hold)
	testrec.Eventually(t, "the served drop to be announced", func() bool {
		for _, l := range logs.All() {
			if strings.Contains(l, "stopped serving o/r#7") {
				return true
			}
		}
		return false
	})
}
