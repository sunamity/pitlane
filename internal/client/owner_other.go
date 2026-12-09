//go:build windows

package client

import "os"

// checkOwner: Windows has no uid to check; the user's own cache directory is private by its ACLs.
func checkOwner(string, os.FileInfo) error { return nil }
