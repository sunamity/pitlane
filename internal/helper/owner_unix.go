//go:build unix

package helper

import (
	"io/fs"
	"syscall"
)

// ownerOf is the uid owning fi (-1 when unknown).
func ownerOf(fi fs.FileInfo) int {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid)
	}
	return -1
}
