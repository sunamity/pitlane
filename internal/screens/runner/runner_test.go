package runner

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/screens"
	"github.com/sunamity/pitlane/internal/screens/cdp"
)

// The fixture app: a dev server (node) that reads its files on every request, so what a page
// shows is what the checkout holds. color.txt is the background; the page prints the state
// header and FIX (fixture_env).
const serverJS = `const http = require('http'), fs = require('fs');
http.createServer((q, s) => {
  if (q.url === '/health') { s.end('ok'); return; }
  if (q.url.startsWith('/iframe.html')) { // a story server: Storybook's preview, rendered after 300 ms
    const broken = q.url.includes('id=broken');
    s.setHeader('content-type', 'text/html');
    s.end('<!doctype html><body style="margin:0;background:rgb(0,255,0)"><div class="animate-pulse" style="height:40px;background:#ddd"></div>' +
      '<div id="error-message"></div><script>const r = { phase: "rendering" }; window.__STORYBOOK_PREVIEW__ = { currentRender: r };' +
      'setTimeout(() => { r.phase = ' + (broken ? '"errored"; document.getElementById("error-message").textContent = "boom"' : '"completed"') + '; }, 300);</script></body>');
    return;
  }
  if (q.url === '/skeleton') { s.end('<!doctype html><div class="animate-pulse" style="height:40px;background:#ddd"></div>'); return; }
  let color = 'white';
  try { color = fs.readFileSync('color.txt', 'utf8').trim(); } catch (e) {}
  s.setHeader('content-type', 'text/html');
  s.end('<!doctype html><html><body style="margin:0;background:' + color + '"><div id="s">' +
    (q.headers['x-pitlane-screen-state'] || 'none') + ' ' + (process.env.FIX || '') + ' ' + (q.headers['x-pitlane-screen-db'] || '') + '</div></body></html>');
}).listen(Number(process.env.PORT), '127.0.0.1');
`

type repo struct {
	t   *testing.T
	dir string
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		skipScreens(t, "node is not installed")
	}
	r := &repo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	r.write("web/server.js", serverJS)
	r.write("web/color.txt", "rgb(0,0,255)\n")
	r.write("web/deps.txt", "v1\n")
	r.write(".gitignore", "node_modules/\n*.local\n")
	return r
}

func (r *repo) write(name, body string) {
	r.t.Helper()
	p := filepath.Join(r.dir, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *repo) commit(msg string) string {
	r.git("add", "-A")
	r.git("commit", "-q", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

// diff is the patch from commit to the work tree, untracked files included.
func (r *repo) diff(from string) string {
	r.git("add", "-A")
	d := r.git("diff", "--cached", "--binary", "--full-index", from)
	r.git("reset", "-q")
	if d == "" {
		return ""
	}
	return d + "\n"
}

// fakeServer serves bundles from the repo and keeps what the runner sends.
type fakeServer struct {
	r       *repo
	mu      sync.Mutex
	pics    map[int][]byte
	reports []api.ScreensReport
	bundles int
	// onReport runs after a report is kept, before the runner's finish (a test breaks the slot).
	onReport func()
}

func (f *fakeServer) Bundle(ctx context.Context, runID, commit string, haves []string, w io.Writer) (bool, error) {
	f.mu.Lock()
	f.bundles++
	f.mu.Unlock()
	f.r.git("update-ref", "refs/pitlane/screens/base", commit)
	tmp := filepath.Join(f.r.t.TempDir(), "b.bundle")
	f.r.git("bundle", "create", "-q", tmp, "refs/pitlane/screens/base")
	b, err := os.ReadFile(tmp)
	if err != nil {
		return false, err
	}
	_, err = w.Write(b)
	return true, err
}

func (f *fakeServer) Put(ctx context.Context, runID string, index int, png []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pics[index] = png
	return nil
}

func (f *fakeServer) Report(ctx context.Context, runID string, rep api.ScreensReport) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports = append(f.reports, rep)
	if f.onReport != nil {
		f.onReport()
	}
	return nil
}

func (f *fakeServer) last() (api.ScreensReport, map[int][]byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pics := f.pics
	f.pics = map[int][]byte{}
	return f.reports[len(f.reports)-1], pics
}

func spec() api.ScreensSpec {
	return api.ScreensSpec{WebDir: "web", DevCmd: "PORT={port} exec node server.js", HealthPath: "/health",
		InstallCmd: "echo x >> install.count.local", InstallOn: []string{"web/deps.txt"},
		FixtureEnv: map[string]string{"FIX": "fixtures"}, DBTemplate: "tmpl", SettleMs: 50}
}

func newRunner(t *testing.T, slots int) *Runner {
	t.Helper()
	if _, err := cdp.FindChrome(""); err != nil {
		skipScreens(t, err)
	}
	r, err := New(Config{Dir: t.TempDir(), Slots: slots, Tabs: 4, Logf: t.Logf, Health: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

var runN atomic.Int64

func work(commit, patch, mode string, targets ...api.WorkTarget) api.ScreensWork {
	n := runN.Add(1)
	for i := range targets {
		targets[i].Index = i
		if targets[i].Viewport.Width == 0 {
			targets[i].Viewport = api.Viewport{Width: 320, Height: 240}
		}
		if targets[i].Kind == "" {
			targets[i].Kind = api.ScreenRoute
		}
		if targets[i].Theme == "" {
			targets[i].Theme = api.ThemeLight
		}
		if targets[i].Device == "" {
			targets[i].Device = api.DeviceDesktop
		}
	}
	return api.ScreensWork{RunID: fmt.Sprintf("scr_test%d", n), Project: "demo", Version: 1, Spec: spec(), BaseCommit: commit,
		Patch: patch, Mode: mode, Targets: targets, DeadlineMs: 60000}
}

func center(t *testing.T, b []byte) (uint32, uint32, uint32) {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	r, g, bl, _ := img.At(img.Bounds().Dx()/2, img.Bounds().Dy()-5).RGBA()
	return r >> 8, g >> 8, bl >> 8
}

func TestPatchThenResetAndCache(t *testing.T) {
	rp := newRepo(t)
	base := rp.commit("base")
	r := newRunner(t, 1)
	srv := &fakeServer{r: rp, pics: map[int][]byte{}}
	ctx := context.Background()

	r.Run(ctx, srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	rep, pics := srv.last()
	if rep.Error != "" || len(rep.Errors) > 0 {
		t.Fatalf("report: %+v", rep)
	}
	if r, g, b := center(t, pics[0]); r != 0 || g != 0 || b != 255 {
		t.Fatalf("base picture %d,%d,%d, want blue", r, g, b)
	}

	// A patch: a tracked file changed, an untracked file added, an ignored file added.
	rp.write("web/color.txt", "rgb(255,0,0)\n")
	rp.write("web/new.txt", "new\n")
	rp.write("web/extra.local", "hidden\n")
	// git add -A skips the ignored file, so put it into the patch the way a forced add would.
	rp.git("add", "-A")
	rp.git("add", "-f", "web/extra.local")
	patch := rp.git("diff", "--cached", "--binary", "--full-index", base) + "\n"
	rp.git("reset", "-q")
	rp.git("checkout", "-q", "--", ".")
	rp.git("clean", "-qfdx")

	r.Run(ctx, srv, work(base, patch, api.ScreensFixtures, api.WorkTarget{Path: "/", State: "empty"}, api.WorkTarget{Path: "/", Theme: api.ThemeDark}))
	rep, pics = srv.last()
	if rep.Error != "" || len(rep.Errors) > 0 {
		t.Fatalf("report: %+v", rep)
	}
	for i := range 2 {
		if r, g, b := center(t, pics[i]); r != 255 || g != 0 || b != 0 {
			t.Fatalf("patched picture %d: %d,%d,%d, want red", i, r, g, b)
		}
	}
	if rep.Timings.PatchSync <= 0 || rep.Timings.Capture <= 0 {
		t.Fatalf("timings %+v", rep.Timings)
	}
	// The slot is back at the base, clean: the untracked and the ignored file are gone.
	s := r.project("demo").slots[0]
	for _, f := range []string{"web/new.txt", "web/extra.local"} {
		if _, err := os.Stat(filepath.Join(s.dir, f)); err == nil {
			t.Fatalf("%s survived the reset", f)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(s.dir, "web/color.txt")); !strings.Contains(string(b), "0,0,255") {
		t.Fatalf("color.txt after reset: %s", b)
	}
	// The next run at the same base needs no bundle, and shows blue again.
	bundles := srv.bundles
	r.Run(ctx, srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	_, pics = srv.last()
	if r, g, b := center(t, pics[0]); r != 0 || g != 0 || b != 255 {
		t.Fatalf("after reset %d,%d,%d, want blue", r, g, b)
	}
	if srv.bundles != bundles {
		t.Fatal("fetched a bundle for a commit the mirror has")
	}
	if n := countLines(filepath.Join(s.dir, "web/install.count.local")); n != 1 {
		t.Fatalf("installed %d times, want once", n)
	}
	w := r.Warm()
	if len(w) != 1 || w[0].Project != "demo" || w[0].Ready != 1 || w[0].Busy != 0 {
		t.Fatalf("warm %+v", w)
	}
}

func countLines(p string) int {
	b, _ := os.ReadFile(p)
	return strings.Count(string(b), "\n")
}

func TestPatchThatDoesNotApply(t *testing.T) {
	rp := newRepo(t)
	base := rp.commit("base")
	r := newRunner(t, 1)
	srv := &fakeServer{r: rp, pics: map[int][]byte{}}
	bad := "diff --git a/web/color.txt b/web/color.txt\n--- a/web/color.txt\n+++ b/web/color.txt\n@@ -1 +1 @@\n-nothing like this\n+x\n"
	r.Run(context.Background(), srv, work(base, bad, api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	rep, pics := srv.last()
	if !strings.Contains(rep.Error, "does not apply") || len(pics) != 0 {
		t.Fatalf("report %+v, %d pictures", rep, len(pics))
	}
	// The slot still works.
	r.Run(context.Background(), srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	if rep, pics := srv.last(); rep.Error != "" || len(pics) != 1 {
		t.Fatalf("after a bad patch: %+v", rep)
	}
}

func TestDevServerCrashAndReinstall(t *testing.T) {
	rp := newRepo(t)
	base := rp.commit("base")
	r := newRunner(t, 1)
	srv := &fakeServer{r: rp, pics: map[int][]byte{}}
	ctx := context.Background()
	r.Run(ctx, srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	s := r.project("demo").slots[0]
	first := s.dev.port
	syscall.Kill(-s.dev.cmd.Process.Pid, syscall.SIGKILL)
	<-s.dev.exited
	if w := r.Warm(); len(w) != 0 {
		t.Fatalf("warm after the crash: %+v", w)
	}
	r.Run(ctx, srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	if rep, pics := srv.last(); rep.Error != "" || len(pics) != 1 {
		t.Fatalf("after the crash: %+v", rep)
	}
	if !s.dev.alive() || s.dev.port == first {
		t.Fatal("the dev server was not started again")
	}
	// A patch that changes an install_on file reinstalls and restarts; taking it off again does too.
	rp.write("web/deps.txt", "v2\n")
	patch := rp.diff(base)
	port := s.dev.port
	r.Run(ctx, srv, work(base, patch, api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	if rep, _ := srv.last(); rep.Error != "" {
		t.Fatalf("reinstall run: %+v", rep)
	}
	if n := countLines(filepath.Join(s.dir, "web/install.count.local")); n != 2 {
		t.Fatalf("installed %d times, want 2", n)
	}
	if s.dev.port == port {
		t.Fatal("the dev server kept running over a reinstall")
	}
	rp.git("checkout", "-q", "--", ".")
	r.Run(ctx, srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}))
	if n := countLines(filepath.Join(s.dir, "web/install.count.local")); n != 3 {
		t.Fatalf("installed %d times after the patch came off, want 3 (the slot's dependencies must match its lockfile)", n)
	}
}

func TestModesAndParallelSlots(t *testing.T) {
	rp := newRepo(t)
	base := rp.commit("base")
	// A psql stand-in that records its SQL: db mode's database life cycle without a Postgres.
	bin := t.TempDir()
	log := filepath.Join(bin, "sql.log")
	os.WriteFile(filepath.Join(bin, "psql"), []byte("#!/bin/sh\nfor a; do last=$a; done\necho \"$last\" >> "+log+"\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if _, err := cdp.FindChrome(""); err != nil {
		skipScreens(t, err)
	}
	r, err := New(Config{Dir: t.TempDir(), Slots: 2, Tabs: 4, Postgres: "postgres://x@127.0.0.1/postgres", Logf: t.Logf, Health: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	srv := &fakeServer{r: rp, pics: map[int][]byte{}}
	ctx := context.Background()
	w := work(base, "", api.ScreensDB, api.WorkTarget{Path: "/"})
	r.Run(ctx, srv, w)
	if rep, _ := srv.last(); rep.Error != "" || rep.Timings.DataSetup < 0 {
		t.Fatalf("db run: %+v", rep)
	}
	b, _ := os.ReadFile(log)
	db := screens.DBName(DBPrefix, w.RunID)
	want := fmt.Sprintf("CREATE DATABASE %q TEMPLATE \"tmpl\"\nDROP DATABASE IF EXISTS %q WITH (FORCE)\n", db, db)
	if string(b) != want {
		t.Fatalf("sql:\n%s\nwant:\n%s", b, want)
	}
	if !screens.ValidIdent(db) || !strings.HasPrefix(db, "job_scr_") {
		t.Fatalf("db name %q", db)
	}
	// Two runs at once use both slots.
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Run(ctx, srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}, api.WorkTarget{Path: "/", Device: api.DeviceMobile, Viewport: api.Viewport{Width: 390, Height: 844}}))
		}()
	}
	wg.Wait()
	for _, s := range r.project("demo").slots {
		if !s.dev.alive() {
			t.Fatalf("slot %d was not used", s.index)
		}
	}
}

func TestAcquirePrefersWarmSlotInMode(t *testing.T) {
	p := &project{name: "x"}
	for i := range 3 {
		p.slots = append(p.slots, &slot{project: p, index: i, lock: make(chan struct{}, 1)})
	}
	alive := &server{exited: make(chan struct{})}
	p.slots[1].dev, p.slots[1].mode, p.slots[1].commit = alive, api.ScreensDB, "c1"
	p.slots[2].dev, p.slots[2].mode, p.slots[2].commit = alive, api.ScreensFixtures, "c2"
	r := &Runner{}
	s, err := r.acquire(context.Background(), p, api.ScreensSpec{}, api.ScreensWork{Mode: api.ScreensFixtures, BaseCommit: "c1"})
	if err != nil || s.index != 2 {
		t.Fatalf("got slot %v %v, want 2 (up in the mode)", s, err)
	}
	s2, _ := r.acquire(context.Background(), p, api.ScreensSpec{}, api.ScreensWork{Mode: api.ScreensFixtures, BaseCommit: "c1"})
	if s2.index != 1 {
		t.Fatalf("got slot %d, want 1 (up)", s2.index)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	s3, _ := r.acquire(ctx, p, api.ScreensSpec{}, api.ScreensWork{Mode: api.ScreensFixtures, BaseCommit: "c1"})
	if s3.index != 0 {
		t.Fatalf("got slot %d, want 0", s3.index)
	}
	if _, err := r.acquire(ctx, p, api.ScreensSpec{}, api.ScreensWork{Mode: api.ScreensFixtures, BaseCommit: "c1"}); err == nil {
		t.Fatal("acquired a slot while every slot is busy")
	}
}

// A page that never gets past its skeleton fails its picture, naming what still loaded; the
// run's other pictures are taken.
func TestNotReadyPageFails(t *testing.T) {
	rp := newRepo(t)
	base := rp.commit("base")
	r := newRunner(t, 1)
	srv := &fakeServer{r: rp, pics: map[int][]byte{}}
	w := work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}, api.WorkTarget{Path: "/skeleton"})
	w.Spec.ReadyTimeoutMs = 500
	r.Run(context.Background(), srv, w)
	rep, pics := srv.last()
	if pics[0] == nil || pics[1] != nil {
		t.Fatalf("pictures %v, want / only", len(pics))
	}
	if msg := rep.Errors["1"]; !strings.Contains(msg, "not ready") || !strings.Contains(msg, "animate-pulse") {
		t.Fatalf("errors %v, want /skeleton not ready", rep.Errors)
	}
}

// A story is ready by Storybook's state: the project's ready_selector and loading markers are
// the app's, and hold for its routes only. A story that fails to render fails with its error.
func TestStoryReadyByStorybook(t *testing.T) {
	rp := newRepo(t)
	base := rp.commit("base")
	r := newRunner(t, 1)
	srv := &fakeServer{r: rp, pics: map[int][]byte{}}
	w := work(base, "", api.ScreensFixtures, api.WorkTarget{Kind: api.ScreenStory, Path: "ok"},
		api.WorkTarget{Kind: api.ScreenStory, Path: "broken"}, api.WorkTarget{Path: "/"})
	w.Spec.StorybookCmd = "PORT={port} exec node server.js"
	w.Spec.ReadySelector = `[data-sidebar="sidebar"]`
	w.Spec.ReadyTimeoutMs = 500
	r.Run(context.Background(), srv, w)
	rep, pics := srv.last()
	if pics[0] == nil || pics[1] != nil || pics[2] != nil {
		t.Fatalf("pictures %d (errors %v), want the ok story only", len(pics), rep.Errors)
	}
	if rd, g, bl := center(t, pics[0]); rd != 0 || g != 255 || bl != 0 {
		t.Fatalf("story captured %d,%d,%d, want green", rd, g, bl)
	}
	if msg := rep.Errors["1"]; msg != "the story failed to render: boom" {
		t.Fatalf("broken story: %q", msg)
	}
	if msg := rep.Errors["2"]; !strings.Contains(msg, "not ready") || !strings.Contains(msg, "data-sidebar") {
		t.Fatalf("route without the sidebar: %q, want not ready", msg)
	}
}

// A machine that served a project warms all its slots when it starts again, before any run.
func TestWarmKnownAtStart(t *testing.T) {
	rp := newRepo(t)
	base := rp.commit("base")
	if _, err := cdp.FindChrome(""); err != nil {
		skipScreens(t, err)
	}
	dir := t.TempDir()
	a, err := New(Config{Dir: dir, Slots: 2, Tabs: 2, Logf: t.Logf, Health: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	srv := &fakeServer{r: rp, pics: map[int][]byte{}}
	a.Run(context.Background(), srv, work(base, "", api.ScreensFixtures, api.WorkTarget{Path: "/"}, api.WorkTarget{Path: "/a"}))
	a.Close()

	b, err := New(Config{Dir: dir, Slots: 2, Tabs: 2, Logf: t.Logf, Health: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	known := b.WarmKnown()
	if len(known) != 1 || known[0].Project != "demo" || known[0].Version != 1 {
		t.Fatalf("known %+v", known)
	}
	if w := b.Warm(); len(w) != 0 {
		t.Fatalf("warm %+v while the slots come up, want none ready", w)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		w := b.Warm()
		if len(w) == 1 && w[0].Ready == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("warm %+v, want both slots ready", w)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := b.project("demo").primeRoutes(spec()); !slices.Equal(got, []string{"/", "/a"}) {
		t.Fatalf("prime routes %v, want the routes captured before", got)
	}
}

// A run waits for a busy slot that is up rather than start a dev server on a cold one, which
// it warms meanwhile.
func TestAcquireWaitsForWarmSlot(t *testing.T) {
	r, err := New(Config{Dir: t.TempDir(), Slots: 2, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	p := r.project("x")
	busy := p.slots[1]
	busy.lock <- struct{}{}
	busy.up.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if s, err := r.acquire(ctx, p, spec(), api.ScreensWork{Mode: api.ScreensFixtures, BaseCommit: "c1"}); err == nil {
		t.Fatalf("took cold slot %d while slot 1 is up", s.index)
	}
	if !p.slots[0].warming.Load() {
		t.Fatal("the cold slot was not warmed meanwhile")
	}
	// The warm-up (of a commit the mirror lacks) fails and waits to try again; stopping the
	// runner's background work ends it. With no slot up or coming up, a cold slot is taken.
	r.stop()
	r.bgWait.Wait()
	busy.up.Store(false)
	s, err := r.acquire(context.Background(), p, spec(), api.ScreensWork{Mode: api.ScreensFixtures, BaseCommit: "c1"})
	if err != nil || s.index != 0 {
		t.Fatalf("got %v %v, want the cold slot 0", s, err)
	}
	<-s.lock
	<-busy.lock
}

// TestRealPostgres runs db mode against PITLANE_TEST_POSTGRES (a DSN whose database server has
// a template database named tmpl), when set.
func TestRealPostgres(t *testing.T) {
	dsn := os.Getenv("PITLANE_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("PITLANE_TEST_POSTGRES is not set")
	}
	r := &Runner{cfg: Config{Postgres: dsn, Logf: t.Logf}}
	ctx := context.Background()
	name, err := r.createDB(ctx, spec(), "scr_realtest")
	if err != nil {
		t.Fatal(err)
	}
	out, _ := r.psql(ctx, fmt.Sprintf("SELECT 1 FROM pg_database WHERE datname = '%s'", name))
	if strings.TrimSpace(out) != "1" {
		t.Fatalf("database %s was not created", name)
	}
	r.DropLeftovers(ctx)
	out, _ = r.psql(ctx, fmt.Sprintf("SELECT 1 FROM pg_database WHERE datname = '%s'", name))
	if strings.TrimSpace(out) != "" {
		t.Fatalf("database %s survived DropLeftovers", name)
	}
}

// skipScreens skips a test that needs a browser or node, or fails it where
// PITLANE_TEST_SCREENS=required (CI): there a skip would hide that it did not run.
func skipScreens(t *testing.T, why any) {
	t.Helper()
	if os.Getenv("PITLANE_TEST_SCREENS") == "required" {
		t.Fatalf("PITLANE_TEST_SCREENS=required: %v", why)
	}
	t.Skip(why)
}
