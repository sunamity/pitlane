package sched

import (
	"slices"
	"time"
)

// Shadow is the reservation that keeps backfill from starving the head job.
type Shadow struct {
	Head    Job    // the first job in serving order that fits no machine right now
	Machine string // the machine that will have room for it first
	// At is the shadow time: when Machine is predicted to have room for the head. Extra is the
	// room left there at that time once the head runs.
	At    time.Time
	Extra Resources
	// Fallback is the reserve_after rule, used when the running jobs' durations are unknown:
	// Machine takes nothing queued behind the head.
	Fallback bool
}

// Shadow returns the current reservation, if any.
func (s *State) Shadow() (Shadow, bool) {
	s.prepare()
	if s.shadow == nil {
		return Shadow{}, false
	}
	return *s.shadow, true
}

// overrunGrace is how far ahead a running job that has outlived every prediction is expected
// to end, and how soon a job being stopped (cancel, preemption) is.
const overrunGrace = 30 * time.Second

// predictEnd is when a running job is expected to end: start (its lease) + estimate; if it
// already ran longer, start + p90; past that, a short rolling extension (a quarter of the
// estimate, at least overrunGrace), never beyond its timeout. ok is false when the duration is
// unknown.
func (s *State) predictEnd(r Running) (time.Time, bool) {
	if r.PreemptFor != "" || r.Cancelling {
		return s.Now.Add(overrunGrace), true
	}
	if r.Est <= 0 {
		return time.Time{}, false
	}
	for _, d := range []time.Duration{r.Est, r.EstP90} {
		if e := r.Started.Add(d); d > 0 && e.After(s.Now) {
			return e, true
		}
	}
	e := s.Now.Add(max(overrunGrace, r.Est/4))
	if limit := r.Started.Add(r.Timeout); r.Timeout > 0 && limit.After(s.Now) && limit.Before(e) {
		e = limit
	}
	return e, true
}

// roomAt is when machine m is predicted to have room for j as its running jobs end, and the
// room left over then. ok is false if that depends on a job whose duration is unknown, or m
// could never fit j.
func (s *State) roomAt(m *Machine, j Job) (time.Time, Resources, bool) {
	if !s.everFits(m, j) {
		return time.Time{}, Resources{}, false
	}
	free := s.free(m)
	if fitsIn(free, j.Need) {
		return s.Now, free.sub(j.Need), true
	}
	type end struct {
		at   time.Time
		ok   bool
		need Resources
	}
	ends := make([]end, 0, len(m.Running))
	for _, r := range m.Running {
		at, ok := s.predictEnd(r)
		ends = append(ends, end{at, ok, r.Need})
	}
	slices.SortStableFunc(ends, func(a, b end) int {
		if a.ok != b.ok {
			if a.ok {
				return -1
			}
			return 1
		}
		return a.at.Compare(b.at)
	})
	c := s.capacity(m)
	usedCPU, usedMem := m.Used.CPUs, max(m.Used.Mem, m.ActualMem)
	for _, e := range ends {
		if !e.ok {
			return time.Time{}, Resources{}, false
		}
		usedCPU, usedMem = max(usedCPU-e.need.CPUs, 0), max(usedMem-e.need.Mem, 0)
		free := Resources{CPUs: c.CPUs - usedCPU, Mem: c.Mem - usedMem}
		if fitsIn(free, j.Need) {
			return e.at, free.sub(j.Need), true
		}
	}
	return time.Time{}, Resources{}, false
}

// computeShadow finds the head job and its shadow (EASY backfill). Without duration estimates
// for what the head waits on, it falls back to the reserve_after reservation.
func (s *State) computeShadow() *Shadow {
	if s.Policy.Backfill {
		for _, j := range s.order {
			if !s.classOpen(j.Class) || s.fitsSomewhere(j) {
				continue
			}
			var best *Shadow
			able := false
			for i := range s.Machines {
				m := &s.Machines[i]
				if !s.everFits(m, j) {
					continue
				}
				able = true
				at, extra, ok := s.roomAt(m, j)
				if ok && (best == nil || at.Before(best.At)) {
					best = &Shadow{Head: j, Machine: m.Name, At: at, Extra: extra}
				}
			}
			if !able {
				continue // no machine could ever run it: reserving would only idle capacity
			}
			if best != nil {
				return best
			}
			break // the head waits on unknown durations: fall back
		}
	}
	return s.reservation()
}

// fitsSomewhere reports whether some online machine could take j right now.
func (s *State) fitsSomewhere(j Job) bool {
	for i := range s.Machines {
		if m := &s.Machines[i]; m.Online && s.fits(m, j) {
			return true
		}
	}
	return false
}

// reservation is the reserve_after rule: the first job in serving order that has waited
// reserve_after, whose class limit is open, that fits no online machine now and that some
// online machine could fit once idle, reserves the one machine closest to fitting it
// (smallest relative shortfall; ties by name). That machine takes no job queued behind it.
func (s *State) reservation() *Shadow {
	after := s.Policy.ReserveAfter
	if after <= 0 {
		return nil
	}
	for _, j := range s.order {
		if j.Queued.IsZero() || s.Now.Sub(j.Queued) < after || !s.classOpen(j.Class) {
			continue
		}
		if s.fitsSomewhere(j) {
			return nil // a machine can take it now: nothing to reserve
		}
		holder, best := "", 0.0
		for i := range s.Machines {
			m := &s.Machines[i]
			if !s.everFits(m, j) {
				continue
			}
			short := shortfall(s.free(m), j.Need)
			if holder == "" || short < best {
				holder, best = m.Name, short
			}
		}
		if holder != "" {
			return &Shadow{Head: j, Machine: holder, Fallback: true}
		}
	}
	return nil
}

// shortfall is how far free is from need, as the larger relative gap of CPU and memory.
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
