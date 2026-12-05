package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/internal/eventlog"
	"github.com/elecnix/gh-monitor/internal/eventstream"
	"github.com/elecnix/gh-monitor/internal/hub"
	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/elecnix/gh-monitor/internal/resolver"
	"github.com/elecnix/gh-monitor/internal/testrec"
)

// stubEventAPI is a scripted Event Streams API: the probe succeeds, every
// subscription succeeds, and each stream plays the events it was handed and
// then holds until the watch ends. It is the cmd-level counterpart of
// eventstream's fakeAPI, because the wiring under test is here.
type stubEventAPI struct {
	mu      sync.Mutex
	probes  int
	deliver func(eventstream.Event)
	// onStream is called once the stream is open, with a deliver function
	// that plays an event to the manager, so a test controls the timing.
	onStream func(deliver func(eventstream.Event))
}

func newStubEventAPI() *stubEventAPI { return &stubEventAPI{} }

func (s *stubEventAPI) Probe(context.Context) error {
	s.mu.Lock()
	s.probes++
	s.mu.Unlock()
	return nil
}

func (s *stubEventAPI) Subscribe(context.Context, string, string, int) (eventstream.Subscription, error) {
	return eventstream.Subscription{
		ID:        json.RawMessage("1"),
		EventsURL: "https://api.github.com/event-subscriptions/1/events",
	}, nil
}

func (s *stubEventAPI) Delete(context.Context, string) error { return nil }

func (s *stubEventAPI) Stream(ctx context.Context, _ string, onEvent func(eventstream.Event)) (eventstream.StreamEnd, error) {
	s.mu.Lock()
	hook := s.onStream
	s.mu.Unlock()
	if hook != nil {
		hook(func(ev eventstream.Event) { onEvent(ev) })
	}
	<-ctx.Done()
	return eventstream.StreamEnd{}, nil
}

// TestEventStreamsWiringServesAPRWatchFromTheHub is the daemon-level proof of
// the chain's first link: with Event Streams available, a watched pull
// request gets a stream, an event on it wakes the hub's fetch, and the updates
// that fetch produces carry the event-streams backend. The watch's first poll
// names it too, because that is the path serving the watch.
func TestEventStreamsWiringServesAPRWatchFromTheHub(t *testing.T) {
	api := newStubEventAPI()
	var fetched atomic.Int32
	// The first fetch finds a failing check and every later one a passing
	// suite: only a fetch woken after the event can report ci-all-green, so
	// the update the test waits for is the event's own, not the first poll's.
	var green atomic.Bool
	h := hub.New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		fetched.Add(1)
		conclusion := "SUCCESS"
		if !green.Load() {
			conclusion = "FAILURE"
			green.Store(true)
		}
		return &monitor.PullRequest{State: "OPEN", Commits: monitor.CommitNodes{Nodes: []monitor.Commit{{
			Commit: monitor.CommitDetails{Oid: "aaaaaaa", CheckSuites: monitor.SuiteNodes{Nodes: []monitor.CheckSuite{{
				Status: "COMPLETED", Conclusion: conclusion, App: monitor.AppInfo{Name: "CI"},
			}}}},
		}}}}, nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)

	api.onStream = func(deliver func(eventstream.Event)) {
		api.mu.Lock()
		api.deliver = deliver
		api.mu.Unlock()
	}
	m := newEventStreamsManager(eventstream.ModeAuto, api, h, nil)
	// A disabled account would park every watcher; this one has the preview.
	m.Verdict.Record(eventstream.StatusEnabled, "")
	// The first event after an open is the test's, not the catch-up's.
	m.GraceAfterOpen = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	wireEventStreams(ctx, m, h)

	target := backend.Target{Kind: backend.KindPR, Owner: "o", Repo: "r", Number: 7, Host: "github.com"}
	ch, cancelSub := h.SubscribePR(ctx, target, backend.WatchOptions{})
	t.Cleanup(cancelSub)

	var updates []backend.Update
	var mu sync.Mutex
	go func() {
		for u := range ch {
			mu.Lock()
			updates = append(updates, u)
			mu.Unlock()
		}
	}()
	snapshot := func() []backend.Update {
		mu.Lock()
		defer mu.Unlock()
		return append([]backend.Update(nil), updates...)
	}
	testrec.Eventually(t, "the watch's first poll and its stream", func() bool {
		return len(snapshot()) >= 1 && m.Serving(eventstream.Ref{Host: "github.com", Owner: "o", Repo: "r", Number: 7})
	})
	if got := snapshot()[0].Backend; got != backend.BackendEventStreams {
		t.Fatalf("the first poll must name the path serving the watch; got backend %q", got)
	}

	// An event on the stream wakes one fetch, and its update says so: the
	// green the failing first poll could not report arrives with it.
	before := fetched.Load()
	api.mu.Lock()
	deliver := api.deliver
	api.mu.Unlock()
	deliver(eventstream.Event{Type: "com.github.pull_request.check_suite.status.changed.v1"})
	testrec.Eventually(t, "the event to wake a fetch", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, u := range updates {
			if u.Backend == backend.BackendEventStreams && u.Event.Type != backend.EventFirstPoll {
				return true
			}
		}
		return false
	})
	testrec.Eventually(t, "the event's fetch to complete", func() bool {
		return fetched.Load() > before
	})
}

// TestEventStreamsOffDisablesTheBackend pins the override: GH_MONITOR_EVENT_STREAMS=off
// must not even start a manager, so no probe and no stream is ever made.
func TestEventStreamsOffDisablesTheBackend(t *testing.T) {
	t.Setenv(eventstream.EnvMode, "off")
	h := hub.New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return &monitor.PullRequest{}, nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)
	root := newRootCommand()
	root.SetErr(io.Discard)
	if m := startEventStreams(context.Background(), root, h, nil); m != nil {
		t.Fatal("GH_MONITOR_EVENT_STREAMS=off must disable the event streams backend")
	}
}

// TestEventStreamsSwitchIsRecordedInTheEventLog pins the record behind the
// one line a watch prints: a daemon started detached has /dev/null for its
// stderr, so without this record the move from event streams to a lower
// backend exists nowhere a reader can find it.
func TestEventStreamsSwitchIsRecordedInTheEventLog(t *testing.T) {
	logDir := t.TempDir()
	w, err := eventlog.New(logDir, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })

	h := hub.New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return &monitor.PullRequest{State: "OPEN"}, nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)

	api := &refusingEventAPI{}
	m := newEventStreamsManager(eventstream.ModeAuto, api, h, w)
	m.Verdict.Record(eventstream.StatusEnabled, "")
	m.Log = func(string) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	wireEventStreams(ctx, m, h)

	target := backend.Target{Kind: backend.KindPR, Owner: "o", Repo: "r", Number: 7, Host: "github.com"}
	_, cancelSub := h.SubscribePR(ctx, target, backend.WatchOptions{})
	t.Cleanup(cancelSub)

	// The record is written synchronously behind the switch line, so once the
	// line exists the file does too; the wait covers the write's visibility.
	var rec logRecord
	testrec.Eventually(t, "the backend switch to be recorded", func() bool {
		for _, r := range recordsOfKind(readLogRecords(t, logDir), eventlog.KindBackendSwitch) {
			if r["from"] == "event-streams" && r["to"] == "polling" {
				rec = r
				return true
			}
		}
		return false
	})
	if rec["target"].(map[string]any)["owner"] != "o" || rec["target"].(map[string]any)["number"] != float64(7) {
		t.Fatalf("the switch record must name the pull request it moved; got %v", rec["target"])
	}
	if reason, _ := rec["reason"].(string); reason == "" {
		t.Fatal("the switch record must say why the watch moved")
	}
}

// refusingEventAPI has the preview enabled but refuses every subscription, so
// the manager falls back to polling at once.
type refusingEventAPI struct{}

func (r *refusingEventAPI) Probe(context.Context) error { return nil }

func (r *refusingEventAPI) Subscribe(context.Context, string, string, int) (eventstream.Subscription, error) {
	return eventstream.Subscription{}, errors.New("subscription refused")
}

func (r *refusingEventAPI) Delete(context.Context, string) error { return nil }

func (r *refusingEventAPI) Stream(context.Context, string, func(eventstream.Event)) (eventstream.StreamEnd, error) {
	return eventstream.StreamEnd{}, nil
}

// TestBackendNamerNamesOnlyPullRequests pins the namer's kind gate: a watch on
// an issue or a run can share a number with a pull request, and without the
// gate the namer would stamp it `event-streams` though no stream carries it.
func TestBackendNamerNamesOnlyPullRequests(t *testing.T) {
	h := hub.New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return &monitor.PullRequest{State: "OPEN"}, nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)
	m := newEventStreamsManager(eventstream.ModeAuto, newStubEventAPI(), h, nil)
	m.Verdict.Record(eventstream.StatusEnabled, "")
	name := eventStreamsBackendNamer(m, h)

	pr := backend.Target{Kind: backend.KindPR, Owner: "o", Repo: "r", Number: 7, Host: "github.com"}
	if got := name(pr); got != backend.BackendEventStreams {
		t.Fatalf("a pull request must name event streams; got %q", got)
	}
	for _, kind := range []backend.Kind{backend.KindIssue, backend.KindRun, backend.KindRef, backend.KindCommit, backend.KindRepo} {
		tgt := pr
		tgt.Kind = kind
		if got := name(tgt); got != backend.BackendPolling {
			t.Fatalf("a %s target must not name event streams; got %q", kind, got)
		}
	}
}
