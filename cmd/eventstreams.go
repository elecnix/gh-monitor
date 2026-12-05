package cmd

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/internal/eventlog"
	"github.com/elecnix/gh-monitor/internal/eventstream"
	"github.com/elecnix/gh-monitor/internal/ghcli"
	"github.com/elecnix/gh-monitor/internal/hub"
	"github.com/elecnix/gh-monitor/internal/mux"
	"github.com/elecnix/gh-monitor/internal/resolver"
)

// eventStreamToken is the token source for the Event Streams client: the same
// token gh uses, cached for the daemon's lifetime and re-read on the one
// refresh a 401 earns. It is a variable so a test can replace the shell-out.
var eventStreamToken = func(host string) (string, error) { return ghcli.AuthToken(host) }

// newEventStreamsClient builds the production Event Streams client: the gh
// token for github.com, the documented API host, and the idle watchdog.
func newEventStreamsClient() *eventstream.Client {
	return &eventstream.Client{Token: (&tokenSource{host: "github.com"}).get}
}

// newEventStreamsManager builds a Manager wired to the hub and the daemon's
// event log, with no probe run yet.
func newEventStreamsManager(mode eventstream.Mode, api eventstream.API, h *hub.Hub, evlog *eventlog.Writer) *eventstream.Manager {
	m := eventstream.NewManager()
	m.Client = api
	m.Mode = mode
	m.Fallback = func(r eventstream.Ref) string {
		if h.BrokerCovers(r.Owner, r.Repo) {
			return backend.BackendBroker
		}
		return backend.BackendPolling
	}
	m.Wake = func(r eventstream.Ref) {
		_ = h.RefreshVia(backend.BackendEventStreams, resolver.Identity{
			Owner: r.Owner, Repo: r.Repo, Number: r.Number, Target: string(backend.KindPR), Host: r.Host,
		})
	}
	sink := newEventLogSink(evlog)
	m.Switch = func(r eventstream.Ref, from, to, reason string) {
		if sink == nil {
			return
		}
		sink.log(eventlog.NewBackendSwitchRecord(
			backend.Target{Kind: backend.KindPR, Host: r.Host, Owner: r.Owner, Repo: r.Repo, Number: r.Number},
			from, to, reason, time.Now()))
	}
	return m
}

// wireEventStreams connects the manager to the hub: one stream per watched
// pull request, and the hub asking the manager which backend serves each
// watch. It is separate from startEventStreams so a test can drive the real
// wiring against a fake Event Streams API.
func wireEventStreams(ctx context.Context, m *eventstream.Manager, h *hub.Hub) {
	// One stream per watched pull request: the hub is the only component that
	// knows when a target gains its first consumer and loses its last.
	h.SetWatchObserver(func(id resolver.Identity, watching bool) {
		if backend.Kind(id.Target) != backend.KindPR {
			return
		}
		r := eventstream.Ref{Host: id.Host, Owner: id.Owner, Repo: id.Repo, Number: id.Number}
		if watching {
			m.Watch(ctx, r)
			return
		}
		m.Unwatch(r)
	})
	h.SetBackendNamer(eventStreamsBackendNamer(m, h))
}

// eventStreamsBackendNamer names the wake path serving a target: event streams
// for a pull request a stream can carry, the broker for a repository it
// covers, and polling otherwise. Only the PR kind can be carried by a stream;
// an issue or a run that shares a number with one must not claim it.
func eventStreamsBackendNamer(m *eventstream.Manager, h *hub.Hub) hub.BackendNamer {
	return func(t backend.Target) string {
		if t.Kind == backend.KindPR && m.PrefersHub(refOf(t)) {
			return backend.BackendEventStreams
		}
		if h.BrokerCovers(t.Owner, t.Repo) {
			return backend.BackendBroker
		}
		return backend.BackendPolling
	}
}

// tokenSource caches one host's token. fresh asks for a token newer than the
// last refusal, which is why the cache is dropped rather than reused: a token
// GitHub just rejected must not be handed back to it.
type tokenSource struct {
	host string

	mu    sync.Mutex
	token string
}

func (t *tokenSource) get(_ context.Context, fresh bool) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if fresh {
		t.token = ""
	}
	if t.token != "" {
		return t.token, nil
	}
	tok, err := eventStreamToken(t.host)
	if err != nil {
		return "", fmt.Errorf("event streams: read the %s token: %w", t.host, err)
	}
	t.token = tok
	return tok, nil
}

// eventStreamsPreference adapts the Event Streams manager to the router's
// Preference: the hub serves a pull request when a stream can carry it.
type eventStreamsPreference struct {
	m *eventstream.Manager
}

func (p eventStreamsPreference) Prefer(t backend.Target) bool {
	return p.m != nil && t.Kind == backend.KindPR && p.m.PrefersHub(refOf(t))
}

func (p eventStreamsPreference) Changed() <-chan struct{} {
	if p.m == nil {
		return nil
	}
	return p.m.Changed()
}

// refOf names a backend target the way the Event Streams manager keys it.
func refOf(t backend.Target) eventstream.Ref {
	return eventstream.Ref{Host: t.Host, Owner: t.Owner, Repo: t.Repo, Number: t.Number}
}

// startEventStreams wires the GitHub Event Streams backend into the daemon:
// one stream per watched pull request, each event waking the hub's fetch.
//
// It is the first backend in the chain — an event arrives when it happens, at
// no polling cost — and it is deliberately invisible: the probe that decides
// whether the account has the preview is cached, a refusal leaves the daemon
// on the broker or on polling, and every move is one line on stderr plus a
// backend-switch record in the event log.
//
// Like the broker, an event only ever decides when the hub's authoritative
// fetch runs. Nothing here reads state from an event: a stream has no replay,
// so an event missed while it was closed would otherwise read as "nothing
// changed".
func startEventStreams(ctx context.Context, cmd *cobra.Command, h *hub.Hub, evlog *eventlog.Writer) *eventstream.Manager {
	mode := eventstream.ModeFromEnv()
	if mode == eventstream.ModeOff {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"gh-monitor daemon: event streams disabled (%s=off) — using the broker and polling\n",
			eventstream.EnvMode)
		return nil
	}

	m := newEventStreamsManager(mode, newEventStreamsClient(), h, evlog)
	m.Log = func(msg string) { _, _ = fmt.Fprintln(cmd.ErrOrStderr(), msg) }
	wireEventStreams(ctx, m, h)

	// Probe once at startup, in the background: the watches placed after the
	// answer arrives route to the hub, and a watch placed before it moves on
	// its own when the preference changes.
	go func() {
		status := m.Verdict.Check(ctx, m.Client.Probe, mode == eventstream.ModeOn)
		switch status {
		case eventstream.StatusEnabled:
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(),
				"gh-monitor daemon: GitHub Event Streams available — PR watches are served by event streams, the broker takes a watch its stream drops, and polling remains the safety net")
		case eventstream.StatusDisabled:
			reason := strings.TrimSpace(m.Verdict.Details())
			if reason == "" {
				reason = "not enabled for this account"
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"gh-monitor daemon: GitHub Event Streams unavailable (%s) — using the broker and polling\n", reason)
		default:
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"gh-monitor daemon: GitHub Event Streams probe failed (%s) — using the broker and polling for now\n",
				strings.TrimSpace(m.Verdict.Details()))
		}
	}()
	return m
}

// The router's Preference type is asserted here so a signature change in
// either package fails to build rather than silently un-wiring the chain.
var _ mux.Preference = eventStreamsPreference{}
