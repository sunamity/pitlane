package api

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ---- rolling agent upgrades ----
//
// The server's release files (pitlane release fetch, downloads_dir) carry a version (VersionFile).
// A machine whose agent runs an older release learns it from the answer to machine.stats
// (StatsReply.Upgrade), at most Settings.UpgradeParallel machines at a time: it takes no new jobs,
// lets its running jobs finish, downloads its platform's binary from the server, checks it
// against the release's signed SHA256SUMS, puts it in place of its own and starts it in its own
// process. The other machines keep taking jobs meanwhile.

// UpgradeRetry is how long after a failed upgrade a machine is asked to try that version again.
const UpgradeRetry = time.Hour

// VersionFile names the release version in downloads_dir, written by `pitlane release fetch`.
const VersionFile = "VERSION"

// Release files of earlier versions. `pitlane release fetch` keeps each release it fetched in
// downloads_dir/<version>/ and links the current one's files into downloads_dir itself (the
// names GET /dl/{file} serves, unchanged for the installer and for agents of every version);
// GET /dl/{version}/{file} serves a kept release's file, so an agent still on an earlier release
// during a rollout gets its own base image. It keeps the newest ReleaseKeepDefault releases
// (serve.yaml release_keep), the current one always.
const ReleaseKeepDefault = 3

// BinaryFile is the pitlane binary for an OS and architecture (Go names) in a release.
func BinaryFile(goos, goarch string) string { return "pitlane-" + goos + "-" + goarch }

// Upgrade states, as an agent reports them (HostStats.Upgrade) and machines.list shows them.
const (
	UpgradeWaiting     = "waiting"     // another machine is upgrading; this one keeps taking jobs
	UpgradeDownloading = "downloading" // fetches and checks the new binary; still takes jobs
	UpgradeDraining    = "draining"    // the binary is ready; takes no new jobs, waits for its running ones
	UpgradeInstalling  = "installing"  // swapped its binary and restarts; the rollout waits until it reports the new version
	UpgradeFailed      = "failed"      // gave up on this version; takes jobs again
)

// AgentUpgrade tells an agent to upgrade to Version (StatsReply.Upgrade).
type AgentUpgrade struct {
	Version string `json:"version"`
}

// UpgradeStatus is an agent's report on an upgrade it was told about (HostStats.Upgrade).
type UpgradeStatus struct {
	Version string `json:"version"`
	State   string `json:"state"` // downloading | draining | installing | failed
	Error   string `json:"error,omitempty"`
}

// MachineUpgrade is where a machine is in the rollout of the server's release (machines.list).
type MachineUpgrade struct {
	Version string    `json:"version"` // the release it upgrades to
	State   string    `json:"state"`   // waiting | downloading | draining | installing | failed
	Error   string    `json:"error,omitempty"`
	Since   time.Time `json:"since"`
}

var versionCore = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)(-[0-9A-Za-z.]+)?(\+.*)?$`)

// CompareVersions compares two versions by their release number: -1 when a is older than b, 0
// when the same, 1 when newer; ok is false when either is not of the form v1.2.3. A pre-release
// (v1.2.3-rc.1) is older than its release, and pre-releases compare as semver orders them
// (rc.9 before rc.10); build metadata (v1.2.3+abc, a development build of v1.2.3) does not count.
func CompareVersions(a, b string) (cmp int, ok bool) {
	ma, mb := versionCore.FindStringSubmatch(a), versionCore.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return 0, false
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(ma[i])
		y, _ := strconv.Atoi(mb[i])
		if x != y {
			if x < y {
				return -1, true
			}
			return 1, true
		}
	}
	pa, pb := strings.TrimPrefix(ma[4], "-"), strings.TrimPrefix(mb[4], "-")
	switch {
	case pa == pb:
		return 0, true
	case pa == "":
		return 1, true
	case pb == "":
		return -1, true
	}
	return comparePre(strings.Split(pa, "."), strings.Split(pb, ".")), true
}

// comparePre orders pre-release identifiers as semver does: numeric ones by value and below
// alphanumeric ones, others by text, a shorter list first when it is a prefix.
func comparePre(a, b []string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		x, xerr := strconv.Atoi(a[i])
		y, yerr := strconv.Atoi(b[i])
		switch {
		case xerr == nil && yerr == nil && x != y:
			if x < y {
				return -1
			}
			return 1
		case xerr == nil && yerr != nil:
			return -1
		case xerr != nil && yerr == nil:
			return 1
		case xerr != nil && a[i] != b[i]:
			return strings.Compare(a[i], b[i])
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}
