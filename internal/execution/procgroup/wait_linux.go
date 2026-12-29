//go:build linux

package procgroup

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// waitLeaderExitNoReap blocks until the process pid has exited, leaving it a
// zombie: WNOWAIT keeps it unreaped, so its pid, and the process-group id it
// leads, cannot be handed to another process until cmd.Wait reaps it (#3303).
func waitLeaderExitNoReap(pid int) error {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return err
		}
	}
}

// killGroup SIGKILLs the group led by pid, an exited and unreaped leader. One
// kill is enough: Linux aborts a fork whose parent has a signal pending, so no
// child joins the group after it. Repeating it until it failed, as darwin
// does, would never end, because kill succeeds on a group of zombies.
func killGroup(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL) // ESRCH: the group is already empty
}
