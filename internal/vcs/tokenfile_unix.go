//go:build !windows

package vcs

import (
	"fmt"
	"os"
	"syscall"
)

// checkTokenFile refuses a token file the group or others may read or write, or that another
// user than the server's owns: a token anyone on the host could read, or swap.
func checkTokenFile(fi os.FileInfo, setting string) error {
	if m := fi.Mode().Perm(); m&0o077 != 0 {
		return fmt.Errorf("%s is open to the group or others (mode %04o): chmod 600 it", setting, m)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s belongs to uid %d, not to the server's user (uid %d): chown it", setting, st.Uid, os.Geteuid())
	}
	return nil
}
