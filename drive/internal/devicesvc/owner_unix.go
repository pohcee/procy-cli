//go:build !windows

package devicesvc

import (
	"io/fs"
	"syscall"
)

func fileOwner(st fs.FileInfo) int {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return int(s.Uid)
	}
	return -1
}

func windowsACLTrusted(string) error { return nil }
