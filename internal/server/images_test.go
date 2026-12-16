package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
	"github.com/sunamity/pitlane/internal/imagetar/imagetartest"
	"github.com/sunamity/pitlane/internal/store"
)

// imageTar builds a docker-save style tar of one image (imagetartest.Tar).
func imageTar(t *testing.T, tags []string, indexName string, pad int) []byte {
	t.Helper()
	b, _ := imagetartest.Tar(tags, indexName, pad)
	return b
}

// buildProject applies project "app" that builds from ci/Dockerfile and uploads a commit with
// it; it returns the commit.
// leaseBody is a machine's build lease request on the default base of the server's version
// ("test", set by buildProject; the server serves no base image tar).
var leaseBody = api.ImageLeaseRequest{BaseRef: "pitlane-base:test", Version: "test"}

func (h *harness) buildProject() string {
	h.t.Helper()
	h.srv.opts.Version = "test"
	src := gittest.New(h.t)
	os.MkdirAll(filepath.Join(src.Dir, "ci"), 0o755)
	os.WriteFile(filepath.Join(src.Dir, "ci", "Dockerfile"), []byte("FROM pitlane-base\n"), 0o644)
	src.Git("add", ".")
	commit := src.Commit()
	spec := api.ProjectSpec{Build: &api.ImageBuildSpec{Context: "ci"}, Scopes: map[string]api.ScopeSpec{
		"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}},
	}}
	h.call("POST", "/v1/projects/app/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	h.call("POST", "/v1/projects/app/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	return commit
}

// leasedBuildJob submits a job of app (never joined with another) and leases it to the machine.
func (h *harness) leasedBuildJob(commit, mtok string) api.Lease {
	h.t.Helper()
	never := ""
	h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "app", Scope: "unit", Commit: commit, DedupeKey: &never}, &api.SubmitResult{})
	var l api.Lease
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 2000, Running: []string{}}, &l)
	if l.Spec.ImageBuild == nil {
		h.t.Fatalf("lease without image_build: %+v", l.Spec)
	}
	return l
}

func imagePath(l api.Lease, suffix string) string {
	return "/v1/images/" + l.Spec.ImageBuild.Keys["linux/amd64"] + "/linux-amd64" + suffix + "?job=" + l.JobID + "&lease=" + l.LeaseID
}

func TestImageBuildSingleFlight(t *testing.T) {
	h := newHarness(t)
	commit := h.buildProject()
	_, tokA := h.joinMachine("a")
	_, tokB := h.joinMachine("b")
	la := h.leasedBuildJob(commit, tokA)
	lb := h.leasedBuildJob(commit, tokB)
	key := la.Spec.ImageBuild.Keys["linux/amd64"]
	tag := la.Spec.ImageBuild.Tag("linux/amd64")
	if lb.Spec.ImageBuild.Keys["linux/amd64"] != key || tag != "pitlane.local/default/app:"+key || la.Spec.Image != "pitlane.local/default/app" {
		t.Fatalf("both jobs need the same image: %v / %v", la.Spec.ImageBuild, lb.Spec.ImageBuild)
	}

	// Submitting recorded the image on both platforms as missing.
	var ims []api.Image
	h.call("GET", "/v1/images?project=app", h.token("viewer", "read"), nil, &ims)
	if len(ims) != 2 || ims[0].State != api.ImageMissing || ims[0].Tag == "" {
		t.Fatalf("images after submit: %+v", ims)
	}

	// Nobody built it: not found, also after a short wait.
	h.fail("GET", imagePath(la, "")+"&wait_ms=50", tokA, nil, api.CodeNotFound)

	// A gets the build; B is told A builds it.
	var lease api.ImageLease
	h.call("POST", imagePath(la, "/lease"), tokA, leaseBody, &lease)
	if lease.Tag != tag || lease.BuildTimeoutMs != 30*60*1000 || lease.MaxBytes != 8<<30 {
		t.Fatalf("image lease: %+v", lease)
	}
	h.call("POST", imagePath(la, "/lease"), tokA, leaseBody, &lease) // the holder may ask again
	e, _ := h.fail("POST", imagePath(lb, "/lease"), tokB, leaseBody, api.CodeImageBuilding)
	if !strings.Contains(e.Message, "building on a") {
		t.Fatalf("image_building: %+v", e)
	}
	h.call("GET", "/v1/images", h.admin, nil, &ims)
	amd := slices.IndexFunc(ims, func(im api.Image) bool { return im.Platform == "linux/amd64" })
	if amd < 0 || ims[amd].State != api.ImageBuilding || ims[amd].BuildingOn != "a" {
		t.Fatalf("building: %+v", ims)
	}

	// Base identity: only a machine on the default base of the key's release builds; one with
	// its own helper_image, or of another version, only loads.
	for _, req := range []api.ImageLeaseRequest{
		{BaseRef: "registry.example.com/my-base:1", Version: "test"},
		{BaseRef: "pitlane-base:v9.9.9", Version: "v9.9.9"},
		{},
	} {
		h.fail("POST", imagePath(lb, "/lease"), tokB, req, api.CodeBuildRefused)
	}

	// B waits; A's upload wakes it with the image.
	good, goodID := imagetartest.Tar([]string{tag}, tag, 4096)
	got := make(chan []byte, 1)
	go func() {
		resp, body := h.do("GET", imagePath(lb, "")+"&wait_ms=10000", tokB, nil)
		if resp.StatusCode != 200 {
			body = nil
		}
		got <- body
	}()
	time.Sleep(200 * time.Millisecond)

	// Only the lease holder uploads, and only a tar of this very tag.
	h.fail("PUT", imagePath(lb, ""), tokB, good, api.CodeConflict)
	for name, bad := range map[string][]byte{
		"not a tar":     []byte("garbage that is not a tar at all, nowhere near 512 bytes"),
		"other tag":     imageTar(t, []string{"alpine:latest"}, "", 10),
		"two tags":      imageTar(t, []string{tag, "alpine:latest"}, "", 10),
		"index renames": imageTar(t, []string{tag}, "docker.io/library/alpine:latest", 10),
		"no manifest":   imageTar(t, nil, "", 10),
		"symlink bypass": first(imagetartest.Tar([]string{tag}, "", 10, imagetartest.Entry{Name: "d", Link: "."},
			imagetartest.Entry{Name: "d/manifest.json", Body: []byte(`[{"RepoTags":["alpine:latest"]}]`)})),
	} {
		e, _ := h.fail("PUT", imagePath(la, ""), tokA, bad, api.CodeBadRequest)
		if !strings.Contains(e.Message, tag) && name != "not a tar" {
			t.Errorf("%s: %+v", name, e)
		}
	}
	select {
	case <-got:
		t.Fatal("the waiter returned before the upload")
	default:
	}
	var built api.Image
	h.call("PUT", imagePath(la, ""), tokA, good, &built)
	sum := sha256.Sum256(good)
	if built.State != api.ImageBuilt || built.BuiltBy != "a" || built.Size != int64(len(good)) || built.SHA256 != hex.EncodeToString(sum[:]) || built.BuiltJob != la.JobID {
		t.Fatalf("built: %+v", built)
	}
	select {
	case b := <-got:
		if !bytes.Equal(b, good) {
			t.Fatalf("the waiter got %d bytes, want the uploaded %d", len(b), len(good))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter was not woken by the upload")
	}
	if !slices.Contains(built.ImageIDs, goodID) {
		t.Fatalf("image IDs %v lack the config digest %s", built.ImageIDs, goodID)
	}
	keyDir := filepath.Join(h.srv.opts.DataDir, "images", "default", "app", key)
	storedFile := func() string { // the file name is server-internal: read it from the store
		im, _ := h.srv.store.Image(context.Background(), api.DefaultOrg, key, "linux/amd64")
		return im.File
	}
	built.File = storedFile()
	stored := filepath.Join(keyDir, built.File)
	if _, err := os.Stat(stored); err != nil || !strings.HasPrefix(built.File, "linux-amd64-") {
		t.Fatalf("stored file %q: %v", built.File, err)
	}
	if _, err := os.Stat(strings.TrimSuffix(stored, ".tar") + ".json"); err != nil {
		t.Fatalf("stored metadata: %v", err)
	}
	// What a machine checks its copy against: the IDs and the sha256, also on the download.
	var info api.Image
	h.call("GET", imagePath(lb, "/info"), tokB, nil, &info)
	if info.State != api.ImageBuilt || !slices.Equal(info.ImageIDs, built.ImageIDs) || info.SHA256 != built.SHA256 {
		t.Fatalf("info: %+v", info)
	}
	resp, _ := h.do("GET", imagePath(lb, ""), tokB, nil)
	if resp.Header.Get("X-Pitlane-Image-Id") != strings.Join(built.ImageIDs, ",") || resp.Header.Get("X-Pitlane-Image-Sha256") != built.SHA256 ||
		resp.Header.Get("X-Pitlane-Image-Max") != strconv.FormatInt(8<<30, 10) {
		t.Fatalf("download headers: %v", resp.Header)
	}
	h.fail("POST", imagePath(lb, "/lease"), tokB, leaseBody, api.CodeConflict) // built: nothing to lease

	var evs []api.Event
	h.call("GET", "/v1/events/list?types=image.built,image.loaded", h.admin, nil, &evs)
	if len(evs) != 3 || evs[0].Type != api.EvImageBuilt || evs[0].Machine != "a" || evs[1].Type != api.EvImageLoaded || evs[1].Machine != "b" || evs[1].JobID != lb.JobID {
		t.Fatalf("events: %+v", evs)
	}

	// A recorded image whose file is gone (a data dir restored without images/) is forgotten,
	// so a machine builds it again instead of being told it is already built.
	saved, _ := os.ReadFile(stored)
	os.Remove(stored)
	h.fail("GET", imagePath(lb, ""), tokB, nil, api.CodeNotFound)
	h.call("POST", imagePath(lb, "/lease"), tokB, leaseBody, &api.ImageLease{})
	h.call("PUT", imagePath(lb, ""), tokB, saved, &built)
	stored = filepath.Join(keyDir, storedFile())

	// Admin deletes it: missing again, file gone.
	var removed []api.Image
	h.call("DELETE", "/v1/images/"+key+"?platform=linux-amd64", h.admin, nil, &removed)
	if len(removed) != 1 {
		t.Fatalf("delete: %+v", removed)
	}
	h.fail("GET", imagePath(lb, ""), tokB, nil, api.CodeNotFound)
	if _, err := os.Stat(stored); !os.IsNotExist(err) {
		t.Fatalf("file after delete: %v", err)
	}
}

func TestImageLeaseReleaseAndLimits(t *testing.T) {
	h := newHarness(t)
	commit := h.buildProject()
	_, tokA := h.joinMachine("a")
	_, tokB := h.joinMachine("b")
	la := h.leasedBuildJob(commit, tokA)
	lb := h.leasedBuildJob(commit, tokB)
	h.call("POST", imagePath(la, "/lease"), tokA, leaseBody, &api.ImageLease{})

	// A waiter sees a release at once and may build itself.
	released := make(chan int, 1)
	go func() {
		resp, _ := h.do("GET", imagePath(lb, "")+"&wait_ms=10000", tokB, nil)
		released <- resp.StatusCode
	}()
	time.Sleep(200 * time.Millisecond)
	h.call("DELETE", imagePath(la, "/lease"), tokA, nil, nil)
	select {
	case st := <-released:
		if st != http.StatusNotFound {
			t.Fatalf("waiter after release: %d", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter was not woken by the release")
	}
	h.call("POST", imagePath(lb, "/lease"), tokB, leaseBody, &api.ImageLease{})

	// image_max caps the upload.
	h.call("PUT", "/v1/settings", h.admin, api.Settings{ImageMax: "1MiB"}, &api.Settings{})
	big := imageTar(t, []string{lb.Spec.ImageBuild.Tag("linux/amd64")}, "", 2<<20)
	h.fail("PUT", imagePath(lb, ""), tokB, big, api.CodeTooLarge)

	// The machine reaches only images its leased jobs need, and only with its own lease.
	other := strings.Repeat("0", 32)
	h.fail("GET", "/v1/images/"+other+"/linux-amd64?job="+lb.JobID+"&lease="+lb.LeaseID, tokB, nil, api.CodeNotFound)
	h.fail("GET", imagePath(la, ""), tokB, nil, api.CodeStaleLease)
	h.fail("GET", "/v1/images/nothex/linux-amd64?job="+lb.JobID+"&lease="+lb.LeaseID, tokB, nil, api.CodeBadRequest)
	h.fail("GET", "/v1/images/"+other+"/windows-amd64?job="+lb.JobID+"&lease="+lb.LeaseID, tokB, nil, api.CodeBadRequest)

	// Machine operations take machine tokens only; images.list takes read, delete admin.
	viewer := h.token("viewer", "read")
	h.fail("GET", imagePath(lb, ""), h.admin, nil, api.CodeForbidden)
	h.fail("PUT", imagePath(lb, ""), viewer, big, api.CodeForbidden)
	h.fail("GET", imagePath(lb, ""), "", nil, api.CodeUnauthorized)
	h.call("GET", "/v1/images", viewer, nil, &[]api.Image{})
	h.fail("GET", "/v1/images", tokB, nil, api.CodeForbidden)
	h.fail("DELETE", "/v1/images/"+other, viewer, nil, api.CodeForbidden)
	h.fail("DELETE", "/v1/images/"+other, h.token("ops", "operate"), nil, api.CodeForbidden)
	h.fail("DELETE", "/v1/images/"+other, tokB, nil, api.CodeForbidden)

	// The UI's listener serves no machine operation.
	ui := httptest.NewServer(h.srv.UIHandler())
	defer ui.Close()
	resp, err := http.Get(ui.URL + imagePath(lb, ""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("ui_listen served machine.image_get: %d", resp.StatusCode)
	}
}

// fakeClock is a server clock tests move; the server's Run goroutine reads it too.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func (c *fakeClock) Add(d time.Duration) { c.Set(c.Now().Add(d)) }

// The build lease lives exactly as long as the builder's job lease: heartbeats keep both, a
// missed heartbeat or the end of the job frees it, and then another machine builds.
func TestImageLeaseFollowsTheJobLease(t *testing.T) {
	clock := &fakeClock{now: time.Now()}
	h := newHarnessAt(t, clock.Now)
	commit := h.buildProject()
	_, tokA := h.joinMachine("a")
	_, tokB := h.joinMachine("b")
	la := h.leasedBuildJob(commit, tokA)
	lb := h.leasedBuildJob(commit, tokB)
	h.call("POST", imagePath(la, "/lease"), tokA, leaseBody, &api.ImageLease{})
	key := la.Spec.ImageBuild.Keys["linux/amd64"]
	ctx := context.Background()
	state := func() api.Image {
		im, _ := h.srv.store.Image(ctx, api.DefaultOrg, key, "linux/amd64")
		return im
	}
	heartbeat := func(l api.Lease, tok string) {
		h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/log?lease="+l.LeaseID+"&offset=0", tok, []byte{}, &api.LogReply{})
	}

	// 20 s later both heartbeat: A's job lease, and with it its build lease, runs 30 s more.
	clock.Add(20 * time.Second)
	heartbeat(la, tokA)
	heartbeat(lb, tokB)
	clock.Add(20 * time.Second)
	if im := state(); im.State != api.ImageBuilding || im.BuildingOn != "a" {
		t.Fatalf("held lease: %+v", im)
	}
	// A misses its heartbeats: 15 s on its job lease has run out, and the build lease with it.
	heartbeat(lb, tokB)
	clock.Add(15 * time.Second)
	if im := state(); im.State != api.ImageMissing {
		t.Fatalf("after the job lease ran out: %+v", im)
	}
	h.call("POST", imagePath(lb, "/lease"), tokB, leaseBody, &api.ImageLease{})
	if im := state(); im.State != api.ImageBuilding || im.BuildingOn != "b" {
		t.Fatalf("B's lease: %+v", im)
	}
	// B's job ends without an upload: the build lease ends with it.
	h.call("POST", "/v1/jobs/"+lb.JobID+"/attempt/report?lease="+lb.LeaseID, tokB, api.Report{State: api.StateError, Reason: "image build failed: x"}, nil)
	if im := state(); im.State != api.ImageMissing {
		t.Fatalf("after the job ended: %+v", im)
	}
}

func TestImageRetention(t *testing.T) {
	clock := &fakeClock{now: time.Now().Add(-30 * 24 * time.Hour)}
	h := newHarnessAt(t, clock.Now)
	ctx := context.Background()
	org := api.DefaultOrg
	src := gittest.New(t)
	os.MkdirAll(filepath.Join(src.Dir, "ci"), 0o755)
	spec := api.ProjectSpec{Build: &api.ImageBuildSpec{Context: "ci"}, Scopes: map[string]api.ScopeSpec{
		"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}},
	}}
	for _, p := range []string{"app", "other"} {
		h.call("POST", "/v1/projects/"+p+"/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	}
	// submit commits a new ci/Dockerfile and submits it to project p: a new key.
	var jobs []string
	submit := func(p string, n int) map[string]string {
		os.WriteFile(filepath.Join(src.Dir, "ci", "Dockerfile"), []byte(fmt.Sprintf("FROM pitlane-base\nRUN echo %d\n", n)), 0o644)
		src.Git("add", ".")
		commit := src.Commit()
		h.call("POST", "/v1/projects/"+p+"/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
		var res api.SubmitResult
		h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: p, Scope: "unit", Commit: commit}, &res)
		jobs = append(jobs, res.Job.ID)
		return res.Job.Spec.ImageBuild.Keys
	}
	// Five builds of app, a day apart (oldest first), and one of other, all a month old; then
	// one of app today. Each build has a key per platform.
	var builds []map[string]string
	for i := range 5 {
		builds = append(builds, submit("app", i))
		clock.Add(24 * time.Hour)
	}
	other := submit("other", 9)
	now := time.Now()
	clock.Set(now)
	recent := submit("app", 10)

	// image_retention 0 keeps everything.
	h.call("PUT", "/v1/settings", h.admin, api.Settings{ImageRetention: "0"}, &api.Settings{})
	h.srv.retain(ctx, now)
	if ims, _ := h.srv.store.Images(ctx, org, ""); len(ims) != 14 {
		t.Fatalf("retention 0 removed images: %d left", len(ims))
	}
	// Defaults (14d, keep 3): on each platform app keeps today's key and the two newest old
	// ones; other keeps its only key, however old. And the oldest build of app stays too: its
	// job is still queued, and needs it. The other jobs are done.
	for _, id := range jobs[1:] {
		h.call("POST", "/v1/jobs/"+id+"/cancel", h.admin, api.CancelRequest{}, &api.CancelResult{})
	}
	h.call("PUT", "/v1/settings", h.admin, api.Settings{}, &api.Settings{})
	h.srv.retain(ctx, now)
	left := map[string]bool{}
	ims, _ := h.srv.store.Images(ctx, org, "")
	for _, im := range ims {
		left[im.Key] = true
	}
	var want []string
	for _, b := range []map[string]string{recent, builds[4], builds[3], other, builds[0]} {
		want = append(want, b["linux/amd64"], b["linux/arm64"])
	}
	if len(left) != len(want) {
		t.Fatalf("kept %v, want %v", left, want)
	}
	for _, k := range want {
		if !left[k] {
			t.Errorf("key %s removed", k)
		}
	}
	var doc api.Doctor
	h.call("GET", "/v1/doctor", h.admin, nil, &doc)
	found := false
	for _, c := range doc.Checks {
		found = found || c.Name == "images" && c.OK && strings.Contains(c.Detail, " in ")
	}
	if !found {
		t.Errorf("doctor has no images check: %+v", doc.Checks)
	}
}

func first(b []byte, _ string) []byte { return b }

// A machine whose job lost the build lease cannot store its image over a newer one: its upload
// is refused, and the stored image and its file stay as they are.
func TestImageStalePut(t *testing.T) {
	h := newHarness(t)
	commit := h.buildProject()
	_, tokA := h.joinMachine("a")
	_, tokB := h.joinMachine("b")
	la := h.leasedBuildJob(commit, tokA)
	lb := h.leasedBuildJob(commit, tokB)
	tag := la.Spec.ImageBuild.Tag("linux/amd64")
	h.call("POST", imagePath(la, "/lease"), tokA, leaseBody, &api.ImageLease{})
	// A's job ends (its build lease with it); B builds and stores its image.
	h.call("POST", "/v1/jobs/"+la.JobID+"/attempt/report?lease="+la.LeaseID, tokA, api.Report{State: api.StateError, Reason: "x"}, nil)
	h.call("POST", imagePath(lb, "/lease"), tokB, leaseBody, &api.ImageLease{})
	newer := imageTar(t, []string{tag}, "", 100)
	var built api.Image
	h.call("PUT", imagePath(lb, ""), tokB, newer, &built)
	// A's late upload: refused (its job's lease is gone, and with it the build lease).
	stale := imageTar(t, []string{tag}, "", 100)
	resp, _ := h.do("PUT", imagePath(la, ""), tokA, stale)
	if resp.StatusCode < 400 {
		t.Fatalf("stale upload accepted: %d", resp.StatusCode)
	}
	dir := filepath.Join(h.srv.opts.DataDir, "images", "default", "app", built.Key)
	im, _ := h.srv.store.Image(context.Background(), api.DefaultOrg, built.Key, "linux/amd64")
	built.File = im.File
	ents, _ := os.ReadDir(dir)
	if len(ents) != 2 { // the stored tar and its .json
		t.Fatalf("files after a stale upload: %v", ents)
	}
	got, _ := os.ReadFile(filepath.Join(dir, built.File))
	if !bytes.Equal(got, newer) {
		t.Fatal("the stored image changed")
	}
}

// Who may build: machines with every label of build_labels, on the base the key was computed
// for (the ID of the base image tar the server serves).
func TestImageBuildPolicy(t *testing.T) {
	h := newHarness(t)
	commit := h.buildProject()
	// The server serves a base image tar: keys and builders follow it.
	base, baseID := imagetartest.Tar([]string{"pitlane-base:test"}, "", 10)
	os.MkdirAll(h.srv.opts.DownloadsDir, 0o755)
	os.WriteFile(filepath.Join(h.srv.opts.DownloadsDir, "pitlane-base-linux-amd64.tar"), base, 0o644)
	_, tokA := h.joinMachine("a")
	la := h.leasedBuildJob(commit, tokA)
	wrongBase := api.ImageLeaseRequest{BaseRef: "pitlane-base:test", Version: "test", BaseID: "sha256:" + strings.Repeat("0", 64)}
	e, _ := h.fail("POST", imagePath(la, "/lease"), tokA, wrongBase, api.CodeBuildRefused)
	if !strings.Contains(e.Message, "pitlane-base-linux-amd64.tar") {
		t.Fatalf("refusal: %+v", e)
	}
	// build_labels: a has only "linux" (joinMachine).
	h.call("PUT", "/v1/settings", h.admin, api.Settings{BuildLabels: []string{"builder"}}, &api.Settings{})
	right := api.ImageLeaseRequest{BaseRef: "pitlane-base:test", Version: "test", BaseID: baseID}
	e, _ = h.fail("POST", imagePath(la, "/lease"), tokA, right, api.CodeBuildRefused)
	if !strings.Contains(e.Message, "builder") {
		t.Fatalf("build_labels refusal: %+v", e)
	}
	h.call("PUT", "/v1/settings", h.admin, api.Settings{BuildLabels: []string{"linux"}}, &api.Settings{})
	h.call("POST", imagePath(la, "/lease"), tokA, right, &api.ImageLease{})
}

// Past images_total_max the least recently used images go, never one a queued job needs.
func TestImageQuota(t *testing.T) {
	h := newHarness(t)
	commit := h.buildProject()
	_, tokA := h.joinMachine("a")
	la := h.leasedBuildJob(commit, tokA)
	tag := la.Spec.ImageBuild.Tag("linux/amd64")
	h.call("POST", imagePath(la, "/lease"), tokA, leaseBody, &api.ImageLease{})
	h.call("PUT", imagePath(la, ""), tokA, imageTar(t, []string{tag}, "", 3<<20), &api.Image{})
	key := la.Spec.ImageBuild.Keys["linux/amd64"]
	ctx := context.Background()
	st := api.Settings{ImagesTotalMax: "1MiB"}
	// The job is running: its image stays, even over the quota.
	h.srv.enforceImageQuota(ctx, api.DefaultOrg, st, "", "")
	if im, _ := h.srv.store.Image(ctx, api.DefaultOrg, key, "linux/amd64"); im.State != api.ImageBuilt {
		t.Fatalf("an image a running job needs was evicted: %+v", im)
	}
	h.call("POST", "/v1/jobs/"+la.JobID+"/attempt/report?lease="+la.LeaseID, tokA, api.Report{State: api.StatePassed, ExitCode: new(int)}, nil)
	h.srv.enforceImageQuota(ctx, api.DefaultOrg, st, "", "")
	if im, _ := h.srv.store.Image(ctx, api.DefaultOrg, key, "linux/amd64"); im.State != api.ImageMissing {
		t.Fatalf("over the quota, unused: %+v", im)
	}
	if ents, _ := os.ReadDir(filepath.Join(h.srv.opts.DataDir, "images", "default", "app", key)); len(ents) != 0 {
		t.Fatalf("files left: %v", ents)
	}
}

// The race the unique file names exist for: A's upload passes the lease check, A's job (and
// with it the build lease) ends while A still streams, B stores its image; then A's upload ends.
// It is refused, its own file deleted, and B's stored image and file stay as they are.
func TestImageStalePutMidUpload(t *testing.T) {
	h := newHarness(t)
	commit := h.buildProject()
	_, tokA := h.joinMachine("a")
	_, tokB := h.joinMachine("b")
	la := h.leasedBuildJob(commit, tokA)
	lb := h.leasedBuildJob(commit, tokB)
	tag := la.Spec.ImageBuild.Tag("linux/amd64")
	key := la.Spec.ImageBuild.Keys["linux/amd64"]
	h.call("POST", imagePath(la, "/lease"), tokA, leaseBody, &api.ImageLease{})

	stale := imageTar(t, []string{tag}, "", 64<<10)
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("PUT", h.ts.URL+imagePath(la, ""), pr)
	req.Header.Set("Authorization", "Bearer "+tokA)
	result := make(chan int, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			result <- 0
			return
		}
		resp.Body.Close()
		result <- resp.StatusCode
	}()
	pw.Write(stale[:len(stale)/2]) // the server has checked the lease and streams to a file

	h.call("POST", "/v1/jobs/"+la.JobID+"/attempt/report?lease="+la.LeaseID, tokA, api.Report{State: api.StateError, Reason: "x"}, nil)
	h.call("POST", imagePath(lb, "/lease"), tokB, leaseBody, &api.ImageLease{})
	newer := imageTar(t, []string{tag}, "", 100)
	h.call("PUT", imagePath(lb, ""), tokB, newer, &api.Image{})

	pw.Write(stale[len(stale)/2:])
	pw.Close()
	if st := <-result; st != http.StatusConflict {
		t.Fatalf("A's late upload: status %d, want 409", st)
	}
	im, _ := h.srv.store.Image(context.Background(), api.DefaultOrg, key, "linux/amd64")
	if im.BuiltBy != "b" {
		t.Fatalf("stored image: %+v", im)
	}
	dir := filepath.Join(h.srv.opts.DataDir, "images", "default", "app", key)
	got, err := os.ReadFile(filepath.Join(dir, im.File))
	if err != nil || !bytes.Equal(got, newer) {
		t.Fatalf("B's stored file changed: %v", err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 2 { // B's tar and its .json: A's file is gone
		t.Fatalf("files: %v", ents)
	}
}

// During a rollout the downloads dir holds the new release and keeps the previous one. A machine
// still on the previous release builds the images keyed for its base (jobs submitted before the
// fetch); an image keyed for the new base gets base_mismatch at once, not build_refused (which
// would have it wait for a builder), so the job goes elsewhere or waits for its upgrade.
func TestImageBuildOnKeptRelease(t *testing.T) {
	h := newHarness(t)
	commit := h.buildProject()
	dir := h.srv.opts.DownloadsDir
	file := api.BaseImageFile("linux/amd64")
	type rel struct {
		tar, sums []byte
		sum, id   string
	}
	mk := func(version string) rel {
		tar, id := imagetartest.Tar([]string{"pitlane-base:" + version}, "", 10)
		s := sha256.Sum256(tar)
		sum := hex.EncodeToString(s[:])
		return rel{tar, []byte(sum + "  " + file + "\n"), sum, id}
	}
	put := func(at string, r rel) {
		os.MkdirAll(at, 0o755)
		os.WriteFile(filepath.Join(at, file), r.tar, 0o644)
		os.WriteFile(filepath.Join(at, "SHA256SUMS"), r.sums, 0o644)
	}
	v0, v1 := mk("v1.0.0"), mk("v1.1.0")
	// v1.0.0 is current, as release fetch left it before kept releases: in the dir itself.
	put(dir, v0)
	os.WriteFile(filepath.Join(dir, api.VersionFile), []byte("v1.0.0\n"), 0o644)
	_, tokA := h.joinMachine("a")
	keyedOld := h.leasedBuildJob(commit, tokA)
	if b := keyedOld.Spec.ImageBuild.Bases["linux/amd64"]; b != "sha256:"+v0.sum {
		t.Fatalf("recorded base %q, want sha256:%s", b, v0.sum)
	}
	onOld := api.ImageLeaseRequest{BaseRef: "pitlane-base:v1.0.0", Version: "v1.0.0", BaseID: v0.id}
	onNew := api.ImageLeaseRequest{BaseRef: "pitlane-base:v1.1.0", Version: "v1.1.0", BaseID: v1.id}
	release := func(l api.Lease) { h.call("DELETE", imagePath(l, "/lease"), tokA, nil, nil) }

	// v1.1.0 is fetched; v1.0.0 keeps its files in its own directory.
	put(filepath.Join(dir, "v1.0.0"), v0)
	put(dir, v1)
	os.WriteFile(filepath.Join(dir, api.VersionFile), []byte("v1.1.0\n"), 0o644)
	_, tokB := h.joinMachine("b")
	keyedNew := h.leasedBuildJob(commit, tokB)
	if keyedNew.Spec.ImageBuild.Keys["linux/amd64"] == keyedOld.Spec.ImageBuild.Keys["linux/amd64"] {
		t.Fatal("a new release did not change the image key")
	}

	// The machine on v1.0.0 builds the image keyed for v1.0.0's base, on its own base.
	h.call("POST", imagePath(keyedOld, "/lease"), tokA, onOld, &api.ImageLease{})
	release(keyedOld)
	// The image keyed for v1.1.0's base: base_mismatch, saying so, for a machine on v1.0.0.
	e, _ := h.fail("POST", imagePath(keyedNew, "/lease"), tokB, onOld, api.CodeBaseMismatch)
	if !strings.Contains(e.Message, "runs v1.0.0") || !strings.Contains(e.Message, "the server's is v1.1.0") {
		t.Fatalf("base_mismatch: %+v", e)
	}
	h.call("POST", imagePath(keyedNew, "/lease"), tokB, onNew, &api.ImageLease{})
	// A machine already on v1.1.0 still builds a job keyed for v1.0.0 (queued before the fetch),
	// on the base the server serves now, as before: such a job never waits for an old machine.
	h.call("POST", imagePath(keyedOld, "/lease"), tokA, onNew, &api.ImageLease{})
	release(keyedOld)
	// A local base that is not its release's tar: refused, not built.
	bad := onOld
	bad.BaseID = "sha256:" + strings.Repeat("0", 64)
	h.fail("POST", imagePath(keyedOld, "/lease"), tokA, bad, api.CodeBaseMismatch)
	// v1.0.0 no longer kept (pruned): its machines build nothing, and hand the job on.
	os.RemoveAll(filepath.Join(dir, "v1.0.0"))
	h.fail("POST", imagePath(keyedOld, "/lease"), tokA, onOld, api.CodeBaseMismatch)
	// A development build (not a release) still waits for a builder, as before.
	dev := api.ImageLeaseRequest{BaseRef: "pitlane-base:v1.1.0+abc", Version: "v1.1.0+abc", BaseID: v0.id}
	h.fail("POST", imagePath(keyedOld, "/lease"), tokA, dev, api.CodeBuildRefused)

	// The machine answered base_mismatch hands the job back (an agent from before YieldRelease
	// reports an error, which v0.9.5 does not flag infrastructure: a 409 is the job's fault to it). An upgrade of it is coming (the server holds v1.1.0,
	// agent_upgrades is on): requeued, not excluded, no infra retry, no strike.
	h.call("POST", "/v1/jobs/"+keyedNew.JobID+"/attempt/report?lease="+keyedNew.LeaseID, tokB,
		api.Report{State: api.StateError, Reason: "image x: base_mismatch"}, nil)
	var j api.Job
	h.call("GET", "/v1/jobs/"+keyedNew.JobID, h.admin, nil, &j)
	if j.State != api.StateQueued || len(j.InfraExcluded) != 0 || j.InfraRetries != 0 {
		t.Fatalf("job after base_mismatch: %s %v %d", j.State, j.InfraExcluded, j.InfraRetries)
	}
	var ms []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	for _, m := range ms {
		if m.InfraErrors != 0 {
			t.Fatalf("machine struck: %+v", m)
		}
	}
	// No upgrade coming (agent_upgrades off): the attempt ends as an infrastructure error, so
	// another machine runs the job; still no strike.
	h.call("PUT", "/v1/settings", h.admin, api.Settings{AgentUpgrades: "off"}, &api.Settings{})
	h.fail("POST", imagePath(keyedOld, "/lease"), tokA, onOld, api.CodeBaseMismatch)
	h.call("POST", "/v1/jobs/"+keyedOld.JobID+"/attempt/report?lease="+keyedOld.LeaseID, tokA,
		api.Report{State: api.StateYielded, Reason: api.YieldRelease}, nil)
	h.call("GET", "/v1/jobs/"+keyedOld.JobID, h.admin, nil, &j)
	if !slices.Contains(j.InfraExcluded, "a") || j.InfraRetries != 1 {
		t.Fatalf("job without an upgrade coming: %s %v %d", j.State, j.InfraExcluded, j.InfraRetries)
	}
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	for _, m := range ms {
		if m.InfraErrors != 0 {
			t.Fatalf("machine struck: %+v", m)
		}
	}
}

// The issue's case: the only machine of a platform still runs the previous release when a job
// keyed for the new release's base reaches it. It hands the job back (a new agent with
// YieldRelease, an older one with an infrastructure error after base_mismatch); the job is not
// offered to it again until it runs another release, so it neither loops nor holds its drain, and
// once the machine upgrades it builds and runs the job.
func TestRolloutSoleOldMachine(t *testing.T) {
	h := newHarness(t)
	commit := h.buildProject()
	h.srv.opts.Version = "v1.1.0"
	dir := h.srv.opts.DownloadsDir
	file := api.BaseImageFile("linux/amd64")
	tar, id := imagetartest.Tar([]string{"pitlane-base:v1.1.0"}, "", 10)
	sum := sha256.Sum256(tar)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, file), tar, 0o644)
	os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(hex.EncodeToString(sum[:])+"  "+file+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, api.VersionFile), []byte("v1.1.0\n"), 0o644)
	_, tok := h.joinMachine("mac")
	never := ""
	submit := func() string {
		var res api.SubmitResult
		h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "app", Scope: "unit", Commit: commit, DedupeKey: &never}, &res)
		return res.Job.ID
	}
	lease := func(version string, wait int64) *api.Lease {
		var l api.Lease
		resp, body := h.do("POST", "/v1/machine/lease", tok, api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: wait,
			Running: []string{}, Version: version})
		if resp.StatusCode == http.StatusNoContent {
			return nil
		}
		if err := json.Unmarshal(body, &l); err != nil || l.JobID == "" {
			t.Fatalf("lease: %d %s", resp.StatusCode, body)
		}
		return &l
	}
	old := api.ImageLeaseRequest{BaseRef: "pitlane-base:v1.0.0", Version: "v1.0.0", BaseID: "sha256:" + strings.Repeat("1", 64)}
	jobs := []string{submit(), submit(), submit()}
	for i, rep := range []api.Report{
		{State: api.StateYielded, Reason: api.YieldRelease},                  // an agent that knows base_mismatch
		{State: api.StateError, Reason: "image: base_mismatch", Infra: true}, // one from before
		{State: api.StateError, Reason: "image: base_mismatch"},              // v0.9.5: not flagged infrastructure
	} {
		l := lease("v1.0.0", 2000)
		if l == nil || l.JobID != jobs[i] {
			t.Fatalf("lease %d: %+v", i, l)
		}
		h.fail("POST", imagePath(*l, "/lease"), tok, old, api.CodeBaseMismatch)
		h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, tok, rep, nil)
	}
	// Still on v1.0.0: nothing for it, so no lease loop.
	if l := lease("v1.0.0", 300); l != nil {
		t.Fatalf("offered %s again before its upgrade", l.JobID)
	}
	for _, id := range jobs {
		var j api.Job
		h.call("GET", "/v1/jobs/"+id, h.admin, nil, &j)
		if j.State != api.StateQueued || len(j.InfraExcluded) != 0 || !strings.Contains(j.WaitReason, "waiting for mac to upgrade") {
			t.Fatalf("held job: %s %v %q", j.State, j.InfraExcluded, j.WaitReason)
		}
	}
	// Upgraded to v1.1.0: it builds and runs both.
	onNew := api.ImageLeaseRequest{BaseRef: "pitlane-base:v1.1.0", Version: "v1.1.0", BaseID: id}
	for range jobs {
		l := lease("v1.1.0", 2000)
		if l == nil {
			t.Fatal("no job after the upgrade")
		}
		h.call("POST", imagePath(*l, "/lease"), tok, onNew, &api.ImageLease{})
		h.call("DELETE", imagePath(*l, "/lease"), tok, nil, nil)
		code := 0
		h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, tok, api.Report{State: api.StatePassed, ExitCode: &code}, nil)
	}
	for _, id := range jobs {
		var j api.Job
		h.call("GET", "/v1/jobs/"+id, h.admin, nil, &j)
		if j.State != api.StatePassed || j.Attempt != 2 || j.Preemptions != 1 {
			t.Fatalf("job after the upgrade: %s attempt %d preemptions %d", j.State, j.Attempt, j.Preemptions)
		}
	}
}

// A release fetched but not yet run by the server (upgrade --no-restart) keys no image: jobs
// stay keyed for the server's own release, whose machines can build them, until it restarts.
func TestBaseImagesFollowTheServersRelease(t *testing.T) {
	h := newHarness(t)
	dir := h.srv.opts.DownloadsDir
	file := api.BaseImageFile("linux/arm64")
	for v, at := range map[string]string{"v1.0.0": filepath.Join(dir, "v1.0.0"), "v1.1.0": dir} {
		os.MkdirAll(at, 0o755)
		os.WriteFile(filepath.Join(at, "SHA256SUMS"), []byte(strings.Repeat(v[3:4], 64)+"  "+file+"\n"), 0o644)
	}
	os.WriteFile(filepath.Join(dir, api.VersionFile), []byte("v1.1.0\n"), 0o644)
	for server, want := range map[string]string{"v1.0.0": "0", "v1.1.0": "1", "v1.2.0": "1"} {
		h.srv.opts.Version = server
		if got := h.srv.baseImages()["linux/arm64"]; got != "sha256:"+strings.Repeat(want, 64) {
			t.Errorf("server %s: %s", server, got)
		}
	}
}

// A release hold lasts only while the machine's upgrade is still coming: agent_upgrades turned
// off, the machine's upgrade failing, the server not running the fetched release, or the hold's
// age past store.ReleaseHoldMax each end it. The job then goes to the machine again, and ends as
// an infrastructure error there if its release still may not build the image (so a job never
// waits forever, also when the held machine was the "other machine" of an infrastructure error).
func TestReleaseHoldEnds(t *testing.T) {
	setup := func(t *testing.T, now func() time.Time) (h *harness, held func() string, lease func(machine, version string) *api.Lease, toks map[string]string) {
		h = newHarnessAt(t, now)
		commit := h.buildProject()
		h.srv.opts.Version = "v1.1.0"
		dir := h.srv.opts.DownloadsDir
		file := api.BaseImageFile("linux/amd64")
		tar, _ := imagetartest.Tar([]string{"pitlane-base:v1.1.0"}, "", 10)
		sum := sha256.Sum256(tar)
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, file), tar, 0o644)
		os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(hex.EncodeToString(sum[:])+"  "+file+"\n"), 0o644)
		os.WriteFile(filepath.Join(dir, api.VersionFile), []byte("v1.1.0\n"), 0o644)
		toks = map[string]string{}
		_, toks["mac"] = h.joinMachine("mac")
		lease = func(machine, version string) *api.Lease {
			var l api.Lease
			resp, body := h.do("POST", "/v1/machine/lease", toks[machine], api.LeaseRequest{Budget: api.BudgetUpdate{CPUs: 4, Memory: "8GiB"}, WaitMs: 300,
				Running: []string{}, Version: version})
			if resp.StatusCode == http.StatusNoContent {
				return nil
			}
			if err := json.Unmarshal(body, &l); err != nil || l.JobID == "" {
				t.Fatalf("lease: %d %s", resp.StatusCode, body)
			}
			return &l
		}
		never := ""
		var res api.SubmitResult
		h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: "app", Scope: "unit", Commit: commit, DedupeKey: &never}, &res)
		l := lease("mac", "v1.0.0")
		if l == nil {
			t.Fatal("no lease")
		}
		h.fail("POST", imagePath(*l, "/lease"), toks["mac"], rolloutOld, api.CodeBaseMismatch)
		h.call("POST", "/v1/jobs/"+l.JobID+"/attempt/report?lease="+l.LeaseID, toks["mac"], api.Report{State: api.StateYielded, Reason: api.YieldRelease}, nil)
		if l := lease("mac", "v1.0.0"); l != nil {
			t.Fatalf("held job offered: %+v", l)
		}
		return h, func() string { return res.Job.ID }, lease, toks
	}
	// offeredAndFails: the hold is over; the machine gets the job, still mismatches, and the
	// attempt ends as an infrastructure error (no other machine: the job ends in error).
	offeredAndFails := func(t *testing.T, h *harness, id string, lease func(string, string) *api.Lease, tok string) {
		t.Helper()
		l := lease("mac", "v1.0.0")
		if l == nil || l.JobID != id {
			t.Fatalf("not offered once the hold is over: %+v", l)
		}
		h.fail("POST", imagePath(*l, "/lease"), tok, rolloutOld, api.CodeBaseMismatch)
		h.call("POST", "/v1/jobs/"+id+"/attempt/report?lease="+l.LeaseID, tok, api.Report{State: api.StateYielded, Reason: api.YieldRelease}, nil)
		var j api.Job
		h.call("GET", "/v1/jobs/"+id, h.admin, nil, &j)
		if j.State != api.StateError || !strings.Contains(j.Reason, "no upgrade of it is coming") {
			t.Fatalf("after the hold: %s %q", j.State, j.Reason)
		}
	}
	t.Run("agent_upgrades off", func(t *testing.T) {
		h, id, lease, toks := setup(t, nil)
		h.call("PUT", "/v1/settings", h.admin, api.Settings{AgentUpgrades: "off"}, &api.Settings{})
		offeredAndFails(t, h, id(), lease, toks["mac"])
	})
	t.Run("upgrade failed", func(t *testing.T) {
		h, id, lease, toks := setup(t, nil)
		var reply api.StatsReply
		h.call("POST", "/v1/machine/stats", toks["mac"], api.HostStats{AgentVersion: "v1.0.0",
			Upgrade: &api.UpgradeStatus{Version: "v1.1.0", State: api.UpgradeFailed, Error: "cannot write the binary"}}, &reply)
		offeredAndFails(t, h, id(), lease, toks["mac"])
	})
	t.Run("server not on the fetched release", func(t *testing.T) {
		h, id, lease, toks := setup(t, nil)
		h.srv.opts.Version = "v1.0.5" // v1.1.0 fetched with --no-restart: no machine upgrades to it yet
		offeredAndFails(t, h, id(), lease, toks["mac"])
	})
	t.Run("expired", func(t *testing.T) {
		var skew atomic.Int64
		h, id, lease, toks := setup(t, func() time.Time { return time.Now().Add(time.Duration(skew.Load())) })
		skew.Store(int64(store.ReleaseHoldMax - time.Minute))
		if l := lease("mac", "v1.0.0"); l != nil {
			t.Fatalf("offered before the hold expired: %+v", l)
		}
		skew.Store(int64(store.ReleaseHoldMax + time.Minute))
		l := lease("mac", "v1.0.0")
		if l == nil || l.JobID != id() {
			t.Fatalf("not offered after the hold expired: %+v", l)
		}
		h.fail("POST", imagePath(*l, "/lease"), toks["mac"], rolloutOld, api.CodeBaseMismatch)
		h.call("POST", "/v1/jobs/"+id()+"/attempt/report?lease="+l.LeaseID, toks["mac"], api.Report{State: api.StateYielded, Reason: api.YieldRelease}, nil)
		var j api.Job
		h.call("GET", "/v1/jobs/"+id(), h.admin, nil, &j)
		if j.State != api.StateError || !strings.Contains(j.Reason, "did not upgrade within") {
			t.Fatalf("after the expired hold: %s %q", j.State, j.Reason)
		}
	})
	t.Run("held machine as the other machine", func(t *testing.T) {
		// Another machine fails the job with an infrastructure error while mac is held with its
		// upgrade coming: the job waits for mac (it can run it once upgraded) rather than failing;
		// once mac's upgrade is no longer coming, mac gets it and the job ends.
		h, id, lease, toks := setup(t, nil)
		_, toks["b"] = h.joinMachine("b")
		l := lease("b", "v1.1.0")
		if l == nil || l.JobID != id() {
			t.Fatalf("b: %+v", l)
		}
		h.call("POST", "/v1/jobs/"+id()+"/attempt/report?lease="+l.LeaseID, toks["b"], api.Report{State: api.StateError, Reason: "docker down", Infra: true}, nil)
		var j api.Job
		h.call("GET", "/v1/jobs/"+id(), h.admin, nil, &j)
		if j.State != api.StateQueued || !strings.Contains(j.WaitReason, "waiting for mac to upgrade") {
			t.Fatalf("after b failed it: %s %q", j.State, j.WaitReason)
		}
		h.call("PUT", "/v1/settings", h.admin, api.Settings{AgentUpgrades: "off"}, &api.Settings{})
		offeredAndFails(t, h, id(), lease, toks["mac"])
	})
}

// rolloutOld is a lease request of a machine on v1.0.0, whose base the server does not keep.
var rolloutOld = api.ImageLeaseRequest{BaseRef: "pitlane-base:v1.0.0", Version: "v1.0.0", BaseID: "sha256:" + strings.Repeat("1", 64)}
