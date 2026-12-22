//go:build unix

package ipc

import (
	"io/fs"
	"os"
	"syscall"
	"testing"
)

type ownerInfo struct {
	fs.FileInfo
	sys any
}

func (i ownerInfo) Sys() any { return i.sys }

func TestOwnedByCurrentUser(t *testing.T) {
	me := uint32(os.Getuid())
	for _, c := range []struct {
		name string
		sys  any
		want bool
	}{
		{"mine", &syscall.Stat_t{Uid: me}, true},
		{"another user's", &syscall.Stat_t{Uid: me + 1}, false},
		{"unknown owner", nil, false},
	} {
		if got := ownedByCurrentUser(ownerInfo{sys: c.sys}); got != c.want {
			t.Errorf("%s: ownedByCurrentUser = %v, want %v", c.name, got, c.want)
		}
	}
}
