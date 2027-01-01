package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

func TestSchedulingCommands(t *testing.T) {
	f := clienttest.New()
	defer f.Close()
	f.Token = "test-token"
	ta := newTestApp(t, f)
	expect := func(code int, args ...string) string {
		t.Helper()
		ta.out.b.Reset()
		ta.errb.b.Reset()
		if got := ta.run(args...); got != code {
			t.Fatalf("%v: exit %d want %d\nstdout %s\nstderr %s", args, got, code, ta.out.String(), ta.errb.String())
		}
		return ta.out.String()
	}

	id := f.AddJob(api.Job{Project: "p", Scope: "s", Commit: sha, State: api.StateQueued, WaitReason: "held for #3",
		SchedCost: &api.Resources{CPUs: 0.5, Memory: 1 << 30}, Preemptible: true, Preemptions: 1,
		Estimate: &api.Estimate{CPUs: 0.5, Memory: 1 << 30, DurationS: 90, DurationP90: 120, Samples: 5}})
	if out := expect(0, "jobs"); !strings.Contains(out, "REASON") || !strings.Contains(out, "held for #3") {
		t.Fatalf("jobs: %s", out)
	}
	out := expect(0, "job", id)
	for _, want := range []string{"scheduled as:", "0.5 cpus, 1GiB", "estimate:", "from 5 runs", "waiting:", "held for #3", "preempted 1 times"} {
		if !strings.Contains(out, want) {
			t.Errorf("job lacks %q:\n%s", want, out)
		}
	}

	f.Canned["profiles.list"] = []api.Profile{{Project: "p", Scope: "unit", Declared: api.Resources{CPUs: 4, Memory: 8 << 30},
		Estimate: api.Estimate{CPUs: 0.8, Memory: 2 << 30, DurationS: 60, DurationP90: 75, Samples: 7}, Active: true,
		SchedCost: api.Resources{CPUs: 0.8, Memory: 2 << 30}}, {Project: "p", Scope: "new", Declared: api.Resources{CPUs: 1, Memory: 1536 << 20},
		Estimate: api.Estimate{CPUs: 0.2, Memory: 300 << 20, Samples: 2}, SchedCost: api.Resources{CPUs: 1, Memory: 1536 << 20}}}
	out = expect(0, "profiles", "--project", "p")
	if !strings.Contains(out, "unit") || !strings.Contains(out, "4 cpu / 8GiB") || !strings.Contains(out, "0.8 cpu / 2GiB") ||
		!strings.Contains(out, "1.5GiB (declared; learning needs 3 passed runs)") || !strings.Contains(out, "300MiB") {
		t.Fatalf("profiles: %s", out)
	}
	if q := f.CallsOf("profiles.list")[0].Query["project"]; len(q) != 1 || q[0] != "p" {
		t.Fatalf("project filter: %q", q)
	}

	f.Canned["settings.get"] = api.Settings{LeaseTTL: "30s", MaxAttempts: 2, CPUOvercommit: 1.25, PackWindow: 8}
	f.Canned["settings.put"] = api.Settings{}
	expect(0, "settings", "set", "--cpu-overcommit", "1", "--pack-window", "1", "--preempt-after", "0", "--backfill", "off",
		"--profile-window", "-1", "--hold-max", "5s", "--fair-halflife", "30m", "--memory-headroom", "1.5", "--starve-after", "5m",
		"--memory-limit-factor", "0", "--join-requests", "off", "--respect-host-memory", "off", "--min-free-disk", "20GiB")
	var put api.Settings
	json.Unmarshal(f.CallsOf("settings.put")[0].Body, &put)
	if put.CPUOvercommit != 1 || put.PackWindow != 1 || put.PreemptAfter != "0" || put.Backfill != "off" || put.ProfileWindow != -1 ||
		put.HoldMax != "5s" || put.FairHalflife != "30m" || put.MemoryHeadroom != 1.5 || put.LeaseTTL != "30s" || put.StarveAfter != "5m" ||
		put.MemoryLimitFactor == nil || *put.MemoryLimitFactor != 0 || put.JoinRequests != "off" || put.RespectHostMemory != "off" ||
		put.MinFreeDisk != "20GiB" {
		t.Fatalf("settings.put %+v", put)
	}
	expect(ExitUsage, "settings", "--pack-window", "2")
	expect(ExitUsage, "settings", "--join-requests", "off")
	expect(ExitUsage, "settings", "--respect-host-memory", "off")
	expect(ExitUsage, "settings", "--min-free-disk", "0")
	expect(ExitUsage, "settings", "set", "--memory-limit-factor", "lots")

	// quiet_extra: set, shown, and turned off.
	expect(0, "settings", "set", "--quiet-extra", "class=full machines=hukot,mini max=2 load1_below=8 host_free_after=10GiB")
	json.Unmarshal(f.CallsOf("settings.put")[1].Body, &put)
	if q := put.QuietExtra; q == nil || q.Class != "full" || len(q.Machines) != 2 || q.Machines[1] != "mini" || q.Max != 2 ||
		q.Load1Below != 8 || q.HostFreeAfter != "10GiB" {
		t.Fatalf("settings.put quiet_extra %+v", put.QuietExtra)
	}
	f.Canned["settings.get"] = api.Settings{QuietExtra: put.QuietExtra}
	if out := expect(0, "settings"); !strings.Contains(out, "quiet_extra:   class=full machines=hukot,mini max=2 load1_below=8 host_free_after=10GiB\n") {
		t.Fatalf("settings: %s", out)
	}
	expect(0, "settings", "set", "--quiet-extra", "off")
	put = api.Settings{}
	json.Unmarshal(f.CallsOf("settings.put")[2].Body, &put)
	if put.QuietExtra != nil {
		t.Fatalf("quiet_extra off sent %+v", put.QuietExtra)
	}
	expect(ExitUsage, "settings", "set", "--quiet-extra", "class=full max=2 load1_below=8")
	expect(ExitUsage, "settings", "set", "--quiet-extra", "class=full machines=hukot max=two load1_below=8")
	expect(ExitUsage, "settings", "--quiet-extra", "off")
}

func TestJobReason(t *testing.T) {
	at := time.Now().Add(10*time.Minute + 20*time.Second)
	if got := jobReason(api.Job{WaitReason: "behind fair share", EstimatedStart: &at}); got != "behind fair share; starts ~10m" {
		t.Fatalf("%q", got)
	}
	if got := jobReason(api.Job{WaitReason: "starts ~10m on m", EstimatedStart: &at}); got != "starts ~10m on m" {
		t.Fatalf("%q", got)
	}
}
