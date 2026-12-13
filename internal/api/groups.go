package api

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// Sharded jobs: a scope that declares shards fans one submission out into a group of shard jobs
// that run on different machines at once. Each shard is an ordinary job (scheduled, leased,
// logged and cancelled like any other) that runs the scope's command with its own PITLANE_SHARD.
const (
	EnvShard  = "PITLANE_SHARD"  // this shard, 1..PITLANE_SHARDS
	EnvShards = "PITLANE_SHARDS" // how many shards the run has
	// MaxShards is the most shards a run may have.
	MaxShards = 32
	// GroupIDPrefix starts every group id (job ids start with "j").
	GroupIDPrefix = "g"
)

// IsGroupID reports whether id names a group rather than a job.
func IsGroupID(id string) bool { return strings.HasPrefix(id, GroupIDPrefix) }

// Group is one submission of a sharded scope: the parent of its shard jobs. Its state is derived
// from them: it passes when every shard passed, and fails when any shard failed.
type Group struct {
	ID          string            `json:"id"`
	Org         string            `json:"org"`
	Project     string            `json:"project"`
	Scope       string            `json:"scope"`
	Commit      string            `json:"commit"`
	ProjectVer  int               `json:"project_version"`
	State       string            `json:"state"` // queued, running, passed, failed or cancelled
	Shards      int               `json:"shards"`
	Labels      map[string]string `json:"labels,omitempty"`
	Title       string            `json:"title,omitempty"`
	Description string            `json:"description,omitempty"`
	Branch      string            `json:"branch,omitempty"`
	Repo        string            `json:"repo,omitempty"`
	Priority    int               `json:"priority"`
	SubmittedBy string            `json:"submitted_by"`
	CreatedAt   time.Time         `json:"created_at"`
	StartedAt   *time.Time        `json:"started_at,omitempty"`
	FinishedAt  *time.Time        `json:"finished_at,omitempty"` // when the last shard ended; unset while one is active
	// Jobs are the shards in shard order, the latest job of each (a retried shard shows its
	// retry). Their logs and outputs are the jobs'.
	Jobs []Job `json:"jobs"`
	// Counts are the shards per state.
	Counts map[string]int `json:"counts"`
	Cached int            `json:"cached,omitempty"`
}

// RetryRequest is what groups.retry takes: one shard, or (0) every shard that did not pass.
type RetryRequest struct {
	Shard int `json:"shard,omitempty"`
}

// GroupState derives a group's state from the latest job of each of its shards (some may not
// exist yet: n is the shard count): queued while none started, running while any shard is
// active or some ended and others did not start, then failed when any shard failed, errored or
// was lost, cancelled when some were cancelled, else passed.
func GroupState(jobs []Job, n int) string {
	if len(jobs) < n {
		return StateQueued
	}
	active, started, cancelled, failed := false, false, false, false
	for _, j := range jobs {
		switch {
		case !Final(j.State):
			active = true
			started = started || j.State == StateRunning
		default:
			started = true
			failed = failed || Failed(j.State)
			cancelled = cancelled || j.State == StateCancelled || j.State == StateWithdrawn
		}
	}
	switch {
	case active && started:
		return StateRunning
	case active:
		return StateQueued
	case failed:
		return StateFailed
	case cancelled:
		return StateCancelled
	}
	return StatePassed
}

// GroupCounts counts shard jobs per state.
func GroupCounts(jobs []Job) map[string]int {
	c := map[string]int{}
	for _, j := range jobs {
		c[j.State]++
	}
	return c
}

// LatestShards keeps the newest job of each shard of one group, in shard order.
func LatestShards(jobs []Job) []Job {
	latest := map[int]Job{}
	for _, j := range jobs {
		if cur, ok := latest[j.Shard]; !ok || j.Seq > cur.Seq {
			latest[j.Shard] = j
		}
	}
	out := make([]Job, 0, len(latest))
	for _, j := range latest {
		out = append(out, j)
	}
	slices.SortFunc(out, func(a, b Job) int { return a.Shard - b.Shard })
	return out
}

// ShardLabel is "2/4", a shard's place in its group.
func (j Job) ShardLabel() string {
	if j.Shards == 0 {
		return ""
	}
	return strconv.Itoa(j.Shard) + "/" + strconv.Itoa(j.Shards)
}
