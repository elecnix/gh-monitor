//go:build !linux && !darwin

package orphan

// procParentOf is unavailable on this platform, so ResolveLauncher reports no
// resolution and the guard falls back to the immediate parent — the behaviour
// it had before wrappers were considered.
func procParentOf(int) (int, string, bool) { return 0, "", false }

// procArgsOf is unavailable here, so the walk cannot tell a one-shot shell
// from an interactive one and keeps the parent-pid behaviour.
func procArgsOf(int) (string, bool) { return "", false }
