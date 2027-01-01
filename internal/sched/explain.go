package sched

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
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

// Explain returns a Wait for every queued job (computed once per State). It agrees with Pick: a job is "starting" only if
// some machine would pick it now. Predicted starts use the live scheduler's accounting: the
// shadow time for the head job; for the others, in serving order, the earliest time a machine has
// room for them (roomAt) once the running jobs and the jobs placed before them end, each placed
// job counted for its p90 (its timeout when unknown).
func (s *State) Explain() map[string]Wait {
	if s.waits != nil {
		return s.waits
	}
	s.prepare()
	picks := map[string]Job{} // machine -> the job it would pick now
	for i := range s.Machines {
		if d := s.pick(s.Machines[i].Name, true); d.OK {
			picks[s.Machines[i].Name] = d.Job
		}
	}
	// The plan: per machine, what it holds and what it frees over time, as jobs are placed.
	used, rel := s.current()
	place := func(k int, j Job, at time.Time) {
		used[k] = used[k].add(j.Need)
		r := release{holds: j.Need}
		if d := j.p90(); d > 0 {
			r.at, r.ok = at.Add(d), true
		}
		i, _ := slices.BinarySearchFunc(rel[k], r, releaseOrder)
		rel[k] = slices.Insert(rel[k], i, r)
	}

	out := make(map[string]Wait, len(s.order))
	lastSeq := map[int]int64{} // per priority, the highest seq placed before in serving order
	for i, j := range s.order {
		behindFair := lastSeq[j.Priority] > j.Seq
		lastSeq[j.Priority] = max(lastSeq[j.Priority], j.Seq)
		var w Wait
		w.Reason = s.reason(j, i, picks, behindFair)
		if i >= maxPlan || !s.classOpen(j.Class) && !s.quietStarts(j) {
			out[j.ID] = w
			continue
		}
		k := -1
		switch sh := s.shadow; {
		case w.Reason == "starting":
			for n := range s.Machines {
				if picks[s.Machines[n].Name].ID == j.ID {
					k, w.Start = n, s.Now
				}
			}
		case sh != nil && !sh.Fallback && sh.Head.ID == j.ID:
			k, w.Start = slices.IndexFunc(s.Machines, func(m Machine) bool { return m.Name == sh.Machine }), sh.At
		default:
			k, w.Start, _, _ = s.soonest(j, used, rel)
		}
		if k >= 0 {
			w.Machine = s.Machines[k].Name
			place(k, j, w.Start)
			if w.Reason == "" {
				w.Reason = fmt.Sprintf("starts ~%s on %s", api.FormatWait(w.Start.Sub(s.Now)), w.Machine)
			}
		}
		if w.Reason == "" {
			w.Reason = s.shortOf(j)
		}
		out[j.ID] = w
	}
	s.waits = out
	return out
}

// reason says why j (at index i of the serving order) waits, or "starting". It returns "" when
// j waits for room: the caller then gives its predicted start, or what it lacks.
func (s *State) reason(j Job, i int, picks map[string]Job, behindFair bool) string {
	var online []*Machine
	for k := range s.Machines {
		if m := &s.Machines[k]; m.Online && m.State == Active {
			online = append(online, m)
		}
	}
	if len(online) == 0 {
		if r := s.heldBack(j); r != "" {
			return r
		}
		return "no machine online"
	}
	var labelled []*Machine
	for _, m := range online {
		if s.may(m, j) {
			labelled = append(labelled, m)
		}
	}
	if len(labelled) == 0 {
		if j.Pin != "" {
			return "waiting for " + j.Pin + ", the machine it is pinned to"
		}
		if r := s.heldBack(j); r != "" {
			return r
		}
		online = slices.DeleteFunc(slices.Clone(online), func(m *Machine) bool { return m.Pinned }) // each runs its own job only
		if len(online) == 0 {
			return "no machine online"
		}
		// The machines it waits to upgrade: online, with its labels, not failed it otherwise.
		var held []string
		for _, m := range online {
			if hasLabels(m.Labels, j.Requires) && slices.Contains(j.Held, m.Name) && !slices.Contains(j.Exclude, m.Name) {
				held = append(held, m.Name)
			}
		}
		if len(held) > 0 {
			return "waiting for " + strings.Join(held, ", ") + " to upgrade: its release may not build the job's image"
		}
		if slices.ContainsFunc(online, func(m *Machine) bool {
			limit, ok := m.Limits[j.Class]
			return ok && limit <= 0 && hasLabels(m.Labels, j.Requires) && !slices.Contains(j.Exclude, m.Name)
		}) {
			return j.Class + " class limit is 0 on every machine that could take it"
		}
		if slices.ContainsFunc(online, func(m *Machine) bool { return hasLabels(m.Labels, j.Requires) }) {
			return "failed on " + strings.Join(j.Exclude, ", ") + " with an infrastructure error; waiting for another machine"
		}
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
		if r := s.heldBack(j); r != "" {
			return r
		}
		if j.Need.CPUs > biggest.CPUs+cpuEpsilon {
			return fmt.Sprintf("no machine has %s CPU", fmtCPU(j.Need.CPUs))
		}
		return fmt.Sprintf("no machine has %s memory", api.FormatMem(j.Need.Mem))
	}
	if !s.classOpen(j.Class) && !s.quietStarts(j) {
		if limit, ok := s.Policy.Limits[j.Class]; ok && limit <= 0 {
			return j.Class + " class at limit"
		}
		if why := s.quietWhy(j, labelled); why != "" {
			return why
		}
		return j.Class + " class at limit on every machine"
	}
	blocker, holder := "", ""
	var ahead *Job
	var short *Machine // the machine with the most host room among those only the host keeps it off
	var shortRoom int64
	for _, m := range labelled {
		if !s.fits(m, j) {
			if s.fitsBudget(m, j) { // so the host is short
				if room, _ := s.hostRoom(m); short == nil || room > shortRoom {
					short, shortRoom = m, room
				}
			}
			continue
		}
		if p, ok := picks[m.Name]; ok && p.ID == j.ID {
			return "starting"
		}
		if b := s.allowed(m, j, i); b != "" {
			blocker = b
			continue
		}
		if w, held := s.holdFor(m, j); held {
			holder = w
			continue
		}
		if p, ok := picks[m.Name]; ok && ahead == nil {
			ahead = &p
		}
	}
	switch {
	case holder != "":
		return "waiting for " + holder
	case ahead != nil:
		return fmt.Sprintf("behind #%d", ahead.Seq) // a machine with room takes that job first
	case blocker != "":
		return fmt.Sprintf("held for #%d", s.order[s.pos[blocker]].Seq)
	case short != nil:
		return fmt.Sprintf("host of %s has %s free, job needs %s", short.Name, api.FormatMem(max(shortRoom, 0)), api.FormatMem(j.Need.Mem))
	case behindFair:
		return "behind fair share"
	}
	return ""
}

// heldBack names a machine that could run j but for its low disk, its broken container runtime or
// its quarantine (Machine.Held), "" if none: the reason j waits when no machine that is online
// could run it.
func (s *State) heldBack(j Job) string {
	for k := range s.Machines {
		m := &s.Machines[k]
		if m.State != Active || !s.may(m, j) || !fitsIn(s.capacity(m), j.Need) {
			continue
		}
		if d := m.DiskShort; d != nil {
			return fmt.Sprintf("%s has %s free disk, needs %s", m.Name, api.FormatMem(max(d.Free, 0)), api.FormatMem(d.Floor))
		}
		if m.Held != "" {
			return m.Held
		}
	}
	return ""
}

// shortOf says what j lacks on the machine closest to fitting it.
func (s *State) shortOf(j Job) string {
	if m := s.closest(j); m != nil {
		if !m.hasSlot(len(m.Running)) {
			return "waiting for a free job slot on " + m.Name
		}
		if j.Need.CPUs > s.free(m).CPUs+cpuEpsilon {
			return fmt.Sprintf("needs %s CPU", fmtCPU(j.Need.CPUs))
		}
	}
	return fmt.Sprintf("needs %s memory", api.FormatMem(j.Need.Mem))
}

func fmtCPU(c float64) string { return strconv.FormatFloat(math.Round(c*100)/100, 'f', -1, 64) }
