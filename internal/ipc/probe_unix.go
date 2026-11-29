//go:build unix

package ipc

import (
	"errors"
	"syscall"
)

// probeDead reports whether a failed liveness dial proves that no daemon
// serves the path, so the path may be reclaimed.
//
// Three failures prove it. ECONNREFUSED is the kernel's "nothing listens
// here", though on macOS a full accept queue also refuses a connect, which is
// why Listen still asks the owner record after a refusal. ENOTSOCK means the
// path is not even a socket, so no daemon can be behind it. ENOENT means it
// vanished between the stat and the dial.
//
// Silence proves nothing. A timeout, or the EAGAIN Linux answers when the
// accept queue is full, means a listener is there and the probe could not
// complete. Reading that as death is how a runtime copy bound the path a
// socket-activated daemon was serving (issue #250).
func probeDead(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ENOTSOCK) ||
		errors.Is(err, syscall.ENOENT)
}
