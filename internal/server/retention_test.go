package server

import (
	"context"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

// The retention task removes finished jobs older than the retention and the mirror commits only
// they used; it keeps active jobs, recent uploads, and everything when retention is 0.
func TestRetention(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.applyDemo()
	_, mtok := h.joinMachine("worker")
	src := gittest.New(t)
	c1 := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	var done api.SubmitResult
	h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c1}, &done)
	var l api.Lease
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 1000, Running: []string{}}, &l)
	h.call("POST", "/v1/jobs/"+done.Job.ID+"/attempt/report?lease="+l.LeaseID, mtok, api.Report{State: api.StatePassed, ExitCode: new(int)}, nil)

	c2 := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD", c1), &api.UploadResult{})
	var queued api.SubmitResult
	h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c2}, &queued)
	c3 := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD", c2), &api.UploadResult{}) // never submitted

	has := func(c string) bool { ok, _ := h.srv.relay.Has(ctx, api.DefaultOrg, "demo", c); return ok }

	// Retention off: nothing goes.
	h.call("PUT", "/v1/settings", h.admin, api.Settings{Retention: "0"}, &api.Settings{})
	h.srv.retain(ctx, time.Now().Add(365*24*time.Hour))
	if _, err := h.srv.store.Job(ctx, api.DefaultOrg, done.Job.ID); err != nil || !has(c3) {
		t.Fatalf("retention 0 removed data: %v c3 %v", err, has(c3))
	}

	// Default 30 days: right now nothing is old enough.
	h.call("PUT", "/v1/settings", h.admin, api.Settings{}, &api.Settings{})
	h.srv.retain(ctx, time.Now())
	if _, err := h.srv.store.Job(ctx, api.DefaultOrg, done.Job.ID); err != nil || !has(c3) {
		t.Fatalf("recent data removed: %v c3 %v", err, has(c3))
	}

	// 31 days later: the finished job and the unsubmitted upload go; the queued job and its
	// commit (and c1, an ancestor) stay.
	h.srv.retain(ctx, time.Now().Add(31*24*time.Hour))
	if _, err := h.srv.store.Job(ctx, api.DefaultOrg, done.Job.ID); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("old finished job kept: %v", err)
	}
	if j, err := h.srv.store.Job(ctx, api.DefaultOrg, queued.Job.ID); err != nil || j.State != api.StateQueued {
		t.Fatalf("queued job: %+v %v", j, err)
	}
	if has(c3) || !has(c2) || !has(c1) {
		t.Fatalf("mirror: c1 %v c2 %v c3 %v", has(c1), has(c2), has(c3))
	}
}

// outputs_retention deletes outputs before the job, and only once it is set. A passed job keeps
// them for cache_ttl.
func TestOutputsRetention(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.applyDemo()
	_, mtok := h.joinMachine("worker")
	src := gittest.New(t)
	c := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	run := func(state string, exit int) string {
		t.Helper()
		var res api.SubmitResult
		h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c}, &res)
		var l api.Lease
		h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 1000, Running: []string{}}, &l)
		h.call("POST", "/v1/jobs/"+res.Job.ID+"/attempt/report?lease="+l.LeaseID, mtok,
			api.Report{State: state, ExitCode: &exit, Outputs: map[string][]byte{"a.txt": []byte("a")}}, nil)
		return res.Job.ID
	}
	failed, passed := run(api.StateFailed, 1), run(api.StatePassed, 0)
	want := func(id string, n int) {
		t.Helper()
		var out map[string][]byte
		h.call("GET", "/v1/jobs/"+id+"/outputs", h.admin, nil, &out)
		if len(out) != n {
			t.Fatalf("%d outputs of %s, want %d", len(out), id, n)
		}
	}
	const day = 24 * time.Hour
	now := time.Now()
	h.srv.retain(ctx, now.Add(20*day)) // not set: kept with the job
	want(failed, 1)
	want(passed, 1)
	h.fail("PUT", "/v1/settings", h.admin, api.Settings{OutputsRetention: "5m"}, api.CodeBadRequest)
	h.call("PUT", "/v1/settings", h.admin, api.Settings{OutputsRetention: "1d"}, &api.Settings{})
	h.srv.retain(ctx, now.Add(2*day))
	want(failed, 0)
	want(passed, 1)
	h.srv.retain(ctx, now.Add(8*day)) // past cache_ttl, 7d
	want(passed, 0)
	if _, err := h.srv.store.Job(ctx, api.DefaultOrg, passed); err != nil {
		t.Fatalf("the job stays: %v", err)
	}
}
