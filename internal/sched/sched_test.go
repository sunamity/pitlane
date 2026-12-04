package sched

import (
	"testing"
	"time"
)

const gib = 1 << 30

func machine(cpus float64, mem int64, labels ...string) Machine {
	return Machine{Name: "m1", State: Active, Budget: Resources{cpus, mem * gib}, Labels: labels}
}

func job(id string, prio int, seq int64, cpus float64, mem int64) Job {
	return Job{ID: id, Priority: prio, Seq: seq, Need: Resources{cpus, mem * gib}}
}

func TestFitsCapacity(t *testing.T) {
	m := machine(6, 16)
	m.Used = Resources{4, 10 * gib}
	cases := []struct {
		name string
		j    Job
		want bool
	}{
		{"exact fit", job("a", 0, 1, 2, 6), true},
		{"too many cpus", job("a", 0, 1, 2.5, 1), false},
		{"too much memory", job("a", 0, 1, 1, 7), false},
		{"fractional", job("a", 0, 1, 0.5, 1), true},
	}
	for _, c := range cases {
		if got := Fits(m, c.j); got != c.want {
			t.Errorf("%s: Fits = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestFitsFloatRounding(t *testing.T) {
	m := machine(0.3, 1)
	m.Used = Resources{0.1 + 0.1, 0}
	if !Fits(m, job("a", 0, 1, 0.1, 0)) {
		t.Fatal("0.1+0.1+0.1 should fit a 0.3 budget")
	}
}

func TestFreeNeverNegative(t *testing.T) {
	m := machine(2, 2)
	m.Used = Resources{3, 3 * gib}
	if f := m.Free(); f.CPUs != 0 || f.Mem != 0 {
		t.Fatalf("Free = %+v", f)
	}
}

func TestLabels(t *testing.T) {
	m := machine(8, 8, "linux", "arm64")
	j := job("a", 0, 1, 1, 1)
	j.Requires = []string{"arm64"}
	if !Fits(m, j) {
		t.Fatal("subset of labels should fit")
	}
	j.Requires = []string{"arm64", "gpu"}
	if Fits(m, j) {
		t.Fatal("missing label should not fit")
	}
}

func TestStates(t *testing.T) {
	for _, st := range []string{Draining, Paused, ""} {
		m := machine(8, 8)
		m.State = st
		if Fits(m, job("a", 0, 1, 1, 1)) {
			t.Errorf("state %q should take no jobs", st)
		}
	}
}

func TestClassLimit(t *testing.T) {
	limits := map[string]int{"full": 1, "off": 0}
	if !ClassOpen("", map[string]int{}, limits) {
		t.Error("no class is always open")
	}
	if !ClassOpen("other", map[string]int{"other": 9}, limits) {
		t.Error("class without limit is open")
	}
	if !ClassOpen("full", map[string]int{}, limits) {
		t.Error("full with 0 running should be open")
	}
	if ClassOpen("full", map[string]int{"full": 1}, limits) {
		t.Error("full with 1 running should be closed")
	}
	if ClassOpen("off", map[string]int{}, limits) {
		t.Error("limit 0 holds the class")
	}
}

func TestPickPriorityThenFIFO(t *testing.T) {
	m := machine(8, 32)
	q := []Job{job("late", 0, 3, 1, 1), job("early", 0, 1, 1, 1), job("mid", 0, 2, 1, 1)}
	if j, _ := Pick(m, q, nil, nil); j.ID != "early" {
		t.Fatalf("FIFO: got %s", j.ID)
	}
	q = append(q, job("urgent", 5, 9, 1, 1))
	if j, _ := Pick(m, q, nil, nil); j.ID != "urgent" {
		t.Fatalf("priority: got %s", j.ID)
	}
	if q[0].ID != "late" {
		t.Fatal("Pick must not reorder the caller's slice")
	}
}

func TestPickSkipsWhatDoesNotFit(t *testing.T) {
	m := machine(4, 8)
	q := []Job{job("big", 1, 1, 6, 1), job("small", 0, 2, 2, 2)}
	j, ok := Pick(m, q, nil, nil)
	if !ok || j.ID != "small" {
		t.Fatalf("got %v %v, want small", j.ID, ok)
	}
}

func TestPickClassLimit(t *testing.T) {
	m := machine(16, 64)
	full := job("full", 9, 1, 6, 24)
	full.Class = "full"
	q := []Job{full, job("unit", 0, 2, 2, 4)}
	limits := map[string]int{"full": 1}
	if j, _ := Pick(m, q, map[string]int{"full": 1}, limits); j.ID != "unit" {
		t.Fatalf("class limit reached: got %s", j.ID)
	}
	if j, _ := Pick(m, q, map[string]int{}, limits); j.ID != "full" {
		t.Fatalf("class limit open: got %s", j.ID)
	}
}

func TestPickNothing(t *testing.T) {
	m := machine(1, 1)
	if _, ok := Pick(m, []Job{job("a", 0, 1, 2, 1)}, nil, nil); ok {
		t.Fatal("nothing should fit")
	}
	if _, ok := Pick(m, nil, nil, nil); ok {
		t.Fatal("empty queue")
	}
	m.State = Draining
	if _, ok := Pick(m, []Job{job("a", 0, 1, 1, 0)}, nil, nil); ok {
		t.Fatal("drained machine takes nothing")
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

func named(name string, cpus float64, usedCPUs float64) Machine {
	return Machine{Name: name, State: Active, Online: true, Budget: Resources{cpus, 64 * gib}, Used: Resources{usedCPUs, 0}}
}

func TestReservationStopsBackfillOnOneMachine(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	big := Job{ID: "big", Seq: 1, Need: Resources{4, gib}, Queued: t0}
	small := Job{ID: "small", Seq: 2, Need: Resources{1, gib}, Queued: t0.Add(time.Minute)}
	queue := []Job{small, big}
	m1 := named("m1", 4, 2)     // could fit big once its jobs finish: 2 cpus short
	m3 := named("m3", 4, 3)     // could fit big too, but is further from it
	tiny := named("tiny", 2, 0) // can never fit big
	all := []Machine{m1, m3, tiny}
	after := 10 * time.Minute

	// Not waiting long enough yet: plain backfill.
	if j, ok := PickReserving(m1, all, queue, nil, nil, t0.Add(5*time.Minute), after); !ok || j.ID != "small" {
		t.Fatalf("before reserve_after: %v %v", j, ok)
	}
	now := t0.Add(11 * time.Minute)
	if res, holder, ok := Reservation(all, queue, nil, nil, now, after); !ok || res.ID != "big" || holder != "m1" {
		t.Fatalf("reservation: %v %q %v", res, holder, ok)
	}
	// The holder takes nothing behind big; the others still backfill.
	if j, ok := PickReserving(m1, all, queue, nil, nil, now, after); ok {
		t.Fatalf("holder backfilled %v", j)
	}
	for _, m := range []Machine{m3, tiny} {
		if j, ok := PickReserving(m, all, queue, nil, nil, now, after); !ok || j.ID != "small" {
			t.Fatalf("%s: %v %v", m.Name, j, ok)
		}
	}
	// Once the holder's jobs finish, it takes big.
	m1.Used = Resources{}
	all[0] = m1
	if j, ok := PickReserving(m1, all, queue, nil, nil, now, after); !ok || j.ID != "big" {
		t.Fatalf("holder with room: %v %v", j, ok)
	}
	// Jobs ahead of the starving one (higher priority) are not held back.
	m1.Used = Resources{2, 0}
	all[0] = m1
	urgent := Job{ID: "urgent", Priority: 5, Seq: 3, Need: Resources{1, gib}, Queued: now}
	if j, ok := PickReserving(m1, all, append(queue, urgent), nil, nil, now, after); !ok || j.ID != "urgent" {
		t.Fatalf("higher priority job: %v %v", j, ok)
	}
}

func TestReservationLiveness(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now, after := t0.Add(time.Hour), 10*time.Minute
	small := Job{ID: "small", Seq: 2, Need: Resources{1, gib}, Queued: t0}
	m1 := named("m1", 4, 2)
	cases := []struct {
		name    string
		big     Job
		all     []Machine
		running map[string]int
		limits  map[string]int
	}{
		{"no machine could ever fit it", Job{ID: "big", Seq: 1, Need: Resources{16, gib}, Queued: t0}, []Machine{m1}, nil, nil},
		{"its class is at its limit", Job{ID: "big", Seq: 1, Need: Resources{4, gib}, Class: "full", Queued: t0}, []Machine{m1},
			map[string]int{"full": 1}, map[string]int{"full": 1}},
		{"the only machine that could fit it is offline", Job{ID: "big", Seq: 1, Need: Resources{4, gib}, Queued: t0},
			[]Machine{m1, {Name: "off", State: Active, Budget: Resources{8, 64 * gib}}}, nil, nil},
		{"it lacks a label every machine lacks", Job{ID: "big", Seq: 1, Need: Resources{4, gib}, Requires: []string{"gpu"}, Queued: t0},
			[]Machine{m1}, nil, nil},
		{"it fits a machine right now", Job{ID: "big", Seq: 1, Need: Resources{4, gib}, Queued: t0},
			[]Machine{m1, named("free", 4, 0)}, nil, nil},
		{"reservation disabled", Job{ID: "big", Seq: 1, Need: Resources{4, gib}, Queued: t0}, []Machine{m1}, nil, nil},
	}
	for i, c := range cases {
		a := after
		if i == len(cases)-1 {
			a = 0
		}
		if c.name == "the only machine that could fit it is offline" {
			c.big.Need = Resources{6, gib}
		}
		if j, ok := PickReserving(m1, c.all, []Job{c.big, small}, c.running, c.limits, now, a); !ok || j.ID != "small" {
			t.Errorf("%s: m1 must keep backfilling, got %v %v", c.name, j, ok)
		}
	}
}

// A closed laptop with room must not make the big job look placeable: the reservation still
// goes to an online machine.
func TestReservationIgnoresOfflineRoom(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	big := Job{ID: "big", Seq: 1, Need: Resources{4, gib}, Queued: t0}
	small := Job{ID: "small", Seq: 2, Need: Resources{1, gib}, Queued: t0}
	m1 := named("m1", 4, 2)
	laptop := named("laptop", 8, 0)
	laptop.Online = false
	all := []Machine{m1, laptop}
	if res, holder, ok := Reservation(all, []Job{big, small}, nil, nil, t0.Add(time.Hour), 10*time.Minute); !ok || res.ID != "big" || holder != "m1" {
		t.Fatalf("reservation: %v %q %v", res, holder, ok)
	}
	if j, ok := PickReserving(m1, all, []Job{big, small}, nil, nil, t0.Add(time.Hour), 10*time.Minute); ok {
		t.Fatalf("m1 backfilled %v", j)
	}
}
