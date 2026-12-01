//go:build unix

package skillrender

import (
	"io/fs"
	"os"
	"syscall"
)

// bundleOwnerTrusted reports whether info belongs to the current user or to
// root. Any other owner could rewrite the bundled skills under the agent.
func bundleOwnerTrusted(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Uid == 0 || int(st.Uid) == os.Getuid()
}
