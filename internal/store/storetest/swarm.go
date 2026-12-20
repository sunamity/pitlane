package storetest

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func supersedeKey(k string) sub { return func(s *store.Submission) { s.Request.SupersedeKey = k } }

func (e *env) submitRes(scope string, opts ...sub) api.SubmitResult {
	e.t.Helper()
	res, err := e.submitErr(scope, opts...)
	e.must(err)
	return res
}

func (e *env) wantCancelled(id, reason string) {
	e.t.Helper()
	j := e.job(id)
	if j.State != api.StateCancelled || !strings.Contains(j.Reason, reason) {
		e.t.Fatalf("want %s cancelled (%q): %+v", id, reason, j)
	}
}

func (e *env) wantState(id, state string) {
	e.t.Helper()
	if j := e.job(id); j.State != state {
		e.t.Fatalf("want %s %s: %+v", id, state, j)
	}
}

// testSupersede: a submission cancels the submitter's older queued jobs with the same supersede
// key, project, scope, command and extra env, whatever their commits; running jobs finish.
func testSupersede(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 2, "4GiB")
	k := supersedeKey("branch=fix session=s1")

	first := e.submitRes("unit", k)
	second := e.submitRes("unit", k)
	if !slices.Equal(second.Superseded, []string{first.Job.ID}) {
		t.Fatalf("superseded: %v", second.Superseded)
	}
	e.wantCancelled(first.Job.ID, "superseded by "+second.Job.ID)

	// Another scope, another key, another submitter, other extra env: left alone.
	lint := e.submit("full", k)
	other := e.submit("unit", supersedeKey("branch=fix session=s2"))
	bob := e.submit("unit", k, by("bob"))
	env := e.submit("unit", k, withEnv("MODE", "x"))
	none := e.submit("unit")
	third := e.submitRes("unit", k)
	if !slices.Equal(third.Superseded, []string{second.Job.ID}) {
		t.Fatalf("superseded: %v", third.Superseded)
	}
	for _, id := range []string{lint.ID, other.ID, bob.ID, env.ID, none.ID} {
		e.wantState(id, api.StateQueued)
	}

	// A custom command is part of what is superseded: two targeted runs side by side stay.
	a := e.submit("run", k, command("go test ./a"))
	b := e.submit("run", k, command("go test ./b"))
	e.wantState(a.ID, api.StateQueued)
	e.wantState(b.ID, api.StateQueued)

	// A running job finishes; the queued one behind it is replaced.
	e.must(cancelAllBut(e, third.Job.ID))
	l := e.claim(m)
	if l == nil || l.JobID != third.Job.ID {
		t.Fatalf("lease: %+v", l)
	}
	fourth := e.submitRes("unit", k)
	if len(fourth.Superseded) != 0 {
		t.Fatalf("superseded a running job: %v", fourth.Superseded)
	}
	e.wantState(third.Job.ID, api.StateRunning)
	fifth := e.submitRes("unit", k)
	if !slices.Equal(fifth.Superseded, []string{fourth.Job.ID}) {
		t.Fatalf("superseded: %v", fifth.Superseded)
	}

	// A hand-off is never superseded and supersedes nothing.
	h := e.submitRes("unit", k, handoff)
	if len(h.Superseded) != 0 {
		t.Fatalf("hand-off superseded: %v", h.Superseded)
	}
	e.submit("unit", k)
	e.wantState(h.Job.ID, api.StateQueued)

	found := false
	for _, ev := range e.events(api.EvJobFinished) {
		if ev.JobID == first.Job.ID {
			found = ev.Data["state"] == api.StateCancelled && strings.HasPrefix(ev.Data["reason"].(string), "superseded by")
		}
	}
	if !found {
		t.Fatalf("no job.finished for the superseded job")
	}
}

func cancelAllBut(e *env, keep string) error {
	jobs, err := e.s.Jobs(e.ctx, org, api.JobFilter{States: []string{api.StateQueued}, Limit: 1000})
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.ID != keep {
			if _, err := e.s.Cancel(e.ctx, org, j.ID, "", "admin", false); err != nil {
				return err
			}
		}
	}
	return nil
}

// testSupersedeShards: a sharded submission replaces the queued shards of an older one.
func testSupersedeShards(t *testing.T, e *env) {
	e.shardedProject()
	k := supersedeKey("branch=fix")
	old := e.submitGroup("split", k, shards(2))
	res := e.submitRes("split", k, shards(2))
	if res.Group == nil || len(res.Superseded) != 2 {
		t.Fatalf("result: %+v", res)
	}
	if g := e.group(old.ID); g.State != api.StateCancelled {
		t.Fatalf("old group: %+v", g)
	}
	if g := e.group(res.Group.ID); g.State != api.StateQueued {
		t.Fatalf("new group: %+v", g)
	}
}

// testSupersedeShared: a job another submitter or session joined is not superseded by its first
// submitter: the other one waits for it. A repeat from the same session does not share it.
func testSupersedeShared(t *testing.T, e *env) {
	e.project()
	k := supersedeKey("branch=fix session=s1")
	s1, s2 := label("session", "s1"), label("session", "s2")
	c1 := e.commit()
	first := e.submit("unit", k, s1, onCommit(c1))
	if r := e.submitRes("unit", s2, onCommit(c1)); !r.Joined || r.Job.ID != first.ID {
		t.Fatalf("join: %+v", r)
	}
	if r := e.submitRes("unit", k, s1); len(r.Superseded) != 0 {
		t.Fatalf("superseded a job another session joined: %v", r.Superseded)
	}
	e.wantState(first.ID, api.StateQueued)

	c2 := e.commit()
	own := e.submit("unit", k, s1, onCommit(c2))
	if r := e.submitRes("unit", k, s1, onCommit(c2)); !r.Joined {
		t.Fatalf("repeat: %+v", r)
	}
	if r := e.submitRes("unit", k, s1); !slices.Contains(r.Superseded, own.ID) {
		t.Fatalf("a repeat from the same session does not protect the job: %v", r.Superseded)
	}
}

// testFlaky: the same inputs both passing and failing mark every such run flaky.
func testFlaky(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 8, "32GiB")
	e.submit("unit", tree("t1"))
	passed := e.finishJob(m, api.StatePassed, 0, "", nil)
	if passed.Flaky {
		t.Fatalf("one run is not flaky: %+v", passed)
	}
	e.submit("unit", tree("t1"), noCache)
	failed := e.finishJob(m, api.StateFailed, 1, "", nil)
	if !failed.Flaky || !e.job(passed.ID).Flaky {
		t.Fatalf("pass then fail: %+v / %+v", failed, e.job(passed.ID))
	}
	if !strings.Contains(e.log(failed.ID), "flaky: job "+passed.ID+" passed") {
		t.Fatalf("log: %q", e.log(failed.ID))
	}
	// A hit of a flaky pass says so.
	if hit := e.submit("unit", tree("t1")); hit.CachedFrom != passed.ID || !hit.Flaky {
		t.Fatalf("hit: %+v", hit)
	}

	// Other inputs are not affected.
	e.submit("unit", tree("t2"))
	ok := e.finishJob(m, api.StatePassed, 0, "", nil)
	if ok.Flaky {
		t.Fatalf("other tree flaky: %+v", ok)
	}
	e.wantHit(e.submit("unit", tree("t2")), ok.ID)
}

// testFairShareSessions: a swarm on one token. One session floods the queue first; the other
// sessions' jobs are interleaved ahead of its backlog, not served after it.
func testFairShareSessions(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 2, "4GiB")
	e.settings(func(s *api.Settings) { s.FairHalflife = "1h" })
	session := func(s string) sub { return label("session", s) }
	var flood []string
	for range 10 {
		flood = append(flood, e.submit("unit", by("agents"), session("busy")).ID)
	}
	e.clock.Advance(time.Second)
	others := map[string]bool{}
	for i := range 20 {
		others[e.submit("unit", by("agents"), session(fmt.Sprint("s", i))).ID] = true
	}
	var order []string
	for range 21 {
		l := e.claim(m)
		if l == nil {
			t.Fatal("nothing claimed")
		}
		order = append(order, l.JobID)
		e.clock.Advance(time.Minute)
		e.must(e.s.Report(e.ctx, org, m, l.JobID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: new(int)}))
	}
	if order[0] != flood[0] {
		t.Fatalf("first: %s", order[0])
	}
	for _, id := range order[1:] {
		if !others[id] {
			t.Fatalf("the busy session's backlog went before the other sessions: %v", order)
		}
	}
}
