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
	Online bool // called in recently; only online machines hold a reservation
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
	Queued   time.Time // when it was submitted (for the starvation reservation)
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
// skipped so smaller jobs behind it can use the machine's remaining capacity (backfill).
func Pick(m Machine, queue []Job, running, limits map[string]int) (Job, bool) {
	return PickReserving(m, nil, queue, running, limits, time.Time{}, 0)
}

// PickReserving is Pick with a guard against starvation by backfill. Without it, a big job could
// wait forever while smaller jobs behind it keep every machine partly busy. The rule:
//
//   - The starving job is the first job in serving order that has been queued for at least
//     after, whose class limit is open, that fits no online machine right now, and that the whole budget
//     of at least one active, online machine (with its labels) could fit.
//   - Exactly one machine holds the reservation: among those that could fit it, the one closest
//     to fitting it now (smallest relative shortfall; ties by name).
//   - The holder takes no job queued behind the starving one. As its running jobs finish, its
//     free capacity grows until the starving job fits and it takes it. Jobs ahead of the
//     starving one (higher priority) and every other machine are unaffected.
//
// after <= 0 disables the reservation.
func PickReserving(m Machine, all []Machine, queue []Job, running, limits map[string]int, now time.Time, after time.Duration) (Job, bool) {
	ordered := append([]Job(nil), queue...)
	Order(ordered)
	res, holder, reserved := reservation(all, ordered, running, limits, now, after)
	holds := reserved && m.Name == holder
	for _, j := range ordered {
		if Eligible(m, j, running, limits) {
			return j, true
		}
		if holds && j.ID == res.ID {
			return Job{}, false // everything after this is queued behind the starving job
		}
	}
	return Job{}, false
}

// Reservation reports the starving job and the machine that holds the reservation for it (see
// PickReserving), if any. queue need not be ordered.
func Reservation(all []Machine, queue []Job, running, limits map[string]int, now time.Time, after time.Duration) (Job, string, bool) {
	ordered := append([]Job(nil), queue...)
	Order(ordered)
	return reservation(all, ordered, running, limits, now, after)
}

func reservation(all []Machine, ordered []Job, running, limits map[string]int, now time.Time, after time.Duration) (Job, string, bool) {
	if after <= 0 || len(all) == 0 {
		return Job{}, "", false
	}
	for _, j := range ordered {
		if j.Queued.IsZero() || now.Sub(j.Queued) < after || !ClassOpen(j.Class, running, limits) {
			continue
		}
		fitsNow := false
		holder, best := "", 0.0
		for _, m := range all {
			if m.Online && Fits(m, j) { // an offline machine with room takes nothing
				fitsNow = true
				break
			}
			if m.State != Active || !m.Online || !hasLabels(m.Labels, j.Requires) ||
				j.Need.CPUs > m.Budget.CPUs+cpuEpsilon || j.Need.Mem > m.Budget.Mem {
				continue
			}
			short := shortfall(m.Free(), j.Need)
			if holder == "" || short < best || (short == best && m.Name < holder) {
				holder, best = m.Name, short
			}
		}
		if fitsNow {
			return Job{}, "", false // a machine can take it now: nothing to reserve
		}
		if holder != "" {
			return j, holder, true
		}
		// No machine could ever fit it: reserving would only idle capacity; look further.
	}
	return Job{}, "", false
}

// shortfall is how far free is from need, as the larger relative gap of cpu and memory.
func shortfall(free, need Resources) float64 {
	var s float64
	if need.CPUs > 0 {
		s = max(s, (need.CPUs-free.CPUs)/need.CPUs)
	}
	if need.Mem > 0 {
		s = max(s, float64(need.Mem-free.Mem)/float64(need.Mem))
	}
	return max(s, 0)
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
