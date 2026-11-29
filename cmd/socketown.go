package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The ownership half of `gh monitor doctor` (issue #250). A daemon's own log
// says what it serves; it cannot say that another process bound the same
// path. Two facts joined can: the sockets the kernel reports bound to the
// path, with the processes holding them, and the pid the service manager
// reports as the unit's main process. When the daemon that answers doctor is
// not the unit's main process, or when two listening sockets share one path,
// the fleet is not healthy however current its transport log looks.

// daemonServiceUnit is the unit contrib/systemd ships. systemd pairs
// gh-monitor.socket with this service through its Service= directive, so this
// is the unit whose MainPID has to hold the daemon socket.
const daemonServiceUnit = "gh-monitor-daemon.service"

// soAcceptConn is SO_ACCEPTCONN in the Flags column of /proc/net/unix: the
// socket is listening rather than connected.
const soAcceptConn = 0x10000

// errNoSocketScan reports a platform with no /proc, where the processes bound
// to a path cannot be listed.
var errNoSocketScan = errors.New("listing the processes bound to a socket needs Linux /proc; the daemon's own report is the only ownership evidence here")

// socketHolder is one process holding a listening socket.
type socketHolder struct {
	PID int
	// Describe is the process's command line when it could be read.
	Describe string
}

// socketListener is one listening socket bound to a path, with every process
// holding it. Two listeners on one path are separate listening sockets, so
// they carry different inodes.
type socketListener struct {
	Inode   uint64
	Holders []socketHolder
}

// socketVerdict is what doctor concluded about who serves the daemon socket.
type socketVerdict struct {
	// split says why ownership is split. Empty means it is not.
	split string
	// detail is the facts behind the verdict, printed one per line.
	detail []string
	// note is a harmless disagreement worth naming, such as a handoff in
	// flight, which is not a split.
	note string
}

// holds reports whether pid holds the listener with inode.
func (l socketListener) holds(pid int) bool {
	for _, h := range l.Holders {
		if h.PID == pid {
			return true
		}
	}
	return false
}

// judgeSocketOwnership compares the sockets bound to the path with the
// daemon that answered and the service manager's main process.
//
// Two listening sockets on one path is the split the report describes: one
// process bound a path another was serving, and the second bind unlinked the
// first socket, so the daemon behind the old inode serves clients nobody can
// reach while doctor names whichever one it reached.
//
// A daemon pid that differs from MainPID is a split unless the two share one
// listening socket: that is a handoff, which settles by itself, and calling it
// a split would make doctor cry wolf on every upgrade.
func judgeSocketOwnership(listeners []socketListener, mainPID, daemonPID int) socketVerdict {
	v := socketVerdict{}
	for _, l := range listeners {
		pids := make([]string, 0, len(l.Holders))
		for _, h := range l.Holders {
			desc := fmt.Sprintf("%d", h.PID)
			if h.Describe != "" {
				// One line per fact: a command line carrying newlines, such
				// as `python3 -c '...'`, would otherwise break the report
				// into lines that look like separate findings.
				desc += " (" + oneLine(h.Describe, 120) + ")"
			}
			pids = append(pids, desc)
		}
		if len(pids) == 0 {
			// A descriptor count this process could not read: the socket is
			// bound by someone but the holder is unknown, which is still no
			// evidence of a healthy single owner.
			pids = append(pids, "no readable holder")
		}
		v.detail = append(v.detail, fmt.Sprintf("inode %d held by pid %s", l.Inode, strings.Join(pids, ", ")))
	}
	if len(listeners) > 1 {
		v.split = fmt.Sprintf("%d listening sockets share the path", len(listeners))
		return v
	}
	if mainPID <= 0 || daemonPID <= 0 || mainPID == daemonPID {
		return v
	}
	shares := false
	for _, l := range listeners {
		if l.holds(mainPID) && l.holds(daemonPID) {
			shares = true
		}
	}
	if shares {
		// Which of the two is the successor cannot be read from here: MAINPID
		// names the successor before the listening socket is passed, so the
		// daemon that answered may be either one. Name the sharing without a
		// direction, so the note cannot point an operator at the wrong
		// process.
		v.note = fmt.Sprintf("pid %d and the service's main process pid %d share one listening socket (a handoff in flight, or a successor that already announced itself)", daemonPID, mainPID)
		return v
	}
	v.split = fmt.Sprintf("the daemon answering doctor is pid %d, which is not the service's main process pid %d", daemonPID, mainPID)
	return v
}

// socketHolders maps each inode in want to the pids holding a descriptor on
// it, pid ascending. A descriptor of a process this user cannot read is
// skipped: on this machine the daemon, the service manager and every client
// run as the same user, so a skipped process is somebody else's socket.
func socketHolders(root string, want []uint64) (map[uint64][]int, error) {
	wanted := make(map[uint64]bool, len(want))
	for _, ino := range want {
		wanted[ino] = true
	}
	out := make(map[uint64][]int, len(want))
	if len(wanted) == 0 {
		return out, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("scan processes: %w", err)
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		fdDir := filepath.Join(root, e.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue // another user's process: not ours to read
		}
		// One process can hold several of the sockets; a second descriptor on
		// the same one still names it only once.
		matched := make(map[uint64]bool, len(wanted))
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				continue
			}
			ino, ok := parseSocketLink(target)
			if !ok || !wanted[ino] || matched[ino] {
				continue
			}
			matched[ino] = true
			out[ino] = append(out[ino], pid)
		}
	}
	for ino := range out {
		sort.Ints(out[ino])
	}
	return out, nil
}

// parseProcNetUnix returns the inodes of the listening sockets
// /proc/net/unix reports bound to path, inode ascending. Connected sockets,
// unnamed ones, and sockets at other paths are left out: only a listening
// socket at the daemon's path can serve a client.
func parseProcNetUnix(r io.Reader, path string) ([]uint64, error) {
	var out []uint64
	seen := map[uint64]bool{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for first := true; sc.Scan(); first = false {
		if first {
			continue // the column header
		}
		// Num RefCount Protocol Flags Type St Inode [Path], one space apart.
		// SplitN rather than Fields: the path is the rest of the line, and
		// Fields would collapse a run of spaces inside it, comparing a
		// different path from the one the kernel recorded.
		f := strings.SplitN(sc.Text(), " ", 8)
		if len(f) < 8 {
			continue
		}
		flags, err := strconv.ParseUint(f[3], 16, 32)
		if err != nil || flags&soAcceptConn == 0 {
			continue
		}
		// A socket path may contain spaces, including runs of them, so the
		// eighth column is compared whole.
		if f[7] != path {
			continue
		}
		ino, err := strconv.ParseUint(f[6], 10, 64)
		if err != nil || seen[ino] {
			continue
		}
		seen[ino] = true
		out = append(out, ino)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// oneLine collapses every run of whitespace in s to one space and shortens the
// result to at most limit bytes, so a fact fits on one line of the report.
func oneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= limit {
		return s
	}
	return strings.TrimSpace(s[:limit]) + "..."
}

// parseSocketLink reads the inode out of an /proc/<pid>/fd symlink such as
// "socket:[1418292]".
func parseSocketLink(target string) (uint64, bool) {
	rest, ok := strings.CutPrefix(target, "socket:[")
	if !ok {
		return 0, false
	}
	rest, ok = strings.CutSuffix(rest, "]")
	if !ok {
		return 0, false
	}
	ino, err := strconv.ParseUint(rest, 10, 64)
	if err != nil {
		return 0, false
	}
	return ino, true
}

// parseMainPID reads the pid `systemctl show --property MainPID --value`
// printed. An inactive unit prints nothing or 0, which is no main process
// rather than pid zero.
func parseMainPID(raw []byte) (int, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 0, false
	}
	pid, err := strconv.Atoi(s)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}
