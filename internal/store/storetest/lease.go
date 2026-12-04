package storetest

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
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
					l, err := e.s.Claim(e.ctx, org, m)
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
	_, err = e.s.Claim(e.ctx, org, "ghost")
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

	r, err := e.s.AppendLog(e.ctx, org, m1, j.ID, l.LeaseID, 0, []byte("hello "))
	e.must(err)
	if r.Accepted != 6 || r.Cancel {
		t.Fatalf("append: %+v", r)
	}
	r, err = e.s.AppendLog(e.ctx, org, m1, j.ID, l.LeaseID, 0, []byte("hello world\n"))
	e.must(err)
	if r.Accepted != 12 {
		t.Fatalf("resend keeps only the new suffix: %+v", r)
	}
	r, err = e.s.AppendLog(e.ctx, org, m1, j.ID, l.LeaseID, 20, []byte("gap"))
	e.wantCode(err, api.CodeConflict)
	if r.Accepted != 12 {
		t.Fatalf("conflict reply carries accepted: %+v", r)
	}
	_, err = e.s.AppendLog(e.ctx, org, m1, j.ID, "l-wrong", 12, []byte("x"))
	e.wantCode(err, api.CodeStaleLease)
	_, err = e.s.AppendLog(e.ctx, org, m2, j.ID, l.LeaseID, 12, []byte("x"))
	e.wantCode(err, api.CodeStaleLease)
	_, err = e.s.LeasedJob(e.ctx, org, m1, j.ID, l.LeaseID)
	e.must(err)

	log := e.log(j.ID)
	if !strings.Contains(log, "[pitlane] attempt 1 on m1\nhello world\n") || strings.Count(log, "hello") != 1 {
		t.Fatalf("log: %q", log)
	}

	// The lease expires; m2 takes the job. m1's lease is now stale everywhere.
	e.clock.Advance(31 * time.Second)
	n, err := e.s.Reap(e.ctx, org)
	e.must(err)
	if n != 1 {
		t.Fatalf("reaped %d", n)
	}
	l2 := e.claim(m2)
	if l2 == nil || l2.Attempt != 2 || l2.LeaseID == l.LeaseID {
		t.Fatalf("second lease: %+v", l2)
	}
	_, err = e.s.AppendLog(e.ctx, org, m1, j.ID, l.LeaseID, 12, []byte("late"))
	e.wantCode(err, api.CodeStaleLease)
	e.wantCode(e.s.Report(e.ctx, org, m1, j.ID, l.LeaseID, api.Report{State: api.StatePassed}), api.CodeStaleLease)
	_, err = e.s.LeasedJob(e.ctx, org, m1, j.ID, l.LeaseID)
	e.wantCode(err, api.CodeStaleLease)

	// The new attempt's offsets start at zero.
	r, err = e.s.AppendLog(e.ctx, org, m2, j.ID, l2.LeaseID, 0, []byte("again\n"))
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
	_, err := e.s.AppendLog(e.ctx, org, m, j.ID, l.LeaseID, 0, nil)
	e.must(err)
	e.clock.Advance(20 * time.Second)
	if n, _ := e.s.Reap(e.ctx, org); n != 0 {
		t.Fatal("heartbeat should have extended the lease")
	}
	e.clock.Advance(11 * time.Second)
	if n, _ := e.s.Reap(e.ctx, org); n != 1 {
		t.Fatal("lease should expire 30s after the last heartbeat")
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
