// Package dockertest gates tests that need a Docker daemon. They run only against a daemon named
// explicitly in PITLANE_TEST_DOCKER_HOST, never one found by default discovery, so a test run on
// a developer machine cannot create or remove anything on a shared engine by accident.
package dockertest

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
)

// Env names the daemon Docker tests may use, e.g. unix:///path/to/sandbox.sock.
const Env = "PITLANE_TEST_DOCKER_HOST"

// Host returns the daemon to test against and points DOCKER_HOST (for the client and any docker
// CLI the test runs) at it, or skips the test when none was named or -short is set.
func Host(t testing.TB) string {
	t.Helper()
	if testing.Short() {
		t.Skip("-short: skipping a Docker test")
	}
	host := os.Getenv(Env)
	if host == "" {
		t.Skipf("set %s to run Docker tests against a dedicated daemon (never a shared engine)", Env)
	}
	t.Setenv("DOCKER_HOST", host)
	return host
}

// Suffix is a random hex string for the names and labels a test gives Docker objects, so test
// runs that share a daemon never use the same ones.
func Suffix() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}
