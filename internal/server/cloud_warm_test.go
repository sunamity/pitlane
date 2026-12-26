package server

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
	"github.com/sunamity/pitlane/internal/store"
)

// newWarmHarness is a cloud harness (overflow on, nothing queued) whose server is a release with
// its image ready at fake1, and project web with a warm block, a vcs and passed jobs run on a
// machine of the org's own: at main (on the trusted ref) and at pr, newer but not on it. It
// returns both commits and the own machine's token.
func newWarmHarness(t *testing.T) (h *cloudHarness, main, pr, own string) {
	h, _, main, pr, own = newWarmHarnessRepo(t)
	return h, main, pr, own
}

// newWarmHarnessRepo is newWarmHarness, with the repository its commits come from. The trusted
// ref's page of newest commits is empty there, so each commit is asked about by onBranch.
func newWarmHarnessRepo(t *testing.T) (h *cloudHarness, src *gittest.Repo, main, pr, own string) {
	h = newCloudHarness(t, api.CloudConfig{})
	h.tick()
	h.releaseServer()
	h.fake.SetBaked("v1.2.3")
	src = gittest.New(t)
	main, pr = src.Commit(), src.Commit()
	cost := api.Cost{CPUs: 1, Memory: "1GiB"}
	spec := api.ProjectSpec{Image: "registry.example.com/web:1", VCS: &api.VCSSpec{Provider: "github", Repo: "example/web"},
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "make unit", Cost: cost}, "warm": {Command: "make warm", Cost: cost, Timeout: "30m"}},
		Warm:   &api.WarmSpec{Scope: "warm"}}
	h.call("POST", "/v1/projects/web/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	h.call("POST", "/v1/projects/web/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	h.srv.onBranch = func(_ context.Context, _ api.Project, branch, commit string) (bool, error) {
		return branch == "main" && commit == main, nil
	}
	h.srv.branchCommits = func(context.Context, api.Project, string) ([]string, error) { return nil, nil }
	var inv api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{}, &inv)
	var res api.JoinResult
	h.call("POST", "/v1/machines/join", "", api.JoinRequest{Code: inv.Code, Name: "own", Budget: api.Budget{CPUs: 4, Memory: "8GiB"},
		Platform: "linux/amd64", Version: "test"}, &res)
	own = res.Token
	for _, c := range []string{main, pr} {
		never := ""
		h.submitJob(h.admin, api.SubmitRequest{Project: "web", Scope: "unit", Commit: c, DedupeKey: &never})
		h.pass(h.leaseAny(own), own)
	}
	return h, src, main, pr, own
}

// report reports the attempt of lease l as its machine (token tok).
func (h *cloudHarness) report(l api.Lease, tok string, r api.Report) {
	h.t.Helper()
	h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, tok, r, nil)
}

func (h *cloudHarness) pass(l api.Lease, tok string) {
	h.t.Helper()
	h.report(l, tok, api.Report{State: api.StatePassed, ExitCode: new(int)})
}

// buildWarm asks for web's prepared disk on fake1.
func (h *cloudHarness) buildWarm() {
	h.t.Helper()
	h.clk.Add(time.Second)
	h.call("POST", "/v1/cloud/warm/build", h.admin, api.CloudWarmRequest{Provider: "fake1", Project: "web"}, &api.CloudStatus{})
}

// joinedBuild is the running build's record once its VM has joined as its machine, that
// machine's token and the job pinned to it.
func (h *cloudHarness) joinedBuild() (b api.CloudWorker, tok string, j api.Job) {
	h.t.Helper()
	b = bakes(h.status())[0]
	waitFor(h.t, func() bool { _, ok := h.fake.Live()[b.Name]; return ok })
	tok = h.joinWorker(b.Name)
	waitFor(h.t, func() bool { var ok bool; j, ok = h.pinned(b.Name); return ok })
	return b, tok, j
}

// pinned is the queued or running job pinned to machine, if any.
func (h *cloudHarness) pinned(machine string) (api.Job, bool) {
	jobs, _ := h.srv.store.Jobs(context.Background(), api.DefaultOrg, api.JobFilter{States: []string{api.StateQueued, api.StateRunning}, Limit: 100})
	i := slices.IndexFunc(jobs, func(j api.Job) bool { return j.Pin == machine })
	if i < 0 {
		return api.Job{}, false
	}
	return jobs[i], true
}

// atCapture makes the fake's build wait, its script ended and the VM stopped, until the test
// lets it capture. reached closes when it waits.
func atCapture(h *cloudHarness) (reached, release chan struct{}) {
	reached, release = make(chan struct{}), make(chan struct{})
	h.t.Cleanup(func() { // a failed test must not leave the build waiting
		select {
		case <-release:
		default:
			close(release)
		}
	})
	var once sync.Once
	h.fake.SetHook(func(op, arg string) {
		if op == "bake-capture" {
			once.Do(func() { close(reached) })
			<-release
		}
	})
	return reached, release
}

// The whole build: a record first, the VM from the release image, its join as the record's
// machine, the warm scope pinned to it at the trusted commit, its pass, the capture, the older
// versions deleted, the VM, machine and record gone; all while overflow is on.
func TestCloudWarmBuild(t *testing.T) {
	h, main, _, own := newWarmHarness(t)
	key := cloud.WarmKey(api.DefaultOrg, "web")
	h.fake.SeedWarm(key, cloud.WarmImage{Ref: "warm-" + key + "@old", Version: "old", Ready: true, MiB: 5000},
		cloud.WarmImage{Ref: "warm-" + key + "@broken", Version: "broken"})
	reached, release := atCapture(h)
	h.buildWarm()
	started := h.clk.Now()
	b := bakes(h.status())[0]
	if b.Warm != "web" || b.Reason != "prepared disk of web at "+main[:12] || b.Size != "small" || b.CPUs != 2 {
		t.Fatalf("record: %+v", b)
	}
	if p := h.status().Providers[0]; len(p.Warm) != 1 || !strings.HasPrefix(p.Warm[0].Build, "building "+main[:12]) {
		t.Fatalf("status while building: %+v", p.Warm)
	}
	<-reached
	script, image := h.fake.Script(b.Name)
	// Without keep_mirror the git mirror is removed, and scanned for, before the capture.
	if image != "img@v1.2.3" || !strings.Contains(script, "pitlane agent --once") || !strings.Contains(script, "--name "+b.Name) ||
		!strings.Contains(script, "label="+api.LabelMirror) {
		t.Fatalf("VM from %q with script:\n%s", image, script)
	}
	// It joins only as its record's machine; the code is not used up by a refused join.
	m := codeRE.FindStringSubmatch(script)
	if e, _ := h.fail("POST", "/v1/machines/join", "", api.JoinRequest{Code: m[1], Name: "elsewhere", Budget: api.Budget{CPUs: 2, Memory: "4GiB"},
		Platform: "linux/amd64", Version: "test"}, api.CodeInviteInvalid); !strings.Contains(e.Message, "joins as machine "+b.Name+" only") {
		t.Fatalf("join under another name: %+v", e)
	}
	tok := h.joinWorker(b.Name)
	var j api.Job
	waitFor(t, func() bool { var ok bool; j, ok = h.pinned(b.Name); return ok })
	if j.Project != "web" || j.Scope != "warm" || j.Commit != main || j.SubmittedBy != cloudActor || j.Fingerprint != "" || len(j.Spec.Env) != 0 ||
		j.Spec.Snapshots != nil && j.Spec.Snapshots.Write {
		t.Fatalf("pinned job: %+v", j)
	}
	// Only its machine takes it, and its machine takes nothing else.
	never := ""
	h.submitJob(h.admin, api.SubmitRequest{Project: "web", Scope: "unit", Commit: main, DedupeKey: &never, NoCache: true})
	var l api.Lease
	h.call("POST", "/v1/machine/lease", own, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 1, Running: []string{}}, &l)
	if l.JobID == j.ID {
		t.Fatal("the pinned job leased on another machine")
	}
	if l = h.leaseAny(tok); l.JobID != j.ID {
		t.Fatalf("the build's machine got %s, not its job %s", l.JobID, j.ID)
	}
	h.pass(l, tok)
	close(release)
	h.srv.cloud.bg.Wait()
	h.fake.SetHook(nil)

	vs := h.fake.WarmOf(key)
	version := cloud.WarmVersion("v1.2.3", main, started)
	if len(vs) != 1 || vs[0].Version != version || !vs[0].Ready {
		t.Fatalf("versions: %+v (want only %s)", vs, version)
	}
	st := h.status()
	b = bakes(st)[0]
	if b.State != api.WorkerGone || b.Reason != "image build done: prepared disk "+vs[0].Ref || len(h.fake.Live()) != 0 {
		t.Fatalf("after the build: %+v %v", b, h.fake.Live())
	}
	if ms, _ := h.srv.store.Machines(context.Background(), api.DefaultOrg); slices.ContainsFunc(ms, func(m api.Machine) bool { return m.Name == b.Name }) {
		t.Fatalf("the build's machine is left: %+v", ms)
	}
	if w := st.Providers[0].Warm; len(w) != 1 || len(w[0].Versions) != 1 || w[0].Versions[0].Commit != main[:12] || w[0].Versions[0].MiB != 6000 || w[0].Build != "" {
		t.Fatalf("status after the build: %+v", w)
	}
	var evs []api.Event
	h.call("GET", "/v1/events/list?types="+api.EvCloudBaked, h.admin, nil, &evs)
	if len(evs) != 1 || evs[0].Data["project"] != "web" || evs[0].Data["commit"] != main || evs[0].Data["version"] != version ||
		evs[0].Data["error"] != nil || len(evs[0].Data["deleted"].([]any)) != 2 {
		t.Fatalf("event: %+v", evs)
	}
	// Deleted by hand: every version goes.
	h.call("POST", "/v1/cloud/warm/delete", h.admin, api.CloudWarmRequest{Provider: "fake1", Project: "web"}, &st)
	if vs := h.fake.WarmOf(key); len(vs) != 0 || len(st.Providers[0].Warm[0].Versions) != 0 {
		t.Fatalf("after delete: %v %+v", vs, st.Providers[0].Warm)
	}
}

// A build whose job did not pass, or that never got one, captures nothing and deletes nothing:
// its VM, machine and record go, and its job is not left queued for a machine that is gone.
func TestCloudWarmNotCaptured(t *testing.T) {
	h, _, _, _ := newWarmHarness(t)
	key := cloud.WarmKey(api.DefaultOrg, "web")
	h.fake.SeedWarm(key, cloud.WarmImage{Ref: "warm-" + key + "@old", Version: "old", Ready: true})
	for _, how := range []string{"failed", "queued", "no join"} {
		reached, release := atCapture(h)
		h.buildWarm()
		b := bakes(h.status())[0]
		<-reached
		var j api.Job
		if how != "no join" {
			tok := h.joinWorker(b.Name)
			waitFor(t, func() bool { var ok bool; j, ok = h.pinned(b.Name); return ok })
			if how == "failed" {
				h.report(h.leaseAny(tok), tok, api.Report{State: api.StateFailed, ExitCode: new(int)})
			}
		}
		close(release)
		h.srv.cloud.bg.Wait()
		h.fake.SetHook(nil)
		b = bakes(h.status())[0]
		if vs := h.fake.WarmOf(key); len(vs) != 1 || vs[0].Version != "old" {
			t.Fatalf("%s: versions %+v", how, vs)
		}
		if b.State != api.WorkerGone || !strings.HasPrefix(b.Reason, "image build failed") || len(h.fake.Live()) != 0 {
			t.Fatalf("%s: after the build: %+v %v", how, b, h.fake.Live())
		}
		if _, ok := h.pinned(b.Name); ok {
			t.Fatalf("%s: its job is left", how)
		}
		if j.ID != "" {
			got, _ := h.srv.store.Job(context.Background(), api.DefaultOrg, j.ID)
			if want := map[string]string{"failed": api.StateFailed, "queued": api.StateCancelled}[how]; got.State != want {
				t.Fatalf("%s: job %s", how, got.State)
			}
		}
		if p := h.status().Providers[0].Warm[0]; !strings.HasPrefix(p.Build, "build of ") || p.BuildError == "" {
			t.Fatalf("%s: status %+v", how, p)
		}
	}
}

// The build follows its job's state on the server, not its VM: an end other than passed, or a
// return to the queue once its machine has reported (its agent's --once has then exited), ends
// the build at once, long before its limit: VM, machine and record gone, the job not left queued.
func TestCloudWarmEndsAtOnce(t *testing.T) {
	h, _, _, _ := newWarmHarness(t)
	h.fake.SetBakeHang(true) // the VM would stay until its limit
	for _, rep := range []api.Report{
		{State: api.StateFailed, ExitCode: new(1)},
		{State: api.StateYielded}, // requeued, as a preemption is
		{State: api.StateOOM, Usage: &api.JobUsage{PeakMemory: 1 << 20}},
		{State: api.StateError, Reason: "docker went away", Infra: true},
	} {
		h.buildWarm()
		b, tok, j := h.joinedBuild()
		h.report(h.leaseAny(tok), tok, rep)
		h.srv.cloud.bg.Wait() // no clock moves, no release of the fake's VM: the job's state alone ends it
		b = bakes(h.status())[0]
		if b.State != api.WorkerGone || !strings.Contains(b.Reason, "image build failed: its job "+j.ID) || len(h.fake.Live()) != 0 {
			t.Fatalf("%s: after the report: %+v %v", rep.State, b, h.fake.Live())
		}
		if got, _ := h.srv.store.Job(context.Background(), api.DefaultOrg, j.ID); !api.Final(got.State) || got.State == api.StatePassed {
			t.Fatalf("%s: its job is %s", rep.State, got.State)
		}
	}
}

// jobStore answers Job with the jobs given, as the store would hold them.
type jobStore struct {
	store.Store
	jobs map[string]api.Job
}

func (s jobStore) Job(_ context.Context, _, id string) (api.Job, error) {
	j, ok := s.jobs[id]
	if !ok {
		return j, api.E(api.CodeNotFound, "", "no job %s", id)
	}
	return j, nil
}

// The capture check reads the server's own record: the job passed, ran (no cached result),
// on its first attempt, pinned to the build's machine and on it, at its commit, of its scope;
// anything else refuses.
func TestCloudWarmCaptureCheck(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.stopLoops() // the store is swapped below
	main, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	good := api.Job{ID: "j1", Project: "web", Scope: "warm", Commit: main, State: api.StatePassed, Machine: "vm1", Pin: "vm1", Attempt: 1}
	b := &bake{worker: "vm1", warmBake: warmBake{project: "web", scope: "warm", commit: main}}
	j1 := "j1"
	b.job.Store(&j1)
	for _, c := range []struct {
		change func(*api.Job)
		want   string
	}{
		{func(*api.Job) {}, ""},
		{func(j *api.Job) { j.State = api.StateFailed }, "is failed, not passed"},
		{func(j *api.Job) { j.State = api.StateRunning }, "is running, not passed"},
		{func(j *api.Job) { j.CachedFrom = "j0" }, "reused the result of j0"},
		{func(j *api.Job) { j.Attempt = 2 }, "passed on attempt 2"},
		{func(j *api.Job) { j.Machine = "own" }, `ran on "own", not on vm1`},
		{func(j *api.Job) { j.Pin = "" }, "not on vm1"},
		{func(j *api.Job) { j.Commit = other }, "at " + other[:12] + ", not web/warm at " + main[:12]},
		{func(j *api.Job) { j.Scope = "unit" }, "not web/warm"},
		{func(j *api.Job) { j.ID = "j2" }, "no job j1"},
	} {
		j := good
		c.change(&j)
		h.srv.store = jobStore{Store: h.srv.store, jobs: map[string]api.Job{j.ID: j}}
		err := h.srv.warmPassed(context.Background(), api.DefaultOrg, b)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Fatalf("%+v: %v, want %q", j, err, c.want)
		}
		h.srv.store = h.srv.store.(jobStore).Store
	}
	b.job.Store(nil)
	if err := h.srv.warmPassed(context.Background(), api.DefaultOrg, b); err == nil || !strings.Contains(err.Error(), "never submitted") {
		t.Fatalf("no job: %v", err)
	}
}

// Refused before any record or provider call: no warm block, no release image, no commit on the
// trusted ref, caps full, jobs waiting for a cloud worker, a build running.
func TestCloudWarmRefusals(t *testing.T) {
	h, _, _, _ := newWarmHarness(t)
	refused := func(project, want string) {
		t.Helper()
		bakesBefore, records := h.fake.Bakes, len(bakes(h.status()))
		e, _ := h.fail("POST", "/v1/cloud/warm/build", h.admin, api.CloudWarmRequest{Provider: "fake1", Project: project}, api.CodeBadRequest)
		if !strings.Contains(e.Message, want) {
			t.Fatalf("want %q: %+v", want, e)
		}
		if h.fake.Bakes != bakesBefore || len(bakes(h.status())) != records {
			t.Fatal("a refused build reached the provider or left a record")
		}
	}
	h.applyDemo()
	refused("demo", "no warm block")
	h.srv.opts.Version = "v1.2.4"
	refused("web", "build the release image first (pitlane cloud bake fake1)")
	h.srv.opts.Version = "v1.2.3"
	h.srv.onBranch = func(context.Context, api.Project, string, string) (bool, error) { return false, nil }
	refused("web", "no commit on main with a passed job of web")
	// A failure to ask the forge (no access, no network) ends the search: it is not "not on main".
	h.srv.onBranch = func(context.Context, api.Project, string, string) (bool, error) {
		return false, errors.New("HTTP 403: refused")
	}
	refused("web", "HTTP 403: refused")
	h.srv.onBranch = func(_ context.Context, _ api.Project, _ string, commit string) (bool, error) { return true, nil }

	// The fit counts the scope's services too, as the scheduler does: 3GiB + 1.5GiB do not fit
	// the bake VM's 4GiB (memory has no overcommit), though the job container alone would.
	var proj api.Project
	h.call("GET", "/v1/projects/web", h.admin, nil, &proj)
	heavy := proj.Spec
	heavy.Scopes = maps.Clone(proj.Spec.Scopes)
	warm := heavy.Scopes["warm"]
	warm.Cost = api.Cost{CPUs: 1, Memory: "3GiB"}
	warm.Services = map[string]api.Service{"db": {Image: "registry.example.com/db:1", Cost: &api.Cost{CPUs: 0.5, Memory: "1536MiB"}}}
	heavy.Scopes["warm"] = warm
	h.call("POST", "/v1/projects/web/apply", h.admin, api.ApplyRequest{Spec: heavy}, &api.ApplyResult{})
	refused("web", "takes 1.5 CPUs and 4608MiB with its services")
	h.call("POST", "/v1/projects/web/apply", h.admin, api.ApplyRequest{Spec: proj.Spec}, &api.ApplyResult{})

	var cfg api.CloudConfig
	h.call("GET", "/v1/cloud/config", h.admin, nil, &cfg)
	cfg.Providers[0].MaxCPUs = 1
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)
	refused("web", "at its max_cpus")
	cfg.Providers[0].MaxCPUs = 0
	h.call("PUT", "/v1/cloud/config", h.admin, cfg, &cfg)

	// Jobs wait for a cloud worker (larger than the own machine): refused while overflow is on.
	h.submit(1, api.Cost{CPUs: 8, Memory: "8GiB"})
	refused("web", "wait for a cloud worker")
	h.srv.store.CancelMatching(context.Background(), api.DefaultOrg, api.JobFilter{States: []string{api.StateQueued}}, "done", "test")

	// One build at a time per provider, the release image's included.
	h.fake.SetBakeHang(true)
	h.buildWarm()
	refused("web", "builds the prepared disk of web now")
	if e, _ := h.fail("POST", "/v1/cloud/bake", h.admin, api.CloudBakeRequest{Provider: "fake1"}, api.CodeBadRequest); !strings.Contains(e.Message, "one build at a time") {
		t.Fatalf("release bake beside a build: %+v", e)
	}
	h.fake.ReleaseBake()
	h.srv.cloud.bg.Wait()
}

// A server restart mid-build loses the build: the loop retires its record, deletes its VM,
// removes its machine and cancels its job. Overflow off and on meanwhile changes nothing of it.
func TestCloudWarmRestart(t *testing.T) {
	h, _, _, _ := newWarmHarness(t)
	h.fake.SetBakeHang(true)
	h.buildWarm()
	b, _, j := h.joinedBuild()

	h.setEnabled(false)
	if st := h.tick(); !strings.Contains(st.Decision, "1 image build is running") || bakes(st)[0].State == api.WorkerGone {
		t.Fatalf("off with a build: %+v", st)
	}
	h.setEnabled(true)

	h.restartCloud()
	h.tick()
	b = bakes(h.status())[0]
	if b.State != api.WorkerGone || !strings.Contains(b.Reason, "does not run any more") || len(h.fake.Live()) != 0 {
		t.Fatalf("after a restart mid-build: %+v %v", b, h.fake.Live())
	}
	if got, _ := h.srv.store.Job(context.Background(), api.DefaultOrg, j.ID); got.State != api.StateCancelled {
		t.Fatalf("its job: %+v", got.State)
	}
	if ms, _ := h.srv.store.Machines(context.Background(), api.DefaultOrg); slices.ContainsFunc(ms, func(m api.Machine) bool { return m.Name == b.Name }) {
		t.Fatal("its machine is left")
	}
	h.fake.ReleaseBake() // the lost goroutine of the server before
	h.srv.cloud.bg.Wait()
}

// A build is bounded by its scope's timeout and a margin, not by the release image's 45 minutes:
// past that the loop deletes its VM and cancels its job.
func TestCloudWarmTimeout(t *testing.T) {
	h, _, _, _ := newWarmHarness(t)
	h.fake.SetBakeHang(true)
	h.buildWarm()
	b, _, _ := h.joinedBuild()
	h.clk.Add(bakeTimeout + creatingGrace + time.Minute)
	if b := bakes(h.tick())[0]; b.State == api.WorkerGone {
		t.Fatalf("ended at the release image's limit: %+v", b)
	}
	h.clk.Add(30*time.Minute + warmMargin - bakeTimeout)
	h.tick()
	h.srv.cloud.bg.Wait()
	h.tick()
	if b := bakes(h.status())[0]; b.State != api.WorkerGone || len(h.fake.Live()) != 0 {
		t.Fatalf("past its limit: %+v %v", b, h.fake.Live())
	}
	if _, ok := h.pinned(b.Name); ok {
		t.Fatal("its job is left")
	}
}
