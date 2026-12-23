package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
	"github.com/sunamity/pitlane/internal/cloud/cloudtest"
)

// releaseServer makes the test server a release with its downloads, so it can bake.
func (h *cloudHarness) releaseServer() {
	h.t.Helper()
	h.srv.opts.Version = "v1.2.3"
	for _, f := range []string{"pitlane-linux-amd64", "pitlane-base-linux-amd64.tar", "SHA256SUMS", "SHA256SUMS.sig"} {
		writeDownload(h.t, h.srv, "v1.2.3", f)
	}
}

// offForBake connects the fake, makes the server a release and turns overflow off.
func (h *cloudHarness) offForBake() {
	h.t.Helper()
	h.tick()
	h.releaseServer()
	h.setEnabled(false)
}

// bake starts a bake on provider, a second after anything before: records list newest first.
func (h *cloudHarness) bake(provider string) {
	h.t.Helper()
	h.clk.Add(time.Second)
	h.call("POST", "/v1/cloud/bake", h.admin, api.CloudBakeRequest{Provider: provider}, &api.CloudStatus{})
}

// bakes are the bake records, newest first.
func bakes(st api.CloudStatus) []api.CloudWorker {
	var out []api.CloudWorker
	for _, w := range st.Workers {
		if w.Bake {
			out = append(out, w)
		}
	}
	return out
}

func (h *cloudHarness) status() api.CloudStatus {
	h.t.Helper()
	var st api.CloudStatus
	h.call("GET", "/v1/cloud", h.admin, nil, &st)
	return st
}

// The VM of a bake has a record from before it is made to after the provider confirms it gone:
// named by the server, its id noted as soon as the provider gives it, counted in the provider's
// workers and vCPUs, labelled a bake, and never joined.
func TestCloudBakeRecord(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.offForBake()
	h.fake.BakeHang = true
	h.bake("fake1")
	waitFor(t, func() bool { b := bakes(h.status()); return len(b) == 1 && b[0].ID != "" })
	st := h.status()
	b := bakes(st)[0]
	vm, ok := h.fake.Live()[b.Name]
	if !ok || vm.ID != b.ID || !strings.HasPrefix(b.Name, h.srv.cloud.prefix+cloud.BakeTag) || b.State != api.WorkerStarting ||
		b.Size != "small" || b.CPUs != 2 || b.RemoveAt != nil || b.HeldUntil != nil {
		t.Fatalf("bake record %+v, VM %+v", b, vm)
	}
	if p := st.Providers[0]; p.Workers != 1 || p.CPUs != 2 || !strings.Contains(p.Bake, "baking v1.2.3") {
		t.Fatalf("provider status: %+v", p)
	}
	// The loop leaves it to its bake, also past a worker's boot_timeout.
	h.clk.Add(cloud.DefaultBootTimeout + time.Minute)
	h.tick()
	if _, ok := h.fake.Live()[b.Name]; !ok {
		t.Fatal("the loop deleted a running bake's VM")
	}
	// It never joins, even with a code made for its name.
	code := newSecret(api.JoinCodePrefix)
	if err := h.srv.store.CreateWorkerInvite(context.Background(), api.DefaultOrg, hashSecret(code), h.clk.Now().Add(time.Hour), b.Name); err != nil {
		t.Fatal(err)
	}
	e, _ := h.fail("POST", "/v1/machines/join", "", api.JoinRequest{Code: code, Name: b.Name, Budget: api.Budget{CPUs: 2, Memory: "4GiB"},
		Platform: "linux/amd64", Version: "test"}, api.CodeInviteInvalid)
	if !strings.Contains(e.Message, "image bake") {
		t.Fatalf("join of a bake VM: %+v", e)
	}
	if ms, _ := h.srv.store.Machines(context.Background(), api.DefaultOrg); len(ms) != 0 {
		t.Fatalf("machines: %+v", ms)
	}
	h.fake.ReleaseBake()
	h.srv.cloud.bg.Wait()
	b = bakes(h.status())[0]
	if b.State != api.WorkerGone || !strings.HasPrefix(b.Reason, "image build failed") || len(h.fake.Live()) != 0 {
		t.Fatalf("after the bake: %+v %v", b, h.fake.Live())
	}

	// A good bake: gone once the capture deleted its VM, its reason the image.
	h.fake.BakeHang = false
	h.bake("fake1")
	h.srv.cloud.bg.Wait()
	b = bakes(h.status())[0]
	if b.State != api.WorkerGone || b.Reason != "image build done: image img@v1.2.3" || b.GoneAt == nil {
		t.Fatalf("after a good bake: %+v", b)
	}
	h.setEnabled(true) // nothing of the bake is left
}

// A bake's VM counts against max_workers, the provider's max_workers and max_cpus like a worker:
// a bake that does not fit is refused, with what holds the caps, before anything is made.
func TestCloudBakeCaps(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.offForBake()
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.Providers[0].MaxCPUs = 1
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
	e, _ := h.fail("POST", "/v1/cloud/bake", h.admin, api.CloudBakeRequest{Provider: "fake1"}, api.CodeBadRequest)
	if !strings.Contains(e.Message, "at its max_cpus") || !strings.Contains(e.Message, "raise that cap") {
		t.Fatalf("bake past max_cpus: %+v", e)
	}
	if h.fake.Bakes != 0 || len(h.fake.Live()) != 0 || len(h.status().Workers) != 0 {
		t.Fatal("a refused bake reached the provider or left a record")
	}

	// max_workers 1, held by a bake's VM whose delete failed: the next bake is refused, and so
	// would a worker be.
	cfg.MaxWorkers, cfg.Providers[0].MaxCPUs = 1, 0
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
	h.fake.BakeErr = errors.New("script failed")
	h.fake.FailDestroy(errors.New("delete refused for now"))
	h.bake("fake1")
	h.srv.cloud.bg.Wait()
	e, _ = h.fail("POST", "/v1/cloud/bake", h.admin, api.CloudBakeRequest{Provider: "fake1"}, api.CodeBadRequest)
	if !strings.Contains(e.Message, "at max_workers (1)") || h.fake.Bakes != 1 {
		t.Fatalf("bake past max_workers: %+v (bakes %d)", e, h.fake.Bakes)
	}
	live, _ := h.srv.store.CloudWorkers(context.Background(), api.DefaultOrg)
	on, _ := h.srv.store.CloudConfig(context.Background(), api.DefaultOrg)
	on.Enabled = true
	if err := admitWorker(on, live, on.Providers[0], cloudtest.Sizes()[0]); err == nil || !strings.Contains(err.Error(), "at max_workers (1)") {
		t.Fatalf("a worker beside the bake's VM: %v", err)
	}
	h.fake.FailDestroy(nil)
	h.fake.BakeErr = nil
	h.tick()
	h.bake("fake1") // the slot is free again
	h.srv.cloud.bg.Wait()
	if b := bakes(h.status()); len(b) != 2 || b[0].Reason != "image build done: image img@v1.2.3" {
		t.Fatalf("no bake once the slot was free: %+v", b)
	}
}

// The bake's own delete fails: its VM stays draining with the error, counted and shown, and
// the loop retries each pass until the provider confirms it gone.
func TestCloudBakeCleanupFails(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.offForBake()
	h.fake.BakeErr = errors.New("script failed")
	h.fake.FailDestroy(errors.New("delete refused for now"))
	h.bake("fake1")
	h.srv.cloud.bg.Wait()
	st := h.status()
	b := bakes(st)[0]
	if b.State != api.WorkerDraining || !strings.Contains(b.LastError, "delete refused for now") || !strings.Contains(b.Reason, "script failed") {
		t.Fatalf("after a failed delete: %+v", b)
	}
	if st.Providers[0].Workers != 1 || len(h.fake.Live()) != 1 {
		t.Fatalf("not counted, or the VM is gone: %+v %v", st.Providers[0], h.fake.Live())
	}
	// Overflow stays off while it is there.
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.Enabled = true
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, cfg, api.CodeConflict); !strings.Contains(e.Message, b.Name) {
		t.Fatalf("on with a bake VM left: %+v", e)
	}
	for range 3 {
		if b := bakes(h.tick())[0]; b.State != api.WorkerDraining || !strings.Contains(b.LastError, "delete refused for now") {
			t.Fatalf("retry: %+v", b)
		}
	}
	h.fake.FailDestroy(nil)
	h.tick()
	for _, b := range bakes(h.status()) {
		if b.State != api.WorkerGone {
			t.Fatalf("not gone once the delete works: %+v", b)
		}
	}
	if len(h.fake.Live()) != 0 {
		t.Fatalf("VMs left: %v", h.fake.Live())
	}
}

// A bake whose create has no clear answer: its record holds the slot while the VM may land; the
// loop looks it up by name and deletes it once it is there; one that lands after the record was
// given up is adopted as an orphan and deleted.
func TestCloudBakeUnclearCreate(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.offForBake()
	h.fake.Unclear() // made, answered with a timeout
	h.bake("fake1")
	h.srv.cloud.bg.Wait()
	// The bake's removal looked its VM up by name, found it and deleted it.
	b := bakes(h.status())[0]
	if b.State != api.WorkerGone || b.ID == "" || b.UnclearAt == nil || !strings.Contains(b.Reason, "image build failed") || len(h.fake.Live()) != 0 {
		t.Fatalf("after an unclear create: %+v %v", b, h.fake.Live())
	}

	// The VM lands only after a few lists: the record holds its slot until then.
	h.fake.Late(3)
	h.bake("fake1")
	h.srv.cloud.bg.Wait()
	if b := bakes(h.status())[0]; b.State != api.WorkerDraining || b.HeldUntil == nil {
		t.Fatalf("an unclear bake without its VM yet: %+v", b)
	}
	for range 3 {
		h.tick()
	}
	if b := bakes(h.status())[0]; b.State != api.WorkerGone || b.ID == "" || len(h.fake.Live()) != 0 {
		t.Fatalf("the late VM was not deleted: %+v %v", b, h.fake.Live())
	}

	// It lands after the record was given up: an orphan, recorded as a bake's, and deleted.
	h.fake.Late(4)
	h.bake("fake1")
	h.srv.cloud.bg.Wait()
	name := bakes(h.status())[0].Name
	h.tick()
	h.clk.Add(unclearHold + time.Minute)
	h.tick()
	if b := bakes(h.status())[0]; b.Name != name || b.State != api.WorkerGone || b.ID != "" {
		t.Fatalf("not given up after unclearHold: %+v", b)
	}
	for range 2 { // off with nothing left, the loop looks every offQuiet; the VM lands at the second
		h.clk.Add(offQuiet + time.Second)
		h.tick()
	}
	ws := h.status().Workers
	i := slices.IndexFunc(ws, func(w api.CloudWorker) bool { return strings.HasPrefix(w.Name, name+"-") })
	if i < 0 || !ws[i].Bake || ws[i].State != api.WorkerGone || len(h.fake.Live()) != 0 {
		t.Fatalf("late VM not adopted and deleted: %+v %v", ws, h.fake.Live())
	}
}

// A restart mid-bake (its goroutine lost): the record stays live, and the loop deletes the VM
// and confirms it gone, also between the script's end and the capture.
func TestCloudBakeRestart(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.offForBake()
	h.fake.BakeHang = true
	h.bake("fake1")
	waitFor(t, func() bool { b := bakes(h.status()); return len(b) == 1 && b[0].ID != "" })
	h.restartCloud()
	h.tick()
	b := bakes(h.status())[0]
	if b.State != api.WorkerGone || !strings.Contains(b.Reason, "does not run any more") || len(h.fake.Live()) != 0 {
		t.Fatalf("after a restart mid-bake: %+v %v", b, h.fake.Live())
	}
	h.fake.ReleaseBake() // the lost goroutine of the server before
	h.srv.cloud.bg.Wait()

	// In the capture: the VM is stopped and still there.
	h.fake.BakeHang = false
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.fake.SetHook(func(op, arg string) {
		if op == "bake-capture" {
			once.Do(func() { close(reached) })
			<-release
		}
	})
	h.bake("fake1")
	<-reached
	b = bakes(h.status())[0]
	if b.State != api.WorkerStarting || b.ID == "" {
		t.Fatalf("in the capture: %+v", b)
	}
	h.restartCloud()
	h.tick()
	if b := bakes(h.status())[0]; b.State != api.WorkerGone || len(h.fake.Live()) != 0 {
		t.Fatalf("after a restart in the capture: %+v %v", b, h.fake.Live())
	}
	close(release)
	h.srv.cloud.bg.Wait()
	h.fake.SetHook(nil)

	// Killed between the record and the provider's answer: no id. The loop holds the slot and
	// looks the VM up by name; when it lands, it is deleted.
	name := h.srv.cloud.prefix + cloud.BakeTag + "crash1"
	h.clk.Add(time.Second)
	rec := api.CloudWorker{Name: name, Provider: "fake1", Size: "small", State: api.WorkerCreating, Bake: true, CPUs: 2, CreatedAt: h.clk.Now()}
	if err := h.srv.store.CreateCloudWorker(context.Background(), api.DefaultOrg, rec, nil); err != nil {
		t.Fatal(err)
	}
	h.restartCloud()
	h.tick()
	if b := bakes(h.status())[0]; b.Name != name || b.State != api.WorkerDraining || b.HeldUntil == nil {
		t.Fatalf("crashed mid-create: %+v", b)
	}
	if e, _ := h.fail("PUT", "/v1/cloud/config", h.admin, api.CloudConfig{Providers: []api.CloudProvider{}}, api.CodeConflict); !strings.Contains(e.Message, "never confirmed") {
		t.Fatalf("provider removed while the VM may land: %+v", e)
	}
	if _, err := h.fake.Provision(context.Background(), cloud.WorkerSpec{Name: name, Size: "small"}); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if b := bakes(h.status())[0]; b.State != api.WorkerGone || b.ID == "" || len(h.fake.Live()) != 0 {
		t.Fatalf("landed VM not deleted: %+v %v", b, h.fake.Live())
	}
	h.call("PUT", "/v1/cloud/config", h.admin, api.CloudConfig{Providers: []api.CloudProvider{}}, &api.CloudConfig{})
}

// The network is tidied only while no record is there, and a bake started while a tidy runs
// waits for it and then marks the network to be tidied again.
func TestCloudBakeVsTidy(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.offForBake()
	h.tick()
	if h.fake.Tidies != 1 {
		t.Fatalf("tidies: %d", h.fake.Tidies)
	}
	// While a bake runs, no tidy.
	h.fake.BakeHang = true
	h.bake("fake1")
	h.clk.Add(offQuiet + time.Second)
	h.tick()
	if h.fake.Tidies != 1 {
		t.Fatalf("tidied while a bake runs: %d", h.fake.Tidies)
	}
	h.fake.ReleaseBake()
	h.srv.cloud.bg.Wait()
	h.fake.BakeHang = false
	h.tick()
	if h.fake.Tidies != 2 {
		t.Fatalf("not tidied after the bake: %d", h.fake.Tidies)
	}

	// A bake asked for while the tidy runs.
	h.clk.Add(offQuiet + time.Second)
	h.srv.cloud.mu.Lock()
	h.srv.cloud.tidied["fake1"] = false
	h.srv.cloud.mu.Unlock()
	var asked sync.WaitGroup
	h.fake.SetHook(func(op, arg string) {
		if op != "tidy" {
			return
		}
		ws, _ := h.srv.store.CloudWorkers(context.Background(), api.DefaultOrg)
		if len(live(api.CloudStatus{Workers: ws})) > 0 {
			t.Errorf("tidy with a live record: %+v", ws)
		}
		asked.Add(1)
		go func() {
			defer asked.Done()
			h.do("POST", "/v1/cloud/bake", h.admin, api.CloudBakeRequest{Provider: "fake1"})
		}()
		time.Sleep(50 * time.Millisecond) // the bake waits for the tidy
	})
	h.tick()
	asked.Wait()
	h.srv.cloud.bg.Wait()
	h.fake.SetHook(nil)
	if n := len(bakes(h.status())); n != 2 {
		t.Fatalf("bakes: %d", n)
	}
	tidies := h.fake.Tidies
	h.tick() // the bake's network: tidied again
	if h.fake.Tidies != tidies+1 {
		t.Fatalf("not tidied again after a bake during the tidy: %d then %d", tidies, h.fake.Tidies)
	}
}

// Off is always accepted, with a bake that runs and with one that hangs; either way its VM is
// deleted and its record goes. Removing a bake's VM by hand ends the bake.
func TestCloudBakeOff(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.offForBake()
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)

	// It runs, and ends.
	h.fake.BakeHang = true
	h.bake("fake1")
	cfg.MaxWorkers = 3
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &api.CloudConfig{})
	h.fake.ReleaseBake()
	h.srv.cloud.bg.Wait()
	h.tick()
	if b := bakes(h.status())[0]; b.State != api.WorkerGone || len(h.fake.Live()) != 0 {
		t.Fatalf("after a bake ended: %+v %v", b, h.fake.Live())
	}

	// It hangs past its time limit: the loop takes it over.
	h.bake("fake1")
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &api.CloudConfig{})
	h.tick()
	if b := bakes(h.status())[0]; b.State != api.WorkerStarting {
		t.Fatalf("a running bake's VM taken over early: %+v", b)
	}
	h.clk.Add(bakeTimeout + creatingGrace + time.Minute)
	h.tick()
	if b := bakes(h.status())[0]; b.State != api.WorkerGone || len(h.fake.Live()) != 0 {
		t.Fatalf("a stuck bake's VM is left: %+v %v", b, h.fake.Live())
	}
	h.srv.cloud.bg.Wait() // the loop ended the bake too

	// Removed by hand: the bake ends, its VM goes.
	h.bake("fake1")
	name := bakes(h.status())[0].Name
	h.call("POST", "/v1/cloud/workers/remove", h.admin, api.CloudRemoveRequest{Name: name}, &api.CloudStatus{})
	h.srv.cloud.bg.Wait()
	if b := bakes(h.status())[0]; b.Name != name || b.State != api.WorkerGone || len(h.fake.Live()) != 0 {
		t.Fatalf("after removing a bake's VM: %+v %v", b, h.fake.Live())
	}
}

// A pass of the loop right after a bake's record is written, before the bake runs, leaves the
// record and its VM to the bake.
func TestCloudBakeStartNotTakenOver(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.offForBake()
	h.stopLoops() // the store is swapped below
	h.srv.cloud.mu.Lock()
	h.srv.cloud.stopping = false
	h.srv.cloud.life, h.srv.cloud.stop = context.WithCancel(context.Background())
	h.srv.cloud.mu.Unlock()
	defer h.srv.cloud.stop()
	var once sync.Once
	var tickErr error
	h.srv.store = &chaosStore{Store: h.srv.store, down: new(atomic.Bool), hook: func(op string) {
		if op == "created" {
			once.Do(func() { tickErr = h.srv.cloudTick(context.Background(), api.DefaultOrg) })
		}
	}}
	h.fake.BakeHang = true
	h.bake("fake1")
	waitFor(t, func() bool { b := bakes(h.status()); return len(b) == 1 && b[0].ID != "" })
	b := bakes(h.status())[0]
	if tickErr != nil || b.State != api.WorkerStarting || len(h.fake.Live()) != 1 {
		t.Fatalf("a bake taken over as it started: %v %+v %v", tickErr, b, h.fake.Live())
	}
	h.fake.ReleaseBake()
	h.srv.cloud.bg.Wait()
}

// A bake that ends during a pass, its delete failing, keeps the loop awake: the pass saw it
// running, but must not go quiet for minutes on that, or the delete's retry waits as long.
func TestCloudBakeEndsDuringQuietCheck(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.offForBake()
	h.fake.BakeHang = true
	h.bake("fake1")
	waitFor(t, func() bool { b := bakes(h.status()); return len(b) == 1 && b[0].ID != "" })
	b := bakes(h.status())[0]
	ended := false
	h.srv.cloud.offCounted = func() {
		if ended {
			return
		}
		// The pass has counted the bake as running; it ends now, its delete refused.
		ended = true
		h.fake.FailDestroy(errors.New("delete refused for now"))
		if !h.srv.cloud.endBake(b) {
			t.Error("the bake did not run")
		}
		h.srv.cloud.bg.Wait()
	}
	h.tick()
	h.srv.cloud.offCounted = nil
	if b := bakes(h.status())[0]; !ended || b.State != api.WorkerDraining || b.LastError == "" {
		t.Fatalf("after its end: %+v (ended %v)", b, ended)
	}
	// The next pass, 15 s on, retries the delete.
	h.fake.FailDestroy(nil)
	h.clk.Add(15 * time.Second)
	h.tick()
	if b := bakes(h.status())[0]; b.State != api.WorkerGone || len(h.fake.Live()) != 0 {
		t.Fatalf("the retry waited: %+v, VMs %v", b, h.fake.Live())
	}
}
