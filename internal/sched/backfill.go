package sched

import (
	"slices"
	"time"
)

// Room is the capacity left after placing a job, including whether another slot is open.
type Room struct {
	Resources
	Slot bool
}

// Shadow is the reservation that keeps backfill from starving the head job.
type Shadow struct {
	Head    Job    // the first job in serving order that fits no machine right now
	Machine string // the machine that will have room for it first
	// At is the shadow time: when Machine is predicted to have room for the head. Extra is the
	// room left there at that time once the head runs.
	At    time.Time
	Extra Room
	// Fallback is the reserve_after rule, used when what the head waits on has no predicted end
	// (no estimate and no timeout): Machine takes nothing queued behind the head.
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
// estimate, at least overrunGrace), never beyond its timeout. Without an estimate it is bounded
// by its timeout. ok is false when neither is known.
func (s *State) predictEnd(r Running) (time.Time, bool) {
	grace := s.Now.Add(overrunGrace)
	if r.Stop.Reason != "" {
		return grace, true
	}
	limit := r.Started.Add(r.Timeout)
	if r.Est <= 0 {
		if r.Timeout <= 0 {
			return time.Time{}, false
		}
		return later(limit, grace), true
	}
	for _, d := range []time.Duration{r.Est, r.EstP90} {
		if e := r.Started.Add(d); d > 0 && e.After(s.Now) {
			return e, true
		}
	}
	e := s.Now.Add(max(overrunGrace, r.Est/4))
	if r.Timeout > 0 && limit.After(s.Now) && limit.Before(e) {
		e = limit
	}
	return e, true
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// release is a running (or, in a prediction, a planned) job's end and what it frees then.
type release struct {
	at    time.Time
	ok    bool // false: the end is unknown
	holds Resources
}

// releaseOrder sorts known ends first, earliest first.
func releaseOrder(a, b release) int {
	if a.ok != b.ok {
		if a.ok {
			return -1
		}
		return 1
	}
	return a.at.Compare(b.at)
}

// releases is what m's running jobs free as they end, in releaseOrder.
func (s *State) releases(m *Machine) []release {
	out := make([]release, 0, len(m.Running))
	for _, r := range m.Running {
		at, ok := s.predictEnd(r)
		out = append(out, release{at, ok, r.holds()})
	}
	slices.SortStableFunc(out, releaseOrder)
	return out
}

// roomAt is the one capacity accounting of the scheduler: when machine m, holding used now and
// freeing rel (in releaseOrder) over time, has room for need, and the room left over then. ok is
// false if that depends on an end that is unknown, or it never has room. The host's memory
// counts too (roomFor), in the room left over as well.
func (s *State) roomAt(m *Machine, used Resources, rel []release, need Resources) (time.Time, Room, bool) {
	// Each running or planned job has one release, even when its end is unknown.
	running := len(rel)
	left := func(used Resources) Room {
		x := s.capacity(m).sub(used).sub(need)
		if room, ok := s.hostRoom(m); ok {
			x.Mem = min(x.Mem, room-(used.Mem-m.Used.Mem)-need.Mem)
		}
		return Room{Resources: x, Slot: m.hasSlot(running + 1)}
	}
	if s.roomFor(m, running, used, need) {
		return s.Now, left(used), true
	}
	for _, r := range rel {
		if !r.ok {
			break
		}
		running--
		used = used.sub(r.holds)
		if s.roomFor(m, running, used, need) {
			return later(r.at, s.Now), left(used), true
		}
	}
	return time.Time{}, Room{}, false
}

// current is what each machine (by index) holds now and frees over time.
func (s *State) current() ([]Resources, [][]release) {
	used := make([]Resources, len(s.Machines))
	rel := make([][]release, len(s.Machines))
	for k := range s.Machines {
		used[k], rel[k] = s.Machines[k].Used, s.releases(&s.Machines[k])
	}
	return used, rel
}

// soonest is the machine (index into Machines) predicted to have room for j first, given what
// each holds (used) and frees over time (rel), when, and the room left there then; k is -1 when
// no end it would wait on is known. able reports whether any machine could ever fit j.
func (s *State) soonest(j Job, used []Resources, rel [][]release) (k int, at time.Time, extra Room, able bool) {
	k = -1
	for n := range s.Machines {
		m := &s.Machines[n]
		if !s.everFits(m, j) {
			continue
		}
		able = true
		if !s.classOpenOn(m, j.Class) {
			continue // at its class limit now; when that frees is not predicted
		}
		if t, x, ok := s.roomAt(m, used[n], rel[n], j.Need); ok && (k < 0 || t.Before(at)) {
			k, at, extra = n, t, x
		}
	}
	return k, at, extra, able
}

// computeShadow finds the head job and its shadow (EASY backfill). If what the head waits on
// has no predicted end, it falls back to the reserve_after reservation. A job that only the
// hosts' other work keeps out (its budget fits some machine now) is no head and reserves
// nothing: when that work frees memory is unknown, and keeping a machine idle for it would not
// make it come sooner.
func (s *State) computeShadow() *Shadow {
	if s.Policy.Backfill {
		used, rel := s.current()
		for _, j := range s.order {
			if !s.classOpen(j.Class) || s.fitsSomewhere(j) {
				continue
			}
			k, at, extra, able := s.soonest(j, used, rel)
			if !able {
				continue // no machine could ever run it: reserving would only idle capacity
			}
			if k >= 0 {
				return &Shadow{Head: j, Machine: s.Machines[k].Name, At: at, Extra: extra}
			}
			if s.budgetFitsSomewhere(j) {
				continue // held back by host memory only
			}
			break // the head waits on unknown ends: fall back
		}
	}
	return s.reservation()
}

// fitsSomewhere reports whether some online machine could take j right now.
func (s *State) fitsSomewhere(j Job) bool {
	return s.anyOnline(func(m *Machine) bool { return s.fits(m, j) })
}

// budgetFitsSomewhere reports whether j's budget fits some online machine right now, whatever
// its host has left.
func (s *State) budgetFitsSomewhere(j Job) bool {
	return s.anyOnline(func(m *Machine) bool { return s.fitsBudget(m, j) })
}

func (s *State) anyOnline(ok func(*Machine) bool) bool {
	for i := range s.Machines {
		if m := &s.Machines[i]; m.Online && ok(m) {
			return true
		}
	}
	return false
}

// reservation is the reserve_after rule: the first job in serving order that has waited
// reserve_after, whose class limit is open, that fits no online machine now and that some
// online machine could fit once idle, reserves the one machine closest to fitting it. That
// machine takes no job queued behind it.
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
		if s.budgetFitsSomewhere(j) {
			continue // held back by host memory only: reserves nothing
		}
		if m := s.closest(j); m != nil {
			return &Shadow{Head: j, Machine: m.Name, Fallback: true}
		}
	}
	return nil
}

// closest prefers a machine with a free slot, then the smallest CPU/memory shortfall.
// Ties go by name. It returns nil when no machine could fit j even once idle.
func (s *State) closest(j Job) *Machine {
	var best *Machine
	bestSlot, bestShort := false, 0.0
	for i := range s.Machines {
		m := &s.Machines[i]
		if !s.everFits(m, j) {
			continue
		}
		slot := m.hasSlot(len(m.Running))
		short := shortfall(s.free(m), j.Need)
		if best == nil || (slot && !bestSlot) || (slot == bestSlot && short < bestShort) {
			best, bestSlot, bestShort = m, slot, short
		}
	}
	return best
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
