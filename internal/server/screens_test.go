package server

import (
	"bytes"
	"image/color"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
	"github.com/sunamity/pitlane/internal/screens"
)

var screensSpec = &api.ScreensSpec{WebDir: "web", DevCmd: "vite --port {port}", DBTemplate: "seed", DBPaths: []string{"db/**"}}

// screensProject applies project demo with a screens block and uploads two commits: base and a
// later one (the baseline).
func (h *harness) screensProject() (base, later string) {
	h.t.Helper()
	spec := api.ProjectSpec{Image: "registry.example.com/demo:1", Screens: screensSpec,
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}},
		VCS:    &api.VCSSpec{Provider: api.VCSGitHub, Repo: "example-org/app", Expose: "operate", ApprovalLabel: "needs-owner-ui"}}
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: spec}, &api.ApplyResult{})
	src := gittest.New(h.t)
	base = src.Commit()
	later = src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", h.admin, src.Bundle("HEAD"), &api.UploadResult{})
	return base, later
}

// fakeScreens is a screens machine speaking the machine protocol: it paints each target one
// color (paint), or fails it (fail).
type fakeScreens struct {
	h     *harness
	token string
	warm  []api.ScreensWarm
	pg    bool
	paint func(api.WorkTarget) color.Color
	fail  map[int]string
	hold  bool     // take runs but never report them
	free  int      // runs it takes per poll (default 1)
	held  []string // the runs it says it has (heartbeats)

	mu    sync.Mutex
	works []api.ScreensWork
	stop  chan struct{}
	done  chan struct{}
}

func (h *harness) screensMachine(name string, warm bool) *fakeScreens {
	_, tok := h.joinMachine(name)
	f := &fakeScreens{h: h, token: tok, stop: make(chan struct{}), done: make(chan struct{}), free: 1,
		paint: func(api.WorkTarget) color.Color { return color.White }}
	if warm {
		f.warm = []api.ScreensWarm{{Project: "demo", Ready: 2}}
	}
	return f
}

// poll makes one lease poll and handles what it gets.
func (f *fakeScreens) poll(waitMs int64) *api.ScreensWork {
	f.h.t.Helper()
	resp, data := f.h.do("POST", "/v1/machine/screens/lease", f.token, api.ScreensLeaseRequest{Slots: 2, WaitMs: waitMs, Warm: f.warm, Postgres: f.pg, Free: f.free, Running: f.held})
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode != 200 {
		f.h.t.Errorf("screens lease: %d %s", resp.StatusCode, data)
		return nil
	}
	var w api.ScreensWork
	if err := jsonUnmarshal(data, &w); err != nil {
		f.h.t.Error(err)
		return nil
	}
	f.mu.Lock()
	f.works = append(f.works, w)
	f.mu.Unlock()
	if f.hold {
		return &w
	}
	if !w.WarmOnly {
		// The base commit comes as a bundle.
		resp, data := f.h.do("GET", "/v1/machine/screens/"+w.RunID+"/bundle?commit="+w.BaseCommit, f.token, nil)
		if resp.StatusCode != 200 || !bytes.HasPrefix(data, []byte("# v2 git bundle")) {
			f.h.t.Errorf("bundle: %d %.40q", resp.StatusCode, data)
		}
		for _, t := range w.Targets {
			if msg := f.fail[t.Index]; msg != "" {
				continue
			}
			f.h.call("PUT", "/v1/machine/screens/"+w.RunID+"/screens/"+strconv.Itoa(t.Index), f.token, pngOf(f.paint(t)), nil)
		}
	}
	rep := api.ScreensReport{Timings: api.ScreenTimings{PatchSync: 600, Compile: 1800, Capture: 900}}
	if len(f.fail) > 0 {
		rep.Errors = map[string]string{}
		for i, msg := range f.fail {
			rep.Errors[strconv.Itoa(i)] = msg
		}
	}
	f.h.call("POST", "/v1/machine/screens/"+w.RunID+"/report", f.token, rep, nil)
	return &w
}

// serve polls until stopped: once before it returns, so the server knows the machine.
func (f *fakeScreens) serve() {
	f.poll(10)
	go func() {
		defer close(f.done)
		for {
			select {
			case <-f.stop:
				return
			default:
			}
			f.poll(300)
		}
	}()
	f.h.t.Cleanup(f.close)
}

func (f *fakeScreens) close() {
	select {
	case <-f.stop:
	default:
		close(f.stop)
		<-f.done
	}
}

func (f *fakeScreens) runs() []api.ScreensWork {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]api.ScreensWork(nil), f.works...)
}

func screensReq(base string, targets ...api.ScreenTarget) api.ScreensRequest {
	if len(targets) == 0 {
		targets = screens.Targets(screens.Ask{Routes: []string{"/dashboard/invoices"}, Themes: []string{"light", "dark"}, Devices: []string{"desktop"}})
	}
	return api.ScreensRequest{Project: "demo", BaseCommit: base, Targets: targets}
}

func TestScreensRefusals(t *testing.T) {
	h := newHarness(t)
	h.applyDemo()
	sub := h.token("agent", "submit")
	src := gittest.New(t)
	commit := src.Commit()
	h.fail("POST", "/v1/screens", sub, screensReq(commit), api.CodeBadRequest) // no screens block
	bad := api.ProjectSpec{Image: "x:1", Screens: &api.ScreensSpec{DevCmd: "vite"},
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "make", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}
	e, _ := h.fail("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{Spec: bad}, api.CodeInvalidSpec)
	if !strings.Contains(e.Message, "screens: dev_cmd must use {port}") {
		t.Fatalf("invalid spec: %s", e.Message)
	}
	base, _ := h.screensProject()
	h.fail("POST", "/v1/screens", sub, screensReq(strings.Repeat("a", 40)), api.CodeCommitMissing)
	h.fail("POST", "/v1/screens", h.token("reader", "read"), screensReq(base), api.CodeForbidden)
	h.fail("POST", "/v1/screens", sub, screensReq(base, api.ScreenTarget{Kind: "route", Path: "https://x/", Theme: "light", Device: "desktop"}), api.CodeBadRequest)
	h.fail("POST", "/v1/screens", sub, screensReq(base, api.ScreenTarget{Kind: "story", Path: "button", Theme: "light", Device: "desktop"}), api.CodeBadRequest) // no storybook_cmd
	garbage := screensReq(base)
	garbage.Patch = "not a patch"
	h.fail("POST", "/v1/screens", sub, garbage, api.CodeBadRequest)

	// No screens machine at all.
	e, _ = h.fail("POST", "/v1/screens", sub, screensReq(base), api.CodeNoScreenWorker)
	if e.Next == "" {
		t.Fatal("no next step")
	}
	// A machine online, but the project not warm anywhere: answered at once, and a warm-up queued.
	f := h.screensMachine("shots-1", false)
	if w := f.poll(50); w != nil {
		t.Fatalf("work before any request: %+v", w)
	}
	start := time.Now()
	h.fail("POST", "/v1/screens", sub, screensReq(base), api.CodeScreensWarming)
	if time.Since(start) > 2*time.Second {
		t.Fatal("screens_warming was not immediate")
	}
	h.fail("POST", "/v1/screens", sub, screensReq(base), api.CodeScreensWarming) // no second warm-up
	w := f.poll(2000)
	if w == nil || !w.WarmOnly || w.BaseCommit != base || w.Spec.DevCmd != screensSpec.DevCmd || w.Spec.HealthPath != "/" {
		t.Fatalf("warm-up run: %+v", w)
	}
	if w := f.poll(50); w != nil {
		t.Fatalf("a second warm-up: %+v", w)
	}
	// db mode needs a machine with Postgres.
	f.warm = []api.ScreensWarm{{Project: "demo", Ready: 1}}
	f.poll(10)
	db := screensReq(base)
	db.Mode = "db"
	e, _ = h.fail("POST", "/v1/screens", sub, db, api.CodeNoScreenWorker)
	if !strings.Contains(e.Message, "Postgres") {
		t.Fatalf("db refusal: %s", e.Message)
	}
	// Another machine cannot touch a run it does not hold.
	other := h.screensMachine("shots-2", true)
	h.fail("POST", "/v1/machine/screens/scr_nope/report", other.token, api.ScreensReport{}, api.CodeStaleLease)
}

func TestScreensCaptureCacheAndArtifacts(t *testing.T) {
	h := newHarness(t)
	base, _ := h.screensProject()
	sub := h.token("agent", "submit")
	f := h.screensMachine("shots-1", true)
	f.paint = func(t api.WorkTarget) color.Color {
		if t.Theme == "dark" {
			return color.Black
		}
		return color.White
	}
	f.serve()

	req := screensReq(base)
	req.Patch = screens.EncodePatch("diff --git a/web/a.txt b/web/a.txt\n--- a/web/a.txt\n+++ b/web/a.txt\n@@ -1 +1 @@\n-a\n+b\n")
	var res api.ScreensResult
	h.call("POST", "/v1/screens", sub, req, &res)
	if res.Worker != "shots-1" || res.ModeUsed != "fixtures" || res.Commit != base || !strings.HasPrefix(res.RunID, "scr_") || len(res.Screens) != 2 {
		t.Fatalf("result %+v", res)
	}
	if res.TimingsMs.PatchSync != 600 || res.TimingsMs.Compile != 1800 || res.ElapsedMs <= 0 {
		t.Fatalf("timings %+v, elapsed %d", res.TimingsMs, res.ElapsedMs)
	}
	works := f.runs()
	w := works[len(works)-1]
	if !strings.HasPrefix(w.Patch, "diff --git") || w.Mode != "fixtures" || len(w.Targets) != 2 || w.Targets[1].Theme != "dark" || w.Targets[0].Viewport.Width != 1440 {
		t.Fatalf("work %+v", w)
	}
	for i, s := range res.Screens {
		if s.Cached || s.Error != nil || !strings.HasPrefix(s.ArtifactID, "art_") || s.Width != 8 || s.Height != 6 || s.DiffPct != nil ||
			s.ArtifactURL != h.ts.URL+"/v1/artifacts/"+s.ArtifactID || !strings.HasPrefix(s.CacheKey, "sha256:") {
			t.Fatalf("screen %d: %+v", i, s)
		}
	}
	// The picture is served to readers.
	resp, data := h.do("GET", "/v1/artifacts/"+res.Screens[1].ArtifactID, h.token("reader", "read"), nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || !bytes.Equal(data, pngOf(color.Black)) {
		t.Fatalf("artifact: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	h.fail("GET", "/v1/artifacts/art_00000000000000000000", sub, nil, api.CodeNotFound)
	h.fail("GET", "/v1/artifacts/..%2Fx", sub, nil, api.CodeNotFound)

	// The same inputs again: the cache answers, no machine is asked.
	n := len(f.runs())
	start := time.Now()
	var again api.ScreensResult
	h.call("POST", "/v1/screens", sub, req, &again)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("a cache hit took %s", took)
	}
	if len(f.runs()) != n || again.Worker != "" {
		t.Fatal("a cache hit went to the machine")
	}
	for i, s := range again.Screens {
		if !s.Cached || s.ArtifactID != res.Screens[i].ArtifactID || s.CacheKey != res.Screens[i].CacheKey {
			t.Fatalf("cached screen %d: %+v", i, s)
		}
	}
	// no_cache, another patch or another state: the machine again.
	for _, change := range []func(*api.ScreensRequest){
		func(r *api.ScreensRequest) { r.NoCache = true },
		func(r *api.ScreensRequest) { r.Patch = "" },
		func(r *api.ScreensRequest) { r.Targets[0].State = "empty" },
	} {
		r := req
		r.Targets = append([]api.ScreenTarget(nil), req.Targets...)
		change(&r)
		var out api.ScreensResult
		h.call("POST", "/v1/screens", sub, r, &out)
		if out.Worker != "shots-1" || len(out.Screens) != 2 {
			t.Fatalf("%+v", out)
		}
	}
	// Only the missing pictures go to the machine.
	mixed := req
	mixed.Targets = append(append([]api.ScreenTarget(nil), req.Targets...), api.ScreenTarget{Kind: "route", Path: "/other", Theme: "light", Device: "mobile"})
	var out api.ScreensResult
	h.call("POST", "/v1/screens", sub, mixed, &out)
	works = f.runs()
	if last := works[len(works)-1]; len(last.Targets) != 1 || last.Targets[0].Path != "/other" || last.Targets[0].Viewport.Width != 390 {
		t.Fatalf("missing-only run: %+v", last.Targets)
	}
	if !out.Screens[0].Cached || !out.Screens[1].Cached || out.Screens[2].Cached {
		t.Fatalf("mixed: %+v", out.Screens)
	}

	// A picture the machine could not take is an error on that screen, not on the run.
	f.fail = map[int]string{0: "opening the page: net::ERR_CONNECTION_REFUSED"}
	r := req
	r.NoCache = true
	h.call("POST", "/v1/screens", sub, r, &out)
	if out.Screens[0].Error == nil || !strings.Contains(*out.Screens[0].Error, "ERR_CONNECTION_REFUSED") || out.Screens[1].Error != nil {
		t.Fatalf("errors: %+v", out.Screens)
	}
}

func TestScreensBaselineDiff(t *testing.T) {
	h := newHarness(t)
	base, later := h.screensProject()
	sub := h.token("agent", "submit")
	f := h.screensMachine("shots-1", true)
	// The change makes the light picture black; the baseline stays white.
	f.paint = func(t api.WorkTarget) color.Color {
		if !t.Baseline && t.Theme == "light" {
			return color.Black
		}
		return color.White
	}
	f.serve()
	req := screensReq(base)
	req.BaselineRef, req.BaselineCommit = "origin/main", later
	var res api.ScreensResult
	h.call("POST", "/v1/screens", sub, req, &res)
	works := f.runs()
	w := works[len(works)-1]
	if len(w.Targets) != 4 || !w.Targets[2].Baseline || w.BaselineCommit != later {
		t.Fatalf("baseline work: %+v", w)
	}
	light, dark := res.Screens[0], res.Screens[1]
	if light.DiffPct == nil || *light.DiffPct != 100 || light.DiffArtifactURL == "" || light.BaselineArtifactURL == "" {
		t.Fatalf("light: %+v", light)
	}
	if dark.DiffPct == nil || *dark.DiffPct != 0 || dark.DiffArtifactURL != "" {
		t.Fatalf("dark: %+v", dark)
	}
	// The baseline and the diff are cached: asked again, nothing goes to the machine.
	n := len(f.runs())
	var again api.ScreensResult
	h.call("POST", "/v1/screens", sub, req, &again)
	if len(f.runs()) != n || *again.Screens[0].DiffPct != 100 || again.Screens[0].DiffArtifactURL != light.DiffArtifactURL {
		t.Fatalf("again: %+v", again.Screens[0])
	}
	// A new change on the same baseline captures only the change.
	req.Patch = "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n"
	h.call("POST", "/v1/screens", sub, req, &again)
	works = f.runs()
	if last := works[len(works)-1]; len(last.Targets) != 2 || last.Targets[0].Baseline {
		t.Fatalf("baseline captured again: %+v", last.Targets)
	}
	h.fail("GET", "/v1/machine/screens/"+works[len(works)-1].RunID+"/bundle?commit="+strings.Repeat("b", 40), f.token, nil, api.CodeStaleLease)
}

func TestScreensTimeout(t *testing.T) {
	h := newHarness(t)
	base, _ := h.screensProject()
	sub := h.token("agent", "submit")
	f := h.screensMachine("shots-1", true)
	f.hold = true
	f.poll(10) // online and warm
	go f.poll(5000)
	req := screensReq(base)
	req.WaitS = 1
	e, _ := h.fail("POST", "/v1/screens", sub, req, api.CodeScreensTimeout)
	if !strings.Contains(e.Message, "shots-1 did not finish") {
		t.Fatalf("timeout: %s", e.Message)
	}
	// A report after the request gave up is refused: the run is gone.
	works := f.runs()
	h.fail("POST", "/v1/machine/screens/"+works[len(works)-1].RunID+"/report", f.token, api.ScreensReport{}, api.CodeStaleLease)
}

func TestScreensArtifactIntoApproval(t *testing.T) {
	h, _ := newApprovalHarness(t, nil)
	base, _ := h.screensProject()
	sub := h.token("agent", "submit")
	f := h.screensMachine("shots-1", true)
	f.serve()
	var res api.ScreensResult
	h.call("POST", "/v1/screens", sub, screensReq(base), &res)
	q := url.Values{"artifact": {res.Screens[0].ArtifactID}, "variant": {"light"}, "caption": {"invoices"}}
	resp, data := h.upload(sub, "branch:agent/x", q, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("attach artifact: %d %s", resp.StatusCode, data)
	}
	var a api.Attachment
	jsonUnmarshal(data, &a)
	if a.Kind != api.AttachImage || a.ContentType != "image/png" || a.Variant != "light" || a.Size != int64(len(pngOf(color.White))) {
		t.Fatalf("attachment %+v", a)
	}
	resp, got := h.do("GET", "/v1/attachments/"+a.ID, sub, nil)
	if resp.StatusCode != 200 || !bytes.Equal(got, pngOf(color.White)) {
		t.Fatalf("attachment file: %d", resp.StatusCode)
	}
	resp, data = h.upload(sub, "branch:agent/x", url.Values{"artifact": {"art_00000000000000000000"}}, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("unknown artifact: %d %s", resp.StatusCode, data)
	}
	resp, _ = h.upload(sub, "branch:agent/x", q, bytes.NewReader(pngOf(color.White)))
	if resp.StatusCode != 400 {
		t.Fatalf("artifact and a file: %d", resp.StatusCode)
	}
}

func TestScreensRetention(t *testing.T) {
	h := newHarness(t)
	base, _ := h.screensProject()
	sub := h.token("agent", "submit")
	f := h.screensMachine("shots-1", true)
	f.serve()
	var res api.ScreensResult
	h.call("POST", "/v1/screens", sub, screensReq(base), &res)
	if n := h.srv.sweepScreens(time.Now().Add(-time.Hour)); n != 0 {
		t.Fatalf("swept %d fresh files", n)
	}
	if n := h.srv.sweepScreens(time.Now().Add(time.Hour)); n != 4 { // 2 pictures, 2 cache entries
		t.Fatalf("swept %d files, want 4", n)
	}
	h.fail("GET", "/v1/artifacts/"+res.Screens[0].ArtifactID, sub, nil, api.CodeNotFound)
	// A cache entry whose picture is gone is a miss.
	var again api.ScreensResult
	h.call("POST", "/v1/screens", sub, screensReq(base), &again)
	if again.Screens[0].Cached {
		t.Fatal("a cache entry without its picture was a hit")
	}
}
