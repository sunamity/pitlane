package storetest

import (
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// hostSample is a Linux host sample with total and used memory in GiB.
func hostSample(totalGiB, usedGiB float64) api.HostStats {
	used, cpu := int64(usedGiB*gib), 63.0
	return api.HostStats{CPUPercent: &cpu, CPUs: 10, MemTotal: int64(totalGiB * gib), MemUsed: &used}
}

func (e *env) host(machine string) *api.HostStats {
	e.t.Helper()
	ms, err := e.s.Machines(e.ctx, org)
	e.must(err)
	for _, m := range ms {
		if m.Name == machine {
			return m.Host
		}
	}
	e.t.Fatalf("no machine %s", machine)
	return nil
}

func fired(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Host samples: machines.list shows the latest (stale after a minute), and with
// respect_host_memory a job waits while the host, other work counted, lacks its memory.
func testHostStats(t *testing.T, e *env) {
	e.project()
	m := e.join("build-box", 8, "32GiB")
	if h := e.host(m); h != nil {
		t.Fatalf("host before any sample: %+v", h)
	}
	// The agent's clock does not matter: the store stamps the sample.
	s := hostSample(16, 13) // 3 GiB available
	s.SampledAt = time.Unix(0, 0)
	e.must(e.s.SetHostStats(e.ctx, org, m, s))
	h := e.host(m)
	if h == nil || !h.SampledAt.Equal(e.clock.Now()) || h.Stale || h.CPUPercent == nil || *h.CPUPercent != 63 || h.MemTotal != 16*gib {
		t.Fatalf("host: %+v", h)
	}

	j := e.submit("unit") // 2 cpus / 4 GiB: the budget has room, the host does not
	if l := e.claim(m); l != nil {
		t.Fatalf("claimed %s on a host with 3 GiB available", l.JobID)
	}
	if got := e.shown(j.ID); got.WaitReason != "host of build-box has 3GiB free, job needs 4GiB" || got.EstimatedStart != nil {
		t.Fatalf("wait: %q %v", got.WaitReason, got.EstimatedStart)
	}

	// Less room, or a little more, is no scheduling change; a lot more is.
	ch := e.s.SchedChanges()
	e.must(e.s.SetHostStats(e.ctx, org, m, hostSample(16, 13.5)))
	e.must(e.s.SetHostStats(e.ctx, org, m, hostSample(16, 13.4)))
	if fired(ch) {
		t.Fatal("a sample with about the same room is a scheduling change")
	}
	e.must(e.s.SetHostStats(e.ctx, org, m, hostSample(16, 10))) // 6 GiB available
	if !fired(ch) {
		t.Fatal("a sample with more room is no scheduling change")
	}
	l := e.claim(m)
	if l == nil || l.JobID != j.ID {
		t.Fatalf("claim after the host freed memory: %+v", l)
	}

	// The running job holds 4 GiB and uses none of it yet: the host's 6 GiB leave 2 for another.
	j2 := e.submit("unit")
	if l := e.claim(m); l != nil {
		t.Fatalf("claimed %s: the running job may still grow into 4 GiB", l.JobID)
	}
	// Measured at 3.5 GiB (in the host's sample now): 6 - 0.5 leaves 5.5. A heartbeat below
	// what the job holds is no scheduling change, yet the decision sees it.
	if _, err := e.s.AppendLog(e.ctx, org, m, l.JobID, l.LeaseID, 0, nil, 7*gib/2, ""); err != nil {
		t.Fatal(err)
	}
	l2 := e.claim(m)
	if l2 == nil || l2.JobID != j2.ID {
		t.Fatalf("claim after the running job's memory was measured: %+v", l2)
	}

	// respect_host_memory off: the budget alone.
	e.must(e.s.SetHostStats(e.ctx, org, m, hostSample(16, 16)))
	j3 := e.submit("unit")
	if l := e.claim(m); l != nil {
		t.Fatalf("claimed %s on a full host", l.JobID)
	}
	e.settings(func(s *api.Settings) { s.RespectHostMemory = "off" })
	if l := e.claim(m); l == nil || l.JobID != j3.ID {
		t.Fatalf("respect_host_memory off: %+v", l)
	}
	e.settings(func(s *api.Settings) { s.RespectHostMemory = "on" })

	// A sample older than a minute is stale: shown as such, and it holds nothing back. The
	// claim that saw it holding a job back rechecks when it goes stale.
	j4 := e.submit("unit")
	c, err := e.s.Claim(e.ctx, org, m)
	e.must(err)
	if c.Lease != nil || c.Recheck.IsZero() || c.Recheck.After(e.clock.Now().Add(api.HostStatsStale)) {
		t.Fatalf("claim on a full host: lease %+v, recheck %s", c.Lease, c.Recheck)
	}
	e.clock.Advance(api.HostStatsStale)
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{}))
	if h := e.host(m); h == nil || !h.Stale {
		t.Fatalf("a minute later: %+v", h)
	}
	if l := e.claim(m); l == nil || l.JobID != j4.ID {
		t.Fatalf("claim with a stale sample: %+v", l)
	}

	// Removing the machine forgets its sample.
	e.must(e.s.RemoveMachine(e.ctx, org, m, "admin"))
	m = e.join("build-box", 8, "32GiB")
	if h := e.host(m); h != nil {
		t.Fatalf("host of a removed machine: %+v", h)
	}
}

// A machine whose owner pauses it hands its job back without spending an attempt, counts
// offline to the scheduler while its sample says so, and wakes it when the owner resumes.
func testOwnerAvailability(t *testing.T, e *env) {
	e.project()
	e.settings(func(s *api.Settings) { s.MaxAttempts = 1 })
	m := e.join("laptop", 4, "8GiB")
	j := e.submit("unit")
	for i := range 3 { // more often than max_attempts allows
		l := e.claim(m)
		if l == nil || l.JobID != j.ID {
			t.Fatalf("claim %d: %+v", i, l)
		}
		e.must(e.s.Report(e.ctx, org, m, j.ID, l.LeaseID, api.Report{State: api.StateYielded, Reason: "owner"}))
		if got := e.job(j.ID); got.State != api.StateQueued {
			t.Fatalf("yield %d: %s", i, got.State)
		}
	}
	if !strings.Contains(e.log(j.ID), "for its owner") {
		t.Fatalf("log: %s", e.log(j.ID))
	}

	// Away: offline to the scheduler.
	away := hostSample(16, 4)
	away.Availability = &api.Availability{State: "paused"}
	e.must(e.s.SetHostStats(e.ctx, org, m, away))
	if got := e.shown(j.ID); got.WaitReason != "no machine online" {
		t.Fatalf("away: %q", got.WaitReason)
	}
	if l := e.claim(m); l != nil { // a lease poll that was open when the owner paused it
		t.Fatalf("claimed %s on a machine its owner paused", l.JobID)
	}
	ch := e.s.SchedChanges()
	e.must(e.s.SetHostStats(e.ctx, org, m, hostSample(16, 4)))
	if !fired(ch) {
		t.Fatal("the owner resuming is no scheduling change")
	}
	if got := e.shown(j.ID); got.WaitReason == "no machine online" {
		t.Fatalf("resumed: %q", got.WaitReason)
	}

	// A cancel requested meanwhile wins over the yield.
	l := e.claim(m)
	_, err := e.s.Cancel(e.ctx, org, j.ID, "", "ops", false)
	e.must(err)
	e.must(e.s.Report(e.ctx, org, m, j.ID, l.LeaseID, api.Report{State: api.StateYielded}))
	if got := e.job(j.ID); got.State != api.StateCancelled {
		t.Fatalf("cancel wins: %s", got.State)
	}
}
