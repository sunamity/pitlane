package server

import (
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

// jobs.retry queues a copy of a finished job, linked to it; a submitter retries only its own
// jobs, operate any; a running job is not retried.
func TestJobsRetry(t *testing.T) {
	h, commit, m := shardedHarness(t)
	sub := h.token("agent", api.ScopeSubmit)
	other := h.token("other", api.ScopeSubmit)
	op := h.token("phone", api.ScopeOperate)

	var res api.SubmitResult
	never := ""
	h.call("POST", "/v1/jobs", sub, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: commit, DedupeKey: &never,
		Title: "unit tests", Labels: map[string]string{"agent": "claude"}}, &res)
	old := res.Job
	h.fail("POST", "/v1/jobs/"+old.ID+"/retry", sub, nil, api.CodeConflict) // queued
	l := h.lease(m[0])
	if l.JobID != old.ID {
		t.Fatalf("leased %s, want %s", l.JobID, old.ID)
	}
	h.report(m[0], l, api.StateFailed, 2)

	h.fail("POST", "/v1/jobs/"+old.ID+"/retry", other, nil, api.CodeForbidden)
	var again api.Job
	h.call("POST", "/v1/jobs/"+old.ID+"/retry", sub, nil, &again)
	if again.ID == old.ID || again.RetryOf != old.ID || again.State != api.StateQueued || again.Group != "" ||
		again.Commit != old.Commit || again.Scope != "unit" || again.Title != "unit tests" || again.Labels["agent"] != "claude" ||
		again.SubmittedBy != "agent" {
		t.Fatalf("retry: %+v", again)
	}
	var got api.Job
	h.call("GET", "/v1/jobs/"+again.ID, h.admin, nil, &got)
	if got.RetryOf != old.ID {
		t.Fatalf("jobs.get lost retry_of: %+v", got)
	}

	// operate retries anyone's job, recorded as its own.
	l = h.lease(m[0])
	h.report(m[0], l, api.StatePassed, 0)
	var third api.Job
	h.call("POST", "/v1/jobs/"+again.ID+"/retry", op, nil, &third)
	if third.RetryOf != again.ID || third.SubmittedBy != "phone" {
		t.Fatalf("operate retry: %+v", third)
	}
}

// A shard is retried at its place in the group, as groups.retry with its shard does.
func TestJobsRetryShard(t *testing.T) {
	h, commit, m := shardedHarness(t)
	g := h.submitGroup(commit, api.SubmitRequest{Scope: "full"}).Group
	a, b := h.lease(m[0]), h.lease(m[1])
	h.report(m[0], a, api.StateFailed, 3)
	h.report(m[1], b, api.StatePassed, 0)

	var j api.Job
	h.call("POST", "/v1/jobs/"+a.JobID+"/retry", h.admin, nil, &j)
	if j.Group != g.ID || j.Shard != shardOf(a) || j.RetryOf != a.JobID || j.State != api.StateQueued {
		t.Fatalf("shard retry: %+v", j)
	}
	got := h.group(g.ID)
	if got.Jobs[shardOf(a)-1].ID != j.ID || got.Jobs[shardOf(b)-1].ID != b.JobID {
		t.Fatalf("group after the shard retry: %+v", got.Jobs)
	}
	// The older attempt is not retried again; the latest one is the one to retry.
	h.fail("POST", "/v1/jobs/"+a.JobID+"/retry", h.admin, nil, api.CodeConflict)
}
