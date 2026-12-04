package storetest

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

const gib = 1 << 30

func usage(peak int64, cpu float64, d time.Duration) *api.JobUsage {
	return &api.JobUsage{PeakMemory: peak, AvgCPUs: cpu, P95CPUs: cpu, DurationMs: d.Milliseconds(), Samples: 10}
}

// run claims the next job on machine and reports it with state and usage.
func (e *env) run(machine, state string, u *api.JobUsage) api.Job {
	e.t.Helper()
	l := e.claim(machine)
	if l == nil {
		e.t.Fatal("nothing to claim")
	}
	e.must(e.s.Report(e.ctx, org, machine, l.JobID, l.LeaseID, api.Report{State: state, ExitCode: new(int), Usage: u}))
	return e.job(l.JobID)
}

func (e *env) profiles() map[string]api.Profile {
	e.t.Helper()
	ps, err := e.s.Profiles(e.ctx, org, "")
	e.must(err)
	out := map[string]api.Profile{}
	for _, p := range ps {
		out[p.Scope+p.CommandHash] = p
	}
	return out
}

// Measured runs build a profile per scope; from three successful runs on, the scheduler counts a
// job as min(declared, estimate). The container keeps the declared limit.
func testProfiles(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 8, "32GiB")
	for range 2 {
		e.submit("unit")
		e.run(m, api.StatePassed, usage(gib, 0.5, time.Minute))
	}
	e.submit("unit")
	e.run(m, api.StateFailed, usage(6*gib, 3, time.Hour)) // failures do not count
	e.submit("unit")
	e.run(m, api.StatePassed, &api.JobUsage{}) // nothing measured: does not count
	p := e.profiles()["unit"]
	if p.Active || p.Estimate.Samples != 2 || p.Declared != (api.Resources{CPUs: 2, Memory: 4 * gib}) || p.SchedCost != p.Declared {
		t.Fatalf("two samples: %+v", p)
	}
	j := e.submit("unit")
	if j.SchedCost != nil {
		t.Fatalf("submit result is not annotated: %+v", j.SchedCost)
	}
	if got := e.job(j.ID); got.Estimate != nil || got.SchedCost == nil || got.SchedCost.CPUs != 2 {
		t.Fatalf("queued with two samples: est %+v cost %+v", got.Estimate, got.SchedCost)
	}
	e.run(m, api.StatePassed, usage(gib, 0.5, time.Minute))

	p = e.profiles()["unit"]
	wantMem := int64(math.Ceil(1.2 * gib))
	if !p.Active || p.Estimate.Samples != 3 || p.SchedCost.CPUs != 0.5 || p.SchedCost.Memory != wantMem || p.Estimate.DurationS != 60 {
		t.Fatalf("three samples: %+v", p)
	}
	j = e.submit("unit")
	if got := e.job(j.ID); got.Estimate == nil || got.SchedCost.CPUs != 0.5 || got.WaitReason == "" {
		t.Fatalf("queued job carries its estimate and scheduling cost: %+v %+v %q", got.Estimate, got.SchedCost, got.WaitReason)
	}
	l := e.claim(m)
	if l == nil || l.SchedCost == nil || l.SchedCost.CPUs != 0.5 || l.SchedCost.Memory != wantMem || l.Spec.Cost.CPUs != 2 || l.CPUOvercommit != 1.25 {
		t.Fatalf("lease: %+v", l)
	}
	if got := e.job(l.JobID); got.SchedCost == nil || got.SchedCost.CPUs != 0.5 || !strings.Contains(e.log(l.JobID), "scheduled as 0.5 cpus") {
		t.Fatalf("running job keeps the frozen cost: %+v", got.SchedCost)
	}
	ms, err := e.s.Machines(e.ctx, org)
	e.must(err)
	if ms[0].FreeCPUs != 7.5 {
		t.Fatalf("free capacity counts the scheduling cost: %+v", ms[0])
	}
	e.must(e.s.Report(e.ctx, org, m, l.JobID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))

	// allow_command scopes learn per command.
	e.submit("run", command("make a"))
	e.run(m, api.StatePassed, usage(gib, 0.5, time.Minute))
	ps := e.profiles()
	var cmd api.Profile
	for k, p := range ps {
		if strings.HasPrefix(k, "run") {
			cmd = p
		}
	}
	if len(cmd.CommandHash) != 12 || cmd.Scope != "run" {
		t.Fatalf("command profile: %+v", ps)
	}
	if only, err := e.s.Profiles(e.ctx, org, "other"); err != nil || len(only) != 0 {
		t.Fatalf("project filter: %+v %v", only, err)
	}

	// Learning off: declared costs only.
	e.settings(func(s *api.Settings) { s.ProfileWindow = -1 })
	e.submit("unit")
	if l := e.claim(m); l == nil || l.SchedCost.CPUs != 2 {
		t.Fatalf("learning off: %+v", l)
	}
}

// A running job counts as the larger of its scheduled and its measured memory; a job that
// ended drops out even if the last report still lists it.
func testMemoryPressure(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 8, "16GiB")
	e.submit("unit") // 4 GiB
	a := e.claim(m)
	e.submit("unit")
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{JobMemory: map[string]int64{a.JobID: 13 * gib, "unknown": 50 * gib}}))
	if l := e.claim(m); l != nil {
		t.Fatalf("13 GiB in use + 4 GiB exceeds 16 GiB: %+v", l)
	}
	if w := e.job(e.events(api.EvJobQueued)[1].JobID).WaitReason; w != "starts ~1h on m" { // a's timeout
		t.Fatalf("wait reason: %q", w)
	}
	e.must(e.s.Report(e.ctx, org, m, a.JobID, a.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	b := e.claim(m)
	if b == nil {
		t.Fatal("the job that used 13 GiB ended: room again")
	}
	e.submit("unit")
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{JobMemory: map[string]int64{b.JobID: gib}}))
	if l := e.claim(m); l == nil {
		t.Fatal("below its scheduled memory the schedule counts: 4 + 4 GiB fit")
	}
}

// A higher-priority job that waited preempt_after stops the preemptible job with the least
// progress; the victim is requeued without counting the attempt.
func testPreemption(t *testing.T, e *env) {
	spec := demoSpec()
	sc := spec.Scopes["unit"]
	sc.Preemptible = true
	spec.Scopes["batch"] = sc
	_, err := e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	e.must(err)
	e.settings(func(s *api.Settings) { s.CPUOvercommit = 1; s.MaxAttempts = 1 })
	m := e.join("m", 4, "8GiB")

	old := e.submit("batch") // preemptible by scope
	if !old.Preemptible || !old.Spec.Preemptible {
		t.Fatalf("scope preemptible: %+v", old)
	}
	lOld := e.claim(m)
	e.clock.Advance(time.Minute)
	young := e.submit("unit", func(s *store.Submission) { s.Request.Preemptible = true })
	lYoung := e.claim(m)
	if lOld == nil || lYoung == nil || lYoung.JobID != young.ID {
		t.Fatal("both claimed")
	}
	urgent := e.submit("unit", prio(5))
	if n, err := e.s.Preempt(e.ctx, org); err != nil || n != 0 {
		t.Fatalf("before preempt_after: %d %v", n, err)
	}
	if w := e.job(urgent.ID).WaitReason; w != "starts ~59m on m" { // the younger job's timeout
		t.Fatalf("wait reason: %q", w)
	}
	for range 5 { // heartbeats keep both leases
		e.clock.Advance(25 * time.Second)
		for _, l := range []*api.Lease{lOld, lYoung} {
			_, err := e.s.AppendLog(e.ctx, org, m, l.JobID, l.LeaseID, 0, nil)
			e.must(err)
		}
	}
	if n, err := e.s.Preempt(e.ctx, org); err != nil || n != 1 {
		t.Fatalf("preempt: %d %v", n, err)
	}
	if n, _ := e.s.Preempt(e.ctx, org); n != 0 {
		t.Fatal("a second pass must not pick more victims")
	}
	if j := e.job(young.ID); !j.PreemptReq {
		t.Fatalf("least progress is the victim: %+v", j)
	}
	if j := e.job(old.ID); j.PreemptReq {
		t.Fatal("the older job keeps running")
	}
	reply, err := e.s.AppendLog(e.ctx, org, m, young.ID, lYoung.LeaseID, 0, nil)
	e.must(err)
	if !reply.Preempt || reply.Cancel {
		t.Fatalf("heartbeat carries the preempt flag: %+v", reply)
	}
	err = e.s.Report(e.ctx, org, m, old.ID, lOld.LeaseID, api.Report{State: api.StatePreempted})
	e.wantCode(err, api.CodeBadRequest)
	e.must(e.s.Report(e.ctx, org, m, young.ID, lYoung.LeaseID, api.Report{State: api.StatePreempted}))
	j := e.job(young.ID)
	if j.State != api.StateQueued || j.Preemptions != 1 || j.Attempt != 1 || j.PreemptReq || j.Machine != "" {
		t.Fatalf("victim requeued: %+v", j)
	}
	if !strings.Contains(e.log(young.ID), "preempted") || len(e.events(api.EvJobPreempted)) != 1 {
		t.Fatal("log line and job.preempted event")
	}
	lUrgent := e.claim(m)
	if lUrgent == nil || lUrgent.JobID != urgent.ID {
		t.Fatalf("the urgent job takes the room: %+v", lUrgent)
	}

	// The requeued victim runs again; max_attempts 1 still allows it, since preemptions do not
	// count. A lease lost while stopping for preemption requeues it the same way.
	e.must(e.s.Report(e.ctx, org, m, old.ID, lOld.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	l := e.claim(m)
	if l == nil || l.JobID != young.ID || l.Attempt != 2 {
		t.Fatalf("victim runs again: %+v", l)
	}
	e.submit("unit", prio(5))
	e.clock.Advance(3 * time.Minute)
	_, err = e.s.AppendLog(e.ctx, org, m, urgent.ID, lUrgent.LeaseID, 0, nil)
	e.must(err)
	if n, _ := e.s.Preempt(e.ctx, org); n != 1 {
		t.Fatalf("second preemption: %d", n)
	}
	e.clock.Advance(20 * time.Second)
	_, err = e.s.AppendLog(e.ctx, org, m, urgent.ID, lUrgent.LeaseID, 0, nil)
	e.must(err)
	e.clock.Advance(15 * time.Second)
	_, err = e.s.Reap(e.ctx, org)
	e.must(err)
	if j := e.job(young.ID); j.State != api.StateQueued || j.Preemptions != 2 {
		t.Fatalf("lost lease while preempting: %+v", j)
	}
	if j := e.job(urgent.ID); j.State != api.StateRunning {
		t.Fatalf("the heartbeating job keeps its lease: %+v", j)
	}
}

// A cancel wins over a preemption.
func testPreemptCancel(t *testing.T, e *env) {
	e.project()
	e.settings(func(s *api.Settings) { s.CPUOvercommit = 1 })
	m := e.join("m", 2, "8GiB")
	v := e.submit("unit", func(s *store.Submission) { s.Request.Preemptible = true })
	l := e.claim(m)
	e.submit("unit", prio(5))
	e.clock.Advance(3 * time.Minute)
	_, err := e.s.AppendLog(e.ctx, org, m, v.ID, l.LeaseID, 0, nil)
	e.must(err)
	if n, _ := e.s.Preempt(e.ctx, org); n != 1 {
		t.Fatal("preempt")
	}
	_, err = e.s.Cancel(e.ctx, org, v.ID, "", "ops", false)
	e.must(err)
	reply, err := e.s.AppendLog(e.ctx, org, m, v.ID, l.LeaseID, 0, nil)
	e.must(err)
	if !reply.Cancel || reply.Preempt {
		t.Fatalf("cancel wins: %+v", reply)
	}
	e.must(e.s.Report(e.ctx, org, m, v.ID, l.LeaseID, api.Report{State: api.StatePreempted}))
	if j := e.job(v.ID); j.State != api.StateCancelled {
		t.Fatalf("cancelled: %+v", j)
	}
}

// Queued jobs say why they wait.
func testWaitReasons(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 2, "8GiB")
	e.settings(func(s *api.Settings) { s.CPUOvercommit = 1 })
	arm := e.submit("arm")
	e.submit("unit")
	e.claim(m)
	unit := e.submit("unit")
	jobs, err := e.s.Jobs(e.ctx, org, api.JobFilter{States: []string{api.StateQueued}})
	e.must(err)
	got := map[string]string{}
	for _, j := range jobs {
		got[j.ID] = j.WaitReason
	}
	if got[arm.ID] != "needs label arm64" || got[unit.ID] != "starts ~1h on m" { // the running job's timeout
		t.Fatalf("reasons: %+v", got)
	}
	if j := e.job(arm.ID); j.EstimatedStart != nil {
		t.Fatal("no machine can run it: no estimated start")
	}
}

// Within a priority, a requester's burst does not shut out another requester.
func testFairShareStore(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 2, "4GiB")
	e.settings(func(s *api.Settings) { s.CPUOvercommit = 1 })
	var alice []api.Job
	for range 3 {
		alice = append(alice, e.submit("unit", by("alice")))
	}
	e.clock.Advance(time.Second)
	bob := e.submit("unit", by("bob"))
	carol := e.submit("unit", label("requester", "carol"), by("alice")) // the requester label wins over the token
	var order []string
	for range 5 {
		l := e.claim(m)
		if l == nil {
			t.Fatal("nothing claimed")
		}
		order = append(order, l.JobID)
		e.clock.Advance(time.Minute) // it runs a while: its requester's usage grows
		e.must(e.s.Report(e.ctx, org, m, l.JobID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	}
	want := []string{alice[0].ID, bob.ID, carol.ID, alice[1].ID, alice[2].ID}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v", order, want)
	}
	e.settings(func(s *api.Settings) { s.FairHalflife = "0" })
	first := e.submit("unit", by("alice"))
	e.submit("unit", by("bob"))
	if l := e.claim(m); l.JobID != first.ID {
		t.Fatal("fair share off: FIFO")
	}
}

// The generation moves with scheduling changes, not with log bytes.
func testGeneration(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 8, "16GiB")
	g0 := e.s.Generation()
	j := e.submit("unit")
	g1 := e.s.Generation()
	if g1 == g0 {
		t.Fatal("submit must move the generation")
	}
	l := e.claim(m)
	g2 := e.s.Generation()
	if g2 == g1 {
		t.Fatal("claim must move the generation")
	}
	_, err := e.s.AppendLog(e.ctx, org, m, j.ID, l.LeaseID, 0, []byte("hello\n"))
	e.must(err)
	if e.s.Generation() != g2 {
		t.Fatal("log bytes must not move the generation")
	}
	e.must(e.s.Report(e.ctx, org, m, j.ID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	if e.s.Generation() == g2 {
		t.Fatal("report must move the generation")
	}
}
