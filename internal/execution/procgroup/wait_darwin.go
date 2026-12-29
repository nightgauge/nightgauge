//go:build darwin

package procgroup

import (
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// darwinPPID is idtype_t P_PID from <sys/wait.h>; x/sys/unix does not export
// it, nor a Waitid wrapper, for darwin.
const darwinIDTypePID = 1

// waitLeaderExitNoReap blocks until the process pid has exited, leaving it a
// zombie: WNOWAIT keeps it unreaped, so its pid, and the process-group id it
// leads, cannot be handed to another process until cmd.Wait reaps it (#3303).
func waitLeaderExitNoReap(pid int) error {
	var info [128]byte // siginfo_t is 104 bytes on darwin
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, darwinIDTypePID, uintptr(pid),
			uintptr(unsafe.Pointer(&info[0])), uintptr(unix.WEXITED|unix.WNOWAIT), 0, 0)
		if errno != syscall.EINTR {
			if errno != 0 {
				return errno
			}
			return nil
		}
	}
}

// killGroupInterval and killGroupWindow pace and bound killGroup. The window
// is reached only by a member SIGKILL cannot end, such as one in an
// uninterruptible wait.
const (
	killGroupInterval = 2 * time.Millisecond
	killGroupWindow   = 5 * time.Second
)

// killGroup SIGKILLs the group led by pid, an exited and unreaped leader,
// until it has no live member. XNU lets a fork in flight finish after the
// parent is signalled, and the child joins the group without the signal, so
// one kill can miss it (#4529). The forking parent is itself a live member
// until its fork is done, so the loop cannot end before the child has joined.
// It ends on any error: EPERM means only zombies are left, the leader among
// them, and ESRCH that the group is empty.
func killGroup(pid int) {
	deadline := time.Now().Add(killGroupWindow)
	for syscall.Kill(-pid, syscall.SIGKILL) == nil && time.Now().Before(deadline) {
		time.Sleep(killGroupInterval)
	}
}
