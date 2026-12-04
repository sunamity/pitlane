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
