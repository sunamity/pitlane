// Package sched is the pure decision logic of the scheduler. The store gathers a snapshot
// (machines with their running jobs, the queue, settings, the machines waiting right now, each
// requester's recent usage) and sched decides from it alone: which job a polling machine takes,
// which jobs are held back and why, when queued jobs are predicted to start, which preemptible jobs to stop,
// and when the answer may change with nothing else changing. It reads no clock and keeps no
// state, so the same snapshot always gives the same answer, and tests (and the simulator in
// sim_test.go) drive it directly.
//
// The rules, in the order they apply (architecture §3):
//
//  1. Serving order: priority first; within a priority, starving jobs (queued starve_after or
//     longer) in order, then the rest by the requester with the least recent usage (fair share),
//     then age.
//  2. Fit: a job fits a machine if its scheduling cost fits the free budget (CPU may be
//     overcommitted, memory and job slots never; a running job holds the larger of its scheduled and its
//     measured memory), its memory fits what the machine's host has left (respect_host_memory:
//     other work there counts too) and the machine has its labels; its class limit must be open.
//  3. Backfill: the head job (the first in serving order that fits no machine right now) gets a
//     shadow time on the machine that will have room for it first. That machine takes jobs
//     behind the head only if they are predicted to end by then or fit in the room the head
//     leaves; other machines backfill freely. A running job of unknown duration is bounded by
//     its timeout; only without that does the reserve_after reservation apply instead.
//  4. Packing: among the first pack_window fitting jobs of the top priority, the machine takes
//     the best by score: fit, age and cache warmth. A starving job is taken in order.
//  5. Machine choice: a job may be held back, for at most hold_max, for a clearly better
//     machine that is waiting now or frees up soon.
//  6. Preemption: a higher-priority job that has waited preempt_after, and will not have room
//     within preempt_after, may stop preemptible lower-priority jobs to make room.
package sched

import (
	"cmp"
	"maps"
	"slices"
	"time"
)

// Machine states that matter here; anything but Active takes no new jobs.
const (
	Active   = "active"
	Draining = "draining"
	Paused   = "paused"
)

// Stop reasons: why a running job was asked to stop.
const (
	StopCancel  = "cancel"
	StopPreempt = "preempt"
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
	// Mem is the memory it holds: the larger of Need.Mem and what its containers were last
	// measured to use. The caller sets it.
	Mem int64
	// MemNow is what its containers were last measured to use (0: not measured yet). What it
	// holds beyond that it may still grow into, so the host's room does not count it as free.
	MemNow  int64
	Class   string
	Started time.Time
	Est     time.Duration // predicted duration (p75); 0 = unknown
	EstP90  time.Duration
	Timeout time.Duration
	// Preemptible jobs may be stopped for a higher-priority job.
	Preemptible bool
	Stop        Stop // a pending stop request
}

// Stop is a stop request on a running job: a cancel, or a preemption for the queued job For.
type Stop struct {
	Reason string // StopCancel, StopPreempt; "" = none
	For    string
}

// holds is what r takes from its machine until it ends.
func (r Running) holds() Resources { return Resources{r.Need.CPUs, r.Mem} }

// Machine is a machine's view at decision time.
type Machine struct {
	Name     string
	State    string
	Budget   Resources
	JobLimit int       // maximum concurrent jobs on this machine, 0 for unlimited
	Used     Resources // what its running jobs hold: the sum of their Need.CPUs and Mem
	Labels   []string
	Online   bool // called in recently: only online machines hold reservations or are waited for
	// Waiting is set while the machine has an open lease poll.
	Waiting bool
	Warm    map[string]bool // projects it ran recently (cache warmth)
	// Provisioned is set for a worker the server started at a cloud provider for overflow. It
	// takes any job it may run while overflow is on (Policy.OverflowAfter > 0; overflow jobs
	// decide only when workers start), none while it is off, and a machine of the org's own
	// stands above it for every job (machine choice).
	Provisioned bool
	// Pinned is set for a machine the server started for one job pinned to it (Job.Pin): it
	// takes that job only.
	Pinned  bool
	Running []Running
	// HostMem is the memory its host has available by its latest fresh sample, everything
	// running there counted (Pitlane's jobs and other work); nil: unknown, or jobs run in a VM
	// the host's numbers do not describe. Used with Policy.HostMemory, and by Policy.QuietExtra
	// whatever that says.
	HostMem *int64
	// HostLoad1 is its host's 1-minute load average by that same sample; nil: unknown. Used only
	// by Policy.QuietExtra.
	HostLoad1 *float64
	// DiskShort is set while the disk its jobs fill has less free than the floor (min_free_disk)
	// by its latest fresh sample: it takes no new jobs and counts as offline, and a job that only
	// it could run says why it waits.
	DiskShort *DiskShort
	// Held says why it takes no new jobs although it calls in (it then counts as offline): its
	// container runtime does not work, or it is quarantined. A job that only it could run says
	// so.
	Held string
	// Limits are its own class limits: class -> the most of it running here. They stand in for
	// Policy.Limits on this machine, but a class Policy.Limits holds (0) stays held. A limit of 0
	// here means it never takes the class.
	Limits map[string]int
}

// DiskShort is a machine's free disk for jobs and the floor it is below, bytes.
type DiskShort struct{ Free, Floor int64 }

// hasSlot reports whether another job can start alongside running jobs.
func (m *Machine) hasSlot(running int) bool {
	return m.JobLimit == 0 || running < m.JobLimit
}

// Free is the budget its running jobs leave, without overcommit (never negative). It is what
// machines.list shows.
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
	// Exclude is the machines it no longer goes to: they failed it with an infrastructure
	// error.
	Exclude []string
	// Held is the machines it waits to upgrade: their release may not build its image
	// (api.YieldRelease), so it goes to them again only once they run another release.
	Held []string
	// Pin is the machine it is pinned to: it runs there only, if that machine is Pinned.
	Pin    string
	Queued time.Time // when it (last) entered the queue
	// Waited is how long it waited in the queue before it last entered it: the waits before
	// earlier attempts (a lost lease, a preemption or an infrastructure error requeued it).
	Waited  time.Duration
	Project string
	Fair    string        // fairness key: the requester label, else the submitting token
	Est     time.Duration // predicted duration (p75); 0 = unknown
	EstP90  time.Duration
	Timeout time.Duration
}

// p90 is how long j is conservatively expected to run: its p90, else its timeout (0: unknown).
func (j Job) p90() time.Duration {
	if j.EstP90 > 0 {
		return j.EstP90
	}
	return j.Timeout
}

// Policy is the scheduling settings.
type Policy struct {
	Limits        map[string]int // class -> max running jobs, all machines
	CPUOvercommit float64        // <= 1: none
	PackWindow    int            // <= 1: first fit
	HoldMax       time.Duration  // 0: never hold a job for a better machine
	StarveAfter   time.Duration  // queued this long: served in order; 0: off
	ReserveAfter  time.Duration  // fallback reservation without durations; 0: off
	PreemptAfter  time.Duration  // 0: no preemption
	Backfill      bool           // duration-aware (EASY) backfill
	HostMemory    bool           // a job's memory must also fit what the host has left (HostMem)
	// QuietExtra lets the machines it names run one more job of its class past the class limit
	// while their hosts are otherwise quiet (quiet.go); nil: off.
	QuietExtra *QuietExtra
	// OverflowAfter makes a job an overflow job when no machine of the org's own (not
	// Provisioned) is predicted to start it before it has waited this long, or none could ever
	// run it.
	// Only overflow jobs start cloud workers; a worker that is up takes any job it may run.
	// 0: no overflow (cloud workers are off, and take no new job).
	OverflowAfter time.Duration
}

// State is a snapshot to decide from. Build it, then call its methods; do not change it after
// the first call (derived data is cached), and do not share it between goroutines.
type State struct {
	Now      time.Time
	Machines []Machine
	Queue    []Job
	Fair     map[string]float64 // decayed CPU-seconds per fairness key; nil: fair share off
	Policy   Policy

	prepared bool
	order    []Job
	pos      map[string]int    // job id -> index in order
	shadow   *Shadow           //
	onlyFit  map[string]string // job id -> the one machine that could ever fit it
	onlyOn   map[string][]Job  // machine -> the queued jobs only it could ever fit
	// served is, per machine, the queued job the room its preempted jobs make is kept for: the
	// first in serving order when they make room for several (the others wait until it starts).
	// making is every queued job some preemption is making room for.
	served map[string]string
	making map[string]bool
	// overflow is Overflow, computed when first needed: by a provisioned machine that could
	// otherwise take a job, or by a caller.
	overflow map[string]time.Duration
	waits    map[string]Wait // Explain's result
}

// Decision is what a polling machine gets.
type Decision struct {
	Job Job
	OK  bool
}

// defaultCharge is the duration fair share charges a job whose duration is unknown.
const defaultCharge = 5 * time.Minute

// chargeDur is the duration fair share charges for a predicted duration.
func chargeDur(est time.Duration) time.Duration {
	if est <= 0 {
		return defaultCharge
	}
	return est
}

// starving reports whether j has waited starve_after: it is then served in order.
func (s *State) starving(j Job) bool {
	return s.Policy.StarveAfter > 0 && s.Now.Sub(j.Queued) >= s.Policy.StarveAfter
}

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
	// Within a priority, starving jobs first, in order: neither fair share, packing nor the
	// backfill shadow of a younger head can pass them.
	out := make([]Job, 0, len(q))
	for i := 0; i < len(q); {
		j := i
		for j < len(q) && q[j].Priority == q[i].Priority {
			j++
		}
		var rest []Job
		for _, job := range q[i:j] {
			if s.starving(job) {
				out = append(out, job)
			} else {
				rest = append(rest, job)
			}
		}
		if s.Fair != nil {
			rest = fairInterleave(rest, s.Fair)
		}
		out = append(out, rest...)
		i = j
	}
	s.order = out
	s.pos = make(map[string]int, len(out))
	for i, j := range out {
		s.pos[j.ID] = i
	}
	s.onlyFit, s.onlyOn = map[string]string{}, map[string][]Job{}
	for _, j := range out {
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
			s.onlyOn[only] = append(s.onlyOn[only], j)
		}
	}
	s.served, s.making = map[string]string{}, map[string]bool{}
	for _, m := range s.Machines {
		for _, r := range m.Running {
			i, queued := s.pos[r.Stop.For]
			if r.Stop.Reason != StopPreempt || !queued {
				continue
			}
			s.making[r.Stop.For] = true
			if h, ok := s.served[m.Name]; !ok || i < s.pos[h] {
				s.served[m.Name] = r.Stop.For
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
		charge[best] += j.Need.CPUs * chargeDur(j.Est).Seconds()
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

// free is what a machine may still schedule (never negative).
func (s *State) free(m *Machine) Resources {
	c := s.capacity(m)
	return Resources{CPUs: max(c.CPUs-m.Used.CPUs, 0), Mem: max(c.Mem-m.Used.Mem, 0)}
}

// fits reports whether m can take j right now, class limits aside.
func (s *State) fits(m *Machine, j Job) bool {
	return s.fitsBudget(m, j) && s.hostFits(m, m.Used, j.Need)
}

// fitsBudget is fits without the host: Pitlane's own accounting only.
func (s *State) fitsBudget(m *Machine, j Job) bool {
	return m.State == Active && s.may(m, j) && m.hasSlot(len(m.Running)) &&
		fitsIn(s.free(m), j.Need) && s.classRoomOn(m, j)
}

// roomFor is the scheduler's one capacity test: whether m, holding used, has room for need within
// its capacity and, with the host's memory known, within what the host has left.
func (s *State) roomFor(m *Machine, running int, used, need Resources) bool {
	return m.hasSlot(running) && fitsIn(s.capacity(m).sub(used), need) && s.hostFits(m, used, need)
}

// hostFits reports whether need fits what m's host has left while m holds used: jobs held
// beyond what m holds now take from the host's room, and each one gone gives back what it held
// (the host's other work is taken to stay as it is). True when the host's memory is unknown.
func (s *State) hostFits(m *Machine, used, need Resources) bool {
	room, ok := s.hostRoom(m)
	return !ok || need.Mem <= room-(used.Mem-m.Used.Mem)
}

// hostRoom is the memory m's host has left for a new job: what it has available, less what
// Pitlane's running jobs there are scheduled for but do not use yet (they may still grow into
// it, and a job leased after the sample is not in it at all). ok is false when that is unknown
// or the policy ignores the host.
func (s *State) hostRoom(m *Machine) (room int64, ok bool) {
	if !s.Policy.HostMemory {
		return 0, false
	}
	return hostLeft(m)
}

// hostLeft is hostRoom whatever the policy says: ok is false only when m's host memory is
// unknown.
func hostLeft(m *Machine) (room int64, ok bool) {
	if m.HostMem == nil {
		return 0, false
	}
	room = *m.HostMem
	for _, r := range m.Running {
		room -= max(r.Need.Mem-r.MemNow, 0)
	}
	return room, true
}

// everFits reports whether m could take j once idle: active, online, labels, budget.
func (s *State) everFits(m *Machine, j Job) bool {
	return m.State == Active && m.Online && s.may(m, j) && fitsIn(s.capacity(m), j.Need)
}

// may is j.May(m), and for a provisioned machine also that overflow is on: with overflow off
// (OverflowAfter 0) a provisioned machine takes no new job, it only finishes its own. A worker
// that is up takes any job it may run, however long the job waited: OverflowAfter decides only
// when a new worker starts (cloud.Decide), and a worker that is paid for does not sit idle while
// jobs it could run wait.
func (s *State) may(m *Machine, j Job) bool {
	if !j.May(m) {
		return false
	}
	return !m.Provisioned || s.Policy.OverflowAfter > 0
}

// NoOwnMachine is an overflow job's wait when no machine of the org's own could ever run it.
const NoOwnMachine time.Duration = -1

// Overflow returns the overflow jobs among the queued ones (Policy.OverflowAfter), each with how
// long it would wait for the org's own machines in all, the time it has waited counted: those
// that none of them is predicted to start before they have waited OverflowAfter, by the same
// prediction Explain gives with the provisioned machines left out, or that none of them could
// ever run (NoOwnMachine). Counting the time waited keeps a prediction that slips (a running job
// far past its usual duration is always "about to end") from holding a job back for good. A job
// one of them starts now is none. A job without a prediction (no durations yet, or its class at
// its limit) becomes one once it has waited OverflowAfter. Nil when OverflowAfter is 0.
func (s *State) Overflow() map[string]time.Duration {
	if s.Policy.OverflowAfter <= 0 || s.overflow != nil {
		return s.overflow
	}
	own := s // without provisioned machines, its own prediction
	if slices.ContainsFunc(s.Machines, func(m Machine) bool { return m.Provisioned }) {
		own = &State{Now: s.Now, Queue: s.Queue, Fair: s.Fair, Policy: s.Policy}
		for _, m := range s.Machines {
			if !m.Provisioned {
				own.Machines = append(own.Machines, m)
			}
		}
	}
	waits := own.Explain()
	s.overflow = map[string]time.Duration{}
	for _, j := range own.order {
		if j.Pin != "" {
			continue // only its own machine runs it: no cloud worker could
		}
		w := waits[j.ID]
		queued := j.Queued
		if queued.IsZero() || queued.After(s.Now) {
			queued = s.Now
		}
		// A job requeued after an attempt (a lost lease, a preemption) has waited before: that
		// counts too, as if it had waited all along up to its last entry.
		queued = queued.Add(-j.Waited)
		switch {
		case !own.anyOnline(func(m *Machine) bool { return own.everFits(m, j) }):
			s.overflow[j.ID] = NoOwnMachine
		case !w.Start.IsZero() && w.Start.After(s.Now) && w.Start.Sub(queued) > s.Policy.OverflowAfter:
			s.overflow[j.ID] = w.Start.Sub(queued)
		case w.Start.IsZero() && s.Now.Sub(queued) > s.Policy.OverflowAfter:
			// No prediction (no durations, or its class at its limit): it has waited longer than
			// the threshold already, which is the most a prediction could have said.
			s.overflow[j.ID] = s.Now.Sub(queued)
		}
	}
	return s.overflow
}

// classOpen reports whether j's class may start on some machine that could take it: no limit
// anywhere, a machine below its limit, or a machine that takes j now as a quiet extra. A limit
// of 0 in Policy.Limits holds the class entirely. A quiet extra opens the class only where j
// fits now: a job that waits for one is no backfill head, reserves nothing and preempts nothing,
// as when the class is at its limit everywhere.
func (s *State) classOpen(j Job) bool {
	return s.classOpenAnywhere(j.Class) || s.quietStarts(j)
}

// classOpenAnywhere is classOpen by the class limits alone.
func (s *State) classOpenAnywhere(class string) bool {
	if class == "" {
		return true
	}
	limit, ok := s.Policy.Limits[class]
	if ok && limit <= 0 {
		return false
	}
	if !ok && !slices.ContainsFunc(s.Machines, func(m Machine) bool { _, own := m.Limits[class]; return own }) {
		return true
	}
	for i := range s.Machines {
		if m := &s.Machines[i]; m.State == Active && m.Online && s.classOpenOn(m, class) {
			return true
		}
	}
	return false
}

// classOpenOn reports whether one more job of class may start on m: class limits apply per machine.
func (s *State) classOpenOn(m *Machine, class string) bool {
	running := 0
	for _, r := range m.Running {
		if r.Class == class {
			running++
		}
	}
	return ClassOpen(class, running, s.limitsOn(m))
}

// classRoomOn reports whether one more job j may start on m by its class: below the limit, or as
// a quiet extra.
func (s *State) classRoomOn(m *Machine, j Job) bool {
	if s.classOpenOn(m, j.Class) {
		return true
	}
	ok, _ := s.quietExtra(m, j)
	return ok
}

// limitsOn are the class limits in force on m: Policy.Limits with m's own over them, but a class
// Policy.Limits holds stays held.
func (s *State) limitsOn(m *Machine) map[string]int {
	return MergeLimits(s.Policy.Limits, m.Limits)
}

// MergeLimits are the class limits of a machine with own limits under the org's: own replace
// org's class by class, but a class the org holds (0) stays held. Either may be nil.
func MergeLimits(org, own map[string]int) map[string]int {
	if len(own) == 0 {
		return org
	}
	out := make(map[string]int, len(org)+len(own))
	maps.Copy(out, org)
	for class, n := range own {
		if l, ok := org[class]; !ok || l > 0 {
			out[class] = n
		}
	}
	return out
}

// Eligible reports whether the named machine could take j right now (fit and class limit),
// ignoring the queue: backfill, packing and holds. It needs only Machines and Policy,
// and does no other work, for jobs.submit --if-idle.
func (s *State) Eligible(name string, j Job) bool {
	m := s.machine(name)
	return m != nil && s.fits(m, j)
}

// ClassOpen reports whether one more job of class may start on a machine already running
// that many of it. A class without a limit is unlimited; a limit of 0 holds the class entirely.
func ClassOpen(class string, running int, limits map[string]int) bool {
	if class == "" {
		return true
	}
	limit, ok := limits[class]
	return !ok || running < limit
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
		if s.fits(m, j) && s.allowed(m, j, i) == "" {
			cands = append(cands, j)
		}
	}
	if len(cands) == 0 {
		return Decision{}
	}
	if s.starving(cands[0]) {
		return Decision{Job: cands[0], OK: true}
	}
	scores := make(map[string]float64, len(cands))
	for i, j := range cands {
		scores[j.ID] = s.score(m, j, i, len(cands))
	}
	ranked := slices.Clone(cands)
	slices.SortStableFunc(ranked, func(a, b Job) int { return cmp.Compare(scores[b.ID], scores[a.ID]) })
	for _, j := range ranked {
		if holds {
			if _, held := s.holdFor(m, j); held {
				continue
			}
		}
		return Decision{Job: j, OK: true}
	}
	return Decision{}
}

// allowed applies the backfill and preemption reservations to job j (at index i of the serving
// order) on machine m. It returns the id of the job j must leave the machine to, "" if none.
func (s *State) allowed(m *Machine, j Job, i int) string {
	if h, ok := s.served[m.Name]; ok && h != j.ID && i > s.pos[h] {
		return h // room being made by preemption is for that job
	}
	sh := s.shadow
	if sh == nil || sh.Machine != m.Name || i <= s.pos[sh.Head.ID] {
		return ""
	}
	if sh.Fallback {
		return sh.Head.ID
	}
	if d := j.p90(); d > 0 && !s.Now.Add(d).After(sh.At) {
		return "" // predicted to end before the head can start
	}
	if sh.Extra.Slot && fitsIn(sh.Extra.Resources, j.Need) {
		return "" // leaves room for the head at its shadow time
	}
	return sh.Head.ID
}

// Weights of the packing score (variables only so the simulator can ablate them).
var (
	weightAge   = 0.3
	weightOrder = 0.2
	weightWarm  = 0.15
)

const ageScale = 2 * time.Minute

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

// standing is how good a machine is for a job when choosing between machines: one of the org's
// own (base) beats a provisioned cloud worker, then one that is not the only one able to fit
// some other queued job (plenty) beats one that is, then a machine that ran the project lately
// (warm) beats one that did not.
type standing struct{ base, plenty, warm bool }

func (a standing) above(b standing) bool {
	if a.base != b.base {
		return a.base
	}
	return a.plenty && !b.plenty || a.plenty == b.plenty && a.warm && !b.warm
}

func (s *State) standing(m *Machine, j Job) standing {
	return standing{base: !m.Provisioned, plenty: !s.scarce(m, j), warm: m.Warm[j.Project]}
}

// scarce reports whether giving j to m would stand in the way of another queued job that only
// m could ever run.
func (s *State) scarce(m *Machine, j Job) bool {
	rest := s.free(m).sub(j.Need)
	for _, b := range s.onlyOn[m.Name] {
		if b.ID != j.ID && (!m.hasSlot(len(m.Running)+1) || !fitsIn(rest, b.Need)) {
			return true
		}
	}
	return false
}

// holdFor reports whether m should leave j to a better machine, and which one, at most until
// hold_max after j was queued. The better machine must stand strictly higher (so two machines
// never defer to each other) and either be waiting now and take j itself, or (when m is scarce
// and it is not, or m is provisioned and it is not) be predicted to have room for j before the
// hold ends.
func (s *State) holdFor(m *Machine, j Job) (string, bool) {
	if s.Policy.HoldMax <= 0 {
		return "", false
	}
	until := j.Queued.Add(s.Policy.HoldMax)
	if !s.Now.Before(until) {
		return "", false
	}
	mine := s.standing(m, j)
	for i := range s.Machines {
		w := &s.Machines[i]
		if w.Name == m.Name || !s.everFits(w, j) {
			continue
		}
		theirs := s.standing(w, j)
		if !theirs.above(mine) {
			continue
		}
		if s.fits(w, j) {
			if w.Waiting {
				if d := s.pick(w.Name, false); d.OK && d.Job.ID == j.ID {
					return w.Name, true
				}
			}
			continue
		}
		// m is scarce and w is not, or m is a cloud worker and w a machine of the org's own:
		// wait for w to free up.
		if !mine.plenty && theirs.plenty || !mine.base && theirs.base {
			if at, _, ok := s.roomAt(w, w.Used, s.releases(w), j.Need); ok && !at.After(until) {
				return w.Name, true
			}
		}
	}
	return "", false
}

// NextChange is the earliest time after Now at which a decision may change with nothing else
// changing: a hold expires, a queued job crosses starve_after, reserve_after or preempt_after,
// or a running job passes its p75, its p90 or its timeout (its predicted end moves). Zero when
// only a change of state can change anything.
func (s *State) NextChange() time.Time {
	var next time.Time
	consider := func(t time.Time) {
		if t.After(s.Now) && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	p := s.Policy
	for _, j := range s.Queue {
		for _, d := range []time.Duration{p.HoldMax, p.StarveAfter, p.ReserveAfter, p.PreemptAfter} {
			if d > 0 {
				consider(j.Queued.Add(d))
			}
		}
	}
	if len(s.Queue) == 0 {
		return next
	}
	for _, m := range s.Machines {
		for _, r := range m.Running {
			for _, d := range []time.Duration{r.Est, r.EstP90, r.Timeout} {
				if d > 0 {
					consider(r.Started.Add(d))
				}
			}
		}
	}
	return next
}

// HeartbeatInterval is how often a machine should send log/heartbeat calls for a lease TTL.
func HeartbeatInterval(ttl time.Duration) time.Duration {
	return min(3*time.Second, ttl/6)
}

// May reports whether j may run on m at all: m has its labels, did not fail it with an
// infrastructure error, does not have to upgrade for it first, and has no class limit of 0 for
// its class (Machine.Limits). A pinned job and its machine
// go only together (Machine.Pinned).
func (j Job) May(m *Machine) bool {
	if (j.Pin != "" || m.Pinned) && (j.Pin != m.Name || !m.Pinned) {
		return false
	}
	if limit, ok := m.Limits[j.Class]; j.Class != "" && ok && limit <= 0 {
		return false // the machine never takes its class
	}
	return hasLabels(m.Labels, j.Requires) && !slices.Contains(j.Exclude, m.Name) && !slices.Contains(j.Held, m.Name)
}

func hasLabels(have, need []string) bool {
	for _, l := range need {
		if !slices.Contains(have, l) {
			return false
		}
	}
	return true
}
