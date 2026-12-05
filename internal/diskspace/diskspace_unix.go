//go:build linux || darwin || freebsd

// Package diskspace measures the volume holding a directory.
package diskspace

import "syscall"

// Of returns the size of the volume holding dir and what an unprivileged user may still use
// of it, in bytes.
func Of(dir string) (total, free int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Blocks) * int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize), nil
}
