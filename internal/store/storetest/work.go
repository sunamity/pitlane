package storetest

import (
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

const workRepo = "example-org/app"

// testWork: a sync's pull requests are stored per project and repo; storing them again unchanged
// is no change; a change emits work.updated without waking lease polls; Work joins the stored
// pull requests with the project's jobs on their head commits; PurgeWork ages rows out.
func testWork(t *testing.T, e *env) {
	spec := demoSpec()
	spec.VCS = &api.VCSSpec{Provider: api.VCSGitHub, Repo: workRepo, Release: &api.ReleaseSpec{Convention: api.ReleaseConventional}}
	_, err := e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	e.must(err)
	p, err := e.s.Project(e.ctx, org, "demo")
	e.must(err)
	if p.Spec.VCS == nil || p.Spec.VCS.Repo != workRepo {
		t.Fatalf("vcs not stored: %+v", p.Spec.VCS)
	}
	m := e.join("m1", 8, "16GiB")

	running := e.submit("unit", onBranch("feature/a", "github.com/"+workRepo))
	if l := e.claim(m); l.JobID != running.ID {
		t.Fatalf("claimed %s", l.JobID)
	}
	failed := e.submit("unit", onBranch("feature/b", "github.com/"+workRepo))
	l := e.claim(m)
	e.must(e.s.Report(e.ctx, org, m, failed.ID, l.LeaseID, api.Report{State: api.StateFailed, ExitCode: new(int)}))
	agentJob := e.submit("unit", onBranch("agent/c", ""), labels("agent", "coder", "session", "s9"))
	other := e.submit("unit", onBranch("feature/d", "github.com/someone-else/app"))

	merged := e.clock.Now().Add(-time.Hour)
	prs := []api.PullRequest{
		{Number: 1, Title: "feat: a", HeadRef: "feature/a", HeadSHA: running.Commit, BaseRef: "main", State: api.PROpen, Checks: api.Checks{State: api.ChecksPassing}},
		{Number: 2, Title: "fix: b", HeadRef: "feature/b", HeadSHA: failed.Commit, BaseRef: "main", State: api.PROpen, Checks: api.Checks{State: api.ChecksPassing}},
		{Number: 3, Title: "feat: d", HeadRef: "feature/d", HeadSHA: other.Commit, BaseRef: "main", State: api.PROpen, Checks: api.Checks{State: api.ChecksNone}},
		{Number: 4, Title: "feat: merged", HeadRef: "feature/e", HeadSHA: e.commit(), BaseRef: "main", State: api.PRMerged, MergedAt: &merged, ClosedAt: &merged, MergeSHA: e.commit()},
	}
	before := e.events()
	sched := e.s.SchedChanges()
	changes := e.s.Changes()
	e.must(e.s.PutWork(e.ctx, org, "demo", workRepo, store.WorkUpdate{PRs: prs, Release: &api.ReleaseState{LatestTag: "v1.0.0", Current: "1.0.0"}}))
	evs := e.events(api.EvWorkUpdated)
	if len(e.events()) != len(before)+1 || len(evs) != 1 || evs[0].Project != "demo" {
		t.Fatalf("work.updated: %+v", evs)
	}
	select {
	case <-sched:
		t.Fatal("work.updated woke lease polls")
	default:
	}
	select {
	case <-changes:
	default:
		t.Fatal("work.updated did not wake event streams")
	}
	e.must(e.s.PutWork(e.ctx, org, "demo", workRepo, store.WorkUpdate{PRs: prs[:2], Release: &api.ReleaseState{LatestTag: "v1.0.0", Current: "1.0.0"}}))
	if n := len(e.events(api.EvWorkUpdated)); n != 1 {
		t.Fatalf("an unchanged sync emitted an event (%d)", n)
	}
	got, err := e.s.PullRequests(e.ctx, org, "demo", workRepo)
	e.must(err)
	if len(got) != 4 || got[0].Number != 4 || got[3].Title != "feat: a" {
		t.Fatalf("pull requests: %+v", got)
	}
	if other, _ := e.s.PullRequests(e.ctx, org, "demo", "example-org/other"); len(other) != 0 {
		t.Fatal("pull requests of another repo")
	}
	rs, err := e.s.ReleaseState(e.ctx, org, "demo", workRepo)
	if err != nil || rs.LatestTag != "v1.0.0" {
		t.Fatalf("release state: %+v %v", rs, err)
	}
	// A changed pull request is one change, one event.
	prs[0].Title = "feat: a, renamed"
	e.must(e.s.PutWork(e.ctx, org, "demo", workRepo, store.WorkUpdate{PRs: prs[:2]}))
	if evs := e.events(api.EvWorkUpdated); len(evs) != 2 || evs[1].Data["prs"] != float64(1) {
		t.Fatalf("a changed pull request: %+v", evs)
	}

	stages, err := e.s.Work(e.ctx, org, p)
	e.must(err)
	find := func(key string) api.WorkItem {
		t.Helper()
		for _, s := range stages {
			for _, it := range s.Items {
				if it.Key == key {
					return it
				}
			}
		}
		t.Fatalf("no work item %s in %+v", key, stages)
		return api.WorkItem{}
	}
	if it := find("pr:1"); it.Stage != api.StageTesting || len(it.Jobs) != 1 || it.Jobs[0].ID != running.ID || it.Jobs[0].Machine != m {
		t.Errorf("pr:1 %+v", it)
	}
	if it := find("pr:2"); it.Stage != api.StageFailed || it.Reason != "unit failed" {
		t.Errorf("pr:2 %+v", it)
	}
	if it := find("pr:3"); it.Stage != api.StageBuilding || len(it.Jobs) != 0 {
		t.Errorf("pr:3 takes a job from another repository: %+v", it)
	}
	if it := find("pr:4"); it.Stage != api.StageMerged {
		t.Errorf("pr:4 %+v", it)
	}
	if it := find("branch:agent/c"); it.Stage != api.StageTesting || it.Agent == nil || it.Agent.Session != "s9" || it.Jobs[0].ID != agentJob.ID || it.Jobs[0].WaitReason == "" {
		t.Errorf("agent branch: %+v", it)
	}

	// An open pull request untouched for longer than the window still shows the jobs on its
	// head commit.
	oldJob := e.submit("unit", onBranch("feature/slow", "github.com/"+workRepo))
	_, err = e.s.Cancel(e.ctx, org, oldJob.ID, "", "admin", false)
	e.must(err)
	e.clock.Advance(store.WorkWindow + 24*time.Hour)
	e.must(e.s.PutWork(e.ctx, org, "demo", workRepo, store.WorkUpdate{PRs: []api.PullRequest{
		{Number: 9, Title: "feat: slow", HeadRef: "feature/slow", HeadSHA: oldJob.Commit, BaseRef: "main", State: api.PROpen, Checks: api.Checks{State: api.ChecksNone}},
	}}))
	stages, err = e.s.Work(e.ctx, org, p)
	e.must(err)
	if it := find("pr:9"); len(it.Jobs) != 1 || it.Jobs[0].ID != oldJob.ID {
		t.Errorf("an old pull request's jobs: %+v", it)
	}
	e.clock.Advance(-(store.WorkWindow + 24*time.Hour))

	// A merged PR leaves after the window; rows no sync wrote for long go too.
	n, err := e.s.PurgeWork(e.ctx, org, merged.Add(time.Minute), e.clock.Now().Add(-time.Hour))
	e.must(err)
	if n != 1 {
		t.Fatalf("purged %d", n)
	}
	e.clock.Advance(2 * time.Hour)
	if n, err := e.s.PurgeWork(e.ctx, org, time.Time{}, e.clock.Now().Add(-time.Hour)); err != nil || n != 3 {
		t.Fatalf("purged stale: %d %v", n, err)
	}
	if rs, _ := e.s.ReleaseState(e.ctx, org, "demo", workRepo); rs.LatestTag != "" {
		t.Fatal("stale release state kept")
	}
}
