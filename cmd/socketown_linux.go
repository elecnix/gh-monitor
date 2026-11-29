//go:build linux

package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"
)

// procRoot and procNetUnix are the kernel's own view of the process table and
// socket table. The holder walk takes its root as an argument, so a test can
// point it at a fixture instead.
const (
	procRoot    = "/proc"
	procNetUnix = "/proc/net/unix"
)

// socketListeners lists the listening sockets bound to path, with every
// process holding each one. A path bound by a second process appears twice,
// with a different inode each time, which is what makes the split visible.
func socketListeners(path string) ([]socketListener, error) {
	f, err := os.Open(procNetUnix)
	if err != nil {
		return nil, fmt.Errorf("read the kernel's socket table: %w", err)
	}
	defer func() { _ = f.Close() }()
	inodes, err := parseProcNetUnix(f, path)
	if err != nil {
		return nil, fmt.Errorf("read the kernel's socket table: %w", err)
	}
	holders, err := socketHolders(procRoot, inodes)
	if err != nil {
		return nil, err
	}
	out := make([]socketListener, 0, len(inodes))
	for _, ino := range inodes {
		l := socketListener{Inode: ino}
		for _, pid := range holders[ino] {
			h := socketHolder{PID: pid}
			if argv, err := readArgv(pid); err == nil {
				h.Describe = describeArgv(argv)
			}
			l.Holders = append(l.Holders, h)
		}
		out = append(out, l)
	}
	return out, nil
}

// serviceMainPIDTimeout bounds the question to the service manager. A wedged
// manager must not hold a diagnostic command that exists to explain why things
// are stuck.
const serviceMainPIDTimeout = 3 * time.Second

// serviceMainPID asks the service manager which process is the unit's main
// process. No service manager, no such unit, or an inactive unit reports no
// pid, which is not a disagreement.
func serviceMainPID(unit string) (int, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), serviceMainPIDTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "--user", "show", "--property", "MainPID", "--value", unit).Output()
	if err != nil {
		return 0, false
	}
	return parseMainPID(out)
}
