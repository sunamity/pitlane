package server

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

// shardedHarness applies a project whose scope "full" is four shards of 3 CPUs (a 4-CPU machine
// holds one at a time), joins two machines and uploads a commit.
func shardedHarness(t *testing.T) (h *harness, commit string, machines [2]string) {
	t.Helper()
	h = newHarness(t)
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Scopes: map[string]api.ScopeSpec{
		"full": {Command: "make test", Cost: api.Cost{CPUs: 8, Memory: "8GiB"}, Shards: 4, ShardCost: &api.Cost{CPUs: 3, Memory: "2GiB"},
			Env: map[string]string{"KEEP": "yes"}},
		"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}},
		"run":  {AllowCommand: true, Cost: api.Cost{CPUs: 3, Memory: "1GiB"}},
	}}
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	_, machines[0] = h.joinMachine("alpha")
	_, machines[1] = h.joinMachine("beta")
	src := gittest.New(t)
	commit = src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	return h, commit, machines
}

func (h *harness) lease(machine string) api.Lease {
	h.t.Helper()
	var l api.Lease
	resp, data := h.do("POST", "/v1/machine/lease", machine, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, Running: []string{}})
	if resp.StatusCode == 200 {
		if err := json.Unmarshal(data, &l); err != nil {
			h.t.Fatal(err)
		}
	} else if resp.StatusCode != 204 {
		h.t.Fatalf("lease: %d %s", resp.StatusCode, data)
	}
	return l
}

func (h *harness) report(machine string, l api.Lease, state string, exit int) {
	h.t.Helper()
	h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, machine, api.Report{State: state, ExitCode: &exit}, nil)
}

func shardOf(l api.Lease) int {
	n, _ := strconv.Atoi(l.Spec.Env[api.EnvShard])
	return n
}

func (h *harness) group(id string) api.Group {
	h.t.Helper()
	var g api.Group
	h.call("GET", "/v1/groups/"+id, h.admin, nil, &g)
	return g
}

func (h *harness) submitGroup(commit string, req api.SubmitRequest) api.SubmitResult {
	h.t.Helper()
	req.Project, req.Commit = "demo", commit
	var res api.SubmitResult
	h.call("POST", "/v1/jobs", h.admin, req, &res)
	return res
}

// One submission of a sharded scope is a group of four jobs, each with its own shard env and the
// shard cost, scheduled one per machine; the group passes when every shard passed.
func TestShardedRunSchedulesAndPasses(t *testing.T) {
	h, commit, m := shardedHarness(t)
	res := h.submitGroup(commit, api.SubmitRequest{Scope: "full", Labels: map[string]string{"requester": "dev"}})
	g := res.Group
	if g == nil || res.Job.ID != "" || res.Joined || g.Shards != 4 || len(g.Jobs) != 4 || g.State != api.StateQueued {
		t.Fatalf("submit: %+v", res)
	}
	for i, j := range g.Jobs {
		if j.Shard != i+1 || j.Shards != 4 || j.Group != g.ID || j.Spec.Env[api.EnvShard] != strconv.Itoa(i+1) ||
			j.Spec.Env[api.EnvShards] != "4" || j.Spec.Env["KEEP"] != "yes" || j.Spec.Cost.CPUs != 3 || j.Spec.Cost.Memory != "2GiB" {
			t.Fatalf("shard %d: %+v", i+1, j)
		}
		stored, err := h.srv.store.Job(context.Background(), api.DefaultOrg, j.ID)
		if err != nil || stored.ProfileKey != "demo/full#4" || stored.DedupeKey != "" {
			t.Fatalf("shard %d profile and dedupe: %+v %v", i+1, stored, err)
		}
	}

	// Two machines take one shard each; a third poll finds no room.
	a, b := h.lease(m[0]), h.lease(m[1])
	if a.JobID == "" || b.JobID == "" || a.JobID == b.JobID || a.Spec.Env[api.EnvShards] != "4" || b.Spec.Env[api.EnvShards] != "4" ||
		a.Spec.Env[api.EnvShard] == b.Spec.Env[api.EnvShard] {
		t.Fatalf("leases: %+v %+v", a, b)
	}
	if l := h.lease(m[0]); l.JobID != "" {
		t.Fatalf("a machine holds a second 3-CPU shard: %+v", l)
	}
	if g := h.group(g.ID); g.State != api.StateRunning || g.Counts[api.StateRunning] != 2 || g.Counts[api.StateQueued] != 2 {
		t.Fatalf("running group: %+v", g.Counts)
	}

	h.report(m[0], a, api.StatePassed, 0)
	h.report(m[1], b, api.StatePassed, 0)
	c, d := h.lease(m[0]), h.lease(m[1])
	if c.JobID == "" || d.JobID == "" {
		t.Fatalf("freed machines take the other shards: %+v %+v", c, d)
	}
	h.report(m[0], c, api.StatePassed, 0)
	if g := h.group(g.ID); g.State != api.StateRunning || g.FinishedAt != nil {
		t.Fatalf("one shard left: %+v", g)
	}
	h.report(m[1], d, api.StatePassed, 0)
	var done api.Group
	h.call("GET", "/v1/groups/"+g.ID+"/wait?wait_ms=1000", h.admin, nil, &done)
	if done.State != api.StatePassed || done.Counts[api.StatePassed] != 4 || done.FinishedAt == nil || done.StartedAt == nil {
		t.Fatalf("group passes with its shards: %+v", done)
	}

	// Listed with its shards, filtered by state and labels; the jobs carry their group.
	var groups []api.Group
	h.call("GET", "/v1/groups?state=passed&label=requester=dev", h.admin, nil, &groups)
	if len(groups) != 1 || groups[0].ID != g.ID || len(groups[0].Jobs) != 4 {
		t.Fatalf("groups.list: %+v", groups)
	}
	h.call("GET", "/v1/groups?state=failed", h.admin, nil, &groups)
	if len(groups) != 0 {
		t.Fatalf("groups.list by state: %+v", groups)
	}
	var job api.Job
	h.call("GET", "/v1/jobs/"+done.Jobs[1].ID, h.admin, nil, &job)
	if job.Group != g.ID || job.Shard != 2 || job.Shards != 4 {
		t.Fatalf("jobs.get shard: %+v", job)
	}
}

// A failed shard fails the group and cancels the shards still queued; running shards finish.
// Retrying runs only the shards that did not pass, each at its own place.
func TestShardedRunFailsCancelsQueuedAndRetries(t *testing.T) {
	h, commit, m := shardedHarness(t)
	g := h.submitGroup(commit, api.SubmitRequest{Scope: "full"}).Group
	a, b := h.lease(m[0]), h.lease(m[1])
	h.report(m[0], a, api.StateFailed, 3)

	got := h.group(g.ID)
	if got.State != api.StateRunning || got.Counts[api.StateFailed] != 1 || got.Counts[api.StateCancelled] != 2 || got.Counts[api.StateRunning] != 1 {
		t.Fatalf("queued shards cancel, the running one finishes: %+v", got.Counts)
	}
	for _, j := range got.Jobs {
		if j.State == api.StateCancelled && j.Reason == "" {
			t.Fatalf("a cancelled shard says why: %+v", j)
		}
	}
	h.fail("POST", "/v1/groups/"+g.ID+"/retry", h.admin, api.RetryRequest{Shard: shardOf(b)}, api.CodeConflict) // still running
	h.report(m[1], b, api.StatePassed, 0)
	got = h.group(g.ID)
	if got.State != api.StateFailed || got.FinishedAt == nil {
		t.Fatalf("group fails: %+v", got)
	}

	// Retry one shard, then the rest: the passed shard keeps its job.
	failed := shardOf(a)
	var retried api.Group
	h.call("POST", "/v1/groups/"+g.ID+"/retry", h.admin, api.RetryRequest{Shard: failed}, &retried)
	if retried.State != api.StateRunning || retried.Counts[api.StateQueued] != 1 || len(retried.Jobs) != 4 ||
		retried.Jobs[failed-1].ID == a.JobID || retried.Jobs[failed-1].Spec.Env[api.EnvShard] != strconv.Itoa(failed) {
		t.Fatalf("retry one shard: %+v", retried)
	}
	l := h.lease(m[0])
	if l.JobID != retried.Jobs[failed-1].ID {
		t.Fatalf("the retried shard is leased: %+v", l)
	}
	h.report(m[0], l, api.StatePassed, 0)
	h.call("POST", "/v1/groups/"+g.ID+"/retry", h.admin, api.RetryRequest{}, &retried)
	if retried.Counts[api.StateQueued] != 2 || retried.Counts[api.StatePassed] != 2 {
		t.Fatalf("retry the rest: %+v", retried.Counts)
	}
	h.fail("POST", "/v1/groups/"+g.ID+"/retry", h.admin, api.RetryRequest{Shard: 9}, api.CodeBadRequest)
	a2, b2 := h.lease(m[0]), h.lease(m[1])
	h.report(m[0], a2, api.StatePassed, 0)
	h.report(m[1], b2, api.StatePassed, 0)
	if got := h.group(g.ID); got.State != api.StatePassed {
		t.Fatalf("retried group passes: %+v", got)
	}
	h.fail("POST", "/v1/groups/"+g.ID+"/retry", h.admin, api.RetryRequest{}, api.CodeConflict)
}

// Cancelling a group cancels every shard: queued ones at once, running ones when their machine
// stops them. A submit token may cancel only its own group.
func TestShardedRunCancel(t *testing.T) {
	h, commit, m := shardedHarness(t)
	dev, other := h.token("dev", api.ScopeSubmit), h.token("other", api.ScopeSubmit)
	var res api.SubmitResult
	h.call("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "full", Commit: commit}, &res)
	g := res.Group
	a := h.lease(m[0])
	h.fail("POST", "/v1/groups/"+g.ID+"/cancel", other, api.CancelRequest{}, api.CodeForbidden)
	var cr api.CancelResult
	h.call("POST", "/v1/groups/"+g.ID+"/cancel", dev, api.CancelRequest{Reason: "stop"}, &cr)
	if len(cr.Cancelled) != 3 || len(cr.Stopping) != 1 || cr.Stopping[0] != a.JobID {
		t.Fatalf("cancel: %+v", cr)
	}
	got := h.group(g.ID)
	if got.Counts[api.StateCancelled] != 3 || got.Counts[api.StateRunning] != 1 || got.State != api.StateRunning {
		t.Fatalf("running shard stops last: %+v", got.Counts)
	}
	h.report(m[0], a, api.StateCancelled, 0)
	if got := h.group(g.ID); got.State != api.StateCancelled || got.Counts[api.StateCancelled] != 4 {
		t.Fatalf("cancelled group: %+v", got)
	}
}

// An identical submission joins the active group; a failed one does not. Handoff is refused, an
// override cannot exceed the scope's shards, and 1 is a plain job. Retrying with a request id
// answers the same group.
func TestShardedSubmitRules(t *testing.T) {
	h, commit, m := shardedHarness(t)
	first := h.submitGroup(commit, api.SubmitRequest{Scope: "full", RequestID: "r1"})
	again := h.submitGroup(commit, api.SubmitRequest{Scope: "full"})
	if !again.Joined || again.Group == nil || again.Group.ID != first.Group.ID {
		t.Fatalf("identical submission joins: %+v", again)
	}
	same := h.submitGroup(commit, api.SubmitRequest{Scope: "full", RequestID: "r1"})
	if same.Group == nil || same.Group.ID != first.Group.ID {
		t.Fatalf("request id: %+v", same)
	}
	two := h.submitGroup(commit, api.SubmitRequest{Scope: "full", Shards: 2})
	if two.Joined || two.Group.ID == first.Group.ID || two.Group.Shards != 2 || two.Group.Jobs[1].Spec.Env[api.EnvShards] != "2" {
		t.Fatalf("a different split is a different run: %+v", two)
	}
	plain := h.submitGroup(commit, api.SubmitRequest{Scope: "full", Shards: 1})
	if plain.Group != nil || plain.Job.ID == "" || plain.Job.Spec.Env[api.EnvShard] != "" || plain.Job.Spec.Cost.CPUs != 8 {
		t.Fatalf("shards 1 is one plain job: %+v", plain)
	}
	h.fail("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "full", Commit: commit, Shards: 5}, api.CodeBadRequest)
	h.fail("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "full", Commit: commit, Handoff: true}, api.CodeBadRequest)

	// A scope without shards takes an override, up to the maximum.
	adhoc := h.submitGroup(commit, api.SubmitRequest{Scope: "run", Command: "echo", Shards: 3})
	if adhoc.Group == nil || adhoc.Group.Shards != 3 || adhoc.Group.Jobs[2].Spec.Command != "echo" {
		t.Fatalf("override on a plain scope: %+v", adhoc)
	}
	h.fail("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "run", Command: "echo", Commit: commit, Shards: api.MaxShards + 1}, api.CodeBadRequest)
	h.fail("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: commit, Shards: -1}, api.CodeBadRequest)

	// A group with a failed shard is not joined: its submitter reads the failure, resubmits.
	a := h.lease(m[0])
	for a.JobID != "" && a.Spec.Env[api.EnvShards] != "4" { // the first leased job may be another group's
		h.report(m[0], a, api.StatePassed, 0)
		a = h.lease(m[0])
	}
	h.report(m[0], a, api.StateFailed, 1)
	if next := h.submitGroup(commit, api.SubmitRequest{Scope: "full"}); next.Joined || next.Group.ID == first.Group.ID {
		t.Fatalf("a failed group is not joined: %+v", next)
	}
}

// A read token sees a group's shards with their env values redacted; every shard and the group
// answer a plain job's read operations.
func TestShardedRunRedacted(t *testing.T) {
	h, commit, _ := shardedHarness(t)
	reader := h.token("viewer", api.ScopeRead)
	g := h.submitGroup(commit, api.SubmitRequest{Scope: "full", Env: map[string]string{"SECRET": "sentinel"}}).Group
	var got api.Group
	h.call("GET", "/v1/groups/"+g.ID, reader, nil, &got)
	for _, j := range got.Jobs {
		if j.Spec.Env["SECRET"] != api.Redacted || j.Spec.Env[api.EnvShard] == "" {
			t.Fatalf("read sees keys, not values: %+v", j.Spec.Env)
		}
	}
	h.fail("POST", "/v1/groups/"+g.ID+"/cancel", reader, api.CancelRequest{}, api.CodeForbidden)
	h.fail("GET", "/v1/groups/gnope", reader, nil, api.CodeNotFound)
}
