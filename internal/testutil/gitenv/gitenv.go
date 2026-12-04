// Package gitenv makes git in tests deterministic: no background auto-gc or maintenance, whose
// detached processes can still be writing when a test's TempDir is removed.
package gitenv

import (
	"os"
	"strconv"
)

var settings = [][2]string{
	{"gc.auto", "0"},
	{"gc.autoDetach", "false"},
	{"maintenance.auto", "false"},
	{"fetch.writeCommitGraph", "false"},
}

// Quiet sets GIT_CONFIG_* so every git process the tests (or the code under test) start inherits
// the settings above. Call it from TestMain before m.Run.
func Quiet() {
	n := 0
	if v, err := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT")); err == nil {
		n = v
	}
	for _, kv := range settings {
		os.Setenv("GIT_CONFIG_KEY_"+strconv.Itoa(n), kv[0])
		os.Setenv("GIT_CONFIG_VALUE_"+strconv.Itoa(n), kv[1])
		n++
	}
	os.Setenv("GIT_CONFIG_COUNT", strconv.Itoa(n))
}
