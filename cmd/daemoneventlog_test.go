package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elecnix/gh-monitor/backend"
	"github.com/elecnix/gh-monitor/backend/remote"
	"github.com/elecnix/gh-monitor/internal/eventlog"
	"github.com/elecnix/gh-monitor/internal/hub"
	"github.com/elecnix/gh-monitor/internal/ipc"
	"github.com/elecnix/gh-monitor/internal/monitor"
	"github.com/elecnix/gh-monitor/internal/mux"
	"github.com/elecnix/gh-monitor/internal/prefs"
	"github.com/elecnix/gh-monitor/internal/resolver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// endingSubdaemon answers a watch with one first-poll and then ends the
// stream, which is the failover case: the watch is not done, so the router
// must move it to the hub.
type endingSubdaemon struct{}

func (s *endingSubdaemon) Watch(ctx context.Context, t backend.Target, opts backend.WatchOptions) (<-chan backend.Update, error) {
	ch := make(chan backend.Update, 1)
	ch <- backend.Update{Target: t, Event: backend.Event{Type: backend.EventFirstPoll}, At: time.Now()}
	close(ch)
	return ch, nil
}

// logRecord is one decoded line of the event log.
type logRecord map[string]any

// readLogRecords decodes every line of the event log in dir into a map per
// line. The log is JSONL: one JSON object per line.
func readLogRecords(t *testing.T, dir string) []logRecord {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err, "the event log directory must exist")
	var out []logRecord
	for _, e := range entries {
		f, err := os.Open(filepath.Join(dir, e.Name()))
		require.NoError(t, err)
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				continue
			}
			var rec logRecord
			require.NoError(t, json.Unmarshal([]byte(line), &rec),
				"each logged line must be valid JSON: %q", line)
			out = append(out, rec)
		}
		require.NoError(t, sc.Err())
		require.NoError(t, f.Close())
	}
	return out
}

// recordsOfKind returns the records whose "kind" field is want.
func recordsOfKind(records []logRecord, want string) []logRecord {
	var out []logRecord
	for _, r := range records {
		if r["kind"] == want {
			out = append(out, r)
		}
	}
	return out
}

// TestDaemon_EventLogRecordsHubFetchesAndFailovers is the end-to-end
// acceptance test for issue #122: the daemon's event log records the polling
// itself, not only the updates that were delivered.
//
// A log built only from delivered updates cannot show how often the hub
// polls, or which watches fell back to it after a sub-daemon failover — and
// a problem on the sub-daemon-served path is exactly what an operator goes
// to the log to diagnose.
func TestDaemon_EventLogRecordsHubFetchesAndFailovers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("GH_MONITOR_AUTOSTART", "0")
	t.Setenv("GH_HOST", "")

	logDir := filepath.Join(dir, "events")
	cfgDir := filepath.Join(dir, "gh-monitor")
	require.NoError(t, os.MkdirAll(cfgDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "preferences.json"),
		[]byte(`{"eventLog":{"dir":"`+logDir+`","keepDays":5}}`), 0o644))

	serveCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// A sub-daemon that serves the PR kind and then ends its stream early:
	// the watch falls back to the hub, which must be recorded.
	sub := &endingSubdaemon{}
	brokerSock := shortSocket(t, "ghmon-log-broker-*.d")
	startFakeSubdaemon(t, serveCtx, brokerSock, []backend.Kind{backend.KindPR}, sub)

	var fetches atomic.Int32
	h := hub.New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		fetches.Add(1)
		return backlogPR(), nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)

	reg := mux.NewRegistry(io.Discard)
	tr, err := remote.ParseEndpoint("unix:" + brokerSock)
	require.NoError(t, err)
	reg.Track("broker", tr)
	reg.Probe(serveCtx)
	require.NotNil(t, reg.Provider(backend.KindPR))

	sock := shortSocket(t, "ghmon-log-*.d")
	l, err := ipc.Listen(sock)
	require.NoError(t, err)
	srv := bindTestServerOnWithRoutes(t, serveCtx, h, l, reg)

	// The daemon's event log is opened the way runDaemon opens it: from the
	// operator's preferences.
	daemonPrefs, err := prefs.Load("")
	require.NoError(t, err)
	evlog := openDaemonEventLog(newRootCommand(), daemonPrefs)
	require.NotNil(t, evlog, "the operator turned the event log on")
	t.Cleanup(func() { _ = evlog.Close() })
	h.SetFetchObserver(daemonFetchObserver(evlog))
	srv.evlog = evlog

	// The watch goes to the sub-daemon, which ends its stream, so the watch
	// fails over to the hub.
	ch, err := mux.RoutingSource{
		Reg: reg, Fallback: hubSource{hub: h},
		OnFailover: daemonFailoverObserver(evlog),
	}.Watch(serveCtx, backend.Target{Kind: backend.KindPR, Owner: "o", Repo: "r", Number: 7},
		backend.WatchOptions{ResumeID: "abc"})
	require.NoError(t, err)

	// Drain the watch until the failover notice arrives: that is the point
	// at which the watch moved to the hub, and the moment the failover is
	// recorded.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case u, open := <-ch:
			if !open {
				t.Fatal("the watch ended before the failover notice arrived")
			}
			if u.Event.Type == backend.EventDegraded && strings.Contains(u.Event.Notice, "fakebroker") {
				goto done
			}
		case <-deadline:
			t.Fatal("no failover notice")
		}
	}
done:
	// The hub's backlog fetch must have been observed.
	require.Positive(t, fetches.Load(), "the hub served the backlog")

	records := readLogRecords(t, logDir)

	// (2) Every hub fetch is recorded with its target, tier, and whether it
	// changed anything.
	fetchRecords := recordsOfKind(records, eventlog.KindHubFetch)
	require.NotEmpty(t, fetchRecords, "the hub fetch must be recorded")
	fr := fetchRecords[0]
	assert.Equal(t, "pr", fr["target"].(map[string]any)["kind"], "the fetch names the target's kind")
	assert.Equal(t, "o", fr["target"].(map[string]any)["owner"], "the fetch names the target's owner")
	assert.Equal(t, "r", fr["target"].(map[string]any)["repo"], "the fetch names the target's repo")
	assert.Equal(t, float64(7), fr["target"].(map[string]any)["number"], "the fetch names the target's number")
	assert.NotEmpty(t, fr["tier"], "the fetch names the tier it ran at")
	assert.Contains(t, fr, "changed", "the fetch says whether it changed anything")
	assert.Equal(t, "polling", fr["backend"], "the fetch names the wake path that made it run")
	assert.NotEmpty(t, fr["at"], "the fetch says when it happened")

	// (3) The failover from the sub-daemon to the hub is recorded.
	failoverRecords := recordsOfKind(records, eventlog.KindHubFailover)
	require.NotEmpty(t, failoverRecords, "the failover must be recorded")
	fv := failoverRecords[0]
	assert.Equal(t, "fakebroker", fv["from"], "the failover names the sub-daemon that stopped serving")
	assert.Equal(t, "o", fv["target"].(map[string]any)["owner"], "the failover names the watch that moved")
	assert.NotEmpty(t, fv["reason"], "the failover says why the watch moved")
	assert.NotEmpty(t, fv["at"], "the failover says when it happened")
}

// TestDaemon_EventLogRecordsWhyAWatchStreamEnded is the acceptance test for
// the daemon's side of a dropped stream (issue #223, #246): the client can
// report only that its stream ended, so the daemon records why it ended —
// whether the client hung up, the daemon stopped, or the write failed.
//
// A daemon started detached writes its stderr to /dev/null, so this record is
// the only place that answer survives.
func TestDaemon_EventLogRecordsWhyAWatchStreamEnded(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "events")
	w, err := eventlog.New(logDir, 5)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	ctx, cancel := context.WithCancelCause(context.Background())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	var fetches atomic.Int32
	h := hub.New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		fetches.Add(1)
		return openPR(), nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)

	sock := shortSocket(t, "ghmon-watchend-*.d")
	l, err := ipc.Listen(sock)
	require.NoError(t, err)
	srv := bindTestServerConfigured(t, ctx, h, l, nil, func(s *daemonServer) { s.evlog = w })

	tr, err := remote.ParseEndpoint("unix:" + sock)
	require.NoError(t, err)
	provider, err := remote.Connect(ctx, tr)
	require.NoError(t, err)
	ch, err := provider.Watch(ctx, daemonTarget(), backend.WatchOptions{Interval: time.Hour, ResumeID: "watcher-1"})
	require.NoError(t, err)
	collectUntil(t, ch, backend.EventFirstPoll)

	// The daemon hands its socket to a successor and leaves.
	srv.shutdown(handoffStopped)

	deadline := time.After(5 * time.Second)
	for {
		records := recordsOfKind(readLogRecords(t, logDir), eventlog.KindWatchEnd)
		if len(records) > 0 {
			rec := records[0]
			assert.Equal(t, "server-closing", rec["reason"],
				"the daemon stopped while the watch was attached")
			assert.Equal(t, handoffStopped, rec["closing"],
				"the record carries the reason the client was told")
			assert.Equal(t, "o", rec["target"].(map[string]any)["owner"])
			assert.NotEmpty(t, rec["at"])
			// served_ms is a duration in milliseconds: a time.Duration
			// marshalled as-is would put its nanosecond count here, and a
			// watch that lived a second would claim to have lived 1e9 ms.
			served, ok := rec["served_ms"].(float64)
			require.True(t, ok, "the record states how long the stream lived, in milliseconds")
			assert.Less(t, served, float64(60_000), "a test watch cannot have lived a minute")
			assert.GreaterOrEqual(t, served, float64(0))
			return
		}
		select {
		case <-deadline:
			t.Fatal("every watch stream that ends must be recorded with why")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// TestDaemon_EventLogRecordsAClientThatHungUp: a watch a client stops is the
// ordinary ending, and the record must not call it a daemon stop. The two
// read the same to a client that reconnects, and only this side can tell them
// apart.
func TestDaemon_EventLogRecordsAClientThatHungUp(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "events")
	w, err := eventlog.New(logDir, 5)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	ctx, cancel := context.WithCancelCause(context.Background())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	h := hub.New(func(context.Context, resolver.Identity, monitor.QueryTier) (any, error) {
		return openPR(), nil
	}, nil, time.Hour, nil)
	t.Cleanup(h.Stop)

	sock := shortSocket(t, "ghmon-watchend-*.d")
	l, err := ipc.Listen(sock)
	require.NoError(t, err)
	bindTestServerConfigured(t, ctx, h, l, nil, func(s *daemonServer) { s.evlog = w })

	tr, err := remote.ParseEndpoint("unix:" + sock)
	require.NoError(t, err)
	provider, err := remote.Connect(ctx, tr)
	require.NoError(t, err)
	watchCtx, stopWatch := context.WithCancel(context.Background())
	ch, err := provider.Watch(watchCtx, daemonTarget(), backend.WatchOptions{Interval: time.Hour, ResumeID: "watcher-1"})
	require.NoError(t, err)
	collectUntil(t, ch, backend.EventFirstPoll)

	stopWatch()

	deadline := time.After(5 * time.Second)
	for {
		records := recordsOfKind(readLogRecords(t, logDir), eventlog.KindWatchEnd)
		if len(records) > 0 {
			assert.Equal(t, "client-gone", records[0]["reason"],
				"a watcher that hung up is not a daemon that stopped")
			assert.Empty(t, records[0]["closing"], "the server told a departed client nothing")
			return
		}
		select {
		case <-deadline:
			t.Fatal("a watch the client stopped must be recorded")
		case <-time.After(20 * time.Millisecond):
		}
	}
}
