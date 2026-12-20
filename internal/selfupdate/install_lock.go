package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nightgauge/nightgauge/internal/flock"
)

const (
	installLockName = ".nightgauge-install.lock"
	// installLockWait covers another daemon's download and extension install.
	installLockWait = downloadTimeout + extensionTimeout
	installLockPoll = time.Second
)

// lockInstall takes the machine's install lock, beside the CLI every daemon
// resolves. The kernel drops it with the process, so a crash leaves none.
func lockInstall(ctx context.Context, target string) (unlock func(), err error) {
	path := filepath.Join(filepath.Dir(target), installLockName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the install lock: %w", err)
	}
	release := func() { _ = f.Close() }
	deadline := time.Now().Add(installLockWait)
	for {
		err := flock.Exclusive(f, 0)
		switch {
		case err == nil, errors.Is(err, flock.ErrUnsupported):
			return release, nil
		case !errors.Is(err, flock.ErrWouldBlock):
			release()
			return nil, fmt.Errorf("take the install lock %s: %w", path, err)
		case time.Now().After(deadline):
			release()
			return nil, fmt.Errorf("another install has held %s for over %s", path, installLockWait)
		}
		select {
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		case <-time.After(installLockPoll):
		}
	}
}
