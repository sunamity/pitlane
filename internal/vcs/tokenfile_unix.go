//go:build !windows

package vcs

import (
	"fmt"
	"os"
	"syscall"
)

// checkTokenFile refuses a token file the group or others may read or write, or that another
// user than the server's owns: a token anyone on the host could read, or swap.
func checkTokenFile(fi os.FileInfo) error {
	if m := fi.Mode().Perm(); m&0o077 != 0 {
		return fmt.Errorf("github_token_file is open to the group or others (mode %04o): chmod 600 it", m)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("github_token_file belongs to uid %d, not to the server's user (uid %d): chown it", st.Uid, os.Geteuid())
	}
	return nil
}
