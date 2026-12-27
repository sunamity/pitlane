package cloud

import (
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

func classJobs(class string, ids ...string) []Need {
	var q []Need
	for _, id := range ids {
		n := job(id, 1, 1)
		n.Class = class
		q = append(q, n)
	}
	return q
}

// A size's own class limits stand in for the settings' on its workers: packing and the size
// chosen follow them.
func TestDecideSizeLimits(t *testing.T) {
	sizes := testSizes()
	sizes[2].Limits = map[string]int{"e2e": 3} // s8
	pol, _ := ParsePolicy(api.CloudConfig{MaxWorkers: 3})
	pp, _ := ParseProvider(api.CloudProvider{Name: "ubi"}, sizes, pol.MaxWorkers)
	in := Input{Now: t0, Policy: pol, Providers: []ProviderPolicy{pp}, Queue: classJobs("e2e", "a", "b", "c", "d"),
		Limits: map[string]int{"e2e": 1}}
	p := Decide(in)
	if got := strings.Join(sizesOf(p), ","); got != "s8,s2" || len(p.Start[0].Jobs) != 3 {
		t.Fatalf("three on an s8 (its limit 3), the fourth on an s2 (the settings' 1): %q %+v (%s)", got, p.Start, p.Why)
	}
	// Two jobs: an s4 would hold them, but only s8 allows two; the shrink keeps it.
	in.Queue = classJobs("e2e", "a", "b")
	if got := strings.Join(sizesOf(Decide(in)), ","); got != "s8" {
		t.Fatalf("two e2e jobs need the size whose limit allows two: %q", got)
	}
	// A running worker under its own limit is room: no new worker.
	in.Queue = classJobs("e2e", "a")
	in.Workers = []LiveWorker{{Name: "w1", Provider: "ubi", State: api.WorkerJoined, CPUs: 8, Mem: 30 * gib, Labels: []string{"cloud", "ubi"},
		Created: t0, Jobs: 2, Free: Res{6, 28 * gib}, Classes: map[string]int{"e2e": 2}, Limits: map[string]int{"e2e": 3}}}
	if p := Decide(in); len(p.Start) != 0 {
		t.Fatalf("a worker below its own limit has room: %+v", p.Start)
	}
	// At its own limit it is no room.
	in.Workers[0].Classes["e2e"] = 3
	if p := Decide(in); len(p.Start) != 1 {
		t.Fatalf("a worker at its own limit counted as room: %+v", p)
	}
	// A class the settings hold stays held, whatever the size allows.
	in.Workers, in.Limits = nil, map[string]int{"e2e": 0}
	if p := Decide(in); len(p.Start) != 0 {
		t.Fatalf("workers started for a held class: %+v", p.Start)
	}
}

// An idle worker whose size never takes the waiting class is drained: that demand does not keep
// it.
func TestDecideIdleWorkerLimitZeroDrains(t *testing.T) {
	in := input(classJobs("e2e", "a")...)
	in.LastScale = t0 // in cooldown: nothing starts, only the drain is decided
	w := LiveWorker{Name: "w1", Provider: "ubi", State: api.WorkerJoined, CPUs: 8, Mem: 30 * gib, Labels: []string{"cloud", "ubi"},
		Created: t0.Add(-time.Hour), Free: Res{8, 30 * gib}, IdleSince: t0.Add(-10 * time.Minute)}
	in.Workers = []LiveWorker{w}
	if p := Decide(in); len(p.Drain) != 0 {
		t.Fatalf("an idle worker that could take the waiting job was drained: %+v", p.Drain)
	}
	w.Limits = map[string]int{"e2e": 0}
	in.Workers = []LiveWorker{w}
	if p := Decide(in); len(p.Drain) != 1 || p.Drain[0].Name != "w1" {
		t.Fatalf("an idle worker that never takes the class was kept: %+v", p.Drain)
	}
}

func TestSelectSizesLimits(t *testing.T) {
	got, err := SelectSizes(testSizes(), []api.CloudSize{{Name: "s4", Limits: map[string]int{"full": 2}}})
	if err != nil || len(got) != 1 || got[0].Limits["full"] != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := SelectSizes(testSizes(), []api.CloudSize{{Name: "s4", Limits: map[string]int{"full": -1}}}); err == nil {
		t.Fatal("a negative limit was taken")
	}
}

// The largest size forbids the class: a worker of a smaller size that allows it still starts.
func TestDecideLargestSizeForbids(t *testing.T) {
	sizes := testSizes()
	sizes[2].Limits = map[string]int{"e2e": 0} // s8
	pol, _ := ParsePolicy(api.CloudConfig{MaxWorkers: 3})
	pp, _ := ParseProvider(api.CloudProvider{Name: "ubi"}, sizes, pol.MaxWorkers)
	in := Input{Now: t0, Policy: pol, Providers: []ProviderPolicy{pp}, Queue: classJobs("e2e", "a")}
	p := Decide(in)
	if got := strings.Join(sizesOf(p), ","); got != "s2" {
		t.Fatalf("a smaller size that allows the class: %q (%s)", got, p.Why)
	}
}
