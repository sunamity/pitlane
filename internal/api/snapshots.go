package api

import (
	"regexp"
	"strings"
	"time"
)

// Snapshot cache (architecture §4, Snapshots). A project may keep prepared state, e.g. a
// migrated and seeded database, as opaque tar files named by a content key the project computes
// itself. Jobs of a scope with `snapshots: read` (or write) see the entries for their machine's
// container platform in a read-only directory; only a trusted producer gets a private staging
// directory, and the server publishes what it leaves there only after the job (and its group)
// passed. A missing, corrupt or incompatible entry is a cache miss, never a failure.

// SnapshotSpec configures a project's snapshot cache (ProjectSpec.Snapshots).
type SnapshotSpec struct {
	// Name adds PITLANE_<NAME>_SNAPSHOT_READ and _WRITE to the job env, beside the generic
	// PITLANE_SNAPSHOT_READ and _WRITE. Letters, digits and underscores; optional.
	Name string `json:"name,omitempty" yaml:"name,omitempty"`
	// TrustedRef is the branch whose commits may write: the server asks the project's vcs whether
	// a job's commit is on it. Default: vcs.default_branch, else main.
	TrustedRef string `json:"trusted_ref,omitempty" yaml:"trusted_ref,omitempty"`
	// EntryMax is the largest entry (default 512MiB, at most SnapshotEntryLimit).
	EntryMax string `json:"entry_max,omitempty" yaml:"entry_max,omitempty"`
	// Keep is how many entries are kept per platform, newest first (default 2, at most 20).
	Keep int `json:"keep,omitempty" yaml:"keep,omitempty"`
	// TTL is how long an entry is kept after it was published (default 24h, 1h to 30d).
	TTL string `json:"ttl,omitempty" yaml:"ttl,omitempty"`
}

// Snapshot cache defaults and bounds.
const (
	DefaultSnapshotEntryMax = 512 << 20
	SnapshotEntryLimit      = 16 << 30
	DefaultSnapshotKeep     = 2
	MaxSnapshotKeep         = 20
	DefaultSnapshotTTL      = 24 * time.Hour
	MinSnapshotTTL          = time.Hour
	MaxSnapshotTTL          = 30 * 24 * time.Hour
	// MaxSnapshotCandidates is how many entries one job may leave for publishing.
	MaxSnapshotCandidates = 4
)

// Scope snapshot access (ScopeSpec.Snapshots).
const (
	SnapshotRead  = "read"
	SnapshotWrite = "write"
)

// Paths in the job container and env names.
const (
	SnapshotReadPath  = "/pitlane/snapshots"
	SnapshotWritePath = "/pitlane/snapshot-staging"
	EnvSnapshotRead   = "PITLANE_SNAPSHOT_READ"
	EnvSnapshotWrite  = "PITLANE_SNAPSHOT_WRITE"
	EnvImageDigest    = "PITLANE_IMAGE_DIGEST"
	// HeaderSHA256 carries an entry's digest on machine.snapshot_get.
	HeaderSHA256 = "X-Pitlane-SHA256"
)

var (
	snapshotKeyRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	snapshotNameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,31}$`)
)

// ValidSnapshotKey reports whether key is an entry key: 64 lowercase hex digits (a SHA-256 the
// project computes over its inputs). The entry is the file <key>.tar.
func ValidSnapshotKey(key string) bool { return snapshotKeyRE.MatchString(key) }

// SnapshotFile is the file name of an entry, and SnapshotKeyOf the key of such a name ("" for
// any other name).
func SnapshotFile(key string) string { return key + ".tar" }

func SnapshotKeyOf(name string) string {
	if k, ok := strings.CutSuffix(name, ".tar"); ok && ValidSnapshotKey(k) {
		return k
	}
	return ""
}

// ValidSnapshotName reports whether name may name a snapshot namespace (SnapshotSpec.Name).
func ValidSnapshotName(name string) bool { return snapshotNameRE.MatchString(name) }

// SnapshotEnvNames are the env names of the read and write directories: the generic ones, then
// those of the namespace's name, if any.
func SnapshotEnvNames(name string) (read, write []string) {
	read, write = []string{EnvSnapshotRead}, []string{EnvSnapshotWrite}
	if name != "" {
		n := strings.ToUpper(name)
		read = append(read, "PITLANE_"+n+"_SNAPSHOT_READ")
		write = append(write, "PITLANE_"+n+"_SNAPSHOT_WRITE")
	}
	return read, write
}

// JobSnapshots is a job's access to its project's snapshot cache, decided by the server when the
// job was submitted and frozen with the spec (JobSpec.Snapshots).
type JobSnapshots struct {
	Name string `json:"name,omitempty"` // SnapshotSpec.Name
	// Write is set for a trusted producer only: a scope with `snapshots: write`, a commit on the
	// trusted ref (or an explicit prime), and no env of the submission's own.
	Write bool `json:"write,omitempty"`
	// Why says why the job may or may not write, e.g. "commit on main" or "read only: not on main".
	Why      string `json:"why,omitempty"`
	EntryMax int64  `json:"entry_max"`
}

// SnapshotEntry is one published entry of a project's snapshot cache.
type SnapshotEntry struct {
	Key      string `json:"key"`
	Platform string `json:"platform"`
	Size     int64  `json:"size"`
	// SHA256 is the digest of the entry's bytes, recorded when it was uploaded; machines check it
	// on every download.
	SHA256    string    `json:"sha256"`
	Published time.Time `json:"published"`
	Job       string    `json:"job,omitempty"`    // the producer
	Commit    string    `json:"commit,omitempty"` // the producer's commit
}

// SnapshotListing is machine.snapshot_list: the published entries for one platform.
type SnapshotListing struct {
	Entries []SnapshotEntry `json:"entries"`
}

// SnapshotClaim is machine.snapshot_claim: whether this job is the producer of its group on its
// platform (one per group and platform, so shards do not all capture the same state).
type SnapshotClaim struct {
	Write bool   `json:"write"`
	Why   string `json:"why,omitempty"`
}

// SnapshotPutResult is machine.snapshot_put. Created is false when the key is published already.
type SnapshotPutResult struct {
	Created bool `json:"created"`
}

// SnapshotSummary is one project's snapshot cache on one platform (snapshots.list).
type SnapshotSummary struct {
	Project  string          `json:"project"`
	Platform string          `json:"platform"`
	Entries  []SnapshotEntry `json:"entries"`
	Bytes    int64           `json:"bytes"`
	Pending  int             `json:"pending"` // candidates waiting for their job or group
}

// SnapshotDeleteRequest is snapshots.delete: one key, one platform or the whole project.
type SnapshotDeleteRequest struct {
	Project  string `json:"project"`
	Platform string `json:"platform,omitempty"`
	Key      string `json:"key,omitempty"`
}

// SnapshotDeleteResult says how many entries snapshots.delete removed.
type SnapshotDeleteResult struct {
	Removed int `json:"removed"`
}
