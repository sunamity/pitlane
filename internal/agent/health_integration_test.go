package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
	"github.com/sunamity/pitlane/internal/testutil/dockertest"
)

// brokenDocker is a container runtime whose VM does not start: it answers the ping and its info,
// and fails everything else the way Docker Desktop does. With down set, the ping fails too
// (Docker stopped).
type brokenDocker struct {
	down atomic.Bool
	arch string
}

const desktopDown = "Docker Desktop is unable to start"

func (b *brokenDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := func() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"message": desktopDown})
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/_ping"):
		if b.down.Load() {
			fail()
			return
		}
		w.Header().Set("Api-Version", "1.43")
		w.Write([]byte("OK"))
	case strings.HasSuffix(r.URL.Path, "/info") && !b.down.Load():
		json.NewEncoder(w).Encode(docker.Info{Architecture: b.arch, OSType: "linux", NCPU: 4, MemTotal: 8 << 30})
	default:
		fail()
	}
}

// Issue #57's "done when": a machine whose container runtime fails every job and a healthy one.
// A job the broken one takes fails there with an infrastructure error, runs again on the healthy
// one and passes; the failed attempt stays in its history. Stopping the broken one's runtime
// shows it as unhealthy within a host report; starting it again clears that.
func TestBrokenMachineJobRunsElsewhere(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping the Docker integration test")
	}
	for _, tool := range []string{"git", "docker"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s CLI not installed", tool)
		}
	}
	dk, err := docker.New(dockertest.Host(t))
	if err != nil {
		t.Skipf("no Docker: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	if err := dk.Ping(ctx); err != nil {
		t.Skipf("no Docker: %v", err)
	}
	info, err := dk.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	arch := docker.GoArch(info.Architecture)
	suffix := randHex(4)
	broken, healthy := "pb-broken-"+suffix, "pb-healthy-"+suffix
	sel, _ := docker.Select(map[string]string{LabelAgent: healthy, LabelInstall: "inst-" + suffix})
	t.Cleanup(func() {
		bg := context.Background()
		cs, ns, vs := leftovers(bg, dk, sel)
		for _, c := range cs {
			dk.ContainerRemove(bg, sel, c.ID)
		}
		for _, n := range ns {
			dk.NetworkRemove(bg, sel, n.ID)
		}
		for _, v := range vs {
			removeVolume(bg, dk, sel, v.Name)
		}
	})
	helperImg, _ := buildImages(t, dk, sel, arch, suffix)
	if _, err := dk.EnsureImage(ctx, "alpine:3.20", nil); err != nil {
		t.Fatal(err)
	}

	bd := &brokenDocker{arch: info.Architecture}
	fake := httptest.NewServer(bd)
	defer fake.Close()

	ps := newPitlaneServer(t)
	project := "health-" + suffix
	repo := t.TempDir()
	run(t, repo, "git", "init", "-q")
	os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644)
	run(t, repo, "git", "add", ".")
	run(t, repo, "git", "commit", "-q", "-m", "init")
	commit := run(t, repo, "git", "rev-parse", "HEAD")
	ps.call("POST", "/v1/projects/"+project+"/apply", api.ApplyRequest{Spec: api.ProjectSpec{Image: "alpine:3.20",
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "cat README.md; echo ran-on-$PITLANE_MACHINE", Cost: api.Cost{CPUs: 0.5, Memory: "256MiB"}}}}}, nil)
	bundle := filepath.Join(t.TempDir(), "b.bundle")
	run(t, repo, "git", "bundle", "create", "-q", bundle, "HEAD")
	b, _ := os.ReadFile(bundle)
	ps.call("POST", "/v1/projects/"+project+"/git/upload", b, nil)

	start := func(name, token, host, helper string, install string) {
		a, err := New(&Config{Server: ps.url, Token: token, Name: name, Budget: api.Budget{CPUs: 4, Memory: "4GiB"},
			DockerHost: host, HelperImage: helper, WorkDir: t.TempDir(), InstallID: install})
		if err != nil {
			t.Fatal(err)
		}
		a.extra = map[string]string{testLabel: "1"}
		a.heartbeat, a.hostEvery, a.healthEvery = 300*time.Millisecond, 300*time.Millisecond, 200*time.Millisecond
		a.Grace = 5 * time.Second
		actx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); a.Run(actx) }()
		t.Cleanup(func() { stop(); <-done })
	}
	// Both machines joined, only the broken one running: it takes the job and fails it.
	brokenTok, healthyTok := ps.join(broken), ps.join(healthy)
	start(broken, brokenTok, "tcp://"+strings.TrimPrefix(fake.URL, "http://"), "pitlane-base:broken-"+suffix, "inst-b-"+suffix)
	never := ""
	var res api.SubmitResult
	ps.call("POST", "/v1/jobs", api.SubmitRequest{Project: project, Scope: "unit", Commit: commit, DedupeKey: &never, NoCache: true}, &res)
	id := res.Job.ID
	var j api.Job
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		ps.call("GET", "/v1/jobs/"+id, nil, &j)
		if j.InfraRetries > 0 || api.Final(j.State) || time.Now().After(deadline) {
			break
		}
	}
	if j.State != api.StateQueued || j.InfraRetries != 1 || len(j.InfraExcluded) != 1 || j.InfraExcluded[0] != broken {
		t.Fatalf("after the broken machine: %s, %d retries, excluded %v (%s)", j.State, j.InfraRetries, j.InfraExcluded, j.Reason)
	}

	// The healthy machine runs it.
	start(healthy, healthyTok, "", helperImg, "inst-"+suffix)
	j, log := ps.wait(id)
	if j.State != api.StatePassed || j.Machine != healthy || !strings.Contains(log, "ran-on-"+healthy) {
		t.Fatalf("on the healthy machine: %s on %s (%s)\n%s", j.State, j.Machine, j.Reason, log)
	}
	if !strings.Contains(log, "infrastructure error on "+broken) || !strings.Contains(log, desktopDown) {
		t.Errorf("the first attempt is not in the log:\n%s", log)
	}
	var evs []api.Event
	ps.call("GET", "/v1/events/list?job="+id+"&types="+api.EvJobRequeued, nil, &evs)
	if len(evs) != 1 || evs[0].Machine != broken || evs[0].Data["infra"] != true || !strings.Contains(evs[0].Data["reason"].(string), desktopDown) {
		t.Errorf("history: %+v", evs)
	}

	// Docker stops on the broken machine: unhealthy within a report, and well again after.
	machine := func() api.Machine {
		var ms []api.Machine
		ps.call("GET", "/v1/machines", nil, &ms)
		for _, m := range ms {
			if m.Name == broken {
				return m
			}
		}
		t.Fatalf("no machine %s", broken)
		return api.Machine{}
	}
	waitFor := func(what string, ok func(api.Machine) bool) api.Machine {
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			if m := machine(); ok(m) {
				return m
			} else if time.Now().After(deadline) {
				t.Fatalf("%s: %+v", what, m)
			}
		}
	}
	bd.down.Store(true)
	m := waitFor("unhealthy", func(m api.Machine) bool { return m.Unhealthy != "" })
	if !strings.HasPrefix(m.Unhealthy, "Docker not responding") || !strings.Contains(m.Unhealthy, desktopDown) {
		t.Errorf("unhealthy: %q", m.Unhealthy)
	}
	bd.down.Store(false)
	waitFor("healthy again", func(m api.Machine) bool { return m.Unhealthy == "" })
	ps.call("GET", "/v1/events/list?types="+api.EvMachineUnhealthy+","+api.EvMachineHealthy, nil, &evs)
	if len(evs) != 2 || evs[0].Type != api.EvMachineUnhealthy || evs[1].Type != api.EvMachineHealthy || evs[0].Machine != broken {
		t.Errorf("health events: %+v", evs)
	}
}

// The file-sharing probe passes on a runtime that sees the work dir (forced on here: on Linux
// bind mounts are local paths, so the agent does not probe), and leaves nothing behind.
func TestFileSharingProbePasses(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping the Docker integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dk, err := docker.New(dockertest.Host(t))
	if err != nil || dk.Ping(ctx) != nil {
		t.Skipf("no Docker: %v", err)
	}
	const img = "alpine:3.20"
	if _, err := dk.EnsureImage(ctx, img, nil); err != nil {
		t.Fatal(err)
	}
	suffix := randHex(4)
	work := t.TempDir()
	a, err := New(&Config{Server: "http://x", Token: "t", Name: "pt-share-" + suffix, Budget: api.Budget{CPUs: 1, Memory: "1GiB"},
		DockerHost: dockertest.Host(t), HelperImage: img, WorkDir: work, InstallID: "inst-" + suffix})
	if err != nil {
		t.Fatal(err)
	}
	a.extra = map[string]string{testLabel: "1"}
	a.shareProbe = a.probeFileSharing
	if err := a.probeFileSharing(ctx); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if why := a.checkRuntime(ctx, false); why != "" || a.runtimeSickness() != "" {
		t.Fatalf("check: %q", why)
	}
	if ents, _ := os.ReadDir(filepath.Join(work, "probe")); len(ents) != 0 {
		t.Errorf("the probe left %d dir(s)", len(ents))
	}
	if cs, _ := dk.ContainerList(ctx, a.owned()); len(cs) != 0 {
		t.Errorf("the probe left %d container(s)", len(cs))
	}
}
