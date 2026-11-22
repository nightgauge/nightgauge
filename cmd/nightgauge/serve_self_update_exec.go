//go:build !windows

package main

import (
	"context"
	"os"
	"syscall"
)

// reexec replaces this process with cliPath and the same arguments. The
// process id and stdio survive, so the editor's pipe to the daemon stays
// connected; every descriptor Go opened is close-on-exec, which releases the
// scheduler lease for the new process to take. Returns only on failure.
func reexec(_ context.Context, cliPath string) error {
	args := append([]string{cliPath}, os.Args[1:]...)
	return syscall.Exec(cliPath, args, os.Environ())
}
