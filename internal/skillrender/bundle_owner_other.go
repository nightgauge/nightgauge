//go:build !unix

package skillrender

import "io/fs"

// bundleOwnerTrusted has no owner to compare on platforms without POSIX uids.
// Release archives target darwin and linux only; this keeps the package
// building elsewhere. On Windows Go reports every directory as 0o777, so the
// mode check refuses the tree beside the binary there and no bundle is used.
func bundleOwnerTrusted(fs.FileInfo) bool { return true }
