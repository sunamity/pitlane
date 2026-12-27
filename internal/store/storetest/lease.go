package storetest

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func testClaimConcurrent(t *testing.T, e *env) {
	e.project()
	const jobs, machines, workers = 24, 4, 3
	queued := map[string]bool{}
	for range jobs {
		queued[e.submit("unit", handoff).ID] = true
	}
	var names []string
	for i := range machines {
		names = append(names, e.join(fmt.Sprintf("m%d", i), 64, "256GiB"))
	}

	var mu sync.Mutex
	claimed := map[string]int{}
	var wg sync.WaitGroup
	for _, m := range names {
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					c, err := e.s.Claim(e.ctx, org, m, "")
					l := c.Lease
					if err != nil {
						t.Error(err)
						return
					}
					if l == nil {
						return
					}
					mu.Lock()
					claimed[l.JobID]++
					mu.Unlock()
				}
			}()
		}
	}
	wg.Wait()
	if len(claimed) != jobs {
		t.Fatalf("claimed %d distinct jobs, want %d", len(claimed), jobs)
	}
	for id, n := range claimed {
		if n != 1 || !queued[id] {
			t.Fatalf("job %s claimed %d times", id, n)
		}
		if j := e.job(id); j.State != api.StateRunning || j.Attempt != 1 {
			t.Fatalf("job %s: %+v", id, j)
		}
	}
}

func testClaimRules(t *testing.T, e *env) {
	e.project()
	small := e.join("small", 2, "4GiB")
	arm := e.join("arm", 8, "32GiB", "arm64")
	big := e.join("big", 8, "32GiB")

	full := e.submit("full")
	unit := e.submit("unit")
	if l := e.claim(small); l == nil || l.JobID != unit.ID {
		t.Fatalf("small machine skips the full job and takes unit: %+v", l)
	}
	if l := e.claim(small); l != nil {
		t.Fatalf("small machine is full: %+v", l)
	}

	armJob := e.submit("arm")
	e.settings(func(s *api.Settings) { s.Limits = map[string]int{"full": 1} })
	if l := e.claim(big); l == nil || l.JobID != full.ID {
		t.Fatalf("big takes full: %+v", l)
	}
	full2 := e.submit("full")
	if l := e.claim(big); l != nil {
		t.Fatalf("big must not take the arm job or a second full job: %+v", l)
	}
	if l := e.claim(arm); l == nil || l.JobID != armJob.ID {
		t.Fatalf("arm machine takes the arm job (full2 blocked by class limit): %+v", l)
	}
	e.settings(func(s *api.Settings) { s.Limits = map[string]int{"full": 2} })
	if l := e.claim(arm); l == nil || l.JobID != full2.ID {
		t.Fatalf("raised limit: %+v", l)
	}

	low := e.submit("unit")
	high := e.submit("unit", prio(5))
	_, err := e.s.SetMachineState(e.ctx, org, big, "draining", "ops")
	e.must(err)
	if l := e.claim(big); l != nil {
		t.Fatal("draining machine takes nothing")
	}
	_, err = e.s.SetMachineState(e.ctx, org, big, "active", "ops")
	e.must(err)
	if l := e.claim(big); l == nil || l.JobID != high.ID {
		t.Fatalf("priority first: %+v", l)
	}
	if l := e.claim(arm); l == nil || l.JobID != low.ID {
		t.Fatalf("then the rest: %+v", l)
	}
	if l := e.claim(big); l != nil && l.HeartbeatMs != 3000 {
		t.Fatalf("heartbeat: %+v", l)
	}
	_, err = e.s.Claim(e.ctx, org, "ghost", "")
	e.wantCode(err, api.CodeNotFound)
}

func testLogAndFencing(t *testing.T, e *env) {
	e.project()
	m1 := e.join("m1", 8, "16GiB")
	m2 := e.join("m2", 8, "16GiB")
	j := e.submit("unit")
	l := e.claim(m1)
	if l.Attempt != 1 || l.Spec.Command != "make unit" || l.Commit != j.Commit {
		t.Fatalf("lease: %+v", l)
	}

	r, err := e.s.AppendLog(e.ctx, org, m1, j.ID, l.LeaseID, 0, []byte("hello "), 0, "")
	e.must(err)
	if r.Accepted != 6 || r.Cancel {
		t.Fatalf("append: %+v", r)
	}
	r, err = e.s.AppendLog(e.ctx, org, m1, j.ID, l.LeaseID, 0, []byte("hello world\n"), 0, "")
	e.must(err)
	if r.Accepted != 12 {
		t.Fatalf("resend keeps only the new suffix: %+v", r)
	}
	r, err = e.s.AppendLog(e.ctx, org, m1, j.ID, l.LeaseID, 20, []byte("gap"), 0, "")
	e.wantCode(err, api.CodeConflict)
	if r.Accepted != 12 {
		t.Fatalf("conflict reply carries accepted: %+v", r)
	}
	_, err = e.s.AppendLog(e.ctx, org, m1, j.ID, "l-wrong", 12, []byte("x"), 0, "")
	e.wantCode(err, api.CodeStaleLease)
	_, err = e.s.AppendLog(e.ctx, org, m2, j.ID, l.LeaseID, 12, []byte("x"), 0, "")
	e.wantCode(err, api.CodeStaleLease)
	_, err = e.s.LeasedJob(e.ctx, org, m1, j.ID, l.LeaseID)
	e.must(err)

	log := e.log(j.ID)
	if !strings.Contains(log, "[pitlane] attempt 1 on m1\nhello world\n") || strings.Count(log, "hello") != 1 {
		t.Fatalf("log: %q", log)
	}

	// The lease expires; m2 takes the job. m1's lease is now stale everywhere.
	e.clock.Advance(31 * time.Second)
	reaped, err := e.s.Reap(e.ctx, org)
	e.must(err)
	if reaped.Expired != 1 {
		t.Fatalf("reaped %d", reaped.Expired)
	}
	l2 := e.claim(m2)
	if l2 == nil || l2.Attempt != 2 || l2.LeaseID == l.LeaseID {
		t.Fatalf("second lease: %+v", l2)
	}
	_, err = e.s.AppendLog(e.ctx, org, m1, j.ID, l.LeaseID, 12, []byte("late"), 0, "")
	e.wantCode(err, api.CodeStaleLease)
	e.wantCode(e.s.Report(e.ctx, org, m1, j.ID, l.LeaseID, api.Report{State: api.StatePassed}), api.CodeStaleLease)
	_, err = e.s.LeasedJob(e.ctx, org, m1, j.ID, l.LeaseID)
	e.wantCode(err, api.CodeStaleLease)

	// The new attempt's offsets start at zero.
	r, err = e.s.AppendLog(e.ctx, org, m2, j.ID, l2.LeaseID, 0, []byte("again\n"), 0, "")
	e.must(err)
	if r.Accepted != 6 {
		t.Fatalf("attempt 2 accepted: %+v", r)
	}
	e.wantCode(e.s.Report(e.ctx, org, m2, j.ID, l2.LeaseID, api.Report{State: "weird"}), api.CodeBadRequest)
	exit := 1
	e.must(e.s.Report(e.ctx, org, m2, j.ID, l2.LeaseID, api.Report{State: api.StateFailed, ExitCode: &exit}))
	got := e.job(j.ID)
	if got.State != api.StateFailed || got.ExitCode == nil || *got.ExitCode != 1 || got.Attempt != 2 || got.Machine != m2 {
		t.Fatalf("final: %+v", got)
	}
	e.wantCode(e.s.Report(e.ctx, org, m2, j.ID, l2.LeaseID, api.Report{State: api.StatePassed}), api.CodeStaleLease)
	log = e.log(j.ID)
	for _, want := range []string{"m1 lost the lease; requeued", "attempt 2 on m2\nagain\n", "failed (exit 1)"} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %q: %q", want, log)
		}
	}
}

func testHeartbeatExtends(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 8, "16GiB")
	j := e.submit("unit")
	l := e.claim(m)
	if l.LeaseTTLMs != 30000 {
		t.Fatalf("lease_ttl_ms %d, want the settings' 30s", l.LeaseTTLMs)
	}
	e.clock.Advance(20 * time.Second)
	_, err := e.s.AppendLog(e.ctx, org, m, j.ID, l.LeaseID, 0, nil, 0, "")
	e.must(err)
	e.clock.Advance(20 * time.Second)
	if r, _ := e.s.Reap(e.ctx, org); r.Expired != 0 {
		t.Fatal("heartbeat should have extended the lease")
	}
	e.clock.Advance(11 * time.Second)
	if r, _ := e.s.Reap(e.ctx, org); r.Expired != 1 {
		t.Fatal("lease should expire 30s after the last heartbeat")
	}
}

// wallClocked is a store whose stall measurement runs on a clock the test sets (the reaper
// measures the server's own stalls by the wall clock, apart from the store's clock).
type wallClocked interface{ SetWallClock(func() time.Time) }

// The server itself stalls (no reaper pass for 40 s, 39 s past its tick): the leases that ran out meanwhile do so on
// its account. The reaper gives each a fresh TTL instead of requeueing the jobs, and a late
// heartbeat with the old lease goes on. A machine that is really gone is still noticed: one TTL
// after the stall with no heartbeat, or after maxExtensions stalls in a row without one.
func testStallKeepsLeases(t *testing.T, e *env) {
	w, ok := e.s.(wallClocked)
	if !ok {
		t.Skip("the store cannot take a wall clock")
	}
	wall := NewClock()
	w.SetWallClock(wall.Now)
	tick := func(d time.Duration) store.Reaped { // d passes on both clocks, then a reaper pass
		t.Helper()
		e.clock.Advance(d)
		wall.Advance(d)
		r, err := e.s.Reap(e.ctx, org)
		e.must(err)
		return r
	}
	e.project()
	m := e.join("m1", 8, "16GiB")
	j := e.submit("unit")
	l := e.claim(m)
	if r := tick(time.Second); r.Expired != 0 || r.Stalled != 0 {
		t.Fatalf("a normal pass: %+v", r)
	}
	// 40 s with no pass: the lease ran out during the stall.
	r := tick(40 * time.Second)
	if r.Expired != 0 || r.Extended != 1 || r.Stalled < 39*time.Second {
		t.Fatalf("after a stall: %+v", r)
	}
	if got := e.job(j.ID); got.State != api.StateRunning || got.Attempt != 1 || got.Machine != m {
		t.Fatalf("the job must run on: %+v", got)
	}
	if !strings.Contains(e.log(j.ID), "the server stalled for 39s and could not take heartbeats; the lease runs on") {
		t.Fatalf("no note in the log:\n%s", e.log(j.ID))
	}
	// The machine's heartbeat, sent during the stall, arrives now: same lease, the attempt goes on.
	_, err := e.s.AppendLog(e.ctx, org, m, j.ID, l.LeaseID, 0, []byte("still here\n"), 0, "")
	e.must(err)
	// Then the machine goes for good: normal passes notice it one TTL after its last heartbeat.
	for range 29 {
		if r := tick(time.Second); r.Expired != 0 {
			t.Fatalf("expired before the TTL: %+v", r)
		}
	}
	if r := tick(2 * time.Second); r.Expired != 1 {
		t.Fatalf("a gone machine must still lose the lease: %+v", r)
	}
	if got := e.job(j.ID); got.State != api.StateQueued || got.Attempt != 1 {
		t.Fatalf("requeued: %+v", got)
	}

	// Stalls that never end: a machine with no heartbeat gets 3 fresh TTLs, then loses the lease.
	e.claim(m)
	tick(time.Second)
	for i := 1; i <= 3; i++ {
		if r := tick(40 * time.Second); r.Expired != 0 || r.Extended != 1 {
			t.Fatalf("stall %d: %+v", i, r)
		}
	}
	if r := tick(40 * time.Second); r.Expired != 1 || r.Extended != 0 {
		t.Fatalf("stall 4 with no heartbeat since 3: %+v", r)
	}
}

// A machine cut off from the server keeps running the job for up to four TTLs, while the server
// (not stalled) requeued it and another machine runs it. When the first machine gets through
// again, its log and its result are refused (stale lease, 409), before and after the second run
// reports, and never change the second run's attempt, log or result.
func testLateMachineNeverOverwrites(t *testing.T, e *env) {
	e.project()
	m1 := e.join("m1", 8, "16GiB")
	j := e.submit("unit")
	l1 := e.claim(m1)
	m2 := e.join("m2", 8, "16GiB")
	e.clock.Advance(31 * time.Second) // no heartbeat from m1: a normal expiry
	r, err := e.s.Reap(e.ctx, org)
	e.must(err)
	if r.Expired != 1 || r.Extended != 0 {
		t.Fatalf("reap: %+v", r)
	}
	l2 := e.claim(m2)
	if l2 == nil || l2.Attempt != 2 {
		t.Fatalf("m2's lease: %+v", l2)
	}
	_, err = e.s.AppendLog(e.ctx, org, m2, j.ID, l2.LeaseID, 0, []byte("second run\n"), 0, "")
	e.must(err)

	// m1 is still within its four TTLs and gets through: refused, the job stays m2's.
	e.clock.Advance(30 * time.Second)
	_, err = e.s.AppendLog(e.ctx, org, m1, j.ID, l1.LeaseID, 0, []byte("first run, late\n"), 0, "")
	e.wantCode(err, api.CodeStaleLease)
	e.wantCode(e.s.Report(e.ctx, org, m1, j.ID, l1.LeaseID, api.Report{State: api.StatePassed}), api.CodeStaleLease)
	if got := e.job(j.ID); got.State != api.StateRunning || got.Machine != m2 || got.Attempt != 2 {
		t.Fatalf("after m1's late calls: %+v", got)
	}

	exit := 1
	e.must(e.s.Report(e.ctx, org, m2, j.ID, l2.LeaseID, api.Report{State: api.StateFailed, ExitCode: &exit}))
	// m1 finishes later still and reports success: refused, the second run's result stands.
	e.wantCode(e.s.Report(e.ctx, org, m1, j.ID, l1.LeaseID, api.Report{State: api.StatePassed}), api.CodeStaleLease)
	_, err = e.s.AppendLog(e.ctx, org, m1, j.ID, l1.LeaseID, 0, []byte("first run, late\n"), 0, "")
	e.wantCode(err, api.CodeStaleLease)
	got := e.job(j.ID)
	if got.State != api.StateFailed || got.Machine != m2 || got.Attempt != 2 || got.ExitCode == nil || *got.ExitCode != 1 {
		t.Fatalf("final: %+v", got)
	}
	if log := e.log(j.ID); strings.Contains(log, "first run, late") || !strings.Contains(log, "second run") {
		t.Fatalf("log: %q", log)
	}
}

func testReaperRequeueThenLost(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 8, "16GiB")
	j := e.submit("unit")
	e.claim(m)
	e.clock.Advance(31 * time.Second)
	_, err := e.s.Reap(e.ctx, org)
	e.must(err)
	if got := e.job(j.ID); got.State != api.StateQueued || got.Attempt != 1 || got.Machine != "" {
		t.Fatalf("requeued: %+v", got)
	}
	if l := e.claim(m); l.Attempt != 2 {
		t.Fatalf("attempt 2: %+v", l)
	}
	e.clock.Advance(31 * time.Second)
	_, err = e.s.Reap(e.ctx, org)
	e.must(err)
	got := e.job(j.ID)
	if got.State != api.StateLost || got.FinishedAt == nil {
		t.Fatalf("lost: %+v", got)
	}
	if evs := e.events(api.EvJobRequeued); len(evs) != 1 {
		t.Fatalf("requeued events: %+v", evs)
	}
	evs := e.events(api.EvJobFinished)
	if len(evs) != 1 || evs[0].Data["state"] != api.StateLost {
		t.Fatalf("finished events: %+v", evs)
	}
}

func testReportOutputs(t *testing.T, e *env) {
	spec := demoSpec()
	spec.OutputsMax = "10"
	_, err := e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	e.must(err)
	m := e.join("m1", 8, "16GiB")
	j := e.submit("unit")
	l := e.claim(m)
	exit := 0
	e.must(e.s.Report(e.ctx, org, m, j.ID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: &exit,
		Outputs: map[string][]byte{"a.txt": []byte("123456"), "b.txt": []byte("789012")}}))
	out, err := e.s.Outputs(e.ctx, org, j.ID)
	e.must(err)
	if len(out) != 1 || string(out["a.txt"]) != "123456" {
		t.Fatalf("outputs: %v", out)
	}
	if got := e.job(j.ID); got.State != api.StatePassed || !strings.Contains(got.Reason, "b.txt") {
		t.Fatalf("job: %+v", got)
	}
	empty := e.submit("unit")
	if out, _ := e.s.Outputs(e.ctx, org, empty.ID); out == nil || len(out) != 0 {
		t.Fatalf("no outputs is an empty map: %v", out)
	}
}

// A job's services count toward its cost: the scheduler fits job + services, and the frozen spec
// carries each service's effective cost (the default when the project declares none).
func testServiceCost(t *testing.T, e *env) {
	spec := api.ProjectSpec{Project: "svc", Image: "registry.example.com/svc:1", Scopes: map[string]api.ScopeSpec{
		"it": {Command: "make it", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}, Services: map[string]api.Service{
			"db":    {Image: "db:1", Cost: &api.Cost{CPUs: 1, Memory: "1GiB"}},
			"cache": {Image: "cache:1"},
		}},
	}}
	res, err := e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	e.must(err)
	if res.Project.Spec.Scopes["it"].Services["cache"].Cost != nil {
		t.Fatal("the stored project must keep the service as written (no default filled in)")
	}
	tight := e.join("tight", 2, "3GiB") // fits the job container alone, not with its services
	roomy := e.join("roomy", 3, "4GiB") // fits 1 + 1 + 0.5 cpus, 1 + 1 + 0.5 GiB
	j, err := e.s.Submit(e.ctx, org, store.Submission{Request: api.SubmitRequest{Project: "svc", Scope: "it", Commit: e.commit()}, Actor: "alice"})
	e.must(err)
	if c := j.Job.Spec.Services["cache"].Cost; c == nil || c.CPUs != 0.5 || c.Memory != "512MiB" {
		t.Fatalf("frozen service cost: %+v", j.Job.Spec.Services)
	}
	if cpus, mem := j.Job.Spec.Total(); cpus != 2.5 || mem != 5<<29 {
		t.Fatalf("total %v cpus %d bytes", cpus, mem)
	}
	if l := e.claim(tight); l != nil {
		t.Fatalf("a machine that only fits the job container took it: %+v", l)
	}
	if l := e.claim(roomy); l == nil || l.JobID != j.Job.ID {
		t.Fatalf("roomy machine: %+v", l)
	}
	ms, err := e.s.Machines(e.ctx, org)
	e.must(err)
	for _, m := range ms {
		if m.Name == roomy && (m.FreeCPUs != 0.5 || m.FreeMem != 3<<29) {
			t.Fatalf("free capacity must count the services: %+v", m)
		}
	}
	// if_idle applies the same test.
	e.setWaiting(tight)
	_, err = e.s.Submit(e.ctx, org, store.Submission{Request: api.SubmitRequest{Project: "svc", Scope: "it", Commit: e.commit(), IfIdle: true},
		Actor: "alice"})
	e.wantCode(err, api.CodeNoIdleMachine)
}

// A job's log is capped at log_max: the first write over it keeps what fits plus one marker,
// later machine bytes are dropped but still accepted (the machine's offsets keep moving and
// heartbeats keep the lease), and the server's own lines still land.
func testLogCap(t *testing.T, e *env) {
	e.project()
	e.settings(func(s *api.Settings) { s.LogMax = "64KiB" })
	m := e.join("m1", 8, "16GiB")
	j := e.submit("unit")
	l := e.claim(m)
	chunk := []byte(strings.Repeat("x", 1023) + "\n")
	var sent int64
	post := func(n int) {
		t.Helper()
		data := []byte(strings.Repeat(string(chunk), n))
		r, err := e.s.AppendLog(e.ctx, org, m, j.ID, l.LeaseID, sent, data, 0, "")
		e.must(err)
		sent += int64(len(data))
		if r.Accepted != sent {
			t.Fatalf("accepted %d, want every byte sent (%d)", r.Accepted, sent)
		}
	}
	post(40)
	post(40) // crosses 64KiB
	post(40) // past the cap
	e.clock.Advance(20 * time.Second)
	_, err := e.s.AppendLog(e.ctx, org, m, j.ID, l.LeaseID, sent, nil, 0, "") // heartbeat
	e.must(err)
	e.clock.Advance(20 * time.Second)
	if r, _ := e.s.Reap(e.ctx, org); r.Expired != 0 {
		t.Fatal("heartbeats past the cap must still extend the lease")
	}
	e.must(e.s.Report(e.ctx, org, m, j.ID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	log := e.log(j.ID)
	if c := strings.Count(log, "[pitlane] log truncated at 65536 bytes"); c != 1 {
		t.Fatalf("%d truncation markers", c)
	}
	if !strings.HasSuffix(log, "[pitlane] passed (exit 0)\n") {
		t.Fatalf("the final server line is missing: ...%q", log[len(log)-200:])
	}
	if len(log) > 64<<10+512 {
		t.Fatalf("log is %d bytes, cap 64KiB", len(log))
	}
}

// After reserve_after, a big job that fits nowhere stops one machine (the closest to fitting it)
// from backfilling smaller jobs, until it can take the big one.
func testReservation(t *testing.T, e *env) {
	e.project()
	m1 := e.join("m1", 8, "32GiB")
	m2 := e.join("m2", 2, "4GiB") // can never fit the big job
	touch := func() {
		e.must(e.s.TouchMachine(e.ctx, org, m1, store.Touch{Budget: api.BudgetUpdate{CPUs: 8, Memory: "32GiB"}, Version: "test"}))
		e.must(e.s.TouchMachine(e.ctx, org, m2, store.Touch{Budget: api.BudgetUpdate{CPUs: 2, Memory: "4GiB"}, Version: "test"}))
	}
	finish := func(l *api.Lease) {
		t.Helper()
		e.must(e.s.Report(e.ctx, org, m1, l.JobID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	}
	var running []*api.Lease
	for i := 0; i < 3; i++ { // m1: 6 of 8 cpus busy
		e.submit("unit")
		running = append(running, e.claim(m1))
	}
	big := e.submit("full") // 4 cpus
	e.submit("unit")
	e.submit("unit")
	e.clock.Advance(5 * time.Minute)
	touch()
	l := e.claim(m1)
	if l == nil || l.JobID == big.ID {
		t.Fatalf("before reserve_after m1 backfills a unit job: %+v", l)
	}
	finish(l)                        // m1: 6 of 8 busy again
	e.clock.Advance(6 * time.Minute) // big has waited 11 minutes
	touch()
	if l := e.claim(m1); l != nil {
		t.Fatalf("m1 holds the reservation for the big job but backfilled %+v", l)
	}
	if l := e.claim(m2); l == nil || l.JobID == big.ID {
		t.Fatalf("m2 keeps backfilling: %+v", l)
	}
	finish(running[0]) // m1: 4 of 8 busy: the big job fits
	if l := e.claim(m1); l == nil || l.JobID != big.ID {
		t.Fatalf("m1 takes the big job once it fits: %+v", l)
	}
}

// A lease poll whose token is no longer its machine's (removed, then joined anew under the same
// name, even within the same millisecond) gets nothing, so no job goes to an agent that is gone.
func testClaimAfterRejoin(t *testing.T, e *env) {
	e.project()
	e.submit("unit", handoff)
	first := "tok-code-m0" + fmt.Sprint(e.commits) // what join names the token it makes
	m := e.join("m0", 8, "16GiB")
	e.must(e.s.RemoveMachine(e.ctx, org, m, "admin"))
	second := "tok-code-m0" + fmt.Sprint(e.commits)
	e.join("m0", 8, "16GiB")
	if _, err := e.s.Claim(e.ctx, org, m, first); !api.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("a poll with the removed machine's token: %v", err)
	}
	c, err := e.s.Claim(e.ctx, org, m, second)
	if err != nil || c.Lease == nil {
		t.Fatalf("a poll of the new machine: %+v %v", c, err)
	}
}
