//go:build !windows

package client

import (
	"fmt"
	"os"
	"syscall"
)

// checkOwner refuses a directory another user owns: they could swap or read what is saved in it.
func checkOwner(path string, fi os.FileInfo) error {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s belongs to uid %d, not to you (uid %d)", path, st.Uid, os.Geteuid())
	}
	return nil
}
