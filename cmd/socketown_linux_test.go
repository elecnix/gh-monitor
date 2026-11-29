//go:build linux

package cmd

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elecnix/gh-monitor/internal/handoff"
)

// TestSocketListeners_FindsTwoListenersOnOnePath reproduces the split against
// the kernel's real socket table: the first socket is unlinked while it still
// listens, and the second binds the same path, which is exactly what a runtime
// copy did to an activated daemon. Both have to be listed, or doctor can only
// ever see the one it dialed.
func TestSocketListeners_FindsTwoListenersOnOnePath(t *testing.T) {
	dir, err := os.MkdirTemp(shortTmpDir(), "ghmon-split-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "daemon.sock")

	first, err := net.Listen("unix", path)
	require.NoError(t, err)
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = first.Close() })
	require.NoError(t, os.Remove(path))

	second, err := net.Listen("unix", path)
	require.NoError(t, err)
	second.(*net.UnixListener).SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = second.Close() })

	listeners, err := socketListeners(path)
	require.NoError(t, err)
	require.Len(t, listeners, 2, "both listening sockets bound to the path must be listed")
	assert.Less(t, listeners[0].Inode, listeners[1].Inode, "listeners are reported inode ascending")
	for _, l := range listeners {
		require.Len(t, l.Holders, 1)
		assert.Equal(t, os.Getpid(), l.Holders[0].PID, "this test holds both sockets")
		assert.NotEmpty(t, l.Holders[0].Describe, "the holder's command line names the process")
	}
}

// TestSocketListeners_IgnoresAStaleFile: a path left behind by a crashed
// daemon is a file, not a listener, so it is no evidence of an owner.
func TestSocketListeners_IgnoresAStaleFile(t *testing.T) {
	dir, err := os.MkdirTemp(shortTmpDir(), "ghmon-stalefile-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "daemon.sock")
	require.NoError(t, os.WriteFile(path, []byte("stale"), 0o600))

	listeners, err := socketListeners(path)
	require.NoError(t, err)
	assert.Empty(t, listeners)
}

// TestServiceMainPID_UnknownUnitReportsNoPID: a machine with no such unit (or
// no systemd at all) names no main process, which must not read as pid zero
// holding the socket.
func TestServiceMainPID_UnknownUnitReportsNoPID(t *testing.T) {
	pid, ok := serviceMainPID("gh-monitor-no-such-unit-for-a-test.service")
	assert.False(t, ok)
	assert.Zero(t, pid)
}

// TestDoctor_LinuxNamesTwoRealListeners is the whole command against the
// kernel's own socket table: two listening sockets on one path, a service
// manager that names only one of them, and a daemon that answered under the
// other. Nothing here is stubbed except the daemon's hello and the manager.
func TestDoctor_LinuxNamesTwoRealListeners(t *testing.T) {
	dir, err := os.MkdirTemp(shortTmpDir(), "ghmon-docsplit-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "daemon.sock")

	first, err := net.Listen("unix", path)
	require.NoError(t, err)
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = first.Close() })
	require.NoError(t, os.Remove(path))
	second, err := net.Listen("unix", path)
	require.NoError(t, err)
	second.(*net.UnixListener).SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = second.Close() })

	origInfo := handoffInfoFn
	handoffInfoFn = func(context.Context, string) (handoff.DaemonInfo, error) {
		return handoff.DaemonInfo{PID: os.Getpid(), Socket: path, StartedAt: time.Now()}, nil
	}
	t.Cleanup(func() { handoffInfoFn = origInfo })
	origMain := serviceMainPIDFn
	serviceMainPIDFn = func(string) (int, bool) { return os.Getppid(), true }
	t.Cleanup(func() { serviceMainPIDFn = origMain })
	origScan := scanWatchers
	scanWatchers = func() ([]watcherProcess, error) { return nil, nil }
	t.Cleanup(func() { scanWatchers = origScan })

	out, err := runDoctor(t, "--socket", path)
	require.Error(t, err, "two listening sockets on one path must fail the report")
	assert.Contains(t, out, "2 listening socket(s) bound to "+path)
	assert.Contains(t, out, "SPLIT")
	assert.NotContains(t, out, "ok: every watcher is served by the daemon")
}
