//go:build !unix

package ipc

import "io/fs"

// ownedByCurrentUser has no portable owner check off Unix, so no file counts as
// ours and the startup sweep keeps every one.
func ownedByCurrentUser(fs.FileInfo) bool { return false }
