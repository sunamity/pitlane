package server

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

// imageTar builds a docker-save style tar: manifest.json naming tags, an OCI index naming
// indexName (none when ""), a legacy repositories file and a blob of pad random bytes.
func imageTar(t *testing.T, tags []string, indexName string, pad int) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, b []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write(b)
	}
	blob := make([]byte, pad)
	rand.Read(blob)
	sum := sha256.Sum256(blob)
	tw.WriteHeader(&tar.Header{Name: "blobs/", Mode: 0o755, Typeflag: tar.TypeDir})
	add("blobs/"+hex.EncodeToString(sum[:]), blob)
	m, _ := json.Marshal([]map[string]any{{"Config": "blobs/x", "RepoTags": tags, "Layers": []string{}}})
	add("manifest.json", m)
	if indexName != "" {
		ix, _ := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []map[string]any{{"annotations": map[string]string{
			"io.containerd.image.name": indexName, "org.opencontainers.image.ref.name": indexName[strings.LastIndex(indexName, ":")+1:]}}}})
		add("index.json", ix)
	}
	if len(tags) > 0 {
		repo, ref, _ := strings.Cut(tags[0], ":")
		r, _ := json.Marshal(map[string]map[string]string{repo: {ref: "x"}})
		add("repositories", r)
	}
	tw.Close()
	return buf.Bytes()
}

// buildProject applies project "app" that builds from ci/Dockerfile and uploads a commit with
// it; it returns the commit.
func (h *harness) buildProject() string {
	h.t.Helper()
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
	h.call("POST", "/v1/machine/lease", mtok, api.LeaseRequest{Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, WaitMs: 2000, Running: []string{}}, &l)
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
	if lb.Spec.ImageBuild.Keys["linux/amd64"] != key || tag != "pitlane.local/app:"+key || la.Spec.Image != "pitlane.local/app" {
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
	h.call("POST", imagePath(la, "/lease"), tokA, nil, &lease)
	if lease.Tag != tag || lease.TTLMs != 30000 || lease.BuildTimeoutMs != 30*60*1000 || lease.MaxBytes != 8<<30 {
		t.Fatalf("image lease: %+v", lease)
	}
	h.call("POST", imagePath(la, "/lease"), tokA, nil, &lease) // the holder may ask again
	e, _ := h.fail("POST", imagePath(lb, "/lease"), tokB, nil, api.CodeImageBuilding)
	if !strings.Contains(e.Message, "building on a") {
		t.Fatalf("image_building: %+v", e)
	}
	h.call("GET", "/v1/images", h.admin, nil, &ims)
	if ims[0].State != api.ImageBuilding || ims[0].BuildingOn != "a" {
		t.Fatalf("building: %+v", ims)
	}

	// B waits; A's upload wakes it with the image.
	good := imageTar(t, []string{tag}, tag, 4096)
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
	if _, err := os.Stat(filepath.Join(h.srv.opts.DataDir, "images", "default", "app", key, "linux-amd64.tar")); err != nil {
		t.Fatalf("stored file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.srv.opts.DataDir, "images", "default", "app", key, "linux-amd64.json")); err != nil {
		t.Fatalf("stored metadata: %v", err)
	}
	h.fail("POST", imagePath(lb, "/lease"), tokB, nil, api.CodeConflict) // built: nothing to lease

	var evs []api.Event
	h.call("GET", "/v1/events/list?types=image.built,image.loaded", h.admin, nil, &evs)
	if len(evs) != 2 || evs[0].Type != api.EvImageBuilt || evs[0].Machine != "a" || evs[1].Type != api.EvImageLoaded || evs[1].Machine != "b" || evs[1].JobID != lb.JobID {
		t.Fatalf("events: %+v", evs)
	}

	// Admin deletes it: missing again, file gone.
	var removed []api.Image
	h.call("DELETE", "/v1/images/"+key+"?platform=linux-amd64", h.admin, nil, &removed)
	if len(removed) != 1 {
		t.Fatalf("delete: %+v", removed)
	}
	h.fail("GET", imagePath(lb, ""), tokB, nil, api.CodeNotFound)
	if _, err := os.Stat(filepath.Join(h.srv.opts.DataDir, "images", "default", "app", key, "linux-amd64.tar")); !os.IsNotExist(err) {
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
	h.call("POST", imagePath(la, "/lease"), tokA, nil, &api.ImageLease{})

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
	h.call("POST", imagePath(lb, "/lease"), tokB, nil, &api.ImageLease{})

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

// The job's heartbeats renew the build lease; without them it expires and another machine builds.
func TestImageLeaseRenewAndExpiry(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	h := newHarnessAt(t, func() time.Time { return clock() })
	commit := h.buildProject()
	_, tokA := h.joinMachine("a")
	_, tokB := h.joinMachine("b")
	la := h.leasedBuildJob(commit, tokA)
	lb := h.leasedBuildJob(commit, tokB)
	h.call("POST", imagePath(la, "/lease"), tokA, nil, &api.ImageLease{})
	key := la.Spec.ImageBuild.Keys["linux/amd64"]
	ctx := context.Background()

	// 20 s later A heartbeats: its lease runs another 30 s from there.
	now = now.Add(20 * time.Second)
	h.call("POST", "/v1/jobs/"+la.JobID+"/attempt/log?lease="+la.LeaseID+"&offset=0", tokA, []byte{}, &api.LogReply{})
	h.call("POST", "/v1/jobs/"+lb.JobID+"/attempt/log?lease="+lb.LeaseID+"&offset=0", tokB, []byte{}, &api.LogReply{})
	now = now.Add(20 * time.Second)
	if im, _ := h.srv.store.Image(ctx, api.DefaultOrg, key, "linux/amd64"); im.State != api.ImageBuilding || im.BuildingOn != "a" {
		t.Fatalf("renewed lease: %+v", im)
	}
	// B's heartbeat renews nothing of A's: 15 s on, A's lease has expired.
	h.call("POST", "/v1/jobs/"+lb.JobID+"/attempt/log?lease="+lb.LeaseID+"&offset=0", tokB, []byte{}, &api.LogReply{})
	now = now.Add(15 * time.Second)
	h.call("POST", "/v1/jobs/"+lb.JobID+"/attempt/log?lease="+lb.LeaseID+"&offset=0", tokB, []byte{}, &api.LogReply{})
	if im, _ := h.srv.store.Image(ctx, api.DefaultOrg, key, "linux/amd64"); im.State != api.ImageMissing {
		t.Fatalf("expired lease: %+v", im)
	}
	h.call("POST", imagePath(lb, "/lease"), tokB, nil, &api.ImageLease{})
}

func TestImageRetention(t *testing.T) {
	now := time.Now().Add(-30 * 24 * time.Hour)
	h := newHarnessAt(t, func() time.Time { return now })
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
	submit := func(p string, n int) map[string]string {
		os.WriteFile(filepath.Join(src.Dir, "ci", "Dockerfile"), []byte(fmt.Sprintf("FROM pitlane-base\nRUN echo %d\n", n)), 0o644)
		src.Git("add", ".")
		commit := src.Commit()
		h.call("POST", "/v1/projects/"+p+"/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
		var res api.SubmitResult
		h.call("POST", "/v1/jobs", h.admin, api.SubmitRequest{Project: p, Scope: "unit", Commit: commit}, &res)
		return res.Job.Spec.ImageBuild.Keys
	}
	// Five builds of app, a day apart (oldest first), and one of other, all a month old; then
	// one of app today. Each build has a key per platform.
	var builds []map[string]string
	for i := range 5 {
		builds = append(builds, submit("app", i))
		now = now.Add(24 * time.Hour)
	}
	other := submit("other", 9)
	now = time.Now()
	recent := submit("app", 10)
	ims, _ := h.srv.store.Images(ctx, org, "")
	for _, im := range ims {
		os.MkdirAll(filepath.Dir(h.srv.imageFile(org, im)), 0o750)
		os.WriteFile(h.srv.imageFile(org, im), []byte("x"), 0o640)
	}

	// image_retention 0 keeps everything.
	h.call("PUT", "/v1/settings", h.admin, api.Settings{ImageRetention: "0"}, &api.Settings{})
	h.srv.retain(ctx, now)
	if ims, _ := h.srv.store.Images(ctx, org, ""); len(ims) != 14 {
		t.Fatalf("retention 0 removed images: %d left", len(ims))
	}
	// Defaults (14d, keep 3): on each platform app keeps today's key and the two newest old
	// ones; other keeps its only key, however old.
	h.call("PUT", "/v1/settings", h.admin, api.Settings{}, &api.Settings{})
	h.srv.retain(ctx, now)
	left := map[string]bool{}
	ims, _ = h.srv.store.Images(ctx, org, "")
	for _, im := range ims {
		left[im.Key] = true
	}
	var want []string
	for _, b := range []map[string]string{recent, builds[4], builds[3], other} {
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
	if _, err := os.Stat(h.srv.imageFile(org, api.Image{Project: "app", Key: builds[0]["linux/amd64"], Platform: "linux/amd64"})); !os.IsNotExist(err) {
		t.Errorf("file of a removed image: %v", err)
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
