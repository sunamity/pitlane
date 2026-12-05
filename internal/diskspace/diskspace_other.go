//go:build !(linux || darwin || freebsd)

// Package diskspace measures the volume holding a directory.
package diskspace

import "errors"

// Of is not available on this platform.
func Of(string) (total, free int64, err error) {
	return 0, 0, errors.New("free space is not measured on this platform")
}
