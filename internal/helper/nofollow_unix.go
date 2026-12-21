//go:build unix

package helper

import "syscall"

// oNoFollow: never follow a final symlink, and never block opening a FIFO swapped in for a file.
const oNoFollow = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
