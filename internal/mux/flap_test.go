package mux

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/backend/remote"
	"github.com/elecnix/gh-monitor/internal/mux/muxtest"
)

// scriptedSub is a sub-daemon whose watch streams the test writes to.
type scriptedSub struct {
	mu      sync.Mutex
	streams []chan backend.Update
	die     bool // every watch ends right after it starts
}

func (s *scriptedSub) Watch(ctx context.Context, _ backend.Target, _ backend.WatchOptions) (<-chan backend.Update, error) {
	in := make(chan backend.Update, 256)
	out := make(chan backend.Update)
	s.mu.Lock()
	s.streams = append(s.streams, in)
	die := s.die
	s.mu.Unlock()
	go func() {
		defer close(out)
		if die {
			return
		}
		for {
			select {
			case u, ok := <-in:
				if !ok {
					return
				}
				select {
				case out <- u:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

func (s *scriptedSub) watches() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.streams)
}

// send writes an update to the newest stream.
func (s *scriptedSub) send(ev backend.Event) {
	s.mu.Lock()
	ch := s.streams[len(s.streams)-1]
	s.mu.Unlock()
	ch <- backend.Update{Target: covTarget, Event: ev, At: time.Now()}
}

// end closes the newest stream, as a sub-daemon that stops does.
func (s *scriptedSub) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.streams[len(s.streams)-1])
}

func brokerDrop() backend.Event {
	return backend.Event{Type: backend.EventDegraded, DegradedSurface: "broker",
		DegradedMessage: "broker connection lost: connection lost: websocket: close 1005 (no status)"}
}

func brokerBack() backend.Event {
	return backend.Event{Type: backend.EventDegraded, Notice: "✅ broker connection restored"}
}

// headHub is a hub that knows the target's head commit and reports a push
// once, to a read whose baseline predates it.
type headHub struct {
	mu    sync.Mutex
	head  string
	reads int
}

func (h *headHub) push(head string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.head = head
}

func (h *headHub) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reads
}

func (h *headHub) Watch(_ context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reads++
	ch := make(chan backend.Update, 1)
	now := fmt.Sprintf(`{"note":%q}`, h.head)
	switch opts.Baseline {
	case "":
		ch <- backend.Update{Target: t, Event: backend.Event{Type: backend.EventFirstPoll}, Status: testStatus{Note: h.head}, At: time.Now()}
	case now:
	default:
		ch <- backend.Update{Target: t, Event: backend.Event{Type: backend.EventNewCommit}, Status: testStatus{Note: h.head}, At: time.Now()}
	}
	close(ch)
	return ch, nil
}

func comment() backend.Event { return backend.Event{Type: backend.EventNewGeneralComments} }

const (
	testOutage = 150 * time.Millisecond
	testSteady = 250 * time.Millisecond
	// testCatchUp is the least time between two catch-up reads.
	testCatchUp = 60 * time.Millisecond
)

// flapSub is a sub-daemon that counts the watches it was given.
type flapSub interface {
	backend.Source
	watches() int
}

// flapWatch starts a watch on a scripted sub-daemon and returns what the
// watcher saw. feed is nil for a sub-daemon without the coverage capability.
func flapWatch(t *testing.T, sub flapSub, feed *muxtest.CoverageFeed) func() []backend.Update {
	t.Helper()
	return flapWatchOn(t, sub, feed, &scriptHub{})
}

func flapWatchOn(t *testing.T, sub flapSub, feed *muxtest.CoverageFeed, hub backend.Source) func() []backend.Update {
	t.Helper()
	// A catch-up read ends the stream, and what the stream still held is the
	// read's to report. scriptHub knows nothing of the scripted events, so the
	// tests on it leave catch-up reads out, and headHub tests those.
	every := time.Hour
	if _, ok := hub.(*scriptHub); !ok {
		every = testCatchUp
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	kinds := []backend.Kind{backend.KindPR}
	var reg *Registry
	if feed == nil {
		reg = probedRegistry(t, ctx, shortSock(t, "flap.sock"), kinds, sub)
	} else {
		cmap := NewCoverageMap(time.Hour, testOutage)
		cmap.Apply("fakebroker", remote.CoverageEntry{Repo: "o/r", Covered: true, LastEvent: time.Now()})
		feed.Send(remote.CoverageEntry{Repo: "o/r", Covered: true, LastEvent: time.Now()})
		sock := shortSock(t, "flapcov.sock")
		muxtest.StartFakeCoverageBackend(t, ctx, sock, kinds, sub, feed)
		reg = NewRegistry(testWriter{t})
		reg.SetCoverage(cmap)
		tr, err := remote.ParseEndpoint("unix:" + sock)
		if err != nil {
			t.Fatal(err)
		}
		reg.Track("broker", tr)
		reg.Probe(ctx)
		eventually(t, "the first coverage set", func() bool { return cmap.Epoch("fakebroker") > 0 })
	}
	rs := RoutingSource{Reg: reg, Fallback: hub, OutageAfter: testOutage, SteadyAfter: testSteady, CatchUpEvery: every}
	ch, err := rs.Watch(ctx, covTarget, backend.WatchOptions{ResumeID: "w1"})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []backend.Update
	go func() {
		for u := range ch {
			mu.Lock()
			seen = append(seen, u)
			mu.Unlock()
		}
	}()
	eventually(t, "served by the sub-daemon", func() bool { return sub.watches() >= 1 })
	return func() []backend.Update {
		mu.Lock()
		defer mu.Unlock()
		return append([]backend.Update(nil), seen...)
	}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) { return len(p), nil }

func notices(us []backend.Update) []string {
	var out []string
	for _, u := range us {
		if u.Event.Type == backend.EventDegraded {
			out = append(out, u.Event.Notice+u.Event.DegradedMessage)
		}
	}
	return out
}

func wantNotices(t *testing.T, seen func() []backend.Update, n int, why string) []string {
	t.Helper()
	got := notices(seen())
	if len(got) != n {
		t.Fatalf("%s: want %d notices, got %d: %q", why, n, len(got), got)
	}
	return got
}

// TestSubdaemonDropsThatHealWakeNobody: a sub-daemon that reports each drop
// and each reconnect produces no notice, and the pull request's own events
// in between all arrive.
func TestSubdaemonDropsThatHealWakeNobody(t *testing.T) {
	for _, coverage := range []bool{false, true} {
		t.Run(fmt.Sprintf("coverage=%v", coverage), func(t *testing.T) {
			sub := &scriptedSub{}
			var feed *muxtest.CoverageFeed
			if coverage {
				feed = muxtest.NewCoverageFeed()
			}
			seen := flapWatch(t, sub, feed)
			for i := 0; i < 18; i++ {
				sub.send(brokerDrop())
				sub.send(comment())
				sub.send(brokerBack())
			}
			eventually(t, "every comment arrives", func() bool {
				return countType(seen(), backend.EventNewGeneralComments) == 18
			})
			time.Sleep(2 * testOutage)
			wantNotices(t, seen, 0, "drops that healed")
		})
	}
}

// TestSubdaemonOutageIsOneNoticeThenOneRecovery: a drop nothing closes is
// announced once however often the sub-daemon repeats it, flapping after it
// is the same episode, and the recovery waits for the connection to hold.
func TestSubdaemonOutageIsOneNoticeThenOneRecovery(t *testing.T) {
	sub := &scriptedSub{}
	seen := flapWatch(t, sub, nil)

	sub.send(brokerDrop())
	eventually(t, "the outage is announced", func() bool { return len(notices(seen())) == 1 })
	if got := notices(seen())[0]; !strings.Contains(got, "close 1005") {
		t.Fatalf("the notice must keep the cause; got %q", got)
	}
	for i := 0; i < 10; i++ {
		sub.send(brokerBack())
		sub.send(comment())
		sub.send(brokerDrop())
	}
	eventually(t, "events arrive during the flapping", func() bool {
		return countType(seen(), backend.EventNewGeneralComments) == 10
	})
	time.Sleep(testOutage + testSteady)
	wantNotices(t, seen, 1, "still the same episode")

	sub.send(brokerBack())
	eventually(t, "the recovery is announced", func() bool { return len(notices(seen())) == 2 })
	time.Sleep(testSteady)
	if got := wantNotices(t, seen, 2, "one recovery")[1]; !strings.Contains(got, "✅") {
		t.Fatalf("want a recovery, got %q", got)
	}
}

// TestSubdaemonGraphQLFailurePassesAtOnce: only the sub-daemon's own
// connection is debounced. A read that failed is a blind window now.
func TestSubdaemonGraphQLFailurePassesAtOnce(t *testing.T) {
	sub := &scriptedSub{}
	seen := flapWatch(t, sub, nil)
	sub.send(backend.Event{Type: backend.EventDegraded, DegradedSurface: "graphql", DegradedMessage: "boom"})
	sub.send(comment())
	eventually(t, "the comment arrives", func() bool { return countType(seen(), backend.EventNewGeneralComments) == 1 })
	// The stream is ordered, so a failure that was held would come after it.
	wantNotices(t, seen, 1, "the failure comes before the comment that followed it")
}

// TestCoverageOutageIsAnnouncedOnceAcrossMoves: a sub-daemon that reports its
// health on the coverage stream loses its watches to the hub after the grace
// period. The watcher is told once, stays quiet while the health flaps, and
// is told once when the sub-daemon has held.
func TestCoverageOutageIsAnnouncedOnceAcrossMoves(t *testing.T) {
	sub := &scriptedSub{}
	feed := muxtest.NewCoverageFeed()
	seen := flapWatch(t, sub, feed)

	// Short drops, reported both ways, tell nobody.
	for i := 0; i < 5; i++ {
		feed.Send(remote.CoverageEntry{Degraded: true})
		sub.send(brokerDrop())
		time.Sleep(testOutage / 5)
		feed.Send(remote.CoverageEntry{Degraded: false})
	}
	time.Sleep(2 * testOutage)
	wantNotices(t, seen, 0, "short drops")

	for i := 0; i < 3; i++ {
		n := sub.watches()
		feed.Send(remote.CoverageEntry{Degraded: true})
		time.Sleep(2 * testOutage)
		wantNotices(t, seen, 1, "one outage however often it repeats")
		feed.Send(remote.CoverageEntry{Degraded: false})
		eventually(t, "back on the sub-daemon", func() bool { return sub.watches() > n })
	}
	eventually(t, "the recovery is announced", func() bool { return len(notices(seen())) == 2 })
	time.Sleep(testSteady)
	if got := wantNotices(t, seen, 2, "one recovery")[1]; !strings.Contains(got, "✅") {
		t.Fatalf("want a recovery, got %q", got)
	}
}

// TestCrashLoopingSubdaemonIsOneNotice: a sub-daemon that takes the watch
// back and drops it again tells the watcher the first time only.
func TestCrashLoopingSubdaemonIsOneNotice(t *testing.T) {
	sub := &scriptedSub{die: true}
	feed := muxtest.NewCoverageFeed()
	seen := flapWatch(t, sub, feed)
	for i := 0; i < 5; i++ {
		n := sub.watches()
		feed.Send(remote.CoverageEntry{Synced: true}) // a new full set: the sub-daemon restarted
		feed.Send(remote.CoverageEntry{Repo: "o/r", Covered: true, LastEvent: time.Now()})
		eventually(t, "the watch goes back", func() bool { return sub.watches() > n })
	}
	time.Sleep(50 * time.Millisecond)
	wantNotices(t, seen, 1, "a crash loop")
}

// TestDropSeenBeforeTheHealthReportIsNoOutage: a sub-daemon's first drop can
// arrive on the watch before its first health entry arrives on the coverage
// stream. From then on the coverage map decides, so a drop it saw heal must
// not be announced as an outage.
func TestDropSeenBeforeTheHealthReportIsNoOutage(t *testing.T) {
	sub := &scriptedSub{}
	feed := muxtest.NewCoverageFeed()
	seen := flapWatch(t, sub, feed)
	sub.send(brokerDrop())
	sub.send(comment())
	eventually(t, "the drop was read", func() bool { return countType(seen(), backend.EventNewGeneralComments) == 1 })
	feed.Send(remote.CoverageEntry{Degraded: true})
	feed.Send(remote.CoverageEntry{Degraded: false})
	time.Sleep(2 * testOutage)
	wantNotices(t, seen, 0, "a drop that healed")
}

// resumingSub is a sub-daemon that diffs its first observation against the
// watch's baseline, as WatchOptions.Baseline requires, and then stays open.
type resumingSub struct {
	scriptedSub
	state *headHub
}

func (s *resumingSub) Watch(ctx context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, error) {
	first, err := s.state.Watch(ctx, t, opts)
	if err != nil {
		return nil, err
	}
	rest, err := s.scriptedSub.Watch(ctx, t, opts)
	if err != nil {
		return nil, err
	}
	out := make(chan backend.Update)
	go func() {
		defer close(out)
		for _, ch := range []<-chan backend.Update{first, rest} {
			for u := range ch {
				select {
				case out <- u:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

// failingHub answers the backlog read and fails every later one.
type failingHub struct {
	headHub
}

func (h *failingHub) Watch(ctx context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, error) {
	if h.count() > 0 {
		return nil, errors.New("the read failed")
	}
	return h.headHub.Watch(ctx, t, opts)
}

// TestFailedCatchUpReadLosesNothing: when the read after a drop fails, the
// sub-daemon still gets the baseline from before the drop, so it reports what
// happened during it.
func TestFailedCatchUpReadLosesNothing(t *testing.T) {
	for _, coverage := range []bool{false, true} {
		t.Run(fmt.Sprintf("coverage=%v", coverage), func(t *testing.T) {
			sub := &resumingSub{state: &headHub{head: "a"}}
			hub := &failingHub{headHub{head: "a"}}
			var feed *muxtest.CoverageFeed
			if coverage {
				feed = muxtest.NewCoverageFeed()
			}
			seen := flapWatchOn(t, sub, feed, hub)
			sub.send(brokerDrop())
			sub.state.push("b")
			sub.send(brokerBack())
			eventually(t, "the push arrives", func() bool { return countType(seen(), backend.EventNewCommit) == 1 })
			time.Sleep(2 * testOutage)
			if n := countType(seen(), backend.EventNewCommit); n != 1 {
				t.Fatalf("the push must arrive once; got %d", n)
			}
			wantNotices(t, seen, 1, "the failed read")
		})
	}
}

// TestPushDuringASilentDropArrivesOnce: a sub-daemon hears nothing while its
// connection is down, and the watcher is not told of the drop. The push made
// during it must therefore arrive by a read when the connection is back, and
// arrive once. Each row is one way a sub-daemon says it is back.
func TestPushDuringASilentDropArrivesOnce(t *testing.T) {
	rows := []struct {
		name     string
		coverage bool
		down     func(*scriptedSub, *muxtest.CoverageFeed)
		up       func(*scriptedSub, *muxtest.CoverageFeed)
	}{
		{"routed by kind", false,
			func(s *scriptedSub, _ *muxtest.CoverageFeed) { s.send(brokerDrop()) },
			func(s *scriptedSub, _ *muxtest.CoverageFeed) { s.send(brokerBack()) }},
		{"routed by coverage, notices only", true,
			func(s *scriptedSub, _ *muxtest.CoverageFeed) { s.send(brokerDrop()) },
			func(s *scriptedSub, _ *muxtest.CoverageFeed) { s.send(brokerBack()) }},
		{"routed by coverage, reports its health", true,
			func(s *scriptedSub, f *muxtest.CoverageFeed) {
				f.Send(remote.CoverageEntry{Degraded: true})
				s.send(brokerDrop())
			},
			func(s *scriptedSub, f *muxtest.CoverageFeed) {
				f.Send(remote.CoverageEntry{Degraded: false})
				s.send(brokerBack())
			}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			sub, hub := &scriptedSub{}, &headHub{head: "a"}
			var feed *muxtest.CoverageFeed
			if row.coverage {
				feed = muxtest.NewCoverageFeed()
			}
			seen := flapWatchOn(t, sub, feed, hub)
			row.down(sub, feed)
			time.Sleep(testOutage / 5)
			hub.push("b")
			time.Sleep(testOutage / 5)
			row.up(sub, feed)
			eventually(t, "the push arrives", func() bool { return countType(seen(), backend.EventNewCommit) == 1 })
			time.Sleep(2 * testOutage)
			if n := countType(seen(), backend.EventNewCommit); n != 1 {
				t.Fatalf("the push must arrive once; got %d", n)
			}
			wantNotices(t, seen, 0, "a short drop")

			sub.send(comment())
			eventually(t, "the sub-daemon still serves the watch", func() bool {
				return countType(seen(), backend.EventNewGeneralComments) == 1
			})
		})
	}
}

// TestLongFlappingIsSilentAndBounded: a connection that flaps without ever
// staying down reaches the watcher as no notice at all, and its catch-up
// reads are spaced, not one per drop.
func TestLongFlappingIsSilentAndBounded(t *testing.T) {
	sub, hub := &scriptedSub{}, &headHub{head: "a"}
	seen := flapWatchOn(t, sub, nil, hub)
	start, before := time.Now(), hub.count()
	for i := 0; i < 200; i++ {
		sub.send(brokerDrop())
		sub.send(brokerBack())
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(2 * testCatchUp)
	allowed := int(time.Since(start)/testCatchUp) + 2
	if reads := hub.count() - before; reads < 1 || reads > allowed {
		t.Fatalf("200 flaps cost %d reads; want 1 to %d", reads, allowed)
	}
	wantNotices(t, seen, 0, "flapping that never stays down")
}

// TestFailoverAfterACatchUpRepeatsNothing: when the sub-daemon later ends the
// watch, the hub takes over from the last status delivered, so it does not
// report again what the catch-up read already did.
func TestFailoverAfterACatchUpRepeatsNothing(t *testing.T) {
	sub, hub := &scriptedSub{}, &headHub{head: "a"}
	seen := flapWatchOn(t, sub, nil, hub)
	sub.send(brokerDrop())
	hub.push("b")
	sub.send(brokerBack())
	eventually(t, "the push arrives", func() bool { return countType(seen(), backend.EventNewCommit) == 1 })
	eventually(t, "the sub-daemon serves again", func() bool { return sub.watches() == 2 })
	sub.end()
	eventually(t, "the hub takes over", func() bool { return len(notices(seen())) == 1 })
	time.Sleep(50 * time.Millisecond)
	if n := countType(seen(), backend.EventNewCommit); n != 1 {
		t.Fatalf("the failover repeated the push; got %d", n)
	}
}
