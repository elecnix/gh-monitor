//go:build linux || darwin

package orphan

import "syscall"

// processAlive reports whether pid names a running process. Signal 0 performs
// the permission and existence checks without delivering anything; EPERM
// means the process exists and belongs to another user, which still counts as
// alive for the guard's question.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
