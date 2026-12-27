package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/build"
	"github.com/sunamity/pitlane/internal/docker"
	"github.com/sunamity/pitlane/internal/imagetar/imagetartest"
	"github.com/sunamity/pitlane/internal/server"
	"github.com/sunamity/pitlane/internal/testutil/dockertest"
)

// testRelease signs SHA256SUMS of files (name -> content) with a throwaway ssh-keygen key into
// dir, as the release workflow does, and returns the public key.
func testRelease(t *testing.T, dir string, files map[string][]byte) string {
	t.Helper()
	k := newTestKey(t)
	k.sign(dir, files)
	return k.pub
}

// testKey is a throwaway ssh-keygen key standing in for the release key.
type testKey struct {
	t        *testing.T
	key, pub string
}

func newTestKey(t *testing.T) testKey {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not found")
	}
	key := filepath.Join(t.TempDir(), "key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "test", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	pub, _ := os.ReadFile(key + ".pub")
	return testKey{t: t, key: key, pub: strings.TrimSpace(string(pub))}
}

// sign writes files into dir with a SHA256SUMS of them and its signature.
func (k testKey) sign(dir string, files map[string][]byte) {
	k.t.Helper()
	os.MkdirAll(dir, 0o755)
	var sums strings.Builder
	for name, b := range files {
		os.WriteFile(filepath.Join(dir, name), b, 0o644)
		sum := sha256.Sum256(b)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), name)
	}
	os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums.String()), 0o644)
	os.Remove(filepath.Join(dir, "SHA256SUMS.sig"))
	if out, err := exec.Command("ssh-keygen", "-Y", "sign", "-q", "-f", k.key, "-n", build.ReleaseNamespace, filepath.Join(dir, "SHA256SUMS")).CombinedOutput(); err != nil {
		k.t.Fatalf("ssh-keygen -Y sign: %v: %s", err, out)
	}
}

// A server that keeps earlier releases serves each under /dl/<version>/: the agent takes its own
// release's files from there, and does not fall back to another release when the server keeps
// none of its own (TestBaseLoaderVerifies: a server from before serves only /dl/).
func TestBaseLoaderKeptReleases(t *testing.T) {
	ps := newPitlaneServer(t)
	k := newTestKey(t)
	file := api.BaseImageFile("linux/amd64")
	k.sign(filepath.Join(ps.dlDir, "v1.0.0"), map[string][]byte{file: []byte("tar of v1.0.0")})
	k.sign(ps.dlDir, map[string][]byte{file: []byte("tar of v1.1.0")})
	os.WriteFile(filepath.Join(ps.dlDir, api.VersionFile), []byte("v1.1.0\n"), 0o644)
	b := BaseLoader{Server: ps.url, Arch: "amd64", ReleaseKey: k.pub}
	ctx := context.Background()
	for v, want := range map[string]string{"v1.0.0": "tar of v1.0.0", "v1.1.0": "tar of v1.1.0"} {
		path, sum, err := b.release(ctx, v)
		got := sha256.Sum256([]byte(want))
		if err != nil || path != v+"/"+file || sum != hex.EncodeToString(got[:]) {
			t.Fatalf("%s: %q %q %v", v, path, sum, err)
		}
	}
	if _, _, err := b.release(ctx, "v0.9.0"); err == nil || !strings.Contains(err.Error(), "keeps no SHA256SUMS of release v0.9.0 (it serves v1.1.0)") {
		t.Fatalf("a release the server does not keep: %v", err)
	}
}

// The base image comes from the server's /dl/ only when the release signature and checksum
// hold; nothing reaches the container runtime otherwise.
func TestBaseLoaderVerifies(t *testing.T) {
	dir := t.TempDir()
	file := api.BaseImageFile("linux/amd64")
	pub := testRelease(t, dir, map[string][]byte{file: []byte("the real tar")})
	srv := httptest.NewServer(http.StripPrefix("/dl/", http.FileServer(http.Dir(dir))))
	defer srv.Close()
	b := BaseLoader{Server: srv.URL, Arch: "amd64", TmpDir: t.TempDir()} // no Docker: never reached

	other := testRelease(t, t.TempDir(), map[string][]byte{"x": nil})
	if err := (BaseLoader{Server: srv.URL, Arch: "amd64", ReleaseKey: other}).load(context.Background(), "pitlane-base:v1.0.0", "v1.0.0"); err == nil || !strings.Contains(err.Error(), "another key") {
		t.Fatalf("a signature by another key: %v", err)
	}
	b.ReleaseKey = pub
	os.WriteFile(filepath.Join(dir, file), []byte("a tampered tar"), 0o644)
	if err := b.load(context.Background(), "pitlane-base:v1.0.0", "v1.0.0"); err == nil || !strings.Contains(err.Error(), "does not match the release's SHA256SUMS") {
		t.Fatalf("a tampered tar: %v", err)
	}
	if err := (BaseLoader{Server: srv.URL, Arch: "arm64", ReleaseKey: pub}).load(context.Background(), "pitlane-base:v1.0.0", "v1.0.0"); err == nil || !strings.Contains(err.Error(), "has no pitlane-base-linux-arm64.tar") {
		t.Fatalf("a release without the platform's tar: %v", err)
	}
}

// pitlaneServer is a real `pitlane serve` in-process, for agents that talk to it.
type pitlaneServer struct {
	truncateNext atomic.Bool
	t            *testing.T
	url          string
	admin        string
	srv          *server.Server
	dlDir        string
	client       *http.Client
}

func newPitlaneServer(t *testing.T) *pitlaneServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dl := t.TempDir()
	srv, err := server.New(ctx, server.Options{DataDir: t.TempDir(), DownloadsDir: dl, Version: "test",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.EnsureAdminToken(ctx); err != nil {
		t.Fatal(err)
	}
	admin, _ := os.ReadFile(srv.AdminTokenPath())
	ps := &pitlaneServer{t: t, admin: string(admin), srv: srv, dlDir: dl}
	h := srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// truncateNext cuts the next image download short: the machine must try again.
		if r.Method == "GET" && imageDownload.MatchString(r.URL.Path) && ps.truncateNext.Swap(false) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			w.Write(rec.Body.Bytes()[:rec.Body.Len()/2])
			return
		}
		h.ServeHTTP(w, r)
	}))
	done := make(chan struct{})
	go func() { defer close(done); srv.Run(ctx) }()
	t.Cleanup(func() { cancel(); ts.Close(); <-done; srv.Close() })
	ps.url, ps.client = ts.URL, ts.Client()
	// A test runner's disk may have less free than min_free_disk: its machines still take jobs.
	var set api.Settings
	ps.call("GET", "/v1/settings", nil, &set)
	set.MinFreeDisk = "0"
	ps.call("PUT", "/v1/settings", set, nil)
	return ps
}

var imageDownload = regexp.MustCompile(`^/v1/images/[0-9a-f]{32}/linux-[a-z0-9]+$`)

// call sends body (nil, []byte raw, or JSON) with the admin token and decodes a 2xx into out.
func (p *pitlaneServer) call(method, path string, body, out any) {
	p.t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		r = bytes.NewReader(b)
	default:
		js, _ := json.Marshal(b)
		r = bytes.NewReader(js)
	}
	req, _ := http.NewRequest(method, p.url+path, r)
	req.Header.Set("Authorization", "Bearer "+p.admin)
	resp, err := p.client.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		p.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			p.t.Fatalf("%s %s: %v: %s", method, path, err, data)
		}
	}
}

// join invites and joins a machine and returns its token.
func (p *pitlaneServer) join(name string) string {
	p.t.Helper()
	var inv api.InviteResult
	p.call("POST", "/v1/machines/invites", api.InviteRequest{}, &inv)
	var res api.JoinResult
	p.call("POST", "/v1/machines/join", api.JoinRequest{Code: inv.Code, Name: name, Budget: api.Budget{CPUs: 8, Memory: "8GiB"},
		Platform: "linux/amd64", Version: "test"}, &res)
	return res.Token
}

func (p *pitlaneServer) submit(scope, commit string) string {
	p.t.Helper()
	never := ""
	var res api.SubmitResult
	p.call("POST", "/v1/jobs", api.SubmitRequest{Project: "imgs", Scope: scope, Commit: commit, DedupeKey: &never, NoCache: true}, &res)
	return res.Job.ID
}

// wait waits for the job to end and returns it with its log.
func (p *pitlaneServer) wait(id string) (api.Job, string) {
	p.t.Helper()
	var j api.Job
	for end := time.Now().Add(5 * time.Minute); time.Now().Before(end); {
		p.call("GET", "/v1/jobs/"+id+"/wait?wait_ms=20000", nil, &j)
		if api.Final(j.State) {
			req, _ := http.NewRequest("GET", p.url+"/v1/jobs/"+id+"/log", nil)
			req.Header.Set("Authorization", "Bearer "+p.admin)
			resp, err := p.client.Do(req)
			if err != nil {
				p.t.Fatal(err)
			}
			log, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return j, string(log)
		}
	}
	p.t.Fatalf("job %s did not end: %+v", id, j)
	return j, ""
}

func TestAgentBuildsAndSharesImages(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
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
	agents := map[string]docker.Selector{}
	for _, n := range []string{"a", "b", "c"} {
		agents[n], _ = docker.Select(map[string]string{LabelAgent: "pi" + n + "-" + suffix, LabelInstall: "inst-" + n + "-" + suffix})
	}
	t.Cleanup(func() {
		bg := context.Background()
		for _, sel := range agents {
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
		}
	})

	// The base image of a "release": the test helper image, saved under pitlane-base:<version>
	// into the server's downloads with a signed SHA256SUMS, then removed here.
	helperImg, _ := buildImages(t, dk, agents["a"], arch, suffix)
	// The agents run the release v0.0.0-t<suffix>, whose default base image is this one: only
	// a machine on the default base of the key's release may build.
	oldVersion := Version
	Version = "v0.0.0-t" + suffix
	t.Cleanup(func() { Version = oldVersion })
	base := DefaultHelperImage()
	run(t, ".", "docker", "tag", helperImg, base)
	t.Cleanup(func() {
		// Only exact tags, and only of images carrying this test's labels.
		for _, ref := range []string{base, api.BaseImageRepo + ":latest"} {
			dk.ImageRemove(context.Background(), agents["a"], ref)
		}
	})
	ps := newPitlaneServer(t)
	saved := filepath.Join(t.TempDir(), "base.tar")
	run(t, ".", "docker", "save", "-o", saved, base)
	tarball, _ := os.ReadFile(saved)
	pub := testRelease(t, ps.dlDir, map[string][]byte{api.BaseImageFile("linux/" + arch): tarball})
	if err := dk.ImageRemove(ctx, agents["a"], base); err != nil {
		t.Fatal(err)
	}

	// The project builds from ci/ with a Dockerfile outside it whose default base is a
	// registry that does not exist: the build must use the machine's own base. The image
	// runs as a non-root user, who must own the workspace.
	repo := t.TempDir()
	run(t, repo, "git", "init", "-q")
	os.MkdirAll(filepath.Join(repo, "ci"), 0o755)
	os.MkdirAll(filepath.Join(repo, "docker"), 0o755)
	os.WriteFile(filepath.Join(repo, "ci", "hello.txt"), []byte("hello from the context\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "docker", "app.Dockerfile"), []byte(`ARG BASE=registry.invalid/nobody/pitlane-base:latest
FROM ${BASE}
ARG PITLANE_BASE
ARG GREETING=none
COPY hello.txt /hello.txt
RUN echo "base=$PITLANE_BASE greeting=$GREETING" > /built.txt && useradd -m -u 1234 builder
USER builder
`), 0o644)
	os.WriteFile(filepath.Join(repo, "docker", "broken.Dockerfile"), []byte("FROM pitlane-base\nRUN echo about to fail && exit 3\n"), 0o644)
	run(t, repo, "git", "add", ".")
	run(t, repo, "git", "commit", "-q", "-m", "init")
	commit := run(t, repo, "git", "rev-parse", "HEAD")
	small := api.Cost{CPUs: 0.5, Memory: "512MiB"}
	ps.call("POST", "/v1/projects/imgs/apply", api.ApplyRequest{Spec: api.ProjectSpec{
		Build: &api.ImageBuildSpec{Context: "ci", Dockerfile: "docker/app.Dockerfile", Args: map[string]string{"GREETING": "hi"}},
		Scopes: map[string]api.ScopeSpec{
			"unit":   {Command: `cat /hello.txt /built.txt; id -u; touch ws-owned && echo ws-writable`, Cost: small},
			"broken": {Build: &api.ImageBuildSpec{Context: "ci", Dockerfile: "docker/broken.Dockerfile"}, Command: "true", Cost: small},
			"lonely": {Build: &api.ImageBuildSpec{Context: "ci", Dockerfile: "docker/broken.Dockerfile", Args: map[string]string{"WHY": "nobody builds it"}}, Command: "true", Cost: small},
		},
	}}, nil)
	bundle := filepath.Join(t.TempDir(), "b.bundle")
	run(t, repo, "git", "bundle", "create", "-q", bundle, "HEAD")
	b, _ := os.ReadFile(bundle)
	ps.call("POST", "/v1/projects/imgs/git/upload", b, nil)

	// Machines a and b may build (this test's daemon has no cgroup slice: allow_unbounded_builds);
	// c may not.
	startAgent := func(n string) context.CancelFunc {
		sel := agents[n].Labels()
		a, err := New(&Config{Server: ps.url, Token: ps.join(sel[LabelAgent]), Name: sel[LabelAgent], Budget: api.Budget{CPUs: 8, Memory: "8GiB"},
			WorkDir: t.TempDir(), InstallID: sel[LabelInstall], AllowUnboundedBuilds: n != "c"})
		if err != nil {
			t.Fatal(err)
		}
		a.extra = map[string]string{testLabel: "1"}
		a.heartbeat = 300 * time.Millisecond
		a.releaseKey = pub
		a.Grace = 5 * time.Second
		a.noBuilderWaitFor = 3 * time.Second
		actx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); a.Run(actx) }()
		return func() { stop(); <-done }
	}

	// Two jobs at once on machine A: the helper image comes from the server; one job builds the
	// image, the other waits for it and finds it on the machine.
	j1, j2 := ps.submit("unit", commit), ps.submit("unit", commit)
	stopA := startAgent("a")
	job1, log1 := ps.wait(j1)
	job2, log2 := ps.wait(j2)
	stopA()
	if job1.State != api.StatePassed || job2.State != api.StatePassed {
		t.Fatalf("jobs: %s %s\n--- log 1:\n%s\n--- log 2:\n%s", job1.State, job2.State, log1, log2)
	}
	tag := job1.Spec.ImageBuild.Tag("linux/" + arch)
	t.Cleanup(func() { dk.ImageUntag(context.Background(), agents["a"], tag) }) // exact tag, in pitlane.local/
	if job1.Image == nil || job2.Image == nil {
		t.Fatalf("no image origin: %+v %+v", job1.Image, job2.Image)
	}
	builder, other := job1, job2
	blog, olog := log1, log2
	if job2.Image.Source == api.ImageSourceBuilt {
		builder, other, blog, olog = job2, job1, log2, log1
	}
	if builder.Image.Source != api.ImageSourceBuilt || builder.Image.BuiltBy != agents["a"].Labels()[LabelAgent] || builder.Image.Tag != tag ||
		other.Image.Source != api.ImageSourceLocal {
		t.Fatalf("image origins: %+v / %+v", builder.Image, other.Image)
	}
	for _, want := range []string{"helper image " + base + " loaded", "[pitlane] build: Step 1/", "built " + tag + " in", "uploading " + tag + " to the server", "uploaded " + tag,
		"hello from the context", "base=" + base + " greeting=hi", "1234\n", "ws-writable"} {
		if !strings.Contains(log1+log2, want) {
			t.Errorf("logs lack %q:\n--- builder:\n%s\n--- other:\n%s", want, blog, olog)
		}
	}
	if !strings.Contains(olog, "image "+tag+" is on this machine") {
		t.Errorf("second job did not use the local image:\n%s", olog)
	}
	var ims []api.Image
	ps.call("GET", "/v1/images?project=imgs", nil, &ims)
	built := 0
	for _, im := range ims {
		if im.State == api.ImageBuilt {
			built++
			if im.Tag != tag || im.Size <= 0 || im.BuiltBy != agents["a"].Labels()[LabelAgent] {
				t.Errorf("stored image: %+v", im)
			}
		}
	}
	if built != 1 {
		t.Fatalf("images on the server: %+v", ims)
	}

	// Machine B, on the same runtime after the image is gone from it, loads it from the server.
	if err := dk.ImageRemove(ctx, agents["a"], tag); err != nil {
		t.Fatal(err)
	}
	stopB := startAgent("b")
	defer stopB()
	ps.truncateNext.Store(true) // the first download breaks off: tried again
	job3, log3 := ps.wait(ps.submit("unit", commit))
	if job3.State != api.StatePassed || job3.Image == nil || job3.Image.Source != api.ImageSourceLoaded || job3.Image.BuiltBy != agents["a"].Labels()[LabelAgent] {
		t.Fatalf("job on machine B: %s %+v\n%s", job3.State, job3.Image, log3)
	}
	if !strings.Contains(log3, "loading image "+tag+" from the server") || !strings.Contains(log3, "greeting=hi") ||
		!strings.Contains(log3, "failed (attempt 1 of 3)") {
		t.Errorf("machine B's log:\n%s", log3)
	}
	// The image is on the machine now: its non-root user owns the workspace from the checkout
	// on, with no chown afterwards.
	job5, log5 := ps.wait(ps.submit("unit", commit))
	if job5.State != api.StatePassed || job5.Image == nil || job5.Image.Source != api.ImageSourceLocal ||
		!strings.Contains(log5, "1234\n") || !strings.Contains(log5, "ws-writable") {
		t.Fatalf("job with the image already here: %s %+v\n%s", job5.State, job5.Image, log5)
	}

	// A local copy that is not the server's image (another ID) is replaced by the server's.
	if _, err := dk.EnsureImage(ctx, "alpine:3.20", nil); err != nil {
		t.Fatal(err)
	}
	if err := dk.ImageTag(ctx, "alpine:3.20", tag); err != nil {
		t.Fatal(err)
	}
	job6, log6 := ps.wait(ps.submit("unit", commit))
	if job6.State != api.StatePassed || job6.Image == nil || job6.Image.Source != api.ImageSourceLoaded ||
		!strings.Contains(log6, "removing this machine's copy of "+tag+": it is not the image the server has") {
		t.Fatalf("job after a foreign local copy: %s %+v\n%s", job6.State, job6.Image, log6)
	}
	// Deleted on the server: the machine's copy is no longer trusted; it is built again.
	ps.call("DELETE", "/v1/images/"+job1.Spec.ImageBuild.Keys["linux/"+arch], nil, &[]api.Image{})
	job7, log7 := ps.wait(ps.submit("unit", commit))
	if job7.State != api.StatePassed || job7.Image == nil || job7.Image.Source != api.ImageSourceBuilt ||
		!strings.Contains(log7, "removing this machine's copy of "+tag+": the server no longer has it") {
		t.Fatalf("job after a delete: %s %+v\n%s", job7.State, job7.Image, log7)
	}

	var evs []api.Event
	ps.call("GET", "/v1/events/list?types=image.built,image.loaded", nil, &evs)
	count := map[string]int{}
	for _, e := range evs {
		count[e.Type]++
	}
	// Loaded: job3 twice (the test's proxy cut the first download short after the server had
	// sent it whole) and job6; built: by a, and by b after the delete.
	if count[api.EvImageBuilt] != 2 || count[api.EvImageLoaded] != 3 || evs[0].Type != api.EvImageBuilt || evs[1].JobID != job3.ID {
		t.Errorf("image events: %+v", evs)
	}

	// A failing build fails the job: state error, the build's output in the log.
	job4, log4 := ps.wait(ps.submit("broken", commit))
	if job4.State != api.StateError || !strings.HasPrefix(job4.Reason, "image build failed") || !strings.Contains(job4.Reason, "non-zero code: 3") {
		t.Fatalf("broken build: %s %q\n%s", job4.State, job4.Reason, log4)
	}
	if !strings.Contains(log4, "[pitlane] build: about to fail") {
		t.Errorf("the build output is not in the log:\n%s", log4)
	}
	ps.call("GET", "/v1/images?project=imgs", nil, &ims)
	for _, im := range ims {
		if im.Key == job4.Spec.ImageBuild.Keys["linux/"+arch] && im.State != api.ImageMissing {
			t.Errorf("a failed build left the lease: %+v", im)
		}
	}

	// A Linux machine without cgroup_parent (or allow_unbounded_builds) builds nothing: it waits
	// for another machine, and hands the job back when none builds. With no other machine (a and
	// b are gone), the job then ends with an error.
	stopB()
	for _, n := range []string{"a", "b"} {
		ps.call("DELETE", "/v1/machines/"+agents[n].Labels()[LabelAgent], nil, nil)
	}
	stopC := startAgent("c")
	defer stopC()
	job8, log8 := ps.wait(ps.submit("lonely", commit))
	if job8.State != api.StateError || !strings.Contains(job8.Reason, "no machine that may build it did") || !strings.Contains(job8.Reason, "no other machine can run it") ||
		!strings.Contains(log8, "builds no images without cgroup_parent") || !strings.Contains(log8, "handing the job back") {
		t.Fatalf("job on a machine that may not build: %s %q\n%s", job8.State, job8.Reason, log8)
	}
}

// A rolling upgrade: the server holds release N+1 and keeps N. A machine still on N loads its
// own base image (N's, from /dl/<N>/) and builds and runs a job keyed for N's base (submitted
// before the fetch). A job keyed for N+1's base is handed back at once, not after a 10-minute
// wait for a builder; with no upgrade coming (agent_upgrades off) the server ends the attempt as
// an infrastructure error, to run it on another machine (TestRolloutSoleOldMachine: with an
// upgrade coming, it waits for this one).
func TestAgentDuringRollout(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := dk.Ping(ctx); err != nil {
		t.Skipf("no Docker: %v", err)
	}
	info, err := dk.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	arch := docker.GoArch(info.Architecture)
	platform := "linux/" + arch
	suffix := randHex(4)
	sel, _ := docker.Select(map[string]string{LabelAgent: "pr-" + suffix, LabelInstall: "inst-pr-" + suffix})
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
	oldVersion := Version
	Version = "v0.0.1-t" + suffix // N: this machine's release
	t.Cleanup(func() { Version = oldVersion })
	next := "v0.0.2-t" + suffix // N+1: the server's release
	base := DefaultHelperImage()
	run(t, ".", "docker", "tag", helperImg, base)
	t.Cleanup(func() {
		for _, ref := range []string{base, api.BaseImageRepo + ":latest"} {
			dk.ImageRemove(context.Background(), sel, ref)
		}
	})
	ps := newPitlaneServer(t)
	var set api.Settings
	ps.call("GET", "/v1/settings", nil, &set)
	set.AgentUpgrades = "off" // this test's agent cannot upgrade: no binaries on the server
	ps.call("PUT", "/v1/settings", set, nil)
	k := newTestKey(t)
	saved := filepath.Join(t.TempDir(), "base.tar")
	run(t, ".", "docker", "save", "-o", saved, base)
	tarball, _ := os.ReadFile(saved)
	file := api.BaseImageFile(platform)
	// Release N is current, in the downloads dir itself (as release fetch left it before kept
	// releases); the machine lacks its base image.
	k.sign(ps.dlDir, map[string][]byte{file: tarball})
	os.WriteFile(filepath.Join(ps.dlDir, api.VersionFile), []byte(Version+"\n"), 0o644)
	if err := dk.ImageRemove(ctx, sel, base); err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	run(t, repo, "git", "init", "-q")
	os.MkdirAll(filepath.Join(repo, "ci"), 0o755)
	os.WriteFile(filepath.Join(repo, "ci", "Dockerfile"), []byte("FROM pitlane-base\nARG PITLANE_BASE\nRUN echo \"base=$PITLANE_BASE\" > /built.txt\n"), 0o644)
	run(t, repo, "git", "add", ".")
	run(t, repo, "git", "commit", "-q", "-m", "init")
	commit := run(t, repo, "git", "rev-parse", "HEAD")
	ps.call("POST", "/v1/projects/imgs/apply", api.ApplyRequest{Spec: api.ProjectSpec{
		Build:  &api.ImageBuildSpec{Context: "ci"},
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "cat /built.txt", Cost: api.Cost{CPUs: 0.5, Memory: "512MiB"}}},
	}}, nil)
	bundle := filepath.Join(t.TempDir(), "b.bundle")
	run(t, repo, "git", "bundle", "create", "-q", bundle, "HEAD")
	b, _ := os.ReadFile(bundle)
	ps.call("POST", "/v1/projects/imgs/git/upload", b, nil)

	keyedN := ps.submit("unit", commit) // before the fetch: keyed for N's base
	// `pitlane release fetch` of N+1: N's files stay in their own directory.
	os.MkdirAll(filepath.Join(ps.dlDir, Version), 0o755)
	for _, n := range []string{file, "SHA256SUMS", "SHA256SUMS.sig"} {
		if err := os.Rename(filepath.Join(ps.dlDir, n), filepath.Join(ps.dlDir, Version, n)); err != nil {
			t.Fatal(err)
		}
	}
	nextTar, _ := imagetartest.Tar([]string{api.BaseImageRepo + ":" + next}, "", 10) // never loaded here
	k.sign(ps.dlDir, map[string][]byte{file: nextTar})
	os.WriteFile(filepath.Join(ps.dlDir, api.VersionFile), []byte(next+"\n"), 0o644)
	keyedNext := ps.submit("unit", commit)

	a, err := New(&Config{Server: ps.url, Token: ps.join(sel.Labels()[LabelAgent]), Name: sel.Labels()[LabelAgent], Budget: api.Budget{CPUs: 8, Memory: "8GiB"},
		WorkDir: t.TempDir(), InstallID: sel.Labels()[LabelInstall], AllowUnboundedBuilds: true})
	if err != nil {
		t.Fatal(err)
	}
	a.extra = map[string]string{testLabel: "1"}
	a.heartbeat = 300 * time.Millisecond
	a.releaseKey = k.pub
	a.Grace = 5 * time.Second
	a.noBuilderWaitFor = time.Hour // were it to wait for a builder, the test would time out
	actx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); a.Run(actx) }()
	defer func() { stop(); <-done }()

	start := time.Now()
	jobN, logN := ps.wait(keyedN)
	if jobN.State != api.StatePassed || jobN.Image == nil || jobN.Image.Source != api.ImageSourceBuilt {
		t.Fatalf("job keyed for the machine's release: %s %q %+v\n%s", jobN.State, jobN.Reason, jobN.Image, logN)
	}
	t.Cleanup(func() { dk.ImageUntag(context.Background(), sel, jobN.Spec.ImageBuild.Tag(platform)) })
	for _, want := range []string{"downloading " + Version + "/" + file, "helper image " + base + " loaded", "base=" + base} {
		if !strings.Contains(logN, want) {
			t.Errorf("log lacks %q:\n%s", want, logN)
		}
	}
	jobNext, logNext := ps.wait(keyedNext)
	if jobNext.State != api.StateError || !strings.Contains(jobNext.Reason, "may not build the job's image") || !strings.Contains(jobNext.Reason, "no upgrade of it is coming") ||
		!strings.Contains(jobNext.Reason, "no other machine can run it") {
		t.Fatalf("job keyed for the server's newer release: %s %q\n%s", jobNext.State, jobNext.Reason, logNext)
	}
	if !strings.Contains(logNext, "handing the job back") || strings.Contains(logNext, "waiting for another machine") {
		t.Errorf("log of the job keyed for the newer release:\n%s", logNext)
	}
	if d := time.Since(start); d > 5*time.Minute {
		t.Errorf("took %s", d)
	}
}

// staticHelper builds testdata/helperbin as a static linux binary for arch.
func staticHelper(t *testing.T, arch string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "pitlane")
	build := exec.Command(goTool(), "build", "-o", bin, "./testdata/helperbin")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build helper binary: %v\n%s", err, out)
	}
	return bin
}

// A development build can be its own helper only as a static linux binary of the runtime's
// architecture; otherwise it says how to get one.
func TestDevBinaryUsable(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: builds a binary")
	}
	bin := staticHelper(t, "amd64")
	if err := devBinaryUsable(bin, "amd64"); err != nil {
		t.Fatalf("a static linux/amd64 binary: %v", err)
	}
	if err := devBinaryUsable(bin, "arm64"); err == nil || !strings.Contains(err.Error(), "runtime is linux/arm64") {
		t.Fatalf("wrong architecture: %v", err)
	}
	notELF := filepath.Join(t.TempDir(), "x")
	os.WriteFile(notELF, []byte("#!/bin/sh\n"), 0o755)
	if err := devBinaryUsable(notELF, "amd64"); err == nil || !strings.Contains(err.Error(), "not a linux one") {
		t.Fatalf("not an ELF file: %v", err)
	}
	err := BaseLoader{Arch: "arm64", Executable: bin}.buildDev(context.Background(), "pitlane-base:dev") // no Docker: never reached
	if err == nil || !strings.Contains(err.Error(), "CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./cmd/pitlane") || !strings.Contains(err.Error(), "helper_image") {
		t.Fatalf("the fix is not named: %v", err)
	}
}

// A development build (version not a release) builds pitlane-base:<version> from its own binary.
func TestBaseLoaderBuildsDevImage(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: skipping the Docker integration test")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not installed")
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
	sel, _ := docker.Select(map[string]string{LabelAgent: "pd-" + suffix, LabelInstall: "inst-" + suffix})
	ref := "pitlane-base:dev-t" + suffix
	t.Cleanup(func() { dk.ImageRemove(context.Background(), sel, ref) }) // exact tag, this test's labels only
	b := BaseLoader{Docker: dk, Arch: arch, Labels: sel.Labels(), Executable: staticHelper(t, arch)}
	how, err := b.Ensure(ctx, ref)
	if err != nil || how != "built" {
		t.Fatalf("Ensure: %q %v", how, err)
	}
	out := run(t, ".", "docker", "run", "--rm", "--entrypoint", "sh", ref, "-c",
		`git --version >/dev/null && command -v bash curl timeout >/dev/null && (pitlane 2>&1 || true)`)
	if !strings.Contains(out, "usage: pitlane helper") {
		t.Fatalf("the dev base image lacks git, the readiness tools or the binary: %s", out)
	}
	if how, err := b.Ensure(ctx, ref); err != nil || how != "present" {
		t.Fatalf("second Ensure: %q %v", how, err)
	}
}
