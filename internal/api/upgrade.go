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

// BinaryFile is the pitlane binary for an OS and architecture (Go names) in a release.
func BinaryFile(goos, goarch string) string { return "pitlane-" + goos + "-" + goarch }

// Upgrade states, as an agent reports them (HostStats.Upgrade) and machines.list shows them.
const (
	UpgradeWaiting    = "waiting"    // another machine is upgrading; this one keeps taking jobs
	UpgradeDraining   = "draining"   // takes no new jobs; waits for its running ones
	UpgradeInstalling = "installing" // downloads and checks the new binary
	UpgradeFailed     = "failed"     // gave up on this version; takes jobs again
)

// AgentUpgrade tells an agent to upgrade to Version (StatsReply.Upgrade).
type AgentUpgrade struct {
	Version string `json:"version"`
}

// UpgradeStatus is an agent's report on an upgrade it was told about (HostStats.Upgrade).
type UpgradeStatus struct {
	Version string `json:"version"`
	State   string `json:"state"` // draining | installing | failed
	Error   string `json:"error,omitempty"`
}

// MachineUpgrade is where a machine is in the rollout of the server's release (machines.list).
type MachineUpgrade struct {
	Version string    `json:"version"` // the release it upgrades to
	State   string    `json:"state"`   // waiting | draining | installing | failed
	Error   string    `json:"error,omitempty"`
	Since   time.Time `json:"since"`
}

var versionCore = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)(-[0-9A-Za-z.]+)?(\+.*)?$`)

// CompareVersions compares two versions by their release number: -1 when a is older than b, 0
// when the same, 1 when newer; ok is false when either is not of the form v1.2.3. A pre-release
// (v1.2.3-rc.1) is older than its release; build metadata (v1.2.3+abc, a development build of
// v1.2.3) does not count, and any two pre-releases of one number compare by their text.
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
	case pa < pb:
		return -1, true
	}
	return 1, true
}
