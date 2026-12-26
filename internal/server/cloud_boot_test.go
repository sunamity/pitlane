package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
	"github.com/sunamity/pitlane/internal/cloud/cloudtest"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

const (
	warmRelease = "v1.2.3"
	relImage    = "img@" + warmRelease // the fake's release image
)

// newBootHarness is a release server whose provider fake1 has the release image baked, with cfg
// (as newCloudHarness takes it) and warm_boot on for every provider.
func newBootHarness(t *testing.T, cfg api.CloudConfig) *cloudHarness {
	h := newCloudHarness(t, cfg)
	h.setWarmBoot(true)
	h.releaseServer()
	h.bakeWhileOff()
	return h
}

// setWarmBoot sets warm_boot of every provider, as cloud.config_put.
func (h *cloudHarness) setWarmBoot(on bool) {
	h.t.Helper()
	var c api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &c)
	for i := range c.Providers {
		c.Providers[i].WarmBoot = on
	}
	h.call("PUT", "/v1/cloud/config", h.admin, c, &api.CloudConfig{})
}

// warmVersion is a version label built with release at minute m of a day.
func warmVersion(release string, m int) string {
	return cloud.WarmVersion(release, "0123456789abcdef", time.Date(2026, 12, 20, 10, m, 0, 0, time.UTC))
}

// prepared is a version of project's prepared disk as the fake names it.
func prepared(project, version string, ready bool) cloud.WarmImage {
	return cloud.WarmImage{Ref: "warm-" + project + "@" + version, Version: version, Ready: ready}
}

func (h *cloudHarness) seedWarm(project string, vs ...cloud.WarmImage) {
	h.fake.SeedWarm(cloud.WarmKey(api.DefaultOrg, project), vs...)
}

// submitTo applies project, with a warm block when warm, and submits n jobs of its scope unit.
func (h *cloudHarness) submitTo(project string, n int, warm bool) {
	h.t.Helper()
	cost := api.Cost{CPUs: 1, Memory: "1GiB"}
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Scopes: map[string]api.ScopeSpec{
		"unit": {Command: "make unit", Cost: cost}, "warm": {Command: "make warm", Cost: cost}}}
	if warm {
		spec.Warm = &api.WarmSpec{Scope: "warm"}
	}
	h.call("POST", "/v1/projects/"+project+"/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	src := gittest.New(h.t)
	commit := src.Commit()
	h.call("POST", "/v1/projects/"+project+"/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	for range n {
		never := ""
		h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: project, Scope: "unit", Commit: commit, DedupeKey: &never}, &api.SubmitResult{})
	}
}

func (h *cloudHarness) events(typ string) []api.Event {
	h.t.Helper()
	var evs []api.Event
	h.call("GET", "/v1/events/list?types="+typ, h.admin, nil, &evs)
	return evs
}

// A worker for a project with a warm block boots from the newest ready version of its prepared
// disk built with the server's release, with the boot script that only joins; its record, the
// status JSON and the started event say so. The listing is kept for the next.
func TestCloudWarmBoot(t *testing.T) {
	h := newBootHarness(t, api.CloudConfig{})
	newest := prepared("demo", warmVersion(warmRelease, 30), true)
	h.seedWarm("demo",
		prepared("demo", warmVersion(warmRelease, 10), true),
		newest,
		prepared("demo", warmVersion(warmRelease, 20), true),               // listed later, built earlier
		prepared("demo", warmVersion(warmRelease, 40), false),              // still being made
		prepared("demo", warmVersion("v1.2.2", 50), true),                  // another release's
		cloud.WarmImage{Ref: "warm-demo@odd", Version: "odd", Ready: true}, // no version label of ours
	)
	h.submitTo("demo", 1, true)
	st := h.tick()
	ws := live(st)
	if len(ws) != 1 || ws[0].Image != newest.Ref || ws[0].Warm != "demo" || ws[0].BootImage() != "prepared demo" {
		t.Fatalf("worker: %+v (decision %q, notes %q)", ws, st.Decision, st.Notes)
	}
	script, image := h.fake.Script(ws[0].Name)
	if image != newest.Ref || strings.Contains(script, "install.sh") || !strings.Contains(script, "/usr/local/bin/pitlane machine join") {
		t.Fatalf("booted from %q with:\n%s", image, script)
	}
	evs := h.events(api.EvCloudWorkerStarted)
	if len(evs) != 1 || evs[0].Data["warm"] != "demo" || evs[0].Data["image"] != newest.Ref {
		t.Fatalf("started event: %+v", evs)
	}
	var raw struct {
		Workers []map[string]any `json:"workers"`
	}
	h.call("GET", "/v1/cloud", h.admin, nil, &raw)
	if i := slices.IndexFunc(raw.Workers, func(w map[string]any) bool { return w["name"] == ws[0].Name }); i < 0 ||
		raw.Workers[i]["image"] != newest.Ref || raw.Workers[i]["warm"] != "demo" {
		t.Fatalf("status JSON: %+v", raw.Workers)
	}
	if n := h.fake.WarmLists; n != 1 {
		t.Fatalf("listed %d times for one worker", n)
	}

	// What pitlane cloud starts reads: the record's times, and its first job's phase events
	// with the worker as their machine.
	h.clk.Add(40 * time.Second)
	mtok := h.joinWorker(ws[0].Name)
	h.clk.Add(time.Second)
	var l api.Lease
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "12GiB"}, WaitMs: 2000, Running: []string{}}, &l)
	if l.JobID == "" {
		t.Fatal("the worker got no job")
	}
	logPath := "/v1/jobs/" + l.JobID + "/attempt/log?lease=" + l.LeaseID + "&offset=0"
	for _, p := range api.Phases {
		h.clk.Add(10 * time.Second)
		h.call("POST", logPath+"&phase="+p, mtok, []byte{}, &api.LogReply{})
	}
	w := live(h.tick())[0]
	if w.BootS != 40 || w.FirstLeaseS != 41 || w.JoinedAt == nil || w.FirstLeaseAt == nil {
		t.Fatalf("record: %+v", w)
	}
	var phases []string
	for _, ev := range h.events(api.EvJobPhase) {
		if ev.Machine == w.Name && ev.JobID == l.JobID {
			phases = append(phases, fmt.Sprintf("%v@%s", ev.Data["phase"], ev.At.Sub(w.CreatedAt)))
		}
	}
	if fmt.Sprint(phases) != "[setup@51s services@1m1s running@1m11s]" {
		t.Fatalf("phase events: %v", phases)
	}
}

// Without a ready version for this release, a warm block, or a connector that keeps prepared
// disks, a worker boots from the release image (or the stock one, where there is none) as
// before; a listing that fails or hangs leaves a note and holds the create up warmWait at most.
func TestCloudWarmFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plain bool // a connector without prepared disks (nor bakes: no release image)
		warm  bool
		seed  []cloud.WarmImage
		setup func(h *cloudHarness)
		note  string
	}{
		{name: "no warm block", warm: false, seed: []cloud.WarmImage{prepared("demo", warmVersion(warmRelease, 1), true)}},
		{name: "no version", warm: true},
		{name: "other release only", warm: true, seed: []cloud.WarmImage{prepared("demo", warmVersion("v1.2.2", 1), true)}},
		{name: "not ready only", warm: true, seed: []cloud.WarmImage{prepared("demo", warmVersion(warmRelease, 1), false)}},
		{name: "listing fails", warm: true, seed: []cloud.WarmImage{prepared("demo", warmVersion(warmRelease, 1), true)},
			setup: func(h *cloudHarness) { h.fake.FailWarm(errors.New("503 busy")) }, note: "could not be listed, the worker boots from the release image: 503 busy"},
		{name: "listing hangs", warm: true, seed: []cloud.WarmImage{prepared("demo", warmVersion(warmRelease, 1), true)},
			setup: func(h *cloudHarness) { h.fake.HangWarm(true); h.srv.cloud.warmWait = 50 * time.Millisecond }, note: "deadline exceeded"},
		{name: "connector without prepared disks", plain: true, warm: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h *cloudHarness
			want := relImage
			if tc.plain {
				h = newCloudHarness(t, api.CloudConfig{Enabled: true, Providers: []api.CloudProvider{{Name: "fake1", Kind: cloudtest.KindPlain, Credential: "cred-" + t.Name(), WarmBoot: true}}})
				h.tick()
				want = ""
			} else {
				h = newBootHarness(t, api.CloudConfig{})
			}
			h.seedWarm("demo", tc.seed...)
			if tc.setup != nil {
				tc.setup(h)
			}
			h.submitTo("demo", 1, tc.warm)
			began := time.Now()
			st := h.tick()
			if took := time.Since(began); took > 2*time.Second {
				t.Fatalf("the create waited %s", took)
			}
			ws := live(st)
			if len(ws) != 1 || ws[0].Image != want || ws[0].Warm != "" {
				t.Fatalf("worker: %+v (notes %q)", ws, st.Notes)
			}
			if _, image := h.fake.Script(ws[0].Name); image != want {
				t.Fatalf("booted from %q", image)
			}
			if tc.note != "" && !slices.ContainsFunc(st.Notes, func(n string) bool { return strings.Contains(n, tc.note) }) {
				t.Fatalf("notes %q lack %q", st.Notes, tc.note)
			}
			if tc.plain && h.fake.WarmLists != 0 {
				t.Fatal("a connector without prepared disks was asked for them")
			}
		})
	}
}

// A failed listing is used for warmListRetry: the next create does not wait for the provider
// again; after it, the disk is found.
func TestCloudWarmListingCached(t *testing.T) {
	h := newBootHarness(t, api.CloudConfig{Cooldown: "1s", MaxWorkers: 5})
	h.seedWarm("demo", prepared("demo", warmVersion(warmRelease, 1), true))
	h.fake.FailWarm(errors.New("503 busy"))
	h.submitTo("demo", 1, true)
	if ws := live(h.tick()); len(ws) != 1 || ws[0].Warm != "" {
		t.Fatalf("first: %+v", ws)
	}
	h.fake.FailWarm(nil)
	start := func() api.CloudWorker {
		t.Helper()
		before := live(h.status())
		h.submitTo("demo", 2, true) // more than the worker there has room for
		for _, w := range live(h.tick()) {
			if !slices.ContainsFunc(before, func(b api.CloudWorker) bool { return b.Name == w.Name }) {
				return w
			}
		}
		t.Fatal("no new worker")
		return api.CloudWorker{}
	}
	h.clk.Add(2 * time.Second)
	if w := start(); w.Warm != "" || h.fake.WarmLists != 1 {
		t.Fatalf("within warmListRetry: %+v, %d listings", w, h.fake.WarmLists)
	}
	h.clk.Add(warmListRetry)
	if w := start(); w.Warm != "demo" || h.fake.WarmLists != 2 {
		t.Fatalf("after warmListRetry: %+v, %d listings", w, h.fake.WarmLists)
	}
}

// Mixed demand: the project most of a worker's jobs belong to decides; on a tie, the first by name.
func TestCloudWarmMajority(t *testing.T) {
	for _, tc := range []struct {
		alpha, beta int
		want        string
	}{{1, 2, "beta"}, {2, 1, "alpha"}, {1, 1, "alpha"}} {
		t.Run(fmt.Sprintf("%d-%d", tc.alpha, tc.beta), func(t *testing.T) {
			h := newBootHarness(t, api.CloudConfig{})
			for _, p := range []string{"alpha", "beta"} {
				h.seedWarm(p, prepared(p, warmVersion(warmRelease, 1), true))
			}
			h.submitTo("alpha", tc.alpha, true)
			h.submitTo("beta", tc.beta, true)
			st := h.tick()
			ws := live(st)
			if len(ws) != 1 || len(ws[0].Jobs) != tc.alpha+tc.beta || ws[0].Warm != tc.want || ws[0].Image != prepared(tc.want, warmVersion(warmRelease, 1), true).Ref {
				t.Fatalf("worker: %+v (%s)", ws, st.Decision)
			}
		})
	}
}

// A worker from a prepared disk that does not join by its boot_timeout is removed, and that
// version is dropped: deleted at the provider, with an event and a note. The next worker boots
// from the release image. A failed delete is noted and tried again each pass, and the version
// is not used meanwhile.
func TestCloudWarmBootTimeoutDrops(t *testing.T) {
	for _, failDelete := range []bool{false, true} {
		t.Run(fmt.Sprintf("delete fails %v", failDelete), func(t *testing.T) {
			h := newBootHarness(t, api.CloudConfig{})
			v := prepared("demo", warmVersion(warmRelease, 1), true)
			key := cloud.WarmKey(api.DefaultOrg, "demo")
			h.seedWarm("demo", v)
			h.submitTo("demo", 1, true)
			first := live(h.tick())[0]
			if first.Warm != "demo" {
				t.Fatalf("first worker: %+v", first)
			}
			if failDelete {
				h.fake.FailDeleteWarm(errors.New("409 in use"))
			}
			h.clk.Add(cloud.DefaultBootTimeout + time.Second)
			st := h.tick()
			if i := slices.IndexFunc(st.Workers, func(w api.CloudWorker) bool { return w.Name == first.Name }); i < 0 ||
				st.Workers[i].State != api.WorkerGone || st.Workers[i].BootImage() != "prepared demo" ||
				st.Workers[i].Reason != "did not join within 10m0s; prepared disk "+v.Version+" of demo dropped (it may only have been slow)" {
				t.Fatalf("the worker that did not join: %+v", st.Workers)
			}
			if _, ok := h.fake.Live()[first.Name]; ok {
				t.Fatal("its VM is still there")
			}
			if failDelete {
				if len(h.fake.WarmOf(key)) != 1 || len(h.events(api.EvCloudWarmDropped)) != 0 ||
					!slices.ContainsFunc(st.Notes, func(n string) bool {
						return strings.Contains(n, "deleting the broken prepared disk") && strings.Contains(n, "409 in use")
					}) {
					t.Fatalf("a failed delete: versions %+v, notes %q", h.fake.WarmOf(key), st.Notes)
				}
			}
			// Past the backoff and the cooldown: the job still waits, and a worker starts from the
			// release image.
			h.clk.Add(cloud.DefaultCooldown + time.Second)
			st = h.tick()
			ws := live(st)
			if len(ws) != 1 || ws[0].Image != relImage || ws[0].Warm != "" {
				t.Fatalf("the next worker: %+v (%s; %q)", ws, st.Decision, st.Notes)
			}
			if failDelete {
				if len(h.fake.WarmOf(key)) != 1 || !slices.ContainsFunc(st.Notes, func(n string) bool { return strings.Contains(n, "deleting the broken prepared disk") }) {
					t.Fatalf("not tried again: %+v %q", h.fake.WarmOf(key), st.Notes)
				}
				h.fake.FailDeleteWarm(nil)
				h.clk.Add(time.Second)
				st = h.tick()
			}
			if len(h.fake.WarmOf(key)) != 0 {
				t.Fatalf("the version is still there: %+v", h.fake.WarmOf(key))
			}
			evs := h.events(api.EvCloudWarmDropped)
			if len(evs) != 1 || evs[0].Project != "demo" || evs[0].Data["version"] != v.Version || evs[0].Data["provider"] != "fake1" ||
				evs[0].Data["project"] != "demo" || evs[0].Data["worker"] != first.Name || evs[0].Data["cause"] != "boot_timeout" ||
				evs[0].Data["s"] != (cloud.DefaultBootTimeout+time.Second).Seconds() || evs[0].Data["boot_timeout"] != "10m" ||
				!strings.Contains(fmt.Sprint(evs[0].Data["reason"]), "did not join") {
				t.Fatalf("dropped event: %+v", evs)
			}
			if !slices.ContainsFunc(st.Actions, func(a api.CloudAction) bool { return strings.Contains(a.Text, "deleted prepared disk "+v.Version) }) {
				t.Fatalf("actions: %+v", st.Actions)
			}
		})
	}
}

// A provider that refuses to boot from the prepared disk gets the same worker from the release
// image in the same pass, and the version is dropped; one that refuses both refuses for another
// reason (a quota): nothing starts, the version stays, and the provider backs off.
func TestCloudWarmRefused(t *testing.T) {
	v := prepared("demo", warmVersion(warmRelease, 1), true)
	key := cloud.WarmKey(api.DefaultOrg, "demo")
	t.Run("both refused", func(t *testing.T) {
		h := newBootHarness(t, api.CloudConfig{})
		h.seedWarm("demo", v)
		h.fake.RefuseImage(v.Ref)
		h.fake.RefuseImage(relImage)
		h.submitTo("demo", 1, true)
		st := h.tick()
		if len(live(st)) != 0 || len(h.fake.WarmOf(key)) != 1 || st.Providers[0].BackoffUntil == nil || len(h.events(api.EvCloudWarmDropped)) != 0 {
			t.Fatalf("both refused: %+v, versions %+v", st, h.fake.WarmOf(key))
		}
	})
	t.Run("prepared disk refused", func(t *testing.T) {
		h := newBootHarness(t, api.CloudConfig{})
		h.seedWarm("demo", v)
		h.fake.RefuseImage(v.Ref)
		h.submitTo("demo", 1, true)
		st := h.tick()
		ws := live(st)
		if len(ws) != 1 || ws[0].Image != relImage || ws[0].Warm != "" || ws[0].State != api.WorkerStarting {
			t.Fatalf("retried from the release image: %+v (%q)", ws, st.Notes)
		}
		if _, image := h.fake.Script(ws[0].Name); image != relImage {
			t.Fatalf("booted from %q", image)
		}
		evs := h.events(api.EvCloudWarmDropped)
		if len(h.fake.WarmOf(key)) != 0 || len(evs) != 1 || evs[0].Data["cause"] != "refused" || !strings.Contains(fmt.Sprint(evs[0].Data["reason"]), "refused") ||
			!slices.ContainsFunc(st.Notes, func(n string) bool { return strings.Contains(n, "dropped the prepared disk "+v.Version) }) {
			t.Fatalf("not dropped: %+v, %+v, %q", h.fake.WarmOf(key), evs, st.Notes)
		}
		if st.Providers[0].BackoffUntil != nil {
			t.Fatalf("backs off after a create that was taken: %+v", st.Providers[0])
		}
	})
}

// A worker from a prepared disk whose VM fails at the provider before it joins drops that
// version too; the next worker boots from the release image.
func TestCloudWarmFailedVMDrops(t *testing.T) {
	h := newBootHarness(t, api.CloudConfig{})
	v := prepared("demo", warmVersion(warmRelease, 1), true)
	key := cloud.WarmKey(api.DefaultOrg, "demo")
	h.seedWarm("demo", v)
	h.submitTo("demo", 1, true)
	first := live(h.tick())[0]
	if first.Warm != "demo" {
		t.Fatalf("first worker: %+v", first)
	}
	h.fake.Set(first.Name, cloud.StateFailed, nil)
	h.clk.Add(time.Second)
	st := h.tick()
	evs := h.events(api.EvCloudWarmDropped)
	if len(h.fake.WarmOf(key)) != 0 || len(evs) != 1 || evs[0].Data["cause"] != "failed_vm" || evs[0].Data["version"] != v.Version {
		t.Fatalf("not dropped: %+v, %+v", h.fake.WarmOf(key), evs)
	}
	if i := slices.IndexFunc(st.Workers, func(w api.CloudWorker) bool { return w.Name == first.Name }); i < 0 ||
		st.Workers[i].Reason != "failed at the provider; prepared disk "+v.Version+" of demo dropped" {
		t.Fatalf("reason: %+v", st.Workers)
	}
	h.clk.Add(cloud.DefaultCooldown + time.Second)
	if ws := live(h.tick()); len(ws) != 1 || ws[0].Image != relImage || ws[0].Warm != "" {
		t.Fatalf("the next worker: %+v", ws)
	}
}

// No version is deleted while a worker that booted from it is not gone: a delete by hand keeps
// it, notes it each pass, and the loop deletes it once that worker is gone.
func TestCloudWarmInUseKept(t *testing.T) {
	h := newBootHarness(t, api.CloudConfig{})
	v := prepared("demo", warmVersion(warmRelease, 1), true)
	key := cloud.WarmKey(api.DefaultOrg, "demo")
	h.seedWarm("demo", v)
	h.submitTo("demo", 1, true)
	first := live(h.tick())[0]
	if first.Warm != "demo" {
		t.Fatalf("first worker: %+v", first)
	}
	var st api.CloudStatus
	h.call("POST", "/v1/cloud/warm/delete", h.admin, api.CloudWarmRequest{Provider: "fake1", Project: "demo"}, &st)
	if len(h.fake.WarmOf(key)) != 1 || !slices.ContainsFunc(st.Actions, func(a api.CloudAction) bool {
		return strings.Contains(a.Text, "kept version "+v.Version) && strings.Contains(a.Text, first.Name)
	}) {
		t.Fatalf("deleted under its worker: %+v, %+v", h.fake.WarmOf(key), st.Actions)
	}
	if evs := h.events(api.EvCloudBaked); len(evs) == 0 || evs[len(evs)-1].Data["project"] != "demo" ||
		fmt.Sprint(evs[len(evs)-1].Data["kept"]) != "["+v.Version+"]" || evs[len(evs)-1].Data["deleted"] != nil {
		t.Fatalf("event: %+v", evs)
	}
	h.clk.Add(time.Second)
	st = h.tick()
	if len(h.fake.WarmOf(key)) != 1 || !slices.ContainsFunc(st.Notes, func(n string) bool {
		return strings.Contains(n, "is deleted once no worker runs from it (now "+first.Name+")")
	}) {
		t.Fatalf("next pass: %+v, %q", h.fake.WarmOf(key), st.Notes)
	}
	h.fake.Set(first.Name, cloud.StateFailed, nil)
	for range 2 {
		h.clk.Add(time.Second)
		h.tick()
	}
	evs := h.events(api.EvCloudWarmDropped)
	if len(h.fake.WarmOf(key)) != 0 || len(evs) != 1 || evs[0].Data["cause"] != "deleted" || evs[0].Data["version"] != v.Version {
		t.Fatalf("not deleted once its worker is gone: %+v, %+v", h.fake.WarmOf(key), evs)
	}
}

// A version a delete takes up after a start chose it, but before that worker's record was there
// (a delete by hand or after a build, beside the loop), is not booted from, whether the delete
// still runs (the version marked) or is done (gone): the worker boots from the release image.
// Nor is a deleted version booted from when a listing taken before its delete is noted after it.
func TestCloudWarmDeletedWhileStarting(t *testing.T) {
	v := prepared("demo", warmVersion(warmRelease, 1), true)
	key := cloud.WarmKey(api.DefaultOrg, "demo")
	fromRelease := func(h *cloudHarness) {
		t.Helper()
		h.fake = cloudtest.Get(h.cred)
		var st api.CloudStatus
		h.call("GET", "/v1/cloud", h.admin, nil, &st)
		ws := live(st)
		if len(ws) != 1 || ws[0].Image != relImage || ws[0].Warm != "" {
			t.Fatalf("worker: %+v (%q)", ws, st.Notes)
		}
		if _, image := h.fake.Script(ws[0].Name); image != relImage {
			t.Fatalf("booted from %q", image)
		}
	}
	for _, done := range []bool{false, true} {
		t.Run(fmt.Sprintf("delete done %v", done), func(t *testing.T) {
			h := newBootHarness(t, api.CloudConfig{})
			h.seedWarm("demo", v)
			h.submitTo("demo", 1, true)
			cs := h.srv.cloud
			cs.admit.Lock()
			ticked := make(chan error, 1)
			go func() { ticked <- h.srv.cloudTick(context.Background(), api.DefaultOrg) }()
			for deadline := time.Now().Add(10 * time.Second); ; { // the start chose its version and waits for admit
				cs.mu.Lock()
				n := len(cs.creates)
				cs.mu.Unlock()
				if n > 0 {
					break
				}
				if time.Now().After(deadline) {
					cs.admit.Unlock()
					t.Fatal("no start")
				}
				time.Sleep(time.Millisecond)
			}
			if done {
				h.call("POST", "/v1/cloud/warm/delete", h.admin, api.CloudWarmRequest{Provider: "fake1", Project: "demo"}, &api.CloudStatus{})
				if len(h.fake.WarmOf(key)) != 0 {
					cs.admit.Unlock()
					t.Fatalf("not deleted: %+v", h.fake.WarmOf(key))
				}
			} else {
				cs.mu.Lock()
				cs.warmDrops[warmDropID{"fake1", v.Ref}] = warmDrop{provider: "fake1", project: "demo", ref: v.Ref, version: v.Version, cause: dropDeleted, reason: "deleted"}
				cs.mu.Unlock()
			}
			cs.admit.Unlock()
			if err := <-ticked; err != nil {
				t.Fatal(err)
			}
			fromRelease(h)
		})
	}
	t.Run("stale listing", func(t *testing.T) {
		h := newBootHarness(t, api.CloudConfig{})
		h.seedWarm("demo", v)
		h.tick() // the provider's connector is held
		h.call("POST", "/v1/cloud/warm/delete", h.admin, api.CloudWarmRequest{Provider: "fake1", Project: "demo"}, &api.CloudStatus{})
		h.srv.cloud.noteWarm("fake1", "demo", h.srv.cloud.conns["fake1"].p, []cloud.WarmImage{v}, nil, h.clk.Now())
		h.submitTo("demo", 1, true)
		h.tick()
		fromRelease(h)
	})
}
