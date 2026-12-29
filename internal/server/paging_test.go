package server

import (
	"fmt"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

// jobs.list and events.list a page at a time, and the brief job a list shows.
func TestListPages(t *testing.T) {
	h := newHarness(t)
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Env: map[string]string{"MODE": "x"}, Scopes: map[string]api.ScopeSpec{
		"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}, Services: map[string]api.Service{
			"db": {Image: "registry.example.com/db:1", Cost: &api.Cost{CPUs: 2, Memory: "2GiB"}}}}}}
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	src := gittest.New(t)
	commit := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	never := ""
	for range 5 {
		h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: commit, Title: "Unit", Description: "long", DedupeKey: &never}, &api.SubmitResult{})
	}

	var all, paged []api.Job
	h.call("GET", "/v1/jobs", h.admin, nil, &all)
	for before := int64(0); len(paged) <= len(all); before = paged[len(paged)-1].Seq {
		var page []api.Job
		h.call("GET", fmt.Sprintf("/v1/jobs?limit=2&before=%d&brief=true", before), h.admin, nil, &page)
		paged = append(paged, page...)
		if len(page) < 2 {
			break
		}
	}
	if len(all) != 5 || len(paged) != 5 {
		t.Fatalf("%d jobs, %d paged", len(all), len(paged))
	}
	for i, j := range paged {
		full := all[i]
		if j.ID != full.ID || j.Title != "Unit" {
			t.Errorf("page item %d is %s %q, want %s", i, j.ID, j.Title, full.ID)
		}
		if full.Description == "" || full.Spec.Env["MODE"] != "x" || full.Spec.Image == "" {
			t.Errorf("the default list lost fields: %+v", full)
		}
		if j.Description != "" || j.Spec.Env != nil || j.Spec.Image != "" || j.Spec.Command != full.Spec.Command {
			t.Errorf("brief job: %+v", j)
		}
		cpus, mem := j.Spec.Total()
		if c, m := full.Spec.Total(); c != cpus || m != mem || cpus != 3 {
			t.Errorf("brief total %v/%d, want %v/%d", cpus, mem, c, m)
		}
	}

	var newest, older []api.Event
	h.call("GET", "/v1/events/list?newest=true&limit=2", h.admin, nil, &newest)
	h.call("GET", fmt.Sprintf("/v1/events/list?newest=true&limit=2&before=%d", newest[1].Seq), h.admin, nil, &older)
	if len(older) != 2 || older[0].Seq >= newest[1].Seq {
		t.Fatalf("events before %d: %+v", newest[1].Seq, older)
	}

	// work.list by stage: limit keeps the first, the total counts them all.
	var whole, one api.Work
	h.call("GET", "/v1/work?project=demo", h.admin, nil, &whole)
	h.call("GET", "/v1/work?project=demo&limit=1", h.admin, nil, &one)
	for i, st := range one.Stages {
		if n := len(whole.Stages[i].Items); st.Total != n || whole.Stages[i].Total != n || len(st.Items) != min(n, 1) {
			t.Errorf("stage %s: %d of %d, want total %d", st.Stage, len(st.Items), st.Total, n)
		}
	}
}
