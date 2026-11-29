package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elecnix/gh-monitor/internal/handoff"
)

// TestParseProcNetUnix pins the kernel-table reading against a real
// /proc/net/unix shape. The listening fixture lists the larger inode first on
// purpose: an order the code might accidentally reproduce says nothing. The
// path is the rest of the line, so a path with spaces has to match whole.
func TestParseProcNetUnix(t *testing.T) {
	for name, tc := range map[string]struct {
		table string
		path  string
		want  []uint64
	}{
		"listening sockets at one path": {
			table: `Num       RefCount Protocol Flags    Type St Inode Path
0000000000000000: 00000002 00000000 00010000 0001 01 2411902 /run/user/1000/gh-monitor.sock
0000000000000000: 00000002 00000000 00010000 0001 01 1418292 /run/user/1000/gh-monitor.sock
0000000000000000: 00000003 00000000 00010000 0001 01 999 /run/user/1000/subdaemon-pr.sock
0000000000000000: 00000003 00000000 00000000 0001 01 500 /run/user/1000/gh-monitor.sock
0000000000000000: 00000003 00000000 00010000 0001 01 501
`,
			path: "/run/user/1000/gh-monitor.sock",
			want: []uint64{1418292, 2411902},
		},
		"a path with spaces": {
			table: `Num       RefCount Protocol Flags    Type St Inode Path
0000000000000000: 00000002 00000000 00010000 0001 01 77 /run/user/1000/my sockets/daemon.sock
`,
			path: "/run/user/1000/my sockets/daemon.sock",
			want: []uint64{77},
		},
		"a path with a run of spaces": {
			table: `Num       RefCount Protocol Flags    Type St Inode Path
0000000000000000: 00000002 00000000 00010000 0001 01 88 /run/user/1000/two  spaces.sock
`,
			path: "/run/user/1000/two  spaces.sock",
			want: []uint64{88},
		},
	} {
		t.Run(name, func(t *testing.T) {
			inodes, err := parseProcNetUnix(strings.NewReader(tc.table), tc.path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, inodes, "only listening sockets at this path, inode ascending")
		})
	}
}

// TestParseSocketLink covers the descriptor target /proc prints.
func TestParseSocketLink(t *testing.T) {
	for _, tc := range []struct {
		target string
		want   uint64
		ok     bool
	}{
		{"socket:[1418292]", 1418292, true},
		{"socket:[0]", 0, true},
		{"/run/user/1000/gh-monitor.sock", 0, false},
		{"pipe:[12]", 0, false},
		{"socket:[abc]", 0, false},
		{"socket:[12", 0, false},
	} {
		ino, ok := parseSocketLink(tc.target)
		assert.Equal(t, tc.ok, ok, tc.target)
		if tc.ok {
			assert.Equal(t, tc.want, ino, tc.target)
		}
	}
}

// TestSocketHolders maps inodes to the pids holding them, from a fixture
// process table. The fixture lists the higher pid's directory first, so pid
// order in the result cannot be an accident of readdir.
func TestSocketHolders(t *testing.T) {
	root := t.TempDir()
	// pids 4343 then 4242, so a directory listing in this order must still
	// produce pid ascending.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "4343", "fd"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "4242", "fd"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "notapid", "fd"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "5151"), 0o755)) // no fd dir: unreadable

	require.NoError(t, os.Symlink("socket:[77]", filepath.Join(root, "4343", "fd", "5")))
	require.NoError(t, os.Symlink("socket:[88]", filepath.Join(root, "4343", "fd", "6")))
	require.NoError(t, os.Symlink("socket:[77]", filepath.Join(root, "4242", "fd", "7")))
	require.NoError(t, os.Symlink("socket:[77]", filepath.Join(root, "4242", "fd", "8")))
	require.NoError(t, os.Symlink("/tmp/other", filepath.Join(root, "4242", "fd", "9")))

	got, err := socketHolders(root, []uint64{88, 77, 1234})
	require.NoError(t, err)
	assert.Equal(t, map[uint64][]int{77: {4242, 4343}, 88: {4343}}, got,
		"each holder is listed once, pid ascending, and an unwanted inode is dropped")
}

// TestParseMainPID reads what `systemctl show --property MainPID --value`
// prints. An inactive unit prints 0 or nothing, which names no main process.
func TestParseMainPID(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
		ok   bool
	}{
		{"1175425\n", 1175425, true},
		{" 1175425 ", 1175425, true},
		{"0\n", 0, false},
		{"\n", 0, false},
		{"", 0, false},
		{"abc", 0, false},
		{"-7", 0, false},
	} {
		pid, ok := parseMainPID([]byte(tc.raw))
		assert.Equal(t, tc.ok, ok, "%q", tc.raw)
		assert.Equal(t, tc.want, pid, "%q", tc.raw)
	}
}

// TestJudgeSocketOwnership_TwoListenersOnOnePath is the split in the report:
// a second daemon bound a path another was serving, so two inodes answer to
// one path and doctor names whichever one it reached.
func TestJudgeSocketOwnership_TwoListenersOnOnePath(t *testing.T) {
	v := judgeSocketOwnership([]socketListener{
		{Inode: 1418292, Holders: []socketHolder{{PID: 1175425, Describe: "daemon --socket /run/x.sock"}}},
		{Inode: 2411902, Holders: []socketHolder{{PID: 1288331}}},
	}, 1175425, 1288331)

	require.NotEmpty(t, v.split)
	assert.Contains(t, v.split, "2 listening sockets")
	assert.Len(t, v.detail, 2)
	assert.Contains(t, strings.Join(v.detail, "\n"), "inode 1418292 held by pid 1175425")
	assert.Contains(t, strings.Join(v.detail, "\n"), "inode 2411902 held by pid 1288331")
}

// TestJudgeSocketOwnership_AnsweringDaemonIsNotMainPID is the other half: one
// listener, and the daemon doctor reached is not the process the unit says is
// its main process. That is how the copy was named while the websocket
// belonged to the unit.
func TestJudgeSocketOwnership_AnsweringDaemonIsNotMainPID(t *testing.T) {
	v := judgeSocketOwnership([]socketListener{
		{Inode: 2411902, Holders: []socketHolder{{PID: 1288331}}},
	}, 1175425, 1288331)

	require.NotEmpty(t, v.split)
	assert.Contains(t, v.split, "pid 1288331")
	assert.Contains(t, v.split, "pid 1175425")
}

// TestJudgeSocketOwnership_HandoffIsNotASplit: mid-handoff both daemons hold
// the same listener, and calling that a split would make doctor cry wolf on
// every upgrade.
func TestJudgeSocketOwnership_HandoffIsNotASplit(t *testing.T) {
	v := judgeSocketOwnership([]socketListener{
		{Inode: 1418292, Holders: []socketHolder{{PID: 1175425}, {PID: 1288331}}},
	}, 1175425, 1288331)

	assert.Empty(t, v.split)
	assert.Contains(t, v.note, "share one listening socket")
	assert.Contains(t, v.note, "pid 1175425")
	assert.Contains(t, v.note, "pid 1288331")
}

// TestJudgeSocketOwnership_NoDisagreement is the healthy socket-activated
// case: the unit's main process holds the only listener and it is the one that
// answered.
func TestJudgeSocketOwnership_NoDisagreement(t *testing.T) {
	for name, tc := range map[string]struct {
		listeners []socketListener
		mainPID   int
		daemonPID int
	}{
		"no unit":           {[]socketListener{{Inode: 1, Holders: []socketHolder{{PID: 100}}}}, 0, 100},
		"same pid":          {[]socketListener{{Inode: 1, Holders: []socketHolder{{PID: 100}}}}, 100, 100},
		"daemon silent":     {[]socketListener{{Inode: 1, Holders: []socketHolder{{PID: 100}}}}, 100, 0},
		"no listener known": {nil, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			v := judgeSocketOwnership(tc.listeners, tc.mainPID, tc.daemonPID)
			assert.Empty(t, v.split)
			assert.Empty(t, v.note)
		})
	}
}

// TestDoctor_NamesASplitSocket is the command-level half: doctor must not print
// "ok" while two daemons disagree about who serves the path, and it must name
// the pids and the recovery order.
func TestDoctor_NamesASplitSocket(t *testing.T) {
	restoreInfo := fakeInfo(1288331, handoff.ClientInfo{PID: 300, Watch: true, Since: time.Now()})
	defer restoreInfo()
	origScan := scanWatchers
	defer func() { scanWatchers = origScan }()
	scanWatchers = func() ([]watcherProcess, error) {
		return []watcherProcess{{PID: 300, Age: time.Hour, Describe: "-R o/r 7"}}, nil
	}
	origListeners, origMain := socketListenersFn, serviceMainPIDFn
	defer func() { socketListenersFn, serviceMainPIDFn = origListeners, origMain }()
	socketListenersFn = func(string) ([]socketListener, error) {
		return []socketListener{
			{Inode: 1418292, Holders: []socketHolder{{PID: 1175425}}},
			{Inode: 2411902, Holders: []socketHolder{{PID: 1288331}}},
		}, nil
	}
	serviceMainPIDFn = func(unit string) (int, bool) {
		assert.Equal(t, daemonServiceUnit, unit)
		return 1175425, true
	}

	out, err := runDoctor(t)
	require.Error(t, err, "a split socket must fail the command even when every watcher attached")
	assert.Contains(t, err.Error(), "split ownership")
	assert.Contains(t, out, "SPLIT")
	assert.Contains(t, out, "pid 1288331")
	assert.Contains(t, out, "pid 1175425")
	assert.Contains(t, out, "systemctl --user stop "+daemonServiceUnit)
	assert.NotContains(t, out, "ok: every watcher is served by the daemon")
}

// TestDoctor_ReportsMainPIDAgreement is the healthy shape: one listener, the
// unit's main process holds it, and doctor says so without failing.
func TestDoctor_ReportsMainPIDAgreement(t *testing.T) {
	restoreInfo := fakeInfo(100)
	defer restoreInfo()
	origScan := scanWatchers
	defer func() { scanWatchers = origScan }()
	scanWatchers = func() ([]watcherProcess, error) { return nil, nil }
	origListeners, origMain := socketListenersFn, serviceMainPIDFn
	defer func() { socketListenersFn, serviceMainPIDFn = origListeners, origMain }()
	socketListenersFn = func(string) ([]socketListener, error) {
		return []socketListener{{Inode: 1418292, Holders: []socketHolder{{PID: 100}}}}, nil
	}
	serviceMainPIDFn = func(string) (int, bool) { return 100, true }

	out, err := runDoctor(t)
	require.NoError(t, err)
	assert.Contains(t, out, "1 listening socket(s)")
	assert.Contains(t, out, "MainPID 100")
	assert.Contains(t, out, "ok: every watcher is served by the daemon")
}

// TestDoctor_SaysWhenTheSocketScanIsUnavailable: on a platform without /proc
// the ownership half is missing, and saying so is not the same as reporting a
// healthy single owner.
func TestDoctor_SaysWhenTheSocketScanIsUnavailable(t *testing.T) {
	restoreInfo := fakeInfo(100)
	defer restoreInfo()
	origScan := scanWatchers
	defer func() { scanWatchers = origScan }()
	scanWatchers = func() ([]watcherProcess, error) { return nil, nil }
	origListeners, origMain := socketListenersFn, serviceMainPIDFn
	defer func() { socketListenersFn, serviceMainPIDFn = origListeners, origMain }()
	socketListenersFn = func(string) ([]socketListener, error) { return nil, errNoSocketScan }
	serviceMainPIDFn = func(string) (int, bool) { return 0, false }

	out, err := runDoctor(t)
	require.NoError(t, err)
	assert.Contains(t, out, errNoSocketScan.Error())
}

// TestOneLine keeps a command line that carries newlines inside one report
// line, so a holder's argv cannot read as several findings.
func TestOneLine(t *testing.T) {
	assert.Equal(t, "python3 -c import socket", oneLine("python3 -c\n  import\tsocket\n", 120))
	assert.Equal(t, "abc...", oneLine("abcdef", 3))
	assert.Equal(t, "", oneLine("   ", 10))
}
