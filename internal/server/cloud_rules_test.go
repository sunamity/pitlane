package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
	"github.com/sunamity/pitlane/internal/cloud/cloudtest"
	"github.com/sunamity/pitlane/internal/store"
)

// Two providers on one account would each take the other's VMs for orphans: refused.
func TestCloudOneProviderPerAccount(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.clk.Add(lateCreate) // past the hour after the start, in which no provider is removed
	h.srv.cloud.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"items":[]}`)), Request: r}, nil
	})} // no request leaves the test
	u := func(name string) api.CloudProvider {
		return api.CloudProvider{Name: name, Kind: "ubicloud", Credential: "tok", Ubicloud: &api.UbicloudConfig{ProjectID: "pj1"}}
	}
	on := func(ps ...api.CloudProvider) api.CloudConfig { return api.CloudConfig{Enabled: true, Providers: ps} }
	e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, on(u("a"), u("b")), api.CodeConflict)
	if !strings.Contains(e.Message, "same ubicloud account") {
		t.Fatalf("refusal: %+v", e)
	}
	// Another spelling of the API URL, or another location, is the same project: refused too.
	b := u("b")
	b.Ubicloud.APIURL = "https://API.ubicloud.com"
	h.fail("PUT", "/v1/cloud/config", h.admin, on(u("a"), b), api.CodeConflict)
	b = u("b")
	b.Ubicloud.Location = "eu-north-h1"
	h.fail("PUT", "/v1/cloud/config", h.admin, on(u("a"), b), api.CodeConflict)
	// Off too: only a pair stored so already is kept (TestCloudDuplicateAccountLeftAlone).
	h.fail("PUT", "/v1/cloud/config", h.admin, api.CloudConfig{Providers: []api.CloudProvider{u("a"), b}}, api.CodeConflict)
	b = u("b")
	b.Ubicloud.ProjectID = "pj2"
	h.call("PUT", "/v1/cloud/config", h.admin, api.CloudConfig{Providers: []api.CloudProvider{u("a"), b}}, &api.CloudConfig{})
}

// A cap is not lowered below the workers there, nor overflow turned on with such caps; turning
// it off always works, whatever is stuck, draining or being made: it is the emergency stop.
func TestCloudCapsAndEmergencyStop(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{MaxWorkers: 3, Enabled: true, Providers: []api.CloudProvider{{Name: "fake1",
		Kind: cloudtest.Kind, Credential: "cred-" + t.Name(), Sizes: []api.CloudSize{{Name: "small"}}}}})
	h.submit(2, api.Cost{CPUs: 2, Memory: "1GiB"})
	if ws := live(h.tick()); len(ws) != 2 {
		t.Fatalf("workers: %+v", ws)
	}
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	low := cfg
	low.MaxWorkers = 1
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &api.CloudConfig{}) // the caps as they are: fine
	e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, low, api.CodeConflict)
	if !strings.Contains(e.Message, "below the 2 cloud workers") || !strings.Contains(e.Next, "remove workers first") {
		t.Fatalf("lowering max_workers: %+v", e)
	}
	low = cfg
	low.Providers = append([]api.CloudProvider(nil), cfg.Providers...)
	low.Providers[0].MaxCPUs = 2
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, low, api.CodeConflict); !strings.Contains(e.Message, "max_cpus 2 is below") {
		t.Fatalf("lowering max_cpus: %+v", e)
	}

	// One worker stuck (its delete fails), one being made (its create hangs): off still works.
	h.fake.FailDestroy(errors.New("delete refused for now"))
	release := make(chan struct{})
	h.fake.SetHook(func(op, arg string) {
		if op == "provision" {
			<-release
		}
	})
	h.submit(1, api.Cost{CPUs: 2, Memory: "1GiB"})
	h.clk.Add(3 * time.Minute) // past the scale-up cooldown
	done := make(chan struct{})
	go func() { defer close(done); h.srv.cloudTick(context.Background(), api.DefaultOrg) }()
	waitFor(t, func() bool {
		h.srv.cloud.mu.Lock()
		defer h.srv.cloud.mu.Unlock()
		return len(h.srv.cloud.creates) == 1
	})
	off := cfg
	off.Enabled, off.MaxWorkers = false, 1
	off.Providers = append([]api.CloudProvider(nil), cfg.Providers...)
	off.Providers[0].MaxCPUs = 2
	h.call("PUT", "/v1/cloud/config", h.admin, off, &api.CloudConfig{})
	close(release)
	<-done
	h.fake.SetHook(nil)
	st := h.tick()
	if len(live(st)) != 3 {
		t.Fatalf("off with a failing delete: %+v", st.Workers)
	}
	for _, w := range live(st) {
		if w.State != api.WorkerDraining {
			t.Fatalf("off: %s is %s", w.Name, w.State)
		}
	}
	// On again with caps below what is still there: refused.
	on := off
	on.Enabled = true
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, on, api.CodeConflict); !strings.Contains(e.Message, "below") {
		t.Fatalf("on with low caps: %+v", e)
	}
	h.fake.FailDestroy(nil)
	h.tick()
	if ws := live(h.tick()); len(ws) != 0 || len(h.fake.Live()) != 0 {
		t.Fatalf("after the deletes work again: %+v %v", ws, h.fake.Live())
	}
	h.call("PUT", "/v1/cloud/config", h.admin, on, &api.CloudConfig{})
}

// A delete the provider runs a while is no proof: the worker stays draining, holding its slot,
// until the provider shows the VM gone.
func TestCloudSlowDelete(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	name := live(h.tick())[0].Name
	h.fake.SlowDelete(3)
	var st api.CloudStatus
	h.call("POST", "/v1/cloud/workers/remove", h.admin, api.CloudRemoveRequest{Name: name}, &st)
	if ws := live(st); len(ws) != 1 || ws[0].State != api.WorkerDraining {
		t.Fatalf("after the delete call: %+v", ws)
	}
	if vm := h.fake.Live()[name]; vm.State != cloud.StateDeleting {
		t.Fatalf("VM: %+v", vm)
	}
	for range 3 {
		st = h.tick()
	}
	if ws := live(st); len(ws) != 0 || len(h.fake.Live()) != 0 {
		t.Fatalf("after the provider deleted it: %+v %v", ws, h.fake.Live())
	}
}

// The server dies while the provider makes a VM: the record stays creating, without an id. After
// the restart it holds its slot, the VM that appears late is found by name and deleted, and
// only then the worker is gone.
func TestCloudRestartMidCreate(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{MaxWorkers: 1, Enabled: true,
		Providers: []api.CloudProvider{{Name: "fake1", Kind: cloudtest.Kind, Credential: "cred-" + t.Name()}}})
	h.tick()
	h.fake.Late(8) // appears only after a few lists
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	ws := live(h.tick())
	if len(ws) != 1 || ws[0].ID != "" {
		t.Fatalf("after the lost answer: %+v", ws)
	}
	name := ws[0].Name
	// As if it had died before noting the answer: nothing of the create is left in memory.
	h.restartCloud()
	h.clk.Add(creatingGrace + time.Second)
	st := h.tick()
	w := live(st)[0]
	if w.State != api.WorkerDraining || w.HeldUntil == nil || w.HeldUntil.Before(h.clk.Now().Add(10*time.Minute)) {
		t.Fatalf("not held after the restart: %+v", w)
	}
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	if ws := live(h.tick()); len(ws) != 1 {
		t.Fatalf("a held slot was taken: %+v", ws)
	}
	// Gone only once the VM that appeared late is deleted.
	gone := false
	for range 20 {
		st = h.tick()
		for _, w := range st.Workers {
			gone = gone || w.Name == name && w.State == api.WorkerGone
		}
		if gone {
			break
		}
	}
	deleted := false
	for _, a := range st.Actions {
		deleted = deleted || strings.HasPrefix(a.Text, "deleting worker "+name)
	}
	if _, left := h.fake.Live()[name]; !gone || !deleted || left {
		t.Fatalf("gone %v, deleted %v, VMs %v", gone, deleted, h.fake.Live())
	}
}

// An orphan of a size the kind does not know counts as its largest against max_cpus.
func TestCloudOrphanUnknownSize(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.tick()
	h.fake.FailDestroy(errors.New("not now"))
	h.fake.Add(h.srv.cloud.prefix + "wmystery")
	ws := live(h.tick())
	if len(ws) != 1 || ws[0].CPUs != 8 {
		t.Fatalf("orphan: %+v", ws)
	}
}

// A bake may start while overflow is on, but only while no job waits for a cloud worker and its
// VM fits the caps; overflow may be turned on while one runs, and its VM counts like a worker.
func TestCloudBakeWhileOn(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.tick()
	h.releaseServer()
	h.tick()
	if h.fake.Bakes != 0 {
		t.Fatalf("the loop baked by itself: %d", h.fake.Bakes)
	}
	// Jobs wait for a cloud worker: refused, before any record or provider call.
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	if e, _ := h.fail("POST", "/v1/cloud/bake", h.admin, api.CloudBakeRequest{Provider: "fake1"}, api.CodeBadRequest); !strings.Contains(e.Message, "1 queued job(s) wait for a cloud worker") {
		t.Fatalf("bake while jobs wait: %+v", e)
	}
	if h.fake.Bakes != 0 || len(bakes(h.status())) != 0 {
		t.Fatal("a refused bake reached the provider or left a record")
	}
	// A worker takes it: nothing waits for the cloud, and the bake starts beside the worker.
	w := live(h.tick())[0].Name
	h.leaseAny(h.joinWorker(w))
	h.fake.BakeHang = true
	h.bake("fake1")
	if b := bakes(h.status()); len(b) != 1 || len(live(h.status())) != 2 {
		t.Fatalf("bake beside a worker: %+v", h.status().Workers)
	}
	// Its VM counts: the planner starts no worker past max_workers 2 for new demand.
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.MaxWorkers = 2
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
	h.clk.Add(3 * time.Minute) // past the cooldown, within the bake's time
	h.submit(3, api.Cost{CPUs: 4, Memory: "8GiB"})
	if st := h.tick(); len(live(st)) != 2 || !strings.Contains(st.Decision, "at max_workers (2)") {
		t.Fatalf("a worker past the caps beside a bake: %+v", st)
	}
	// Off and on again while it runs: off is accepted and follows its VM; on is accepted too.
	h.setEnabled(false)
	h.setEnabled(true)
	h.fake.ReleaseBake()
	h.srv.cloud.bg.Wait()
	if b := bakes(h.tick())[0]; b.State != api.WorkerGone {
		t.Fatalf("after the bake: %+v", b)
	}
	// Caps full (the waiting jobs took the second slot, then went): refused before anything is made.
	h.fake.BakeHang = false
	h.clk.Add(3 * time.Minute)
	if st := h.tick(); len(live(st)) != 2 {
		t.Fatalf("no second worker: %+v", st.Workers)
	}
	h.srv.store.CancelMatching(context.Background(), api.DefaultOrg, api.JobFilter{States: []string{api.StateQueued}}, "done", "test")
	bakesBefore := h.fake.Bakes
	if e, _ := h.fail("POST", "/v1/cloud/bake", h.admin, api.CloudBakeRequest{Provider: "fake1"}, api.CodeBadRequest); !strings.Contains(e.Message, "at max_workers (2)") {
		t.Fatalf("bake past max_workers: %+v", e)
	}
	if h.fake.Bakes != bakesBefore || len(bakes(h.status())) != 1 {
		t.Fatal("a bake past the caps reached the provider or left a record")
	}
	h.stopRun()
}

// A worker the provider never confirmed is given up after unclearHold, but its VM may still
// land: its provider is not removed for lateCreate after, so the loop would see that VM.
// A queued job and a bake race for the last worker max_workers allows: whichever goes first under
// the lock, the job wins. Its worker is made; the bake is refused before any record or provider
// call: the job waits for a cloud worker until one takes it (and then the caps are full).
func TestCloudBakeRaceLastWorker(t *testing.T) {
	t.Run("bake first", func(t *testing.T) { raceLastWorker(t, "bake") })
	t.Run("loop first", func(t *testing.T) { raceLastWorker(t, "loop") })
	for i := range 10 {
		t.Run(fmt.Sprint("together ", i), func(t *testing.T) { raceLastWorker(t, "") })
	}
}

func raceLastWorker(t *testing.T, first string) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.tick()
	h.releaseServer()
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.MaxWorkers = 1
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	var resp *http.Response
	var data []byte
	bake := func() { resp, data = h.do("POST", "/v1/cloud/bake", h.admin, api.CloudBakeRequest{Provider: "fake1"}) }
	var st api.CloudStatus
	switch first {
	case "bake":
		bake()
		st = h.tick()
	case "loop":
		st = h.tick()
		bake()
	default:
		var wg sync.WaitGroup
		wg.Go(bake)
		runtime.Gosched()
		st = h.tick()
		wg.Wait()
	}
	h.srv.cloud.bg.Wait()
	e := h.wantError("bake", resp, data, api.CodeBadRequest)
	if !strings.Contains(e.Message, "1 queued job(s) wait for a cloud worker") && !strings.Contains(e.Message, "at max_workers (1)") {
		t.Fatalf("refused for another reason: %+v", e)
	}
	if h.fake.Bakes != 0 || len(bakes(h.status())) != 0 {
		t.Fatal("the bake reached the provider or left a record")
	}
	if ws := live(st); len(ws) != 1 || ws[0].Bake {
		t.Fatalf("the job's worker: %+v", st.Workers)
	}
	h.stopRun()
}

func TestCloudProviderKeptAfterUnclear(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.tick()
	h.fake.FailNext = context.DeadlineExceeded
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	name := live(h.tick())[0].Name
	h.setEnabled(false)
	none := api.CloudConfig{Providers: []api.CloudProvider{}}
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, none, api.CodeConflict); !strings.Contains(e.Message, "never confirmed") {
		t.Fatalf("removal while it holds its slot: %+v", e)
	}
	h.clk.Add(unclearHold + time.Minute)
	for _, w := range h.tick().Workers {
		if w.Name == name && w.State != api.WorkerGone {
			t.Fatalf("not given up after unclearHold: %+v", w)
		}
	}
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, none, api.CodeConflict); !strings.Contains(e.Message, "never confirmed") {
		t.Fatalf("removal soon after: %+v", e)
	}
	h.clk.Add(lateCreate)
	h.call("PUT", "/v1/cloud/config", h.admin, none, &api.CloudConfig{})
}

// A config saved before two providers on one account were refused: the loop leaves both alone
// (no orphan adoption, no delete, no start), and says so.
func TestCloudDuplicateAccountLeftAlone(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	if len(live(h.tick())) != 1 {
		t.Fatal("no worker")
	}
	vms := len(h.fake.Live())
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	full, err := h.srv.store.CloudConfig(context.Background(), api.DefaultOrg) // as stored, credential sealed
	if err != nil {
		t.Fatal(err)
	}
	twin := full.Providers[0]
	twin.Name = "fake2"
	full.Providers = append(full.Providers, twin)
	if _, err := h.srv.store.PutCloudConfig(context.Background(), api.DefaultOrg, full, "old-build", nil); err != nil {
		t.Fatal(err)
	}
	st := h.tick()
	if len(live(st)) != 1 || len(h.fake.Live()) != vms {
		t.Fatalf("the loop acted on a duplicated account: %+v %v", st.Workers, h.fake.Live())
	}
	if !slices.ContainsFunc(st.Notes, func(n string) bool { return strings.Contains(n, "same fake account") }) {
		t.Fatalf("notes: %q", st.Notes)
	}
	// Off, the pair kept as stored: the emergency stop is accepted. On, or a new twin: refused.
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.Enabled = false
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &api.CloudConfig{})
	cfg.Enabled = true
	h.fail("PUT", "/v1/cloud/config", h.admin, cfg, api.CodeConflict)
	cfg.Enabled = false
	third := cfg.Providers[1]
	third.Name = "fake3"
	cfg.Providers = append(cfg.Providers, third)
	h.fail("PUT", "/v1/cloud/config", h.admin, cfg, api.CodeConflict)
}

// A bake whose create had no clear answer is followed by a good one: the first VM may still
// land, so the provider is not removed while its record holds, nor for lateCreate after it was
// given up; the good bake does not end that.
func TestCloudProviderKeptAfterFailedBake(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.offForBake()
	none := api.CloudConfig{Providers: []api.CloudProvider{}}
	h.fake.Late(1000) // its VM lands much later, if at all
	h.bake("fake1")
	h.srv.cloud.bg.Wait()
	first := bakes(h.status())[0]
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, none, api.CodeConflict); !strings.Contains(e.Message, "never confirmed") || !strings.Contains(e.Message, first.Name) {
		t.Fatalf("refusal: %+v", e)
	}
	h.clk.Add(time.Minute)
	h.bake("fake1")
	h.srv.cloud.bg.Wait()
	if !h.fake.Baked["v1.2.3"] {
		t.Fatal("the second bake did not finish")
	}
	h.fail("PUT", "/v1/cloud/config", h.admin, none, api.CodeConflict)
	h.clk.Add(unclearHold)
	h.tick() // the first is given up
	if b := bakes(h.status()); b[1].Name != first.Name || b[1].State != api.WorkerGone {
		t.Fatalf("first bake's record: %+v", b)
	}
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, none, api.CodeConflict); !strings.Contains(e.Message, "never confirmed") {
		t.Fatalf("removal soon after it was given up: %+v", e)
	}
	h.clk.Add(lateCreate)
	h.call("PUT", "/v1/cloud/config", h.admin, none, &api.CloudConfig{})
}

// A restart mid-bake leaves a record, not only a VM: the provider is not removed while it is
// there (also when its credential no longer opens), and turning overflow off stays accepted.
// A provider is never removed unlisted while it has a credential: any connector error refuses.
func TestCloudProviderKeptAfterStart(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.offForBake()
	none := api.CloudConfig{Providers: []api.CloudProvider{}}
	h.fake.BakeHang = true
	h.bake("fake1")
	waitFor(t, func() bool { b := bakes(h.status()); return len(b) == 1 && b[0].ID != "" })
	h.restartCloud()
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, none, api.CodeConflict); !strings.Contains(e.Message, "still has") {
		t.Fatalf("refusal after a restart mid-bake: %+v", e)
	}
	h.setEnabled(false) // the emergency stop
	h.tick()
	h.fake.ReleaseBake()
	h.srv.cloud.bg.Wait()
	if b := bakes(h.status())[0]; b.State != api.WorkerGone || len(h.fake.Live()) != 0 {
		t.Fatalf("after the restart: %+v %v", b, h.fake.Live())
	}

	// A record not confirmed holds even when the credential does not open any more.
	h.clk.Add(time.Second)
	rec := api.CloudWorker{Name: h.srv.cloud.prefix + cloud.BakeTag + "crash2", Provider: "fake1", Size: "small", State: api.WorkerCreating, Bake: true, CPUs: 2, CreatedAt: h.clk.Now()}
	if err := h.srv.store.CreateCloudWorker(context.Background(), api.DefaultOrg, rec, nil); err != nil {
		t.Fatal(err)
	}
	stored, _ := h.srv.store.CloudConfig(context.Background(), api.DefaultOrg)
	broken := stored
	broken.Providers = slices.Clone(stored.Providers)
	broken.Providers[0].Credential = sealedPrefix + "bm90IHNlYWxlZCBoZXJl"
	if _, err := h.srv.store.PutCloudConfig(context.Background(), api.DefaultOrg, broken, "test", nil); err != nil {
		t.Fatal(err)
	}
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, none, api.CodeConflict); !strings.Contains(e.Message, "never confirmed") {
		t.Fatalf("refusal with a credential that does not open: %+v", e)
	}
	h.clk.Add(unclearHold + lateCreate + time.Minute)
	if _, err := h.srv.store.CloudWorkerStep(context.Background(), api.DefaultOrg, rec.Name, store.WorkerStep{Kind: store.StepDrain}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.srv.store.CloudWorkerStep(context.Background(), api.DefaultOrg, rec.Name, store.WorkerStep{Kind: store.StepGone}); err != nil {
		t.Fatal(err)
	}
	h.clk.Add(lateCreate + time.Minute)
	// No record holds now, but the provider cannot be listed: refused, not skipped.
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, none, api.CodeConflict); !strings.Contains(e.Message, "cannot check") {
		t.Fatalf("removal unlisted: %+v", e)
	}
	if _, err := h.srv.store.PutCloudConfig(context.Background(), api.DefaultOrg, stored, "test", nil); err != nil {
		t.Fatal(err)
	}
	h.fake.FailList(errors.New("list failed"))
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, none, api.CodeConflict); !strings.Contains(e.Message, "cannot check") {
		t.Fatalf("removal while the provider does not list: %+v", e)
	}
	h.fake.FailList(nil)
	h.call("PUT", "/v1/cloud/config", h.admin, none, &api.CloudConfig{})
}
