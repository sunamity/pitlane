// Package sched is the pure matching logic of the scheduler: which queued job a machine may take.
// It knows nothing about storage; the store gathers the inputs inside its claim transaction.
package sched

import (
	"sort"
	"time"
)

// Machine states that matter here; anything but Active takes no new jobs.
const (
	Active   = "active"
	Draining = "draining"
	Paused   = "paused"
)

// Resources is an amount of CPU and memory (bytes).
type Resources struct {
	CPUs float64
	Mem  int64
}

// Machine is a machine's view at claim time: its budget and what its running jobs already use.
type Machine struct {
	Name   string
	State  string
	Budget Resources
	Used   Resources
	Labels []string
}

// Free is the capacity left for new jobs (never negative).
func (m Machine) Free() Resources {
	return Resources{CPUs: max(m.Budget.CPUs-m.Used.CPUs, 0), Mem: max(m.Budget.Mem-m.Used.Mem, 0)}
}

// Job is a queued job as the scheduler sees it.
type Job struct {
	ID       string
	Priority int
	Seq      int64
	Need     Resources
	Class    string
	Requires []string
}

// cpuEpsilon absorbs float rounding when fractional CPU costs add up exactly to the budget.
const cpuEpsilon = 1e-9

// Fits reports whether the machine can take the job right now, ignoring class limits.
func Fits(m Machine, j Job) bool {
	if m.State != Active {
		return false
	}
	free := m.Free()
	if j.Need.CPUs > free.CPUs+cpuEpsilon || j.Need.Mem > free.Mem {
		return false
	}
	return hasLabels(m.Labels, j.Requires)
}

// ClassOpen reports whether one more job of class may start given the running count per class.
// A class without a limit is unlimited; a limit of 0 holds the class entirely.
func ClassOpen(class string, running, limits map[string]int) bool {
	if class == "" {
		return true
	}
	limit, ok := limits[class]
	return !ok || running[class] < limit
}

// Eligible is Fits plus the global class limit: exactly the test Pick applies to each job.
func Eligible(m Machine, j Job, running, limits map[string]int) bool {
	return Fits(m, j) && ClassOpen(j.Class, running, limits)
}

// Order sorts jobs the way they are served: higher priority first, then FIFO by seq.
func Order(jobs []Job) {
	sort.SliceStable(jobs, func(a, b int) bool {
		if jobs[a].Priority != jobs[b].Priority {
			return jobs[a].Priority > jobs[b].Priority
		}
		return jobs[a].Seq < jobs[b].Seq
	})
}

// Pick returns the first job in serving order the machine may take. A job that does not fit is
// skipped so smaller jobs behind it can use the machine's remaining capacity.
func Pick(m Machine, queue []Job, running, limits map[string]int) (Job, bool) {
	ordered := append([]Job(nil), queue...)
	Order(ordered)
	for _, j := range ordered {
		if Eligible(m, j, running, limits) {
			return j, true
		}
	}
	return Job{}, false
}

// HeartbeatInterval is how often a machine should send log/heartbeat calls for a lease TTL.
func HeartbeatInterval(ttl time.Duration) time.Duration {
	return min(3*time.Second, ttl/6)
}

func hasLabels(have, need []string) bool {
	set := make(map[string]bool, len(have))
	for _, l := range have {
		set[l] = true
	}
	for _, l := range need {
		if !set[l] {
			return false
		}
	}
	return true
}
