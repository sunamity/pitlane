//go:build windows

package vcs

import "os"

// checkTokenFile: Windows has no Unix mode bits or uid to check; its ACLs are left to the host.
func checkTokenFile(os.FileInfo, string) error { return nil }
