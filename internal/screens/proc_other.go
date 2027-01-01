//go:build !unix

package screens

import (
	"os"
	"os/exec"
)

// SetProcessGroup does nothing here.
func SetProcessGroup(cmd *exec.Cmd) {}

// KillProcessGroup kills cmd's process.
func KillProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		cmd.Process.Kill()
	}
}

// KillGroup kills process pgid.
func KillGroup(pgid int) {
	if p, err := os.FindProcess(pgid); err == nil && pgid > 1 {
		p.Kill()
	}
}

// LockDir does not lock here: one agent per work dir is the operator's to keep.
func LockDir(dir string) (unlock func(), err error) { return func() {}, nil }
