package sched

import (
	"testing"
	"time"
)

// quietPolicy is first fit with full=1 and a second full on hukot while its host is quiet.
func quietPolicy() Policy {
	return Policy{CPUOvercommit: 1, PackWindow: 1, Limits: map[string]int{"full": 1},
		QuietExtra: &QuietExtra{Class: "full", Machines: []string{"hukot"}, Max: 2, Load1Below: 8, FreeAfter: 10 * gib}}
}

func quietFull(id string, seq int64) Job {
	j := qj(id, 0, seq, res(4, 8))
	j.Class = "full"
	return j
}

// quietHost is a machine running the given full jobs, with a fresh host sample: load and memory
// available.
func quietHost(name string, load, availGiB float64, running ...string) Machine {
	m := mach(name, 32, 64)
	for _, id := range running {
		m = busy(m, id, res(4, 8), t0.Add(-time.Minute), 30*time.Minute)
		m.Running[len(m.Running)-1].Class = "full"
		m.Running[len(m.Running)-1].MemNow = 8 * gib // uses all it holds: no room held back
	}
	m = withHost(m, availGiB)
	m.HostLoad1 = &load
	return m
}

func TestQuietExtraAdmitsSecondFull(t *testing.T) {
	s := state(quietPolicy(), []Machine{quietHost("hukot", 3, 30, "f1")}, quietFull("f2", 1))
	if got := pickID(t, s, "hukot"); got != "f2" {
		t.Fatalf("picked %q, want f2 as a quiet extra", got)
	}
	if w := s.Explain()["f2"]; w.Reason != "starting" || w.Machine != "hukot" || !w.Start.Equal(t0) {
		t.Fatalf("wait %+v, want starting on hukot now", w)
	}
	if !s.Eligible("hukot", quietFull("f2", 1)) {
		t.Fatal("Eligible (if_idle) should admit the quiet extra too")
	}
	// respect_host_memory does not matter: the rule reads the host itself.
	p := quietPolicy()
	p.HostMemory = true
	if got := pickID(t, state(p, []Machine{quietHost("hukot", 3, 30, "f1")}, quietFull("f2", 1)), "hukot"); got != "f2" {
		t.Fatalf("with respect_host_memory: picked %q, want f2", got)
	}
}

func TestQuietExtraHeldWhenLoaded(t *testing.T) {
	for _, load := range []float64{8, 12.34} {
		s := state(quietPolicy(), []Machine{quietHost("hukot", load, 30, "f1")}, quietFull("f2", 1))
		if got := pickID(t, s, "hukot"); got != "" {
			t.Fatalf("load %g: picked %q", load, got)
		}
		want := "hukot runs 1 full and its host is not quiet (load " + map[float64]string{8: "8.0", 12.34: "12.3"}[load] + ")"
		if w := s.Explain()["f2"]; w.Reason != want || !w.Start.IsZero() {
			t.Fatalf("load %g: wait %+v, want %q and no start", load, w, want)
		}
	}
}

func TestQuietExtraHeldWhenMemoryShort(t *testing.T) {
	// 18 GiB available - 8 for the job = 10: just enough. At 17.5 only 9.5 would be left.
	if got := pickID(t, state(quietPolicy(), []Machine{quietHost("hukot", 3, 18, "f1")}, quietFull("f2", 1)), "hukot"); got != "f2" {
		t.Fatalf("10 GiB left after: picked %q, want f2", got)
	}
	s := state(quietPolicy(), []Machine{quietHost("hukot", 3, 17.5, "f1")}, quietFull("f2", 1))
	if got := pickID(t, s, "hukot"); got != "" {
		t.Fatalf("9.5 GiB left after: picked %q", got)
	}
	if w := s.Explain()["f2"]; w.Reason != "hukot runs 1 full and its host would have 9.5GiB free with another, quiet_extra keeps 10GiB" {
		t.Fatalf("reason %q", w.Reason)
	}
	// What the running full holds but does not use yet counts against the host, as in hostRoom.
	m := quietHost("hukot", 3, 20, "f1")
	m.Running[0].MemNow = 6 * gib // may still take 2 more: 20 - 2 - 8 = 10
	if got := pickID(t, state(quietPolicy(), []Machine{m}, quietFull("f2", 1)), "hukot"); got != "f2" {
		t.Fatalf("picked %q, want f2", got)
	}
	m.Running[0].MemNow = 5 * gib // 20 - 3 - 8 = 9
	if got := pickID(t, state(quietPolicy(), []Machine{m}, quietFull("f2", 1)), "hukot"); got != "" {
		t.Fatalf("picked %q with 9 GiB left after", got)
	}
}

func TestQuietExtraNeverPastMax(t *testing.T) {
	s := state(quietPolicy(), []Machine{quietHost("hukot", 0.5, 60, "f1", "f2")}, quietFull("f3", 1))
	if got := pickID(t, s, "hukot"); got != "" {
		t.Fatalf("picked %q as a third full", got)
	}
	if w := s.Explain()["f3"]; w.Reason != "hukot runs 2 full, the most quiet_extra allows" {
		t.Fatalf("reason %q", w.Reason)
	}
	// A higher max still takes one extra at a time, each with its own check.
	p := quietPolicy()
	p.QuietExtra.Max = 3
	if got := pickID(t, state(p, []Machine{quietHost("hukot", 0.5, 60, "f1", "f2")}, quietFull("f3", 1)), "hukot"); got != "f3" {
		t.Fatalf("max 3: picked %q, want f3", got)
	}
}

func TestQuietExtraNeedsFreshSample(t *testing.T) {
	noLoad := quietHost("hukot", 3, 30, "f1")
	noLoad.HostLoad1 = nil
	noMem := quietHost("hukot", 3, 30, "f1")
	noMem.HostMem = nil // stale, missing, or a VM
	for name, m := range map[string]Machine{"no load": noLoad, "no memory": noMem} {
		s := state(quietPolicy(), []Machine{m}, quietFull("f2", 1))
		if got := pickID(t, s, "hukot"); got != "" {
			t.Fatalf("%s: picked %q", name, got)
		}
		if w := s.Explain()["f2"]; w.Reason != "hukot runs 1 full and has no recent host stats" {
			t.Fatalf("%s: reason %q", name, w.Reason)
		}
	}
}

func TestQuietExtraOtherMachinesUnaffected(t *testing.T) {
	for name, m := range map[string]Machine{
		"not listed":  quietHost("build-box", 0.1, 60, "f1"),
		"provisioned": func() Machine { m := quietHost("hukot", 0.1, 60, "f1"); m.Provisioned = true; return m }(),
	} {
		p := quietPolicy()
		p.OverflowAfter = time.Minute // a provisioned worker takes jobs
		s := state(p, []Machine{m}, quietFull("f2", 1))
		if got := pickID(t, s, m.Name); got != "" {
			t.Fatalf("%s: picked %q past the class limit", name, got)
		}
		if w := s.Explain()["f2"]; w.Reason != "full class at limit on every machine" {
			t.Fatalf("%s: reason %q", name, w.Reason)
		}
	}
	// Another class on hukot: its limit stays.
	e := qj("e2", 0, 1, res(2, 4))
	e.Class = "e2e"
	m := quietHost("hukot", 0.1, 60)
	m = busy(m, "e1", res(2, 4), t0, 0)
	m.Running[0].Class = "e2e"
	p := quietPolicy()
	p.Limits["e2e"] = 1
	if got := pickID(t, state(p, []Machine{m}, e), "hukot"); got != "" {
		t.Fatalf("picked %q: quiet_extra is for full only", got)
	}
	// A class the org holds (0) stays held, quiet or not.
	p = quietPolicy()
	p.Limits["full"] = 0
	if got := pickID(t, state(p, []Machine{quietHost("hukot", 0.1, 60)}, quietFull("f1", 1)), "hukot"); got != "" {
		t.Fatalf("held class: picked %q", got)
	}
	// The machine's own limit of 0 too.
	h := quietHost("hukot", 0.1, 60)
	h.Limits = map[string]int{"full": 0}
	if got := pickID(t, state(quietPolicy(), []Machine{h}, quietFull("f1", 1)), "hukot"); got != "" {
		t.Fatalf("held on the machine: picked %q", got)
	}
}

func TestQuietExtraFirstFullIgnoresLoad(t *testing.T) {
	for name, m := range map[string]Machine{
		"loaded":    quietHost("hukot", 40, 30),
		"no sample": mach("hukot", 32, 64),
	} {
		if got := pickID(t, state(quietPolicy(), []Machine{m}, quietFull("f1", 1)), "hukot"); got != "f1" {
			t.Fatalf("%s: picked %q, want the first full whatever the host", name, got)
		}
	}
}

// A second full held back for quiet is no backfill head, reserves nothing and preempts
// nothing: smaller jobs behind it keep running on hukot.
func TestQuietExtraReservesAndPreemptsNothing(t *testing.T) {
	p := quietPolicy()
	p.Backfill, p.ReserveAfter, p.PreemptAfter, p.PackWindow = true, time.Minute, time.Minute, 8
	m := quietHost("hukot", 20, 30, "f1")
	m = busy(m, "low", res(2, 2), t0.Add(-time.Minute), 0)
	m.Running[1].Preemptible = true
	f2 := quietFull("f2", 1)
	f2.Priority, f2.Queued = 5, t0.Add(-time.Hour)
	small := qj("small", 0, 2, res(1, 1))
	s := state(p, []Machine{m}, f2, small)
	if sh, ok := s.Shadow(); ok {
		t.Fatalf("shadow %+v for a job waiting on a quiet host", sh)
	}
	if v := s.Preempt(); len(v) != 0 {
		t.Fatalf("victims %+v for a job waiting on a quiet host", v)
	}
	if got := pickID(t, s, "hukot"); got != "small" {
		t.Fatalf("picked %q, want small", got)
	}
}

// Quiet but out of budget: the job waits for room, and says so.
func TestQuietExtraWithoutRoom(t *testing.T) {
	m := quietHost("hukot", 1, 60, "f1")
	m.Budget = res(6, 64) // 4 of 6 CPUs taken: f2's 4 do not fit
	s := state(quietPolicy(), []Machine{m}, quietFull("f2", 1))
	if got := pickID(t, s, "hukot"); got != "" {
		t.Fatalf("picked %q without room", got)
	}
	if w := s.Explain()["f2"]; w.Reason != "hukot is quiet enough for another full, but it does not fit there now" {
		t.Fatalf("reason %q", w.Reason)
	}
}
