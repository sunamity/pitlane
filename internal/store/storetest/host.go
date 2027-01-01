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
	c, err := e.s.Claim(e.ctx, org, m, "")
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
	// An upgrading machine that cannot run the job on its release hands it back the same way.
	l0 := e.claim(m)
	e.must(e.s.Report(e.ctx, org, m, j.ID, l0.LeaseID, api.Report{State: api.StateYielded, Reason: api.YieldUpgrade}))
	if got := e.job(j.ID); got.State != api.StateQueued || !strings.Contains(e.log(j.ID), "the machine is upgrading") {
		t.Fatalf("upgrade yield: %s\n%s", got.State, e.log(j.ID))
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

// diskSample is a host sample whose disk for jobs has freeGiB free of 60 GiB.
func diskSample(freeGiB float64) api.HostStats {
	h := hostSample(64, 8)
	free := int64(freeGiB * gib)
	h.DiskTotal, h.DiskFree = 60*gib, &free
	return h
}

func (e *env) machineNamed(name string) api.Machine {
	e.t.Helper()
	ms, err := e.s.Machines(e.ctx, org)
	e.must(err)
	for _, m := range ms {
		if m.Name == name {
			return m
		}
	}
	e.t.Fatalf("no machine %s", name)
	return api.Machine{}
}

// Disk: a machine whose fresh sample shows less free disk for jobs than min_free_disk takes no
// new jobs (if_idle does not count it either), and a job only it could run says why. It is told
// once when it drops below the floor and once when it has room again, the floor plus a margin
// later; a stale or missing measurement, or no floor, never holds it back.
func testHostDisk(t *testing.T, e *env) {
	e.project()
	m := e.join("mac", 8, "32GiB")
	e.must(e.s.SetHostStats(e.ctx, org, m, diskSample(4)))
	j := e.submit("unit")
	if l := e.claim(m); l != nil {
		t.Fatalf("claimed %s with 4 GiB free disk", l.JobID)
	}
	if got := e.shown(j.ID).WaitReason; got != m+" has 4GiB free disk, needs 15GiB" {
		t.Fatalf("wait reason: %q", got)
	}
	if got := e.machineNamed(m); got.DiskState != api.DiskCritical || got.MinFreeDisk != 15*gib {
		t.Fatalf("machine: %q %d", got.DiskState, got.MinFreeDisk)
	}
	e.setWaiting(m)
	if _, err := e.submitErr("unit", handoff, ifIdle); !api.IsCode(err, api.CodeNoIdleMachine) {
		t.Fatalf("if_idle on a machine low on disk: %v", err)
	}
	e.setWaiting()
	low := e.events(api.EvMachineDiskLow)
	if len(low) != 1 || low[0].Machine != m || low[0].Data["min_free_disk"] == nil || low[0].Data["disk_free"] == nil {
		t.Fatalf("disk_low events: %+v", low)
	}

	// Above the floor it takes jobs again, but has room only past the margin: no event yet,
	// and none for dipping below again meanwhile.
	ch := e.s.SchedChanges()
	e.must(e.s.SetHostStats(e.ctx, org, m, diskSample(15.5)))
	if !fired(ch) {
		t.Fatal("room on the disk is no scheduling change")
	}
	if got := e.machineNamed(m); got.DiskState != api.DiskLow {
		t.Fatalf("below twice the floor: %q", got.DiskState)
	}
	if l := e.claim(m); l == nil || l.JobID != j.ID {
		t.Fatalf("claim above the floor: %+v", l)
	}
	e.must(e.s.SetHostStats(e.ctx, org, m, diskSample(14.5)))
	e.must(e.s.SetHostStats(e.ctx, org, m, diskSample(15.5)))
	if n, ok := len(e.events(api.EvMachineDiskLow)), len(e.events(api.EvMachineDiskOK)); n != 1 || ok != 0 {
		t.Fatalf("within the margin: %d disk_low, %d disk_ok", n, ok)
	}
	e.must(e.s.SetHostStats(e.ctx, org, m, diskSample(16.5)))
	if okEvs := e.events(api.EvMachineDiskOK); len(okEvs) != 1 || okEvs[0].Machine != m {
		t.Fatalf("disk_ok events: %+v", okEvs)
	}
	if got := e.machineNamed(m); got.DiskState != api.DiskLow {
		t.Fatalf("16.5 GiB: %q", got.DiskState)
	}
	e.must(e.s.SetHostStats(e.ctx, org, m, diskSample(40)))
	if got := e.machineNamed(m); got.DiskState != "" {
		t.Fatalf("room: %q", got.DiskState)
	}

	// A stale sample holds nothing back, nor one without a disk measurement.
	e.must(e.s.SetHostStats(e.ctx, org, m, diskSample(1)))
	if n := len(e.events(api.EvMachineDiskLow)); n != 2 {
		t.Fatalf("dropped again: %d disk_low events", n)
	}
	j2 := e.submit("unit")
	if l := e.claim(m); l != nil {
		t.Fatalf("claimed %s with 1 GiB free disk", l.JobID)
	}
	e.clock.Advance(api.HostStatsStale)
	if got := e.machineNamed(m); got.DiskState != "" {
		t.Fatalf("stale: %q", got.DiskState)
	}
	if l := e.claim(m); l == nil || l.JobID != j2.ID {
		t.Fatalf("claim with a stale sample: %+v", l)
	}
	e.must(e.s.SetHostStats(e.ctx, org, m, hostSample(64, 8)))
	j3 := e.submit("unit")
	if l := e.claim(m); l == nil || l.JobID != j3.ID {
		t.Fatalf("claim without a disk measurement: %+v", l)
	}

	// No floor: nothing is low, and a machine that was has room.
	e.must(e.s.SetHostStats(e.ctx, org, m, diskSample(1)))
	e.settings(func(s *api.Settings) { s.MinFreeDisk = "0" })
	e.must(e.s.SetHostStats(e.ctx, org, m, diskSample(1)))
	if n := len(e.events(api.EvMachineDiskOK)); n != 2 {
		t.Fatalf("floor off: %d disk_ok events", n)
	}
	j4 := e.submit("unit")
	if l := e.claim(m); l == nil || l.JobID != j4.ID {
		t.Fatalf("claim without a floor: %+v", l)
	}
	if got := e.machineNamed(m); got.DiskState != "" || got.MinFreeDisk != 0 {
		t.Fatalf("no floor: %q %d", got.DiskState, got.MinFreeDisk)
	}
}

// quiet_extra: with full=1, hukot takes a second full only while its fresh host sample is quiet
// (load and memory), never a third; a sample that makes it quiet wakes the lease polls. It reads
// the host whether respect_host_memory is on or off.
func testQuietExtra(t *testing.T, e *env) {
	e.project()
	_, err := e.s.PutSettings(e.ctx, org, api.Settings{Limits: map[string]int{"full": 1},
		QuietExtra: &api.QuietExtra{Class: "full", Machines: []string{"hukot"}, Max: 1, Load1Below: 8}}, "admin")
	e.wantCode(err, api.CodeBadRequest) // max must allow an extra
	e.settings(func(s *api.Settings) {
		s.Limits = map[string]int{"full": 1}
		s.RespectHostMemory = "off"
		s.QuietExtra = &api.QuietExtra{Class: "full", Machines: []string{"hukot"}, Max: 2, Load1Below: 8, HostFreeAfter: "10GiB"}
	})
	got, err := e.s.Settings(e.ctx, org)
	e.must(err)
	if q := got.QuietExtra; q == nil || q.Max != 2 || q.HostFreeAfter != "10GiB" || q.Machines[0] != "hukot" {
		t.Fatalf("stored quiet_extra: %+v", q)
	}
	m := e.join("hukot", 32, "64GiB")
	sample := func(load float64) api.HostStats {
		h := hostSample(64, 20) // 44 GiB available; the running full may take 8 more: 36, 28 after another
		h.Load1 = &load
		return h
	}
	f1, f2, f3 := e.submit("full"), e.submit("full"), e.submit("full")
	if l := e.claim(m); l == nil || l.JobID != f1.ID {
		t.Fatalf("first full, no sample needed: %+v", l)
	}
	if l := e.claim(m); l != nil {
		t.Fatalf("claimed %s without a host sample", l.JobID)
	}
	if got := e.shown(f2.ID); got.WaitReason != "hukot runs 1 full and has no recent host stats" {
		t.Fatalf("no sample: %q", got.WaitReason)
	}
	e.must(e.s.SetHostStats(e.ctx, org, m, sample(12)))
	if l := e.claim(m); l != nil {
		t.Fatalf("claimed %s on a loaded host", l.JobID)
	}
	if got := e.shown(f2.ID); got.WaitReason != "hukot runs 1 full and its host is not quiet (load 12.0)" {
		t.Fatalf("loaded: %q", got.WaitReason)
	}
	ch := e.s.SchedChanges()
	e.must(e.s.SetHostStats(e.ctx, org, m, sample(9)))
	if fired(ch) {
		t.Fatal("a sample still loaded is a scheduling change")
	}
	e.must(e.s.SetHostStats(e.ctx, org, m, sample(3)))
	if !fired(ch) {
		t.Fatal("a sample that makes the host quiet is no scheduling change")
	}
	if l := e.claim(m); l == nil || l.JobID != f2.ID {
		t.Fatalf("second full on a quiet host: %+v", l)
	}
	if l := e.claim(m); l != nil {
		t.Fatalf("claimed %s as a third full", l.JobID)
	}
	if got := e.shown(f3.ID); got.WaitReason != "hukot runs 2 full, the most quiet_extra allows" {
		t.Fatalf("third: %q", got.WaitReason)
	}
}
