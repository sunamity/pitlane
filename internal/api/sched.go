package api

// Smart scheduling: measured costs, learned estimates and preemption (architecture §3).

// StatePreempted is a report state, never a job state: a machine reports it after stopping a job
// the server asked it to preempt, and the server puts the job back in the queue.
const StatePreempted = "preempted"

// EvJobPreempted is emitted when a preempted job is put back in the queue.
const EvJobPreempted = "job.preempted"

// Resources is an amount of CPU (cores) and memory (bytes).
type Resources struct {
	CPUs   float64 `json:"cpus"`
	Memory int64   `json:"memory"`
}

// JobUsage is what a job actually used, measured by the machine from container stats sampled
// every 2 s. The top-level numbers cover the job container and its services together (summed per
// sample); Services has each service on its own. (Named JobUsage because Usage is the
// usage.report result.)
type JobUsage struct {
	PeakMemory int64               `json:"peak_memory"` // bytes, highest sample
	AvgCPUs    float64             `json:"avg_cpus"`    // cores, mean over the run
	P95CPUs    float64             `json:"p95_cpus"`    // cores, 95th percentile of samples
	DurationMs int64               `json:"duration_ms"` // wall time of the command
	Samples    int                 `json:"samples"`
	Services   map[string]JobUsage `json:"services,omitempty"`
}

// Estimate is a cost learned from a scope's recent successful runs.
type Estimate struct {
	CPUs        float64 `json:"cpus"`           // p75 of average CPU
	Memory      int64   `json:"memory"`         // p90 of peak memory x memory_headroom
	DurationS   float64 `json:"duration_s"`     // p75 of wall time
	DurationP90 float64 `json:"duration_p90_s"` // p90 of wall time (backfill uses it)
	Samples     int     `json:"samples"`
}

// Profile is the learned usage of one project scope (and, for allow_command scopes, one command).
type Profile struct {
	Project     string    `json:"project"`
	Scope       string    `json:"scope"`
	CommandHash string    `json:"command_hash,omitempty"` // allow_command scopes: sha256 of the command, 12 hex digits
	Declared    Resources `json:"declared"`               // the job's declared cost with its services
	Estimate    Estimate  `json:"estimate"`
	// Active reports whether the estimate is used for scheduling (at least 3 samples).
	Active    bool      `json:"active"`
	SchedCost Resources `json:"sched_cost"` // what the scheduler counts now: min(declared, estimate), floored
}

// ProfileFilter selects profiles for profiles.list.
type ProfileFilter struct {
	Project string `json:"project,omitempty"`
}
