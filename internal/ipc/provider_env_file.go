package ipc

import (
	"encoding/json"
	"fmt"
	"os"
)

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
	f, err := os.CreateTemp("", "nightgauge-provider-env-*.json")
	if err != nil {
		return "", func() {}, fmt.Errorf("create provider env file: %w", err)
	}
	path := f.Name()
	cleanup := func() { _ = os.Remove(path) }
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
