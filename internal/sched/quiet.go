package sched

import (
	"fmt"
	"slices"

	"github.com/sunamity/pitlane/internal/api"
)

// QuietExtra lets the machines it names run jobs of Class past the class limit in force there,
// one more at a time and at most Max together, while the host is otherwise quiet: a fresh host
// sample with its load and memory, load1 below Load1Below, and the host's room (hostLeft) less
// the new job's memory at least FreeAfter. The extra is a present-tense admission only: nothing
// predicts when a host becomes quiet, so a job waiting for one gets no predicted start there,
// reserves nothing and preempts nothing. A class the limits hold (0) stays held, and a
// provisioned cloud worker never takes an extra.
type QuietExtra struct {
	Class      string
	Machines   []string
	Max        int
	Load1Below float64
	FreeAfter  int64 // bytes
}

// quietExtra reports whether m may take j now as a quiet extra: j's class is at the limit in
// force on m, and the rule lets m run one more. why says what keeps the extra off when the rule
// applies to m and j but does not admit it; it is "" when the rule does not apply at all (it is
// off, names another class or machine, or m is below its limit, has no limit for the class, or
// the class is held there).
func (s *State) quietExtra(m *Machine, j Job) (ok bool, why string) {
	q := s.Policy.QuietExtra
	if q == nil || j.Class == "" || j.Class != q.Class || m.Provisioned || !slices.Contains(q.Machines, m.Name) {
		return false, ""
	}
	running := 0
	for _, r := range m.Running {
		if r.Class == j.Class {
			running++
		}
	}
	limit, limited := s.limitsOn(m)[j.Class]
	if !limited || limit <= 0 || running < limit {
		return false, ""
	}
	runs := fmt.Sprintf("%s runs %d %s", m.Name, running, j.Class)
	if running >= q.Max {
		return false, fmt.Sprintf("%s, the most quiet_extra allows", runs)
	}
	room, known := hostLeft(m)
	if !known || m.HostLoad1 == nil {
		return false, runs + " and has no recent host stats"
	}
	if load := *m.HostLoad1; load >= q.Load1Below {
		return false, fmt.Sprintf("%s and its host is not quiet (load %.1f)", runs, load)
	}
	if left := room - j.Need.Mem; left < q.FreeAfter {
		return false, fmt.Sprintf("%s and its host would have %s free with another, quiet_extra keeps %s",
			runs, api.FormatMem(max(left, 0)), api.FormatMem(q.FreeAfter))
	}
	return true, ""
}

// quietStarts reports whether some online machine takes j now as a quiet extra.
func (s *State) quietStarts(j Job) bool {
	if s.Policy.QuietExtra == nil {
		return false
	}
	return s.anyOnline(func(m *Machine) bool {
		ok, _ := s.quietExtra(m, j)
		return ok && s.fits(m, j)
	})
}

// quietWhy is why no machine takes j now as a quiet extra, for a job whose class is at its
// limit everywhere: what keeps the first machine the rule names off, "" if the rule names none
// of machines.
func (s *State) quietWhy(j Job, machines []*Machine) string {
	for _, m := range machines {
		ok, why := s.quietExtra(m, j)
		if ok {
			return fmt.Sprintf("%s is quiet enough for another %s, but it does not fit there now", m.Name, j.Class)
		}
		if why != "" {
			return why
		}
	}
	return ""
}
