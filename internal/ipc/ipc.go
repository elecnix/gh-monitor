// Package ipc owns the daemon socket: where it lives, how to bind it, and how
// to wait for it to come up (issue #34).
//
// What travels over the socket is not this package's business. The daemon
// speaks the same protocol as any other out-of-process backend — see
// backend/remote — so a client attaches to it through the ordinary backend
// registry rather than through a second, parallel protocol.
package ipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"
)

// ErrLiveDaemon reports that a live daemon owns the socket. The daemon uses
// it to decide whether a start should attempt an upgrade handoff (issue
// #73) rather than fail.
var ErrLiveDaemon = errors.New("socket already in use by a live daemon")

// probeTimeout bounds the liveness dial in Listen. A daemon that does not
// answer is not one a starter can wait on.
const probeTimeout = 2 * time.Second

// probeDial is the liveness dial, a variable so a test can stand in a probe
// that times out without loading the machine.
var probeDial = net.DialTimeout

// DefaultSocketPath returns the daemon socket path. It honours
// $GH_MONITOR_SOCK, then $XDG_RUNTIME_DIR, then a per-user cache dir.
func DefaultSocketPath() string {
	if p := os.Getenv("GH_MONITOR_SOCK"); p != "" {
		return p
	}
	if runDir := os.Getenv("XDG_RUNTIME_DIR"); runDir != "" {
		return runDir + "/gh-monitor.sock"
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "gh-monitor", "daemon.sock")
}

// IsAbsent reports whether err indicates no daemon socket is present, so the
// client can fall back to in-process polling.
func IsAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}

// Listen creates and listens on the Unix socket at path. If a socket file
// already exists, it probes it before touching it, and reclaims the path only
// when that probe proves no daemon serves it (see probeDead): the connection
// was refused or found nothing at the path, and no live process recorded as
// owning the socket (see OwnerPath) is running.
//
// Everything else is a path that belongs to someone else, and Listen leaves it
// alone: a connection that succeeds, a probe that times out, a probe the
// kernel turned away because the accept queue is full. Reading that silence as
// proof of death is how a runtime copy bound the path a socket-activated
// daemon was serving (issue #250).
//
// The refusal names the pid it found or the error that proved nothing, so an
// operator can tell a daemon from an unrelated process that reused the
// recorded pid. This makes concurrent autostart spawners safe: at most one
// daemon binds the path.
func Listen(path string) (net.Listener, error) {
	if err := checkPathLen(path); err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err == nil {
		c, derr := probeDial("unix", path, probeTimeout)
		if derr == nil {
			_ = c.Close()
			return nil, fmt.Errorf("socket %s: %w", path, ErrLiveDaemon)
		}
		if !probeDead(derr) {
			return nil, fmt.Errorf("socket %s did not answer the liveness probe in a way that proves no daemon serves it (%v); leaving it alone (stop the daemon that serves it, or delete %s if you know it is dead): %w", path, derr, path, ErrLiveDaemon)
		}
		// A refused dial is also what a live daemon that is not accepting
		// gives on macOS, so the recorded owner decides: unlinking its socket
		// would strand it on a path nobody can reach.
		if pid, ok := liveOwnerPID(path); ok {
			return nil, fmt.Errorf("socket %s refused a connection but its recorded owner pid %d is still running (if that pid is not a gh-monitor daemon, delete %s): %w", path, pid, OwnerPath(path), ErrLiveDaemon)
		}
		// Stale socket from a crashed daemon — safe to reclaim.
		_ = os.Remove(path)
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create socket dir: %w", err)
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", path, err)
	}
	if err := ClaimOwner(path); err != nil {
		_ = l.Close()
		return nil, err
	}
	return l, nil
}

// checkPathLen refuses a socket path the platform cannot bind. Without it the
// failure is `bind: invalid argument`, which names neither the length nor the
// limit, and a long user name or a deep $XDG_RUNTIME_DIR produces exactly that
// on a machine where nothing is wrong with gh-monitor.
func checkPathLen(path string) error {
	if limit := maxPathLen(); len(path) >= limit {
		return fmt.Errorf("socket path is %d bytes, over this platform's limit of %d (including the terminating NUL): %s\nSet GH_MONITOR_SOCK to a shorter path, or point XDG_RUNTIME_DIR somewhere shorter",
			len(path), limit, path)
	}
	return nil
}

// Dial connects to a daemon socket with a short timeout. It returns an error
// satisfying errors.Is(os.ErrNotExist) when no socket is present, so callers
// can fall back to in-process polling.
func Dial(path string) (net.Conn, error) {
	if err := checkPathLen(path); err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		return nil, err // os.ErrNotExist when no daemon
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	return d.Dial("unix", path)
}

// WaitReady polls the socket until a connection succeeds, the timeout elapses,
// or ctx is cancelled. It is the companion to an autostart spawn: after a
// client forks a daemon it waits for the daemon to bind and accept.
func WaitReady(ctx context.Context, path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if c, err := Dial(path); err == nil {
			_ = c.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon socket %s did not come up within %s", path, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
