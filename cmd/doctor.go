package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/elecnix/gh-monitor/internal/handoff"
	"github.com/elecnix/gh-monitor/internal/ipc"
	"github.com/elecnix/gh-monitor/internal/sdnotify"
)

// doctorMinAge is the default for --min-age: how old an unattached watcher
// must be before --reap will stop it. A watcher that has just launched has not
// attached yet; killing it would make `gh monitor doctor --reap` a race
// against every client starting up.
//
// It is only a default. The classification and the reaping must both use the
// operator's --min-age value, or a watcher would be called "just started" and
// then reaped, or reported as unattached and then spared, in the same run.
var doctorMinAge = 5 * time.Minute

// newDoctorCommand builds `gh monitor doctor`: it compares what the resident
// daemon is serving against what is actually running on this machine.
//
// The comparison is the point. A daemon's own log describes its own pollers,
// so a fleet of watchers that never attached to it — started by sessions that
// have since exited, or by an older build that fell back to polling in
// process — is invisible in every log gh-monitor writes. On this machine that
// invisibility cost two days and, at its peak, the whole GraphQL budget of
// forty-two pollers (issue #193).
func newDoctorCommand() *cobra.Command {
	var (
		socket string
		reap   bool
		minAge time.Duration
	)
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Compare what the daemon serves with what is actually running",
		Long: `Report the resident daemon and every gh-monitor process running on this
machine, and say which watchers are polling outside the daemon.

A watcher outside the daemon shares nothing: it does not appear in the
daemon's log, it is not slowed by broker coverage, and it keeps its own
GitHub polling budget. Enough of them exhaust the account's GraphQL quota and
break every other gh workflow that needs it.

  gh monitor doctor           report, and exit non-zero if a watcher polls alone
  gh monitor doctor --reap    also stop unattached watchers older than --min-age

The process scan needs Linux /proc; the daemon half works anywhere.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if socket == "" {
				socket = ipc.DefaultSocketPath()
			}
			out := cmd.OutOrStdout()
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}

			info, infoErr := handoffInfoFn(ctx, socket)
			switch {
			case infoErr == nil:
				_, _ = fmt.Fprintf(out, "daemon: pid %d serving %s (started %s)\n",
					info.PID, info.Socket, info.StartedAt.Format(time.RFC3339))
				features := []string{}
				if info.Supervised {
					features = append(features, "supervised")
				}
				if info.SocketActivated {
					features = append(features, "socket-activated")
				}
				if info.InvocationID != "" {
					features = append(features, "INVOCATION_ID "+info.InvocationID)
				}
				if len(features) > 0 {
					_, _ = fmt.Fprintf(out, "daemon: %s\n", strings.Join(features, ", "))
				}
				_, _ = fmt.Fprintf(out, "daemon: %d connected client(s)\n", len(info.Clients))
				for _, c := range info.Clients {
					_, _ = fmt.Fprintf(out, "  client pid %d: %s since %s\n",
						c.PID, describeTargets(c), c.Since.Format("15:04:05"))
				}
			case errors.Is(infoErr, handoff.ErrUnsupported):
				_, _ = fmt.Fprintf(out, "daemon: the resident daemon predates `daemon-info`, so its clients cannot be listed\n")
			default:
				// The probe's connection is closed either way: on success it is a
				// live daemon that did not answer, and holding the socket open for
				// the rest of the command would be a descriptor nobody owns.
				if probe, err := ipc.Dial(socket); err != nil {
					_, _ = fmt.Fprintf(out, "daemon: none listening on %s\n", socket)
				} else {
					_ = probe.Close()
					_, _ = fmt.Fprintf(out, "daemon: listening on %s but did not answer (%v)\n", socket, infoErr)
				}
			}
			// Only a daemon that answered can be compared: an unanswered
			// query leaves Info at its zero value, and warning from that would
			// mean "the daemon said nothing" was read as "the daemon is not
			// supervised".
			if infoErr == nil && sdnotify.Enabled() && !info.Supervised {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"warning: this shell has NOTIFY_SOCKET set but the resident daemon reports no service manager\n")
			}
			// Who serves the path is a second question from what the daemon
			// says it serves: a second daemon can bind the same path, and the
			// log of the daemon that answers describes only that one
			// (issue #250).
			splitErr := reportSocketOwnership(out, socket, info, infoErr)
			// The daemon's own broker connection, from the log it writes
			// (issue #223). A sub-daemon's connection is its own and is not
			// described here.
			printTransport(out, transportLogPath(), info, infoErr, doctorNow())

			procs, scanErr := scanWatchers()
			if scanErr != nil {
				_, _ = fmt.Fprintf(out, "processes: %v\n", scanErr)
				return splitErr
			}
			// The daemon's client list is the only evidence a watcher is
			// attached. Without it — no daemon, an old daemon, one that did not
			// answer — every watcher would look unattached, and --reap would
			// stop a healthy fleet. So the comparison, and the killing, need
			// an answer; their absence is reported, never guessed.
			attached := map[int]bool{}
			for _, c := range info.Clients {
				attached[c.PID] = true
			}

			// Identify the daemon by the pid it reported, not only by the
			// literal `daemon` token in its command line: a daemon launched in
			// another shape would otherwise be reported as an unattached
			// watcher and stopped by --reap.
			if infoErr == nil {
				for _, p := range procs {
					if p.PID == info.PID {
						procs = removeProc(procs, p.PID)
						break
					}
				}
			}

			var unlinked []watcherProcess
			_, _ = fmt.Fprintf(out, "processes: %d gh-monitor watcher(s) running\n", len(procs))
			for _, p := range procs {
				state := "attached to the daemon"
				switch {
				case attached[p.PID]:
				case infoErr != nil:
					// No client list to compare against, so this is unknown,
					// not unattached — and it is not reaped.
					state = "attached? the daemon did not report its clients"
				case p.Age < minAge:
					state = "just started (not attached yet)"
				default:
					state = "NOT ATTACHED — polling on its own"
					unlinked = append(unlinked, p)
				}
				_, _ = fmt.Fprintf(out, "  pid %d (%s): %s\n", p.PID, p.Age.Round(time.Second), state)
				_, _ = fmt.Fprintf(out, "    %s\n", p.Describe)
			}

			// Nothing to compare against is not the same as nothing wrong. A
			// silent daemon leaves every watcher unverified, and saying "ok"
			// from that would be the reassurance this command exists to
			// replace.
			if infoErr != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"cannot verify which watcher(s) the daemon serves (%v); nothing was stopped\n", infoErr)
				if len(procs) == 0 {
					return splitErr // no watchers to verify either: nothing left but the socket's ownership
				}
				return fmt.Errorf("%d watcher(s) could not be verified against the daemon", len(procs))
			}
			if len(unlinked) == 0 {
				// Every watcher attached is not a healthy fleet while two
				// daemons disagree about who serves the path: the watchers
				// attached to the daemon nobody reaches are not in this
				// daemon's client list, and the split error names it.
				if splitErr != nil {
					return splitErr
				}
				_, _ = fmt.Fprintln(out, "ok: every watcher is served by the daemon")
				return nil
			}
			if !reap {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"%d watcher(s) poll GitHub without the daemon; re-run with --reap to stop those older than %s\n",
					len(unlinked), minAge)
				return fmt.Errorf("%d watcher(s) are polling outside the daemon", len(unlinked))
			}
			reaped, failed, tooYoung, gone := 0, 0, 0, 0
			for _, p := range unlinked {
				if p.Age < minAge {
					tooYoung++
					continue
				}
				if p.Alive != nil && !p.Alive() {
					// The watcher exited between the scan and now, and its pid
					// may already belong to someone else.
					_, _ = fmt.Fprintf(out, "pid %d exited before it could be stopped\n", p.PID)
					gone++
					continue
				}
				if err := p.Stop(); err != nil {
					if errors.Is(err, errProcessGone) {
						_, _ = fmt.Fprintf(out, "pid %d exited before it could be stopped\n", p.PID)
						gone++
						continue
					}
					// A stop that fails is not a stop that came too early: the
					// age gate above already let this one through. Counting it
					// as "younger than --min-age" would send the operator back
					// to wait, when waiting is exactly what cannot help.
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "pid %d: %v\n", p.PID, err)
					failed++
					continue
				}
				_, _ = fmt.Fprintf(out, "stopped pid %d\n", p.PID)
				reaped++
			}
			_, _ = fmt.Fprintf(out, "reaped %d of %d unattached watcher(s)\n", reaped, len(unlinked))
			if gone > 0 {
				_, _ = fmt.Fprintf(out, "%d watcher(s) exited on their own before they could be stopped\n", gone)
			}
			if failed > 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"%d watcher(s) could not be stopped (see the errors above); they are still polling outside the daemon\n", failed)
			}
			if tooYoung > 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"%d watcher(s) are younger than %s, so re-run --reap once they are older\n", tooYoung, minAge)
			}
			if failed+tooYoung > 0 {
				return fmt.Errorf("%d watcher(s) are still polling outside the daemon", failed+tooYoung)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&socket, "socket", "", "Daemon Unix socket path (default: $GH_MONITOR_SOCK or $XDG_RUNTIME_DIR/gh-monitor.sock)")
	cmd.Flags().BoolVar(&reap, "reap", false, "Stop unattached watchers older than --min-age")
	cmd.Flags().DurationVar(&minAge, "min-age", doctorMinAge, "How old an unattached watcher must be before --reap stops it")
	return cmd
}

// reportSocketOwnership compares who is bound to the daemon socket with who
// the service manager says serves it, and returns an error naming the split.
//
// The comparison is the point: a daemon's own log describes its own pollers
// and its own transport, so a second daemon that bound the same path is
// invisible in every file gh-monitor writes. Only the kernel's socket table
// and the service manager's main pid can disagree with each other out loud
// (issue #250).
func reportSocketOwnership(out io.Writer, socket string, info handoff.DaemonInfo, infoErr error) error {
	listeners, scanErr := socketListenersFn(socket)
	mainPID, mainOK := serviceMainPIDFn(daemonServiceUnit)
	if scanErr != nil {
		_, _ = fmt.Fprintf(out, "socket: %v\n", scanErr)
		return nil
	}
	mainPIDSay := "no service manager names a main process for " + daemonServiceUnit
	if mainOK {
		mainPIDSay = fmt.Sprintf("%s MainPID %d", daemonServiceUnit, mainPID)
	}
	daemonPID := 0
	if infoErr == nil {
		daemonPID = info.PID
	}
	v := judgeSocketOwnership(listeners, mainPID, daemonPID)
	if len(listeners) == 0 && infoErr == nil {
		// The daemon answered over this path, so a listening socket is there;
		// finding none means the scan could not see it, which is not a
		// healthy owner either.
		_, _ = fmt.Fprintf(out, "socket: the daemon answered on %s but no listening socket at that path could be listed\n", socket)
		return nil
	}
	if len(listeners) > 0 {
		_, _ = fmt.Fprintf(out, "socket: %d listening socket(s) bound to %s\n", len(listeners), socket)
		for _, line := range v.detail {
			_, _ = fmt.Fprintf(out, "socket:   %s\n", line)
		}
	}
	_, _ = fmt.Fprintf(out, "socket: %s\n", mainPIDSay)
	if v.note != "" {
		_, _ = fmt.Fprintf(out, "socket: %s\n", v.note)
	}
	if v.split == "" {
		return nil
	}
	_, _ = fmt.Fprintf(out, "socket: SPLIT: %s\n", v.split)
	_, _ = fmt.Fprintf(out, "socket: recover in this order: systemctl --user stop %s; stop the extra daemon by pid; systemctl --user start gh-monitor.socket; systemctl --user start %s (README, 'When two daemons hold the path')\n", daemonServiceUnit, daemonServiceUnit)
	return fmt.Errorf("the daemon socket %s has split ownership: %s", socket, v.split)
}

// socketListenersFn lists the sockets bound to a path. A variable so a test
// can describe a split without a second listener on this machine.
var socketListenersFn = socketListeners

// serviceMainPIDFn asks the service manager for the unit's main process. A
// variable so a test can stand in a service manager.
var serviceMainPIDFn = serviceMainPID

// errProcessGone reports that the process a scan saw is no longer there under
// that pid, so a signal must not be sent to whatever now holds it.
var errProcessGone = errors.New("process exited before it could be stopped")

// removeProc drops the process with pid from procs.
func removeProc(procs []watcherProcess, pid int) []watcherProcess {
	out := procs[:0]
	for _, p := range procs {
		if p.PID != pid {
			out = append(out, p)
		}
	}
	return out
}

// describeTargets renders what a connected client asked for.
func describeTargets(c handoff.ClientInfo) string {
	if len(c.Targets) == 0 {
		return "(probing)"
	}
	parts := make([]string, 0, len(c.Targets))
	for _, t := range c.Targets {
		if t.Number > 0 {
			parts = append(parts, fmt.Sprintf("%s/%s#%d", t.Owner, t.Repo, t.Number))
		} else {
			parts = append(parts, fmt.Sprintf("%s/%s", t.Owner, t.Repo))
		}
	}
	if !c.Watch {
		parts = append(parts, "(read)")
	}
	return strings.Join(parts, ", ")
}

// watcherProcess is one gh-monitor process found on the machine.
type watcherProcess struct {
	PID      int
	Age      time.Duration
	Describe string
	// Alive reports whether this is still the process the scan saw. A pid can
	// be recycled between the scan and the signal, and --reap must never kill
	// an innocent process that inherited the number (nil means "assume alive",
	// which is what a test that fabricates a process wants).
	Alive func() bool
	// Stop terminates the process; a field rather than a call so tests need no
	// real signals.
	Stop func() error
}

// handoffInfoFn asks the resident daemon to describe itself. A variable so a
// test can describe a daemon without one running.
var handoffInfoFn = handoff.Info

// scanWatchers lists the gh-monitor watcher processes running on this
// machine. It is a variable so a test can describe a fleet without one.
var scanWatchers = func() ([]watcherProcess, error) {
	return listWatchers(os.Getpid())
}
