// Package sched is the pure decision logic of the scheduler. The store gathers a snapshot
// (machines with their running jobs, the queue, settings, the machines waiting right now, each
// requester's recent usage) inside its claim transaction; sched decides from it alone: which job
// a polling machine takes, which jobs are held back and why, when queued jobs will start, and
// which preemptible jobs to stop. It reads no clock and keeps no state, so the same snapshot
// always gives the same answer, and tests (and the simulator in sim_test.go) drive it directly.
//
// The rules, in the order they apply (architecture §3):
//
//  1. Serving order: priority first; within a priority, jobs that have waited reserve_after in
//     order, then the rest by the requester with the least recent usage (fair share), then age.
//  2. Fit: a job fits a machine if its scheduling cost fits the free budget (CPU may be
//     overcommitted, memory never; free memory also counts the memory actually in use) and the
//     machine has its labels; its class limit must be open.
//  3. Backfill: the head job (the first in serving order that fits no machine right now) gets a
//     shadow time on the machine that will have room for it first. That machine takes jobs
//     behind the head only if they are predicted to end by then or fit in the room the head
//     leaves; other machines backfill freely. With no duration estimates, the older
//     reserve_after rule applies instead.
//  4. Packing: among the first pack_window fitting jobs of the top priority, the machine takes
//     the best by score: fit, age and cache warmth.
//  5. Machine choice: a job may be held back, for at most hold_max, for a clearly better
//     machine that is waiting now or frees up soon.
//  6. Preemption: a higher-priority job that has waited preempt_after may stop preemptible
//     lower-priority jobs to make room.
package sched

import (
	"cmp"
	"slices"
	"time"
)

// Machine states that matter here; anything but Active takes no new jobs.
const (
	Active   = "active"
	Draining = "draining"
	Paused   = "paused"
)

// Resources is an amount of CPU (cores) and memory (bytes).
type Resources struct {
	CPUs float64
	Mem  int64
}

func (r Resources) add(o Resources) Resources { return Resources{r.CPUs + o.CPUs, r.Mem + o.Mem} }
func (r Resources) sub(o Resources) Resources { return Resources{r.CPUs - o.CPUs, r.Mem - o.Mem} }

// cpuEpsilon absorbs float rounding when fractional CPU costs add up exactly to the budget.
const cpuEpsilon = 1e-9

// fitsIn reports whether need fits in free.
func fitsIn(free, need Resources) bool {
	return need.CPUs <= free.CPUs+cpuEpsilon && need.Mem <= free.Mem
}

// Running is a job running on a machine.
type Running struct {
	ID       string
	Project  string
	Priority int
	Need     Resources // scheduling cost, frozen when it was leased
	Class    string
	Started  time.Time
	Est      time.Duration // predicted duration (p75); 0 = unknown
	EstP90   time.Duration
	Timeout  time.Duration
	// Preemptible jobs may be stopped for a higher-priority job; PreemptFor is set once that was
	// requested and names the job it makes room for.
	Preemptible bool
	PreemptFor  string
	Cancelling  bool // a cancel was requested: it ends soon
}

// Machine is a machine's view at decision time.
type Machine struct {
	Name   string
	State  string
	Budget Resources
	Used   Resources // the scheduling cost of its running jobs
	Labels []string
	Online bool // called in recently: only online machines hold reservations or are waited for
	// Waiting is set while the machine has an open lease poll.
	Waiting bool
	// ActualMem is the memory its job containers use right now (0 = unknown). Free memory is the
	// budget minus the larger of this and Used.Mem.
	ActualMem int64
	Warm      map[string]bool // projects it ran recently (cache warmth)
	Running   []Running
}

// Free is the budget left by the scheduling cost of running jobs, without overcommit (never
// negative). It is what machines.list shows.
func (m Machine) Free() Resources {
	return Resources{CPUs: max(m.Budget.CPUs-m.Used.CPUs, 0), Mem: max(m.Budget.Mem-m.Used.Mem, 0)}
}

// Job is a queued job.
type Job struct {
	ID       string
	Priority int
	Seq      int64
	Need     Resources // scheduling cost: min(declared, estimate), see SchedCost
	Class    string
	Requires []string
	Queued   time.Time // when it (last) entered the queue
	Project  string
	Fair     string        // fairness key: the requester label, else the submitting token
	Est      time.Duration // predicted duration (p75); 0 = unknown
	EstP90   time.Duration
}

// Policy is the scheduling settings.
type Policy struct {
	Limits        map[string]int // class -> max running jobs, all machines
	CPUOvercommit float64        // <= 1: none
	PackWindow    int            // <= 1: first fit
	HoldMax       time.Duration  // 0: never hold a job for a better machine
	ReserveAfter  time.Duration  // starvation guard and fallback reservation; 0: off
	PreemptAfter  time.Duration  // 0: no preemption
	Backfill      bool           // duration-aware (EASY) backfill
}

// State is a snapshot to decide from. Build it, then call its methods; do not change it after
// the first call (derived data is cached).
type State struct {
	Now      time.Time
	Machines []Machine
	Queue    []Job
	Classes  map[string]int     // running jobs per class, all machines
	Fair     map[string]float64 // decayed CPU-seconds per fairness key; nil: fair share off
	Policy   Policy

	prepared bool
	order    []Job
	pos      map[string]int // job id -> index in order
	shadow   *Shadow
	onlyFit  map[string]string // job id -> the one machine that could ever fit it
	preempt  map[string]string // machine -> queued job its preempted jobs make room for
}

// Decision is what a polling machine gets.
type Decision struct {
	Job Job
	OK  bool
	// Recheck is when the answer may change without any other change (a hold expires); zero
	// when only a state change can change it.
	Recheck time.Time
}

// defaultCharge is the duration fair share charges a job whose duration is unknown.
const defaultCharge = 5 * time.Minute

func (s *State) prepare() {
	if s.prepared {
		return
	}
	s.prepared = true
	slices.SortStableFunc(s.Machines, func(a, b Machine) int { return cmp.Compare(a.Name, b.Name) })
	q := slices.Clone(s.Queue)
	slices.SortStableFunc(q, func(a, b Job) int {
		if c := cmp.Compare(b.Priority, a.Priority); c != 0 {
			return c
		}
		return cmp.Compare(a.Seq, b.Seq)
	})
	if s.Fair != nil {
		out := make([]Job, 0, len(q))
		for i := 0; i < len(q); {
			j := i
			for j < len(q) && q[j].Priority == q[i].Priority {
				j++
			}
			// Jobs that have waited reserve_after are not reordered by fair share: they go
			// first, in order, so the head job and its backfill shadow cannot starve them.
			var starving, rest []Job
			for _, job := range q[i:j] {
				if ra := s.Policy.ReserveAfter; ra > 0 && s.Now.Sub(job.Queued) >= ra {
					starving = append(starving, job)
				} else {
					rest = append(rest, job)
				}
			}
			out = append(out, starving...)
			out = append(out, fairInterleave(rest, s.Fair)...)
			i = j
		}
		q = out
	}
	s.order = q
	s.pos = make(map[string]int, len(q))
	for i, j := range q {
		s.pos[j.ID] = i
	}
	s.onlyFit = map[string]string{}
	for _, j := range q {
		only := ""
		for i := range s.Machines {
			if s.everFits(&s.Machines[i], j) {
				if only != "" {
					only = ""
					break
				}
				only = s.Machines[i].Name
			}
		}
		if only != "" {
			s.onlyFit[j.ID] = only
		}
	}
	s.preempt = map[string]string{}
	for _, m := range s.Machines {
		for _, r := range m.Running {
			if _, queued := s.pos[r.PreemptFor]; r.PreemptFor != "" && queued {
				s.preempt[m.Name] = r.PreemptFor
			}
		}
	}
	s.shadow = s.computeShadow()
}

// fairInterleave orders one priority tier: repeatedly the oldest job of the requester with the
// least usage, charging each job's expected CPU-seconds to its requester as it is placed. A burst
// from one requester is interleaved with the others instead of served whole.
func fairInterleave(tier []Job, usage map[string]float64) []Job {
	var keys []string
	queues := map[string][]Job{}
	for _, j := range tier {
		if _, ok := queues[j.Fair]; !ok {
			keys = append(keys, j.Fair)
		}
		queues[j.Fair] = append(queues[j.Fair], j)
	}
	if len(keys) < 2 {
		return tier
	}
	charge := map[string]float64{}
	for _, k := range keys {
		charge[k] = usage[k]
	}
	out := make([]Job, 0, len(tier))
	for len(out) < len(tier) {
		best := ""
		for _, k := range keys {
			if len(queues[k]) == 0 {
				continue
			}
			if best == "" || charge[k] < charge[best] ||
				(charge[k] == charge[best] && queues[k][0].Seq < queues[best][0].Seq) {
				best = k
			}
		}
		j := queues[best][0]
		queues[best] = queues[best][1:]
		d := j.Est
		if d <= 0 {
			d = defaultCharge
		}
		charge[best] += j.Need.CPUs * d.Seconds()
		out = append(out, j)
	}
	return out
}

// Order returns the queue in serving order.
func (s *State) Order() []Job {
	s.prepare()
	return slices.Clone(s.order)
}

func (s *State) machine(name string) *Machine {
	for i := range s.Machines {
		if s.Machines[i].Name == name {
			return &s.Machines[i]
		}
	}
	return nil
}

func (s *State) overcommit() float64 { return max(s.Policy.CPUOvercommit, 1) }

// capacity is what a machine may schedule in total: its budget, CPU times the overcommit.
func (s *State) capacity(m *Machine) Resources {
	return Resources{CPUs: m.Budget.CPUs * s.overcommit(), Mem: m.Budget.Mem}
}

// free is what a machine may still schedule. Memory counts the larger of the scheduled and the
// actually used memory, so a job that outgrew its estimate makes room for nothing.
func (s *State) free(m *Machine) Resources {
	c := s.capacity(m)
	return Resources{CPUs: max(c.CPUs-m.Used.CPUs, 0), Mem: max(c.Mem-max(m.Used.Mem, m.ActualMem), 0)}
}

// fits reports whether m can take j right now, class limits aside.
func (s *State) fits(m *Machine, j Job) bool {
	return m.State == Active && hasLabels(m.Labels, j.Requires) && fitsIn(s.free(m), j.Need)
}

// everFits reports whether m could take j once idle: active, online, labels, budget.
func (s *State) everFits(m *Machine, j Job) bool {
	return m.State == Active && m.Online && hasLabels(m.Labels, j.Requires) && fitsIn(s.capacity(m), j.Need)
}

func (s *State) classOpen(class string) bool { return ClassOpen(class, s.Classes, s.Policy.Limits) }

// Eligible reports whether the named machine could take j right now (fit and class limit),
// ignoring backfill, packing and holds. jobs.submit --if-idle uses it.
func (s *State) Eligible(name string, j Job) bool {
	s.prepare()
	m := s.machine(name)
	return m != nil && s.fits(m, j) && s.classOpen(j.Class)
}

// ClassOpen reports whether one more job of class may start given the running count per class.
// A class without a limit is unlimited; a limit of 0 holds the class entirely.
func ClassOpen(class string, running, limits map[string]int) bool {
	if class == "" {
		return true
	}
	limit, ok := limits[class]
	return !ok || running[class] < limit
}

// Pick decides which job the named machine takes now.
func (s *State) Pick(name string) Decision {
	s.prepare()
	return s.pick(name, true)
}

func (s *State) pick(name string, holds bool) Decision {
	m := s.machine(name)
	if m == nil || m.State != Active {
		return Decision{}
	}
	window := max(s.Policy.PackWindow, 1)
	var cands []Job
	for i, j := range s.order {
		if len(cands) == window || (len(cands) > 0 && j.Priority != cands[0].Priority) {
			break
		}
		if s.fits(m, j) && s.classOpen(j.Class) && s.allowed(m, j, i) {
			cands = append(cands, j)
		}
	}
	if len(cands) == 0 {
		return Decision{}
	}
	// Starvation guard: a job that has waited reserve_after is served in order.
	if ra := s.Policy.ReserveAfter; ra > 0 && s.Now.Sub(cands[0].Queued) >= ra {
		return Decision{Job: cands[0], OK: true}
	}
	scores := make(map[string]float64, len(cands))
	for i, j := range cands {
		scores[j.ID] = s.score(m, j, i, len(cands))
	}
	ranked := slices.Clone(cands)
	slices.SortStableFunc(ranked, func(a, b Job) int { return cmp.Compare(scores[b.ID], scores[a.ID]) })
	var recheck time.Time
	for _, j := range ranked {
		if holds {
			if _, until, held := s.holdFor(m, j); held {
				if recheck.IsZero() || until.Before(recheck) {
					recheck = until
				}
				continue
			}
		}
		return Decision{Job: j, OK: true}
	}
	return Decision{Recheck: recheck}
}

// allowed applies the backfill and preemption reservations to job j (at index i of the serving
// order) on machine m.
func (s *State) allowed(m *Machine, j Job, i int) bool {
	if h, ok := s.preempt[m.Name]; ok && h != j.ID && i > s.pos[h] {
		return false // room being made by preemption is for that job
	}
	sh := s.shadow
	if sh == nil || sh.Machine != m.Name || i <= s.pos[sh.Head.ID] {
		return true
	}
	if sh.Fallback {
		return false
	}
	if j.EstP90 > 0 && !s.Now.Add(j.EstP90).After(sh.At) {
		return true // predicted to end before the head can start
	}
	return fitsIn(sh.Extra, j.Need) // leaves room for the head at its shadow time
}

// Weights of the packing score.
const (
	weightAge   = 0.3
	weightOrder = 0.2
	weightWarm  = 0.15
	ageScale    = 2 * time.Minute
)

// score rates job j (candidate i of n, in serving order) for machine m. Fit is how well the job
// fills the free capacity, best-fit over CPU and memory normalised by capacity: the projection
// of the job's need on the free vector, so a job that uses what the running jobs leave (the
// dimension they do not dominate) scores high and one that fills the machine scores 1. Age and
// serving order make older jobs win ties; warmth prefers a machine that ran the project lately.
func (s *State) score(m *Machine, j Job, i, n int) float64 {
	c, f := s.capacity(m), s.free(m)
	var fc, fm, nc, nm float64
	if c.CPUs > 0 {
		fc, nc = f.CPUs/c.CPUs, j.Need.CPUs/c.CPUs
	}
	if c.Mem > 0 {
		fm, nm = float64(f.Mem)/float64(c.Mem), float64(j.Need.Mem)/float64(c.Mem)
	}
	var fit float64
	if d := fc*fc + fm*fm; d > 0 {
		fit = (nc*fc + nm*fm) / d
	}
	var age float64
	if w := s.Now.Sub(j.Queued); w > 0 {
		age = float64(w) / float64(w+ageScale)
	}
	order := 1 - float64(i)/float64(n)
	var warm float64
	if m.Warm[j.Project] {
		warm = 1
	}
	return fit + weightAge*age + weightOrder*order + weightWarm*warm
}

// rank orders machines for a job when choosing between them: a machine that is not the only
// one able to fit some other queued job beats one that is, then a warm machine beats a cold one.
func (s *State) rank(m *Machine, j Job) int {
	r := 0
	if !s.scarce(m, j) {
		r += 2
	}
	if m.Warm[j.Project] {
		r++
	}
	return r
}

// scarce reports whether giving j to m would stand in the way of another queued job that only
// m could ever run.
func (s *State) scarce(m *Machine, j Job) bool {
	rest := s.free(m).sub(j.Need)
	for _, b := range s.order {
		if b.ID != j.ID && s.onlyFit[b.ID] == m.Name && !fitsIn(rest, b.Need) {
			return true
		}
	}
	return false
}

// holdFor reports whether m should leave j to a better machine, which one, and until when at
// most. The
// better machine must rank strictly higher (so two machines never defer to each other) and
// either be waiting now and take j itself, or (when m is scarce) be predicted to have room for
// j before the hold ends.
func (s *State) holdFor(m *Machine, j Job) (string, time.Time, bool) {
	if s.Policy.HoldMax <= 0 {
		return "", time.Time{}, false
	}
	until := j.Queued.Add(s.Policy.HoldMax)
	if !s.Now.Before(until) {
		return "", time.Time{}, false
	}
	mine := s.rank(m, j)
	for i := range s.Machines {
		w := &s.Machines[i]
		if w.Name == m.Name || w.State != Active || !w.Online || !s.everFits(w, j) || s.rank(w, j) <= mine {
			continue
		}
		if w.Waiting && s.fits(w, j) {
			if d := s.pick(w.Name, false); d.OK && d.Job.ID == j.ID {
				return w.Name, until, true
			}
			continue
		}
		if mine < 2 && s.rank(w, j) >= 2 && !s.fits(w, j) { // m is scarce, w is not: wait for w to free up
			if at, _, ok := s.roomAt(w, j); ok && !at.After(until) {
				return w.Name, until, true
			}
		}
	}
	return "", time.Time{}, false
}

// HeartbeatInterval is how often a machine should send log/heartbeat calls for a lease TTL.
func HeartbeatInterval(ttl time.Duration) time.Duration {
	return min(3*time.Second, ttl/6)
}

func hasLabels(have, need []string) bool {
	for _, l := range need {
		if !slices.Contains(have, l) {
			return false
		}
	}
	return true
}
