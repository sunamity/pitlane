package sched

import (
	"cmp"
	"slices"
	"time"
)

// Victim is a running job to stop so that For can start.
type Victim struct {
	JobID   string
	Machine string
	For     string // the queued job it makes room for
}

// Preempt returns the running jobs to preempt now. A queued job qualifies once it has waited
// preempt_after, its class limit is open, it fits no machine now, no machine is predicted to
// have room for it within preempt_after (its shadow time; no prediction counts as never), and
// no earlier preemption is already making room for it. On each machine that could fit it, its
// candidates are the preemptible running jobs of lower priority not already being stopped, least
// progress first (shortest run so far); it takes as many as it needs. The machine needing the
// fewest victims wins, then the least total progress lost, then the name. Each victim serves one
// job.
func (s *State) Preempt() []Victim {
	s.prepare()
	after := s.Policy.PreemptAfter
	if after <= 0 {
		return nil
	}
	served := map[string]bool{} // queued jobs room is already being made for
	for _, h := range s.served {
		served[h] = true
	}
	taken := map[string]bool{}
	var out []Victim
	for _, h := range s.order {
		if served[h.ID] || s.Now.Sub(h.Queued) < after || !s.NeedsRoom(h.ID) {
			continue
		}
		if at, ok := s.roomSoonest(h); ok && at.Sub(s.Now) <= after {
			continue // it will have room soon enough without stopping anything
		}
		type plan struct {
			machine string
			ids     []string
			lost    float64
		}
		var best *plan
		for i := range s.Machines {
			m := &s.Machines[i]
			if !s.everFits(m, h) {
				continue
			}
			var cands []Running
			for _, r := range m.Running {
				if r.Preemptible && r.Priority < h.Priority && r.Stop.Reason == "" && !taken[r.ID] {
					cands = append(cands, r)
				}
			}
			slices.SortStableFunc(cands, func(a, b Running) int {
				if c := b.Started.Compare(a.Started); c != 0 { // latest start = least progress
					return c
				}
				return cmp.Compare(a.ID, b.ID)
			})
			free := s.free(m)
			p := plan{machine: m.Name}
			for _, r := range cands {
				if fitsIn(free, h.Need) {
					break
				}
				free = free.add(r.holds())
				p.ids = append(p.ids, r.ID)
				p.lost += s.Now.Sub(r.Started).Seconds()
			}
			if len(p.ids) == 0 || !fitsIn(free, h.Need) {
				continue
			}
			if best == nil || len(p.ids) < len(best.ids) || (len(p.ids) == len(best.ids) && p.lost < best.lost) {
				best = &p
			}
		}
		if best == nil {
			continue
		}
		for _, id := range best.ids {
			taken[id] = true
			out = append(out, Victim{JobID: id, Machine: best.machine, For: h.ID})
		}
	}
	return out
}

// NeedsRoom reports whether the job is queued, its class limit is open and it fits no online
// machine right now: what a preemption for it still needs to hold when its victim's machine is
// told to stop it.
func (s *State) NeedsRoom(id string) bool {
	s.prepare()
	i, ok := s.pos[id]
	if !ok {
		return false
	}
	j := s.order[i]
	return s.classOpen(j.Class) && !s.fitsSomewhere(j)
}

// roomSoonest is the earliest time some machine is predicted to have room for j (its shadow
// time when it is the head); ok is false when no end it waits on is known.
func (s *State) roomSoonest(j Job) (time.Time, bool) {
	if sh := s.shadow; sh != nil && !sh.Fallback && sh.Head.ID == j.ID {
		return sh.At, true
	}
	var best time.Time
	found := false
	for i := range s.Machines {
		m := &s.Machines[i]
		if !s.everFits(m, j) {
			continue
		}
		if at, _, ok := s.roomAt(m, m.Used, s.releases(m), j.Need); ok && (!found || at.Before(best)) {
			best, found = at, true
		}
	}
	return best, found
}
