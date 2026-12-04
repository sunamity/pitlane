//go:build !(linux || darwin || freebsd)

package server

import "errors"

func freeBytes(string) (int64, error) {
	return 0, errors.New("free space is not measured on this platform")
}
