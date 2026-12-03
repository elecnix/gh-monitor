//go:build !linux && !darwin

package orphan

// processAlive is unknown on this platform. A live answer is the safe one:
// the walk cannot report LauncherGone here, so this is never consulted for a
// guard decision.
func processAlive(int) bool { return true }
