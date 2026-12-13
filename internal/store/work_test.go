package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

var t0 = time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)

func sha(n int) string { return fmt.Sprintf("%040x", n) }

func job(id, scope, state string, commit int, opts ...func(*api.Job)) api.Job {
	j := api.Job{ID: id, Project: "app", Scope: scope, State: state, Commit: sha(commit), CreatedAt: t0, SubmittedBy: "ci", Labels: map[string]string{}}
	for _, o := range opts {
		o(&j)
	}
	return j
}

func onBranch(b string) func(*api.Job) { return func(j *api.Job) { j.Branch = b } }
func fromRepo(r string) func(*api.Job) { return func(j *api.Job) { j.Repo = r } }
func at(t time.Time) func(*api.Job)    { return func(j *api.Job) { j.CreatedAt = t } }

func pr(n int, head int, state string, opts ...func(*api.PullRequest)) api.PullRequest {
	p := api.PullRequest{Number: n, Title: fmt.Sprintf("feat: change %d", n), Author: "dev", HeadRef: fmt.Sprintf("feature/%d", n),
		HeadSHA: sha(head), BaseRef: "main", State: state, Checks: api.Checks{State: api.ChecksPassing, Passing: 1}, UpdatedAt: t0}
	for _, o := range opts {
		o(&p)
	}
	return p
}

func stageOf(t *testing.T, stages []api.WorkStage, key string) (string, api.WorkItem) {
	t.Helper()
	for _, s := range stages {
		for _, it := range s.Items {
			if it.Key == key {
				if it.Stage != s.Stage {
					t.Fatalf("%s listed under %s but says %s", key, s.Stage, it.Stage)
				}
				return s.Stage, it
			}
		}
	}
	return "", api.WorkItem{}
}

func TestBuildWorkStages(t *testing.T) {
	vcs := &api.VCSSpec{Provider: api.VCSGitHub, Repo: "example-org/app"}
	failing := func(p *api.PullRequest) {
		p.Checks = api.Checks{State: api.ChecksFailing, Failing: 2, Passing: 3, Failed: []string{"lint", "build"}}
	}
	pending := func(p *api.PullRequest) { p.Checks = api.Checks{State: api.ChecksPending, Pending: 1} }
	review := func(r string) func(*api.PullRequest) { return func(p *api.PullRequest) { p.Review = r } }
	merged := func(p *api.PullRequest) { m := t0; p.MergedAt, p.MergeSHA = &m, sha(900+p.Number) }
	released := func(tag string) func(*api.PullRequest) { return func(p *api.PullRequest) { p.ReleasedIn = tag } }
	prs := []api.PullRequest{
		pr(1, 1, api.PROpen),                                 // no job: building
		pr(2, 2, api.PROpen),                                 // a queued job: testing
		pr(3, 3, api.PROpen),                                 // unit passed, integration failed: failed
		pr(4, 4, api.PROpen),                                 // all passed, checks pass: ready
		pr(5, 5, api.PROpen, failing),                        // jobs passed but checks fail: failed
		pr(6, 6, api.PROpen, pending),                        // jobs passed, checks pending: testing
		pr(7, 7, api.PROpen, review(api.ReviewRequired)),     // green but awaiting review
		pr(8, 8, api.PROpen, review(api.ReviewApproved)),     // approved: ready
		pr(9, 9, api.PRDraft),                                // green draft
		pr(10, 10, api.PRMerged, merged),                     // merged
		pr(11, 11, api.PRMerged, merged, released("v1.2.0")), // released
		pr(12, 12, api.PRClosed),                             // closed unmerged: not listed
		pr(13, 13, api.PROpen),                               // failed then retried and passed: ready
		pr(14, 14, api.PROpen, review(api.ReviewChangesRequested)),
		pr(15, 15, api.PROpen),          // only a job from another repository: by its checks alone
		pr(16, 16, api.PROpen, pending), // no job, checks pending
		pr(17, 17, api.PROpen, failing), // no job, checks failing
		pr(18, 18, api.PROpen, func(p *api.PullRequest) { p.Checks = api.Checks{State: api.ChecksNone} }), // no job, no checks
		pr(19, 19, api.PROpen, review(api.ReviewRequired)),                                                // no job, green, awaiting review
		pr(20, 20, api.PRMerged, merged, func(p *api.PullRequest) { p.BaseRef = "release/1.x"; p.ReleasedIn = "v1.2.0" }),
	}
	later := t0.Add(time.Minute)
	jobs := []api.Job{ // newest first
		job("j13b", "unit", api.StatePassed, 13, at(later)),
		job("j13a", "unit", api.StateFailed, 13),
		job("j2", "unit", api.StateQueued, 2, func(j *api.Job) { j.WaitReason = "needs 4 CPU" }),
		job("j3b", "unit", api.StatePassed, 3, at(later)),
		job("j3a", "integration", api.StateFailed, 3),
		job("j3c", "unit", api.StateCancelled, 3, at(later.Add(time.Minute))), // a cancelled rerun does not hide the pass
		job("j4", "unit", api.StatePassed, 4, fromRepo("github.com/Example-Org/app.git")),
		job("j5", "unit", api.StatePassed, 5),
		job("j6", "unit", api.StatePassed, 6),
		job("j7", "unit", api.StatePassed, 7),
		job("j8", "unit", api.StatePassed, 8),
		job("j9", "unit", api.StatePassed, 9),
		job("j15", "unit", api.StatePassed, 15, fromRepo("github.com/someone-else/app")),
	}
	stages := BuildWork(vcs, prs, jobs, t0)
	if len(stages) != len(api.Stages) {
		t.Fatalf("stages: %d", len(stages))
	}
	for key, want := range map[string]string{
		"pr:1": api.StageReady, "pr:2": api.StageTesting, "pr:3": api.StageFailed, "pr:4": api.StageReady,
		"pr:5": api.StageFailed, "pr:6": api.StageTesting, "pr:7": api.StageBuilding, "pr:8": api.StageReady,
		"pr:9": api.StageBuilding, "pr:10": api.StageMerged, "pr:11": api.StageReleased, "pr:12": "",
		"pr:13": api.StageReady, "pr:14": api.StageBuilding, "pr:15": api.StageReady,
		"pr:16": api.StageTesting, "pr:17": api.StageFailed, "pr:18": api.StageBuilding, "pr:19": api.StageBuilding, "pr:20": api.StageMerged,
	} {
		if got, _ := stageOf(t, stages, key); got != want {
			t.Errorf("%s: stage %q, want %q", key, got, want)
		}
	}
	_, it := stageOf(t, stages, "pr:2")
	if it.Reason != "unit queued: needs 4 CPU" || len(it.Jobs) != 1 || it.Jobs[0].WaitReason != "needs 4 CPU" {
		t.Errorf("testing item: %+v", it)
	}
	_, it = stageOf(t, stages, "pr:3")
	if it.Reason != "integration failed" || len(it.Jobs) != 2 || it.Jobs[0].Scope != "integration" || it.Jobs[1].ID != "j3b" {
		t.Errorf("failed item: %q %+v", it.Reason, it.Jobs)
	}
	_, it = stageOf(t, stages, "pr:5")
	if it.Reason != "lint failing (+1)" {
		t.Errorf("checks reason: %q", it.Reason)
	}
	_, it = stageOf(t, stages, "pr:11")
	if it.ReleasedIn != "v1.2.0" || it.Reason != "v1.2.0" {
		t.Errorf("released: %+v", it)
	}
	_, it = stageOf(t, stages, "pr:7")
	if it.Reason != "awaiting review" {
		t.Errorf("review: %q", it.Reason)
	}
	for key, want := range map[string]string{
		"pr:1": "checks only", "pr:16": "checks only: checks pending", "pr:17": "checks only: lint failing (+1)",
		"pr:18": "no Pitlane job for " + sha(18)[:7], "pr:19": "awaiting review", "pr:20": "merged into release/1.x",
	} {
		if _, it := stageOf(t, stages, key); it.Reason != want {
			t.Errorf("%s: reason %q, want %q", key, it.Reason, want)
		}
	}
}

func TestBuildWorkBranches(t *testing.T) {
	vcs := &api.VCSSpec{Provider: api.VCSGitHub, Repo: "example-org/app", DefaultBranch: "trunk"}
	agent := func(j *api.Job) {
		j.Labels = map[string]string{api.LabelAgent: "coder", api.LabelSession: "s1", api.LabelSessionTitle: "Login form"}
	}
	jobs := []api.Job{ // newest first
		job("b1", "unit", api.StateRunning, 21, onBranch("agent/login"), at(t0.Add(2*time.Minute))),
		job("b0", "unit", api.StateFailed, 20, onBranch("agent/login"), agent), // an older commit of the branch
		job("c1", "unit", api.StatePassed, 30, onBranch("feature/1")),          // the branch of PR 1: not a branch item
		job("d1", "unit", api.StatePassed, 40, onBranch("trunk")),              // the default branch: not listed
		job("e1", "unit", api.StatePassed, 50, onBranch("fix/typo"), func(j *api.Job) { j.Title = "Fix the typo" }),
		job("f1", "unit", api.StateFailed, 60, onBranch("old"), at(t0.Add(-15*24*time.Hour)), func(j *api.Job) { f := t0.Add(-15 * 24 * time.Hour); j.FinishedAt = &f }),
		job("g1", "unit", api.StateCancelled, 70, onBranch("dropped")),
	}
	stages := BuildWork(vcs, []api.PullRequest{pr(1, 31, api.PROpen)}, jobs, t0)
	st, it := stageOf(t, stages, "branch:agent/login")
	if st != api.StageTesting || it.HeadSHA != sha(21) || len(it.Jobs) != 1 || it.Jobs[0].ID != "b1" || it.Agent == nil || it.Agent.SessionTitle != "Login form" ||
		it.Author != "ci" || it.Lead != "b1" {
		t.Errorf("agent branch: %s %+v", st, it)
	}
	if st, _ := stageOf(t, stages, "branch:feature/1"); st != "" {
		t.Error("a PR's branch is listed as a branch")
	}
	if st, _ := stageOf(t, stages, "branch:trunk"); st != "" {
		t.Error("the default branch is listed")
	}
	if st, it := stageOf(t, stages, "branch:fix/typo"); st != api.StageReady || it.Title != "Fix the typo" {
		t.Errorf("fix/typo: %s %+v", st, it)
	}
	if st, _ := stageOf(t, stages, "branch:old"); st != "" {
		t.Error("a branch whose jobs ended before the window is listed")
	}
	if st, it := stageOf(t, stages, "branch:dropped"); st != api.StageBuilding || it.Reason != "jobs cancelled" {
		t.Errorf("dropped: %s %+v", st, it)
	}
	// A merged pull request's branch is not listed again while its jobs are on the merged head;
	// a commit pushed after the merge lists it again. A closed one's likewise.
	merged := pr(30, 90, api.PRMerged, func(p *api.PullRequest) { p.HeadRef = "feat/done" })
	closed := pr(31, 91, api.PRClosed, func(p *api.PullRequest) { p.HeadRef = "feat/dropped" })
	twice := BuildWork(vcs, []api.PullRequest{merged, closed}, []api.Job{
		job("m1", "unit", api.StatePassed, 90, onBranch("feat/done")),
		job("c1", "unit", api.StatePassed, 91, onBranch("feat/dropped")),
	}, t0)
	if st, _ := stageOf(t, twice, "branch:feat/done"); st != "" {
		t.Error("a merged pull request's branch is listed twice")
	}
	if st, _ := stageOf(t, twice, "branch:feat/dropped"); st != "" {
		t.Error("a closed pull request's branch is listed")
	}
	again := BuildWork(vcs, []api.PullRequest{merged}, []api.Job{
		job("m2", "unit", api.StatePassed, 92, onBranch("feat/done")),
		job("m1", "unit", api.StatePassed, 90, onBranch("feat/done")),
	}, t0)
	if st, _ := stageOf(t, again, "branch:feat/done"); st != api.StageReady {
		t.Error("a merged branch with a new commit is not listed")
	}

	// A run on an earlier commit than the merged head, submitted before the merge, is not listed.
	mergedAt := t0.Add(time.Hour)
	squashed := pr(32, 95, api.PRMerged, func(p *api.PullRequest) { p.HeadRef = "feat/squashed"; p.MergedAt = &mergedAt })
	before := BuildWork(vcs, []api.PullRequest{squashed}, []api.Job{job("s1", "unit", api.StatePassed, 94, onBranch("feat/squashed"))}, t0)
	if st, _ := stageOf(t, before, "branch:feat/squashed"); st != "" {
		t.Error("a run submitted before the merge is listed")
	}
	after := BuildWork(vcs, []api.PullRequest{squashed}, []api.Job{
		job("s2", "unit", api.StatePassed, 96, onBranch("feat/squashed"), at(t0.Add(2*time.Hour))),
	}, t0.Add(2*time.Hour))
	if st, _ := stageOf(t, after, "branch:feat/squashed"); st != api.StageReady {
		t.Error("a run submitted after the merge is not listed")
	}

	// Without vcs, every branch with jobs is listed except main and master.
	plain := BuildWork(nil, nil, append(jobs, job("m1", "unit", api.StatePassed, 80, onBranch("main"))), t0)
	if st, _ := stageOf(t, plain, "branch:trunk"); st != api.StageReady {
		t.Error("without vcs, trunk is a branch like any other")
	}
	if st, _ := stageOf(t, plain, "branch:main"); st != "" {
		t.Error("without vcs, main is listed")
	}
}

func TestRepoMatches(t *testing.T) {
	for _, c := range []struct {
		job, repo string
		want      bool
	}{
		{"github.com/example-org/app", "example-org/app", true},
		{"github.com/Example-Org/App.git", "example-org/app", true},
		{"", "example-org/app", true},
		{"github.com/example-org/app-web", "example-org/app", false},
		{"github.com/other/app", "example-org/app", false},
	} {
		if got := RepoMatches(c.job, c.repo); got != c.want {
			t.Errorf("RepoMatches(%q, %q) = %v", c.job, c.repo, got)
		}
	}
}
