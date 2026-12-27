package storetest

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

// sickSample is a host sample whose agent finds its container runtime broken.
func sickSample(why string) api.HostStats {
	h := hostSample(64, 8)
	h.RuntimeError = why
	return h
}

// infraFail claims a job on machine and reports it failed with an infrastructure error.
func (e *env) infraFail(machine, why string) *api.Lease {
	e.t.Helper()
	l := e.claim(machine)
	if l == nil {
		e.t.Fatalf("%s claimed nothing", machine)
	}
	e.must(e.s.Report(e.ctx, org, machine, l.JobID, l.LeaseID, api.Report{State: api.StateError, Reason: why, Infra: true}))
	return l
}

// Health: a machine whose agent reports its container runtime broken takes no jobs (Claim, the
// scheduler's view, if_idle), shows why, and a job only it could run says so. It is told once
// when it breaks and once when it works again; a stale sample holds nothing back.
func testHealth(t *testing.T, e *env) {
	e.project()
	m := e.join("mac", 8, "32GiB")
	const why = "Docker not responding: dial unix /var/run/docker.sock: connect: no such file or directory"
	ch := e.s.SchedChanges()
	e.must(e.s.SetHostStats(e.ctx, org, m, hostSample(64, 8)))
	e.must(e.s.SetHostStats(e.ctx, org, m, sickSample(why)))
	if !fired(ch) {
		t.Fatal("a broken runtime is no scheduling change")
	}
	e.must(e.s.SetHostStats(e.ctx, org, m, sickSample(why+" (again)")))
	j := e.submit("unit")
	if l := e.claim(m); l != nil {
		t.Fatalf("claimed %s with a broken runtime", l.JobID)
	}
	if got := e.shown(j.ID).WaitReason; got != m+" is unhealthy: "+why+" (again)" {
		t.Fatalf("wait reason: %q", got)
	}
	if got := e.machineNamed(m); got.Unhealthy != why+" (again)" {
		t.Fatalf("machine: %q", got.Unhealthy)
	}
	e.setWaiting(m)
	if _, err := e.submitErr("unit", handoff, ifIdle); !api.IsCode(err, api.CodeNoIdleMachine) {
		t.Fatalf("if_idle on an unhealthy machine: %v", err)
	}
	e.setWaiting()
	if evs := e.events(api.EvMachineUnhealthy); len(evs) != 1 || evs[0].Machine != m || evs[0].Data["reason"] != why {
		t.Fatalf("unhealthy events: %+v", evs)
	}

	// It works again: it takes the job, told once.
	ch = e.s.SchedChanges()
	e.must(e.s.SetHostStats(e.ctx, org, m, hostSample(64, 8)))
	e.must(e.s.SetHostStats(e.ctx, org, m, hostSample(64, 8)))
	if !fired(ch) {
		t.Fatal("a runtime that works again is no scheduling change")
	}
	if got := e.machineNamed(m); got.Unhealthy != "" {
		t.Fatalf("healthy machine: %q", got.Unhealthy)
	}
	if evs := e.events(api.EvMachineHealthy); len(evs) != 1 || evs[0].Machine != m {
		t.Fatalf("healthy events: %+v", evs)
	}
	if l := e.claim(m); l == nil || l.JobID != j.ID {
		t.Fatalf("claim once healthy: %+v", l)
	}

	// A stale sample holds nothing back.
	e.must(e.s.SetHostStats(e.ctx, org, m, sickSample(why)))
	j2 := e.submit("unit")
	if l := e.claim(m); l != nil {
		t.Fatalf("claimed %s with a broken runtime", l.JobID)
	}
	e.clock.Advance(api.HostStatsStale)
	if got := e.machineNamed(m); got.Unhealthy != "" {
		t.Fatalf("stale: %q", got.Unhealthy)
	}
	if l := e.claim(m); l == nil || l.JobID != j2.ID {
		t.Fatalf("claim with a stale sample: %+v", l)
	}

	// An agent whose runtime is down asks for no jobs, only reports: a report is a call, so the
	// machine stays online, held back as unhealthy, well past store.OnlineWindow (here one that
	// joined and never polled). One that stops reporting too goes offline as before.
	d := e.join("down", 8, "32GiB", "arm64")
	j3 := e.submit("arm")
	for i := 0; i < 4; i++ {
		e.clock.Advance(store.OnlineWindow / 2)
		e.must(e.s.SetHostStats(e.ctx, org, d, sickSample(why)))
	}
	if got := e.machineNamed(d); !got.Online || got.Unhealthy != why {
		t.Fatalf("reporting while unhealthy for %s: online %v, %q", 2*store.OnlineWindow, got.Online, got.Unhealthy)
	}
	if got := e.shown(j3.ID).WaitReason; got != d+" is unhealthy: "+why {
		t.Fatalf("wait reason while it reports: %q", got)
	}
	e.clock.Advance(store.OnlineWindow)
	if got := e.machineNamed(d); got.Online {
		t.Fatal("a machine that stopped reporting stays online")
	}
	// Its first report brings it back online: a scheduling change, and it takes the job once
	// healthy.
	ch = e.s.SchedChanges()
	e.must(e.s.SetHostStats(e.ctx, org, d, sickSample(why)))
	if !fired(ch) {
		t.Fatal("a machine back online by its report is no scheduling change")
	}
	if got := e.machineNamed(d); !got.Online {
		t.Fatal("a report does not bring it back online")
	}
	e.must(e.s.SetHostStats(e.ctx, org, d, hostSample(64, 8)))
	if l := e.claim(d); l == nil || l.JobID != j3.ID {
		t.Fatalf("claim once healthy: %+v", l)
	}

	// A healthy machine's reports are no calls: one whose lease polls fail goes offline for the
	// scheduler, however often it reports.
	h := e.join("polls-fail", 8, "32GiB", "arm64")
	j4 := e.submit("arm")
	for i := 0; i < 4; i++ {
		e.clock.Advance(store.OnlineWindow / 2)
		e.must(e.s.SetHostStats(e.ctx, org, h, hostSample(64, 8)))
	}
	if got := e.machineNamed(h); got.Online {
		t.Fatal("a healthy machine that only reports stays online")
	}
	if got := e.shown(j4.ID).WaitReason; got != "no machine online" {
		t.Fatalf("wait reason with no machine polling: %q", got)
	}
}

// Infrastructure errors: the job runs again on a machine that has not failed it so, up to
// infra_retries times, without counting against max_attempts; the failed attempt stays in its
// history. Test failures, errors that are not the machine's, and old agents (no infra flag) are
// never retried. With no other machine that could ever run it, it ends in error.
func testInfraRetry(t *testing.T, e *env) {
	e.project()
	a, b, c := e.join("a", 8, "32GiB"), e.join("b", 8, "32GiB"), e.join("c", 8, "32GiB")
	e.settings(func(s *api.Settings) { s.MaxAttempts = 1 })
	if s, err := e.s.Settings(e.ctx, org); err != nil || s.InfraRetries == nil || *s.InfraRetries != api.DefaultInfraRetries {
		t.Fatalf("infra_retries default: %+v %v", s.InfraRetries, err)
	}
	j := e.submit("unit")
	e.infraFail(a, "helper image pitlane-base:v1: docker: 503: Docker Desktop is unable to start")
	got := e.job(j.ID)
	if got.State != api.StateQueued || got.InfraRetries != 1 || !slices.Equal(got.InfraExcluded, []string{a}) {
		t.Fatalf("after an infrastructure error: %s %d %v", got.State, got.InfraRetries, got.InfraExcluded)
	}
	if l := e.claim(a); l != nil {
		t.Fatalf("the machine that failed it took it again: %s", l.JobID)
	}
	req := e.events(api.EvJobRequeued)
	if len(req) != 1 || req[0].Machine != a || req[0].Data["infra"] != true ||
		!strings.Contains(req[0].Data["reason"].(string), "Docker Desktop is unable to start") {
		t.Fatalf("requeued events: %+v", req)
	}
	if lg := e.log(j.ID); !strings.Contains(lg, "infrastructure error on "+a+": helper image") {
		t.Fatalf("log:\n%s", lg)
	}
	// Machine b fails it too; c runs it.
	e.infraFail(b, "load image: docker: 500: no space left on device")
	if l := e.claim(b); l != nil {
		t.Fatalf("b took it again: %s", l.JobID)
	}
	l := e.claim(c)
	if l == nil || l.JobID != j.ID || l.Attempt != 3 {
		t.Fatalf("claim on c: %+v", l)
	}
	e.finishLease(c, l, api.StatePassed, 0, "", nil)
	if got := e.job(j.ID); got.State != api.StatePassed || got.InfraRetries != 2 || !slices.Equal(got.InfraExcluded, []string{a, b}) {
		t.Fatalf("passed on c: %+v", got)
	}

	// The retries are spent: a third infrastructure error ends it.
	j = e.submit("unit")
	e.infraFail(a, "x")
	e.infraFail(b, "y")
	e.infraFail(c, "z: the last one")
	if got := e.job(j.ID); got.State != api.StateError || got.Reason != "z: the last one" {
		t.Fatalf("retries spent: %s %q", got.State, got.Reason)
	}

	// Never retried: a test failure, an error that is not the machine's (or from an agent that
	// does not say), an infrastructure error with infra_retries 0.
	for _, r := range []api.Report{{State: api.StateFailed, ExitCode: new(1)}, {State: api.StateError, Reason: "image build failed"}} {
		j := e.submit("unit")
		l := e.claim(a)
		e.must(e.s.Report(e.ctx, org, a, l.JobID, l.LeaseID, r))
		if got := e.job(j.ID); got.State != r.State || got.InfraRetries != 0 {
			t.Fatalf("%s: %s %d", r.State, got.State, got.InfraRetries)
		}
	}
	e.settings(func(s *api.Settings) { s.InfraRetries = new(0) })
	j = e.submit("unit")
	e.infraFail(a, "off")
	if got := e.job(j.ID); got.State != api.StateError || got.Reason != "off" {
		t.Fatalf("infra_retries 0: %s %q", got.State, got.Reason)
	}
	e.settings(func(s *api.Settings) { s.InfraRetries = nil })

	// No other machine could ever run it (labels): it ends at once.
	arm := e.join("arm", 4, "8GiB", "arm64")
	j = e.submit("arm")
	e.infraFail(arm, "dial unix docker.sock: no such file")
	if got := e.job(j.ID); got.State != api.StateError || got.Reason != "dial unix docker.sock: no such file (no other machine can run it)" {
		t.Fatalf("only machine: %s %q", got.State, got.Reason)
	}

	// Another one could, but it is not online: the job waits for it and says why, and never
	// goes back to the machine that failed it.
	arm2 := e.join("arm2", 4, "8GiB", "arm64")
	j = e.submit("arm")
	e.infraFail(arm, "broken")
	e.clock.Advance(time.Hour) // every machine goes offline
	e.must(e.s.TouchMachine(e.ctx, org, arm, store.Touch{}))
	if l := e.claim(arm); l != nil {
		t.Fatalf("back on the machine that failed it: %s", l.JobID)
	}
	if got := e.shown(j.ID).WaitReason; got != "failed on "+arm+" with an infrastructure error; waiting for another machine" {
		t.Fatalf("wait reason: %q", got)
	}
	if l := e.claim(arm2); l == nil || l.JobID != j.ID {
		t.Fatalf("claim on %s: %+v", arm2, l)
	}

	// A cancel wins over the retry.
	j = e.submit("unit")
	l = e.claim(a)
	_, err := e.s.Cancel(e.ctx, org, j.ID, "stop", "alice", false)
	e.must(err)
	e.must(e.s.Report(e.ctx, org, a, l.JobID, l.LeaseID, api.Report{State: api.StateError, Reason: "x", Infra: true}))
	if got := e.job(j.ID); got.State != api.StateCancelled {
		t.Fatalf("cancelled: %s", got.State)
	}
}

// A machine that may not build images and waited in vain for a builder hands the job back
// (api.YieldNoBuilder): another machine runs it, up to infra_retries, without a quarantine strike
// on the machine and without counting the attempt; past that the job ends with an error.
func testNoBuilderHandBack(t *testing.T, e *env) {
	e.project()
	a, b, c := e.join("a", 8, "32GiB"), e.join("b", 8, "32GiB"), e.join("c", 8, "32GiB")
	e.settings(func(s *api.Settings) { s.MaxAttempts = 1 })
	handBack := func(m string) {
		t.Helper()
		l := e.claim(m)
		if l == nil {
			t.Fatalf("no lease on %s", m)
		}
		e.must(e.s.Report(e.ctx, org, m, l.JobID, l.LeaseID, api.Report{State: api.StateYielded, Reason: api.YieldNoBuilder}))
	}
	j := e.submit("unit")
	handBack(a)
	got := e.job(j.ID)
	if got.State != api.StateQueued || got.InfraRetries != 1 || !slices.Equal(got.InfraExcluded, []string{a}) {
		t.Fatalf("after a hand-back: %s %d %v", got.State, got.InfraRetries, got.InfraExcluded)
	}
	if m := e.machineNamed(a); m.InfraErrors != 0 || m.Quarantine != nil {
		t.Fatalf("a hand-back counted against the machine: %d %+v", m.InfraErrors, m.Quarantine)
	}
	if l := e.claim(a); l != nil {
		t.Fatalf("the machine that handed it back took it again: %s", l.JobID)
	}
	if lg := e.log(j.ID); !strings.Contains(lg, "infrastructure error on "+a+": the job's image is not built, and no machine that may build it did") {
		t.Fatalf("log:\n%s", lg)
	}
	// b hands it back too; c runs it: max_attempts 1 is not spent.
	handBack(b)
	l := e.claim(c)
	if l == nil || l.JobID != j.ID {
		t.Fatalf("claim on c: %+v", l)
	}
	e.finishLease(c, l, api.StatePassed, 0, "", nil)
	if got := e.job(j.ID); got.State != api.StatePassed {
		t.Fatalf("passed on c: %s", got.State)
	}

	// No builder ever comes: the retries are spent and the job ends with the reason.
	j = e.submit("unit")
	handBack(a)
	handBack(b)
	handBack(c)
	if got := e.job(j.ID); got.State != api.StateError || !strings.Contains(got.Reason, "no machine that may build it did while "+c+" waited") {
		t.Fatalf("retries spent: %s %q", got.State, got.Reason)
	}

	// A cancel wins over the hand-back.
	j = e.submit("unit")
	l = e.claim(a)
	_, err := e.s.Cancel(e.ctx, org, j.ID, "stop", "alice", false)
	e.must(err)
	e.must(e.s.Report(e.ctx, org, a, l.JobID, l.LeaseID, api.Report{State: api.StateYielded, Reason: api.YieldNoBuilder}))
	if got := e.job(j.ID); got.State != api.StateCancelled {
		t.Fatalf("cancelled: %s", got.State)
	}
}

// A shard that hits an infrastructure error runs again elsewhere: its group neither fails nor
// cancels its other shards, and passes when every shard passes.
func testInfraRetryShard(t *testing.T, e *env) {
	e.shardedProject()
	a, b := e.join("a", 8, "32GiB"), e.join("b", 8, "32GiB")
	g := e.submitGroup("split")
	e.infraFail(a, "docker: 500: Docker Desktop is unable to start")
	if got := e.group(g.ID); api.Final(got.State) {
		t.Fatalf("group after an infrastructure error: %+v", got)
	}
	for done := 0; done < len(g.Jobs); {
		l := e.claim(b)
		if l == nil {
			if l = e.claim(a); l == nil {
				t.Fatalf("nothing to claim after %d shards", done)
			}
			e.finishLease(a, l, api.StatePassed, 0, "", nil)
		} else {
			e.finishLease(b, l, api.StatePassed, 0, "", nil)
		}
		done++
	}
	if got := e.group(g.ID); got.State != api.StatePassed {
		t.Fatalf("group: %+v", got)
	}
	if evs := e.events(api.EvJobRequeued); len(evs) != 1 || evs[0].Data["infra"] != true {
		t.Fatalf("requeued: %+v", evs)
	}
}

// Quarantine: QuarantineAfter infrastructure errors in a row keep a machine from jobs for
// QuarantineFirst; then it gets one trial job. A trial that fails so doubles the wait; one whose
// command starts lifts it. A command that starts resets the count; a resume lifts it at once.
func testQuarantine(t *testing.T, e *env) {
	e.project()
	q, o := e.join("q", 8, "32GiB"), e.join("o", 8, "32GiB")
	// Two in a row, then a command that starts: the count starts again.
	for range 2 {
		e.submit("unit")
		e.infraFail(q, "flaky")
	}
	if got := e.machineNamed(q); got.InfraErrors != 2 || got.Quarantine != nil {
		t.Fatalf("two errors: %d %+v", got.InfraErrors, got.Quarantine)
	}
	e.submit("unit")
	l := e.claim(q)
	_, err := e.s.AppendLog(e.ctx, org, q, l.JobID, l.LeaseID, 0, []byte("x"), 0, api.PhaseRunning)
	e.must(err)
	if got := e.machineNamed(q); got.InfraErrors != 0 {
		t.Fatalf("after a command started: %d", got.InfraErrors)
	}
	e.finishLease(q, l, api.StateFailed, 1, "", nil)
	for l := e.claim(o); l != nil; l = e.claim(o) { // the retried ones
		e.finishLease(o, l, api.StatePassed, 0, "", nil)
	}

	// Three in a row: quarantined.
	for range api.QuarantineAfter {
		e.submit("unit")
		e.infraFail(q, "docker: 503: Docker Desktop is unable to start")
	}
	got := e.machineNamed(q)
	if qu := got.Quarantine; qu == nil || qu.Reason != "docker: 503: Docker Desktop is unable to start" || qu.Wait != "15m" ||
		!qu.Until.Equal(e.clock.Now().Add(api.QuarantineFirst)) || qu.Trial || got.InfraErrors != api.QuarantineAfter {
		t.Fatalf("quarantine: %+v (%d errors)", got.Quarantine, got.InfraErrors)
	}
	if evs := e.events(api.EvMachineQuarantined); len(evs) != 1 || evs[0].Machine != q || evs[0].Data["wait"] != "15m" {
		t.Fatalf("quarantined events: %+v", evs)
	}
	e.submit("unit")
	if l := e.claim(q); l != nil {
		t.Fatalf("a quarantined machine took %s", l.JobID)
	}
	if c, err := e.s.Claim(e.ctx, org, q, ""); err != nil || !c.Recheck.Equal(e.clock.Now().Add(api.QuarantineFirst)) {
		t.Fatalf("recheck: %v %v", c.Recheck, err)
	}

	// The wait is over: one trial job, while it runs none.
	e.clock.Advance(api.QuarantineFirst)
	e.must(e.s.TouchMachine(e.ctx, org, q, store.Touch{}))
	e.must(e.s.TouchMachine(e.ctx, org, o, store.Touch{}))
	if got := e.machineNamed(q); got.Quarantine == nil || !got.Quarantine.Trial {
		t.Fatalf("trial due: %+v", got.Quarantine)
	}
	e.submit("unit")
	trial := e.claim(q)
	if trial == nil {
		t.Fatal("no trial job")
	}
	if l := e.claim(q); l != nil {
		t.Fatalf("a second job during the trial: %s", l.JobID)
	}
	e.must(e.s.Report(e.ctx, org, q, trial.JobID, trial.LeaseID, api.Report{State: api.StateError, Reason: "still broken", Infra: true}))
	if got := e.machineNamed(q); got.Quarantine == nil || got.Quarantine.Wait != "30m" || got.Quarantine.Trial {
		t.Fatalf("failed trial: %+v", got.Quarantine)
	}
	if evs := e.events(api.EvMachineQuarantined); len(evs) != 2 || evs[1].Data["wait"] != "30m" {
		t.Fatalf("quarantined events: %+v", evs)
	}

	// The next trial's command starts: lifted.
	e.clock.Advance(30 * time.Minute)
	e.must(e.s.TouchMachine(e.ctx, org, q, store.Touch{}))
	trial = e.claim(q)
	if trial == nil {
		t.Fatal("no second trial job")
	}
	_, err = e.s.AppendLog(e.ctx, org, q, trial.JobID, trial.LeaseID, 0, []byte("x"), 0, api.PhaseRunning)
	e.must(err)
	if got := e.machineNamed(q); got.Quarantine != nil || got.InfraErrors != 0 {
		t.Fatalf("after a trial's command started: %+v %d", got.Quarantine, got.InfraErrors)
	}
	if evs := e.events(api.EvMachineUnquarantined); len(evs) != 1 || evs[0].Machine != q {
		t.Fatalf("unquarantined events: %+v", evs)
	}
	e.finishLease(q, trial, api.StatePassed, 0, "", nil)

	// Quarantined again; a resume lifts it at once and says who.
	for range api.QuarantineAfter {
		e.submit("unit")
		e.infraFail(q, "broken")
	}
	if got := e.machineNamed(q); got.Quarantine == nil {
		t.Fatal("not quarantined again")
	}
	_, err = e.s.SetMachineState(e.ctx, org, q, sched.Active, "bob")
	e.must(err)
	got = e.machineNamed(q)
	if got.Quarantine != nil || got.InfraErrors != 0 || got.StateBy != "bob" || got.StateAt == nil || !got.StateAt.Equal(e.clock.Now()) {
		t.Fatalf("after a resume: %+v %d %q %v", got.Quarantine, got.InfraErrors, got.StateBy, got.StateAt)
	}
	if evs := e.events(api.EvMachineUnquarantined); len(evs) != 2 || evs[1].Actor != "bob" {
		t.Fatalf("unquarantined events: %+v", evs)
	}
	j := e.submit("unit")
	l = e.claim(q)
	if l == nil || l.JobID != j.ID {
		t.Fatalf("a resumed machine takes jobs: %+v", l)
	}

	// Jobs claimed before a quarantine began that fail after its wait are no trials: they count,
	// but the wait does not double.
	e.settings(func(s *api.Settings) { s.LeaseTTL = "2h" })
	straggler := e.claim(q) // l and straggler run on, claimed before the quarantine
	if straggler == nil {
		e.submit("unit")
		straggler = e.claim(q)
	}
	for range api.QuarantineAfter {
		e.submit("unit")
		e.infraFail(q, "broken again")
	}
	if got := e.machineNamed(q); got.Quarantine == nil || got.Quarantine.Wait != "15m" {
		t.Fatalf("quarantined with jobs running: %+v", got.Quarantine)
	}
	e.clock.Advance(api.QuarantineFirst)
	e.must(e.s.TouchMachine(e.ctx, org, q, store.Touch{}))
	for _, old := range []*api.Lease{l, straggler} {
		e.must(e.s.Report(e.ctx, org, q, old.JobID, old.LeaseID, api.Report{State: api.StateError, Reason: "straggler", Infra: true}))
	}
	if got := e.machineNamed(q); got.Quarantine == nil || got.Quarantine.Wait != "15m" || !got.Quarantine.Trial ||
		got.InfraErrors != api.QuarantineAfter+2 {
		t.Fatalf("after jobs claimed before the quarantine failed: %+v (%d errors)", got.Quarantine, got.InfraErrors)
	}
	if evs := e.events(api.EvMachineQuarantined); len(evs) != 4 {
		t.Fatalf("quarantined events: %d", len(evs))
	}
}
