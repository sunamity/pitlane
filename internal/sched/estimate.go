package sched

import (
	"math"
	"slices"
	"time"
)

// Sample is one finished run of a scope as the machine measured it.
type Sample struct {
	PeakMem  int64   // bytes
	AvgCPUs  float64 // cores, mean over the run
	P95CPUs  float64 // cores, 95th percentile of the run's samples (0: not recorded, runs from before)
	Duration time.Duration
	// Failed runs (including those killed for memory at their declared limit) count for memory
	// only: what a run needed is as real when it failed, but a failure that stops early says
	// nothing about how long or how hard a passing run works.
	Failed bool
}

// Estimate is a learned cost: est_memory = p90(peak of every run) x headroom, est_cpu =
// p75(per-run p95 CPU of the passed runs), est_duration = p75 of the passed runs (DurationP90
// for conservative use). CPU learns from each run's busy level (its p95), not its average: a run
// with a long idle setup and busy bursts averages far below what it takes while it is busy, and
// jobs scheduled by their averages overload a machine when their bursts meet.
type Estimate struct {
	CPUs        float64
	Mem         int64
	Duration    time.Duration
	DurationP90 time.Duration
	Samples     int // runs memory is learned from, passed or failed
	Passed      int // runs CPU and duration are learned from
}

// CPUs is what the run is counted as taking: its p95 CPU, never below its average (the average
// alone for runs recorded before p95 was).
func (s Sample) CPUs() float64 { return max(s.P95CPUs, s.AvgCPUs) }

// MinSamples is how many passed runs a scope needs before its estimate is used.
const MinSamples = 3

// Floor is the least a job is ever counted as taking, however little it was measured to use.
var Floor = Resources{CPUs: 0.25, Mem: 128 << 20}

// Learn computes an estimate from samples (any order). It is used for scheduling only with at
// least MinSamples passed runs (see SchedCost).
func Learn(samples []Sample, headroom float64) Estimate {
	if len(samples) == 0 {
		return Estimate{}
	}
	headroom = max(headroom, 1)
	peaks := make([]float64, 0, len(samples))
	var cpus, durs []float64
	for _, s := range samples {
		peaks = append(peaks, float64(s.PeakMem))
		if !s.Failed {
			cpus, durs = append(cpus, s.CPUs()), append(durs, float64(s.Duration))
		}
	}
	return Estimate{
		CPUs:        Percentile(cpus, 75),
		Mem:         int64(math.Ceil(Percentile(peaks, 90) * headroom)),
		Duration:    time.Duration(Percentile(durs, 75)),
		DurationP90: time.Duration(Percentile(durs, 90)),
		Samples:     len(samples),
		Passed:      len(cpus),
	}
}

// Usable reports whether the estimate has enough passed runs to schedule by (every dimension
// needs some: CPU and duration learn from passed runs only).
func (e Estimate) Usable() bool { return e.Passed >= MinSamples }

// Percentile is the p-th percentile (0..100) of xs with linear interpolation between ranks.
// xs is not modified; an empty slice gives 0.
func Percentile(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	if len(s) == 1 {
		return s[0]
	}
	rank := p / 100 * float64(len(s)-1)
	lo := int(math.Floor(rank))
	hi := min(lo+1, len(s)-1)
	return s[lo] + (s[hi]-s[lo])*(rank-float64(lo))
}

// SchedCost is what the scheduler counts a job as taking: per dimension the smaller of the
// declared cost and the estimate, but at least Floor (and never more than declared). Without an
// estimate it is the declared cost.
func SchedCost(declared Resources, est *Estimate) Resources {
	if est == nil || !est.Usable() {
		return declared
	}
	return Resources{
		CPUs: min(declared.CPUs, max(est.CPUs, Floor.CPUs)),
		Mem:  min(declared.Mem, max(est.Mem, Floor.Mem)),
	}
}

// Decay weighs CPU-seconds recorded age ago by the half-life: 2^(-age/halflife).
func Decay(cpuSeconds float64, age, halflife time.Duration) float64 {
	if halflife <= 0 {
		return 0
	}
	if age < 0 {
		age = 0
	}
	return cpuSeconds * math.Exp2(-float64(age)/float64(halflife))
}

// Use is a running job's CPU use for fair share.
type Use struct {
	Key   string  // fairness key
	CPUs  float64 // scheduling cost
	Start time.Time
	Est   time.Duration // predicted duration; 0 = unknown
}

// FairUsage is each key's charge for its running jobs in CPU-seconds: each in full for the larger
// of its run so far and its predicted duration (defaultCharge if unknown), so a burst that just
// started already counts. Ended attempts are charged by the caller, decayed by the half-life
// since they ended (Decay).
func FairUsage(running []Use, now time.Time) map[string]float64 {
	out := map[string]float64{}
	for _, u := range running {
		out[u.Key] += u.CPUs * max(now.Sub(u.Start), chargeDur(u.Est)).Seconds()
	}
	return out
}
