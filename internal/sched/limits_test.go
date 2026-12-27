package sched

import (
	"maps"
	"testing"
	"time"
)

func fullJob(id string, seq int64) Job {
	j := qj(id, 0, seq, res(1, 1))
	j.Class = "full"
	return j
}

func runningFull(m Machine, id string) Machine {
	m = busy(m, id, res(1, 1), t0, 0)
	m.Running[len(m.Running)-1].Class = "full"
	return m
}

func TestMergeLimits(t *testing.T) {
	org := map[string]int{"full": 1, "off": 0, "e2e": 1}
	got := MergeLimits(org, map[string]int{"full": 3, "off": 2, "unit": 0})
	want := map[string]int{"full": 3, "off": 0, "e2e": 1, "unit": 0}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v (own over the org's, a held class stays held)", got, want)
	}
	if !maps.Equal(org, map[string]int{"full": 1, "off": 0, "e2e": 1}) {
		t.Fatalf("the org's limits changed: %v", org)
	}
	if got := MergeLimits(org, nil); !maps.Equal(got, org) {
		t.Fatalf("no own limits: %v", got)
	}
}

func TestMachineClassLimitRaises(t *testing.T) {
	p := plain
	p.Limits = map[string]int{"full": 1}
	big := runningFull(mach("big", 16, 64), "r1")
	big.Limits = map[string]int{"full": 2}
	small := runningFull(mach("small", 16, 64), "r2")
	s := state(p, []Machine{big, small}, fullJob("a", 1))
	if d := s.Pick("small"); d.OK {
		t.Fatalf("small is at the settings limit: %+v", d)
	}
	if got := pickID(t, s, "big"); got != "a" {
		t.Fatalf("big's own limit 2 lets it take a second: %q", got)
	}
	// big at its own limit too: the job waits, and says so.
	big = runningFull(big, "r3")
	s = state(p, []Machine{big, small}, fullJob("a", 1))
	if s.Pick("big").OK || s.Pick("small").OK {
		t.Fatal("both machines are at their limits")
	}
	if w := s.Explain()["a"]; w.Reason != "full class at limit on every machine" {
		t.Fatalf("reason: %+v", w)
	}
}

func TestMachineClassLimitZero(t *testing.T) {
	p := plain
	never := mach("never", 16, 64)
	never.Limits = map[string]int{"full": 0}
	s := state(p, []Machine{never, mach("other", 16, 64)}, fullJob("a", 1))
	if d := s.Pick("never"); d.OK {
		t.Fatalf("a machine with limit 0 took the class: %+v", d)
	}
	if got := pickID(t, s, "other"); got != "a" {
		t.Fatalf("other: %q", got)
	}
	// Another class still runs there.
	if got := pickID(t, state(p, []Machine{never}, qj("u", 0, 1, res(1, 1))), "never"); got != "u" {
		t.Fatalf("a class without a limit: %q", got)
	}
	// Only that machine: the job waits for one that may take it.
	s = state(p, []Machine{never}, fullJob("a", 1))
	if w := s.Explain()["a"]; w.Reason != "full class limit is 0 on every machine that could take it" {
		t.Fatalf("reason: %+v", w)
	}
}

func TestMachineClassLimitHeldBySettings(t *testing.T) {
	p := plain
	p.Limits = map[string]int{"full": 0}
	m := mach("m", 16, 64)
	m.Limits = map[string]int{"full": 2}
	s := state(p, []Machine{m}, fullJob("a", 1))
	if d := s.Pick("m"); d.OK {
		t.Fatalf("a class the settings hold ran: %+v", d)
	}
	if w := s.Explain()["a"]; w.Reason != "full class at limit" {
		t.Fatalf("reason: %+v", w)
	}
}

func TestMachineClassLimitWithoutSettingsLimit(t *testing.T) {
	// No settings limit for the class: only the machine with its own limit counts.
	one := runningFull(mach("one", 16, 64), "r1")
	one.Limits = map[string]int{"full": 1}
	free := runningFull(mach("free", 16, 64), "r2")
	s := state(plain, []Machine{one, free}, fullJob("a", 1))
	if d := s.Pick("one"); d.OK {
		t.Fatalf("one is at its own limit: %+v", d)
	}
	if got := pickID(t, s, "free"); got != "a" {
		t.Fatalf("free has no limit: %q", got)
	}
}

func TestMachineClassLimitZeroOverflows(t *testing.T) {
	// The org's only machine never takes the class: such a job is overflow at once, and a cloud
	// worker takes it.
	p := plain
	p.OverflowAfter = time.Hour
	base := mach("base", 16, 64)
	base.Limits = map[string]int{"full": 0}
	cloud := mach("cloud", 16, 64, "cloud")
	cloud.Waiting, cloud.Provisioned = true, true
	s := state(p, []Machine{base, cloud}, fullJob("a", 1))
	if ov := s.Overflow(); ov["a"] != NoOwnMachine {
		t.Fatalf("a job no own machine may run is not overflow: %v", ov)
	}
	if got := pickID(t, s, "cloud"); got != "a" {
		t.Fatalf("the cloud worker did not take it: %q", got)
	}
}
