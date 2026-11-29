//go:build linux

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// listWatchers finds the gh-monitor watcher processes on this machine: every
// process whose command line runs a gh-monitor binary and which is not the
// daemon itself. The scan is what makes "polling outside the daemon" a fact
// rather than a suspicion — nothing gh-monitor logs can see these processes.
func listWatchers(self int) ([]watcherProcess, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("scan processes: %w", err)
	}
	var out []watcherProcess
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		argv, err := readArgv(pid)
		if err != nil || !isGhMonitorWatcher(argv) {
			continue
		}
		started, _ := procStartTicks(pid)
		out = append(out, watcherProcess{
			PID:      pid,
			Age:      procAge(pid),
			Describe: describeArgv(argv),
			Alive: func() bool {
				again, err := procStartTicks(pid)
				return err == nil && again == started
			},
			// The identity is re-read here, not only by Alive: a caller that
			// checked a moment ago has left a window in which the pid can be
			// recycled, and the signal is the irreversible part.
			Stop: func() error {
				again, err := procStartTicks(pid)
				if err != nil || again != started {
					return errProcessGone
				}
				return syscall.Kill(pid, syscall.SIGTERM)
			},
		})
	}
	return out, nil
}

// readArgv returns a process's command line.
func readArgv(pid int) ([]string, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil, err
	}
	parts := strings.Split(string(raw), "\x00")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out, nil
}

// isGhMonitorWatcher reports whether argv is a gh-monitor process that watches
// (a client), as opposed to the daemon or a sub-daemon, which legitimately
// hold the socket and poll on everyone's behalf.
func isGhMonitorWatcher(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	bin := filepath.Base(argv[0])
	// The runtime copy is named gh-monitor-<key>; the installed binary is
	// gh-monitor. Both are the same program.
	if !strings.HasPrefix(bin, "gh-monitor") && !strings.HasPrefix(bin, "gh_monitor") {
		return false
	}
	// Only the subcommand position names a daemon. Scanning every argument
	// would hide a watcher whose flag value or comment body happens to be the
	// word "daemon" — the invisibility this command exists to remove.
	if len(argv) > 1 && argv[1] == "daemon" {
		return false
	}
	// A daemon spawned with a socket path never watches; sub-daemons are
	// children of the daemon and are named by their config, not by this
	// binary, so anything else running this program is a client.
	return true
}

// procStartTicks is the process's start time in clock ticks since boot: the
// kernel's identity for "this exact process", since a recycled pid gets a new
// one. Comparing it before and after a scan is how a signal avoids the wrong
// process.
func procStartTicks(pid int) (int64, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, err
	}
	s := string(raw)
	close := strings.LastIndexByte(s, ')')
	if close < 0 {
		return 0, fmt.Errorf("unreadable stat for pid %d", pid)
	}
	fields := strings.Fields(s[close+1:])
	// After comm: state(0) ppid(1) ... starttime(19)
	if len(fields) < 20 {
		return 0, fmt.Errorf("short stat for pid %d", pid)
	}
	return strconv.ParseInt(fields[19], 10, 64)
}

// procAge is how long a process has been running, from its start time.
func procAge(pid int) time.Duration {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	s := string(raw)
	close := strings.LastIndexByte(s, ')')
	if close < 0 {
		return 0
	}
	fields := strings.Fields(s[close+1:])
	// After comm: state(0) ppid(1) ... starttime(19)
	if len(fields) < 20 {
		return 0
	}
	ticks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return 0
	}
	up, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	upFields := strings.Fields(string(up))
	if len(upFields) == 0 {
		return 0
	}
	upSec, err := strconv.ParseFloat(upFields[0], 64)
	if err != nil {
		return 0
	}
	const hz = 100 // USER_HZ; the kernel reports start times in these ticks
	// Multiply after dividing: time.Second/hz is exactly 10ms, and the other
	// order computes ticks*1e9 first, which overflows int64 once a host has
	// been up about three years — every age would then wrap to garbage and
	// --reap would judge the wrong watchers.
	return time.Duration(upSec*float64(time.Second)) - time.Duration(ticks)*(time.Second/hz)
}

// describeArgv renders the interesting part of a watcher's command line.
func describeArgv(argv []string) string {
	if len(argv) == 0 {
		// A process mid-execve has an empty command line, which readArgv
		// reports with no error. A diagnostic command that names no process is
		// worth more than one that panics on the way to telling the operator
		// who holds the socket (issue #250).
		return ""
	}
	if len(argv) == 1 {
		return argv[0]
	}
	rest := argv[1:]
	if len(rest) > 8 {
		rest = rest[:8]
	}
	return strings.Join(rest, " ")
}
