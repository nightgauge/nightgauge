//go:build unix

package skillrender

import (
	"io/fs"
	"os"
	"syscall"
	"testing"
	"time"
)

type ownerInfo struct{ sys any }

func (ownerInfo) Name() string       { return "skills" }
func (ownerInfo) Size() int64        { return 0 }
func (ownerInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (ownerInfo) ModTime() time.Time { return time.Time{} }
func (ownerInfo) IsDir() bool        { return true }
func (o ownerInfo) Sys() any         { return o.sys }

// TestBundleOwnerTrusted is the owner half of the #3774 trust check: a tree
// owned by another user is refused even when its mode is private.
func TestBundleOwnerTrusted(t *testing.T) {
	self := uint32(os.Getuid())
	other := self + 1
	if other == 0 {
		other = 2
	}
	for _, tc := range []struct {
		name string
		sys  any
		want bool
	}{
		{"current user", &syscall.Stat_t{Uid: self}, true},
		{"root", &syscall.Stat_t{Uid: 0}, true},
		{"another user", &syscall.Stat_t{Uid: other}, false},
		{"no stat", nil, false},
	} {
		if got := bundleOwnerTrusted(ownerInfo{sys: tc.sys}); got != tc.want {
			t.Errorf("%s: bundleOwnerTrusted = %v, want %v", tc.name, got, tc.want)
		}
	}
}
