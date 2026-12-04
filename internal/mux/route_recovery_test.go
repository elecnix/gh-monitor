package mux

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
)

// degradedBacklogSource stands in for the hub on a first watch whose backlog
// read fails the way a GraphQL error does: the one-shot read delivers one
// degraded update and closes, carrying no observation. Later calls behave as
// the poller recovering: a first poll that carries the target's snapshot,
// then a change, then the watch stays open until the context ends.
type degradedBacklogSource struct {
	mu    sync.Mutex
	opts  []backend.WatchOptions
	calls int
}

func (s *degradedBacklogSource) Watch(ctx context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, error) {
	s.mu.Lock()
	s.calls++
	s.opts = append(s.opts, opts)
	n := s.calls
	s.mu.Unlock()

	ch := make(chan backend.Update, 2)
	if n == 1 {
		ch <- backend.Update{Target: t, Event: backend.Event{
			Type:            backend.EventDegraded,
			DegradedSurface: "graphql",
			DegradedMessage: "graphql: something went wrong while executing your query",
		}, At: time.Now()}
		close(ch)
		return ch, nil
	}
	ch <- backend.Update{Target: t, Event: backend.Event{Type: backend.EventFirstPoll}, Status: testStatus{Note: "recovered"}, At: time.Now(), More: true}
	ch <- backend.Update{Target: t, Event: backend.Event{Type: backend.EventCIAllGreen}, Status: testStatus{Note: "recovered"}, At: time.Now()}
	if !opts.Once {
		go func() {
			<-ctx.Done()
			close(ch)
		}()
		return ch, nil
	}
	close(ch)
	return ch, nil
}

func (s *degradedBacklogSource) watches() []backend.WatchOptions {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]backend.WatchOptions(nil), s.opts...)
}

// TestRoutingSourceKeepsADegradedFirstPollOnTheHub pins the recovery contract
// for a routed watch whose first read fails: the degraded notice is not the
// last thing the watcher hears. A sub-daemon has no baseline to serve from
// and nothing would retry the failed read, so the watch must stay on the hub,
// whose poller retries with backoff and delivers the recovery.
func TestRoutingSourceKeepsADegradedFirstPollOnTheHub(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	target := backend.Target{Kind: backend.KindPR, Owner: "o", Repo: "r", Number: 427}
	sub := &recordingSource{hold: true}
	reg := probedRegistry(t, ctx, shortSock(t, "degraded.sock"), []backend.Kind{backend.KindPR}, sub)

	fallback := &degradedBacklogSource{}
	rs := RoutingSource{Reg: reg, Fallback: fallback}
	ch, err := rs.Watch(ctx, target, backend.WatchOptions{})
	if err != nil {
		t.Fatal(err)
	}

	var got []backend.Update
	for len(got) < 4 {
		select {
		case u := <-ch:
			got = append(got, u)
		case <-time.After(2 * time.Second):
			t.Fatalf("the watch stalled after the degraded notice; got %v", typesOf(got))
		}
	}

	if got[0].Event.Type != backend.EventDegraded || got[0].Event.DegradedSurface != "graphql" {
		t.Fatalf("the first update must carry the failed read, got %+v", got[0].Event)
	}
	if got[1].Event.Type != backend.EventDegraded || !strings.Contains(got[1].Event.Notice, "backlog") {
		t.Fatalf("the second update must say the watch stays on the hub, got %+v", got[1].Event)
	}
	if got[2].Event.Type != backend.EventFirstPoll || got[3].Event.Type != backend.EventCIAllGreen {
		t.Fatalf("delivery must resume with the recovered first poll, got %v", typesOf(got))
	}
	if n := len(sub.watches()); n != 0 {
		t.Fatalf("a sub-daemon must not be handed a watch whose first read failed; it was asked %d time(s)", n)
	}
	watches := fallback.watches()
	if len(watches) != 2 || !watches[0].Once || watches[1].Once {
		t.Fatalf("the hub must serve the failed backlog read, then the watch; got %+v", watches)
	}
}

func typesOf(us []backend.Update) []backend.EventType {
	out := make([]backend.EventType, len(us))
	for i, u := range us {
		out[i] = u.Event.Type
	}
	return out
}
