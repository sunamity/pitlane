package sched

import (
	"math"
	"strings"
	"testing"
	"time"
)

const gib = 1 << 30

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func res(cpus float64, memGiB float64) Resources {
	return Resources{CPUs: cpus, Mem: int64(memGiB * gib)}
}

func mach(name string, cpus, memGiB float64, labels ...string) Machine {
	return Machine{Name: name, State: Active, Online: true, Budget: res(cpus, memGiB), Labels: labels}
}

// busy adds a running job to m.
func busy(m Machine, id string, need Resources, started time.Time, est time.Duration) Machine {
	m.Running = append(m.Running, Running{ID: id, Project: "p", Need: need, Mem: need.Mem, Started: started, Est: est, EstP90: est})
	m.Used = m.Used.add(need)
	return m
}

func qj(id string, prio int, seq int64, need Resources) Job {
	return Job{ID: id, Priority: prio, Seq: seq, Need: need, Queued: t0, Project: "p", Fair: "alice"}
}

// first-fit policy: every smart feature off.
var plain = Policy{CPUOvercommit: 1, PackWindow: 1}

func state(p Policy, ms []Machine, q ...Job) *State {
	return &State{Now: t0, Machines: ms, Queue: q, Policy: p}
}

func pickID(t *testing.T, s *State, m string) string {
	t.Helper()
	d := s.Pick(m)
	if !d.OK {
		return ""
	}
	return d.Job.ID
}

func TestFitCapacity(t *testing.T) {
	m := busy(mach("m", 6, 16), "r", res(4, 10), t0, 0)
	cases := []struct {
		name string
		need Resources
		want bool
	}{
		{"exact fit", res(2, 6), true},
		{"too many cpus", res(2.5, 1), false},
		{"too much memory", res(1, 7), false},
		{"fractional", res(0.5, 1), true},
	}
	for _, c := range cases {
		s := state(plain, []Machine{m}, qj("a", 0, 1, c.need))
		if got := s.Eligible("m", s.Queue[0]); got != c.want {
			t.Errorf("%s: Eligible = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestFitFloatRounding(t *testing.T) {
	m := mach("m", 0.3, 1)
	m.Used = Resources{CPUs: 0.1 + 0.1}
	s := state(plain, []Machine{m}, qj("a", 0, 1, Resources{CPUs: 0.1}))
	if !s.Eligible("m", s.Queue[0]) {
		t.Fatal("0.1+0.1+0.1 should fit a 0.3 budget")
	}
}

func TestFreeNeverNegative(t *testing.T) {
	m := mach("m", 2, 2)
	m.Used = res(3, 3)
	if f := m.Free(); f.CPUs != 0 || f.Mem != 0 {
		t.Fatalf("Free = %+v", f)
	}
}

func TestLabelsAndStates(t *testing.T) {
	j := qj("a", 0, 1, res(1, 1))
	j.Requires = []string{"arm64"}
	s := state(plain, []Machine{mach("m", 8, 8, "linux", "arm64")}, j)
	if pickID(t, s, "m") != "a" {
		t.Fatal("subset of labels should fit")
	}
	j.Requires = []string{"arm64", "gpu"}
	if pickID(t, state(plain, []Machine{mach("m", 8, 8, "linux", "arm64")}, j), "m") != "" {
		t.Fatal("missing label should not fit")
	}
	for _, st := range []string{Draining, Paused, ""} {
		m := mach("m", 8, 8)
		m.State = st
		if pickID(t, state(plain, []Machine{m}, qj("a", 0, 1, res(1, 1))), "m") != "" {
			t.Errorf("state %q should take no jobs", st)
		}
	}
}

// CPU may be overcommitted by the policy's factor; memory never.
func TestOvercommit(t *testing.T) {
	m := busy(mach("m", 8, 16), "r", res(8, 4), t0, 0)
	p := plain
	p.CPUOvercommit = 1.25
	if pickID(t, state(p, []Machine{m}, qj("a", 0, 1, res(2, 1))), "m") != "a" {
		t.Fatal("2 more cpus fit 8 x 1.25")
	}
	if pickID(t, state(p, []Machine{m}, qj("a", 0, 1, res(2.5, 1))), "m") != "" {
		t.Fatal("2.5 more cpus exceed 8 x 1.25")
	}
	m = busy(mach("m", 8, 16), "r", res(1, 12), t0, 0)
	if pickID(t, state(p, []Machine{m}, qj("a", 0, 1, res(1, 5))), "m") != "" {
		t.Fatal("memory is never overcommitted")
	}
}

// A running job holds the larger of its scheduled and its measured memory, and frees that when
// it ends.
func TestHeldMemory(t *testing.T) {
	outgrown := func() Machine { // the running job outgrew its estimate: 13 GiB in use
		m := mach("m", 8, 16)
		m.Running = []Running{{ID: "r", Need: res(1, 4), Mem: 13 * gib, Started: t0, Est: 10 * time.Minute, EstP90: 10 * time.Minute}}
		m.Used = Resources{CPUs: 1, Mem: 13 * gib}
		return m
	}
	if pickID(t, state(plain, []Machine{outgrown()}, qj("a", 0, 1, res(1, 4))), "m") != "" {
		t.Fatal("13 GiB held + 4 GiB exceeds 16 GiB")
	}
	m := busy(mach("m", 8, 16), "r", res(1, 4), t0, 0) // measured below its schedule: the schedule counts
	if pickID(t, state(plain, []Machine{m}, qj("a", 0, 1, res(1, 12))), "m") != "a" {
		t.Fatal("4 GiB scheduled + 12 GiB fits 16 GiB")
	}
	// When it ends it frees what it holds, so a 14 GiB job has room then.
	p := plain
	p.Backfill = true
	s := state(p, []Machine{outgrown()}, qj("big", 0, 1, res(1, 14)))
	if sh, ok := s.Shadow(); !ok || !sh.At.Equal(t0.Add(10*time.Minute)) {
		t.Fatalf("shadow: %+v %v", sh, ok)
	}
}

func TestClassLimit(t *testing.T) {
	limits := map[string]int{"full": 1, "off": 0}
	if !ClassOpen("", 0, limits) || !ClassOpen("other", 9, limits) {
		t.Error("no class, or a class without limit, is open")
	}
	if !ClassOpen("full", 0, limits) || ClassOpen("full", 1, limits) {
		t.Error("full: open at 0, closed at 1")
	}
	if ClassOpen("off", 0, limits) {
		t.Error("limit 0 holds the class")
	}
	full := qj("full", 9, 1, res(6, 24))
	full.Class = "full"
	p := plain
	p.Limits = map[string]int{"full": 1}
	m := busy(mach("m", 16, 64), "r", res(1, 1), t0, 0)
	m.Running[0].Class = "full"
	s := state(p, []Machine{m}, full, qj("unit", 0, 2, res(2, 4)))
	if pickID(t, s, "m") != "unit" {
		t.Fatal("class at its limit is skipped")
	}
}

func TestClassLimitPerMachine(t *testing.T) {
	p := plain
	p.Limits = map[string]int{"full": 1}
	f := func(id string, seq int64) Job {
		j := qj(id, 0, seq, res(1, 1))
		j.Class = "full"
		return j
	}
	// m1 already runs a full job; m2 is free.
	m1 := busy(mach("m1", 16, 64), "r", res(1, 1), t0, 0)
	m1.Running[0].Class = "full"
	s := state(p, []Machine{m1, mach("m2", 16, 64)}, f("a", 1))
	if d := s.Pick("m1"); d.OK {
		t.Fatalf("m1 is at its limit: %+v", d)
	}
	if got := pickID(t, s, "m2"); got != "a" {
		t.Fatalf("m2 has room: %q", got)
	}
	if w := s.Explain()["a"]; w.Reason != "starting" {
		t.Fatalf("a starts on m2: %+v", w)
	}
	// Both machines run one: the queued job waits, and says so.
	m2 := busy(mach("m2", 16, 64), "r2", res(1, 1), t0, 0)
	m2.Running[0].Class = "full"
	s = state(p, []Machine{m1, m2}, f("a", 1))
	if s.Pick("m1").OK || s.Pick("m2").OK {
		t.Fatal("every machine is at its limit")
	}
	if w := s.Explain()["a"]; w.Reason != "full class at limit on every machine" {
		t.Fatalf("reason: %+v", w)
	}
	// Two queued jobs: each idle machine takes one, never two on one machine.
	s = state(p, []Machine{mach("m1", 16, 64), mach("m2", 16, 64)}, f("a", 1), f("b", 2))
	if got := pickID(t, s, "m1"); got != "a" {
		t.Fatalf("m1: %q", got)
	}
	m1 = busy(mach("m1", 16, 64), "a", res(1, 1), t0, 0)
	m1.Running[0].Class = "full"
	s = state(p, []Machine{m1, mach("m2", 16, 64)}, f("b", 2))
	if s.Pick("m1").OK {
		t.Fatal("m1 takes no second full job")
	}
	if got := pickID(t, s, "m2"); got != "b" {
		t.Fatalf("m2: %q", got)
	}
}

func TestPriorityThenFIFO(t *testing.T) {
	ms := []Machine{mach("m", 8, 32)}
	q := []Job{qj("late", 0, 3, res(1, 1)), qj("early", 0, 1, res(1, 1)), qj("mid", 0, 2, res(1, 1))}
	if got := pickID(t, state(plain, ms, q...), "m"); got != "early" {
		t.Fatalf("FIFO: got %s", got)
	}
	q = append(q, qj("urgent", 5, 9, res(1, 1)))
	s := state(plain, ms, q...)
	if got := pickID(t, s, "m"); got != "urgent" {
		t.Fatalf("priority: got %s", got)
	}
	if s.Queue[0].ID != "late" {
		t.Fatal("Pick must not reorder the caller's queue")
	}
}

func TestSkipsWhatDoesNotFit(t *testing.T) {
	s := state(plain, []Machine{mach("m", 4, 8)}, qj("big", 1, 1, res(6, 1)), qj("small", 0, 2, res(2, 2)))
	if got := pickID(t, s, "m"); got != "small" {
		t.Fatalf("got %q, want small", got)
	}
	if pickID(t, state(plain, []Machine{mach("m", 1, 1)}), "m") != "" {
		t.Fatal("empty queue")
	}
}

// Within a priority, the requester with less recent usage goes first, and a burst from one
// requester is interleaved with another's.
func TestFairShare(t *testing.T) {
	var q []Job
	for i := range 4 {
		j := qj("a"+string(rune('0'+i)), 0, int64(i+1), res(1, 1))
		j.Fair = "alice"
		q = append(q, j)
	}
	for i := range 2 {
		j := qj("b"+string(rune('0'+i)), 0, int64(10+i), res(1, 1))
		j.Fair = "bob"
		q = append(q, j)
	}
	urgent := qj("u", 5, 20, res(1, 1))
	urgent.Fair = "alice"
	q = append(q, urgent)
	s := state(plain, []Machine{mach("m", 1, 1)}, q...)
	s.Fair = map[string]float64{"alice": 0, "bob": 0}
	var got []string
	for _, j := range s.Order() {
		got = append(got, j.ID)
	}
	if want := "u a0 b0 a1 b1 a2 a3"; strings.Join(got, " ") != want {
		t.Fatalf("order %v, want %s", got, want)
	}
	// Alice used a lot lately: Bob goes first within the tier.
	s = state(plain, []Machine{mach("m", 1, 1)}, q...)
	s.Fair = map[string]float64{"alice": 3600}
	if o := s.Order(); o[0].ID != "u" || o[1].ID != "b0" || o[2].ID != "b1" {
		t.Fatalf("heavy user goes last within the tier: %v", o)
	}
	// Fair share off: plain FIFO.
	s = state(plain, []Machine{mach("m", 1, 1)}, q...)
	if o := s.Order(); o[1].ID != "a0" || o[2].ID != "a1" {
		t.Fatalf("fair share off: %v", o)
	}
}

// Packing: the machine takes, among the first pack_window fitting jobs, the one that best
// complements what runs there.
func TestPackByFit(t *testing.T) {
	m := busy(mach("m", 8, 32), "r", res(6, 4), t0, 0) // CPU-heavy work runs: 2 cpus, 28 GiB free
	cpuJob := qj("cpu", 0, 1, res(2, 1))
	memJob := qj("mem", 0, 2, res(1, 24))
	p := plain
	p.PackWindow = 8
	if got := pickID(t, state(p, []Machine{m}, cpuJob, memJob), "m"); got != "mem" {
		t.Fatalf("packing picks the memory-heavy job that uses what is free: %s", got)
	}
	if got := pickID(t, state(plain, []Machine{m}, cpuJob, memJob), "m"); got != "cpu" {
		t.Fatalf("pack_window 1 is first fit: %s", got)
	}
	// Priority dominates: never a lower tier while a higher-tier job fits.
	cpuJob.Priority = 1
	if got := pickID(t, state(p, []Machine{m}, cpuJob, memJob), "m"); got != "cpu" {
		t.Fatalf("higher tier first: %s", got)
	}
}

// Cache warmth breaks near-ties; age wins over a small fit difference.
func TestPackWarmAndAge(t *testing.T) {
	m := mach("m", 8, 32)
	m.Warm = map[string]bool{"warm": true}
	a, b := qj("cold", 0, 1, res(2, 8)), qj("warm", 0, 2, res(2, 8))
	b.Project = "warm"
	p := plain
	p.PackWindow = 8
	if got := pickID(t, state(p, []Machine{m}, a, b), "m"); got != "warm" {
		t.Fatalf("warm project preferred on equal fit: %s", got)
	}
	old, fresh := qj("old", 0, 1, res(2, 8)), qj("fresh", 0, 2, res(2.4, 9))
	old.Queued = t0.Add(-20 * time.Minute)
	if got := pickID(t, state(p, []Machine{m}, old, fresh), "m"); got != "old" {
		t.Fatalf("an old job beats a slightly better fit: %s", got)
	}
}

// After starve_after a job is served in order, whatever the score.
func TestStarvationGuard(t *testing.T) {
	m := mach("m", 8, 32)
	small, big := qj("small", 0, 1, res(1, 1)), qj("big", 0, 2, res(8, 32))
	small.Queued = t0.Add(-11 * time.Minute)
	p := plain
	p.PackWindow = 8
	if got := pickID(t, state(p, []Machine{m}, small, big), "m"); got != "big" {
		t.Fatalf("without the guard the big job fills the machine: %s", got)
	}
	p.StarveAfter = 10 * time.Minute
	if got := pickID(t, state(p, []Machine{m}, small, big), "m"); got != "small" {
		t.Fatalf("starving job first: %s", got)
	}
	// It goes ahead of fair share too.
	small.Fair, big.Fair = "heavy", "light"
	s := state(p, []Machine{m}, small, big)
	s.Fair = map[string]float64{"heavy": 1e6}
	if o := s.Order(); o[0].ID != "small" {
		t.Fatalf("starving job first in order: %v", o)
	}
}

// EASY backfill: the machine the head job will use takes only jobs predicted to end before the
// head can start there, or that leave room for it. Others backfill freely.
func TestBackfillShadow(t *testing.T) {
	m1 := busy(mach("m1", 8, 32), "r1", res(6, 8), t0.Add(-5*time.Minute), 15*time.Minute) // frees at +10m
	m2 := busy(mach("m2", 8, 32), "r2", res(6, 8), t0, time.Hour)                          // frees at +60m
	head := qj("head", 0, 1, res(7, 8))
	short := qj("short", 0, 2, res(2, 2))
	short.Est, short.EstP90 = 5*time.Minute, 8*time.Minute
	short.Seq = 3
	long := qj("long", 0, 2, res(2, 2))
	long.Est, long.EstP90 = 20*time.Minute, 30*time.Minute
	p := plain
	p.Backfill = true
	s := state(p, []Machine{m1, m2}, head, long, short)
	sh, ok := s.Shadow()
	if !ok || sh.Head.ID != "head" || sh.Machine != "m1" || !sh.At.Equal(t0.Add(10*time.Minute)) || sh.Fallback {
		t.Fatalf("shadow: %+v %v", sh, ok)
	}
	if got := pickID(t, s, "m1"); got != "short" {
		t.Fatalf("m1 takes only the job that ends before the shadow time: %s", got)
	}
	if got := pickID(t, s, "m2"); got != "long" {
		t.Fatalf("m2 backfills freely: %s", got)
	}
	// A job with unknown duration may use m1 only if it leaves room for the head.
	unknown := qj("unknown", 0, 2, res(2, 2))
	s = state(p, []Machine{m1, m2}, head, unknown)
	if got := pickID(t, s, "m1"); got != "" {
		t.Fatalf("m1 must keep room for the head: %s", got)
	}
	m1big := busy(mach("m1", 12, 32), "r1", res(6, 8), t0.Add(-5*time.Minute), 15*time.Minute)
	s = state(p, []Machine{m1big, m2}, head, unknown)
	if got := pickID(t, s, "m1"); got != "unknown" {
		t.Fatalf("12-cpu m1 leaves room for the head after a 2-cpu job: %s", got)
	}
	// A job that outran its p90 is predicted to end shortly (a quarter of its estimate), not at
	// its timeout: the head's machine keeps long jobs off.
	late := mach("m1", 8, 32)
	late.Running = []Running{{ID: "r", Need: res(6, 8), Mem: 8 * gib, Started: t0.Add(-time.Hour), Est: 10 * time.Minute, EstP90: 20 * time.Minute, Timeout: 2 * time.Hour}}
	late.Used = res(6, 8)
	s = state(p, []Machine{late}, head, long)
	if sh, _ := s.Shadow(); !sh.At.Equal(t0.Add(150 * time.Second)) {
		t.Fatalf("overrun job predicted to end in Est/4: %v", sh.At.Sub(t0))
	}
	if got := pickID(t, s, "m1"); got != "" {
		t.Fatalf("a long job must not take the head's machine while the overrunning job ends: %s", got)
	}
	late.Running[0].Timeout = time.Hour + time.Minute
	if sh, _ := state(p, []Machine{late}, head).Shadow(); !sh.At.Equal(t0.Add(time.Minute)) {
		t.Fatalf("the timeout caps the extension: %v", sh.At.Sub(t0))
	}
}

// Without duration estimates the reserve_after reservation applies (the earlier rule).
func TestReservationFallback(t *testing.T) {
	big := Job{ID: "big", Seq: 1, Need: res(4, 1), Queued: t0}
	small := Job{ID: "small", Seq: 2, Need: res(1, 1), Queued: t0.Add(time.Minute)}
	m1 := busy(mach("m1", 4, 64), "r1", res(2, 0), t0, 0) // could fit big once its job ends
	m3 := busy(mach("m3", 4, 64), "r3", res(3, 0), t0, 0) // further from it
	tiny := mach("tiny", 2, 64)
	p := plain
	p.Backfill = true
	p.ReserveAfter = 10 * time.Minute
	at := func(d time.Duration) *State {
		s := state(p, []Machine{m1, m3, tiny}, small, big)
		s.Now = t0.Add(d)
		return s
	}
	if got := pickID(t, at(5*time.Minute), "m1"); got != "small" {
		t.Fatalf("before reserve_after: %s", got)
	}
	s := at(11 * time.Minute)
	if sh, ok := s.Shadow(); !ok || !sh.Fallback || sh.Head.ID != "big" || sh.Machine != "m1" {
		t.Fatalf("reservation: %+v %v", sh, ok)
	}
	if got := pickID(t, s, "m1"); got != "" {
		t.Fatalf("holder backfilled %s", got)
	}
	for _, m := range []string{"m3", "tiny"} {
		if got := pickID(t, s, m); got != "small" {
			t.Fatalf("%s: %s", m, got)
		}
	}
	// No machine could ever fit it: nothing is reserved.
	huge := big
	huge.Need = res(16, 1)
	s = state(p, []Machine{m1, m3, tiny}, small, huge)
	s.Now = t0.Add(time.Hour)
	if got := pickID(t, s, "m1"); got != "small" {
		t.Fatalf("unplaceable job reserves nothing: %s", got)
	}
	// An offline machine with room neither takes it nor stops the reservation.
	laptop := mach("laptop", 8, 64)
	laptop.Online = false
	s = state(p, []Machine{m1, laptop}, small, big)
	s.Now = t0.Add(time.Hour)
	if sh, ok := s.Shadow(); !ok || sh.Machine != "m1" {
		t.Fatalf("offline room: %+v %v", sh, ok)
	}
}

// Machine choice: the only machine that can ever fit a waiting big job leaves a small job to a
// smaller machine that is waiting; a hold ends after hold_max.
func TestHoldForBetterMachine(t *testing.T) {
	bigM := mach("big", 16, 64)
	smallM := mach("small", 4, 8)
	smallM.Waiting = true
	bigJob := qj("bigjob", 0, 1, res(16, 32))
	bigJob.Class = "full"
	small := qj("small", 0, 2, res(2, 2))
	p := plain
	p.HoldMax = 15 * time.Second
	p.Limits = map[string]int{"full": 0} // the big job waits for its class
	s := state(p, []Machine{bigM, smallM}, bigJob, small)
	d := s.Pick("big")
	if d.OK || !s.NextChange().Equal(t0.Add(15*time.Second)) {
		t.Fatalf("big machine holds the small job for the small machine: %+v, next change %v", d, s.NextChange())
	}
	if got := pickID(t, s, "small"); got != "small" {
		t.Fatalf("small machine takes it: %s", got)
	}
	if w := s.Explain()["small"]; w.Reason != "starting" {
		t.Fatalf("explain: %+v", w)
	}
	s = state(p, []Machine{bigM, smallM}, bigJob, small)
	s.Now = t0.Add(15 * time.Second)
	if got := pickID(t, s, "big"); got != "small" {
		t.Fatalf("after hold_max the big machine takes it: %s", got)
	}
	// The small machine not waiting: no hold.
	smallM.Waiting = false
	if got := pickID(t, state(p, []Machine{bigM, smallM}, bigJob, small), "big"); got != "small" {
		t.Fatalf("no waiting machine to leave it to: %s", got)
	}
	// The small machine frees up within hold_max: the scarce big machine waits for it.
	soon := busy(mach("small", 4, 8), "r", res(4, 4), t0.Add(-time.Minute), time.Minute+10*time.Second)
	if d := state(p, []Machine{bigM, soon}, bigJob, small).Pick("big"); d.OK {
		t.Fatalf("held for a machine that frees in 10s: %+v", d)
	}
	soon = busy(mach("small", 4, 8), "r", res(4, 4), t0.Add(-time.Minute), 5*time.Minute)
	if got := pickID(t, state(p, []Machine{bigM, soon}, bigJob, small), "big"); got != "small" {
		t.Fatalf("not held for a machine that frees after hold_max: %s", got)
	}
	// hold_max 0 never holds.
	smallM.Waiting = true
	p.HoldMax = 0
	if got := pickID(t, state(p, []Machine{bigM, smallM}, bigJob, small), "big"); got != "small" {
		t.Fatalf("holds off: %s", got)
	}
}

// Warmth: a cold machine leaves a job to a waiting warm one, never the other way round.
func TestHoldWarmNoPingPong(t *testing.T) {
	cold, warm := mach("cold", 8, 32), mach("warm", 8, 32)
	cold.Waiting, warm.Waiting = true, true
	warm.Warm = map[string]bool{"p": true}
	p := plain
	p.HoldMax = 15 * time.Second
	s := state(p, []Machine{cold, warm}, qj("a", 0, 1, res(2, 2)))
	if got := pickID(t, s, "cold"); got != "" {
		t.Fatalf("cold machine holds for the warm one: %s", got)
	}
	if got := pickID(t, s, "warm"); got != "a" {
		t.Fatalf("warm machine takes it: %s", got)
	}
	both := warm
	both.Name = "warm2"
	s = state(p, []Machine{warm, both}, qj("a", 0, 1, res(2, 2)))
	if pickID(t, s, "warm") != "a" || pickID(t, s, "warm2") != "a" {
		t.Fatal("equal machines never defer to each other")
	}
}

// A provisioned cloud worker leaves a job to a waiting machine of the org's own, even a cold one
// when it is warm, and takes it once no base machine has room.
func TestHoldBaseOverProvisioned(t *testing.T) {
	base, cloud := mach("base", 8, 32), mach("cloud", 8, 32)
	base.Waiting, cloud.Waiting = true, true
	cloud.Provisioned = true
	cloud.Warm = map[string]bool{"p": true}
	p := plain
	p.HoldMax = 15 * time.Second
	p.OverflowAfter = 30 * time.Minute
	s := state(p, []Machine{base, cloud}, qj("a", 0, 1, res(2, 2)))
	if got := pickID(t, s, "cloud"); got != "" {
		t.Fatalf("cloud worker takes a job a waiting base machine takes: %s", got)
	}
	if got := pickID(t, s, "base"); got != "a" {
		t.Fatalf("base machine takes it: %s", got)
	}
	// The base machine frees up within the hold: the cloud worker waits for it.
	soon := busy(mach("base", 4, 8), "r", res(4, 4), t0.Add(-time.Minute), time.Minute+10*time.Second)
	if d := state(p, []Machine{soon, cloud}, qj("a", 0, 1, res(2, 2))).Pick("cloud"); d.OK {
		t.Fatalf("cloud worker took a job a base machine has room for in 10s: %+v", d)
	}
	// The base machine is busy for long: the overflow goes to the cloud worker.
	full := busy(mach("base", 4, 8), "r", res(4, 4), t0.Add(-time.Minute), time.Hour)
	if got := pickID(t, state(p, []Machine{full, cloud}, qj("a", 0, 1, res(2, 2))), "cloud"); got != "a" {
		t.Fatalf("cloud worker does not take the overflow: %s", got)
	}
}

// Overflow jobs are those no machine of the org's own is predicted to start before they have
// waited OverflowAfter, or could ever run: they decide when a new cloud worker starts. A worker
// that is up takes any job it may run, overflow or not.
func TestOverflow(t *testing.T) {
	cloud := mach("cloud", 8, 32, "cloud")
	cloud.Waiting, cloud.Provisioned = true, true
	p := plain
	p.OverflowAfter = time.Hour
	a := qj("a", 0, 1, res(2, 2))
	// The base machine frees up in 50m and a was just queued: within the hour, so a stays with it.
	soon := busy(mach("base", 4, 8), "r", res(4, 4), t0.Add(-10*time.Minute), time.Hour)
	s := state(p, []Machine{soon, cloud}, a)
	if _, ok := s.Overflow()["a"]; ok {
		t.Fatalf("a job starting in 50m on a base machine is overflow: %v", s.Overflow())
	}
	if got := pickID(t, s, "cloud"); got != "a" {
		t.Fatalf("the idle cloud worker left a job waiting for a base machine: %q", got)
	}
	// It frees up in 2h: a is overflow, and the cloud worker takes it.
	late := busy(mach("base", 4, 8), "r", res(4, 4), t0.Add(-10*time.Minute), 2*time.Hour+10*time.Minute)
	s = state(p, []Machine{late, cloud}, a)
	if ov := s.Overflow(); ov["a"] != 2*time.Hour {
		t.Fatalf("a job starting in 2h on a base machine is not overflow with that wait: %v", ov)
	}
	if got := pickID(t, s, "cloud"); got != "a" {
		t.Fatalf("the cloud worker did not take the overflow job: %s", got)
	}
	// No base machine could run it (labels): overflow at once.
	c := qj("c", 0, 1, res(2, 2))
	c.Requires = []string{"cloud"}
	if ov := state(p, []Machine{mach("base", 4, 8), cloud}, c).Overflow(); ov["c"] != NoOwnMachine {
		t.Fatalf("a job no base machine can run: %v", ov)
	}
	if got := pickID(t, state(p, []Machine{mach("base", 4, 8), cloud}, c), "cloud"); got != "c" {
		t.Fatalf("a job only the cloud worker can run: %s", got)
	}
	// No prediction for a base machine that could run it (no durations): not overflow until it
	// has waited longer than the threshold.
	unknown := busy(mach("base", 4, 8), "r", res(4, 4), t0.Add(-10*time.Minute), 0)
	if ov := state(p, []Machine{unknown, cloud}, a).Overflow(); len(ov) != 0 {
		t.Fatalf("a job without a prediction that just came is overflow: %v", ov)
	}
	old := a
	old.Queued = t0.Add(-90 * time.Minute)
	if ov := state(p, []Machine{unknown, cloud}, old).Overflow(); ov["a"] != 90*time.Minute {
		t.Fatalf("a job without a prediction that waited 90m is not overflow: %v", ov)
	}
	if got := pickID(t, state(p, []Machine{unknown, cloud}, old), "cloud"); got != "a" {
		t.Fatalf("the cloud worker did not take a job that waited past the threshold: %s", got)
	}
	// Off (no cloud workers configured): nothing is overflow, and a cloud worker still there
	// takes no new job, not even one only it could run.
	if ov := state(plain, []Machine{late, cloud}, a).Overflow(); ov != nil {
		t.Fatalf("overflow while off: %v", ov)
	}
	if got := pickID(t, state(plain, []Machine{late, cloud}, a), "cloud"); got != "" {
		t.Fatalf("a cloud worker took a job while overflow is off: %s", got)
	}
	if got := pickID(t, state(plain, []Machine{mach("base", 4, 8), cloud}, c), "cloud"); got != "" {
		t.Fatalf("a cloud worker took a job only it could run while overflow is off: %s", got)
	}
}

// A running job far past its usual duration is always "about to end": the prediction for the
// jobs behind it slips by a few minutes on every pass. The time a job has waited counts toward
// the threshold, so such a job still becomes overflow.
func TestOverflowCountsTimeWaited(t *testing.T) {
	cloud := mach("cloud", 8, 32, "cloud")
	cloud.Waiting, cloud.Provisioned = true, true
	p := plain
	p.OverflowAfter = 15 * time.Minute
	base := mach("base", 8, 38)
	base.JobLimit = 2
	// A long job past its p90 (ends "in 3m30s", a quarter of its p75, on every pass) and a short
	// one ending in 5m30s.
	base.Running = []Running{
		{ID: "long", Project: "p", Need: res(4, 13), Mem: int64(13 * gib), Started: t0.Add(-26 * time.Minute),
			Est: 14 * time.Minute, EstP90: 20 * time.Minute},
		{ID: "short", Project: "p", Need: res(3, 17), Mem: int64(17 * gib), Started: t0.Add(-5 * time.Minute),
			Est: 10*time.Minute + 30*time.Second, EstP90: 13 * time.Minute},
	}
	base.Used = res(7, 30)
	a := qj("a", 0, 1, res(3, 17))
	a.Queued = t0.Add(-21 * time.Minute)
	b := qj("b", 0, 2, res(3, 17))
	b.Queued = t0.Add(-time.Minute)
	if w := state(p, []Machine{base}, a, b).Explain()["a"]; w.Start != t0.Add(3*time.Minute+30*time.Second) {
		t.Fatalf("a's predicted start on the base machine: %v (%s)", w.Start.Sub(t0), w.Reason)
	}
	s := state(p, []Machine{base, cloud}, a, b)
	ov := s.Overflow()
	if ov["a"] != 24*time.Minute+30*time.Second {
		t.Fatalf("a waited 21m and is predicted to start in 3m30s, past the 15m threshold: %v", ov)
	}
	if _, ok := ov["b"]; ok {
		t.Fatalf("b waited 1m and is predicted to start within the threshold: %v", ov)
	}
	if got := pickID(t, s, "cloud"); got != "a" {
		t.Fatalf("the cloud worker did not take the job that waited past the threshold: %q", got)
	}
	// A job one of the org's machines starts now stays with it, however long it waited.
	free := base
	free.Running, free.Used = base.Running[1:], res(3, 17)
	if ov := state(p, []Machine{free, cloud}, a).Overflow(); len(ov) != 0 {
		t.Fatalf("a job starting now on a base machine is overflow: %v", ov)
	}
}

// A job that waited, ran and lost its lease (or was preempted) entered the queue again: its wait
// before that attempt counts toward the overflow threshold too, so the requeue does not start
// its clock again.
func TestOverflowCountsEarlierWaits(t *testing.T) {
	cloud := mach("cloud", 8, 32, "cloud")
	cloud.Waiting, cloud.Provisioned = true, true
	p := plain
	p.OverflowAfter = 15 * time.Minute
	base := mach("base", 8, 38)
	base.JobLimit = 1
	// One job runs there, predicted to end in 10m.
	base.Running = []Running{{ID: "r", Project: "p", Need: res(4, 13), Mem: int64(13 * gib), Started: t0.Add(-10 * time.Minute),
		Est: 20 * time.Minute, EstP90: 26 * time.Minute}}
	base.Used = res(4, 13)
	c := qj("c", 0, 1, res(4, 13))
	c.Queued = t0.Add(-time.Minute) // requeued a minute ago: 11m from there
	if ov := state(p, []Machine{base, cloud}, c).Overflow(); len(ov) != 0 {
		t.Fatalf("11m from its last entry is within the threshold: %v", ov)
	}
	c.Waited = 8 * time.Minute // but it had waited 8m before the attempt that was lost
	if ov := state(p, []Machine{base, cloud}, c).Overflow(); ov["c"] != 19*time.Minute {
		t.Fatalf("c waited 8m before and 1m now, and starts in 10m: %v", ov)
	}
}

// A cloud worker that is up takes the next job it may run at once, by priority, however short
// the job's wait: the threshold decides only when a worker starts. Class limits and labels
// still hold, and with overflow off it takes nothing new.
func TestCloudWorkerTakesAnyJob(t *testing.T) {
	cloud := mach("cloud", 8, 32, "cloud")
	cloud.Waiting, cloud.Provisioned = true, true
	p := plain
	p.OverflowAfter = 15 * time.Minute
	// The base machine frees up in 10m: neither job is predicted to wait past the threshold.
	base := busy(mach("base", 4, 8), "r", res(4, 4), t0.Add(-10*time.Minute), 20*time.Minute)
	low := qj("low", 0, 1, res(2, 2))
	low.Queued = t0.Add(-3 * time.Minute)
	high := qj("high", 5, 2, res(2, 2))
	high.Queued = t0.Add(-time.Minute) // waited 1m: far from the threshold
	s := state(p, []Machine{base, cloud}, low, high)
	if ov := s.Overflow(); len(ov) != 0 {
		t.Fatalf("no job waited long enough to be overflow: %v", ov)
	}
	if got := pickID(t, s, "cloud"); got != "high" {
		t.Fatalf("the idle cloud worker must take the waiting job with the highest priority: %q", got)
	}
	// A class at its limit on the worker stays closed there.
	pl := p
	pl.Limits = map[string]int{"full": 1}
	full := qj("full", 0, 1, res(2, 2))
	full.Class, full.Queued = "full", t0.Add(-time.Minute)
	worker := cloud
	worker.Running = []Running{{ID: "f0", Project: "p", Class: "full", Need: res(2, 2), Mem: int64(2 * gib), Started: t0.Add(-time.Minute)}}
	worker.Used = res(2, 2)
	if got := pickID(t, state(pl, []Machine{base, worker}, full), "cloud"); got != "" {
		t.Fatalf("the cloud worker took a full job past the class limit: %q", got)
	}
	if got := pickID(t, state(pl, []Machine{base, cloud}, full), "cloud"); got != "full" {
		t.Fatalf("an idle cloud worker below the class limit: %q", got)
	}
	// A job whose labels the worker lacks stays queued.
	gpu := qj("gpu", 0, 1, res(2, 2))
	gpu.Requires = []string{"gpu"}
	if got := pickID(t, state(p, []Machine{base, cloud}, gpu), "cloud"); got != "" {
		t.Fatalf("the cloud worker took a job it lacks the labels for: %q", got)
	}
	// Overflow off: a worker still there takes nothing new.
	if got := pickID(t, state(plain, []Machine{base, cloud}, high), "cloud"); got != "" {
		t.Fatalf("a cloud worker took a job while overflow is off: %q", got)
	}
}

func TestPreempt(t *testing.T) {
	m := mach("m", 8, 32)
	m.Running = []Running{
		{ID: "old", Priority: 0, Need: res(4, 8), Mem: 8 * gib, Started: t0.Add(-30 * time.Minute), Preemptible: true},
		{ID: "new", Priority: 0, Need: res(4, 8), Mem: 8 * gib, Started: t0.Add(-1 * time.Minute), Preemptible: true},
	}
	m.Used = res(8, 16)
	urgent := qj("urgent", 5, 1, res(4, 4))
	urgent.Queued = t0.Add(-3 * time.Minute)
	p := plain
	p.PreemptAfter = 2 * time.Minute
	vs := state(p, []Machine{m}, urgent).Preempt()
	if len(vs) != 1 || vs[0].JobID != "new" || vs[0].For != "urgent" || vs[0].Machine != "m" {
		t.Fatalf("least progress first: %+v", vs)
	}
	// Not before preempt_after; not for an equal priority; not a non-preemptible job.
	urgent.Queued = t0.Add(-time.Minute)
	if vs := state(p, []Machine{m}, urgent).Preempt(); len(vs) != 0 {
		t.Fatalf("too early: %+v", vs)
	}
	urgent.Queued = t0.Add(-3 * time.Minute)
	urgent.Priority = 0
	if vs := state(p, []Machine{m}, urgent).Preempt(); len(vs) != 0 {
		t.Fatalf("same priority: %+v", vs)
	}
	urgent.Priority = 5
	m.Running[1].Preemptible = false
	if vs := state(p, []Machine{m}, urgent).Preempt(); len(vs) != 1 || vs[0].JobID != "old" {
		t.Fatalf("only preemptible jobs: %+v", vs)
	}
	// Once a victim is being stopped for it, nothing more is preempted, and the room it frees
	// goes to the urgent job, not to a backfill.
	m.Running[1].Preemptible = true
	m.Running[1].Stop = Stop{Reason: StopPreempt, For: "urgent"}
	filler := qj("filler", 0, 2, res(1, 1))
	s := state(p, []Machine{m}, urgent, filler)
	if vs := s.Preempt(); len(vs) != 0 {
		t.Fatalf("already in progress: %+v", vs)
	}
	m.Running = m.Running[:1]
	m.Used = res(4, 8)
	m.Running = append(m.Running, Running{ID: "x", Need: res(3, 1), Mem: gib, Stop: Stop{Reason: StopPreempt, For: "urgent"}, Started: t0})
	m.Used = m.Used.add(res(3, 1))
	s = state(p, []Machine{m}, urgent, filler)
	if got := pickID(t, s, "m"); got != "" {
		t.Fatalf("room made for urgent is not backfilled: %s", got)
	}
	if w := s.Explain()["filler"]; w.Reason != "held for #1" {
		t.Fatalf("explain: %+v", w)
	}
	p.PreemptAfter = 0
	if vs := state(p, []Machine{m}, urgent).Preempt(); vs != nil {
		t.Fatal("preemption off")
	}
}

// A machine whose measured use is above its budget: a victim frees only what it holds, so the
// room it makes is counted from the overrun, not from zero.
func TestPreemptOverBudget(t *testing.T) {
	p := plain
	p.PreemptAfter = 2 * time.Minute
	urgent := qj("urgent", 5, 1, res(1, 2))
	urgent.Queued = t0.Add(-3 * time.Minute)

	// Budget 8G, 9G held (a job measured at 7G above its 4G cost, and a 2G victim): stopping
	// the victim leaves 1G, not room for 2G.
	m := mach("m", 8, 8)
	m.Running = []Running{
		{ID: "fat", Need: res(1, 4), Mem: 7 * gib, Started: t0.Add(-time.Hour)},
		{ID: "v", Need: res(1, 2), Mem: 2 * gib, Started: t0.Add(-time.Minute), Preemptible: true},
	}
	m.Used = res(2, 9)
	if vs := state(p, []Machine{m}, urgent).Preempt(); len(vs) != 0 {
		t.Fatalf("stopping v frees no room for 2G: %+v", vs)
	}

	// 9G held by a 3G job and three 2G victims: two victims make the room, the two with the
	// least progress.
	m.Running = []Running{
		{ID: "fixed", Need: res(1, 3), Mem: 3 * gib, Started: t0.Add(-time.Hour)},
		{ID: "a", Need: res(1, 2), Mem: 2 * gib, Started: t0.Add(-30 * time.Minute), Preemptible: true},
		{ID: "b", Need: res(1, 2), Mem: 2 * gib, Started: t0.Add(-2 * time.Minute), Preemptible: true},
		{ID: "c", Need: res(1, 2), Mem: 2 * gib, Started: t0.Add(-time.Minute), Preemptible: true},
	}
	m.Used = res(4, 9)
	vs := state(p, []Machine{m}, urgent).Preempt()
	var ids []string
	for _, v := range vs {
		ids = append(ids, v.JobID)
	}
	if strings.Join(ids, ",") != "c,b" {
		t.Fatalf("victims %v, want c,b", ids)
	}
}

// Preemptions on one machine for two queued jobs: the room is kept for the first in serving
// order, whatever order the victims are listed in, and the second waits until it starts.
func TestPreemptTwoOnOneMachine(t *testing.T) {
	p := plain
	p.PreemptAfter = 2 * time.Minute
	h1 := qj("h1", 9, 1, res(4, 4))
	mid := qj("mid", 7, 2, res(2, 2))
	h2 := qj("h2", 5, 3, res(2, 2))
	for _, j := range []*Job{&h1, &mid, &h2} {
		j.Queued = t0.Add(-3 * time.Minute)
	}
	m := mach("m", 8, 32)
	m.Running = []Running{ // h2's victim is listed last, so it must not overwrite h1's
		{ID: "v1", Need: res(4, 8), Mem: 8 * gib, Started: t0.Add(-time.Minute), Stop: Stop{Reason: StopPreempt, For: "h1"}},
		{ID: "v2", Need: res(1, 4), Mem: 4 * gib, Started: t0.Add(-time.Minute), Stop: Stop{Reason: StopPreempt, For: "h2"}},
		{ID: "spare", Need: res(1, 1), Mem: gib, Started: t0.Add(-time.Minute), Preemptible: true},
	}
	m.Used = res(6, 13)
	s := state(p, []Machine{m}, h1, mid, h2)
	// h1 does not fit yet; mid and h2 would. Neither takes the room being made for h1.
	if got := pickID(t, s, "m"); got != "" {
		t.Fatalf("picked %s from the room kept for h1", got)
	}
	w := s.Explain()
	if w["mid"].Reason != "held for #1" || w["h2"].Reason != "held for #1" {
		t.Fatalf("explain: mid %+v, h2 %+v", w["mid"], w["h2"])
	}
	if vs := s.Preempt(); len(vs) != 0 {
		t.Fatalf("both already have room being made: %+v", vs)
	}
	// Once h1 has started, the room is kept for h2: a job ahead of it in serving order may still
	// take it, one behind it may not.
	m.Running[0] = Running{ID: "h1", Priority: 9, Need: res(4, 4), Mem: 4 * gib, Started: t0}
	m.Used = res(6, 9)
	low := qj("low", 0, 4, res(1, 1))
	if got := pickID(t, state(p, []Machine{m}, mid, h2, low), "m"); got != "mid" {
		t.Fatalf("mid is ahead of h2: got %q", got)
	}
	if got := pickID(t, state(p, []Machine{m}, low), "m"); got != "low" {
		t.Fatalf("h2 has started: got %q", got)
	}
	if w := state(p, []Machine{m}, h2, low).Explain()["low"]; w.Reason != "held for #3" {
		t.Fatalf("low waits for h2: %+v", w)
	}
}

func TestExplain(t *testing.T) {
	m1 := busy(mach("m1", 8, 32, "linux"), "r1", res(6, 8), t0, 3*time.Minute)
	arm := qj("arm", 0, 1, res(1, 1))
	arm.Requires = []string{"arm64"}
	huge := qj("huge", 0, 2, res(64, 1))
	full := qj("full", 0, 3, res(1, 1))
	full.Class = "full"
	wait := qj("wait", 0, 4, res(4, 4))
	unknownWait := qj("later", 0, 5, res(8, 4))
	p := plain
	p.Limits = map[string]int{"full": 0}
	s := state(p, []Machine{m1}, arm, huge, full, wait, unknownWait)
	got := s.Explain()
	want := map[string]string{
		"arm":   "needs label arm64",
		"huge":  "no machine has 64 CPU",
		"full":  "full class at limit",
		"wait":  "starts ~3m on m1",
		"later": "needs 8 CPU",
	}
	for id, w := range want {
		if got[id].Reason != w {
			t.Errorf("%s: %q, want %q", id, got[id].Reason, w)
		}
	}
	if st := got["wait"].Start; !st.Equal(t0.Add(3 * time.Minute)) {
		t.Errorf("estimated start %v", st)
	}
	off := mach("m1", 8, 8)
	off.Online = false
	if r := state(plain, []Machine{off}, qj("a", 0, 1, res(1, 1))).Explain()["a"].Reason; r != "no machine online" {
		t.Errorf("offline: %q", r)
	}
	// Low on disk: offline to the scheduler, and named when the job has nowhere else to go.
	mac := mach("mac", 8, 8, "mac")
	mac.Online, mac.DiskShort = false, &DiskShort{Free: 4 << 30, Floor: 15 << 30}
	const why = "mac has 4GiB free disk, needs 15GiB"
	if r := state(plain, []Machine{mac}, qj("a", 0, 1, res(1, 1))).Explain()["a"].Reason; r != why {
		t.Errorf("only machine low on disk: %q", r)
	}
	onMac := qj("b", 0, 1, res(1, 1))
	onMac.Requires = []string{"mac"}
	if r := state(plain, []Machine{mac, mach("m1", 8, 8)}, onMac).Explain()["b"].Reason; r != why {
		t.Errorf("the only machine with the label low on disk: %q", r)
	}
	if r := state(plain, []Machine{mac, mach("m1", 8, 8)}, qj("c", 0, 1, res(1, 1))).Explain()["c"].Reason; r != "starting" {
		t.Errorf("another machine takes it: %q", r)
	}
	// Unhealthy or quarantined (Held): offline, and named when the job has nowhere else to go.
	sick := mach("sick", 8, 8)
	sick.Online, sick.Held = false, "sick is unhealthy: Docker not responding"
	if r := state(plain, []Machine{sick}, qj("a", 0, 1, res(1, 1))).Explain()["a"].Reason; r != sick.Held {
		t.Errorf("only machine unhealthy: %q", r)
	}
	// Excluded after an infrastructure error there: never placed there, and it says so.
	ex := qj("x", 0, 1, res(1, 1))
	ex.Exclude = []string{"m1"}
	st := state(plain, []Machine{mach("m1", 8, 8)}, ex)
	if d := st.Pick("m1"); d.OK {
		t.Errorf("picked on the machine that failed it: %+v", d)
	}
	if r := st.Explain()["x"].Reason; r != "failed on m1 with an infrastructure error; waiting for another machine" {
		t.Errorf("excluded: %q", r)
	}
	if d := state(plain, []Machine{mach("m1", 8, 8), mach("m2", 8, 8)}, ex).Pick("m2"); !d.OK || d.Job.ID != "x" {
		t.Errorf("another machine: %+v", d)
	}
	// Held for its release: never placed there; the reason names only the held machines that
	// are online and could run it.
	hj := qj("h", 0, 1, res(1, 1))
	hj.Held = []string{"m1", "gone", "linuxonly"}
	lin := mach("linuxonly", 8, 8)
	lin.Labels = []string{"linux"}
	hj.Requires = []string{"mac"}
	mac1 := mach("m1", 8, 8)
	mac1.Labels = []string{"mac"}
	gone := mach("gone", 8, 8)
	gone.Labels, gone.Online = []string{"mac"}, false
	st = state(plain, []Machine{mac1, gone, lin}, hj)
	if d := st.Pick("m1"); d.OK {
		t.Errorf("picked on a held machine: %+v", d)
	}
	if r := st.Explain()["h"].Reason; r != "waiting for m1 to upgrade: its release may not build the job's image" {
		t.Errorf("held: %q", r)
	}
}

func TestLearn(t *testing.T) {
	if Learn([]Sample{{}, {}}, 1.2).Usable() {
		t.Fatal("two samples are not enough")
	}
	var ss []Sample
	for i := 1; i <= 10; i++ {
		ss = append(ss, Sample{PeakMem: int64(i) * gib, AvgCPUs: float64(i) / 10, Duration: time.Duration(i) * time.Minute})
	}
	e := Learn(ss, 1.2)
	if !e.Usable() || e.Samples != 10 {
		t.Fatal(e)
	}
	if want := int64(math.Ceil(9.1 * gib * 1.2)); e.Mem != want {
		t.Errorf("mem %d, want p90 x 1.2 = %d", e.Mem, want)
	}
	if math.Abs(e.CPUs-0.775) > 1e-9 || e.Duration != time.Duration(7.75*float64(time.Minute)) || e.DurationP90 != time.Duration(9.1*float64(time.Minute)) {
		t.Errorf("estimate %+v", e)
	}
	// Failed runs count for memory only, and not towards the passed runs it needs.
	fails := []Sample{{PeakMem: 20 * gib, AvgCPUs: 8, Duration: time.Hour, Failed: true}}
	if e := Learn(append(fails, ss[:2]...), 1); e.Usable() || e.Samples != 3 || e.Passed != 2 {
		t.Errorf("two passed runs and a failure: %+v", e)
	}
	e = Learn(append(fails, ss...), 1)
	if e.Samples != 11 || e.Passed != 10 || e.Mem != 10*gib || math.Abs(e.CPUs-0.775) > 1e-9 || e.DurationP90 != time.Duration(9.1*float64(time.Minute)) {
		t.Errorf("with a failure: %+v", e)
	}
	if Percentile(nil, 50) != 0 || Percentile([]float64{3}, 90) != 3 {
		t.Error("percentile edge cases")
	}
}

// CPU is learned from each passed run's p95, not its average: a job idle through its setup and
// busy in bursts is counted at its busy level. A run without p95 counts its average, and a p95
// below the average (never measured so) does not lower it.
func TestLearnCPUFromP95(t *testing.T) {
	run := func(avg, p95 float64) Sample {
		return Sample{PeakMem: gib, AvgCPUs: avg, P95CPUs: p95, Duration: time.Minute}
	}
	// Moniary's e2e shards: about 2 cpus on average, 5 at p95.
	e := Learn([]Sample{run(2, 5), run(2.1, 5), run(1.9, 5)}, 1)
	if e.CPUs != 5 {
		t.Errorf("p95 runs: cpus %v, want 5", e.CPUs)
	}
	if got := SchedCost(res(5, 8), &e); got.CPUs != 5 {
		t.Errorf("scheduled as %v cpus, want the declared 5", got.CPUs)
	}
	if e := Learn([]Sample{run(1, 0), run(2, 0), run(3, 0)}, 1); e.CPUs != 2.5 {
		t.Errorf("old runs (no p95) learn from avg: %v, want p75 2.5", e.CPUs)
	}
	// Old and new runs mixed: per run max(p95, avg) = 1, 2, 4, 4 -> p75 = 4.
	if e := Learn([]Sample{run(1, 0), run(2, 0), run(1, 4), run(1.5, 4)}, 1); e.CPUs != 4 {
		t.Errorf("mixed runs: %v, want 4", e.CPUs)
	}
	if e := Learn([]Sample{run(3, 2), run(3, 2), run(3, 2)}, 1); e.CPUs != 3 {
		t.Errorf("p95 below avg: %v, want the avg 3", e.CPUs)
	}
	// A failed run's p95 counts for nothing.
	if e := Learn([]Sample{run(1, 1), run(1, 1), run(1, 1), {PeakMem: gib, AvgCPUs: 8, P95CPUs: 16, Failed: true}}, 1); e.CPUs != 1 {
		t.Errorf("failed run's p95: %v, want 1", e.CPUs)
	}
}

func TestSchedCost(t *testing.T) {
	decl := res(4, 8)
	if got := SchedCost(decl, nil); got != decl {
		t.Errorf("no estimate: %+v", got)
	}
	if got := SchedCost(decl, &Estimate{CPUs: 1, Mem: 2 * gib, Samples: 5, Passed: 2}); got != decl {
		t.Errorf("too few samples: %+v", got)
	}
	if got := SchedCost(decl, &Estimate{CPUs: 1, Mem: 2 * gib, Samples: 5, Passed: 5}); got != res(1, 2) {
		t.Errorf("min of declared and estimate: %+v", got)
	}
	if got := SchedCost(decl, &Estimate{CPUs: 0.01, Mem: 1 << 20, Samples: 5, Passed: 5}); got != (Resources{0.25, 128 << 20}) {
		t.Errorf("floor: %+v", got)
	}
	if got := SchedCost(decl, &Estimate{CPUs: 9, Mem: 20 * gib, Samples: 5, Passed: 5}); got != decl {
		t.Errorf("never above declared: %+v", got)
	}
}

func TestDecay(t *testing.T) {
	if got := Decay(100, time.Hour, time.Hour); math.Abs(got-50) > 1e-9 {
		t.Errorf("one half-life: %g", got)
	}
	if Decay(100, time.Hour, 0) != 0 {
		t.Error("off")
	}
}

func TestHeartbeatInterval(t *testing.T) {
	if got := HeartbeatInterval(30 * time.Second); got != 3*time.Second {
		t.Errorf("30s ttl: %v", got)
	}
	if got := HeartbeatInterval(6 * time.Second); got != time.Second {
		t.Errorf("6s ttl: %v", got)
	}
}

// A running job without an estimate is bounded by its timeout, so the head job still gets a
// shadow time and the backfill fallback is not needed.
func TestTimeoutBoundsUnknownDurations(t *testing.T) {
	m := mach("m", 8, 32)
	m.Running = []Running{{ID: "r", Need: res(6, 8), Mem: 8 * gib, Started: t0.Add(-10 * time.Minute), Timeout: 30 * time.Minute}}
	m.Used = res(6, 8)
	p := plain
	p.Backfill = true
	head := qj("head", 0, 1, res(8, 8))
	quick := qj("quick", 0, 2, res(2, 2))
	quick.Timeout = 5 * time.Minute // no estimate, but it ends within its timeout
	slow := qj("slow", 0, 3, res(2, 2))
	slow.Timeout = time.Hour
	s := state(p, []Machine{m}, head, slow, quick)
	sh, ok := s.Shadow()
	if !ok || sh.Fallback || !sh.At.Equal(t0.Add(20*time.Minute)) {
		t.Fatalf("shadow at the running job's timeout: %+v %v", sh, ok)
	}
	if got := pickID(t, s, "m"); got != "quick" {
		t.Fatalf("only the job bounded to end before the shadow backfills: %s", got)
	}
	if w := s.Explain()["slow"]; w.Reason != "held for #1" {
		t.Fatalf("explain names the head: %+v", w)
	}
}

// Explain says "starting" only for the job a machine would pick, and says what it picks
// instead for the others.
func TestExplainAgreesWithPick(t *testing.T) {
	m := mach("m", 8, 32)
	p := plain
	p.PackWindow = 2
	a, b, c := qj("a", 0, 1, res(1, 1)), qj("b", 0, 2, res(8, 32)), qj("c", 0, 3, res(1, 1))
	s := state(p, []Machine{m}, a, b, c)
	picked := pickID(t, s, "m")
	ex := s.Explain()
	for _, id := range []string{"a", "b", "c"} {
		if (ex[id].Reason == "starting") != (id == picked) {
			t.Errorf("%s: %q, but pick takes %s", id, ex[id].Reason, picked)
		}
	}
	if picked != "b" || ex["a"].Reason != "behind #2" || ex["c"].Reason != "behind #2" {
		t.Fatalf("packing picks the job that fills the machine; the others wait behind it: %s %+v", picked, ex)
	}
	if w := ex["b"]; !w.Start.Equal(t0) || w.Machine != "m" {
		t.Fatalf("starting now on m: %+v", w)
	}
	// A higher tier is picked first.
	urgent := qj("u", 5, 4, res(1, 1))
	s = state(p, []Machine{m}, a, urgent)
	if ex := s.Explain(); ex["u"].Reason != "starting" || ex["a"].Reason != "behind #4" {
		t.Fatalf("tier: %+v", ex)
	}
	// A starving job is taken in order, whatever the score.
	p.StarveAfter = 10 * time.Minute
	a.Queued = t0.Add(-time.Hour)
	s = state(p, []Machine{m}, a, b)
	if got, ex := pickID(t, s, "m"), s.Explain(); got != "a" || ex["a"].Reason != "starting" || ex["b"].Reason != "behind #1" {
		t.Fatalf("starving: %s %+v", got, ex)
	}
}

// Predicted starts follow the queue: the second job waiting for the same room starts after the
// first one's predicted end.
func TestExplainPlan(t *testing.T) {
	m := busy(mach("m", 8, 32), "r", res(8, 8), t0, 10*time.Minute)
	first, second := qj("first", 0, 1, res(8, 8)), qj("second", 0, 2, res(8, 8))
	first.Est, first.EstP90 = 5*time.Minute, 6*time.Minute
	ex := state(plain, []Machine{m}, first, second).Explain()
	if w := ex["first"]; !w.Start.Equal(t0.Add(10*time.Minute)) || w.Reason != "starts ~10m on m" {
		t.Fatalf("first: %+v", w)
	}
	if w := ex["second"]; !w.Start.Equal(t0.Add(16 * time.Minute)) {
		t.Fatalf("second starts after the first one's p90: %+v", w)
	}
}

// NextChange is strictly after Now, and the earliest threshold of any rule.
func TestNextChange(t *testing.T) {
	m := busy(mach("m", 8, 32), "r", res(8, 8), t0.Add(-time.Minute), 10*time.Minute)
	j := qj("a", 0, 1, res(1, 1))
	j.Queued = t0.Add(-20 * time.Minute) // every queue threshold already crossed
	p := plain
	p.HoldMax, p.StarveAfter, p.ReserveAfter, p.PreemptAfter = 15*time.Second, 10*time.Minute, 10*time.Minute, 2*time.Minute
	s := state(p, []Machine{m}, j)
	if got := s.NextChange(); !got.Equal(t0.Add(9 * time.Minute)) {
		t.Fatalf("the running job passes its p75 at +9m: %v", got.Sub(t0))
	}
	j.Queued = t0.Add(-time.Minute)
	if got := state(p, []Machine{m}, j).NextChange(); !got.Equal(t0.Add(time.Minute)) {
		t.Fatalf("preempt_after at +1m: %v", got.Sub(t0))
	}
	if got := state(p, []Machine{m}).NextChange(); !got.IsZero() {
		t.Fatalf("an empty queue never changes by itself: %v", got)
	}
}

// Preemption waits when the job will have room within preempt_after anyway, and NeedsRoom
// says whether a requested preemption still serves its job.
func TestPreemptUsesShadow(t *testing.T) {
	m := mach("m", 8, 32)
	m.Running = []Running{{ID: "v", Need: res(8, 8), Mem: 8 * gib, Started: t0.Add(-9 * time.Minute), Est: 10 * time.Minute,
		EstP90: 10 * time.Minute, Preemptible: true}}
	m.Used = res(8, 8)
	urgent := qj("urgent", 5, 1, res(4, 4))
	urgent.Queued = t0.Add(-3 * time.Minute)
	p := plain
	p.PreemptAfter = 2 * time.Minute
	s := state(p, []Machine{m}, urgent)
	if vs := s.Preempt(); len(vs) != 0 {
		t.Fatalf("the victim ends in a minute: %+v", vs)
	}
	if !s.NeedsRoom("urgent") || s.NeedsRoom("nope") {
		t.Fatal("NeedsRoom")
	}
	m.Running[0].Started = t0.Add(-time.Minute)
	if vs := state(p, []Machine{m}, urgent).Preempt(); len(vs) != 1 {
		t.Fatalf("nine minutes to go: preempt: %+v", vs)
	}
	idle := mach("idle", 8, 32)
	if state(p, []Machine{m, idle}, urgent).NeedsRoom("urgent") {
		t.Fatal("it fits the idle machine: no room needed")
	}
}

// Eligible needs only machines, class counts and the policy.
func TestEligibleWithoutQueue(t *testing.T) {
	m := busy(mach("m", 4, 8), "r", res(3, 1), t0, 0)
	m.Running[0].Class = "full"
	s := &State{Machines: []Machine{m},
		Policy: Policy{Limits: map[string]int{"full": 1}}}
	if !s.Eligible("m", Job{Need: res(1, 1)}) || s.Eligible("m", Job{Need: res(2, 1)}) || s.Eligible("m", Job{Need: res(1, 1), Class: "full"}) {
		t.Fatal("eligible")
	}
}

func TestMachineJobSlots(t *testing.T) {
	m := busy(mach("m", 8, 16), "running", res(1, 1), t0, 0)
	m.JobLimit = 1
	a, b := qj("a", 0, 1, res(1, 1)), qj("b", 0, 2, res(1, 1))
	a.EstP90 = time.Minute
	p := Policy{Backfill: true, CPUOvercommit: 2}
	s := state(p, []Machine{m}, a, b)
	if s.Eligible("m", a) || s.Pick("m").OK || s.Explain()["a"].Reason != "waiting for a free job slot on m" {
		t.Fatal("no free slots despite spare CPU and memory")
	}
	m.Running[0].Est = time.Minute
	s = state(p, []Machine{m}, a, b)
	plan := s.Explain()
	if !plan["a"].Start.Equal(t0.Add(time.Minute)) || !plan["b"].Start.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("each planned job needs a slot: %+v", plan)
	}
	m.JobLimit = 0
	if !state(p, []Machine{m}, a).Pick("m").OK {
		t.Fatal("unset job limit should allow another job")
	}
}

func TestClosestJobSlot(t *testing.T) {
	j := qj("j", 0, 1, res(4, 4))
	a := busy(mach("a", 8, 8), "r1", res(8, 8), t0, 0)
	a.JobLimit = 1
	b := busy(mach("b", 8, 8), "r2", res(5, 1), t0, 0)
	b.JobLimit = 1
	// Both are full. Only b has most of the CPU and memory needed.
	s := state(plain, []Machine{a, b}, j)
	if got := s.Explain()[j.ID].Reason; got != "waiting for a free job slot on b" {
		t.Fatalf("both out of slots: %q", got)
	}
	// The relative CPU shortfall is 1 on both machines. Only b has a free slot.
	b = busy(mach("b", 8, 8), "r2", res(8, 1), t0, 0)
	b.JobLimit = 2
	s = state(plain, []Machine{a, b}, j)
	if got := s.Explain()[j.ID].Reason; got != "needs 4 CPU" {
		t.Fatalf("one with a slot: %q", got)
	}
}

func TestPreemptForJobSlot(t *testing.T) {
	m := busy(mach("m", 8, 16), "running", res(1, 1), t0, time.Hour)
	m.JobLimit = 1
	m.Running[0].Preemptible = true
	j := qj("urgent", 1, 1, res(1, 1))
	j.Queued = t0.Add(-2 * time.Minute)
	s := state(Policy{PreemptAfter: time.Minute}, []Machine{m}, j)
	if v := s.Preempt(); len(v) != 1 || v[0].JobID != "running" {
		t.Fatalf("the urgent job needs a slot: %+v", v)
	}
}

// TestPin: a pinned job and its pinned machine go only together; a pinned job is never
// overflow, and while its machine is away it says so.
func TestPin(t *testing.T) {
	vm := mach("vm-1", 2, 6)
	vm.Pinned = true
	own := mach("a", 8, 8)
	pinned := qj("warm", 0, 1, res(1, 1))
	pinned.Pin = "vm-1"
	elsewhere := qj("warm2", 0, 2, res(1, 1))
	elsewhere.Pin = "a" // a machine that is not pinned
	labelled := qj("lab", 0, 3, res(1, 1))
	labelled.Pin, labelled.Requires = "vm-1", []string{"gpu"}
	other := qj("other", 0, 4, res(1, 1))
	for _, tc := range []struct {
		j    Job
		m    Machine
		want bool
	}{
		{pinned, vm, true},
		{pinned, own, false},
		{elsewhere, own, false},
		{elsewhere, vm, false},
		{labelled, vm, false}, // its labels still count
		{other, vm, false},
		{other, own, true},
	} {
		if got := tc.j.May(&tc.m); got != tc.want {
			t.Errorf("%s on %s: May = %v, want %v", tc.j.ID, tc.m.Name, got, tc.want)
		}
	}
	p := plain
	p.OverflowAfter = time.Minute
	old := pinned
	old.Queued = t0.Add(-time.Hour)
	s := state(p, []Machine{own}, old)
	if ov := s.Overflow(); len(ov) != 0 {
		t.Fatalf("a pinned job is overflow: %v", ov)
	}
	if r := s.Explain()["warm"].Reason; !strings.Contains(r, "pinned to") {
		t.Fatalf("a pinned job whose machine is away: %q", r)
	}
	if r := state(p, []Machine{vm}, other).Explain()["other"].Reason; r != "no machine online" {
		t.Fatalf("a job whose only machine runs a pinned job: %q", r)
	}
	if got := pickID(t, state(p, []Machine{own, vm}, other, old), "vm-1"); got != "warm" {
		t.Fatalf("the pinned machine took %q, want its pinned job", got)
	}
}
