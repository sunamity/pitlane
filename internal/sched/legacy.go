package sched

import "time"

// Eligible reports whether m may take j now under the given class limits (no overcommit).
// Kept until the store builds a State.
func Eligible(m Machine, j Job, running, limits map[string]int) bool {
	s := &State{Machines: []Machine{m}, Classes: running, Policy: Policy{Limits: limits}}
	return s.Eligible(m.Name, j)
}

// PickReserving is first fit with the reserve_after reservation. Kept until the store builds a
// State.
func PickReserving(m Machine, all []Machine, queue []Job, running, limits map[string]int, now time.Time, after time.Duration) (Job, bool) {
	s := &State{Now: now, Machines: all, Queue: queue, Classes: running,
		Policy: Policy{Limits: limits, PackWindow: 1, ReserveAfter: after}}
	if s.machine(m.Name) == nil {
		s.Machines = append(s.Machines, m)
	}
	d := s.Pick(m.Name)
	return d.Job, d.OK
}
