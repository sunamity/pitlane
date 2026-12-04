package sched

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Wait explains a queued job: a short human reason and, when the running jobs' durations allow
// it, when and where it is predicted to start.
type Wait struct {
	Reason  string
	Start   time.Time // zero: unknown
	Machine string
}

// maxPlan caps how many queued jobs get a predicted start; the rest get a reason only.
const maxPlan = 200

// Explain returns a Wait for every queued job.
func (s *State) Explain() map[string]Wait {
	s.prepare()
	plan := s.plan()
	out := make(map[string]Wait, len(s.order))
	for i, j := range s.order {
		w := plan[j.ID]
		w.Reason = s.reason(j, i, w)
		out[j.ID] = w
	}
	return out
}

func (s *State) reason(j Job, i int, w Wait) string {
	var online []*Machine
	for k := range s.Machines {
		if m := &s.Machines[k]; m.Online && m.State == Active {
			online = append(online, m)
		}
	}
	if len(online) == 0 {
		return "no machine online"
	}
	var labelled []*Machine
	for _, m := range online {
		if hasLabels(m.Labels, j.Requires) {
			labelled = append(labelled, m)
		}
	}
	if len(labelled) == 0 {
		for _, l := range j.Requires {
			if !slices.ContainsFunc(online, func(m *Machine) bool { return slices.Contains(m.Labels, l) }) {
				return "needs label " + l
			}
		}
		return "needs labels " + strings.Join(j.Requires, ",") + " on one machine"
	}
	ever := false
	var biggest Resources
	for _, m := range labelled {
		c := s.capacity(m)
		biggest = Resources{max(biggest.CPUs, c.CPUs), max(biggest.Mem, c.Mem)}
		ever = ever || fitsIn(c, j.Need)
	}
	if !ever {
		if j.Need.CPUs > biggest.CPUs+cpuEpsilon {
			return fmt.Sprintf("no machine has %s CPU", fmtCPU(j.Need.CPUs))
		}
		return fmt.Sprintf("no machine has %s memory", fmtMem(j.Need.Mem))
	}
	if !s.classOpen(j.Class) {
		return j.Class + " class at limit"
	}
	fitsNow, heldForHead := false, false
	holder := ""
	for _, m := range labelled {
		if !s.fits(m, j) {
			continue
		}
		fitsNow = true
		if !s.allowed(m, j, i) {
			heldForHead = true
			continue
		}
		if w, _, held := s.holdFor(m, j); held {
			holder = w
			continue
		}
		return "starting"
	}
	switch {
	case holder != "":
		return "waiting for " + holder
	case heldForHead && s.shadow != nil:
		return fmt.Sprintf("held for #%d", s.shadow.Head.Seq)
	case heldForHead:
		if h, ok := s.preemptHead(); ok {
			return fmt.Sprintf("held for #%d", h.Seq)
		}
		return "held for another job"
	case fitsNow:
		return "starting"
	}
	for _, k := range s.order[:i] {
		if k.Priority == j.Priority && k.Seq > j.Seq {
			return "behind fair share"
		}
	}
	if !w.Start.IsZero() {
		return fmt.Sprintf("starts ~%s on %s", fmtWait(w.Start.Sub(s.Now)), w.Machine)
	}
	// What it waits for on the machine closest to fitting it.
	var best *Machine
	bestShort := 0.0
	for _, m := range labelled {
		if !fitsIn(s.capacity(m), j.Need) {
			continue
		}
		if sh := shortfall(s.free(m), j.Need); best == nil || sh < bestShort {
			best, bestShort = m, sh
		}
	}
	if best != nil && j.Need.CPUs > s.free(best).CPUs+cpuEpsilon {
		return fmt.Sprintf("needs %s CPU", fmtCPU(j.Need.CPUs))
	}
	return fmt.Sprintf("needs %s memory", fmtMem(j.Need.Mem))
}

// preemptHead is a queued job some machine is making room for by preemption.
func (s *State) preemptHead() (Job, bool) {
	for _, m := range s.Machines {
		if id, ok := s.preempt[m.Name]; ok {
			return s.order[s.pos[id]], true
		}
	}
	return Job{}, false
}

// alloc is a job's predicted stay on a machine in the plan.
type alloc struct {
	start, end time.Time
	open       bool // the end is unknown
	need       Resources
	class      string
}

func (a alloc) activeAt(t time.Time) bool {
	return !t.Before(a.start) && (a.open || t.Before(a.end))
}

// plan predicts start times by placing queued jobs in serving order at the earliest time a
// machine has room for them for their whole predicted duration (conservative backfill over the
// running jobs' predicted ends). A job that depends on an unknown duration gets no start.
func (s *State) plan() map[string]Wait {
	out := map[string]Wait{}
	allocs := make([][]alloc, len(s.Machines))
	for k, m := range s.Machines {
		var last time.Time
		open := false
		for _, r := range m.Running {
			end, ok := s.predictEnd(r)
			allocs[k] = append(allocs[k], alloc{start: s.Now, end: end, open: !ok, need: r.Need, class: r.Class})
			open = open || !ok
			if end.After(last) {
				last = end
			}
		}
		// Memory measured above the schedule stays taken while the running jobs run.
		if extra := m.ActualMem - m.Used.Mem; extra > 0 && len(m.Running) > 0 {
			allocs[k] = append(allocs[k], alloc{start: s.Now, end: last, open: open, need: Resources{Mem: extra}})
		}
	}
	for n, j := range s.order {
		if n == maxPlan {
			break
		}
		times := []time.Time{s.Now}
		for _, as := range allocs {
			for _, a := range as {
				if !a.open && a.end.After(s.Now) {
					times = append(times, a.end)
				}
			}
		}
		slices.SortFunc(times, func(a, b time.Time) int { return a.Compare(b) })
		placed := false
		for _, t := range times {
			for k := range s.Machines {
				m := &s.Machines[k]
				if !s.everFits(m, j) || !s.roomDuring(m, allocs[k], allocs, j, t) {
					continue
				}
				a := alloc{start: t, need: j.Need, class: j.Class, open: j.Est <= 0}
				if !a.open {
					a.end = t.Add(j.Est)
				}
				allocs[k] = append(allocs[k], a)
				out[j.ID] = Wait{Start: t, Machine: m.Name}
				placed = true
				break
			}
			if placed {
				break
			}
		}
	}
	return out
}

// roomDuring reports whether j fits machine m from t for its predicted duration, and its class
// limit holds over that time across all machines.
func (s *State) roomDuring(m *Machine, mine []alloc, all [][]alloc, j Job, t time.Time) bool {
	end, open := t.Add(j.Est), j.Est <= 0
	checks := []time.Time{t}
	for _, a := range mine {
		if a.start.After(t) && (open || a.start.Before(end)) {
			checks = append(checks, a.start)
		}
	}
	c := s.capacity(m)
	limit, limited := s.Policy.Limits[j.Class]
	for _, at := range checks {
		var used Resources
		for _, a := range mine {
			if a.activeAt(at) {
				used = used.add(a.need)
			}
		}
		if !fitsIn(c.sub(used), j.Need) {
			return false
		}
		if j.Class != "" && limited {
			n := 0
			for _, as := range all {
				for _, a := range as {
					if a.class == j.Class && a.activeAt(at) {
						n++
					}
				}
			}
			if n >= limit {
				return false
			}
		}
	}
	return true
}

func fmtCPU(c float64) string { return strconv.FormatFloat(math.Round(c*100)/100, 'f', -1, 64) }

func fmtMem(b int64) string {
	switch {
	case b >= 1<<30:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(b)/(1<<30)), ".0") + "GiB"
	default:
		return fmt.Sprintf("%dMiB", (b+(1<<20)-1)>>20)
	}
}

// fmtWait renders a wait as ~45s, ~3m or ~1h20m.
func fmtWait(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", max(int(d.Round(5*time.Second).Seconds()), 5))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Round(time.Minute).Minutes()))
	default:
		d = d.Round(10 * time.Minute)
		h, m := int(d.Hours()), int(d.Minutes())%60
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, m)
	}
}
