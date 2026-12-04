package sched

import (
	"cmp"
	"slices"
)

// Victim is a running job to stop so that For can start.
type Victim struct {
	JobID   string
	Machine string
	For     string // the queued job it makes room for
}

// Preempt returns the running jobs to preempt now. A queued job qualifies once it has waited
// preempt_after, its class limit is open, it fits no machine now and no earlier preemption is
// already making room for it. On each machine that could fit it, its candidates are the
// preemptible running jobs of lower priority not already being stopped, least progress first
// (shortest run so far); it takes as many as it needs. The machine needing the fewest victims
// wins, then the least total progress lost, then the name. Each victim serves one job.
func (s *State) Preempt() []Victim {
	s.prepare()
	if s.Policy.PreemptAfter <= 0 {
		return nil
	}
	served := map[string]bool{} // queued jobs room is already being made for
	for _, m := range s.Machines {
		for _, r := range m.Running {
			if r.PreemptFor != "" {
				served[r.PreemptFor] = true
			}
		}
	}
	taken := map[string]bool{}
	var out []Victim
	for _, h := range s.order {
		if served[h.ID] || s.Now.Sub(h.Queued) < s.Policy.PreemptAfter || !s.classOpen(h.Class) || s.fitsSomewhere(h) {
			continue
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
				if r.Preemptible && r.Priority < h.Priority && r.PreemptFor == "" && !r.Cancelling && !taken[r.ID] {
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
				free = free.add(r.Need)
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
