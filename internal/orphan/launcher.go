// Seeing past the launcher's wrappers.
//
// The guard reports a launcher's exit by watching the parent pid. That works
// when the launcher is the process that forked the watch — but `gh monitor`
// is normally started by the gh CLI, which forks the extension binary and
// *waits* for it. The watch's parent is then `gh`, and `gh` is what gets
// reparented when the session that started it exits: the watch's own parent
// never changes, so the guard never fires (issue #193). Two hundred leaked
// pollers over a weekend came from exactly that shape.
//
// So the baseline is not the parent but the first *non-wrapper* ancestor: the
// shell, editor, or agent that actually asked for the watch.
//
// When that ancestor has already exited, the OS has adopted the wrapper: the
// walk ends at the system init (pid 1: init, systemd or launchd). Init never
// exits, so a guard that waited for it to change would wait forever. Seven
// watches of that shape, up to four days old, were found polling on one
// machine. The walk therefore reports LauncherGone when the chain ends at the
// system init, and the guard fires on it. Inside a container, pid 1 is
// whatever started the watch: the entrypoint shell or agent, or tini under
// `docker run --init`, which spawns the command itself. That pid 1 is a live
// launcher, and its exit ends the whole pid namespace, so nothing is leaked
// by waiting on it. Only the system init names count as gone.

package orphan

import "strings"

// LauncherGone is what ResolveLauncher reports when the chain ends at init:
// the process that asked for the watch has already exited.
const LauncherGone = -1

// initPID is the pid the OS reparents an orphan to.
const initPID = 1

// maxLauncherHops bounds the walk up the process tree. A wrapper chain longer
// than this is not a launcher worth following, and an unbounded walk on a
// corrupt or racing /proc can loop.
const maxLauncherHops = 4

// ParentFunc reports a process's parent pid and its command name. It returns
// ok=false when the process cannot be inspected.
type ParentFunc func(pid int) (ppid int, comm string, ok bool)

// ResolveLauncher walks up from pid past wrapper processes and returns the pid
// whose exit means the watch's launcher is gone.
//
// A wrapper is a process that exists only to run the watch — today, the gh
// CLI. Anything else is treated as the launcher, so a direct invocation from a
// shell resolves to the shell on the first hop, exactly as before. A chain
// that ends at pid 1 resolves to LauncherGone when pid 1 is the system init,
// or cannot be inspected at all: the process that asked for the watch is
// already gone. A pid 1 with any other name is a container's pid 1 and
// resolves as a live launcher.
func ResolveLauncher(pid int, parentOf ParentFunc) int {
	if parentOf == nil {
		return 0
	}
	cur := pid
	for hop := 0; hop < maxLauncherHops; hop++ {
		ppid, _, ok := parentOf(cur)
		if !ok || ppid <= 0 {
			return 0
		}
		// The wrapper test asks about the parent's own command name: the
		// watch's own name says nothing about what started it.
		_, parentComm, pok := parentOf(ppid)
		if ppid == initPID && (!pok || isInit(parentComm)) {
			return LauncherGone
		}
		if !pok || !isWrapper(parentComm) {
			return ppid
		}
		cur = ppid
	}
	return 0
}

// isWrapper reports whether comm names a process that forks the watch and
// waits for it, so its own exit is the launcher's exit.
func isWrapper(comm string) bool {
	switch comm {
	case "gh":
		return true
	}
	return false
}

// isInit reports whether comm names the system init: the process that adopts
// orphans and never exits. Container inits such as tini are left out on
// purpose: under `docker run --init` tini spawns the watch itself, so it is
// the launcher, not an adopter.
func isInit(comm string) bool {
	switch comm {
	case "init", "systemd", "launchd":
		return true
	}
	return false
}

// ArgsFunc reports a process's full command line, argv joined by spaces.
type ArgsFunc func(pid int) (args string, ok bool)

// ResolveLauncherArgs is ResolveLauncher with the command lines available, so
// a shell that ran one command and exited is a wrapper like `gh` rather than
// the launcher. It exists for the coding-agent shape: every Bash tool call
// runs through a short-lived `zsh -c`, and a watch that call leaves in the
// background must outlive it.
func ResolveLauncherArgs(pid int, parentOf ParentFunc, argsOf ArgsFunc) int {
	if parentOf == nil {
		return 0
	}
	cur := pid
	for hop := 0; hop < maxLauncherHops; hop++ {
		ppid, _, ok := parentOf(cur)
		if !ok || ppid <= 0 {
			return 0
		}
		_, parentComm, pok := parentOf(ppid)
		if ppid == initPID && (!pok || isInit(parentComm)) {
			return LauncherGone
		}
		if !pok {
			return ppid
		}
		if isWrapper(parentComm) {
			cur = ppid
			continue
		}
		if isShell(parentComm) && argsOf != nil {
			if args, aok := argsOf(ppid); aok && oneShotShell(args) {
				cur = ppid
				continue
			}
		}
		return ppid
	}
	return 0
}

// isShell reports whether comm names a command shell.
func isShell(comm string) bool {
	switch comm {
	case "zsh", "bash", "sh", "dash", "ksh", "mksh":
		return true
	}
	return false
}

// oneShotShell reports whether a shell was invoked to run one command, as
// `zsh -c …` is. Such a shell exists only for that command: when it exits, it
// is the command that ended, not the session that asked for it.
func oneShotShell(args string) bool {
	for _, field := range strings.Fields(args) {
		if field == "-c" {
			return true
		}
		if strings.HasPrefix(field, "-") && !strings.HasPrefix(field, "--") &&
			strings.ContainsRune(field, 'c') && !strings.HasPrefix(field, "-s") {
			return true
		}
	}
	return false
}
