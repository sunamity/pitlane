package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

// secretProject applies a project whose env values (project, scope, service) are secrets, in two
// versions, and submits a job with a secret submit env. It returns the job id.
func secretProject(t *testing.T, h *harness) string {
	t.Helper()
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Env: map[string]string{"PROJECT_TOKEN": "sentinel-project-v1"},
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"},
			Env: map[string]string{"SCOPE_TOKEN": "sentinel-scope"},
			Services: map[string]api.Service{"db": {Image: "registry.example.com/postgres:16",
				Env: map[string]string{"POSTGRES_PASSWORD": "sentinel-service"}}}}},
		Issues: &api.IssuesSpec{Expose: api.ScopeRead}}
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	spec.Env["PROJECT_TOKEN"] = "sentinel-project-v2"
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	src := gittest.New(t)
	commit := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	var res api.SubmitResult
	h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: commit,
		Env: map[string]string{"SUBMIT_TOKEN": "sentinel-submit"}}, &res)
	return res.Job.ID
}

// A read caller sees env keys but never their values, in every operation it may call; submit
// and above see them.
func TestReadScopeRedactsEnv(t *testing.T) {
	h := newHarness(t)
	id := secretProject(t, h)
	reader := h.token("viewer", "read")
	submitter := h.token("dev", "submit")
	path := strings.NewReplacer("{id}", id, "{project}", "demo", "{name}", "nope", "{subject}", "pr:1", "{key}", "DEMO-1", "{number}", "1")
	// An approval of project demo (no vcs: read sees it) for approvals.list and approvals.get.
	h.call("POST", "/v1/projects/demo/approvals/pr:1/request", submitter, api.ApprovalRequest{Summary: "s"}, &api.Approval{})
	// An issue of project demo (issues.expose read) for issues.get.
	h.call("POST", "/v1/projects/demo/issues", submitter, api.IssueCreate{Title: "t"}, &api.Issue{})

	// Every operation a read token may call: no sentinel in any answer.
	swept := 0
	for _, op := range api.Ops {
		if op.Method != "GET" || !(op.Scope == api.ScopeRead || op.Scope == api.ScopeAny) {
			continue
		}
		if op.Body == "sse" {
			continue // events.watch streams the events events.list returns, checked below
		}
		if op.Name == "attachments.get" || op.Name == "attachments.marked" {
			continue // a file, by an attachment id: TestApprovals
		}
		if op.Name == "artifacts.get" {
			continue // a picture, by an artifact id: TestScreensCaptureCacheAndArtifacts
		}
		if strings.HasPrefix(op.Path, "/v1/groups/") {
			continue // by a group id: TestShardedRun
		}
		p := path.Replace(op.Path)
		if op.Name == "logs.get" {
			p += "?wait_ms=0"
		}
		if op.Name == "screens.queue" {
			p += "?project=demo"
		}
		resp, data := h.do("GET", p, reader, nil)
		if resp.StatusCode != 200 && resp.StatusCode != 204 {
			t.Errorf("%s %s: %d %s", op.Name, p, resp.StatusCode, data)
		}
		if strings.Contains(string(data), "sentinel") {
			t.Errorf("%s shows a secret to read: %s", op.Name, data)
		}
		swept++
	}
	if swept < 15 {
		t.Fatalf("swept only %d operations", swept)
	}

	// Per operation: the keys stay, the values are redacted.
	var p api.Project
	h.call("GET", "/v1/projects/demo", reader, nil, &p)
	if p.Spec.Env["PROJECT_TOKEN"] != api.Redacted || p.Spec.Scopes["unit"].Env["SCOPE_TOKEN"] != api.Redacted ||
		p.Spec.Scopes["unit"].Services["db"].Env["POSTGRES_PASSWORD"] != api.Redacted || p.Spec.Scopes["unit"].Command != "make unit" {
		t.Fatalf("projects.get: %+v", p.Spec)
	}
	var ps []api.Project
	h.call("GET", "/v1/projects", reader, nil, &ps)
	if len(ps) != 1 || ps[0].Spec.Env["PROJECT_TOKEN"] != api.Redacted {
		t.Fatalf("projects.list: %+v", ps)
	}
	var hist []api.ProjectVersion
	h.call("GET", "/v1/projects/demo/history", reader, nil, &hist)
	if len(hist) != 2 || !strings.Contains(hist[0].YAML, "PROJECT_TOKEN: "+api.Redacted) || !strings.Contains(hist[1].YAML, "POSTGRES_PASSWORD: "+api.Redacted) {
		t.Fatalf("projects.history YAML: %+v", hist)
	}
	if !strings.Contains(hist[1].Diff, "SCOPE_TOKEN: "+api.Redacted) {
		t.Fatalf("projects.history diff: %s", hist[1].Diff)
	}
	for _, get := range []string{"/v1/jobs/" + id, "/v1/jobs/" + id + "/wait?wait_ms=0"} {
		var j api.Job
		h.call("GET", get, reader, nil, &j)
		if j.Spec.Env["SUBMIT_TOKEN"] != api.Redacted || j.Spec.Env["PROJECT_TOKEN"] != api.Redacted ||
			j.Spec.Services["db"].Env["POSTGRES_PASSWORD"] != api.Redacted || !strings.HasSuffix(j.DedupeKey, "/env:"+api.Redacted) {
			t.Fatalf("%s: %+v %q", get, j.Spec, j.DedupeKey)
		}
	}
	var jobs []api.Job
	h.call("GET", "/v1/jobs", reader, nil, &jobs)
	if len(jobs) != 1 || jobs[0].Spec.Env["SCOPE_TOKEN"] != api.Redacted {
		t.Fatalf("jobs.list: %+v", jobs)
	}

	// Submit and above see the values; the store's own copy was not touched.
	for _, tok := range []string{submitter, h.admin} {
		var j api.Job
		h.call("GET", "/v1/jobs/"+id, tok, nil, &j)
		var p api.Project
		h.call("GET", "/v1/projects/demo", tok, nil, &p)
		if j.Spec.Env["SUBMIT_TOKEN"] != "sentinel-submit" || p.Spec.Scopes["unit"].Services["db"].Env["POSTGRES_PASSWORD"] != "sentinel-service" {
			b, _ := json.Marshal(j.Spec)
			t.Fatalf("a submit or admin caller sees the values: %s %+v", b, p.Spec)
		}
	}
	// A read web session is redacted too.
	b := h.login(reader)
	resp, data := b.do("GET", "/v1/jobs/"+id, nil, nil)
	wantStatus(t, resp, data, 200, "SUBMIT_TOKEN")
	if strings.Contains(string(data), "sentinel") {
		t.Fatalf("read session: %s", data)
	}
}
