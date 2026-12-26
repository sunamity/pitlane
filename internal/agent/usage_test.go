package agent

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

// fakeStats answers stats from a script per container: one entry per call.
type fakeStats struct {
	script map[string][]docker.Stats
	calls  map[string]int
}

func (f *fakeStats) ContainerStats(_ context.Context, id string) (docker.Stats, error) {
	n := f.calls[id]
	f.calls[id]++
	if n >= len(f.script[id]) {
		return docker.Stats{}, errors.New("gone")
	}
	return f.script[id][n], nil
}

func stat(at time.Time, cpuNs uint64, usage, inactive uint64) docker.Stats {
	var s docker.Stats
	s.Read = at
	s.CPUStats.CPUUsage.TotalUsage = cpuNs
	s.MemoryStats.Usage = usage
	s.MemoryStats.Stats = map[string]uint64{"inactive_file": inactive}
	return s
}

func TestSamplerPeakAndCPU(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const mib = 1 << 20
	f := &fakeStats{calls: map[string]int{}, script: map[string][]docker.Stats{
		"job": {
			stat(t0, 0, 100*mib, 20*mib),                           // 80 MiB working set
			stat(t0.Add(2*time.Second), 2e9, 300*mib, 20*mib),      // 1 core, 280 MiB
			stat(t0.Add(4*time.Second), 6e9, 200*mib, 20*mib),      // 2 cores, 180 MiB
			stat(t0.Add(6*time.Second), 6e9+5e8, 150*mib, 100*mib), // 0.25 cores, 50 MiB
		},
		"db": {
			stat(t0, 0, 50*mib, 0),
			stat(t0.Add(2*time.Second), 1e9, 60*mib, 0), // 0.5 cores
			// then it ends: no more samples
		},
	}}
	s := newSampler(f, map[string]string{"": "job", "db": "db"})
	if s.result(time.Second) != nil {
		t.Fatal("no samples: no usage")
	}
	for range 4 {
		s.sample(context.Background())
	}
	if got := s.inUse(); got != 50*mib {
		t.Fatalf("in use at the last sample: %d", got)
	}
	u := s.result(6 * time.Second)
	if u == nil || u.Samples != 4 || u.DurationMs != 6000 {
		t.Fatalf("usage %+v", u)
	}
	if u.PeakMemory != (280+60)*mib {
		t.Fatalf("peak is the highest summed sample: %d MiB", u.PeakMemory/mib)
	}
	// Per interval: 1+0.5, 2, 0.25 cores.
	if math.Abs(u.AvgCPUs-(1.5+2+0.25)/3) > 1e-9 || u.P95CPUs < 1.9 {
		t.Fatalf("cpu avg %g p95 %g", u.AvgCPUs, u.P95CPUs)
	}
}

func TestStatsMemoryCgroupV1(t *testing.T) {
	var s docker.Stats
	s.MemoryStats.Usage = 100
	s.MemoryStats.Stats = map[string]uint64{"total_inactive_file": 30}
	if s.Memory() != 70 {
		t.Fatal(s.Memory())
	}
	s.MemoryStats.Stats = map[string]uint64{"inactive_file": 200}
	if s.Memory() != 0 {
		t.Fatal("never negative")
	}
}

// The agent keeps polling while the scheduling cost of its leases leaves room, CPU times the
// server's overcommit; leases from older servers count their declared cost.
func TestHasCapacitySchedCost(t *testing.T) {
	a := &Agent{cfg: &Config{Budget: api.Budget{CPUs: 8, Memory: "16GiB"}}, budgetMem: 16 << 30, running: map[string]*runningJob{}}
	declared := api.JobSpec{Cost: api.Cost{CPUs: 4, Memory: "8GiB"}}
	a.running["a"] = &runningJob{lease: &api.Lease{Spec: declared, SchedCost: &api.Resources{CPUs: 1, Memory: 2 << 30}, CPUOvercommit: 1.25}}
	a.running["b"] = &runningJob{lease: &api.Lease{Spec: declared, SchedCost: &api.Resources{CPUs: 1, Memory: 2 << 30}, CPUOvercommit: 1.25}}
	if !a.hasCapacity() {
		t.Fatal("2 of 10 cpus scheduled: room")
	}
	a.running["c"] = &runningJob{lease: &api.Lease{Spec: declared, SchedCost: &api.Resources{CPUs: 8, Memory: 1 << 30}, CPUOvercommit: 1.25}}
	if a.hasCapacity() {
		t.Fatal("10 of 10 cpus scheduled: full")
	}
	a.running = map[string]*runningJob{"old": {lease: &api.Lease{Spec: declared}}, "old2": {lease: &api.Lease{Spec: declared}}}
	if a.hasCapacity() {
		t.Fatal("older server: two declared 4-cpu jobs fill 8 cpus")
	}
}

func TestUploaderPreempt(t *testing.T) {
	f := &fakeLog{preempt: true}
	var preempted bool
	u := &uploader{c: f, buf: &logBuffer{}, onPreempt: func() { preempted = true }}
	if err := u.sync(context.Background()); err != nil || !preempted {
		t.Fatalf("preempt flag not seen: %v %v", err, preempted)
	}
	f.cancel, preempted = true, false
	if err := u.sync(context.Background()); err != nil || preempted {
		t.Fatal("a cancel wins over a preemption")
	}
}

// A container's soft memory reservation is its share of the job's scheduling cost, never above
// its hard limit, and none when the job is scheduled at its declared cost.
func TestSoftMem(t *testing.T) {
	const mib = 1 << 20
	spec := api.JobSpec{Cost: api.Cost{CPUs: 1, Memory: "768MiB"},
		Services: map[string]api.Service{"db": {Cost: &api.Cost{CPUs: 0.5, Memory: "256MiB"}}}}
	j := &job{l: &api.Lease{Spec: spec, SchedCost: &api.Resources{CPUs: 0.5, Memory: 512 * mib}}}
	if got := j.softMem(768 * mib); got != 384*mib {
		t.Errorf("job container: %d MiB, want half of 768", got/mib)
	}
	if got := j.softMem(256 * mib); got != 128*mib {
		t.Errorf("service: %d MiB, want half of 256", got/mib)
	}
	j.l.SchedCost = &api.Resources{CPUs: 1.5, Memory: 1024 * mib}
	if got := j.softMem(768 * mib); got != 0 {
		t.Errorf("scheduled at the declared cost: %d", got)
	}
	j.l.SchedCost = nil
	if got := j.softMem(768 * mib); got != 0 {
		t.Errorf("an older server: %d", got)
	}
}

// A container's hard memory limit is the job's scheduling memory times memory_limit_factor,
// never above the container's declared limit; the declared limit when the factor is 0 (or an
// older server sends none) or the job is scheduled at its declared cost. The soft reservation
// stays the container's share.
func TestHardMem(t *testing.T) {
	const mib = 1 << 20
	spec := api.JobSpec{Cost: api.Cost{CPUs: 1, Memory: "768MiB"},
		Services: map[string]api.Service{"db": {Cost: &api.Cost{CPUs: 0.5, Memory: "256MiB"}}}}
	j := &job{l: &api.Lease{Spec: spec, SchedCost: &api.Resources{CPUs: 0.5, Memory: 256 * mib}, MemoryLimitFactor: 1.5}}
	if got := j.hardMem(768 * mib); got != 384*mib { // 256 x 1.5
		t.Errorf("job container: %d MiB, want 384", got/mib)
	}
	if got := j.hardMem(256 * mib); got != 256*mib { // never above its declared 256
		t.Errorf("service: %d MiB, want 256", got/mib)
	}
	j.l.SchedCost = nil
	if got := j.hardMem(768 * mib); got != 768*mib {
		t.Errorf("an older server: %d MiB", got/mib)
	}
	j.l.SchedCost = &api.Resources{CPUs: 0.5, Memory: 256 * mib}
	j.l.MemoryLimitFactor = 10
	if got := j.hardMem(768 * mib); got != 768*mib {
		t.Errorf("never above declared: %d MiB", got/mib)
	}
	j.l.MemoryLimitFactor = 0
	if got := j.hardMem(768 * mib); got != 768*mib {
		t.Errorf("factor 0: %d MiB, want declared", got/mib)
	}
	j.l.MemoryLimitFactor, j.l.SchedCost = 1.5, &api.Resources{CPUs: 0.5, Memory: 1024 * mib}
	if got := j.hardMem(768 * mib); got != 768*mib {
		t.Errorf("scheduled at declared: %d MiB", got/mib)
	}
}

// The job container's environment carries its limits: PITLANE_CPUS (the declared cpus, or the
// machine's when it has fewer, as a decimal) and PITLANE_MEMORY (the hard memory limit, in bytes), next to the other PITLANE_*
// variables. The spec's env cannot override them.
func TestJobEnvLimits(t *testing.T) {
	const mib = 1 << 20
	spec := api.JobSpec{Cost: api.Cost{CPUs: 2.5, Memory: "768MiB"}, Env: map[string]string{"PITLANE_CPUS": "99", "FOO": "bar"}}
	j := &job{a: &Agent{cfg: &Config{Name: "m1"}}, l: &api.Lease{JobID: "j1", Spec: spec}}
	env := map[string]string{}
	for _, kv := range j.env(384 * mib) {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	if env["PITLANE_CPUS"] != "2.5" || env["PITLANE_MEMORY"] != "402653184" || env["PITLANE_JOB_ID"] != "j1" || env["PITLANE_MACHINE"] != "m1" || env["FOO"] != "bar" {
		t.Errorf("env: %v", env)
	}
	j.l.Spec.Cost.CPUs = 5
	for _, kv := range j.env(768 * mib) {
		if strings.HasPrefix(kv, "PITLANE_CPUS=") && kv != "PITLANE_CPUS=5" {
			t.Errorf("whole cpus: %s", kv)
		}
	}
	j.a.runtimeCPUs.Store(4)
	if env := j.env(768 * mib); !slices.Contains(env, "PITLANE_CPUS=4") {
		t.Errorf("on a machine with 4 cpus: %v", env)
	}
}

// A container never asks for more CPUs than the runtime has: a job scheduled at its learned
// cost may run on a machine smaller than its declared one.
func TestCPULimit(t *testing.T) {
	a := &Agent{cfg: &Config{}}
	if got := a.cpuLimit(6e9); got != 6e9 {
		t.Errorf("runtime size unknown: %d", got)
	}
	a.setRuntime(docker.Info{Architecture: "x86_64", NCPU: 4})
	for declared, want := range map[int64]int64{6e9: 4e9, 4e9: 4e9, 5e8: 5e8, 0: 0} {
		if got := a.cpuLimit(declared); got != want {
			t.Errorf("declared %d: got %d, want %d", declared, got, want)
		}
	}
}
