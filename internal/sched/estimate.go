package sched

import (
	"math"
	"slices"
	"time"
)

// Sample is one successful run of a scope as the machine measured it.
type Sample struct {
	PeakMem  int64   // bytes
	AvgCPUs  float64 // cores
	Duration time.Duration
}

// Estimate is a learned cost: est_memory = p90(peak) x headroom, est_cpu = p75(avg CPU),
// est_duration = p75 (DurationP90 for conservative use).
type Estimate struct {
	CPUs        float64
	Mem         int64
	Duration    time.Duration
	DurationP90 time.Duration
	Samples     int
}

// MinSamples is how many runs a scope needs before its estimate is used.
const MinSamples = 3

// Floor is the least a job is ever counted as taking, however little it was measured to use.
var Floor = Resources{CPUs: 0.25, Mem: 128 << 20}

// Learn computes an estimate from samples (any order). ok is false with fewer than MinSamples.
func Learn(samples []Sample, headroom float64) (Estimate, bool) {
	e := Summarize(samples, headroom)
	return e, len(samples) >= MinSamples
}

// Summarize computes the estimate's numbers from any number of samples (zero for none).
func Summarize(samples []Sample, headroom float64) Estimate {
	if len(samples) == 0 {
		return Estimate{}
	}
	headroom = max(headroom, 1)
	peaks := make([]float64, len(samples))
	cpus := make([]float64, len(samples))
	durs := make([]float64, len(samples))
	for i, s := range samples {
		peaks[i], cpus[i], durs[i] = float64(s.PeakMem), s.AvgCPUs, float64(s.Duration)
	}
	return Estimate{
		CPUs:        Percentile(cpus, 75),
		Mem:         int64(math.Ceil(Percentile(peaks, 90) * headroom)),
		Duration:    time.Duration(Percentile(durs, 75)),
		DurationP90: time.Duration(Percentile(durs, 90)),
		Samples:     len(samples),
	}
}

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
	if est == nil || est.Samples < MinSamples {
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

// Use is one job's CPU use for fair share.
type Use struct {
	Key   string  // fairness key
	CPUs  float64 // scheduling cost
	Start time.Time
	End   time.Time     // zero while running
	Est   time.Duration // predicted duration of a running job; 0 = unknown
}

// FairUsage is each key's recent usage in CPU-seconds: finished jobs decayed by the half-life
// since they ended; running jobs charged in full for the larger of their run so far and their
// predicted duration (defaultCharge if unknown), so a burst that just started already counts.
func FairUsage(uses []Use, now time.Time, halflife time.Duration) map[string]float64 {
	out := map[string]float64{}
	for _, u := range uses {
		if u.End.IsZero() {
			d := u.Est
			if d <= 0 {
				d = defaultCharge
			}
			out[u.Key] += u.CPUs * max(now.Sub(u.Start), d).Seconds()
			continue
		}
		out[u.Key] += Decay(u.CPUs*u.End.Sub(u.Start).Seconds(), now.Sub(u.End), halflife)
	}
	return out
}
