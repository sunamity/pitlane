//go:build linux || darwin || freebsd

package agent

import "syscall"

// diskSpace is the size of the volume holding dir and what an unprivileged user may still use.
func diskSpace(dir string) (total, free int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Blocks) * int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize), nil
}
