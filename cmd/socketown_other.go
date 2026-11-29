//go:build !linux

package cmd

// socketListeners cannot run where there is no /proc: the daemon's own report
// is the only ownership evidence here, and doctor says what is missing instead
// of reporting a healthy single owner.
func socketListeners(string) ([]socketListener, error) {
	return nil, errNoSocketScan
}

// serviceMainPID has no service manager to ask on this platform.
func serviceMainPID(string) (int, bool) {
	return 0, false
}
