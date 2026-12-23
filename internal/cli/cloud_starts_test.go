package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client/clienttest"
)

// cloudStartsFixture is three workers (newest first) and the phase events of their jobs: one
// from a prepared disk whose job had services, one from the release image whose job had none,
// one from the stock image that has not run its command yet, and an image build's VM.
func cloudStartsFixture() ([]api.CloudWorker, []api.Event) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	at := func(s float64) *time.Time { return new(t0.Add(time.Duration(s * float64(time.Second)))) }
	// As cloud.status gives them: boot_s and first_lease_s worked out from the times.
	ws := []api.CloudWorker{
		{Name: "w-stock", Provider: "p", State: api.WorkerJoined, CreatedAt: t0, JoinedAt: at(100), FirstLeaseAt: at(101)},
		{Name: "w-bake", Provider: "p", State: api.WorkerGone, Bake: true, Warm: "demo", CreatedAt: t0, JoinedAt: at(1), FirstLeaseAt: at(2)},
		{Name: "w-release", Provider: "p", State: api.WorkerGone, Image: "img@v1", CreatedAt: t0, JoinedAt: at(50), FirstLeaseAt: at(52)},
		{Name: "w-prepared", Provider: "p", State: api.WorkerJoined, Image: "warm-demo@v1", Warm: "demo", CreatedAt: t0, JoinedAt: at(40), FirstLeaseAt: at(41)},
		{Name: "w-never", Provider: "p", State: api.WorkerGone, Image: "img@v1", CreatedAt: t0},
		{Name: "w-slow", Provider: "p", State: api.WorkerGone, Image: "warm-demo@v0", Warm: "demo", CreatedAt: t0,
			Reason: "did not join within 10m0s; prepared disk v0 of demo dropped (it may only have been slow)"},
	}
	for i, w := range ws {
		if w.JoinedAt != nil {
			ws[i].BootS, ws[i].FirstLeaseS = w.JoinedAt.Sub(t0).Seconds(), w.FirstLeaseAt.Sub(t0).Seconds()
		}
	}
	ev := func(seq int64, machine, job, phase string, s float64) api.Event {
		return api.Event{Seq: seq, Type: api.EvJobPhase, Machine: machine, JobID: job, At: *at(s), Data: map[string]any{"phase": phase}}
	}
	evs := []api.Event{ // as events.list gives the newest: any order
		ev(9, "w-prepared", "j2", api.PhaseRunning, 90), // its second job
		ev(5, "w-prepared", "j1", api.PhaseRunning, 61),
		ev(4, "w-prepared", "j1", api.PhaseServices, 51),
		ev(3, "w-prepared", "j1", api.PhaseSetup, 42),
		ev(6, "w-release", "j3", api.PhaseSetup, 53),
		ev(7, "w-release", "j3", api.PhaseRunning, 82),
		ev(8, "w-stock", "j4", api.PhaseSetup, 102),
		ev(2, "w-prepared", "j0", api.PhaseRunning, 30), // before its first lease: not its job
	}
	return ws, evs
}

// The start of each worker, in its parts, from its record and its first job's phase events.
func TestStartTimes(t *testing.T) {
	ws, evs := cloudStartsFixture()
	got := startTimes(ws, evs, 10, false)
	want := []workerStart{
		{Worker: "w-stock", Image: "stock", Job: "j4", BootS: 100, LeaseS: 1, group: "stock"},
		{Worker: "w-release", Image: "release", Job: "j3", BootS: 50, LeaseS: 2, SetupS: 30, TotalS: 82, group: "release"},
		{Worker: "w-prepared", Image: "prepared demo", Job: "j1", BootS: 40, LeaseS: 1, SetupS: 10, ServicesS: 10, TotalS: 61, group: "prepared"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("row %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	if got := startTimes(ws, evs, 1, false); len(got) != 1 || got[0].Worker != "w-stock" {
		t.Fatalf("limit 1: %+v", got)
	}
	// Only the newest events of more: a worker whose first lease is before the oldest of them
	// has no phases, rather than a later job's taken for its first.
	newer := slices.DeleteFunc(slices.Clone(evs), func(e api.Event) bool { return e.Seq <= 5 })
	got = startTimes(ws, newer, 10, true)
	if p := got[2]; p.Worker != "w-prepared" || p.Job != "" || p.SetupS != 0 || p.TotalS != 0 || p.BootS != 40 ||
		got[1].Job != "" || got[0].Job != "j4" { // the oldest event left is after the release worker's lease too, not the stock one's
		t.Fatalf("a window that misses the first job: %+v", got)
	}
	if got := startTimes(nil, nil, 10, false); got == nil {
		t.Fatal("nil rows: --json would print null")
	}
}

// pitlane cloud shows what each worker booted from; cloud starts prints the table and the
// medians by boot image, and --json the rows.
func TestCloudImageColumnAndStarts(t *testing.T) {
	f := clienttest.New()
	t.Cleanup(f.Close)
	ws, evs := cloudStartsFixture()
	f.Canned["cloud.status"] = api.CloudStatus{Enabled: true, Workers: ws}
	f.Events = evs
	ta := newTestApp(t, f)
	if code := ta.run("cloud"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb)
	}
	out := ta.out.String()
	for _, row := range [][]string{{"w-prepared", "prepared demo"}, {"w-release", "release"}, {"w-stock", "stock"}, {"w-bake", "bake", "-"},
		{"w-slow", "prepared demo", "gone"}} {
		i := strings.Index(out, row[0])
		line := out[i : i+strings.Index(out[i:], "\n")]
		for _, cell := range row[1:] {
			if !strings.Contains(line, "  "+cell+"  ") {
				t.Fatalf("row %s lacks %q: %q\n%s", row[0], cell, line, out)
			}
		}
	}
	if !strings.Contains(out, "IMAGE") || !strings.Contains(out, "  did not join within 10m0s; prepared disk v0 of demo dropped (it may only have been slow)\n") {
		t.Fatalf("no IMAGE column:\n%s", out)
	}

	ta = newTestApp(t, f)
	if code := ta.run("cloud", "starts"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb)
	}
	out = ta.out.String()
	for _, s := range []string{"w-prepared  prepared demo  40s", "median prepared (1): boot 40s, lease 1s, setup 10s, services 10s, total 1m1s",
		"median release (1): boot 50s, lease 2s, setup 30s, services -, total 1m22s", "median stock (1): boot 1m40s, lease 1s, setup -, services -, total -"} {
		if !strings.Contains(out, s) {
			t.Fatalf("lacks %q:\n%s", s, out)
		}
	}
	calls := f.CallsOf("events.list")
	if len(calls) != 1 || calls[0].Query["types"][0] != api.EvJobPhase || calls[0].Query["newest"][0] != "true" {
		t.Fatalf("events.list calls: %+v", calls)
	}

	ta = newTestApp(t, f)
	if code := ta.run("cloud", "starts", "--json", "--limit", "2"); code != 0 {
		t.Fatalf("exit %d: %s", code, ta.errb)
	}
	var rows []workerStart
	if err := json.Unmarshal([]byte(ta.out.String()), &rows); err != nil || len(rows) != 2 || rows[1].TotalS != 82 {
		t.Fatalf("json %v: %s", err, ta.out)
	}
}
