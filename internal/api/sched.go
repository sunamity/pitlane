package api

// Smart scheduling: measured costs, learned estimates and preemption (architecture §3).

// StatePreempted is a report state, never a job state: a machine reports it after stopping a job
// the server asked it to preempt, and the server puts the job back in the queue.
const StatePreempted = "preempted"

// StateYielded is a report state, never a job state: a machine reports it after stopping a job
// because its owner paused it or its schedule window ended (availability.yaml), or before the
// command ran because it upgrades (YieldUpgrade), its release cannot build the job's image
// (YieldRelease) or it may not build and no builder did (YieldNoBuilder). The server puts the job
// back in the queue at once, and the attempt does not count against max_attempts.
const StateYielded = "yielded"

// YieldUpgrade is the reason of a yielded report from a machine that upgrades and cannot run the
// job before it does (its release may not build the job's image): requeued the same way. Any
// other reason is its owner's.
const YieldUpgrade = "upgrade"

// YieldRelease is the reason of a yielded report from a machine whose release may not build the
// job's image (the server answered base_mismatch). When an upgrade of the machine is coming, the
// server requeues the job and does not offer it to that machine again until it runs another
// release (the attempt does not count); otherwise it ends the attempt as an infrastructure error
// (another machine runs it, no quarantine strike). The server treats an error report after
// base_mismatch (agents from before YieldRelease, flagged infrastructure or not) the same way.
const YieldRelease = "release"

// YieldNoBuilder is the reason of a yielded report from a machine that may not build images
// (no cgroup_parent, no allow_unbounded_builds) and waited in vain for another machine to build
// the job's image, before the command ran. The server ends the attempt as an infrastructure error
// without a quarantine strike: another machine runs the job, up to infra_retries, and the job ends
// with an error when none other can. A Pitlane release changes every image key, so right after
// an upgrade such machines wait while the machines that build upgrade first.
const YieldNoBuilder = "nobuilder"

// EvJobPreempted is emitted when a preempted job is put back in the queue.
const EvJobPreempted = "job.preempted"

// StateOOM is a report state, never a job state: a container of the job was killed for memory
// at a hard limit below its declared one (memory_limit_factor). The server requeues the job at
// its declared memory (job.requeued, reason "oom"); the attempt does not count against
// max_attempts. A kill at the declared limit is reported as failed (exit 137, "out of memory").
const StateOOM = "oom"

// DefaultMemoryLimitFactor is the memory_limit_factor setting's default.
const DefaultMemoryLimitFactor = 1.5

// Resources is an amount of CPU (cores) and memory (bytes).
type Resources struct {
	CPUs   float64 `json:"cpus"`
	Memory int64   `json:"memory"`
}

// JobUsage is what a job actually used, measured by the machine from container stats sampled
// every 2 s, the job container and its services together (summed per sample). (Named JobUsage
// because Usage is the usage.report result.)
type JobUsage struct {
	PeakMemory int64   `json:"peak_memory"` // bytes, highest sample
	AvgCPUs    float64 `json:"avg_cpus"`    // cores, mean over the run
	P95CPUs    float64 `json:"p95_cpus"`    // cores, 95th percentile of samples
	DurationMs int64   `json:"duration_ms"` // wall time of the command
	Samples    int     `json:"samples"`
}

// Estimate is a cost learned from a scope's recent measured runs: memory from the runs that
// passed or failed, CPU and durations from the runs that passed.
type Estimate struct {
	CPUs        float64 `json:"cpus"`           // p75 of each passed run's p95 CPU (its average where no p95 was recorded)
	Memory      int64   `json:"memory"`         // p90 of peak memory (passed and failed runs) x memory_headroom
	DurationS   float64 `json:"duration_s"`     // p75 of wall time (passed runs)
	DurationP90 float64 `json:"duration_p90_s"` // p90 of wall time (backfill uses it)
	Samples     int     `json:"samples"`        // runs measured, passed or failed
	Passed      int     `json:"passed"`         // of which passed; the estimate is used from 3 on
}

// Profile is the learned usage of one project scope (and, for allow_command scopes, one command).
type Profile struct {
	Project     string    `json:"project"`
	Scope       string    `json:"scope"`
	CommandHash string    `json:"command_hash,omitempty"` // allow_command scopes: sha256 of the command, 12 hex digits
	Shards      int       `json:"shards,omitempty"`       // sharded runs: the profile of one shard of a run of this many
	Declared    Resources `json:"declared"`               // the job's declared cost with its services
	Estimate    Estimate  `json:"estimate"`
	// Active reports whether the estimate is used for scheduling (at least 3 passed runs).
	Active    bool      `json:"active"`
	SchedCost Resources `json:"sched_cost"` // what the scheduler counts now: min(declared, estimate), floored
}

// ProfileFilter selects profiles for profiles.list.
type ProfileFilter struct {
	Project string `json:"project,omitempty"`
}
