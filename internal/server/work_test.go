package server

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
	"github.com/sunamity/pitlane/internal/store"
	"github.com/sunamity/pitlane/internal/vcs/vcstest"
)

const workToken = "test-token-not-real"

// newWorkHarness is a server whose GitHub is a fake holding what fill sets, with project demo
// connected to it. The fake is filled before the project exists: the server syncs in the
// background from then on, and what its first full sync misses waits minutes for the next one.
func newWorkHarness(t *testing.T, fill func(*vcstest.Fake)) *harness {
	t.Helper()
	gh := vcstest.New("example-org/app", workToken)
	t.Cleanup(gh.Close)
	gh.Do(fill)
	file := filepath.Join(t.TempDir(), "github.token")
	if err := os.WriteFile(file, []byte(workToken), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarnessWith(t, Options{GitHubTokenFile: file, GitHubAPIURL: gh.URL})
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Scopes: map[string]api.ScopeSpec{
		"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}},
		VCS: &api.VCSSpec{Provider: api.VCSGitHub, Repo: "example-org/app", Release: &api.ReleaseSpec{Convention: api.ReleaseConventional}}}
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	return h
}

func workItem(w api.Work, key string) (api.WorkItem, bool) {
	for _, s := range w.Stages {
		for _, it := range s.Items {
			if it.Key == key {
				return it, true
			}
		}
	}
	return api.WorkItem{}, false
}

func TestWorkList(t *testing.T) {
	src := gittest.New(t)
	c1 := src.Commit()
	now := time.Now().UTC()
	merged := now.Add(-time.Hour)
	h := newWorkHarness(t, func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{
			{Number: 7, Title: "feat: login form", Author: "dev-a", HeadRef: "feature/login", HeadSHA: c1, BaseRef: "main", State: "open", Updated: now},
			{Number: 6, Title: "fix: empty list", Author: "dev-b", HeadRef: "fix/empty", HeadSHA: strings.Repeat("e", 40), BaseRef: "main", State: "closed", Updated: merged, Closed: &merged, Merged: &merged, MergeSHA: strings.Repeat("f", 40)},
		}
		f.CheckRuns[c1] = []vcstest.CheckRun{{Name: "build", Status: "completed", Conclusion: "success"}}
		f.Tags = []string{"v0.3.0"}
		f.Compares["v0.3.0...main"] = vcstest.Compare{Status: "ahead", Commits: []vcstest.Commit{{SHA: strings.Repeat("f", 40), Message: "fix: empty list (#6)"}}}
		f.Compares["v0.3.0..."+strings.Repeat("f", 40)] = vcstest.Compare{Status: "ahead"}
	})
	reader := h.token("viewer", "read")
	dev := h.token("dev", "submit")
	ops := h.token("ops", "operate")
	_, mtok := h.joinMachine("worker")
	h.fail("GET", "/v1/work", mtok, nil, api.CodeForbidden)
	h.fail("GET", "/v1/work?project=nope", reader, nil, api.CodeUnknownProject)
	h.fail("GET", "/v1/projects/nope/release", reader, nil, api.CodeUnknownProject)

	h.call("POST", "/v1/projects/demo/git/upload", dev, src.Bundle("HEAD"), &api.UploadResult{})
	var sub api.SubmitResult
	h.call("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c1, Branch: "feature/login", Repo: "github.com/example-org/app",
		Labels: map[string]string{"agent": "coder", "session": "s1", "session_title": "Login form"}}, &sub)

	// Once the background sync has run, the pull request shows its queued job.
	var w api.Work
	waitUntil(t, func() bool {
		h.call("GET", "/v1/work", ops, nil, &w)
		it, ok := workItem(w, "pr:7")
		return ok && it.Stage == api.StageTesting && len(it.Jobs) == 1 && w.Status.Connected
	})
	if w.Project != "demo" || len(w.Stages) != len(api.Stages) || w.Status.Repo != "example-org/app" || w.Status.SyncedAt == nil {
		t.Fatalf("work: %+v", w)
	}
	it, _ := workItem(w, "pr:7")
	if it.Jobs[0].ID != sub.Job.ID || it.Agent == nil || it.Agent.SessionTitle != "Login form" || it.Checks.State != api.ChecksPassing || it.Reason == "" {
		t.Errorf("pr 7: %+v", it)
	}
	if it, ok := workItem(w, "pr:6"); !ok || it.Stage != api.StageMerged {
		t.Errorf("pr 6: %+v", it)
	}
	var evs []api.Event
	h.call("GET", "/v1/events/list?types=work.updated", reader, nil, &evs)
	if len(evs) == 0 || evs[0].Project != "demo" {
		t.Fatalf("work.updated: %+v", evs)
	}

	var r api.NextRelease
	h.call("GET", "/v1/projects/demo/release", ops, nil, &r)
	if r.Project != "demo" || r.Current != "0.3.0" || r.Next != "0.3.1" || len(r.Waiting.Fix) != 1 || r.Waiting.Fix[0].Number != 6 || !r.Status.Connected {
		t.Errorf("release: %+v", r)
	}

	// Pull requests are for vcs.expose (default operate) and above, MCP and CLI alike.
	for _, path := range []string{"/v1/work", "/v1/work?project=demo", "/v1/projects/demo/release"} {
		e, _ := h.fail("GET", path, reader, nil, api.CodeForbidden)
		if !strings.Contains(e.Next, "vcs.expose: read") {
			t.Errorf("%s: next %q", path, e.Next)
		}
		h.fail("GET", path, dev, nil, api.CodeForbidden)
	}
	var doc api.Doctor
	h.call("GET", "/v1/doctor", reader, nil, &doc)
	for _, c := range doc.Checks {
		if strings.Contains(c.Detail, "github.token") {
			t.Errorf("doctor names the token file to read: %+v", c)
		}
	}
	var adminDoc api.Doctor
	h.call("GET", "/v1/doctor", h.admin, nil, &adminDoc)
	if !slices.ContainsFunc(adminDoc.Checks, func(c api.Check) bool { return c.Name == "github token" && strings.Contains(c.Detail, "github.token") }) {
		t.Errorf("doctor does not name the token file to admin: %+v", adminDoc.Checks)
	}
	names := map[string]api.Check{}
	for _, c := range doc.Checks {
		names[c.Name] = c
	}
	if c := names["github demo"]; !c.OK || c.Warn {
		t.Errorf("doctor: %+v", doc.Checks)
	}
	if _, ok := names["github token"]; !ok {
		t.Errorf("doctor: no token check: %+v", doc.Checks)
	}

	// vcs.expose: read opens it to every login.
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Scopes: map[string]api.ScopeSpec{
		"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}},
		VCS: &api.VCSSpec{Provider: api.VCSGitHub, Repo: "example-org/app", Expose: api.ScopeRead, Release: &api.ReleaseSpec{Convention: api.ReleaseConventional}}}
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	h.call("GET", "/v1/work", reader, nil, &w)
	h.call("GET", "/v1/projects/demo/release", reader, nil, &r)
}

// Without github_token_file the Work view still lists branches from jobs and says GitHub is not
// connected; releases.next of a project without vcs says it is not configured.
func TestWorkWithoutToken(t *testing.T) {
	h := newHarness(t)
	h.applyDemo()
	dev := h.token("dev", "submit")
	src := gittest.New(t)
	c1 := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", dev, src.Bundle("HEAD"), &api.UploadResult{})
	h.call("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c1, Branch: "agent/fix"}, &api.SubmitResult{})
	var w api.Work
	h.call("GET", "/v1/work", dev, nil, &w)
	if w.Status.Configured || w.Project != "demo" {
		t.Fatalf("status: %+v", w.Status)
	}
	if it, ok := workItem(w, "branch:agent/fix"); !ok || it.Stage != api.StageTesting {
		t.Fatalf("branch: %+v", w.Stages)
	}
	var r api.NextRelease
	h.call("GET", "/v1/projects/demo/release", dev, nil, &r)
	if r.Status.Configured || r.Waiting.Feat == nil || r.Released == nil {
		t.Errorf("release: %+v", r)
	}

	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Scopes: map[string]api.ScopeSpec{"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}},
		VCS: &api.VCSSpec{Provider: api.VCSGitHub, Repo: "example-org/app"}}
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	h.fail("GET", "/v1/work?project=demo", dev, nil, api.CodeForbidden)
	ops := h.token("ops", "operate")
	h.call("GET", "/v1/work?project=demo", ops, nil, &w)
	if !w.Status.Configured || w.Status.Connected || w.Status.Detail != "no github_token_file in serve.yaml" {
		t.Fatalf("status: %+v", w.Status)
	}
	var doc api.Doctor
	h.call("GET", "/v1/doctor", dev, nil, &doc)
	found := false
	for _, c := range doc.Checks {
		if c.Name == "github" {
			found = !c.OK && strings.Contains(c.Detail, "no github_token_file")
		}
	}
	if !found {
		t.Errorf("doctor: %+v", doc.Checks)
	}
	// An invalid vcs is refused with every problem.
	spec.VCS = &api.VCSSpec{Provider: "gitlab", Repo: "nope", Expose: "everyone", Release: &api.ReleaseSpec{Convention: "semver", TagPattern: "["}}
	e, _ := h.fail("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, api.CodeInvalidSpec)
	for _, want := range []string{"vcs.provider", "vcs.repo", "vcs.expose", "vcs.release.convention", "vcs.release.tag_pattern"} {
		if !strings.Contains(e.Message, want) {
			t.Errorf("missing %s in %q", want, e.Message)
		}
	}
}

func TestRepoNameDots(t *testing.T) {
	for _, repo := range []string{"../app", "example-org/..", "./app", "example-org/."} {
		spec := api.ProjectSpec{Project: "demo", Image: "i", Scopes: map[string]api.ScopeSpec{"unit": {Command: "x", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}},
			VCS: &api.VCSSpec{Provider: api.VCSGitHub, Repo: repo}}
		if err := store.ValidateSpec(spec); err == nil || !strings.Contains(err.Error(), "vcs.repo") {
			t.Errorf("%s: %v", repo, err)
		}
	}
}

func TestConfigGitHubAPIURL(t *testing.T) {
	for url, ok := range map[string]bool{
		"https://github.example.com/api/v3":  true,
		"http://127.0.0.1:8080":              true,
		"http://[::1]:8080/api":              true,
		"http://github.example.com/api/v3":   false,
		"https://user:pw@github.example.com": false,
		"https://github.example.com/?x=1":    false,
		"https://github.example.com/#top":    false,
		"github.example.com/api/v3":          false,
		"ftp://github.example.com":           false,
	} {
		path := filepath.Join(t.TempDir(), "serve.yaml")
		os.WriteFile(path, []byte("listen: 127.0.0.1\ngithub_api_url: \""+url+"\"\n"), 0o600)
		if _, err := LoadConfig(path, true); (err == nil) != ok {
			t.Errorf("%s: %v", url, err)
		}
	}
}

func TestConfigGitHub(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serve.yaml")
	os.WriteFile(path, []byte("listen: 127.0.0.1\ngithub_token_file: /etc/example/github.token\ngithub_api_url: http://127.0.0.1:9/api/v3\n"), 0o600)
	cfg, err := LoadConfig(path, true)
	if err != nil || cfg.GitHubTokenFile != "/etc/example/github.token" || cfg.GitHubAPIURL != "http://127.0.0.1:9/api/v3" {
		t.Fatalf("%+v %v", cfg, err)
	}
}
