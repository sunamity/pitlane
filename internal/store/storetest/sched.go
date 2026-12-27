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
	e.settings(func(s *api.Settings) { s.ProfileWindow = 20 })
	m := e.join("m", 8, "32GiB")
	for range 2 {
		e.submit("unit")
		e.run(m, api.StatePassed, usage(gib, 0.5, time.Minute))
	}
	e.submit("unit")
	e.run(m, api.StateFailed, usage(gib, 3, time.Hour)) // a failure counts for memory only
	e.submit("unit")
	e.run(m, api.StatePassed, &api.JobUsage{}) // nothing measured: does not count
	e.submit("unit")
	e.run(m, api.StateCancelled, usage(6*gib, 3, time.Hour)) // nor does a cancelled run
	p := e.profiles()["unit"]
	if p.Active || p.Estimate.Samples != 3 || p.Estimate.Passed != 2 || p.Declared != (api.Resources{CPUs: 2, Memory: 4 * gib}) || p.SchedCost != p.Declared {
		t.Fatalf("two passed runs and a failure: %+v", p)
	}
	j := e.submit("unit")
	if j.SchedCost != nil {
		t.Fatalf("submit result is not annotated: %+v", j.SchedCost)
	}
	if got := e.job(j.ID); got.SchedCost != nil || got.WaitReason != "" {
		t.Fatalf("a plain read is not annotated: %+v", got)
	}
	if got := e.shown(j.ID); got.Estimate != nil || got.SchedCost == nil || got.SchedCost.CPUs != 2 {
		t.Fatalf("queued with two samples: est %+v cost %+v", got.Estimate, got.SchedCost)
	}
	e.run(m, api.StatePassed, usage(gib, 0.5, time.Minute))

	p = e.profiles()["unit"]
	wantMem := int64(math.Ceil(1.2 * gib))
	if !p.Active || p.Estimate.Samples != 4 || p.Estimate.Passed != 3 || p.SchedCost.CPUs != 0.5 || p.SchedCost.Memory != wantMem ||
		p.Estimate.DurationS != 60 {
		t.Fatalf("three passed runs: %+v", p)
	}
	j = e.submit("unit")
	if got := e.shown(j.ID); got.Estimate == nil || got.SchedCost.CPUs != 0.5 || got.WaitReason == "" {
		t.Fatalf("queued job carries its estimate and scheduling cost: %+v %+v %q", got.Estimate, got.SchedCost, got.WaitReason)
	}
	l := e.claim(m)
	if l == nil || l.SchedCost == nil || l.SchedCost.CPUs != 0.5 || l.SchedCost.Memory != wantMem || l.Spec.Cost.CPUs != 2 || l.CPUOvercommit != 1 {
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

	// A failed run that needed more memory raises the memory estimate; CPU and duration still
	// come from the passed runs.
	e.submit("unit")
	e.run(m, api.StateFailed, usage(3*gib, 3, time.Hour))
	p = e.profiles()["unit"]
	if p.Estimate.Samples != 5 || p.Estimate.Passed != 3 || p.Estimate.Memory < 5*gib/2 || p.Estimate.Memory > 27*gib/10 ||
		p.Estimate.CPUs != 0.5 || p.Estimate.DurationS != 60 {
		t.Fatalf("after a failure at 3GiB (p90 2.2GiB x 1.2): %+v", p.Estimate)
	}

	// CPU is learned from each passed run's p95, not its average: a scope idle through its setup
	// and busy in bursts is counted at its busy level. A run without p95 counts its average.
	for _, p95 := range []float64{1.5, 1.5, 0} {
		e.submit("full")
		e.run(m, api.StatePassed, &api.JobUsage{PeakMemory: gib, AvgCPUs: 0.5, P95CPUs: p95, DurationMs: 60000, Samples: 10})
	}
	p = e.profiles()["full"]
	if !p.Active || p.Estimate.CPUs != 1.5 || p.SchedCost.CPUs != 1.5 {
		t.Fatalf("p95 1.5, 1.5 and a run with avg 0.5 only: p75 1.5: %+v", p)
	}
	e.submit("full")
	if l := e.claim(m); l == nil || l.SchedCost == nil || l.SchedCost.CPUs != 1.5 {
		t.Fatalf("scheduled by p95: %+v", l)
	} else {
		e.must(e.s.Report(e.ctx, org, m, l.JobID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	}

	// Learning off: declared costs only.
	e.settings(func(s *api.Settings) { s.ProfileWindow = -1 })
	e.submit("unit")
	if l := e.claim(m); l == nil || l.SchedCost.CPUs != 2 {
		t.Fatalf("learning off: %+v", l)
	}
}

// A running job holds the larger of its scheduled and its measured memory, reported with its
// heartbeat; when it ends, what it held is free again.
func testMemoryPressure(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 8, "16GiB")
	e.submit("unit") // 4 GiB
	a := e.claim(m)
	queued := e.submit("unit")
	_, err := e.s.AppendLog(e.ctx, org, m, a.JobID, a.LeaseID, 0, nil, 13*gib, "")
	e.must(err)
	if l := e.claim(m); l != nil {
		t.Fatalf("13 GiB in use + 4 GiB exceeds 16 GiB: %+v", l)
	}
	if w := e.shown(queued.ID).WaitReason; w != "starts ~1h on m" { // a's timeout
		t.Fatalf("wait reason: %q", w)
	}
	e.must(e.s.Report(e.ctx, org, m, a.JobID, a.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	b := e.claim(m)
	if b == nil {
		t.Fatal("the job that used 13 GiB ended: room again")
	}
	e.submit("unit")
	_, err = e.s.AppendLog(e.ctx, org, m, b.JobID, b.LeaseID, 0, nil, gib, "")
	e.must(err)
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
	e.settings(func(s *api.Settings) { s.PreemptAfter = "2m"; s.MaxAttempts = 1 })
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
	if w := e.shown(urgent.ID).WaitReason; w != "starts ~59m on m" { // the younger job's timeout
		t.Fatalf("wait reason: %q", w)
	}
	for range 5 { // heartbeats keep both leases
		e.clock.Advance(25 * time.Second)
		for _, l := range []*api.Lease{lOld, lYoung} {
			_, err := e.s.AppendLog(e.ctx, org, m, l.JobID, l.LeaseID, 0, nil, 0, "")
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
	reply, err := e.s.AppendLog(e.ctx, org, m, young.ID, lYoung.LeaseID, 0, nil, 0, "")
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
	// count. A lease lost after the stop was delivered requeues it the same way.
	e.must(e.s.Report(e.ctx, org, m, old.ID, lOld.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	l := e.claim(m)
	if l == nil || l.JobID != young.ID || l.Attempt != 2 {
		t.Fatalf("victim runs again: %+v", l)
	}
	e.submit("unit", prio(5))
	e.clock.Advance(3 * time.Minute)
	_, err = e.s.AppendLog(e.ctx, org, m, urgent.ID, lUrgent.LeaseID, 0, nil, 0, "")
	e.must(err)
	if n, _ := e.s.Preempt(e.ctx, org); n != 1 {
		t.Fatalf("second preemption: %d", n)
	}
	if r, err := e.s.AppendLog(e.ctx, org, m, young.ID, l.LeaseID, 0, nil, 0, ""); err != nil || !r.Preempt {
		t.Fatalf("delivered: %+v %v", r, err)
	}
	e.clock.Advance(20 * time.Second)
	_, err = e.s.AppendLog(e.ctx, org, m, urgent.ID, lUrgent.LeaseID, 0, nil, 0, "")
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
	e.settings(func(s *api.Settings) { s.PreemptAfter = "2m" })
	m := e.join("m", 2, "8GiB")
	v := e.submit("unit", func(s *store.Submission) { s.Request.Preemptible = true })
	l := e.claim(m)
	e.submit("unit", prio(5))
	e.clock.Advance(3 * time.Minute)
	_, err := e.s.AppendLog(e.ctx, org, m, v.ID, l.LeaseID, 0, nil, 0, "")
	e.must(err)
	if n, _ := e.s.Preempt(e.ctx, org); n != 1 {
		t.Fatal("preempt")
	}
	_, err = e.s.Cancel(e.ctx, org, v.ID, "", "ops", false)
	e.must(err)
	reply, err := e.s.AppendLog(e.ctx, org, m, v.ID, l.LeaseID, 0, nil, 0, "")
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
	arm := e.submit("arm")
	e.submit("unit")
	e.claim(m)
	unit := e.submit("unit")
	jobs, err := e.s.Jobs(e.ctx, org, api.JobFilter{States: []string{api.StateQueued}})
	e.must(err)
	e.must(e.s.Annotate(e.ctx, org, jobs))
	got := map[string]string{}
	for _, j := range jobs {
		got[j.ID] = j.WaitReason
	}
	if got[arm.ID] != "needs label arm64" || got[unit.ID] != "starts ~1h on m" { // the running job's timeout
		t.Fatalf("reasons: %+v", got)
	}
	if j := e.shown(arm.ID); j.EstimatedStart != nil || j.EstimatedMachine != "" {
		t.Fatal("no machine can run it: no estimated start")
	}
	if j := e.shown(unit.ID); j.EstimatedStart == nil || j.EstimatedMachine != "m" {
		t.Fatalf("estimated start on m: %+v %q", j.EstimatedStart, j.EstimatedMachine)
	}
}

// Within a priority, a requester's burst does not shut out another requester.
func testFairShareStore(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 2, "4GiB")
	e.settings(func(s *api.Settings) { s.FairHalflife = "1h" })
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

// SchedChanges fires with what scheduling decides on, not with log bytes or plain heartbeats;
// a job's memory rising above what it held is a scheduling change.
func testSchedChanges(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 8, "16GiB")
	fired := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	ch := e.s.SchedChanges()
	j := e.submit("unit")
	if !fired(ch) {
		t.Fatal("submit is a scheduling change")
	}
	ch = e.s.SchedChanges()
	l := e.claim(m)
	if !fired(ch) {
		t.Fatal("claim is a scheduling change")
	}
	ch = e.s.SchedChanges()
	_, err := e.s.AppendLog(e.ctx, org, m, j.ID, l.LeaseID, 0, []byte("hello\n"), 3*gib, "")
	e.must(err)
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{Budget: api.BudgetUpdate{CPUs: 8, Memory: "16GiB"}, Version: "test"}))
	if fired(ch) {
		t.Fatal("log bytes, memory under the schedule and an unchanged touch are not scheduling changes")
	}
	_, err = e.s.AppendLog(e.ctx, org, m, j.ID, l.LeaseID, 6, nil, 5*gib, "")
	e.must(err)
	if !fired(ch) {
		t.Fatal("memory above the schedule (4 GiB) is a scheduling change")
	}
	ch = e.s.SchedChanges()
	_, err = e.s.AppendLog(e.ctx, org, m, j.ID, l.LeaseID, 6, nil, 4*gib, "")
	e.must(err)
	if fired(ch) {
		t.Fatal("memory falling is not a scheduling change")
	}
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{Budget: api.BudgetUpdate{CPUs: 6, Memory: "16GiB"}}))
	if !fired(ch) {
		t.Fatal("a new budget is a scheduling change")
	}
	ch = e.s.SchedChanges()
	e.must(e.s.Report(e.ctx, org, m, j.ID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	if !fired(ch) {
		t.Fatal("report is a scheduling change")
	}
}

// One stop request per running job. A preemption is delivered by the heartbeat only while its
// job still needs the room, and withdrawn otherwise; once delivered it is final.
func testStopRequest(t *testing.T, e *env) {
	e.project()
	e.settings(func(s *api.Settings) { s.PreemptAfter = "2m" })
	m := e.join("m", 2, "8GiB")
	v := e.submit("unit", func(s *store.Submission) { s.Request.Preemptible = true })
	lv := e.claim(m)
	urgent := e.submit("unit", prio(5))
	e.clock.Advance(3 * time.Minute)
	beat := func() api.LogReply {
		t.Helper()
		r, err := e.s.AppendLog(e.ctx, org, m, v.ID, lv.LeaseID, 0, nil, 0, "")
		e.must(err)
		return r
	}
	beat()
	if n, _ := e.s.Preempt(e.ctx, org); n != 1 || !e.job(v.ID).PreemptReq {
		t.Fatal("preemption requested")
	}
	// The urgent job is cancelled before the heartbeat: the request is withdrawn.
	_, err := e.s.Cancel(e.ctx, org, urgent.ID, "", "ops", false)
	e.must(err)
	if r := beat(); r.Preempt || r.Cancel || e.job(v.ID).PreemptReq || !strings.Contains(e.log(v.ID), "preemption withdrawn") {
		t.Fatalf("withdrawn: %+v", r)
	}
	err = e.s.Report(e.ctx, org, m, v.ID, lv.LeaseID, api.Report{State: api.StatePreempted})
	e.wantCode(err, api.CodeBadRequest)

	// Asked again for a new urgent job; delivered; then a machine frees up: still final.
	e.submit("unit", prio(5))
	e.clock.Advance(3 * time.Minute)
	beat()
	if n, _ := e.s.Preempt(e.ctx, org); n != 1 {
		t.Fatal("second request")
	}
	if r := beat(); !r.Preempt {
		t.Fatalf("delivered: %+v", r)
	}
	e.join("m2", 4, "8GiB")
	if r := beat(); !r.Preempt {
		t.Fatalf("a delivered preemption stays: %+v", r)
	}
	e.must(e.s.Report(e.ctx, org, m, v.ID, lv.LeaseID, api.Report{State: api.StatePreempted}))
	if j := e.job(v.ID); j.State != api.StateQueued || j.Preemptions != 1 || j.PreemptReq {
		t.Fatalf("requeued: %+v", j)
	}
}

// A lease lost while a preemption was requested but not yet delivered: the machine was never
// told to stop, so the attempt counts against max_attempts like any lost lease.
func testReapUndeliveredPreempt(t *testing.T, e *env) {
	e.project()
	e.settings(func(s *api.Settings) { s.PreemptAfter = "2m"; s.MaxAttempts = 2 })
	m := e.join("m", 2, "8GiB")
	v := e.submit("unit", func(s *store.Submission) { s.Request.Preemptible = true })
	lv := e.claim(m)
	urgent := e.submit("unit", prio(5))
	e.clock.Advance(3 * time.Minute)
	if _, err := e.s.AppendLog(e.ctx, org, m, v.ID, lv.LeaseID, 0, nil, 0, ""); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.s.Preempt(e.ctx, org); n != 1 || !e.job(v.ID).PreemptReq {
		t.Fatal("preemption requested")
	}
	e.clock.Advance(time.Minute) // no heartbeat: the request is never delivered
	if n, err := e.s.Reap(e.ctx, org); err != nil || n != 1 {
		t.Fatalf("reap: %d %v", n, err)
	}
	j := e.job(v.ID)
	if j.State != api.StateQueued || j.Preemptions != 0 || j.Attempt != 1 || j.PreemptReq {
		t.Fatalf("requeued as a lost lease: %+v", j)
	}
	if evs := e.events(api.EvJobPreempted); len(evs) != 0 {
		t.Fatalf("no job.preempted: %+v", evs)
	}
	// Its second attempt (the urgent job runs first) loses its lease too: max_attempts 2 is used up.
	lu := e.claim(m)
	if lu == nil || lu.JobID != urgent.ID {
		t.Fatalf("the urgent job runs: %+v", lu)
	}
	e.must(e.s.Report(e.ctx, org, m, urgent.ID, lu.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	if l := e.claim(m); l == nil || l.JobID != v.ID || l.Attempt != 2 {
		t.Fatalf("second attempt: %+v", l)
	}
	e.clock.Advance(time.Minute)
	if _, err := e.s.Reap(e.ctx, org); err != nil {
		t.Fatal(err)
	}
	if j := e.job(v.ID); j.State != api.StateLost {
		t.Fatalf("attempt 2 of 2 lost: %+v", j)
	}
}

// A job killed for memory below its declared limit is requeued at its declared memory; that
// attempt does not count against max_attempts. Killed again at its declared memory, it fails.
func testOOMRetry(t *testing.T, e *env) {
	e.project()
	e.settings(func(s *api.Settings) { s.ProfileWindow = 20; s.MaxAttempts = 1 })
	m := e.join("m", 8, "32GiB")
	for range 3 {
		e.submit("unit")
		e.run(m, api.StatePassed, usage(gib, 0.5, time.Minute))
	}
	j := e.submit("unit")
	l := e.claim(m)
	learned := int64(math.Ceil(1.2 * gib))
	if l == nil || l.JobID != j.ID || l.SchedCost.Memory != learned || l.MemoryLimitFactor != api.DefaultMemoryLimitFactor {
		t.Fatalf("lease below declared memory: %+v", l)
	}
	e.must(e.s.Report(e.ctx, org, m, l.JobID, l.LeaseID, api.Report{State: api.StateOOM, Usage: usage(2*gib, 0.5, time.Minute)}))
	got := e.job(j.ID)
	if got.State != api.StateQueued || got.OOMRetries != 1 || got.Attempt != 1 || got.Machine != "" {
		t.Fatalf("requeued: %+v", got)
	}
	evs := e.events(api.EvJobRequeued)
	if len(evs) != 1 || evs[0].Data["reason"] != "oom" || evs[0].JobID != j.ID {
		t.Fatalf("job.requeued: %+v", evs)
	}
	if !strings.Contains(e.log(j.ID), "requeued at its declared memory; the attempt does not count") {
		t.Fatalf("log:\n%s", e.log(j.ID))
	}
	if sc := e.shown(j.ID).SchedCost; sc == nil || sc.Memory != 4*gib || sc.CPUs != 0.5 {
		t.Fatalf("queued at its declared memory (CPU stays learned): %+v", sc)
	}
	// Attempt 2 runs although max_attempts is 1, at its declared memory.
	l = e.claim(m)
	if l == nil || l.JobID != j.ID || l.Attempt != 2 || l.SchedCost.Memory != 4*gib {
		t.Fatalf("second attempt: %+v", l)
	}
	// Killed at its declared memory: an ordinary failure, whatever the machine reports.
	e.must(e.s.Report(e.ctx, org, m, l.JobID, l.LeaseID, api.Report{State: api.StateOOM}))
	got = e.job(j.ID)
	if got.State != api.StateFailed || got.ExitCode == nil || *got.ExitCode != 137 || got.Reason != "out of memory" || got.OOMRetries != 1 {
		t.Fatalf("failed at declared: %+v", got)
	}
	// The killed attempt left no profile sample behind for the retry that reported none.
	if p := e.profiles()["unit"]; p.Estimate.Samples != 3 {
		t.Fatalf("profile samples: %+v", p.Estimate)
	}

	// A lost lease after an OOM retry: the retried attempt still does not count.
	e.settings(func(s *api.Settings) { s.MaxAttempts = 2 })
	k := e.submit("unit")
	l = e.claim(m)
	e.must(e.s.Report(e.ctx, org, m, l.JobID, l.LeaseID, api.Report{State: api.StateOOM}))
	l = e.claim(m)
	if l == nil || l.JobID != k.ID {
		t.Fatalf("retry: %+v", l)
	}
	e.clock.Advance(time.Minute)
	_, err := e.s.Reap(e.ctx, org)
	e.must(err)
	if got := e.job(k.ID); got.State != api.StateQueued || got.Attempt != 2 {
		t.Fatalf("attempt 2 counts as the first of 2: %+v", got)
	}

	// memory_limit_factor 0: the lease says so (the machine keeps declared limits).
	e.settings(func(s *api.Settings) { f := 0.0; s.MemoryLimitFactor = &f })
	if l := e.claim(m); l == nil || l.MemoryLimitFactor != 0 {
		t.Fatalf("factor 0: %+v", l)
	}
}

// The scheduler's inputs are cached between scheduling changes, and every change drops them.
func testSnapshotCache(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 1, "8GiB")
	j := e.submit("unit") // 2 cpus: does not fit
	if l := e.claim(m); l != nil {
		t.Fatal("too big")
	}
	if w := e.shown(j.ID).WaitReason; w != "no machine has 2 CPU" {
		t.Fatalf("reason: %q", w)
	}
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{Budget: api.BudgetUpdate{CPUs: 2, Memory: "8GiB"}}))
	if w := e.shown(j.ID).WaitReason; w != "starting" {
		t.Fatalf("the new budget is seen: %q", w)
	}
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{Budget: api.BudgetUpdate{CPUs: 1, Memory: "8GiB"}}))
	if l := e.claim(m); l != nil {
		t.Fatal("budget lowered again")
	}
	e.settings(func(s *api.Settings) { s.CPUOvercommit = 2 })
	if l := e.claim(m); l == nil || l.JobID != j.ID {
		t.Fatalf("new settings are seen: %+v", l)
	}
	// A machine that stops calling goes offline without any change being written.
	e.submit("unit")
	e.clock.Advance(3 * time.Minute)
	if w := e.shown(e.events(api.EvJobQueued)[1].JobID).WaitReason; w != "no machine online" {
		t.Fatalf("offline: %q", w)
	}
}

// A machine that stops calling goes offline without any change being written; the preemption
// pass notices without waiting for another change.
func testPreemptAfterOffline(t *testing.T, e *env) {
	e.project()
	e.settings(func(s *api.Settings) { s.PreemptAfter = "2m" })
	m := e.join("m", 2, "8GiB")
	idle := e.join("idle", 2, "8GiB")
	v := e.submit("unit", func(s *store.Submission) { s.Request.Preemptible = true })
	lv := e.claim(m)
	e.submit("unit", prio(5))
	beat := func(d time.Duration) {
		t.Helper()
		e.clock.Advance(d)
		_, err := e.s.AppendLog(e.ctx, org, m, v.ID, lv.LeaseID, 0, nil, 0, "")
		e.must(err)
	}
	beat(time.Minute)
	e.must(e.s.TouchMachine(e.ctx, org, idle, store.Touch{})) // the idle machine's last call
	beat(time.Minute + time.Second)
	if n, _ := e.s.Preempt(e.ctx, org); n != 0 {
		t.Fatal("the urgent job fits the idle machine: nothing to preempt")
	}
	beat(90 * time.Second) // the idle machine has not called for 2.5 minutes: offline
	if n, err := e.s.Preempt(e.ctx, org); err != nil || n != 1 {
		t.Fatalf("the idle machine went offline: preempt, got %d %v", n, err)
	}
}

// The overflow threshold counts all the time a job waited: a job that waited, started and lost
// its lease (or was preempted) does not start its wait from zero when it is queued again.
func testOverflowCountsEarlierWaits(t *testing.T, e *env) {
	e.project()
	_, err := e.s.PutCloudConfig(e.ctx, org, api.CloudConfig{Enabled: true, ScaleUpWhenWaitExceeds: "15m"}, "admin", nil)
	e.must(err)
	m := e.join("m1", 2, "4GiB")
	b := e.submit("unit")
	lb := e.claim(m)
	if lb == nil || lb.JobID != b.ID {
		t.Fatalf("b: %+v", lb)
	}
	j := e.submit("unit")
	e.clock.Advance(10 * time.Minute) // j waits 10m behind b
	e.finishLease(m, lb, api.StatePassed, 0, "", nil)
	if l := e.claim(m); l == nil || l.JobID != j.ID {
		t.Fatalf("j: %+v", l)
	}
	c := e.submit("unit", prio(5)) // ahead of j once j is queued again
	e.clock.Advance(31 * time.Second)
	r, err := e.s.Reap(e.ctx, org) // j's machine stops answering: requeued
	e.must(err)
	if r.Expired != 1 || e.job(j.ID).State != api.StateQueued {
		t.Fatalf("j not requeued: %+v", r)
	}
	if l := e.claim(m); l == nil || l.JobID != c.ID {
		t.Fatalf("c: %+v", l)
	}
	overflow := func() api.Job {
		t.Helper()
		e.claim(m) // the machine is busy, but online: it keeps asking
		js, err := e.s.Jobs(e.ctx, org, api.JobFilter{States: []string{api.StateQueued}})
		e.must(err)
		for _, q := range js {
			if q.ID == j.ID {
				return q
			}
		}
		t.Fatalf("j not queued: %+v", js)
		return api.Job{}
	}
	// c has no estimate, so j has no predicted start: it becomes overflow once it waited 15m.
	e.clock.Advance(4 * time.Minute) // queued 10m, then (after its lost attempt) 4m
	if q := overflow(); q.Overflow {
		t.Fatalf("j waited 14m in all: not overflow yet: %+v", q)
	}
	e.clock.Advance(2 * time.Minute) // 10m + 6m; only 6m since it was queued again
	if q := overflow(); !q.Overflow || q.OwnWaitS != 16*60 {
		t.Fatalf("j waited 16m in all: overflow: overflow=%v own_wait_s=%v", q.Overflow, q.OwnWaitS)
	}
}
