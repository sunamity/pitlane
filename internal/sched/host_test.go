package sched

import (
	"strings"
	"testing"
	"time"
)

// hostPolicy is first fit with respect_host_memory on.
var hostPolicy = Policy{CPUOvercommit: 1, PackWindow: 1, HostMemory: true}

// withHost sets what m's host has available by its latest sample.
func withHost(m Machine, availGiB float64) Machine {
	v := int64(availGiB * gib)
	m.HostMem = &v
	return m
}

func TestHostMemoryHoldsBack(t *testing.T) {
	// The budget has room for 4 GiB; the host, busy with other work, has 3.
	m := withHost(mach("build-box", 4, 12), 3)
	job := qj("a", 0, 1, res(1, 4))
	if got := pickID(t, state(hostPolicy, []Machine{m}, job), "build-box"); got != "" {
		t.Fatalf("picked %q on a host with 3 GiB available", got)
	}
	if got := pickID(t, state(hostPolicy, []Machine{m}, qj("b", 0, 1, res(1, 3))), "build-box"); got != "b" {
		t.Fatalf("a 3 GiB job should fit a host with 3 GiB available, picked %q", got)
	}
	off := hostPolicy
	off.HostMemory = false
	if got := pickID(t, state(off, []Machine{m}, job), "build-box"); got != "a" {
		t.Fatalf("respect_host_memory off: picked %q", got)
	}
	unknown := mach("build-box", 4, 12) // no recent sample, or a VM
	if got := pickID(t, state(hostPolicy, []Machine{unknown}, job), "build-box"); got != "a" {
		t.Fatalf("no host sample: picked %q", got)
	}
	if s := state(hostPolicy, []Machine{m}, job); s.Eligible("build-box", job) {
		t.Fatal("Eligible (if_idle) should respect the host too")
	}
}

// A running job holds more than it uses yet (it may grow into its scheduled memory, and one
// leased after the sample is not in it): the host's room leaves that out.
func TestHostMemoryCountsWhatRunningJobsMayGrowInto(t *testing.T) {
	m := busy(mach("build-box", 8, 24), "r", res(2, 4), t0, 0)
	m.Running[0].MemNow = gib // uses 1 of its 4 GiB so far
	m = withHost(m, 6)        // 6 available - 3 it may still take = 3 GiB of room
	if got := pickID(t, state(hostPolicy, []Machine{m}, qj("a", 0, 1, res(1, 3.5))), "build-box"); got != "" {
		t.Fatalf("picked %q: 3 GiB of room for a 3.5 GiB job", got)
	}
	if got := pickID(t, state(hostPolicy, []Machine{m}, qj("b", 0, 1, res(1, 3))), "build-box"); got != "b" {
		t.Fatalf("picked %q, want b (3 GiB of room)", got)
	}
}

func TestHostMemoryWaitReason(t *testing.T) {
	m := withHost(mach("build-box", 4, 12), 3.1)
	other := withHost(mach("mbp-alice", 4, 12), 1)
	s := state(hostPolicy, []Machine{m, other}, qj("a", 0, 1, res(1, 4)))
	w := s.Explain()["a"]
	if w.Reason != "host of build-box has 3.1GiB free, job needs 4GiB" {
		t.Fatalf("reason %q", w.Reason)
	}
	if !w.Start.IsZero() {
		t.Fatalf("predicted a start (%s on %s) though nothing Pitlane runs frees the host", w.Start, w.Machine)
	}

	// A Pitlane job ending there gives the host back what it held: the job starts then.
	r := busy(mach("build-box", 8, 24), "r", res(2, 4), t0, 10*time.Minute)
	r.Running[0].MemNow = 4 * gib
	r = withHost(r, 2)
	s = state(hostPolicy, []Machine{r}, qj("a", 0, 1, res(1, 4)))
	w = s.Explain()["a"]
	if !strings.HasPrefix(w.Reason, "host of build-box has") || !w.Start.Equal(t0.Add(10*time.Minute)) || w.Machine != "build-box" {
		t.Fatalf("wait %+v, want the host reason and a start when r ends", w)
	}
}

// A job only the host's other work keeps out reserves nothing: neither the backfill shadow nor
// the reserve_after rule keeps the machine for it, so smaller jobs behind it still run.
func TestHostMemoryReservesNothing(t *testing.T) {
	for _, p := range []Policy{
		{CPUOvercommit: 1, PackWindow: 1, HostMemory: true, ReserveAfter: time.Minute},
		{CPUOvercommit: 1, PackWindow: 8, HostMemory: true, ReserveAfter: time.Minute, Backfill: true},
	} {
		m := withHost(mach("build-box", 4, 12), 3)
		big := qj("big", 0, 1, res(2, 8))
		big.Queued = t0.Add(-time.Hour)
		small := qj("small", 0, 2, res(1, 2))
		s := state(p, []Machine{m}, big, small)
		if sh, ok := s.Shadow(); ok {
			t.Fatalf("policy %+v: shadow %+v for a job held back by host memory", p, sh)
		}
		if got := pickID(t, s, "build-box"); got != "small" {
			t.Fatalf("policy %+v: picked %q, want small", p, got)
		}
	}
}

// Preempting a lower-priority job there gives the host back what it held.
func TestHostMemoryPreempt(t *testing.T) {
	m := busy(mach("build-box", 8, 24), "low", res(2, 6), t0.Add(-time.Minute), 0)
	m.Running[0].Preemptible, m.Running[0].MemNow = true, 6*gib
	m = withHost(m, 2) // the budget has room; the host does not
	urgent := qj("urgent", 5, 1, res(2, 6))
	urgent.Queued = t0.Add(-10 * time.Minute)
	p := hostPolicy
	p.PreemptAfter = 2 * time.Minute
	v := state(p, []Machine{m}, urgent).Preempt()
	if len(v) != 1 || v[0].JobID != "low" || v[0].For != "urgent" {
		t.Fatalf("victims %+v, want low for urgent", v)
	}
	// Not enough even with it gone: nothing is stopped.
	m = withHost(m, -1)
	if v := state(p, []Machine{m}, urgent).Preempt(); len(v) != 0 {
		t.Fatalf("victims %+v, though stopping low leaves the host short", v)
	}
}

// Another machine without the pressure takes the job.
func TestHostMemoryOtherMachine(t *testing.T) {
	busyHost := withHost(mach("build-box", 8, 32), 2)
	free := withHost(mach("mbp-alice", 4, 12), 10)
	s := state(hostPolicy, []Machine{busyHost, free}, qj("a", 0, 1, res(1, 4)))
	if got := pickID(t, s, "build-box"); got != "" {
		t.Fatalf("build-box picked %q", got)
	}
	if got := pickID(t, s, "mbp-alice"); got != "a" {
		t.Fatalf("mbp-alice picked %q", got)
	}
	if w := s.Explain()["a"]; w.Reason != "starting" {
		t.Fatalf("reason %q", w.Reason)
	}
}

// A head job the host is short for, whose shadow comes from a Pitlane job ending there: the room
// left at the shadow time counts the host, so a job behind it that would eat what the head waits
// for is held back, and one small enough is not.
func TestHostMemoryShadowLeavesHostRoom(t *testing.T) {
	m := busy(mach("build-box", 8, 24), "r", res(2, 4), t0, 10*time.Minute)
	m.Running[0].MemNow = 4 * gib
	m = withHost(m, 3) // 3 GiB now; 7 once r ends
	p := hostPolicy
	p.Backfill = true
	head := qj("head", 0, 1, res(1, 6))
	s := state(p, []Machine{m}, head, qj("small", 0, 2, res(1, 1.5)))
	if sh, ok := s.Shadow(); !ok || sh.Head.ID != "head" || !sh.At.Equal(t0.Add(10*time.Minute)) || sh.Extra.Mem != gib {
		t.Fatalf("shadow %+v %v, want head at r's end with 1 GiB of host room left", sh, ok)
	}
	if got := pickID(t, s, "build-box"); got != "" {
		t.Fatalf("picked %q: 1.5 GiB would leave the head short at its shadow time", got)
	}
	s = state(p, []Machine{m}, head, qj("tiny", 0, 2, res(1, 0.5)))
	if got := pickID(t, s, "build-box"); got != "tiny" {
		t.Fatalf("picked %q, want tiny (fits the host room the head leaves)", got)
	}
}
