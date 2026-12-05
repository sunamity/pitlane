//go:build !(linux || darwin || freebsd)

package agent

import "errors"

func diskSpace(string) (int64, int64, error) { return 0, 0, errors.ErrUnsupported }
