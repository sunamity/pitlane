package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sunamity/pitlane/internal/testutil/dockertest"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

const testLabel = "dev.pitlane.test"

// ---- fake server: machine.lease / log / bundle / report against a local git repo ----

type fakeJob struct {
	lease       api.Lease
	log         []byte
	cancel      bool
	stale       bool
	cancelWhen  string // set cancel once the log contains this
	preemptWhen string // ask for a preemption once the log contains this
	preempt     bool
	staleWhen   string // make the lease stale once the log contains this
	report      *api.Report
	reported    chan struct{}
	logPosts    int
}

type fakeServer struct {
	t       *testing.T
	repo    string
	project string
	suffix  string // appended to every job id, so parallel runs on one daemon never share a name
	queue   chan *api.Lease

	mu       sync.Mutex
	jobs     map[string]*fakeJob
	bundles  []int // status of each bundle answer (200 or 204)
	lastReq  api.LeaseRequest
	leaseReq int
	maxMem   int64 // the most memory in use a heartbeat reported
	// The snapshot cache: published entries (key -> body, and the digest the listing claims) and
	// what producers uploaded (key -> body).
	snaps       map[string][]byte
	snapSHA     map[string]string
	snapPending map[string][]byte
}

func (f *fakeServer) job(id string) *fakeJob {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.jobs[id]
}

// add queues a lease for job id (the run's suffix appended: read it back from lease.JobID). Adding
// the same id again replaces the job, for a later attempt.
func (f *fakeServer) add(id string, spec api.JobSpec, commit string, mod func(*fakeJob)) *fakeJob {
	id += "-" + f.suffix
	j := &fakeJob{
		lease: api.Lease{JobID: id, LeaseID: "lease-" + id, Attempt: 1, Project: f.project, Scope: "test",
			Commit: commit, Spec: spec, HeartbeatMs: 200},
		reported: make(chan struct{}),
	}
	if mod != nil {
		mod(j)
	}
	f.mu.Lock()
	f.jobs[id] = j
	f.mu.Unlock()
	f.queue <- &j.lease
	return j
}

func writeErr(w http.ResponseWriter, e *api.Error, extra map[string]any) {
	body := map[string]any{"code": e.Code, "message": e.Message}
	for k, v := range extra {
		body[k] = v
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Status)
	json.NewEncoder(w).Encode(body)
}

func (f *fakeServer) handler() http.Handler {
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer tok" {
				writeErr(w, api.E(api.CodeUnauthorized, "", "bad token"), nil)
				return
			}
			h(w, r)
		}
	}
	// leased checks the lease query and returns the job, or answers 409 stale_lease.
	leased := func(w http.ResponseWriter, r *http.Request) *fakeJob {
		j := f.job(r.PathValue("id"))
		if j == nil {
			writeErr(w, api.E(api.CodeNotFound, "", "no job"), nil)
			return nil
		}
		f.mu.Lock()
		stale := j.stale || r.URL.Query().Get("lease") != j.lease.LeaseID
		f.mu.Unlock()
		if stale {
			writeErr(w, api.E(api.CodeStaleLease, "", "lease moved on"), nil)
			return nil
		}
		return j
	}
	mux.HandleFunc("POST /v1/machine/lease", auth(func(w http.ResponseWriter, r *http.Request) {
		var req api.LeaseRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, api.E(api.CodeBadRequest, "", "%v", err), nil)
			return
		}
		f.mu.Lock()
		f.lastReq, f.leaseReq = req, f.leaseReq+1
		f.mu.Unlock()
		select {
		case l := <-f.queue:
			json.NewEncoder(w).Encode(l)
		case <-time.After(time.Duration(req.WaitMs) * time.Millisecond):
			w.WriteHeader(204)
		case <-r.Context().Done():
		}
	}))
	mux.HandleFunc("POST /v1/jobs/{id}/attempt/log", auth(func(w http.ResponseWriter, r *http.Request) {
		j := leased(w, r)
		if j == nil {
			return
		}
		off, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		mem, _ := strconv.ParseInt(r.URL.Query().Get("mem"), 10, 64) // the heartbeat's measured memory
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		j.logPosts++
		f.maxMem = max(f.maxMem, mem)
		if off > int64(len(j.log)) {
			n := len(j.log)
			f.mu.Unlock()
			w.Header().Set("X-Pitlane-Accepted", strconv.Itoa(n))
			writeErr(w, api.E(api.CodeConflict, "", "gap"), nil)
			return
		}
		defer f.mu.Unlock()
		if skip := int64(len(j.log)) - off; skip < int64(len(body)) {
			j.log = append(j.log, body[skip:]...)
		}
		if j.cancelWhen != "" && bytes.Contains(j.log, []byte(j.cancelWhen)) {
			j.cancel = true
		}
		if j.staleWhen != "" && bytes.Contains(j.log, []byte(j.staleWhen)) {
			j.stale = true // from the next call on
		}
		if j.preemptWhen != "" && bytes.Contains(j.log, []byte(j.preemptWhen)) {
			j.preempt = true
		}
		json.NewEncoder(w).Encode(api.LogReply{Accepted: int64(len(j.log)), Cancel: j.cancel, Preempt: j.preempt})
	}))
	mux.HandleFunc("GET /v1/jobs/{id}/attempt/bundle", auth(func(w http.ResponseWriter, r *http.Request) {
		j := leased(w, r)
		if j == nil {
			return
		}
		var haves []string
		if h := r.URL.Query().Get("have"); h != "" {
			haves = strings.Split(h, ",")
		}
		b, err := f.bundle(j.lease, haves)
		if err != nil {
			writeErr(w, api.E(api.CodeInternal, "", "%v", err), nil)
			return
		}
		f.mu.Lock()
		if b == nil {
			f.bundles = append(f.bundles, 204)
		} else {
			f.bundles = append(f.bundles, 200)
		}
		f.mu.Unlock()
		if b == nil {
			w.WriteHeader(204)
			return
		}
		w.Write(b)
	}))
	snapJob := func(w http.ResponseWriter, r *http.Request) *fakeJob {
		j := f.job(r.URL.Query().Get("job"))
		if j == nil || r.URL.Query().Get("lease") != j.lease.LeaseID {
			writeErr(w, api.E(api.CodeStaleLease, "", "lease moved on"), nil)
			return nil
		}
		return j
	}
	mux.HandleFunc("GET /v1/snapshots/{platform}", auth(func(w http.ResponseWriter, r *http.Request) {
		if snapJob(w, r) == nil {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		l := api.SnapshotListing{Entries: []api.SnapshotEntry{}}
		for k, b := range f.snaps {
			l.Entries = append(l.Entries, api.SnapshotEntry{Key: k, Size: int64(len(b)), SHA256: f.snapSHA[k]})
		}
		json.NewEncoder(w).Encode(l)
	}))
	mux.HandleFunc("GET /v1/snapshots/{platform}/{key}", auth(func(w http.ResponseWriter, r *http.Request) {
		if snapJob(w, r) == nil {
			return
		}
		f.mu.Lock()
		b, ok := f.snaps[r.PathValue("key")]
		f.mu.Unlock()
		if !ok {
			writeErr(w, api.E(api.CodeNotFound, "", "no entry"), nil)
			return
		}
		w.Write(b)
	}))
	mux.HandleFunc("POST /v1/snapshots/{platform}/claim", auth(func(w http.ResponseWriter, r *http.Request) {
		j := snapJob(w, r)
		if j == nil {
			return
		}
		json.NewEncoder(w).Encode(api.SnapshotClaim{Write: j.lease.Spec.Snapshots.Write, Why: "test"})
	}))
	mux.HandleFunc("PUT /v1/snapshots/{platform}/{key}", auth(func(w http.ResponseWriter, r *http.Request) {
		if snapJob(w, r) == nil {
			return
		}
		b, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != r.URL.Query().Get("sha256") {
			writeErr(w, api.E(api.CodeBadRequest, "", "digest"), nil)
			return
		}
		f.mu.Lock()
		f.snapPending[r.PathValue("key")] = b
		f.mu.Unlock()
		json.NewEncoder(w).Encode(api.SnapshotPutResult{Created: true})
	}))
	mux.HandleFunc("POST /v1/jobs/{id}/attempt/report", auth(func(w http.ResponseWriter, r *http.Request) {
		j := leased(w, r)
		if j == nil {
			return
		}
		var rep api.Report
		if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
			writeErr(w, api.E(api.CodeBadRequest, "", "%v", err), nil)
			return
		}
		f.mu.Lock()
		first := j.report == nil
		j.report = &rep
		f.mu.Unlock()
		if first {
			close(j.reported)
		}
		w.WriteHeader(204)
	}))
	return mux
}

// bundle returns the job's commit as a bundle without what haves already cover, or nil if the
// machine has the commit (as machine.bundle's 204).
func (f *fakeServer) bundle(l api.Lease, haves []string) ([]byte, error) {
	f.mu.Lock() // one git writer at a time in the fixture repo
	defer f.mu.Unlock()
	excl := []string{}
	for _, h := range haves {
		if h == l.Commit {
			return nil, nil
		}
		if exec.Command("git", "-C", f.repo, "cat-file", "-e", h+"^{commit}").Run() == nil {
			excl = append(excl, "^"+h)
		}
	}
	ref := "refs/pitlane/job/" + l.LeaseID
	if out, err := exec.Command("git", "-C", f.repo, "update-ref", ref, l.Commit).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("update-ref: %v %s", err, out)
	}
	file := filepath.Join(f.t.TempDir(), "b.bundle")
	args := append([]string{"-C", f.repo, "bundle", "create", "-q", file, ref}, excl...)
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("bundle create: %v %s", err, out)
	}
	return os.ReadFile(file)
}

// ---- fixtures ----

func run(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func goTool() string {
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	return filepath.Join(runtime.GOROOT(), "bin", "go")
}

// buildImages builds the helper image (debian + git + curl + a linux build of testdata/helperbin as
// /usr/local/bin/pitlane) and a non-root job image on top of it. Both are removed at cleanup.
func buildImages(t *testing.T, dk *docker.Client, sel docker.Selector, arch, suffix string) (helperImg, nonrootImg string) {
	t.Helper()
	dir := t.TempDir()
	build := exec.Command(goTool(), "build", "-o", filepath.Join(dir, "pitlane"), "./testdata/helperbin")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build helper binary: %v\n%s", err, out)
	}
	helperImg = "pitlane-test-helper:" + suffix
	nonrootImg = "pitlane-test-nonroot:" + suffix
	t.Cleanup(func() {
		dk.ImageRemove(context.Background(), sel, nonrootImg)
		dk.ImageRemove(context.Background(), sel, helperImg)
	})
	var labelArgs []string // the images carry the test agent's labels, so ImageRemove may remove them
	for k, v := range sel.Labels() {
		labelArgs = append(labelArgs, "--label", k+"="+v)
	}
	os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(`FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates curl && rm -rf /var/lib/apt/lists/*
COPY pitlane /usr/local/bin/pitlane
`), 0o644)
	run(t, dir, "docker", append(append([]string{"build", "-q", "--label", testLabel + "=1"}, labelArgs...), "-t", helperImg, ".")...)
	dir2 := t.TempDir()
	os.WriteFile(filepath.Join(dir2, "Dockerfile"), []byte("FROM "+helperImg+"\nRUN useradd -m -u 1234 tester\nUSER tester\n"), 0o644)
	run(t, dir2, "docker", append(append([]string{"build", "-q", "--label", testLabel + "=1"}, labelArgs...), "-t", nonrootImg, ".")...)
	return helperImg, nonrootImg
}

// leftovers lists everything still carrying the labels.
func leftovers(ctx context.Context, dk *docker.Client, sel docker.Selector) (cs []docker.Container, ns []docker.Network, vs []docker.Volume) {
	cs, _ = dk.ContainerList(ctx, sel)
	ns, _ = dk.NetworkList(ctx, sel)
	vs, _ = dk.VolumeList(ctx, sel)
	return
}

// dockerHarness is a real agent on the Docker daemon, with a fake server and a one-commit repo.
// Everything its agent creates is removed when the test ends.
type dockerHarness struct {
	t                     *testing.T
	ctx                   context.Context
	dk                    *docker.Client
	mine                  docker.Selector
	arch, suffix, name    string
	install               string
	helperImg, nonrootImg string
	commit                string
	fs                    *fakeServer
	workDir               string
	a                     *Agent
	stopAgent             context.CancelFunc
	runErr                chan error
	once                  bool // the agent runs with Once (set it in beforeStart)
}

// newDockerHarness skips without Docker; beforeStart (may be nil) runs before the agent starts.
func newDockerHarness(t *testing.T, ctx context.Context, prefix string, beforeStart func(h *dockerHarness)) *dockerHarness {
	t.Helper()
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
	if err := dk.Ping(ctx); err != nil {
		t.Skipf("no Docker: %v", err)
	}
	info, err := dk.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h := &dockerHarness{t: t, ctx: ctx, dk: dk, arch: docker.GoArch(info.Architecture), suffix: randHex(4)}
	h.name = prefix + "-" + h.suffix
	h.install = "inst-" + h.suffix
	if h.mine, err = docker.Select(map[string]string{LabelAgent: h.name, LabelInstall: h.install}); err != nil {
		t.Fatal(err)
	}
	// Whatever happens, remove everything this test's agent created (mirror and cache included).
	t.Cleanup(func() {
		bg := context.Background()
		cs, ns, vs := leftovers(bg, dk, h.mine)
		for _, c := range cs {
			dk.ContainerRemove(bg, h.mine, c.ID)
		}
		for _, n := range ns {
			dk.NetworkRemove(bg, h.mine, n.ID)
		}
		for _, v := range vs {
			removeVolume(bg, dk, h.mine, v.Name)
		}
	})

	h.helperImg, h.nonrootImg = buildImages(t, dk, h.mine, h.arch, h.suffix)
	if _, err := dk.EnsureImage(ctx, "alpine:3.20", nil); err != nil {
		t.Fatal(err)
	}

	// Fixture repository with one commit.
	repo := t.TempDir()
	run(t, repo, "git", "init", "-q")
	os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello from repo\n"), 0o644)
	run(t, repo, "git", "add", ".")
	run(t, repo, "git", "commit", "-q", "-m", "init")
	h.commit = run(t, repo, "git", "rev-parse", "HEAD")

	if beforeStart != nil {
		beforeStart(h)
	}

	h.fs = &fakeServer{t: t, repo: repo, project: "proj-" + h.suffix, suffix: h.suffix, queue: make(chan *api.Lease, 16), jobs: map[string]*fakeJob{},
		snaps: map[string][]byte{}, snapSHA: map[string]string{}, snapPending: map[string][]byte{}}
	srv := httptest.NewServer(h.fs.handler())
	t.Cleanup(srv.Close)

	h.workDir = t.TempDir()
	h.a, err = New(&Config{Server: srv.URL, Token: "tok", Name: h.name, Budget: api.Budget{CPUs: 8, Memory: "8GiB"},
		Labels: []string{"testbox"}, HelperImage: h.helperImg, WorkDir: h.workDir, InstallID: h.install, PidsLimit: 321})
	if err != nil {
		t.Fatal(err)
	}
	h.a.extra = map[string]string{testLabel: "1"}
	h.a.heartbeat = 200 * time.Millisecond
	h.a.statsEvery = 500 * time.Millisecond
	h.a.Grace = 2 * time.Second
	h.a.Once = h.once
	runCtx, stopAgent := context.WithCancel(ctx)
	t.Cleanup(stopAgent)
	h.stopAgent = stopAgent
	h.runErr = make(chan error, 1)
	go func() { h.runErr <- h.a.Run(runCtx) }()
	return h
}

// waitReport waits for the job's report.
func (h *dockerHarness) waitReport(j *fakeJob) *api.Report {
	h.t.Helper()
	select {
	case <-j.reported:
	case <-time.After(4 * time.Minute):
		h.fs.mu.Lock()
		h.t.Fatalf("job %s: no report; log so far:\n%s", j.lease.JobID, j.log)
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	return j.report
}

// logOf is the job's log so far.
func (h *dockerHarness) logOf(j *fakeJob) string {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	return string(j.log)
}

func TestAgentRunsJobsInDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	// Leftovers from an earlier run of this agent: the startup sweep must remove them.
	h := newDockerHarness(t, ctx, "pt", func(h *dockerHarness) {
		oldLabels := map[string]string{LabelAgent: h.name, LabelInstall: h.install, LabelJob: "old-job", testLabel: "1"}
		if err := h.dk.VolumeCreate(ctx, "pitlane-ws-old-"+h.suffix, oldLabels); err != nil {
			t.Fatal(err)
		}
		if _, err := h.dk.ContainerCreate(ctx, "", docker.ContainerConfig{Image: "alpine:3.20", Cmd: []string{"true"}, Labels: oldLabels}); err != nil {
			t.Fatal(err)
		}
	})
	dk, mine, fs, a, commit := h.dk, h.mine, h.fs, h.a, h.commit
	name, suffix, arch, nonrootImg, workDir := h.name, h.suffix, h.arch, h.nonrootImg, h.workDir
	stopAgent, runErr := h.stopAgent, h.runErr
	waitReport, logOf := h.waitReport, h.logOf

	small := api.Cost{CPUs: 0.5, Memory: "256MiB"}
	// A: a service reachable by name, setup, cache, outputs, a failing exit code.
	jobA := fs.add("job-a", api.JobSpec{
		Image:  "alpine:3.20",
		Caches: map[string]api.Cache{"deps": {Path: "/cache/deps"}},
		Env:    map[string]string{"GREETING": "hi"},
		Setup:  []string{"export FOO=bar", "echo setup ran"},
		Command: `cat README.md; echo "FOO=$FOO GREETING=$GREETING CI=$CI job=$PITLANE_JOB_ID"
for i in $(seq 1 50); do r=$(nc -w 1 echo 7000 </dev/null) && [ -n "$r" ] && break; sleep 0.2; done
echo "service said: $r"
echo cached > /cache/deps/marker
echo out1 > "$PITLANE_OUT/result.txt"
head -c 3000 /dev/zero > "$PITLANE_OUT/zz-too-big.bin"
echo to-stderr >&2
exit 3`,
		Services: map[string]api.Service{"echo": {Image: "alpine:3.20",
			// The reply carries the service's memory limit: the default service cost (512MiB).
			Command: []string{"sh", "-c", `while true; do echo "pong $(cat /sys/fs/cgroup/memory.max)" | nc -l -p 7000; done`}}},
		Cost: small, TimeoutSec: 120, OutputsMax: 2048,
	}, commit, nil)
	// B: cancelled by the server while running.
	jobB := fs.add("job-b", api.JobSpec{Image: "alpine:3.20", Command: "echo started-b; sleep 300",
		Cost: small, TimeoutSec: 600}, commit, func(j *fakeJob) { j.cancelWhen = "started-b" })
	// C: the lease goes stale while running: killed, cleaned up, never reported.
	jobC := fs.add("job-c", api.JobSpec{Image: "alpine:3.20", Command: "echo started-c; sleep 300",
		Cost: small, TimeoutSec: 600}, commit, func(j *fakeJob) { j.staleWhen = "started-c" })
	// D: runs into its timeout.
	jobD := fs.add("job-d", api.JobSpec{Image: "alpine:3.20", Command: "echo started-d; sleep 300",
		Cost: small, TimeoutSec: 2}, commit, nil)
	// E: a non-root image user (named, resolved to a uid) owns the workspace; git works in it.
	jobE := fs.add("job-e", api.JobSpec{Image: nonrootImg, Command: `id -u
git log --format=%s -1
git status --short && echo git-ok
touch new-file && echo ws-writable
echo e > "$PITLANE_OUT/e.txt"`,
		Cost: small, TimeoutSec: 120}, commit, nil)

	// H: the job runs hardened: only the agent's capability set (bounding set 0x4eb: CHOWN,
	// DAC_OVERRIDE, FOWNER, KILL, SETGID, SETUID, NET_BIND_SERVICE), no-new-privileges, the
	// configured pids limit; mount and mknod fail even as root.
	jobH := fs.add("job-h", api.JobSpec{Image: "alpine:3.20", Command: `grep -E '^(CapBnd|CapEff|NoNewPrivs)' /proc/self/status
echo "pids.max=$(cat /sys/fs/cgroup/pids.max 2>/dev/null || cat /sys/fs/cgroup/pids/pids.max)"
mkdir -p /mnt/x && if mount -t tmpfs none /mnt/x 2>/dev/null; then echo mount-ok; else echo mount-refused; fi
if mknod /tmp/null c 1 3 2>/dev/null; then echo mknod-ok; else echo mknod-refused; fi`,
		Cost: small, TimeoutSec: 120}, commit, nil)

	repA := waitReport(jobA)
	logA := logOf(jobA)
	if repA.State != api.StateFailed || repA.ExitCode == nil || *repA.ExitCode != 3 {
		t.Errorf("A: report %+v\n%s", repA, logA)
	}
	for _, want := range []string{"hello from repo", "setup ran", "FOO=bar GREETING=hi CI=true job=" + jobA.lease.JobID,
		"service said: pong 536870912", "to-stderr", "[pitlane] service echo up", "[pitlane] exit code 3",
		"zz-too-big.bin skipped: outputs_max"} {
		if !strings.Contains(logA, want) {
			t.Errorf("A: log lacks %q:\n%s", want, logA)
		}
	}
	if string(repA.Outputs["result.txt"]) != "out1\n" || len(repA.Outputs) != 1 {
		t.Errorf("A: outputs %v", sortedKeys(repA.Outputs))
	}

	repB := waitReport(jobB)
	if repB.State != api.StateCancelled {
		t.Errorf("B: report %+v\n%s", repB, logOf(jobB))
	}

	repD := waitReport(jobD)
	if repD.State != api.StateFailed || repD.Reason != "timeout" || repD.ExitCode == nil || *repD.ExitCode != timeoutExit {
		t.Errorf("D: report %+v\n%s", repD, logOf(jobD))
	}

	repE := waitReport(jobE)
	logE := logOf(jobE)
	if repE.State != api.StatePassed || string(repE.Outputs["e.txt"]) != "e\n" {
		t.Errorf("E: report %+v\n%s", repE, logE)
	}
	for _, want := range []string{"1234\n", "init\n", "git-ok", "ws-writable"} {
		if !strings.Contains(logE, want) {
			t.Errorf("E: log lacks %q:\n%s", want, logE)
		}
	}

	repH := waitReport(jobH)
	logH := logOf(jobH)
	if repH.State != api.StatePassed {
		t.Errorf("H: report %+v\n%s", repH, logH)
	}
	for _, want := range []string{"CapBnd:\t00000000000004eb", "CapEff:\t00000000000004eb", "NoNewPrivs:\t1",
		"pids.max=321", "mount-refused", "mknod-refused"} {
		if !strings.Contains(logH, want) {
			t.Errorf("H: log lacks %q:\n%s", want, logH)
		}
	}

	// U: the agent measures what the job uses (stats sampled every 500ms here): 50 MB in
	// /dev/shm (charged to the container's memory) and one core burned for 6 s. While it runs,
	// its heartbeats report the memory in use. Scheduled at half its declared memory, its
	// container gets that as a soft reservation (cgroup v2 memory.low) under the 256 MiB limit.
	jobU := fs.add("job-u", api.JobSpec{Image: "alpine:3.20", Command: `head -c 50000000 /dev/zero > /dev/shm/fill
echo "reservation=$(cat /sys/fs/cgroup/memory.low 2>/dev/null || cat /sys/fs/cgroup/memory/memory.soft_limit_in_bytes)"
echo burning
timeout 6 sh -c 'while :; do :; done'
rm /dev/shm/fill
echo burned`, Cost: api.Cost{CPUs: 1, Memory: "256MiB"}, TimeoutSec: 120}, commit,
		func(j *fakeJob) { j.lease.SchedCost = &api.Resources{CPUs: 0.5, Memory: 128 << 20} })
	for deadline := time.Now().Add(2 * time.Minute); !strings.Contains(logOf(jobU), "burning"); {
		if time.Now().After(deadline) {
			t.Fatalf("U never started:\n%s", logOf(jobU))
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond) // a few samples with the file in place
	jobV := fs.add("job-v", api.JobSpec{Image: "alpine:3.20", Command: "echo v", Cost: small, TimeoutSec: 60}, commit, nil)
	waitReport(jobV)
	repU := waitReport(jobU)
	if u := repU.Usage; repU.State != api.StatePassed || u == nil || u.Samples < 6 || u.PeakMemory < 40e6 || u.AvgCPUs < 0.4 ||
		u.P95CPUs < 0.8 || u.DurationMs < 6000 {
		t.Errorf("U: report %+v usage %+v\n%s", repU, repU.Usage, logOf(jobU))
	}
	if !strings.Contains(logOf(jobU), "reservation=134217728") {
		t.Errorf("U: soft memory reservation:\n%s", logOf(jobU))
	}
	if !strings.Contains(logOf(jobU), "[pitlane] measured: peak memory") {
		t.Errorf("U: no measurement line:\n%s", logOf(jobU))
	}
	fs.mu.Lock()
	maxMem := fs.maxMem
	fs.mu.Unlock()
	if maxMem < 40e6 {
		t.Errorf("heartbeats reported at most %d bytes in use while U held 50 MB", maxMem)
	}

	// O: scheduled at 64 MiB of its declared 256 MiB with memory_limit_factor 1.5, its container
	// is limited to 96 MiB (and reserves 64 MiB). It allocates 160 MiB, past that limit but
	// within the declared one: the kernel kills it, and the agent reports oom for a retry at the
	// declared memory. The server then leases attempt 2 at 256 MiB, where it passes.
	oomCmd := `echo "limit=$(cat /sys/fs/cgroup/memory.max) low=$(cat /sys/fs/cgroup/memory.low)"
dd if=/dev/zero of=/dev/null bs=160M count=1 2>/dev/null || exit $?
echo survived`
	oomSpec := api.JobSpec{Image: "alpine:3.20", Command: oomCmd, Cost: api.Cost{CPUs: 0.5, Memory: "256MiB"}, TimeoutSec: 120}
	jobO1 := fs.add("job-o", oomSpec, commit, func(j *fakeJob) {
		j.lease.SchedCost, j.lease.MemoryLimitFactor = &api.Resources{CPUs: 0.5, Memory: 64 << 20}, 1.5
	})
	repO1 := waitReport(jobO1)
	logO1 := logOf(jobO1)
	if repO1.State != api.StateOOM || repO1.ExitCode != nil || len(repO1.Outputs) != 0 {
		t.Errorf("O1: report %+v\n%s", repO1, logO1)
	}
	for _, want := range []string{"limit=100663296 low=67108864", "[pitlane] out of memory at 96MiB; retrying with 256MiB"} {
		if !strings.Contains(logO1, want) {
			t.Errorf("O1: log lacks %q:\n%s", want, logO1)
		}
	}
	if strings.Contains(logO1, "\nsurvived\n") {
		t.Errorf("O1: not killed:\n%s", logO1)
	}
	jobO2 := fs.add("job-o", oomSpec, commit, func(j *fakeJob) {
		j.lease.LeaseID, j.lease.Attempt = j.lease.LeaseID+"-2", 2
		j.lease.SchedCost, j.lease.MemoryLimitFactor = &api.Resources{CPUs: 0.5, Memory: 256 << 20}, 1.5
	})
	repO2 := waitReport(jobO2)
	if logO2 := logOf(jobO2); repO2.State != api.StatePassed || !strings.Contains(logO2, "limit=268435456 low=0") ||
		!strings.Contains(logO2, "\nsurvived\n") {
		t.Errorf("O2: report %+v\n%s", repO2, logO2)
	}
	// Q: killed at its declared limit: an ordinary failure, exit 137, "out of memory".
	jobQ := fs.add("job-q", api.JobSpec{Image: "alpine:3.20", Command: oomCmd, Cost: api.Cost{CPUs: 0.5, Memory: "64MiB"},
		TimeoutSec: 120}, commit, func(j *fakeJob) { j.lease.MemoryLimitFactor = 1.5 })
	repQ := waitReport(jobQ)
	if logQ := logOf(jobQ); repQ.State != api.StateFailed || repQ.ExitCode == nil || *repQ.ExitCode != oomExit ||
		repQ.Reason != "out of memory" || !strings.Contains(logQ, "[pitlane] out of memory at 64MiB, its declared limit") {
		t.Errorf("Q: report %+v\n%s", repQ, logQ)
	}

	// P: preempted by the server while running: stopped, reported as preempted, no outputs.
	jobP := fs.add("job-p", api.JobSpec{Image: "alpine:3.20", Command: `echo out > "$PITLANE_OUT/p.txt"; echo started-p; sleep 300`,
		Cost: small, TimeoutSec: 600}, commit, func(j *fakeJob) { j.preemptWhen = "started-p" })
	repP := waitReport(jobP)
	if repP.State != api.StatePreempted || repP.ExitCode != nil || len(repP.Outputs) != 0 ||
		!strings.Contains(logOf(jobP), "preempted after") {
		t.Errorf("P: report %+v\n%s", repP, logOf(jobP))
	}

	// C: its containers disappear without a report.
	cLabels := mine.With(LabelJob, jobC.lease.JobID)
	deadline := time.Now().Add(time.Minute)
	for {
		fs.mu.Lock()
		stale := jobC.stale
		fs.mu.Unlock()
		cs, ns, vs := leftovers(ctx, dk, cLabels)
		if stale && len(cs)+len(ns)+len(vs) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("C: stale=%v, still %d containers, %d volumes\n%s", stale, len(cs), len(vs), logOf(jobC))
		}
		time.Sleep(200 * time.Millisecond)
	}

	// G: the server hands the job out again (new lease) while attempt 1 still runs here: attempt 1
	// is stopped without a report and attempt 2 runs and reports.
	jobG1 := fs.add("job-g", api.JobSpec{Image: "alpine:3.20", Command: "echo started-g1; sleep 300",
		Cost: small, TimeoutSec: 600}, commit, nil)
	for deadline := time.Now().Add(2 * time.Minute); !strings.Contains(logOf(jobG1), "started-g1"); {
		if time.Now().After(deadline) {
			t.Fatalf("G1 never started:\n%s", logOf(jobG1))
		}
		time.Sleep(100 * time.Millisecond)
	}
	jobG2 := fs.add("job-g", api.JobSpec{Image: "alpine:3.20", Command: "echo g2-ran",
		Cost: small, TimeoutSec: 600}, commit, func(j *fakeJob) { j.lease.LeaseID, j.lease.Attempt = j.lease.LeaseID+"-2", 2 })
	repG := waitReport(jobG2)
	if repG.State != api.StatePassed || !strings.Contains(logOf(jobG2), "g2-ran") {
		t.Errorf("G2: report %+v\n%s", repG, logOf(jobG2))
	}
	fs.mu.Lock()
	repG1 := jobG1.report
	fs.mu.Unlock()
	if repG1 != nil {
		t.Errorf("G1: the replaced attempt was reported: %+v", repG1)
	}

	// F still runs when the agent shuts down: after the grace period it is stopped and cleaned up,
	// and not reported (the server requeues it when the lease expires).
	jobF := fs.add("job-f", api.JobSpec{Image: "alpine:3.20", Command: "echo started-f; sleep 300",
		Cost: small, TimeoutSec: 600}, commit, nil)
	for deadline := time.Now().Add(2 * time.Minute); !strings.Contains(logOf(jobF), "started-f"); {
		if time.Now().After(deadline) {
			t.Fatalf("F never started:\n%s", logOf(jobF))
		}
		time.Sleep(100 * time.Millisecond)
	}
	stopAgent()
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("Run did not return after cancel and the grace period")
	}
	fs.mu.Lock()
	repF := jobF.report
	fs.mu.Unlock()
	if repF != nil {
		t.Errorf("F: a job stopped by shutdown was reported: %+v", repF)
	}
	fs.mu.Lock()
	repC := jobC.report
	fs.mu.Unlock()
	if repC != nil {
		t.Errorf("C: a stale job was reported: %+v", repC)
	}

	fs.mu.Lock()
	req, bundles := fs.lastReq, append([]int(nil), fs.bundles...)
	fs.mu.Unlock()
	if strings.Join(req.Labels, ",") != "testbox,linux,"+arch || req.WaitMs != 30000 || req.Budget.CPUs != 8 {
		t.Errorf("lease request: %+v", req)
	}
	has := func(code int) bool {
		for _, b := range bundles {
			if b == code {
				return true
			}
		}
		return false
	}
	if !has(200) || !has(204) {
		t.Errorf("bundle answers %v: want a full bundle first and 204 once the mirror has the commit", bundles)
	}

	// Nothing but the project's mirror and cache volumes is left, and no job directories.
	cs, ns, vs := leftovers(ctx, dk, mine)
	var vnames []string
	for _, v := range vs {
		vnames = append(vnames, v.Name)
	}
	sort.Strings(vnames)
	if want := sortedNames(volumeName("pitlane-cache-", api.DefaultOrg, fs.project, "deps"), volumeName("pitlane-git-", api.DefaultOrg, fs.project)); len(cs) != 0 || len(ns) != 0 || strings.Join(vnames, ",") != want {
		t.Errorf("leftovers: %d containers, %d networks, volumes %v", len(cs), len(ns), vnames)
	}
	if ents, _ := os.ReadDir(filepath.Join(workDir, "jobs")); len(ents) != 0 {
		t.Errorf("job directories left: %d", len(ents))
	}

	// Volume retention: the mirror and cache volumes stay for the default 14 days, but on a disk
	// below min_free_disk they go after a day; another install's volume with the same agent name
	// and labels stays.
	foreign, _ := docker.Select(map[string]string{LabelAgent: name, LabelInstall: "other-" + suffix})
	foreignVol := "pitlane-git-foreign-" + suffix
	fl := foreign.With(LabelMirror, "1").Labels()
	fl[testLabel] = "1"
	if err := dk.VolumeCreate(ctx, foreignVol, fl); err != nil {
		t.Fatal(err)
	}
	defer removeVolume(context.Background(), dk, foreign, foreignVol)
	a.pruneVolumes(ctx, time.Now().Add(time.Hour)) // nothing is old yet
	if _, _, vs := leftovers(ctx, dk, mine); len(vs) != 2 {
		t.Errorf("volumes pruned too early: %d left", len(vs))
	}
	a.pruneVolumes(ctx, time.Now().Add(2*24*time.Hour)) // within volume_retention (14 days)
	if _, _, vs := leftovers(ctx, dk, mine); len(vs) != 2 {
		t.Errorf("volumes pruned within volume_retention: %d left", len(vs))
	}
	// Below min_free_disk, a day unused is enough.
	a.mu.Lock()
	a.diskLow = true
	a.mu.Unlock()
	a.pruneVolumes(ctx, time.Now().Add(2*24*time.Hour))
	if _, _, vs := leftovers(ctx, dk, mine); len(vs) != 0 {
		t.Errorf("unused mirror/cache volumes kept on a low disk: %+v", vs)
	}
	if vs, _ := dk.VolumeList(ctx, foreign); len(vs) != 1 {
		t.Errorf("another install's volume was touched: %+v", vs)
	}
	for _, v := range vs {
		if v.Labels[testLabel] != "1" {
			t.Errorf("volume %s lacks the test label", v.Name)
		}
	}
}

// slowServer is a service command (alpine, busybox nc) for a tiny HTTP server on port 8080. It
// starts listening after $LISTEN_AFTER seconds and answers 503 until $HEALTHY_AFTER seconds have
// passed (counted from the start), then 200 "ok". It serves any number of connections.
const slowServer = `cat > /h.sh <<'EOS'
#!/bin/sh
while IFS= read -r l; do case "$l" in ""|"$(printf '\r')") break ;; esac; done
if [ -f /tmp/healthy ]; then printf 'HTTP/1.0 200 OK\r\nContent-Length: 3\r\n\r\nok\n'
else printf 'HTTP/1.0 503 Service Unavailable\r\nContent-Length: 0\r\n\r\n'; fi
EOS
chmod +x /h.sh
(sleep "$HEALTHY_AFTER"; touch /tmp/healthy) &
echo "slow server: listening in $LISTEN_AFTER s"
sleep "$LISTEN_AFTER"
exec nc -lk -p 8080 -e /h.sh`

var readyInRE = regexp.MustCompile(`service (\S+) ready in ([0-9.]+m?s)`)

// sortedNames is names sorted and joined with commas.
func sortedNames(names ...string) string {
	sort.Strings(names)
	return strings.Join(names, ",")
}

// readyAfter returns how long the job log says a service took to become ready.
func readyAfter(t *testing.T, log, service string) time.Duration {
	t.Helper()
	for _, m := range readyInRE.FindAllStringSubmatch(log, -1) {
		if m[1] == service {
			d, err := time.ParseDuration(m[2])
			if err != nil {
				t.Fatal(err)
			}
			return d
		}
	}
	t.Fatalf("no ready line for service %s:\n%s", service, log)
	return 0
}

// Services that become ready late hold the job container back until their readiness checks
// pass (tcp by name, http in the service's network namespace, command by exec); a service that
// never gets ready ends the job in state error with its log, unless the kernel killed it for
// memory below its declared limit (oom: the job runs again). Caches mount anywhere, under /root
// too, and a service's cache is the project's volume of that name.
func TestServiceReadiness(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	h := newDockerHarness(t, ctx, "pt-ready", nil)
	small := api.Cost{CPUs: 0.5, Memory: "256MiB"}
	slow := func(listenAfter, healthyAfter string, ready api.Ready) api.Service {
		return api.Service{Image: "alpine:3.20", Command: []string{"sh", "-c", slowServer},
			Env: map[string]string{"LISTEN_AFTER": listenAfter, "HEALTHY_AFTER": healthyAfter}, Ready: &ready}
	}

	// A: "web" listens only after 3s (tcp check by its name); "api" listens at once but answers
	// 503 for 2s (http check must see a 2xx). The job connects once each, with no retry.
	jobA := h.fs.add("job-a", api.JobSpec{
		Image:  "alpine:3.20",
		Caches: map[string]api.Cache{"runtime-cache": {Path: "/root/.runtime/cache"}},
		Command: `wget -q -O- http://web:8080/ | sed 's/^/web said: /'
wget -q -O- http://api:8080/ | sed 's/^/api said: /'
echo downloaded > /root/.runtime/cache/marker`,
		Services: map[string]api.Service{
			"web": slow("3", "0", api.Ready{TCP: 8080, Timeout: "30s", Interval: "200ms"}),
			"api": slow("0", "2", api.Ready{HTTP: "http://localhost:8080/", Timeout: "30s", Interval: "200ms"}),
		},
		Cost: small, TimeoutSec: 120,
	}, h.commit, nil)
	repA := h.waitReport(jobA)
	logA := h.logOf(jobA)
	if repA.State != api.StatePassed {
		t.Fatalf("A: report %+v\n%s", repA, logA)
	}
	for _, want := range []string{"web said: ok", "api said: ok"} {
		if !strings.Contains(logA, want) {
			t.Errorf("A: log lacks %q:\n%s", want, logA)
		}
	}
	if d := readyAfter(t, logA, "web"); d < 2500*time.Millisecond {
		t.Errorf("A: web ready after %s, before it listened (3s)", d)
	}
	if d := readyAfter(t, logA, "api"); d < 1500*time.Millisecond {
		t.Errorf("A: api ready after %s, before it answered 2xx (2s)", d)
	}
	if strings.Index(logA, "[pitlane] running:") < strings.LastIndex(logA, "ready in") {
		t.Errorf("A: the job started before every service was ready:\n%s", logA)
	}

	// B: a command check (docker exec in the service); the service writes into its caches, which
	// the job mounts too (same name, same volume): a shared one, kept, and a per-job one, removed
	// with the job. The runtime cache under /root kept A's file.
	jobB := h.fs.add("job-b", api.JobSpec{
		Image: "alpine:3.20",
		Caches: map[string]api.Cache{"runtime-cache": {Path: "/root/.runtime/cache"}, "db-data": {Path: "/svc-data", PerJob: true},
			"shared": {Path: "/svc-shared"}},
		Command: `echo "runtime cache: $(cat /root/.runtime/cache/marker)"
echo "service cache: $(cat /svc-data/from-svc) $(cat /svc-shared/from-svc)"`,
		Services: map[string]api.Service{"db": {Image: "alpine:3.20",
			Command: []string{"sh", "-c", "echo per-job > /data/from-svc; echo shared > /shared/from-svc; sleep 2; touch /tmp/ready; exec sleep 3600"},
			Caches:  map[string]api.Cache{"db-data": {Path: "/data", PerJob: true}, "shared": {Path: "/shared"}},
			Ready:   &api.Ready{Command: []string{"test", "-f", "/tmp/ready"}, Interval: "200ms"}}},
		Cost: small, TimeoutSec: 120,
	}, h.commit, nil)
	repB := h.waitReport(jobB)
	logB := h.logOf(jobB)
	if repB.State != api.StatePassed {
		t.Fatalf("B: report %+v\n%s", repB, logB)
	}
	for _, want := range []string{"runtime cache: downloaded", "service cache: per-job shared"} {
		if !strings.Contains(logB, want) {
			t.Errorf("B: log lacks %q:\n%s", want, logB)
		}
	}
	if d := readyAfter(t, logB, "db"); d < 1500*time.Millisecond {
		t.Errorf("B: db ready after %s, before its file existed (2s)", d)
	}

	// C: never ready. The job ends in state error, the job container never starts, and the
	// service's last check and last log lines are in the job log.
	jobC := h.fs.add("job-c", api.JobSpec{
		Image:   "alpine:3.20",
		Command: "echo should-not-run",
		Services: map[string]api.Service{"stuck": {Image: "alpine:3.20",
			Command: []string{"sh", "-c", "for i in $(seq 1 60); do echo stuck-line-$i; done; exec sleep 3600"},
			Ready:   &api.Ready{TCP: 9999, Timeout: "3s", Interval: "500ms"}}},
		Cost: small, TimeoutSec: 120,
	}, h.commit, nil)
	repC := h.waitReport(jobC)
	logC := h.logOf(jobC)
	if repC.State != api.StateError || repC.Reason != "service stuck not ready after 3s (last check: connect to stuck:9999: Connection refused)" ||
		repC.ExitCode != nil {
		t.Errorf("C: report %+v\n%s", repC, logC)
	}
	for _, want := range []string{"service stuck not ready after 3s (last check: connect to stuck:9999: Connection refused); its last 50 log lines",
		"stuck-line-60", "stuck-line-11\n"} {
		if !strings.Contains(logC, want) {
			t.Errorf("C: log lacks %q:\n%s", want, logC)
		}
	}
	for _, not := range []string{"stuck-line-10\n", "should-not-run", "[pitlane] running:"} {
		if strings.Contains(logC, not) {
			t.Errorf("C: log has %q:\n%s", not, logC)
		}
	}

	// C2: an http check that never sees a 2xx names the status it got.
	jobC2 := h.fs.add("job-c2", api.JobSpec{Image: "alpine:3.20", Command: "echo should-not-run",
		Services: map[string]api.Service{"unhealthy": slow("0", "3600", api.Ready{HTTP: "http://localhost:8080/", Timeout: "2s", Interval: "200ms"})},
		Cost:     small, TimeoutSec: 120}, h.commit, nil)
	if rep := h.waitReport(jobC2); rep.State != api.StateError || rep.Reason != "service unhealthy not ready after 2s (last check: HTTP 503)" {
		t.Errorf("C2: report %+v\n%s", rep, h.logOf(jobC2))
	}

	// D and E: a service that exits before it is ready ends the wait at once, with its log, for an
	// http check (its network namespace is gone) and for a tcp check (it exits while probed).
	for _, tc := range []struct {
		id, marker, cmd string
		ready           api.Ready
	}{
		{"job-d", "boom-at-boot", "echo boom-at-boot; exit 1", api.Ready{HTTP: "http://localhost:8080/", Timeout: "60s"}},
		{"job-e", "boom-later", "echo boom-later; sleep 1; exit 1", api.Ready{TCP: 8080, Timeout: "60s", Interval: "200ms"}},
	} {
		started := time.Now()
		jb := h.fs.add(tc.id, api.JobSpec{Image: "alpine:3.20", Command: "echo should-not-run",
			Services: map[string]api.Service{"crash": {Image: "alpine:3.20", Command: []string{"sh", "-c", tc.cmd}, Ready: &tc.ready}},
			Cost:     small, TimeoutSec: 120}, h.commit, nil)
		rep, log := h.waitReport(jb), h.logOf(jb)
		if rep.State != api.StateError || rep.Reason != "service crash exited before it was ready (exit 1)" {
			t.Errorf("%s: report %+v\n%s", tc.id, rep, log)
		}
		if !strings.Contains(log, tc.marker) || strings.Contains(log, "should-not-run") {
			t.Errorf("%s: log lacks the service's output, or the job ran:\n%s", tc.id, log)
		}
		if d := time.Since(started); d > 40*time.Second {
			t.Errorf("%s: took %s; an exited service must not wait out its 60s timeout", tc.id, d)
		}
	}

	// The hog allocates 160 MiB in a child, so the kernel kills dd, not the shell. Docker sets a
	// container's OOMKilled flag from an event that can come after a container that exits at once
	// is already gone (a CI flake: G2 then read "exited before it was ready (exit 137)"); the
	// shell lingers a second before it exits with dd's status, as a real service's supervisor
	// would, so the flag is recorded.
	hogScript := "dd if=/dev/zero of=/dev/null bs=160M count=1 2>/dev/null || { s=$?; sleep 1; exit $s; }; exec sleep 3600"

	// G: scheduled at 64 MiB of its declared memory with memory_limit_factor 1.5, the service is
	// limited to 96 MiB. It allocates 160 MiB before it listens: the kernel kills it, and the
	// job is reported oom (the server runs it again at its declared memory), not error.
	jobG := h.fs.add("job-g", api.JobSpec{Image: "alpine:3.20", Command: "echo should-not-run",
		Services: map[string]api.Service{"hog": {Image: "alpine:3.20",
			Command: []string{"sh", "-c", hogScript},
			Cost:    &api.Cost{CPUs: 0.25, Memory: "256MiB"},
			Ready:   &api.Ready{TCP: 8080, Timeout: "60s", Interval: "200ms"}}},
		Cost: small, TimeoutSec: 120}, h.commit, func(j *fakeJob) {
		j.lease.SchedCost, j.lease.MemoryLimitFactor = &api.Resources{CPUs: 0.5, Memory: 64 << 20}, 1.5
	})
	repG, logG := h.waitReport(jobG), h.logOf(jobG)
	if repG.State != api.StateOOM || repG.ExitCode != nil ||
		!strings.Contains(logG, "[pitlane] service hog: out of memory at 96MiB; retrying with 256MiB") ||
		strings.Contains(logG, "should-not-run") {
		t.Errorf("G: report %+v\n%s", repG, logG)
	}

	// G2: killed at its declared limit (scheduled at its declared cost): a final error that says
	// out of memory.
	jobG2 := h.fs.add("job-g2", api.JobSpec{Image: "alpine:3.20", Command: "echo should-not-run",
		Services: map[string]api.Service{"hog": {Image: "alpine:3.20",
			Command: []string{"sh", "-c", hogScript},
			Cost:    &api.Cost{CPUs: 0.25, Memory: "64MiB"},
			Ready:   &api.Ready{TCP: 8080, Timeout: "60s", Interval: "200ms"}}},
		Cost: small, TimeoutSec: 120}, h.commit, nil)
	if rep, log := h.waitReport(jobG2), h.logOf(jobG2); rep.State != api.StateError || rep.Reason != "service hog out of memory" ||
		!strings.Contains(log, "[pitlane] service hog: out of memory at 64MiB, its declared limit") {
		t.Errorf("G2: report %+v\n%s", rep, log)
	}

	// H: a command check that never returns. Only one runs at a time: it counts as failed when
	// its attempt ends, and no new one starts while it runs (each one would log "probe-started"
	// to the service's output).
	jobH := h.fs.add("job-h", api.JobSpec{Image: "alpine:3.20", Command: "echo should-not-run",
		Services: map[string]api.Service{"hang": {Image: "alpine:3.20", Command: []string{"sleep", "3600"},
			Ready: &api.Ready{Command: []string{"sh", "-c", "echo probe-started > /proc/1/fd/1; exec sleep 3600"},
				Timeout: "4s", Interval: "200ms"}}},
		Cost: small, TimeoutSec: 120}, h.commit, nil)
	repH, logH := h.waitReport(jobH), h.logOf(jobH)
	if repH.State != api.StateError || repH.Reason != "service hang not ready after 4s (last check: did not finish within 4s)" {
		t.Errorf("H: report %+v\n%s", repH, logH)
	}
	if n := strings.Count(logH, "probe-started"); n != 1 {
		t.Errorf("H: %d probes started, want 1:\n%s", n, logH)
	}

	// F: cancelled while waiting for a service: cancelled, not "not ready".
	jobF := h.fs.add("job-f", api.JobSpec{Image: "alpine:3.20", Command: "echo should-not-run",
		Services: map[string]api.Service{"hang": {Image: "alpine:3.20", Command: []string{"sleep", "3600"},
			Ready: &api.Ready{TCP: 9999, Timeout: "5m"}}},
		Cost: small, TimeoutSec: 600}, h.commit, func(j *fakeJob) { j.cancelWhen = "service hang up" })
	if rep := h.waitReport(jobF); rep.State != api.StateCancelled {
		t.Errorf("F: report %+v\n%s", rep, h.logOf(jobF))
	}

	h.stopAgent()
	select {
	case err := <-h.runErr:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("Run did not return")
	}
	// The readiness helpers went with the jobs; the caches stay.
	cs, ns, vs := leftovers(ctx, h.dk, h.mine)
	var vnames []string
	for _, v := range vs {
		vnames = append(vnames, v.Name)
	}
	sort.Strings(vnames)
	p := h.fs.project
	want := sortedNames(volumeName("pitlane-cache-", api.DefaultOrg, p, "runtime-cache"), volumeName("pitlane-cache-", api.DefaultOrg, p, "shared"),
		volumeName("pitlane-git-", api.DefaultOrg, p)) // the per-job db-data went with job B
	if len(cs) != 0 || len(ns) != 0 || strings.Join(vnames, ",") != want {
		t.Errorf("leftovers: containers %+v, %d networks, volumes %v", cs, len(ns), vnames)
	}
}

// A helper image without the readiness probes' programs gets one clear warning, once.
func TestCheckHelperImageWarnsOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping the Docker integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dk, err := docker.New(dockertest.Host(t))
	if err != nil || dk.Ping(ctx) != nil {
		t.Skipf("no Docker: %v", err)
	}
	const img = "alpine:3.20" // busybox has timeout, but no bash and no curl
	if _, err := dk.EnsureImage(ctx, img, nil); err != nil {
		t.Fatal(err)
	}
	suffix := randHex(4)
	a, err := New(&Config{Server: "http://x", Token: "t", Name: "pt-helpercheck-" + suffix, Budget: api.Budget{CPUs: 1, Memory: "1GiB"},
		HelperImage: img, WorkDir: t.TempDir(), InstallID: "inst-" + suffix})
	if err != nil {
		t.Fatal(err)
	}
	a.extra = map[string]string{testLabel: "1"}
	var buf bytes.Buffer
	a.logger = log.New(&buf, "", 0)
	a.checkHelperImage(ctx)
	a.checkHelperImage(ctx)
	if got := buf.String(); strings.Count(got, "warning:") != 1 || !strings.Contains(got, "lacks bash, curl:") {
		t.Errorf("log: %q", got)
	}
	if cs, _ := dk.ContainerList(ctx, a.owned()); len(cs) != 0 {
		t.Errorf("the check left %d container(s)", len(cs))
	}
}

// The disk of the container runtime, measured from a small container of the base image: it
// matches the runtime's data root on this host's engine and leaves nothing behind.
func TestRuntimeDisk(t *testing.T) {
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
	suffix := randHex(4)
	a, err := New(&Config{Server: "http://x", Token: "t", Name: "pt-disk-" + suffix, Budget: api.Budget{CPUs: 1, Memory: "1GiB"},
		HelperImage: "pitlane-base:absent-" + suffix, WorkDir: t.TempDir(), InstallID: "inst-" + suffix})
	if err != nil {
		t.Fatal(err)
	}
	a.extra = map[string]string{testLabel: "1"}
	// Without this version's base image, another pitlane-base already there is used (as after
	// an upgrade); with none, nothing is measured (and nothing pulled).
	if others, err := dk.ImageRefs(ctx, api.BaseImageRepo); err != nil {
		t.Fatal(err)
	} else if img, err := a.diskImage(ctx); len(others) == 0 && !errors.Is(err, errNoBaseImage) || len(others) > 0 && (err != nil || img != others[0]) {
		t.Fatalf("without this version's base image (others %q): %q %v", others, img, err)
	} else if len(others) > 0 {
		if total, _, err := a.runtimeDisk(ctx); err != nil || total <= 0 {
			t.Fatalf("with an older base image %s: %d %v", img, total, err)
		}
	}
	if _, err := dk.EnsureImage(ctx, img, nil); err != nil {
		t.Fatal(err)
	}
	a.cfg.HelperImage = img
	total, free, err := a.runtimeDisk(ctx)
	if err != nil || total <= 0 || free < 0 || free > total {
		t.Fatalf("runtime disk: %d %d %v", total, free, err)
	}
	if cs, _ := dk.ContainerList(ctx, a.owned()); len(cs) != 0 {
		t.Errorf("the measurement left %d container(s)", len(cs))
	}
}

// TestMainStartsAndStops runs the real entry point against a server that never has work.
func TestMainStartsAndStops(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping a Docker test")
	}
	dk, err := docker.New(dockertest.Host(t))
	if err != nil {
		t.Skipf("no Docker: %v", err)
	}
	if err := dk.Ping(context.Background()); err != nil {
		t.Skipf("no Docker: %v", err)
	}
	var mu sync.Mutex
	var polls []api.LeaseRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/machine/stats" { // the host report runs beside the polls
			w.WriteHeader(204)
			return
		}
		var req api.LeaseRequest
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		polls = append(polls, req)
		mu.Unlock()
		if r.URL.Path != "/v1/machine/lease" || r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(400)
			return
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-r.Context().Done():
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "agent.yaml")
	cfg := &Config{Server: srv.URL, Token: "tok", Name: "pt-main-" + randHex(4),
		Budget: api.Budget{CPUs: 1, Memory: "1GiB"}, WorkDir: t.TempDir()}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Main(ctx, []string{"--config", path, "--grace", "1s"}) }()
	// Start-up (sweeping, pruning, the helper image check) takes a while on a busy Docker
	// host: wait for two polls, not for a fixed time.
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		mu.Lock()
		n := len(polls)
		mu.Unlock()
		if n >= 2 {
			break
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Main: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Main did not return after cancel")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(polls) < 2 || polls[0].Version != Version || polls[0].Budget.Memory != "1GiB" {
		t.Fatalf("polls: %+v", polls)
	}
	// A config written before install ids existed gets one, saved before anything was created.
	saved, err := LoadConfig(path)
	if err != nil || len(saved.InstallID) != 16 || saved.Token != "tok" {
		t.Fatalf("install_id not persisted: %+v %v", saved, err)
	}
	if raw, _ := os.ReadFile(path); strings.Contains(string(raw), "pids_limit") {
		t.Fatalf("defaults were written into the config:\n%s", raw)
	}
	// An invalid config is refused before anything runs.
	os.WriteFile(path, []byte("server: x\n"), 0o600)
	if err := Main(context.Background(), []string{"--config", path}); err == nil || !strings.Contains(err.Error(), "token is required") {
		t.Fatalf("invalid config: %v", err)
	}
}

// TestAgentOnce: with Once (a cloud bake VM), the agent runs one job, reports it and returns
// without being stopped, leaving the second queued job alone.
func TestAgentOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	h := newDockerHarness(t, ctx, "po", func(h *dockerHarness) { h.once = true })
	small := api.Cost{CPUs: 0.5, Memory: "256MiB"}
	first := h.fs.add("first", api.JobSpec{Image: "alpine:3.20", Command: "echo one", Cost: small, TimeoutSec: 60}, h.commit, nil)
	if r := h.waitReport(first); r.ExitCode == nil || *r.ExitCode != 0 {
		t.Fatalf("first job: %+v", r)
	}
	select {
	case err := <-h.runErr:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("Run did not return after the first job")
	}
	second := h.fs.add("second", api.JobSpec{Image: "alpine:3.20", Command: "echo two", Cost: small, TimeoutSec: 60}, h.commit, nil)
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if second.report != nil {
		t.Fatal("the agent ran a second job after Once")
	}
}
