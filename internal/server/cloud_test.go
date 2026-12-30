package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
	"github.com/sunamity/pitlane/internal/cloud/cloudtest"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

type cloudHarness struct {
	*harness
	clk  *fakeClock
	fake *cloudtest.Fake
	cred string
}

// newCloudHarness is a server with the public TLS listener, a fake provider "fake1" turned on,
// and the demo project; the control loop runs only when the test calls tick.
func newCloudHarness(t *testing.T, cfg api.CloudConfig) *cloudHarness {
	clk := &fakeClock{now: time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)}
	h := newHarnessSetup(t, Options{Now: clk.Now, PublicURL: "https://pitlane.example.com", PublicTLS: true, Version: "test"},
		func(s *Server) { s.cloud.every = time.Hour })
	cred := "cred-" + t.Name()
	if cfg.Providers == nil {
		cfg.Enabled = true
		cfg.Providers = []api.CloudProvider{{Name: "fake1", Kind: cloudtest.Kind, Credential: cred}}
	}
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &api.CloudConfig{})
	return &cloudHarness{harness: h, clk: clk, cred: cred}
}

func (h *cloudHarness) tick() api.CloudStatus {
	h.t.Helper()
	if err := h.srv.cloudTick(context.Background(), api.DefaultOrg); err != nil {
		h.t.Fatal(err)
	}
	h.fake = cloudtest.Get(h.cred)
	var st api.CloudStatus
	h.call("GET", "/v1/cloud", h.admin, nil, &st)
	return st
}

// restartCloud plays a server restart for the control loop: what it held in memory (creates in
// flight, backoffs, images, connectors) is lost, and it starts now. The records and VMs stay.
func (h *cloudHarness) restartCloud() {
	h.srv.cloud.mu.Lock()
	defer h.srv.cloud.mu.Unlock()
	h.srv.cloud.reset(h.srv.now())
}

// setEnabled turns cloud overflow on or off, the config otherwise as it is.
func (h *cloudHarness) setEnabled(on bool) {
	h.t.Helper()
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.Enabled = on
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
}

// bakeWhileOff bakes fake1's image by hand with overflow off (so no queued job holds it back),
// waits for the bake, and turns overflow on again.
func (h *cloudHarness) bakeWhileOff() {
	h.t.Helper()
	h.tick() // connects the fake
	h.setEnabled(false)
	h.call("POST", "/v1/cloud/bake", h.admin, api.CloudBakeRequest{Provider: "fake1"}, &api.CloudStatus{})
	h.srv.cloud.bg.Wait()
	h.setEnabled(true)
}

func (h *cloudHarness) submit(n int, cost api.Cost) { h.submitTimeout(n, cost, "") }

// submitTimeout submits n jobs whose scope has that timeout (the scheduler's duration guess while
// it has no history).
func (h *cloudHarness) submitTimeout(n int, cost api.Cost, timeout string) {
	h.t.Helper()
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Scopes: map[string]api.ScopeSpec{"unit": {Command: "make unit", Cost: cost, Timeout: timeout}}}
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	src := gittest.New(h.t)
	commit := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	for range n {
		never := ""
		h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: commit, DedupeKey: &never}, &api.SubmitResult{})
	}
}

var codeRE = regexp.MustCompile(`PITLANE_JOIN_CODE=(plj_[A-Za-z0-9_-]+)`)

// joinWorker joins the machine of a started worker with the code from its boot script.
func (h *cloudHarness) joinWorker(name string) string {
	h.t.Helper()
	script, _ := h.fake.Script(name)
	m := codeRE.FindStringSubmatch(script)
	if m == nil {
		h.t.Fatalf("no join code in the boot script of %s:\n%s", name, script)
	}
	var res api.JoinResult
	h.call("POST", "/v1/machines/join", "", api.JoinRequest{Code: m[1], Name: name, Budget: api.Budget{CPUs: 4, Memory: "12GiB"},
		Platform: "linux/amd64", Version: "test", Labels: []string{"cloud", "fake1"}}, &res)
	if res.Machine.CloudWorker != name {
		h.t.Fatalf("joined machine is not marked as the cloud worker: %+v", res.Machine)
	}
	return res.Token
}

func live(st api.CloudStatus) []api.CloudWorker {
	var out []api.CloudWorker
	for _, w := range st.Workers {
		if w.State != api.WorkerGone {
			out = append(out, w)
		}
	}
	return out
}

// The credential is write-only, stored sealed, and kept by a put without one.
func TestCloudConfigCredential(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	var got api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &got)
	if len(got.Providers) != 1 || got.Providers[0].Credential != "" || !got.Providers[0].CredentialSet {
		t.Fatalf("config get: %+v", got)
	}
	stored, _ := h.srv.store.CloudConfig(context.Background(), api.DefaultOrg)
	if c := stored.Providers[0].Credential; !strings.HasPrefix(c, sealedPrefix) || strings.Contains(c, h.cred) {
		t.Fatalf("stored credential not sealed: %q", c)
	}
	// A put without a credential keeps it; the connector still opens it.
	got.Providers[0].MaxWorkers = 1
	h.call("PUT", "/v1/cloud/config", h.admin, got, &got)
	if !got.Providers[0].CredentialSet {
		t.Fatal("credential lost by a put without one")
	}
	h.tick()
	if h.fake == nil {
		t.Fatal("the connector was not made with the stored credential")
	}
	// Refused: unknown kind, bad durations, duplicate names, a kind's bad settings.
	for _, bad := range []api.CloudConfig{
		{Providers: []api.CloudProvider{{Name: "x", Kind: "nope"}}},
		{ScaleUpWhenWaitExceeds: "soon", Providers: []api.CloudProvider{}},
		{ScaleUpWhenWaitExceeds: "0s", Providers: []api.CloudProvider{}},
		{Providers: []api.CloudProvider{{Name: "a", Kind: cloudtest.Kind}, {Name: "a", Kind: cloudtest.Kind}}},
		{Providers: []api.CloudProvider{{Name: "u", Kind: "ubicloud"}}}, // no project_id
		{Providers: []api.CloudProvider{{Name: "a", Kind: cloudtest.Kind, Sizes: []api.CloudSize{{Name: "huge"}}}}},
	} {
		h.fail("PUT", "/v1/cloud/config", h.admin, bad, api.CodeBadRequest)
	}
	// Only admins.
	op := h.token("op", "operate")
	h.fail("GET", "/v1/cloud/config", op, nil, api.CodeForbidden)
}

// The whole life of a worker: demand starts one, right-sized; it joins with its one-time code
// and is marked provisioned; its boot time is recorded; idle past the timeout it is drained,
// deleted at the provider and removed as a machine.
func TestCloudWorkerLifecycle(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.submit(2, api.Cost{CPUs: 1, Memory: "2GiB"}) // no machine of the org's own: overflow at once
	st := h.tick()
	ws := live(st)
	if len(ws) != 1 || ws[0].Size != "small" || ws[0].State != api.WorkerStarting || !strings.Contains(st.Decision, "starting small on fake1 for 2 jobs") {
		t.Fatalf("scale-up: %+v", st)
	}
	// What the web UI shows: the jobs it is for, when it is given up, the settings in force.
	if w := ws[0]; len(w.Jobs) != 2 || w.WaitS != 0 || w.RemoveAt == nil || !w.RemoveAt.Equal(w.CreatedAt.Add(cloud.DefaultBootTimeout)) ||
		st.WaitExceeds != "1h" || st.MaxWorkers != cloud.DefaultMaxWorkers || st.Providers[0].IdleTimeout != "1m" || !st.Providers[0].CredentialSet ||
		len(st.Providers[0].Sizes) == 0 || len(st.Providers[0].Offered) < len(st.Providers[0].Sizes) {
		t.Fatalf("status for the UI: %+v", st)
	}
	name := ws[0].Name
	if !strings.HasPrefix(name, h.srv.cloud.prefix+"w") {
		t.Fatalf("worker name %q lacks the prefix %q", name, h.srv.cloud.prefix)
	}
	script, image := h.fake.Script(name)
	// No baked image (the test server is no release): the worker installs at boot.
	if image != "" || !strings.Contains(script, "https://pitlane.example.com/install.sh") || !strings.Contains(script, "--label cloud --label fake1") {
		t.Fatalf("boot script (image %q):\n%s", image, script)
	}
	// Cooldown: more demand does not start another one at once, nor while it boots with room.
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	if st := h.tick(); len(live(st)) != 1 {
		t.Fatalf("second worker during cooldown: %+v", st)
	}

	h.clk.Add(70 * time.Second)
	mtok := h.joinWorker(name)
	st = h.tick()
	w := live(st)[0]
	if w.State != api.WorkerJoined || w.BootS != 70 || st.BootS != 70 {
		t.Fatalf("joined: %+v (estimate %v)", w, st.BootS)
	}
	var ms []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	found := false
	for _, m := range ms {
		found = found || m.Name == name && m.CloudWorker == name
	}
	if !found {
		t.Fatalf("machine of the worker: %+v", ms)
	}

	// It takes a job: first lease recorded.
	var l api.Lease
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "12GiB"}, WaitMs: 2000, Running: []string{}}, &l)
	if l.JobID == "" {
		t.Fatal("the worker got no job")
	}
	h.clk.Add(5 * time.Second)
	if w := live(h.tick())[0]; w.FirstLeaseS != 70 || w.IdleSince != nil || w.RemoveAt != nil { // the lease itself, not the next tick
		t.Fatalf("first lease: %+v", w)
	}

	// The job is cancelled; the queue is emptied; idle past idle_timeout and min_lifetime: drained,
	// then deleted.
	var jobs []api.Job
	h.call("GET", "/v1/jobs?state=queued,running", h.admin, nil, &jobs)
	for _, j := range jobs {
		h.call("POST", "/v1/jobs/"+j.ID+"/cancel", h.admin, map[string]any{}, &map[string]any{})
	}
	h.call("DELETE", "/v1/machines/"+name, h.admin, nil, nil) // the machine goes; the loop removes its VM
	st = h.tick()
	if len(live(st)) != 0 || st.Workers[0].Reason != "its machine was removed" {
		t.Fatalf("worker of a removed machine: %+v", st.Workers)
	}
	if _, ok := h.fake.Live()[name]; ok {
		t.Fatal("VM of a removed machine still exists")
	}
}

// Idle drain and delete, and min_lifetime.
func TestCloudIdleScaleDown(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	name := live(h.tick())[0].Name
	h.joinWorker(name)
	// The job goes away before the worker takes it.
	var jobs []api.Job
	h.call("GET", "/v1/jobs?state=queued", h.admin, nil, &jobs)
	h.call("POST", "/v1/jobs/"+jobs[0].ID+"/cancel", h.admin, map[string]any{}, &map[string]any{})
	if w := live(h.tick())[0]; w.State != api.WorkerJoined || w.IdleSince == nil || w.RemoveAt == nil || !w.RemoveAt.Equal(w.IdleSince.Add(cloud.DefaultIdleTimeout)) {
		t.Fatalf("idle: %+v", w)
	}
	h.clk.Add(cloud.DefaultIdleTimeout)
	if w := live(h.tick())[0]; w.State != api.WorkerDraining || !strings.HasPrefix(w.Reason, "idle for") {
		t.Fatalf("not drained when idle: %+v", w)
	}
	st := h.tick()
	if len(live(st)) != 0 || st.Workers[0].State != api.WorkerGone {
		t.Fatalf("not deleted after the drain: %+v", st.Workers)
	}
	if len(h.fake.Live()) != 0 {
		t.Fatalf("VM left: %v", h.fake.Live())
	}
	var ms []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	if len(ms) != 0 {
		t.Fatalf("machine left: %+v", ms)
	}
}

// A worker that never joins is deleted at boot_timeout and its provider backs off; a VM with
// the server's prefix and no record is deleted; a provider that fails backs off.
func TestCloudBootTimeoutOrphansBackoff(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	name := live(h.tick())[0].Name
	h.fake.Add(h.srv.cloud.prefix + "wstray1")
	h.fake.Add("someone-elses-vm")
	h.clk.Add(time.Minute)
	h.tick()
	if _, ok := h.fake.Live()[h.srv.cloud.prefix+"wstray1"]; ok {
		t.Fatal("orphan not deleted")
	}
	if _, ok := h.fake.Live()["someone-elses-vm"]; !ok {
		t.Fatal("a VM without the prefix was deleted")
	}
	h.clk.Add(cloud.DefaultBootTimeout)
	st := h.tick()
	if i := slices.IndexFunc(st.Workers, func(w api.CloudWorker) bool { return w.Name == name }); len(live(st)) != 0 || i < 0 ||
		!strings.Contains(st.Workers[i].Reason, "did not join") {
		t.Fatalf("boot timeout: %+v", st.Workers)
	}
	if _, ok := h.fake.Live()[name]; ok {
		t.Fatal("VM that never joined not deleted")
	}
	if st.Providers[0].BackoffUntil == nil {
		t.Fatalf("no backoff after a failed boot: %+v", st.Providers)
	}
	// While it backs off, nothing starts; after, the next try fails at the provider: backoff doubles.
	h.clk.Add(30 * time.Second)
	if st := h.tick(); len(live(st)) != 0 {
		t.Fatalf("started during backoff: %+v", st)
	}
	h.clk.Add(45 * time.Second)
	h.fake.FailNext = fmt.Errorf("%w: quota", cloud.ErrRefused)
	st = h.tick()
	if len(live(st)) != 0 || st.Providers[0].BackoffUntil == nil || !st.Providers[0].BackoffUntil.After(h.clk.Now().Add(time.Minute)) {
		t.Fatalf("after a refused start: %+v", st)
	}
}

// A start without a clear answer (a timeout) keeps the worker's record: the VM may exist. It is
// drained once the provider's list has not shown it for creatingGrace, holds its slot until
// unclearHold, and is given up then.
func TestCloudUnclearStart(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.tick() // no demand yet: makes the connector
	h.fake.FailNext = context.DeadlineExceeded
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	ws := live(h.tick())
	if len(ws) != 1 || ws[0].State != api.WorkerCreating || !strings.Contains(ws[0].Reason, "unclear") {
		t.Fatalf("after a timeout: %+v", ws)
	}
	name := ws[0].Name
	h.clk.Add(creatingGrace + time.Second)
	ws = live(h.tick())
	if len(ws) != 1 || ws[0].State != api.WorkerDraining || ws[0].HeldUntil == nil || !ws[0].HeldUntil.Equal(ws[0].UnclearAt.Add(unclearHold)) {
		t.Fatalf("not held after creatingGrace: %+v", ws)
	}
	h.clk.Add(unclearHold)
	for _, w := range h.tick().Workers {
		if w.Name == name && (w.State != api.WorkerGone || !strings.Contains(w.Reason, "never made it")) {
			t.Fatalf("a VM the provider never showed: %+v", w)
		}
	}
}

// Off: nothing happens; no public TLS: no worker could join, so none starts.
func TestCloudOffAndNoTLS(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.Enabled = false
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
	h.submit(8, api.Cost{CPUs: 1, Memory: "1GiB"})
	h.clk.Add(time.Hour)
	if st := h.tick(); len(st.Workers) != 0 || !strings.HasPrefix(st.Decision, "off") {
		t.Fatalf("off: %+v", st)
	}
	cfg.Enabled = true
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
	h.srv.opts.PublicTLS = false
	if st := h.tick(); len(st.Workers) != 0 || len(st.Notes) == 0 || !strings.Contains(st.Notes[0], "public TLS") {
		t.Fatalf("without TLS: %+v", st)
	}
}

// Off, the loop still reconciles: an orphan VM goes at once, a busy worker is drained and
// deleted once its job ends (never while it runs one), then the provider's network goes, and
// every deletion shows in cloud.status.
func TestCloudOffReconciles(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.submit(1, api.Cost{CPUs: 1, Memory: "2GiB"})
	name := live(h.tick())[0].Name
	h.clk.Add(70 * time.Second)
	mtok := h.joinWorker(name)
	h.tick()
	var l api.Lease
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "12GiB"}, WaitMs: 2000, Running: []string{}}, &l)
	if l.JobID == "" {
		t.Fatal("the worker got no job")
	}
	orphan := h.fake.Prefix + "wleftover"
	if _, err := h.fake.Provision(context.Background(), cloud.WorkerSpec{Name: orphan, Size: "small"}); err != nil {
		t.Fatal(err)
	}

	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.Enabled = false
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
	st := h.tick()
	vms := h.fake.Live()
	if _, ok := vms[orphan]; ok {
		t.Fatal("orphan VM kept while off")
	}
	if _, ok := vms[name]; !ok || live(st)[0].State != api.WorkerDraining || !strings.HasPrefix(st.Decision, "off: 1 workers finish") {
		t.Fatalf("busy worker while off: %+v %v", st, vms)
	}

	h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, mtok, api.Report{State: api.StatePassed, ExitCode: new(int)}, nil)
	st = h.tick()
	if len(live(st)) != 0 || len(h.fake.Live()) != 0 {
		t.Fatalf("idle worker while off: %+v %v", st.Workers, h.fake.Live())
	}
	// removed= leaves the history out, but its count and cost still cover it.
	var whole, brief api.CloudStatus
	h.call("GET", "/v1/cloud", h.admin, nil, &whole)
	h.call("GET", "/v1/cloud?removed=0", h.admin, nil, &brief)
	if len(whole.Workers) != 2 || len(brief.Workers) != 0 || brief.Removed != 2 || brief.Removed != whole.Removed || brief.RemovedCost != whole.RemovedCost {
		t.Fatalf("removed workers: %+v, without them %+v", whole, brief)
	}
	h.tick()
	h.tick()
	if h.fake.Tidies != 1 {
		t.Fatalf("tidies: %d", h.fake.Tidies)
	}
	var texts []string
	for _, a := range h.tick().Actions {
		texts = append(texts, a.Text)
	}
	got := strings.Join(texts, "\n")
	for _, want := range []string{"deleting worker " + orphan + " on fake1: orphan VM: no worker record owns it", "deleting worker " + name + " on fake1: cloud overflow is off", "deleted network"} {
		if !strings.Contains(got, want) {
			t.Fatalf("actions lack %q:\n%s", want, got)
		}
	}
}

// A cloud worker joins marked as one (the scheduler ranks the org's own machines above it, see
// sched.TestHoldBaseOverProvisioned); a machine joined by invite is not.
func TestCloudWorkerMarked(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	name := live(h.tick())[0].Name
	h.joinWorker(name)
	var inv api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{}, &inv)
	h.call("POST", "/v1/machines/join", "", api.JoinRequest{Code: inv.Code, Name: "base", Budget: api.Budget{CPUs: 4, Memory: "8GiB"},
		Platform: "linux/amd64", Version: "test"}, &api.JoinResult{})
	var ms []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	marks := map[string]string{}
	for _, m := range ms {
		marks[m.Name] = m.CloudWorker
	}
	if len(ms) != 2 || marks[name] != name || marks["base"] != "" {
		t.Fatalf("machines: %+v", marks)
	}
}

// With both polling, a fresh job goes to the org's own machine, never the cloud worker (the
// tier holds for hold_max after the job is queued).
func TestCloudBasePreferred(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	ctok := h.joinWorker(live(h.tick())[0].Name)
	var jobs []api.Job
	h.call("GET", "/v1/jobs?state=queued", h.admin, nil, &jobs)
	for _, j := range jobs {
		h.call("POST", "/v1/jobs/"+j.ID+"/cancel", h.admin, map[string]any{}, &map[string]any{})
	}
	var inv api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{}, &inv)
	var base api.JoinResult
	h.call("POST", "/v1/machines/join", "", api.JoinRequest{Code: inv.Code, Name: "base", Budget: api.Budget{CPUs: 4, Memory: "8GiB"},
		Platform: "linux/amd64", Version: "test"}, &base)

	poll := func(tok string, budget api.BudgetUpdate) <-chan int {
		got := make(chan int, 1)
		go func() {
			resp, _ := h.do("POST", "/v1/machine/lease", tok, api.LeaseRequest{Budget: budget, WaitMs: 3000, Running: []string{}})
			got <- resp.StatusCode
		}()
		return got
	}
	b := poll(base.Token, api.BudgetUpdate{CPUs: 4, Memory: "8GiB"})
	c := poll(ctok, api.BudgetUpdate{CPUs: 4, Memory: "12GiB"})
	time.Sleep(300 * time.Millisecond) // both are waiting
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	if code := <-b; code != http.StatusOK {
		t.Fatalf("the base machine: %d, want a lease", code)
	}
	if code := <-c; code != http.StatusNoContent {
		t.Fatalf("the cloud worker: %d, want none", code)
	}
}

// Only a job the org's own machines are not predicted to start before it has waited
// scale_up_when_wait_exceeds starts a worker: one just queued and predicted in 30m starts none;
// one predicted in 2h does.
func TestCloudWaitThreshold(t *testing.T) {
	for _, tc := range []struct {
		timeout string
		workers int
	}{{"30m", 0}, {"2h", 1}} {
		t.Run(tc.timeout, func(t *testing.T) {
			h := newCloudHarness(t, api.CloudConfig{})
			var inv api.InviteResult
			h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{}, &inv)
			var base api.JoinResult
			h.call("POST", "/v1/machines/join", "", api.JoinRequest{Code: inv.Code, Name: "base", Budget: api.Budget{CPUs: 2, Memory: "4GiB"},
				Platform: "linux/amd64", Version: "test"}, &base)
			// The base machine runs one job; the next waits for it to end (its timeout, no history).
			h.submitTimeout(2, api.Cost{CPUs: 2, Memory: "2GiB"}, tc.timeout)
			var l api.Lease
			h.call("POST", "/v1/machine/lease", base.Token, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 2, Memory: "4GiB"}, WaitMs: 1000, Running: []string{}}, &l)
			if l.JobID == "" {
				t.Fatal("the base machine got no job")
			}
			st := h.tick()
			if len(live(st)) != tc.workers {
				t.Fatalf("workers: %d, want %d (%s)", len(live(st)), tc.workers, st.Decision)
			}
			if tc.workers == 0 && !strings.Contains(st.Decision, "before they have waited scale_up_when_wait_exceeds (1h0m0s)") {
				t.Fatalf("decision: %s", st.Decision)
			}
		})
	}
}

// A release server bakes the provider's image once and starts workers from it with a join-only
// script.
func TestCloudBakedImage(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.srv.opts.Version = "v1.2.3"
	for _, f := range []string{"pitlane-linux-amd64", "pitlane-base-linux-amd64.tar", "SHA256SUMS", "SHA256SUMS.sig"} {
		writeDownload(t, h.srv, "v1.2.3", f)
	}
	h.bakeWhileOff()
	if h.fake.Bakes != 1 {
		t.Fatalf("bakes: %d", h.fake.Bakes)
	}
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	st := h.tick()
	if st.Providers[0].Image != "img@v1.2.3" {
		t.Fatalf("image: %+v", st.Providers)
	}
	w := live(st)[0]
	script, image := h.fake.Script(w.Name)
	if image != "img@v1.2.3" || w.Image != image || strings.Contains(script, "install.sh") || !strings.Contains(script, "/usr/local/bin/pitlane machine join") {
		t.Fatalf("worker from the image %q:\n%s", image, script)
	}
	if h.fake.Bakes != 1 {
		t.Fatalf("baked again: %d", h.fake.Bakes)
	}
}

// A failed bake is reported with the provider's answer, and workers fall back to installing at boot.
func TestCloudBakeFailureShown(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.tick() // connects the fake; a "test" server bakes nothing
	h.srv.opts.Version = "v1.2.3"
	for _, f := range []string{"pitlane-linux-amd64", "pitlane-base-linux-amd64.tar", "SHA256SUMS", "SHA256SUMS.sig"} {
		writeDownload(t, h.srv, "v1.2.3", f)
	}
	h.fake.BakeErr = errors.New("400 InvalidRequest: Validation failed for following fields: billing_info")
	h.bakeWhileOff()
	st := h.tick()
	p := st.Providers[0]
	if !strings.Contains(p.Bake, "image build of v1.2.3 failed") || !strings.Contains(p.BakeError, "billing_info") {
		t.Fatalf("bake status: %+v", p)
	}
	if !slices.ContainsFunc(st.Notes, func(n string) bool { return strings.Contains(n, "billing_info") }) {
		t.Fatalf("notes: %q", st.Notes)
	}
}

// Shutdown does not wait for a running bake: it ends it, and the bake deletes its VM. A bake VM
// a killed server left behind is deleted as an orphan.
func TestCloudBakeShutdown(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.tick() // connects the fake; a "test" server bakes nothing
	h.srv.opts.Version = "v1.2.3"
	for _, f := range []string{"pitlane-linux-amd64", "pitlane-base-linux-amd64.tar", "SHA256SUMS", "SHA256SUMS.sig"} {
		writeDownload(t, h.srv, "v1.2.3", f)
	}
	h.fake.BakeHang = true
	h.setEnabled(false)
	h.call("POST", "/v1/cloud/bake", h.admin, api.CloudBakeRequest{Provider: "fake1"}, &api.CloudStatus{})
	waitFor(t, func() bool { vms, _ := h.fake.List(context.Background()); return len(vms) == 1 })
	h.stopRun()
	select {
	case <-h.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown still waits for the bake")
	}
	if vms, _ := h.fake.List(context.Background()); len(vms) != 0 {
		t.Fatalf("bake VM left behind: %v", vms)
	}
	// Stopped, no bake starts any more (an API call that arrives late).
	if err := h.srv.startBake(context.Background(), api.DefaultOrg, api.CloudProvider{Name: "fake1", Kind: cloudtest.Kind}, h.fake); err == nil || !strings.Contains(err.Error(), "stopping") {
		t.Fatalf("a bake started after shutdown: %v", err)
	}
	h.srv.cloud.stopping = false // the rest plays a fresh server

	// A bake VM no running bake owns (its server was killed) is deleted.
	if _, err := h.fake.Provision(context.Background(), cloud.WorkerSpec{Name: h.fake.Prefix + cloud.BakeTag + "old", Size: "bake"}); err != nil {
		t.Fatal(err)
	}
	h.fake.BakeHang = false
	h.srv.cloud.bakes = map[bakeID]*bake{} // a fresh server
	h.tick()
	vms, _ := h.fake.List(context.Background())
	for _, vm := range vms {
		if strings.HasSuffix(vm.Name, cloud.BakeTag+"old") {
			t.Fatalf("orphan bake VM kept: %v", vms)
		}
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}

func writeDownload(t *testing.T, s *Server, version, name string) {
	t.Helper()
	dir := filepath.Join(s.opts.DownloadsDir, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// joinedBusy starts one worker for one job, joins it and leases it the job: the worker's name,
// its machine token and the lease.
func (h *cloudHarness) joinedBusy() (string, string, api.Lease) {
	h.t.Helper()
	h.submit(1, api.Cost{CPUs: 1, Memory: "2GiB"})
	name := live(h.tick())[0].Name
	h.clk.Add(30 * time.Second)
	mtok := h.joinWorker(name)
	h.tick()
	var l api.Lease
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "12GiB"}, WaitMs: 2000, Running: []string{}}, &l)
	if l.JobID == "" {
		h.t.Fatal("the worker got no job")
	}
	return name, mtok, l
}

// Overflow off: a worker that is still there takes no new job, and is deleted only once the
// job it runs has ended.
func TestCloudOffTakesNoNewJob(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	name, mtok, l := h.joinedBusy()
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"}) // only a cloud worker could run it
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.Enabled = false
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
	if res, body := h.do("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "12GiB"}, WaitMs: 200,
		Running: []string{l.JobID}}); res.StatusCode != http.StatusNoContent {
		t.Fatalf("a cloud worker took a new job while overflow is off: %d %s", res.StatusCode, body)
	}
	h.tick()
	if _, ok := h.fake.Live()[name]; !ok {
		t.Fatal("a worker running a job was deleted")
	}
	h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, mtok, api.Report{State: api.StatePassed, ExitCode: new(int)}, nil)
	h.tick()
	if _, ok := h.fake.Live()[name]; ok {
		t.Fatal("the worker was not deleted once its job ended")
	}
}

// A VM the provider reports failed is deleted only once its machine runs no job (the lease
// times out, or the job ends); until then it drains.
func TestCloudFailedVMWithLease(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	name, mtok, l := h.joinedBusy()
	h.fake.Set(name, cloud.StateFailed, nil)
	st := h.tick()
	if _, ok := h.fake.Live()[name]; !ok || len(live(st)) != 1 || live(st)[0].State != api.WorkerDraining {
		t.Fatalf("a failed VM with a running job: %+v", st.Workers)
	}
	h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, mtok, api.Report{State: api.StatePassed, ExitCode: new(int)}, nil)
	h.tick()
	if _, ok := h.fake.Live()[name]; ok {
		t.Fatal("the failed VM was not deleted once its job ended")
	}
}

// A delete the provider refuses leaves the worker counted: with max_workers 1, no second worker
// starts beside it, and status says why.
func TestCloudFailedDeleteHoldsStarts(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{Enabled: true, MaxWorkers: 1, Providers: []api.CloudProvider{{Name: "fake1", Kind: cloudtest.Kind, Credential: "cred-" + t.Name()}}})
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	name := live(h.tick())[0].Name
	h.fake.FailDestroy(errors.New("provider says no"))
	h.clk.Add(cloud.DefaultBootTimeout + time.Minute) // never joins: given up
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	st := h.tick()
	h.clk.Add(10 * time.Minute)
	st = h.tick()
	if n := len(h.fake.Live()); n != 1 {
		t.Fatalf("%d VMs with max_workers 1 after a refused delete", n)
	}
	if len(live(st)) != 1 || live(st)[0].Name != name || !strings.Contains(strings.Join(st.Notes, "\n"), "provider says no") {
		t.Fatalf("a refused delete: %+v", st)
	}
	h.fake.FailDestroy(nil)
	h.tick()
	if _, ok := h.fake.Live()[name]; ok {
		t.Fatal("the delete was not tried again")
	}
}

// A worker the loop gave up on gets no machine with its join code.
func TestCloudLateJoinRefused(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	name := live(h.tick())[0].Name
	script, _ := h.fake.Script(name)
	h.clk.Add(cloud.DefaultBootTimeout + time.Minute)
	h.tick()
	code := codeRE.FindStringSubmatch(script)[1]
	h.fail("POST", "/v1/machines/join", "", api.JoinRequest{Code: code, Name: name, Budget: api.Budget{CPUs: 4, Memory: "12GiB"},
		Platform: "linux/amd64", Version: "test"}, api.CodeInviteInvalid)
}

// A provider with a worker cannot be removed or moved to another account; once it has none it
// can. A credential is kept only for the same endpoint.
func TestCloudProviderInUse(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	// The Ubicloud provider below lists no VM: removing it or moving it is checked against that.
	h.srv.cloud.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"items":[]}`)), Request: r}, nil
	})}
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	h.tick()
	h.fail("PUT", "/v1/cloud/config", h.admin, api.CloudConfig{Providers: []api.CloudProvider{}}, api.CodeConflict)
	h.fail("PUT", "/v1/cloud/config", h.admin, api.CloudConfig{Providers: []api.CloudProvider{{Name: "fake1", Kind: "ubicloud",
		Ubicloud: &api.UbicloudConfig{ProjectID: "pjother"}}}}, api.CodeConflict)
	h.clk.Add(cloud.DefaultBootTimeout + time.Minute)
	h.tick() // never joined: deleted
	var got api.CloudConfig
	h.call("PUT", "/v1/cloud/config", h.admin, api.CloudConfig{Providers: []api.CloudProvider{}}, &got)

	u := api.CloudConfig{Providers: []api.CloudProvider{{Name: "u", Kind: "ubicloud", Credential: "tok", Ubicloud: &api.UbicloudConfig{ProjectID: "pj1"}}}}
	h.call("PUT", "/v1/cloud/config", h.admin, u, &got)
	u.Providers[0].Credential = ""
	u.Providers[0].Ubicloud.APIURL = "https://elsewhere.example.com"
	h.call("PUT", "/v1/cloud/config", h.admin, u, &got)
	if got.Providers[0].CredentialSet {
		t.Fatal("the credential was kept for another endpoint")
	}
	u.Providers[0].Ubicloud.APIURL = "http://elsewhere.example.com"
	h.fail("PUT", "/v1/cloud/config", h.admin, u, api.CodeBadRequest)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A bake while off (made by hand) makes the provider's network again: the loop tidies it again.
func TestCloudBakeWhileOffTidies(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.Enabled = false
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
	h.tick()
	if h.fake.Tidies != 1 {
		t.Fatalf("tidies: %d", h.fake.Tidies)
	}
	h.srv.opts.Version = "v1.2.3"
	for _, f := range []string{"pitlane-linux-amd64", "pitlane-base-linux-amd64.tar", "SHA256SUMS", "SHA256SUMS.sig"} {
		writeDownload(t, h.srv, "v1.2.3", f)
	}
	h.call("POST", "/v1/cloud/bake", h.admin, api.CloudBakeRequest{Provider: "fake1"}, &api.CloudStatus{})
	h.srv.cloud.bg.Wait()
	h.clk.Add(offQuiet + time.Second)
	h.tick()
	if h.fake.Tidies != 2 {
		t.Fatalf("not tidied again after a bake while off: %d", h.fake.Tidies)
	}
}

// The ready image belongs to the connector it was found with: after a config change it is
// looked up again, not reused.
func TestCloudImageFollowsConfig(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.srv.opts.Version = "v1.2.3"
	for _, f := range []string{"pitlane-linux-amd64", "pitlane-base-linux-amd64.tar", "SHA256SUMS", "SHA256SUMS.sig"} {
		writeDownload(t, h.srv, "v1.2.3", f)
	}
	h.bakeWhileOff()
	if st := h.tick(); st.Providers[0].Image == "" {
		t.Fatalf("no image: %+v", st.Providers)
	}
	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.Providers[0].Credential = "cred-other-" + t.Name() // another account: a fake without the image
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
	h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
	h.tick()
	h.srv.cloud.bg.Wait() // the other account bakes its own image meanwhile
	other := cloudtest.Get("cred-other-" + t.Name())
	for name := range other.Live() {
		// An image there is one the other account baked itself, never one taken over.
		if _, image := other.Script(name); image != "" && !strings.Contains(name, cloud.BakeTag) && other.Bakes == 0 {
			t.Fatalf("a worker on the other account booted from the first account's image %q", image)
		}
	}
}

// The loop plans with every queued job, not a page of them.
func TestCloudSeesWholeQueue(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.submit(101, api.Cost{CPUs: 1, Memory: "1GiB"})
	if st := h.tick(); !strings.HasPrefix(st.Decision, "101 jobs wait") {
		t.Fatalf("decision: %q", st.Decision)
	}
}

// joinOnRead joins a worker right after the nth machine read: a join that lands between the
// loop's read and its next write.
type joinOnRead struct {
	store.Store
	n    int
	join func()
}

func (s *joinOnRead) Machines(ctx context.Context, org string) ([]api.Machine, error) {
	ms, err := s.Store.Machines(ctx, org)
	if s.n--; s.n == 0 {
		s.join() // after the read: the caller does not see it
	}
	return ms, err
}

// A worker that joins while the loop retires it (boot timeout, or an operator's forced remove)
// never keeps a machine on a deleted VM, whichever read the join lands behind.
func TestCloudJoinDuringRetire(t *testing.T) {
	for _, force := range []bool{false, true} {
		for n := 1; n <= 4; n++ {
			h := newCloudHarness(t, api.CloudConfig{})
			h.submit(1, api.Cost{CPUs: 1, Memory: "1GiB"})
			name := live(h.tick())[0].Name
			script, _ := h.fake.Script(name)
			code := codeRE.FindStringSubmatch(script)[1]
			joined := false
			h.stopLoops()
			h.srv.store = &joinOnRead{Store: h.srv.store, n: n, join: func() {
				res, _ := h.do("POST", "/v1/machines/join", "", api.JoinRequest{Code: code, Name: name,
					Budget: api.Budget{CPUs: 4, Memory: "12GiB"}, Platform: "linux/amd64", Version: "test"})
				joined = res.StatusCode == http.StatusOK
			}}
			if force {
				h.do("POST", "/v1/cloud/workers/remove", h.admin, api.CloudRemoveRequest{Name: name, Force: true})
			} else {
				h.clk.Add(cloud.DefaultBootTimeout + time.Minute)
				h.tick()
			}
			ms, err := h.srv.store.Machines(context.Background(), api.DefaultOrg)
			if err != nil {
				t.Fatal(err)
			}
			_, vm := h.fake.Live()[name]
			for _, m := range ms {
				if m.CloudWorker == name && m.State != sched.Draining && !vm {
					t.Errorf("force %v, join at read %d (joined %v): machine %s is %s on a deleted VM", force, n, joined, m.Name, m.State)
				}
			}
		}
	}
}
