package ipc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"time"
)

// providerEnvFilePattern names the one-shot env files, for os.CreateTemp and
// for the startup sweep.
const providerEnvFilePattern = "nightgauge-provider-env-*.json"

// writeProviderEnvFile writes env as a JSON object to a new file only this
// user can read (0600, created exclusively under a random name in
// os.TempDir()) and returns its path and a cleanup that removes it (#3856).
// The IPC runner sends the path to the extension, which reads and deletes
// the file; the key itself never travels in an IPC payload. Errors never
// carry the values.
func writeProviderEnvFile(env map[string]string) (string, func(), error) {
	if len(env) == 0 {
		return "", func() {}, fmt.Errorf("no provider env to write")
	}
	data, err := json.Marshal(env)
	if err != nil {
		return "", func() {}, fmt.Errorf("encode provider env: %w", err)
	}
	// CreateTemp opens with O_RDWR|O_CREATE|O_EXCL and mode 0600.
	f, err := os.CreateTemp("", providerEnvFilePattern)
	if err != nil {
		return "", func() {}, fmt.Errorf("create provider env file: %w", err)
	}
	path := f.Name()
	cleanup := func() {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("provider key: could not remove key file %s: %v", path, err)
		}
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("restrict provider env file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("write provider env file: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("close provider env file: %w", err)
	}
	return path, cleanup, nil
}

// sweepProviderEnvFiles removes the env files an earlier daemon left in dir
// (#4240). A file goes only when it is a regular file this user owns, last
// written more than minAge before now; a symlink is never followed or removed.
// Problems are logged and skipped, so a sweep never stops the daemon.
func sweepProviderEnvFiles(dir string, now time.Time, minAge time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("provider key: could not list %s for leftover key files: %v", dir, err)
		// ReadDir may still return the entries it read before the error.
	}
	for _, e := range entries {
		if ok, _ := filepath.Match(providerEnvFilePattern, e.Name()); !ok {
			continue
		}
		path := filepath.Join(dir, e.Name())
		info, err := os.Lstat(path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("provider key: could not check leftover key file %s: %v", path, err)
			}
			continue
		}
		if !info.Mode().IsRegular() || !ownedByCurrentUser(info) || now.Sub(info.ModTime()) <= minAge {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("provider key: could not remove leftover key file %s: %v", path, err)
			continue
		}
		log.Printf("provider key: removed leftover key file %s", path)
	}
}
