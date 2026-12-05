package sched

// A discrete-event simulator of the pull model. Machines poll whenever their scheduled jobs
// leave room (as the agent does), and every decision goes through State, exactly as the store's
// claim does. It compares the full scheduler with plain FIFO-fit (and with FIFO-fit plus the
// v0.1 reserve_after rule) on synthetic workloads: mixed light, heavy and full jobs on three
// different machines, bursts from several requesters, and declared costs that are wrong.
//
// What it models: a setup phase per job (image pull, checkout: no CPU, part of the measured
// duration, as the store measures from the lease), CPU contention (when the true CPU demand on a
// machine exceeds its budget, every job there slows down in proportion), memory ramp-up (a job
// reaches its peak memory over the first fifth of its run), noisy true usage per run, learning
// from finished runs through Learn/SchedCost, preemption with a stop delay, and fair share
// charged as the store charges it: running jobs through FairUsage, ended attempts decayed.

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

type simType struct {
	name        string
	project     string
	declared    Resources
	class       string
	cpu         float64       // true average CPU
	mem         float64       // true peak memory, GiB
	dur         time.Duration // true duration at full speed
	outlier     float64       // chance of a run peaking at 1.6x memory (still within declared)
	preemptible bool
}

type simJob struct {
	id      string
	seq     int64
	typ     *simType
	prio    int
	fair    string
	arrive  time.Time
	cpu     float64
	peak    int64
	work    float64 // seconds of work at full speed
	queued  time.Time
	running bool
	done    bool
	machine string
	need    Resources // scheduling cost frozen at start
	start   time.Time // this attempt (its lease)
	end     time.Time // when it finished
	first   time.Time // first start
	left    float64   // work left
	est     *Estimate // estimate at start
	stopAt  time.Time // being preempted: stops then
	prFor   string
	preempt int
}

type simMachine struct {
	name   string
	budget Resources
	warm   map[string]time.Time
	// host is the host's memory (0: not modelled); other is what the host's other work uses at
	// a time. The agent reports what the host has available; the scheduler sees it with HostMem.
	host  int64
	other func(time.Time) int64
}

type simConfig struct {
	name   string
	policy Policy
	learn  bool // scheduling cost from estimates
	fair   bool
	actual bool // report actual memory
}

var (
	configFIFO    = simConfig{name: "fifo-fit", policy: Policy{CPUOvercommit: 1, PackWindow: 1}}
	configReserve = simConfig{name: "fifo-fit + reserve_after (v0.1)", policy: Policy{CPUOvercommit: 1, PackWindow: 1, ReserveAfter: 10 * time.Minute}}
	configLearn   = simConfig{name: "fifo-fit + learned costs", learn: true, actual: true, policy: Policy{CPUOvercommit: 1, PackWindow: 1, ReserveAfter: 10 * time.Minute}}
	configSmart   = simConfig{name: "smart (defaults)", learn: true, fair: true, actual: true, policy: Policy{
		CPUOvercommit: 1.25, PackWindow: 8, HoldMax: 15 * time.Second, StarveAfter: 10 * time.Minute,
		ReserveAfter: 10 * time.Minute, PreemptAfter: 2 * time.Minute, Backfill: true}}
)

type simResult struct {
	makespan       time.Duration
	meanWait       time.Duration
	p95Wait        time.Duration
	maxWait        time.Duration
	util           float64 // true CPU-seconds / (budget x makespan)
	preemptions    int
	classOver      int // times more full jobs ran than the limit allows
	admitOver      int // admissions that broke the memory rule
	memOver        int // event times where true current memory exceeded a budget
	hostOver       int // event times where Pitlane's and the other work's memory exceeded a host
	tierViolations int // lower tier picked while a higher-tier job was eligible
	waitByPrio     map[int]time.Duration
	fairShareB     float64 // requester b's share of CPU-seconds served while a and b both had work queued
}

type sim struct {
	t        *testing.T
	cfg      simConfig
	now      time.Time
	machines []*simMachine
	jobs     []*simJob
	samples  map[string][]Sample
	est      map[string]*Estimate // per type, learned from samples (cleared when they change)
	limits   map[string]int
	res      simResult
	served   map[string]float64   // CPU-seconds by requester while a and b both wait
	ended    map[string]simCharge // decayed CPU-seconds of ended attempts, as the store keeps them
	observe  func()               // called at every event time after the invariants are checked (tests)
}

// simCharge is a requester's decayed usage of ended attempts (the store's fair_usage row).
type simCharge struct {
	value float64
	at    time.Time
}

// simHalflife is the fair-share half-life the simulator runs with (the default).
const simHalflife = time.Hour

// charge adds an ending attempt of j to its requester's usage, as the store does.
func (s *sim) charge(j *simJob) {
	c := s.ended[j.fair]
	c.value = Decay(c.value, s.now.Sub(c.at), simHalflife) + j.need.CPUs*s.now.Sub(j.start).Seconds()
	c.at = s.now
	s.ended[j.fair] = c
}

const simTick = 15 * time.Second

// simTimeout is every simulated job's timeout.
const simTimeout = 4 * time.Hour

// simSetup is the time between a lease and the command starting (pull, checkout, services).
const simSetup = 20 * time.Second

// working reports whether j's command runs at t (past its setup).
func (j *simJob) working(t time.Time) bool { return j.running && !t.Before(j.start.Add(simSetup)) }

func newSim(t *testing.T, cfg simConfig, machines []*simMachine, jobs []*simJob, limits map[string]int) *sim {
	s := &sim{t: t, cfg: cfg, now: t0, machines: machines, samples: map[string][]Sample{}, limits: limits,
		served: map[string]float64{}, ended: map[string]simCharge{}}
	for _, m := range machines {
		m.warm = map[string]time.Time{}
	}
	for _, j := range jobs {
		c := *j
		c.queued, c.left = c.arrive, c.work
		s.jobs = append(s.jobs, &c)
	}
	s.res.waitByPrio = map[int]time.Duration{}
	return s
}

func (s *sim) estimate(typ *simType) *Estimate {
	if !s.cfg.learn {
		return nil
	}
	if e, ok := s.est[typ.name]; ok {
		return e
	}
	var out *Estimate
	if e := Learn(s.samples[typ.name], 1.2); e.Usable() {
		out = &e
	}
	if s.est == nil {
		s.est = map[string]*Estimate{}
	}
	s.est[typ.name] = out
	return out
}

// rate is how fast jobs on m progress: 1, or less when their true CPU demand exceeds the budget.
func (s *sim) rate(m *simMachine) float64 {
	var demand float64
	for _, j := range s.jobs {
		if j.working(s.now) && j.machine == m.name {
			demand += j.cpu
		}
	}
	if demand <= m.budget.CPUs {
		return 1
	}
	return m.budget.CPUs / demand
}

func (s *sim) actualMem(m *simMachine, at time.Time) int64 {
	var sum int64
	for _, j := range s.jobs {
		if j.working(at) && j.machine == m.name {
			ramp := 0.2 * j.work
			f := 1.0
			if el := at.Sub(j.start.Add(simSetup)).Seconds(); el < ramp {
				f = el / ramp
			}
			sum += int64(f * float64(j.peak))
		}
	}
	return sum
}

func (s *sim) jobMem(j *simJob, at time.Time) int64 {
	if !j.working(at) {
		return 0
	}
	f := 1.0
	if el, ramp := at.Sub(j.start.Add(simSetup)).Seconds(), 0.2*j.work; el < ramp {
		f = el / ramp
	}
	return int64(f * float64(j.peak))
}

func (s *sim) state() *State {
	st := &State{Now: s.now, Classes: map[string]int{}, Policy: s.cfg.policy}
	st.Policy.Limits = s.limits
	var uses []Use
	for _, m := range s.machines {
		sm := Machine{Name: m.name, State: Active, Online: true, Budget: m.budget, Warm: map[string]bool{}}
		for p, at := range m.warm {
			if s.now.Sub(at) < time.Hour {
				sm.Warm[p] = true
			}
		}
		for _, j := range s.jobs {
			if !j.running || j.machine != m.name {
				continue
			}
			r := Running{ID: j.id, Project: j.typ.project, Priority: j.prio, Need: j.need, Mem: j.need.Mem, Class: j.typ.class,
				Started: j.start, Preemptible: j.typ.preemptible, Timeout: simTimeout, MemNow: s.jobMem(j, s.now)}
			if j.prFor != "" {
				r.Stop = Stop{Reason: StopPreempt, For: j.prFor}
			}
			if s.cfg.actual { // it holds the larger of its scheduled and its measured memory
				r.Mem = max(j.need.Mem, s.jobMem(j, s.now))
			}
			if e := s.estimate(j.typ); e != nil {
				r.Est, r.EstP90 = e.Duration, e.DurationP90
			}
			sm.Running = append(sm.Running, r)
			sm.Used = sm.Used.add(r.holds())
			if j.typ.class != "" {
				st.Classes[j.typ.class]++
			}
			uses = append(uses, Use{Key: j.fair, CPUs: j.need.CPUs, Start: j.start, Est: r.Est})
		}
		// Waiting: the agent polls while its scheduled jobs leave room.
		var sched Resources
		for _, r := range sm.Running {
			sched = sched.add(r.Need)
		}
		sm.Waiting = sched.CPUs < m.budget.CPUs*max(s.cfg.policy.CPUOvercommit, 1)-cpuEpsilon && sched.Mem < m.budget.Mem
		if m.host > 0 { // the agent's latest sample: everything the host runs, Pitlane's jobs included
			avail := m.host - m.other(s.now) - s.actualMem(m, s.now)
			sm.HostMem = &avail
		}
		st.Machines = append(st.Machines, sm)
	}
	for _, j := range s.jobs {
		if j.running || j.done || j.arrive.After(s.now) {
			continue
		}
		e := s.estimate(j.typ)
		q := Job{ID: j.id, Priority: j.prio, Seq: j.seq, Need: SchedCost(j.typ.declared, e), Class: j.typ.class,
			Queued: j.queued, Project: j.typ.project, Fair: j.fair, Timeout: simTimeout}
		if e != nil {
			q.Est, q.EstP90 = e.Duration, e.DurationP90
		}
		st.Queue = append(st.Queue, q)
	}
	if s.cfg.fair {
		st.Fair = FairUsage(uses, s.now)
		for k, c := range s.ended {
			st.Fair[k] += Decay(c.value, s.now.Sub(c.at), simHalflife)
		}
	}
	return st
}

func (s *sim) job(id string) *simJob {
	for _, j := range s.jobs {
		if j.id == id {
			return j
		}
	}
	panic(id)
}

// advance moves the clock to t, progressing running jobs.
func (s *sim) advance(t time.Time) {
	dt := t.Sub(s.now).Seconds()
	if dt <= 0 {
		return
	}
	rates := map[string]float64{}
	for _, m := range s.machines {
		rates[m.name] = s.rate(m)
	}
	// Fair share: CPU-seconds served while both requesters have queued work.
	bothWait := map[string]bool{}
	for _, j := range s.jobs {
		if !j.running && !j.done && !j.arrive.After(s.now) {
			bothWait[j.fair] = true
		}
	}
	for _, j := range s.jobs {
		if j.running {
			from := s.now
			if w := j.start.Add(simSetup); w.After(from) {
				from = w
			}
			if eff := t.Sub(from).Seconds(); eff > 0 {
				j.left -= eff * rates[j.machine]
			}
			if bothWait["a"] && bothWait["b"] {
				s.served[j.fair] += j.need.CPUs * dt
			}
		}
	}
	s.now = t
}

func (s *sim) run() simResult {
	end := s.now.Add(48 * time.Hour)
	for s.now.Before(end) {
		// Finish and stop.
		for _, j := range s.jobs {
			if !j.running {
				continue
			}
			switch {
			case j.left <= 1e-6:
				s.charge(j)
				j.running, j.done, j.end = false, true, s.now
				s.samples[j.typ.name] = append(s.samples[j.typ.name], Sample{PeakMem: j.peak, AvgCPUs: j.cpu, Duration: s.now.Sub(j.start)})
				delete(s.est, j.typ.name)
				if n := len(s.samples[j.typ.name]); n > 20 {
					s.samples[j.typ.name] = s.samples[j.typ.name][n-20:]
				}
			case !j.stopAt.IsZero() && !s.now.Before(j.stopAt):
				s.charge(j)
				j.running, j.left, j.stopAt, j.prFor, j.queued = false, j.work, time.Time{}, "", s.now
				j.preempt++
				s.res.preemptions++
			}
		}
		if !slices.ContainsFunc(s.jobs, func(j *simJob) bool { return !j.done }) {
			break
		}
		// Preemption (the server's 1 s loop).
		for _, v := range s.state().Preempt() {
			j := s.job(v.JobID)
			j.prFor, j.stopAt = v.For, s.now.Add(5*time.Second)
		}
		recheck := s.poll()
		s.check()
		next := s.now.Add(simTick)
		for _, j := range s.jobs {
			if j.arrive.After(s.now) && j.arrive.Before(next) {
				next = j.arrive
			}
			if j.running {
				if w := j.start.Add(simSetup); w.After(s.now) && w.Before(next) {
					next = w // the command starts: CPU demand changes
				}
				if j.working(s.now) {
					fin := s.now.Add(time.Duration(j.left / s.rate(s.machineNamed(j.machine)) * float64(time.Second)))
					if fin.Before(next) {
						next = fin
					}
				}
				if !j.stopAt.IsZero() && j.stopAt.Before(next) {
					next = j.stopAt
				}
			}
		}
		if !recheck.IsZero() && recheck.After(s.now) && recheck.Before(next) {
			next = recheck
		}
		s.advance(next)
	}
	return s.result()
}

func (s *sim) machineNamed(name string) *simMachine {
	for _, m := range s.machines {
		if m.name == name {
			return m
		}
	}
	panic(name)
}

// poll lets every machine with room take jobs until none takes one. Machines take turns,
// starting from a different one each round so no machine is always first.
func (s *sim) poll() time.Time {
	var recheck time.Time
	for round := 0; ; round++ {
		took := false
		for k := range s.machines {
			m := s.machines[(k+round)%len(s.machines)]
			st := s.state()
			sm := st.machine(m.name)
			if !sm.Waiting {
				continue
			}
			d := st.Pick(m.name)
			if t := st.NextChange(); !t.IsZero() && (recheck.IsZero() || t.Before(recheck)) {
				recheck = t
			}
			if !d.OK {
				continue
			}
			s.audit(st, sm, d.Job)
			j := s.job(d.Job.ID)
			j.running, j.machine, j.need, j.start, j.est = true, m.name, d.Job.Need, s.now, s.estimate(j.typ)
			if j.first.IsZero() {
				j.first = s.now
			}
			m.warm[j.typ.project] = s.now
			took = true
		}
		if !took {
			return recheck
		}
	}
}

// audit checks a decision against the invariants before it is applied.
func (s *sim) audit(st *State, m *Machine, j Job) {
	// Memory: what the running jobs hold (scheduled or measured, whichever is larger) plus the
	// new job fits.
	if m.Used.Mem+j.Need.Mem > m.Budget.Mem {
		s.res.admitOver++
	}
	// Priority: a lower tier only when every higher-tier job that fits here is reserved away
	// by backfill or preemption for a job of at least its priority.
	for i, h := range st.order {
		if h.Priority <= j.Priority {
			break
		}
		if st.fits(m, h) && st.classOpen(h.Class) && st.allowed(m, h, i) == "" {
			s.res.tierViolations++
		}
	}
}

func (s *sim) check() {
	full := 0
	for _, j := range s.jobs {
		if j.running && j.typ.class == "full" {
			full++
		}
	}
	if lim, ok := s.limits["full"]; ok && full > lim {
		s.res.classOver++
	}
	for _, m := range s.machines {
		if s.actualMem(m, s.now) > m.budget.Mem {
			s.res.memOver++
		}
		if m.host > 0 && s.actualMem(m, s.now)+m.other(s.now) > m.host {
			s.res.hostOver++
		}
	}
	if s.observe != nil {
		s.observe()
	}
}

func (s *sim) result() simResult {
	r := s.res
	var first, last time.Time
	var waits []float64
	byPrio := map[int][]float64{}
	var cpuSec float64
	for _, j := range s.jobs {
		if !j.done {
			s.t.Fatalf("%s: job %s never finished", s.cfg.name, j.id)
		}
		fin := j.end
		if first.IsZero() || j.arrive.Before(first) {
			first = j.arrive
		}
		if fin.After(last) {
			last = fin
		}
		w := j.first.Sub(j.arrive).Seconds()
		waits = append(waits, w)
		byPrio[j.prio] = append(byPrio[j.prio], w)
		cpuSec += j.cpu * j.work
	}
	r.makespan = last.Sub(first)
	r.meanWait = secs(mean(waits))
	r.p95Wait = secs(Percentile(waits, 95))
	r.maxWait = secs(slices.Max(waits))
	for p, ws := range byPrio {
		r.waitByPrio[p] = secs(mean(ws))
	}
	var budget float64
	for _, m := range s.machines {
		budget += m.budget.CPUs
	}
	r.util = cpuSec / (budget * r.makespan.Seconds())
	if tot := s.served["a"] + s.served["b"]; tot > 0 {
		r.fairShareB = s.served["b"] / tot
	}
	return r
}

func mean(xs []float64) float64 {
	var t float64
	for _, x := range xs {
		t += x
	}
	return t / float64(len(xs))
}

func secs(f float64) time.Duration { return time.Duration(f * float64(time.Second)).Round(time.Second) }

// ---- workloads ----

func simMachines() []*simMachine {
	return []*simMachine{
		{name: "big", budget: res(16, 64)},
		{name: "mid", budget: res(8, 32)},
		{name: "small", budget: res(4, 16)},
	}
}

// Declared costs are wrong the way they usually are: padded, several times what runs use.
var simTypes = []*simType{
	{name: "light", project: "web", declared: res(2, 4), cpu: 0.6, mem: 1.2, dur: 2 * time.Minute},
	{name: "unit", project: "web", declared: res(4, 8), cpu: 2.2, mem: 2.5, dur: 6 * time.Minute, outlier: 0.05},
	{name: "memory", project: "data", declared: res(2, 16), cpu: 1.2, mem: 9, dur: 8 * time.Minute},
	{name: "heavy", project: "data", declared: res(8, 24), cpu: 6, mem: 12, dur: 15 * time.Minute},
	{name: "full", project: "web", declared: res(12, 40), class: "full", cpu: 10, mem: 26, dur: 25 * time.Minute},
	{name: "nightly", project: "data", declared: res(6, 12), cpu: 4, mem: 6, dur: 30 * time.Minute, preemptible: true},
}

func simTypeNamed(name string) *simType {
	for _, t := range simTypes {
		if t.name == name {
			return t
		}
	}
	panic(name)
}

// mixedWorkload: three requesters burst a mix of jobs; a few urgent jobs arrive later, while
// preemptible nightly jobs fill the machines. Each run draws its true usage with +-15% noise.
func mixedWorkload(seed uint64) []*simJob {
	rng := rand.New(rand.NewPCG(seed, 7))
	var jobs []*simJob
	add := func(at time.Duration, typ string, prio int, who string) {
		t := simTypeNamed(typ)
		noise := func() float64 { return 0.85 + 0.3*rng.Float64() }
		peak := t.mem * noise()
		if rng.Float64() < t.outlier {
			peak = t.mem * 1.6
		}
		j := &simJob{id: fmt.Sprintf("j%03d", len(jobs)+1), seq: int64(len(jobs) + 1), typ: t, prio: prio, fair: who,
			arrive: t0.Add(at), cpu: min(t.cpu*noise(), t.declared.CPUs), peak: min(int64(peak*gib), t.declared.Mem),
			work: t.dur.Seconds() * noise()}
		jobs = append(jobs, j)
	}
	mix := []string{"light", "light", "light", "unit", "unit", "unit", "memory", "memory", "heavy"}
	for i := range 4 {
		add(time.Duration(i)*20*time.Second, "nightly", 0, "nightly")
	}
	for i := range 40 {
		add(time.Duration(i)*5*time.Second, mix[rng.IntN(len(mix))], 0, "a")
	}
	add(time.Minute, "full", 0, "a")
	for i := range 30 {
		add(3*time.Minute+time.Duration(i)*5*time.Second, mix[rng.IntN(len(mix))], 0, "b")
	}
	add(4*time.Minute, "full", 0, "b")
	for i := range 20 {
		add(8*time.Minute+time.Duration(i)*10*time.Second, mix[rng.IntN(len(mix))], 0, "c")
	}
	add(9*time.Minute, "full", 0, "c")
	for i := range 5 {
		add(20*time.Minute+time.Duration(i)*time.Minute, "unit", 5, "urgent")
	}
	add(25*time.Minute, "heavy", 5, "urgent")
	return jobs
}

// history runs one wave of each type through a sim so estimates exist before the measured
// workload, as on a server that has been running for a while.
func history(s *sim) {
	for _, t := range simTypes {
		for range 5 {
			s.samples[t.name] = append(s.samples[t.name], Sample{PeakMem: int64(t.mem * gib), AvgCPUs: t.cpu, Duration: t.dur + simSetup})
		}
	}
}

// ---- tests ----

func TestSimulatorMixedWorkload(t *testing.T) {
	limits := map[string]int{"full": 1}
	configs := []simConfig{configFIFO, configReserve, configLearn, configSmart}
	seeds := []uint64{1, 2, 3, 4, 5}
	totals := map[string]*simResult{}
	var table strings.Builder
	fmt.Fprintf(&table, "\n%-32s %5s %9s %9s %9s %9s %6s %7s %6s %6s %6s\n", "scheduler (seed 1)", "", "makespan", "mean wait", "p95 wait", "max wait", "util", "preempt", "class>", "admit>", "mem>")
	for _, seed := range seeds {
		var fifoMax time.Duration
		for _, cfg := range configs {
			s := newSim(t, cfg, simMachines(), mixedWorkload(seed), limits)
			history(s)
			r := s.run()
			if seed == 1 {
				fmt.Fprintf(&table, "%-32s %5s %9s %9s %9s %9s %5.0f%% %7d %6d %6d %6d\n", cfg.name, "", r.makespan.Round(time.Second), r.meanWait, r.p95Wait, r.maxWait,
					100*r.util, r.preemptions, r.classOver, r.admitOver, r.memOver)
			}
			tot := totals[cfg.name]
			if tot == nil {
				tot = &simResult{waitByPrio: map[int]time.Duration{}}
				totals[cfg.name] = tot
			}
			tot.makespan += r.makespan / time.Duration(len(seeds))
			tot.meanWait += r.meanWait / time.Duration(len(seeds))
			tot.maxWait = max(tot.maxWait, r.maxWait)
			tot.util += r.util / float64(len(seeds))
			tot.preemptions += r.preemptions
			for p, w := range r.waitByPrio {
				tot.waitByPrio[p] += w / time.Duration(len(seeds))
			}

			// Invariants, every seed, every scheduler.
			if r.classOver != 0 {
				t.Errorf("seed %d %s: class limit exceeded %d times", seed, cfg.name, r.classOver)
			}
			if r.tierViolations != 0 {
				t.Errorf("seed %d %s: %d picks of a lower priority tier while a higher one fit", seed, cfg.name, r.tierViolations)
			}
			if r.admitOver != 0 {
				t.Errorf("seed %d %s: %d admissions over the memory budget", seed, cfg.name, r.admitOver)
			}
			if r.memOver != 0 {
				t.Errorf("seed %d %s: actual memory over a budget at %d event times", seed, cfg.name, r.memOver)
			}
			if cfg.name == configFIFO.name {
				fifoMax = r.maxWait
			}
			if cfg.name == configSmart.name && r.maxWait > fifoMax {
				t.Errorf("seed %d: the longest wait %s is longer than FIFO's %s", seed, r.maxWait, fifoMax)
			}
			if cfg.name == configSmart.name && r.waitByPrio[5] >= r.waitByPrio[0] {
				t.Errorf("seed %d: urgent jobs waited %s, normal %s", seed, r.waitByPrio[5], r.waitByPrio[0])
			}
		}
	}
	fmt.Fprintf(&table, "%-32s %5s %9s %9s %9s %9s %6s %7s\n", "mean of 5 seeds", "", "makespan", "mean wait", "", "max wait", "util", "preempt")
	for _, cfg := range configs {
		r := totals[cfg.name]
		fmt.Fprintf(&table, "%-32s %5s %9s %9s %9s %9s %5.0f%% %7d   urgent wait %s, normal %s\n", cfg.name, "", r.makespan.Round(time.Second), r.meanWait.Round(time.Second), "",
			r.maxWait, 100*r.util, r.preemptions, r.waitByPrio[5].Round(time.Second), r.waitByPrio[0].Round(time.Second))
	}
	t.Log(table.String())

	smart, fifo, reserve := totals[configSmart.name], totals[configFIFO.name], totals[configReserve.name]
	for _, base := range []*simResult{fifo, reserve} {
		if float64(smart.makespan) > 0.85*float64(base.makespan) {
			t.Errorf("makespan %s is not 15%% better than %s", smart.makespan, base.makespan)
		}
		if float64(smart.meanWait) > 0.7*float64(base.meanWait) {
			t.Errorf("mean wait %s is not 30%% better than %s", smart.meanWait, base.meanWait)
		}
	}
}

// Two requesters, the second bursting just after the first: with fair share the second gets
// about half the machines while both wait; without it, it waits for the whole first burst.
func TestSimulatorFairShare(t *testing.T) {
	typ := &simType{name: "job", project: "p", declared: res(2, 4), cpu: 2, mem: 3, dur: 5 * time.Minute}
	var jobs []*simJob
	for i := range 60 {
		who, at := "a", time.Duration(0)
		if i >= 30 {
			who, at = "b", 10*time.Second
		}
		jobs = append(jobs, &simJob{id: fmt.Sprintf("j%02d", i), seq: int64(i + 1), typ: typ, fair: who, arrive: t0.Add(at),
			cpu: 2, peak: 3 * gib, work: 300})
	}
	fair := configSmart
	fifo := configFIFO
	var line strings.Builder
	for _, cfg := range []simConfig{fifo, fair} {
		s := newSim(t, cfg, simMachines(), jobs, nil)
		r := s.run()
		fmt.Fprintf(&line, "\n%-20s requester b's share of CPU while both wait: %3.0f%%", cfg.name, 100*r.fairShareB)
		if cfg.name == fair.name && (r.fairShareB < 0.4 || r.fairShareB > 0.6) {
			t.Errorf("fair share: b got %.0f%%, want 40-60%%", 100*r.fairShareB)
		}
		if cfg.name == fifo.name && r.fairShareB > 0.2 {
			t.Errorf("fifo: b got %.0f%%", 100*r.fairShareB)
		}
	}
	t.Log(line.String())
}

// With every feature off, State behaves like the v0.1 first fit: the switches work.
func TestSimulatorSwitchesOff(t *testing.T) {
	a := newSim(t, configFIFO, simMachines(), mixedWorkload(9), map[string]int{"full": 1})
	history(a)
	ra := a.run()
	if ra.preemptions != 0 {
		t.Fatalf("preemption off but %d preemptions", ra.preemptions)
	}
	if math.IsNaN(ra.util) || ra.makespan <= 0 {
		t.Fatalf("result %+v", ra)
	}
}

// Classic starvation: a machine-sized job among a steady stream of small ones. First fit keeps
// the machine partly busy for as long as the stream lasts; the backfill shadow starts the big job
// as soon as the small jobs running when it arrived have ended.
func TestSimulatorNoStarvation(t *testing.T) {
	small := &simType{name: "small", project: "p", declared: res(2, 2), cpu: 2, mem: 1, dur: 3 * time.Minute}
	big := &simType{name: "big", project: "p", declared: res(8, 8), cpu: 8, mem: 6, dur: 10 * time.Minute}
	var jobs []*simJob
	for i := range 240 {
		jobs = append(jobs, &simJob{id: fmt.Sprintf("s%03d", i), seq: int64(i + 1), typ: small, fair: "a",
			arrive: t0.Add(time.Duration(i) * 30 * time.Second), cpu: 2, peak: gib, work: 180})
	}
	jobs = append(jobs, &simJob{id: "big", seq: 1000, typ: big, fair: "b", arrive: t0.Add(time.Minute), cpu: 8, peak: 6 * gib, work: 600})
	machines := func() []*simMachine { return []*simMachine{{name: "m", budget: res(8, 16)}} }
	var line strings.Builder
	for _, cfg := range []simConfig{configFIFO, configSmart} {
		s := newSim(t, cfg, machines(), jobs, nil)
		history(s)
		d := 3*time.Minute + simSetup
		s.samples["small"] = []Sample{{PeakMem: gib, AvgCPUs: 2, Duration: d}, {PeakMem: gib, AvgCPUs: 2, Duration: d}, {PeakMem: gib, AvgCPUs: 2, Duration: d}}
		s.run()
		b := s.job("big")
		wait := b.first.Sub(b.arrive)
		fmt.Fprintf(&line, "\n%-20s the big job waited %s", cfg.name, wait.Round(time.Second))
		if cfg.name == configSmart.name && wait > 5*time.Minute {
			t.Errorf("big job waited %s, want <= 5m (the small jobs running when it arrived)", wait)
		}
		if cfg.name == configFIFO.name && wait < time.Hour {
			t.Errorf("first fit should starve the big job for the length of the stream, waited %s", wait)
		}
	}
	t.Log(line.String())
}

// Without the reservation fallback (reserve_after 0) and with no history for the stream (its
// durations are unknown, bounded by the timeout), a big job that fits the machine badly amid a
// steady stream of small jobs still starts once the jobs running when it arrived have ended: the
// shadow is bounded by their timeouts, so no small job may take the machine's room meanwhile.
func TestSimulatorNoStarvationWithoutReservation(t *testing.T) {
	small := &simType{name: "fresh", project: "p", declared: res(2, 2), cpu: 2, mem: 1, dur: 3 * time.Minute}
	big := &simType{name: "wide", project: "p", declared: res(6, 14), cpu: 6, mem: 12, dur: 10 * time.Minute}
	var jobs []*simJob
	for i := range 240 {
		jobs = append(jobs, &simJob{id: fmt.Sprintf("s%03d", i), seq: int64(i + 1), typ: small, fair: "a",
			arrive: t0.Add(time.Duration(i) * 30 * time.Second), cpu: 2, peak: gib, work: 180})
	}
	jobs = append(jobs, &simJob{id: "big", seq: 1000, typ: big, fair: "b", arrive: t0.Add(time.Minute), cpu: 6, peak: 12 * gib, work: 600})
	cfg := configSmart
	cfg.name = "smart, reserve_after 0"
	cfg.policy.ReserveAfter = 0
	s := newSim(t, cfg, []*simMachine{{name: "m", budget: res(8, 16)}}, jobs, nil)
	s.run()
	b := s.job("big")
	wait := b.first.Sub(b.arrive)
	t.Logf("%s: the big job waited %s", cfg.name, wait.Round(time.Second))
	if wait > 5*time.Minute {
		t.Errorf("big job waited %s, want <= 5m (the small jobs running when it arrived)", wait)
	}
}

// The packing score's age and order terms, ablated: set PITLANE_ABLATION=1 to print the mean of
// 5 seeds of the mixed workload with each term off (slow; not part of the normal run).
func TestSimulatorPackingAblation(t *testing.T) {
	if os.Getenv("PITLANE_ABLATION") == "" {
		t.Skip("set PITLANE_ABLATION=1")
	}
	defer func(a, o float64) { weightAge, weightOrder = a, o }(weightAge, weightOrder)
	variants := []struct {
		name       string
		age, order float64
	}{{"age 0.3, order 0.2", 0.3, 0.2}, {"order 0", 0.3, 0}, {"age 0", 0, 0.2}, {"both 0", 0, 0}}
	var table strings.Builder
	fmt.Fprintf(&table, "\n%-20s %9s %9s %9s %9s\n", "packing score", "makespan", "mean wait", "max wait", "urgent")
	for _, v := range variants {
		weightAge, weightOrder = v.age, v.order
		var r simResult
		for _, seed := range []uint64{1, 2, 3, 4, 5} {
			s := newSim(t, configSmart, simMachines(), mixedWorkload(seed), map[string]int{"full": 1})
			history(s)
			x := s.run()
			r.makespan += x.makespan / 5
			r.meanWait += x.meanWait / 5
			r.maxWait = max(r.maxWait, x.maxWait)
			r.p95Wait += x.waitByPrio[5] / 5
		}
		fmt.Fprintf(&table, "%-20s %9s %9s %9s %9s\n", v.name, r.makespan.Round(time.Second), r.meanWait.Round(time.Second),
			r.maxWait, r.p95Wait.Round(time.Second))
	}
	t.Log(table.String())
}

// Other work on a machine's host: a burst that leaves less memory than Pitlane's budget. With
// respect_host_memory the machine takes only what the host has room for, so once the jobs it
// started before the burst have ended the host is never overcommitted; counting the budget
// alone keeps filling it. Every job still finishes (the burst ends).
func TestSimulatorHostMemory(t *testing.T) {
	typ := &simType{name: "suite", project: "p", declared: res(2, 4), cpu: 2, mem: 3.5, dur: 3 * time.Minute}
	var jobs []*simJob
	for i := range 120 {
		jobs = append(jobs, &simJob{id: fmt.Sprintf("j%03d", i), seq: int64(i + 1), typ: typ, fair: "a",
			arrive: t0.Add(time.Duration(i) * 20 * time.Second), cpu: 2, peak: 7 * gib / 2, work: 180})
	}
	burst, until := t0.Add(10*time.Minute), t0.Add(40*time.Minute)
	other := func(at time.Time) int64 { // 4 GiB, then 24 GiB for half an hour
		if !at.Before(burst) && at.Before(until) {
			return 24 * gib
		}
		return 4 * gib
	}
	// After the burst begins, jobs started before it may still be running for one job's length.
	grace := burst.Add(typ.dur + simSetup + simTick)
	var line strings.Builder
	for _, on := range []bool{false, true} {
		cfg := configSmart
		cfg.policy.HostMemory = on
		cfg.name = fmt.Sprintf("smart, respect_host_memory %v", on)
		m := &simMachine{name: "build-box", budget: res(8, 16), host: 32 * gib, other: other}
		s := newSim(t, cfg, []*simMachine{m}, jobs, nil)
		over := 0
		s.observe = func() {
			if s.now.After(grace) && s.actualMem(m, s.now)+other(s.now) > m.host {
				over++
			}
		}
		r := s.run()
		fmt.Fprintf(&line, "\n%-36s host overcommitted at %3d event times (%d after the first jobs ended), makespan %s",
			cfg.name, r.hostOver, over, r.makespan.Round(time.Second))
		if on && over > 0 {
			t.Errorf("%s: host overcommitted at %d event times after the burst's first jobs ended", cfg.name, over)
		}
		if !on && over == 0 {
			t.Errorf("%s: counting the budget alone should overcommit the host during the burst", cfg.name)
		}
	}
	t.Log(line.String())
}
