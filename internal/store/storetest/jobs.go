package storetest

import (
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

func testSubmitAndDedupe(t *testing.T, e *env) {
	_, err := e.submitErr("unit")
	e.wantCode(err, api.CodeUnknownProject)
	e.project()

	c := e.commit()
	first, err := e.submitErr("unit", onCommit(c), label("requester", "alice"))
	e.must(err)
	j := first.Job
	if first.Joined || j.State != api.StateQueued || j.ProjectVer != 1 || j.Spec.Command != "make unit" ||
		j.DedupeKey != "demo/unit/"+c || j.SubmittedBy != "alice" || j.Labels["requester"] != "alice" {
		t.Fatalf("submit: %+v", first)
	}
	if !strings.Contains(e.log(j.ID), "[pitlane] queued demo/unit at "+c[:12]) {
		t.Fatalf("queued marker: %q", e.log(j.ID))
	}
	again, err := e.submitErr("unit", onCommit(c), by("bob"))
	e.must(err)
	if !again.Joined || again.Job.ID != j.ID {
		t.Fatalf("same key must join: %+v", again)
	}
	if h := e.submit("unit", onCommit(c), handoff); h.ID == j.ID || h.DedupeKey != "" || !h.Handoff {
		t.Fatalf("handoff must not join: %+v", h)
	}
	if n := e.submit("unit", onCommit(c), dedupeKey("")); n.ID == j.ID {
		t.Fatal("empty dedupe key must not join")
	}
	if n := e.submit("unit"); n.ID == j.ID {
		t.Fatal("another commit is another job")
	}

	a := e.submit("run", onCommit(c), command("go test ./a"))
	b := e.submit("run", onCommit(c), command("go test ./b"))
	a2, err := e.submitErr("run", onCommit(c), command("go test ./a"))
	e.must(err)
	if a.ID == b.ID || !a2.Joined || a2.Job.ID != a.ID || a.Spec.Command != "go test ./a" {
		t.Fatalf("custom commands: %s %s %+v", a.ID, b.ID, a2)
	}

	// The submit env is part of the default key; labels are not.
	x1 := e.submit("unit", onCommit(c), withEnv("MODE", "x"))
	if x1.ID == j.ID || x1.DedupeKey == j.DedupeKey {
		t.Fatalf("different env must not join: %+v", x1)
	}
	x2, err := e.submitErr("unit", onCommit(c), withEnv("MODE", "x"), label("requester", "carol"))
	e.must(err)
	if !x2.Joined || x2.Job.ID != x1.ID {
		t.Fatalf("same env with other labels must join: %+v", x2)
	}
	if y := e.submit("unit", onCommit(c), withEnv("MODE", "y")); y.ID == x1.ID {
		t.Fatal("another env value is another job")
	}

	_, err = e.s.Cancel(e.ctx, org, j.ID, "", "alice", true)
	e.must(err)
	if n := e.submit("unit", onCommit(c)); n.ID == j.ID {
		t.Fatal("a finished job is never joined")
	}

	_, err = e.submitErr("unit", command("echo hi"))
	e.wantCode(err, api.CodeCommandRefused)
	_, err = e.submitErr("nope")
	e.wantCode(err, api.CodeUnknownScope)
	_, err = e.submitErr("unit", onCommit("abc"))
	e.wantCode(err, api.CodeBadRequest)

	// Jobs are frozen: a new project version does not change a queued job.
	frozen := e.submit("unit")
	spec := demoSpec()
	spec.Image = "registry.example.com/demo:9"
	_, err = e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	e.must(err)
	if got := e.job(frozen.ID); got.Spec.Image != "registry.example.com/demo:1" || got.ProjectVer != 1 {
		t.Fatalf("frozen spec changed: %+v", got)
	}

	jobs, err := e.s.Jobs(e.ctx, org, api.JobFilter{Labels: map[string]string{"requester": "alice"}})
	e.must(err)
	if len(jobs) != 1 || jobs[0].ID != j.ID {
		t.Fatalf("label filter: %+v", jobs)
	}
	jobs, _ = e.s.Jobs(e.ctx, org, api.JobFilter{States: []string{api.StateQueued}, Limit: 2})
	if len(jobs) != 2 || jobs[0].Seq < jobs[1].Seq {
		t.Fatalf("state filter, newest first, limit: %+v", jobs)
	}
	next, err := e.s.Jobs(e.ctx, org, api.JobFilter{States: []string{api.StateQueued}, Limit: 2, Before: jobs[1].Seq})
	e.must(err)
	if len(next) == 0 || next[0].Seq >= jobs[1].Seq {
		t.Fatalf("the page before %d: %+v", jobs[1].Seq, next)
	}
	_, err = e.s.Job(e.ctx, org, "nope")
	e.wantCode(err, api.CodeNotFound)
}

func testRequestID(t *testing.T, e *env) {
	e.project()
	a, err := e.submitErr("unit", handoff, requestID("r1"))
	e.must(err)
	b, err := e.submitErr("unit", handoff, requestID("r1"))
	e.must(err)
	if a.Job.ID != b.Job.ID {
		t.Fatalf("retry with request_id must return the first job: %s vs %s", a.Job.ID, b.Job.ID)
	}
	c, err := e.submitErr("unit", handoff, requestID("r1"), by("bob"))
	e.must(err)
	if c.Job.ID == a.Job.ID {
		t.Fatal("request ids are per token")
	}
	jobs, _ := e.s.Jobs(e.ctx, org, api.JobFilter{})
	if len(jobs) != 2 {
		t.Fatalf("jobs: %d", len(jobs))
	}
}

func testCancel(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 16, "64GiB")

	q := e.submit("unit", label("branch", "x"))
	_, err := e.s.Cancel(e.ctx, org, q.ID, "", "bob", true)
	e.wantCode(err, api.CodeForbidden)
	// The submitter's own job, whatever the case of the name (an email from a proxy login).
	res, err := e.s.Cancel(e.ctx, org, q.ID, "", "Alice", true)
	e.must(err)
	if len(res.Cancelled) != 1 || len(res.Stopping) != 0 {
		t.Fatalf("queued cancel: %+v", res)
	}
	if j := e.job(q.ID); j.State != api.StateCancelled || j.FinishedAt == nil || j.Reason != "cancelled by Alice" {
		t.Fatalf("queued job: %+v", j)
	}

	r := e.submit("unit")
	l := e.claim(m)
	res, err = e.s.Cancel(e.ctx, org, r.ID, "stop it", "ops", false)
	e.must(err)
	if len(res.Stopping) != 1 || len(res.Cancelled) != 0 {
		t.Fatalf("running cancel: %+v", res)
	}
	if j := e.job(r.ID); j.State != api.StateRunning || !j.CancelReq {
		t.Fatalf("running job: %+v", j)
	}
	reply, err := e.s.AppendLog(e.ctx, org, m, r.ID, l.LeaseID, 0, nil, 0, "")
	e.must(err)
	if !reply.Cancel {
		t.Fatal("heartbeat must carry the cancel flag")
	}
	e.must(e.s.Report(e.ctx, org, m, r.ID, l.LeaseID, api.Report{State: api.StateCancelled}))
	if j := e.job(r.ID); j.State != api.StateCancelled {
		t.Fatalf("reported cancel: %+v", j)
	}
	if res, _ := e.s.Cancel(e.ctx, org, r.ID, "", "ops", false); len(res.Cancelled)+len(res.Stopping) != 0 {
		t.Fatalf("cancel of a final job is a no-op: %+v", res)
	}

	// Cancel requested, then the machine vanishes: the reaper finishes it as cancelled.
	v := e.submit("unit")
	e.claim(m)
	_, err = e.s.Cancel(e.ctx, org, v.ID, "", "alice", true)
	e.must(err)
	e.clock.Advance(31e9)
	_, err = e.s.Reap(e.ctx, org)
	e.must(err)
	if j := e.job(v.ID); j.State != api.StateCancelled {
		t.Fatalf("reaped cancel: %+v", j)
	}

	x1 := e.submit("unit", label("branch", "y"))
	x2 := e.submit("full", label("branch", "y"))
	other := e.submit("unit", label("branch", "z"))
	e.claim(m) // takes x1 (FIFO)
	res, err = e.s.CancelMatching(e.ctx, org, api.JobFilter{Labels: map[string]string{"branch": "y"}}, "", "ops")
	e.must(err)
	if len(res.Cancelled) != 1 || res.Cancelled[0] != x2.ID || len(res.Stopping) != 1 || res.Stopping[0] != x1.ID {
		t.Fatalf("cancel matching: %+v", res)
	}
	if e.job(other.ID).State != api.StateQueued {
		t.Fatal("other branch untouched")
	}
}

func testWithdraw(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 16, "64GiB")
	plain := e.submit("unit")
	_, err := e.s.Withdraw(e.ctx, org, plain.ID, "alice")
	e.wantCode(err, api.CodeNotWithdrawable)

	h := e.submit("unit", handoff)
	e.claim(m) // takes plain
	j, err := e.s.Withdraw(e.ctx, org, h.ID, "alice")
	e.must(err)
	if j.State != api.StateWithdrawn || j.FinishedAt == nil {
		t.Fatalf("withdrawn: %+v", j)
	}
	h2 := e.submit("unit", handoff)
	e.claim(m)
	_, err = e.s.Withdraw(e.ctx, org, h2.ID, "alice")
	e.wantCode(err, api.CodeNotQueued)
}

func testPrioritize(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 2, "4GiB")
	a := e.submit("unit")
	e.submit("unit", prio(3))
	j, err := e.s.Prioritize(e.ctx, org, a.ID, "ops")
	e.must(err)
	if j.Priority != 4 {
		t.Fatalf("priority: %d", j.Priority)
	}
	if l := e.claim(m); l.JobID != a.ID {
		t.Fatalf("prioritized job first, got %s", l.JobID)
	}
	_, err = e.s.Prioritize(e.ctx, org, a.ID, "ops")
	e.wantCode(err, api.CodeNotQueued)
	if evs := e.events(api.EvJobPrioritized); len(evs) != 1 || evs[0].Actor != "ops" {
		t.Fatalf("events: %+v", evs)
	}
}

func testIfIdle(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 2, "4GiB")
	_, err := e.submitErr("unit", handoff, ifIdle)
	e.wantCode(err, api.CodeNoIdleMachine) // no machine waiting
	e.setWaiting(m)
	_, err = e.submitErr("full", handoff, ifIdle)
	e.wantCode(err, api.CodeNoIdleMachine) // too big for m1
	j, err := e.submitErr("unit", handoff, ifIdle)
	e.must(err)
	if j.Job.State != api.StateQueued {
		t.Fatalf("if_idle accepted: %+v", j)
	}
	_, err = e.s.SetMachineState(e.ctx, org, m, "paused", "ops")
	e.must(err)
	_, err = e.submitErr("unit", handoff, ifIdle)
	e.wantCode(err, api.CodeNoIdleMachine)
}

// Purge removes finished jobs older than the cutoff (rows, logs, outputs, request ids) and
// nothing else; Commits lists the commits of the jobs still stored.
func testPurge(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 8, "16GiB")
	old := e.submit("unit", requestID("r-old"))
	l := e.claim(m)
	e.must(e.s.Report(e.ctx, org, m, old.ID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int),
		Outputs: map[string][]byte{"a.txt": []byte("a")}}))
	queuedLongAgo := e.submit("unit")
	e.clock.Advance(40 * 24 * time.Hour)
	recent := e.submit("full")
	_, err := e.s.Cancel(e.ctx, org, recent.ID, "", "alice", true)
	e.must(err)

	n, err := e.s.Purge(e.ctx, org, e.clock.Now().Add(-30*24*time.Hour))
	e.must(err)
	if n != 1 {
		t.Fatalf("purged %d, want only the old finished job", n)
	}
	if _, err := e.s.Job(e.ctx, org, old.ID); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("old job still there: %v", err)
	}
	if _, _, _, err := e.s.ReadLog(e.ctx, org, old.ID, 0, 100); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("old log still readable: %v", err)
	}
	if _, err := e.s.Outputs(e.ctx, org, old.ID); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("old outputs still there: %v", err)
	}
	if e.job(queuedLongAgo.ID).State != api.StateQueued || e.job(recent.ID).State != api.StateCancelled {
		t.Fatal("an active or recent job was purged")
	}
	// The request id of the purged job no longer resolves to it.
	again, err := e.submitErr("unit", requestID("r-old"))
	e.must(err)
	if again.Job.ID == old.ID {
		t.Fatal("request id still points at a purged job")
	}
	cs, err := e.s.Commits(e.ctx, org)
	e.must(err)
	if cs["demo"][old.Commit] || !cs["demo"][queuedLongAgo.Commit] || !cs["demo"][recent.Commit] {
		t.Fatalf("commits %v", cs)
	}
}
