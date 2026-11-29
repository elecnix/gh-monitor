//go:build windows

package ipc

import (
	"errors"
	"syscall"
)

// wsaeconnrefused is WSAECONNREFUSED, which Windows returns for a connection
// to a socket nobody listens on. It is not the value of syscall.ECONNREFUSED
// on this platform, so it has to be named by its own number.
const wsaeconnrefused = 10061

// probeDead reports whether a failed liveness dial proves that nothing
// listens on the path, so it may be reclaimed. Everything else — a timeout
// above all — leaves the path to whoever is serving it.
func probeDead(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && errno == wsaeconnrefused
}
