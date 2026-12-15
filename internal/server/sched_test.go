package server

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

func TestProfilesEndpoint(t *testing.T) {
	h := newHarness(t)
	dev := h.token("dev", api.ScopeSubmit)
	var ps []api.Profile
	h.call("GET", "/v1/profiles?project=demo", dev, nil, &ps)
	if ps == nil || len(ps) != 0 {
		t.Fatalf("profiles: %#v", ps)
	}
	var doc api.Doctor
	h.call("GET", "/v1/doctor", dev, nil, &doc)
	found := false
	for _, c := range doc.Checks {
		if c.Name == "costs" {
			found = c.OK && !c.Warn
		}
	}
	if !found {
		t.Fatalf("doctor costs check: %+v", doc.Checks)
	}
}

func TestCostCheck(t *testing.T) {
	ok := api.Profile{Project: "demo", Scope: "unit", Declared: api.Resources{CPUs: 2, Memory: 4 << 30},
		Estimate: api.Estimate{CPUs: 1.5, Memory: 3 << 30, Samples: 5}, Active: true}
	padded := api.Profile{Project: "demo", Scope: "full", Declared: api.Resources{CPUs: 8, Memory: 32 << 30},
		Estimate: api.Estimate{CPUs: 1, Memory: 4 << 30, Samples: 5}, Active: true}
	young := padded
	young.Scope, young.Estimate.Samples, young.Active = "new", 2, false
	if c := costCheck([]api.Profile{ok, young}); !c.OK || c.Warn {
		t.Fatalf("no warning: %+v", c)
	}
	c := costCheck([]api.Profile{ok, padded, padded})
	if !c.OK || !c.Warn || c.Next != "lower cost in project config" || !strings.Contains(c.Detail, "demo/full declares 8 cpus") ||
		!strings.Contains(c.Detail, "1 more") {
		t.Fatalf("warning: %+v", c)
	}
}

// A claim that holds a job back names a recheck time; the long poll checks again then even if
// nothing changes.
func TestPollRecheck(t *testing.T) {
	h := newHarness(t)
	calls := 0
	start := time.Now()
	err := h.srv.pollUntil(context.Background(), 5*time.Second, h.srv.store.SchedChanges, func() (bool, time.Time, error) {
		calls++
		return calls == 2, time.Now().Add(50 * time.Millisecond), nil
	})
	if err != nil || calls != 2 || time.Since(start) > 2*time.Second {
		t.Fatalf("calls %d after %s: %v", calls, time.Since(start), err)
	}
}

// jobs.get, jobs.list and jobs.wait show the scheduler's view; the plain store read does not.
// A lease poll is woken by a scheduling change (a submit), not by log bytes, and its machine's
// heartbeat carries the memory its job uses.
func TestExplainedJobsAndLeaseWake(t *testing.T) {
	h := newHarness(t)
	h.applyDemo()
	_, mtok := h.joinMachine("worker")
	src := gittest.New(t)
	c1 := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})

	big := api.SubmitRequest{Project: "demo", Scope: "run", Commit: c1, Command: "make big"}
	var sub api.SubmitResult
	h.call("POST", "/v1/jobs", h.admin, big, &sub)
	plain, err := h.srv.store.Job(context.Background(), api.DefaultOrg, sub.Job.ID)
	if err != nil || plain.WaitReason != "" {
		t.Fatalf("a plain read is not annotated: %+v %v", plain, err)
	}
	var got api.Job
	h.call("GET", "/v1/jobs/"+sub.Job.ID, h.admin, nil, &got)
	if got.WaitReason == "" || got.SchedCost == nil {
		t.Fatalf("jobs.get explains: %+v", got)
	}
	var list []api.Job
	h.call("GET", "/v1/jobs?state=queued", h.admin, nil, &list)
	if len(list) != 1 || list[0].WaitReason == "" {
		t.Fatalf("jobs.list explains: %+v", list)
	}
	h.call("GET", "/v1/jobs/"+sub.Job.ID+"/wait?wait_ms=10", h.admin, nil, &got)
	if got.State != api.StateQueued || got.WaitReason == "" {
		t.Fatalf("jobs.wait returns the explained job: %+v", got)
	}

	var l api.Lease
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 1000, Running: []string{}}, &l)
	if l.JobID != sub.Job.ID {
		t.Fatalf("lease: %+v", l)
	}
	// A second poll waits; log bytes do not answer it, a new job does.
	type result struct {
		l    api.Lease
		took time.Duration
	}
	done := make(chan result, 1)
	go func() {
		var l2 api.Lease
		start := time.Now()
		h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 5000,
			Running: []string{l.JobID}}, &l2)
		done <- result{l2, time.Since(start)}
	}()
	for !h.srv.isWaiting(api.DefaultOrg, "worker") {
		time.Sleep(5 * time.Millisecond)
	}
	var reply api.LogReply
	h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/log?lease="+l.LeaseID+"&offset=0&mem=1048576", mtok, []byte("hello\n"), &reply)
	select {
	case r := <-done:
		t.Fatalf("log bytes answered the lease poll: %+v", r)
	case <-time.After(200 * time.Millisecond):
	}
	h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c1}, &sub)
	select {
	case r := <-done:
		if r.l.JobID != sub.Job.ID {
			t.Fatalf("lease after the submit: %+v", r.l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the submit did not wake the lease poll")
	}
}

// A heartbeat's phase is the running job's phase, with one job.phase event per change; the
// next lease starts without one. An unknown phase is refused.
func TestHeartbeatPhase(t *testing.T) {
	h := newHarness(t)
	h.applyDemo()
	_, mtok := h.joinMachine("worker")
	src := gittest.New(t)
	c1 := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	var sub api.SubmitResult
	h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c1}, &sub)
	var l api.Lease
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 1000, Running: []string{}}, &l)
	if l.JobID != sub.Job.ID || l.Org != api.DefaultOrg {
		t.Fatalf("lease: %+v", l)
	}
	logPath := "/v1/jobs/" + l.JobID + "/attempt/log?lease=" + l.LeaseID + "&offset=0"
	var got api.Job
	h.call("GET", "/v1/jobs/"+l.JobID, h.admin, nil, &got)
	if got.Phase != "" {
		t.Fatalf("phase before any heartbeat: %q", got.Phase)
	}
	for _, p := range []string{api.PhaseSetup, api.PhaseSetup, api.PhaseServices} {
		h.call("POST", logPath+"&phase="+p, mtok, []byte{}, &api.LogReply{})
	}
	h.call("GET", "/v1/jobs/"+l.JobID, h.admin, nil, &got)
	if got.Phase != api.PhaseServices {
		t.Fatalf("phase %q, want services", got.Phase)
	}
	var evs []api.Event
	h.call("GET", "/v1/events/list?job="+l.JobID+"&limit=50", h.admin, nil, &evs)
	var phases []string
	for _, e := range evs {
		if e.Type == api.EvJobPhase {
			phases = append(phases, fmt.Sprint(e.Data["phase"]))
		}
	}
	if strings.Join(phases, ",") != "setup,services" {
		t.Errorf("job.phase events %v: one per change", phases)
	}
	h.fail("POST", logPath+"&phase=sleeping", mtok, []byte{}, api.CodeBadRequest)
	h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, mtok, api.Report{State: api.StatePassed, ExitCode: new(int)}, nil)
	got = api.Job{}
	h.call("GET", "/v1/jobs/"+l.JobID, h.admin, nil, &got)
	if got.State != api.StatePassed || got.Phase != "" {
		t.Errorf("finished job: state %s phase %q", got.State, got.Phase)
	}
}

// machine.stats: a machine reports its host; machines.list shows the latest, within bounds.
// Only the machine's own token may, and a negative number is refused.
func TestMachineStats(t *testing.T) {
	h := newHarness(t)
	name, mtok := h.joinMachine("build-box")
	cpu, used, load := 140.0, int64(20<<30), 6.5
	// The disk jobs fill (the VM's) has 20 GiB, under twice the 15 GiB floor; the Mac's own
	// reports more free than it has.
	free, hostFree := int64(20<<30), int64(900<<30)
	var reply api.StatsReply
	h.call("POST", "/v1/machine/stats", mtok, api.HostStats{CPUPercent: &cpu, CPUs: 10, Load1: &load, MemTotal: 16 << 30, MemUsed: &used,
		DiskTotal: 60 << 30, DiskFree: &free, HostDiskTotal: 500 << 30, HostDiskFree: &hostFree}, &reply)
	if reply.MinFreeDisk != 15<<30 || reply.Budget != nil {
		t.Fatalf("stats reply: %+v", reply)
	}
	var ms []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	if len(ms) != 1 || ms[0].Name != name || ms[0].Host == nil {
		t.Fatalf("machines: %+v", ms)
	}
	got := ms[0].Host
	if *got.CPUPercent != 100 || *got.MemUsed != 16<<30 || *got.Load1 != 6.5 || got.CPUs != 10 || got.Stale || got.SampledAt.IsZero() {
		t.Fatalf("host: %+v", got)
	}
	if got.DiskTotal != 60<<30 || *got.DiskFree != 20<<30 || got.HostDiskTotal != 500<<30 || *got.HostDiskFree != 500<<30 {
		t.Fatalf("disks: %+v", got)
	}
	if ms[0].MinFreeDisk != 15<<30 || ms[0].DiskState != api.DiskLow {
		t.Fatalf("disk state: %d %q", ms[0].MinFreeDisk, ms[0].DiskState)
	}
	// min_free_disk 0: nothing to tell the machine (a 204), no disk state.
	var set api.Settings
	h.call("GET", "/v1/settings", h.admin, nil, &set)
	set.MinFreeDisk = "0"
	h.call("PUT", "/v1/settings", h.admin, set, &set)
	h.call("POST", "/v1/machine/stats", mtok, api.HostStats{DiskTotal: 60 << 30, DiskFree: &free}, nil)
	ms = nil
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	if ms[0].MinFreeDisk != 0 || ms[0].DiskState != "" {
		t.Fatalf("no floor: %d %q", ms[0].MinFreeDisk, ms[0].DiskState)
	}
	neg, negDisk := -1.0, int64(-1)
	h.fail("POST", "/v1/machine/stats", mtok, api.HostStats{Load5: &neg}, api.CodeBadRequest)
	h.fail("POST", "/v1/machine/stats", mtok, api.HostStats{HostDiskFree: &negDisk}, api.CodeBadRequest)
	h.fail("POST", "/v1/machine/stats", h.admin, api.HostStats{}, api.CodeForbidden)
}

// machines.set_budget: an admin sets a machine's budget on the server; machine.stats hands it to
// the machine, machine.self and machines.list show it with the machine's own, and reset ends it.
func TestMachineSetBudget(t *testing.T) {
	h := newHarness(t)
	name, mtok := h.joinMachine("build-box")
	path := "/v1/machines/" + name + "/budget"
	set, own := api.Budget{CPUs: 2, Memory: "4GiB"}, api.Budget{CPUs: 4, Memory: "8GiB"}
	h.fail("POST", path, h.token("ops", "operate"), api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{CPUs: 2, Memory: "4GiB"}}, api.CodeForbidden)
	h.fail("POST", path, mtok, api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{CPUs: 2, Memory: "4GiB"}}, api.CodeForbidden)
	h.fail("POST", path, h.admin, api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{CPUs: 2}}, api.CodeBadRequest)
	h.fail("POST", path, h.admin, api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{CPUs: 2, Memory: "4GiB"}, Reset: true}, api.CodeBadRequest)
	h.fail("POST", "/v1/machines/ghost/budget", h.admin, api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{CPUs: 2, Memory: "4GiB"}}, api.CodeNotFound)

	var reply api.StatsReply
	h.call("POST", "/v1/machine/stats", mtok, api.HostStats{}, &reply) // none set: min_free_disk only
	if reply.Budget != nil || reply.MinFreeDisk == 0 {
		t.Fatalf("stats reply: %+v", reply)
	}
	var m api.Machine
	h.call("POST", path, h.admin, api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{CPUs: 2, Memory: "4GiB"}}, &m)
	if m.Budget != set || m.BudgetOverride == nil || *m.BudgetOverride != set || *m.MachineBudget != own {
		t.Fatalf("set: %+v", m)
	}
	h.call("POST", "/v1/machine/stats", mtok, api.HostStats{}, &reply)
	if reply.Budget == nil || *reply.Budget != set {
		t.Fatalf("stats reply: %+v", reply)
	}
	var self api.Machine
	h.call("GET", "/v1/machine", mtok, nil, &self)
	if self.Budget != set || self.BudgetOverride == nil || *self.MachineBudget != own {
		t.Fatalf("machine.self: %+v", self)
	}

	// More than the host has by its latest sample: set, with warnings.
	used := int64(2 << 30)
	h.call("POST", "/v1/machine/stats", mtok, api.HostStats{CPUs: 10, MemTotal: 16 << 30, MemUsed: &used}, &reply)
	var res api.BudgetResult
	h.call("POST", path, h.admin, api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{CPUs: 12, Memory: "32GiB"}}, &res)
	if len(res.Warnings) != 2 || !strings.Contains(res.Warnings[0], "12 cpus is more than the host has (10)") ||
		!strings.Contains(res.Warnings[1], "32GiB is more than the host has (16GiB)") {
		t.Fatalf("warnings: %q", res.Warnings)
	}
	// This machine's agent never said it applies a budget set on the server: no more than its own.
	if res.Budget != own || *res.BudgetOverride != (api.Budget{CPUs: 12, Memory: "32GiB"}) || res.ServerBudget {
		t.Fatalf("older agent: %+v", res.Machine)
	}
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: own.Report(), WaitMs: 0, Running: []string{}, ServerBudget: true}, nil)
	h.call("GET", "/v1/machine", mtok, nil, &self)
	if !self.ServerBudget || self.Budget != (api.Budget{CPUs: 12, Memory: "32GiB"}) {
		t.Fatalf("an agent that applies it: %+v", self)
	}
	res = api.BudgetResult{}
	h.call("POST", path, h.admin, api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{CPUs: 8, Memory: "16GiB"}}, &res)
	if len(res.Warnings) != 0 {
		t.Fatalf("within the host: %q", res.Warnings)
	}

	var reset api.Machine
	h.call("POST", path, h.admin, api.BudgetRequest{Reset: true}, &reset)
	if reset.Budget != own || reset.BudgetOverride != nil {
		t.Fatalf("reset: %+v", reset)
	}
	reply = api.StatsReply{}
	h.call("POST", "/v1/machine/stats", mtok, api.HostStats{}, &reply)
	if reply.Budget != nil {
		t.Fatalf("stats reply after reset: %+v", reply)
	}
	var ms []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	if len(ms) != 1 || ms[0].Budget != own || ms[0].BudgetOverride != nil {
		t.Fatalf("machines: %+v", ms)
	}
}

func TestMachineJobOverrides(t *testing.T) {
	h := newHarness(t)
	name, mtok := h.joinMachine("m1")
	path := "/v1/machines/" + name + "/budget"
	h.fail("POST", path, h.admin, api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{Jobs: new(-1)}}, api.CodeBadRequest)
	h.fail("POST", path, h.admin, api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{Jobs: new(1)}, Reset: true}, api.CodeBadRequest)
	h.fail("POST", path, h.admin, api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{Jobs: new(1), CPUs: 2}}, api.CodeBadRequest)
	own := api.Budget{CPUs: 4, Memory: "8GiB", Jobs: 1}
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: own.Report(), ServerBudget: true}, nil)
	for _, tc := range []struct {
		req  api.BudgetRequest
		want api.Budget
	}{
		{api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{Jobs: new(2)}}, api.Budget{Jobs: 2}},
		{api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{CPUs: 3, Memory: "6GiB"}}, api.Budget{CPUs: 3, Memory: "6GiB", Jobs: 2}},
		{api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{Jobs: new(0)}}, api.Budget{CPUs: 3, Memory: "6GiB"}},
		{api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{Jobs: new(3)}}, api.Budget{CPUs: 3, Memory: "6GiB", Jobs: 3}},
		{api.BudgetRequest{BudgetUpdate: api.BudgetUpdate{CPUs: 2, Memory: "4GiB", Jobs: new(4)}}, api.Budget{CPUs: 2, Memory: "4GiB", Jobs: 4}},
	} {
		var m api.Machine
		h.call("POST", path, h.admin, tc.req, &m)
		if m.BudgetOverride == nil || *m.BudgetOverride != tc.want || *m.MachineBudget != own || m.Budget != own.WithOverride(tc.want) {
			t.Fatalf("set %+v: %+v", tc.req, m)
		}
		var reply api.StatsReply
		h.call("POST", "/v1/machine/stats", mtok, api.HostStats{}, &reply)
		if reply.Budget == nil || *reply.Budget != tc.want {
			t.Fatalf("stats: %+v", reply.Budget)
		}
	}
	var reset api.Machine
	h.call("POST", path, h.admin, api.BudgetRequest{Reset: true}, &reset)
	if reset.Budget != own || reset.BudgetOverride != nil {
		t.Fatalf("reset: %+v", reset)
	}
	h.call("POST", path, h.admin, map[string]int{"jobs": 2}, &api.Machine{})
	var cleared api.Machine
	h.call("POST", path, h.admin, map[string]int{"jobs": 0}, &cleared)
	if cleared.BudgetOverride != nil || cleared.Budget != own {
		t.Fatalf("clearing the only override: %+v", cleared)
	}
}
