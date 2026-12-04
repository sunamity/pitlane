//go:build unix

package agent

import "syscall"

// oSafeOpen: never follow a final symlink, and never block opening a FIFO swapped in for a file.
const oSafeOpen = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
