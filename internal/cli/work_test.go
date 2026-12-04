package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

func TestWork(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	synced := time.Now().Add(-2 * time.Minute)
	f.Canned["work.list"] = api.Work{Project: "app", Status: api.VCSStatus{Configured: true, Connected: true, Provider: "github", Repo: "example-org/app", SyncedAt: &synced},
		Stages: []api.WorkStage{
			{Stage: api.StageBuilding, Items: []api.WorkItem{}},
			{Stage: api.StageTesting, Items: []api.WorkItem{{Key: "pr:7", Stage: api.StageTesting, Number: 7, Title: "feat: login form", Author: "dev-a",
				Checks: &api.Checks{State: api.ChecksPassing, Passing: 3}, Review: api.ReviewApproved, Reason: "unit running",
				Jobs: []api.WorkJob{{ID: "j1", Scope: "unit", State: api.StateRunning}}, UpdatedAt: time.Now()}}},
			{Stage: api.StageFailed, Items: []api.WorkItem{{Key: "branch:agent/fix", Stage: api.StageFailed, Branch: "agent/fix", Title: "agent/fix", Author: "dev",
				Agent: &api.WorkAgent{Agent: "coder"}, Jobs: []api.WorkJob{{ID: "j2", Scope: "unit", State: api.StateFailed}}, Reason: "unit failed", UpdatedAt: time.Now()}}},
		}}
	ta := newTestApp(t, f)
	if code := ta.run("work", "--project", "app"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	out := ta.out.String()
	for _, want := range []string{"app · example-org/app · synced 2m", "testing", "#7", "feat: login form", "3 passing", "approved", "unit running",
		"agent/fix", "coder", "unit failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if q := f.CallsOf("work.list")[0].Query["project"]; len(q) != 1 || q[0] != "app" {
		t.Errorf("query: %v", q)
	}

	ta = newTestApp(t, f)
	if code := ta.run("work", "--json"); code != 0 {
		t.Fatal(code)
	}
	var w api.Work
	if err := json.Unmarshal([]byte(ta.out.String()), &w); err != nil || w.Project != "app" || len(w.Stages) != 3 {
		t.Fatalf("json: %v %+v", err, w)
	}

	f.Canned["work.list"] = api.Work{Project: "app", Status: api.VCSStatus{Configured: true, Provider: "github", Repo: "example-org/app", Detail: "no github_token_file in serve.yaml"}}
	ta = newTestApp(t, f)
	ta.run("work")
	if !strings.Contains(ta.out.String(), "GitHub not connected: no github_token_file in serve.yaml") {
		t.Errorf("not connected:\n%s", ta.out.String())
	}
}

func TestReleaseNext(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Canned["projects.list"] = []api.Project{{Name: "plain"}, {Name: "app", Spec: api.ProjectSpec{VCS: &api.VCSSpec{Provider: "github", Repo: "example-org/app"}}}}
	f.Canned["releases.next"] = api.NextRelease{Project: "app", Convention: api.ReleasePlease, LatestTag: "v1.3.0", Current: "1.3.0", Next: "1.4.0",
		ReleasePR: &api.ReleasePR{Number: 9, Title: "chore(main): release 1.4.0", State: "open", URL: "https://github.com/example-org/app/pull/9"},
		Waiting: api.ReleaseGroup{
			Feat:  []api.Change{{Type: "feat", Number: 20, Title: "feat(api): export CSV", Breaking: true}},
			Fix:   []api.Change{{Type: "fix", SHA: "abcdef0123456789", Title: "fix: typo"}},
			Other: []api.Change{},
		},
		Released: []api.Released{{Tag: "v1.3.0", PRs: []api.Change{{Number: 1}, {Number: 2}}}},
		Status:   api.VCSStatus{Configured: true, Connected: true, Provider: "github", Repo: "example-org/app"}}
	ta := newTestApp(t, f)
	if code := ta.run("release", "next"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb.String())
	}
	out := ta.out.String()
	for _, want := range []string{"v1.3.0 → 1.4.0 (release-please)", "release PR #9 chore(main): release 1.4.0 (open)", "feat (1)", "#20 feat(api): export CSV (breaking)",
		"fix (1)", "abcdef012345 fix: typo", "released v1.3.0: 2 pull request(s)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "other (") {
		t.Errorf("an empty group is printed:\n%s", out)
	}
	if calls := f.CallsOf("releases.next"); len(calls) != 1 || calls[0].Path["project"] != "app" {
		t.Fatalf("calls: %+v", calls)
	}
	ta = newTestApp(t, f)
	if code := ta.run("release", "next", "--project", "web", "--json"); code != 0 {
		t.Fatal(code)
	}
	if calls := f.CallsOf("releases.next"); calls[1].Path["project"] != "web" {
		t.Fatalf("calls: %+v", calls)
	}
}
