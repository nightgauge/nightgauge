//go:build windows

package main

import (
	"context"
	"errors"
)

// reexec is unsupported on Windows, which cannot replace a running process
// image: the controller raises the mismatch card and holds admission, and the
// operator restarts the daemon into the installed build.
func reexec(context.Context, string, []string) error {
	return errors.New("restarting in place is not supported on Windows; restart the daemon")
}
