package cdp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/screens"
)

// browser starts the local headless Chrome, or skips the test when there is none.
func browser(t *testing.T) *Browser {
	t.Helper()
	path, err := FindChrome("")
	if err != nil {
		skipScreens(t, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b, err := Launch(ctx, path, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

const page = `<!doctype html><html><head><style>
body{margin:0;background:#fff;color:#000;font:16px sans-serif}
@media (prefers-color-scheme: dark){body{background:#000;color:#fff}}
.box{width:100px;height:100px;background:%s;transition:width 5s;}
</style></head><body><div class="box"></div><p id="state">%s</p>
<button id="open" onclick="document.getElementById('dlg').hidden=false">open</button>
<div id="dlg" hidden style="position:fixed;inset:0;background:rgb(255,0,0)"></div>
<script>setTimeout(() => { const d = document.createElement('div'); d.id = 'late'; document.body.appendChild(d); }, 200)</script>
</body></html>`

func server(t *testing.T) (*httptest.Server, *[]http.Header) {
	var mu sync.Mutex
	var seen []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		if r.URL.Path == "/seed" {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "ok", Path: "/"})
			w.Write([]byte("seeded"))
			return
		}
		color := "rgb(0,0,255)"
		if c, err := r.Cookie("sid"); err == nil && c.Value == "ok" {
			color = "rgb(0,255,0)"
		}
		fmt.Fprintf(w, page, color, r.Header.Get("X-State"))
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func pixel(t *testing.T, b []byte, x, y int) (uint32, uint32, uint32) {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	r, g, bl, _ := img.At(x, y).RGBA()
	return r >> 8, g >> 8, bl >> 8
}

func TestCaptureThemesHeadersSeedAndFlow(t *testing.T) {
	b := browser(t)
	srv, seen := server(t)
	ctx := context.Background()
	pool, err := b.NewPool(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tab, _ := pool.Get(ctx)

	light, _, err := tab.Capture(ctx, Shot{URL: srv.URL + "/a", Width: 400, Height: 300, Headers: map[string]string{"X-State": "empty"}})
	if err != nil {
		t.Fatal(err)
	}
	if img, _ := png.DecodeConfig(bytes.NewReader(light)); img.Width != 400 || img.Height != 300 {
		t.Fatalf("size %dx%d, want 400x300", img.Width, img.Height)
	}
	if r, g, bl := pixel(t, light, 300, 250); r != 255 || g != 255 || bl != 255 {
		t.Fatalf("light background %d,%d,%d, want white", r, g, bl)
	}
	if r, g, bl := pixel(t, light, 50, 50); r != 0 || g != 0 || bl != 255 {
		t.Fatalf("box %d,%d,%d, want blue before the seed", r, g, bl)
	}
	dark, _, err := tab.Capture(ctx, Shot{URL: srv.URL + "/a", Width: 400, Height: 300, Dark: true, AuthSeed: srv.URL + "/seed"})
	if err != nil {
		t.Fatal(err)
	}
	if r, g, bl := pixel(t, dark, 300, 250); r != 0 || g != 0 || bl != 0 {
		t.Fatalf("dark background %d,%d,%d, want black", r, g, bl)
	}
	if r, g, bl := pixel(t, dark, 50, 50); r != 0 || g != 255 || bl != 0 {
		t.Fatalf("box %d,%d,%d, want green after the seed set the cookie", r, g, bl)
	}
	// A new tab is a new browser context: the seed's cookie is gone.
	pool.Put(tab)
	tab, _ = pool.Get(ctx)
	defer pool.Put(tab)
	fresh, _, err := tab.Capture(ctx, Shot{URL: srv.URL + "/a", Width: 400, Height: 300})
	if err != nil {
		t.Fatal(err)
	}
	if r, g, bl := pixel(t, fresh, 50, 50); r != 0 || g != 0 || bl != 255 {
		t.Fatalf("box %d,%d,%d in a new tab, want blue: the cookie leaked across contexts", r, g, bl)
	}
	var sawState bool
	for _, h := range *seen {
		if h.Get("X-State") == "empty" {
			sawState = true
		}
	}
	if !sawState {
		t.Fatal("the page request did not carry the extra header")
	}
	flow, _, err := tab.Capture(ctx, Shot{URL: srv.URL + "/a", Width: 400, Height: 300, WaitFor: "#late",
		Flow: `document.getElementById('open').click(); await new Promise(r => setTimeout(r, 50));`})
	if err != nil {
		t.Fatal(err)
	}
	if r, g, bl := pixel(t, flow, 300, 250); r != 255 || g != 0 || bl != 0 {
		t.Fatalf("after the flow %d,%d,%d, want the red dialog", r, g, bl)
	}
	if _, _, err := tab.Capture(ctx, Shot{URL: srv.URL + "/a", Width: 400, Height: 300, Flow: `throw new Error("boom")`}); err == nil || !bytes.Contains([]byte(err.Error()), []byte("boom")) {
		t.Fatalf("flow error = %v, want boom", err)
	}
}

func TestParallelCaptures(t *testing.T) {
	b := browser(t)
	srv, _ := server(t)
	ctx := context.Background()
	pool, err := b.NewPool(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	start := time.Now()
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tab, err := pool.Get(ctx)
			if err != nil {
				errs <- err
				return
			}
			defer pool.Put(tab)
			_, _, err = tab.Capture(ctx, Shot{URL: fmt.Sprintf("%s/p%d", srv.URL, i), Width: 390, Height: 844, Mobile: true, Dark: i%2 == 1})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("8 captures on 4 tabs: %s", time.Since(start))
}

// The pages of the readiness tests: a skeleton (Tailwind's motion-safe:animate-pulse, as
// Moniary's) that the page's script replaces with the real content after a delay, long after
// the network went idle. /never keeps the skeleton; /once keeps it on its first visit only.
const skeletonPage = `<!doctype html><html><body style="margin:0;background:#fff">
<div id="root"><div class="motion-safe:animate-pulse" style="width:200px;height:100px;background:rgb(200,200,200)"></div>
<div aria-busy="true" style="display:contents"><span>loading rows</span></div>
<div class="animate-pulse" hidden style="width:200px;height:100px"></div></div>
<script>
const after = %d;
if (after >= 0) setTimeout(async () => {
  const r = await fetch('/data'); const color = await r.text();
  document.getElementById('root').innerHTML = '<div id="sidebar" style="width:200px;height:100px;background:' + color + '"></div>';
}, after);
</script></body></html>`

func skeletonServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	var visits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data":
			time.Sleep(200 * time.Millisecond)
			w.Write([]byte("rgb(0,255,0)"))
		case "/late":
			fmt.Fprintf(w, skeletonPage, 1500)
		case "/never":
			visits.Add(1)
			fmt.Fprintf(w, skeletonPage, -1)
		case "/once":
			after := 100
			if visits.Add(1) == 1 {
				after = -1
			}
			fmt.Fprintf(w, skeletonPage, after)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &visits
}

func TestCaptureWaitsForSkeletonToGo(t *testing.T) {
	b := browser(t)
	srv, visits := skeletonServer(t)
	ctx := context.Background()
	pool, err := b.NewPool(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ready := Ready{Loading: screens.DefaultLoadingSelector, Timeout: 5 * time.Second}

	tab, _ := pool.Get(ctx)
	png, _, err := tab.Capture(ctx, Shot{URL: srv.URL + "/late", Width: 400, Height: 300, Ready: ready})
	pool.Put(tab)
	if err != nil {
		t.Fatal(err)
	}
	if r, g, bl := pixel(t, png, 50, 50); r != 0 || g != 255 || bl != 0 {
		t.Fatalf("captured %d,%d,%d, want the green content that replaced the skeleton", r, g, bl)
	}

	// A ready selector is waited for as well.
	tab, _ = pool.Get(ctx)
	png, _, err = tab.Capture(ctx, Shot{URL: srv.URL + "/late", Width: 400, Height: 300, Ready: Ready{Selector: []string{"#sidebar"}, Timeout: 5 * time.Second}})
	pool.Put(tab)
	if err != nil {
		t.Fatal(err)
	}
	if r, g, bl := pixel(t, png, 50, 50); r != 0 || g != 255 || bl != 0 {
		t.Fatalf("captured %d,%d,%d, want green once #sidebar is there", r, g, bl)
	}

	// Not ready on the first visit, ready on the second: the reload saves the picture.
	tab, _ = pool.Get(ctx)
	png, _, err = tab.Capture(ctx, Shot{URL: srv.URL + "/once", Width: 400, Height: 300, Ready: Ready{Loading: screens.DefaultLoadingSelector, Timeout: time.Second}})
	pool.Put(tab)
	if err != nil {
		t.Fatal(err)
	}
	if r, g, bl := pixel(t, png, 50, 50); r != 0 || g != 255 || bl != 0 || visits.Load() != 2 {
		t.Fatalf("captured %d,%d,%d after %d visits, want green after 2", r, g, bl, visits.Load())
	}
}

func TestCaptureFailsWhenNeverReady(t *testing.T) {
	b := browser(t)
	srv, visits := skeletonServer(t)
	ctx := context.Background()
	pool, err := b.NewPool(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tab, _ := pool.Get(ctx)
	defer pool.Put(tab)
	start := time.Now()
	png, _, err := tab.Capture(ctx, Shot{URL: srv.URL + "/never", Width: 400, Height: 300,
		Ready: Ready{Loading: screens.DefaultLoadingSelector, Timeout: time.Second}})
	var nr *NotReadyError
	if !errors.As(err, &nr) || png != nil {
		t.Fatalf("got %d bytes, err %v; want a NotReadyError and no picture", len(png), err)
	}
	for _, want := range []string{"still loading", `[class*="animate-pulse"]`, `[aria-busy="true"]`, "opening it again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "3 visible") {
		t.Errorf("error %q counts the hidden skeleton", err)
	}
	if visits.Load() != 2 {
		t.Fatalf("opened the page %d times, want twice (once more after the timeout)", visits.Load())
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %s", d)
	}
	// A ready selector that never matches fails the same way, naming it.
	_, _, err = tab.Capture(ctx, Shot{URL: srv.URL + "/late", Width: 400, Height: 300, Ready: Ready{Selector: []string{"nav.loaded"}, Timeout: 500 * time.Millisecond}})
	if !errors.As(err, &nr) || !strings.Contains(err.Error(), `"nav.loaded"`) {
		t.Fatalf("err %v, want not ready naming nav.loaded", err)
	}
}

// The picture is of the page as it is at the screenshot: content the DOM got just before it
// (after every check passed, with no frame drawn since) is in it, not an earlier frame.
func TestCaptureShowsTheCurrentFrame(t *testing.T) {
	b := browser(t)
	srv, _ := skeletonServer(t)
	ctx := context.Background()
	pool, err := b.NewPool(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ready := Ready{Loading: screens.DefaultLoadingSelector, Timeout: 5 * time.Second}
	for i := range 5 {
		tab, _ := pool.Get(ctx)
		tab.beforeShot = func(tab *Tab) {
			// Synchronously, in one task: no frame is produced between this and the screenshot
			// but the one the screenshot asks for.
			tab.eval(ctx, `document.getElementById('sidebar').style.background = 'rgb(255,0,255)'; true`)
		}
		png, _, err := tab.Capture(ctx, Shot{URL: srv.URL + "/late", Width: 400, Height: 300, Ready: ready})
		pool.Put(tab)
		if err != nil {
			t.Fatal(err)
		}
		if r, g, bl := pixel(t, png, 50, 50); r != 255 || g != 0 || bl != 255 {
			t.Fatalf("try %d: captured %d,%d,%d, want the magenta the DOM had at the screenshot (a stale frame)", i, r, g, bl)
		}
	}
}

// A page whose loading markers come back between the ready check and the screenshot (a
// refetch) is waited for and taken again; one that keeps coming back fails as not ready.
func TestCaptureRetakesWhenThePageLoadsAgain(t *testing.T) {
	b := browser(t)
	srv, _ := skeletonServer(t)
	ctx := context.Background()
	pool, err := b.NewPool(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ready := Ready{Loading: screens.DefaultLoadingSelector, Timeout: 3 * time.Second}
	refetch := func(tab *Tab) {
		// The rows go back to a skeleton for 600 ms, then show in another color.
		tab.eval(ctx, `(() => { const s = document.getElementById('sidebar'); s.className = 'animate-pulse'; s.style.background = 'rgb(200,200,200)';
		  setTimeout(() => { s.className = ''; s.style.background = 'rgb(0,0,255)'; }, 600); return true; })()`)
	}
	tab, _ := pool.Get(ctx)
	once := false
	tab.beforeShot = func(tab *Tab) {
		if !once {
			once = true
			refetch(tab)
		}
	}
	png, tm, err := tab.Capture(ctx, Shot{URL: srv.URL + "/late", Width: 400, Height: 300, Ready: ready})
	pool.Put(tab)
	if err != nil {
		t.Fatal(err)
	}
	if r, g, bl := pixel(t, png, 50, 50); r != 0 || g != 0 || bl != 255 || tm.Retaken != 1 {
		t.Fatalf("captured %d,%d,%d after %d retakes, want blue after 1", r, g, bl, tm.Retaken)
	}

	tab, _ = pool.Get(ctx)
	defer pool.Put(tab)
	tab.beforeShot = refetch // every time
	_, _, err = tab.Capture(ctx, Shot{URL: srv.URL + "/late", Width: 400, Height: 300, Ready: ready})
	var nr *NotReadyError
	if !errors.As(err, &nr) || !strings.Contains(err.Error(), "at the screenshot: still loading") {
		t.Fatalf("err %v, want not ready at the screenshot", err)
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

// storyPage mimics Storybook's preview iframe: the render's phase moves through Storybook's
// phases to %[1]q after 400 ms, with body class %[2]q. The story itself is a green box next to a
// skeleton (a "loading" story), and the page has no app sidebar.
const storyPage = `<!doctype html><html><body style="margin:0">
<div id="storybook-root"><div style="width:200px;height:200px;background:rgb(0,255,0)"></div>
<div class="animate-pulse" aria-busy="true" style="width:100px;height:20px;background:#ccc"></div></div>
<div id="error-message" style="display:none"></div>
<script>
const render = { phase: 'preparing' };
if (%[3]t) window.__STORYBOOK_PREVIEW__ = { currentRender: render };
setTimeout(() => { render.phase = 'rendering'; }, 100);
setTimeout(() => {
  render.phase = %[1]q;
  if (%[1]q === 'errored') document.getElementById('error-message').textContent = '  Cannot read  properties of undefined ';
  document.body.classList.add(%[2]q);
}, 400);
</script></body></html>`

func TestStoryReadyByStorybookState(t *testing.T) {
	b := browser(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("id") {
		case "ok":
			fmt.Fprintf(w, storyPage, "completed", "sb-show-main", true)
		case "old": // a Storybook without currentRender.phase: the body class says it
			fmt.Fprintf(w, storyPage, "completed", "sb-show-main", false)
		case "broken":
			fmt.Fprintf(w, storyPage, "errored", "sb-show-errordisplay", true)
		case "missing":
			fmt.Fprintf(w, storyPage, "preparing", "sb-show-nopreview", false)
		case "stuck":
			fmt.Fprintf(w, storyPage, "playing", "sb-show-main", true)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	pool, err := b.NewPool(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	shot := func(id string, timeout time.Duration) ([]byte, time.Duration, error) {
		tab, err := pool.Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Put(tab)
		start := time.Now()
		png, _, err := tab.Capture(ctx, Shot{URL: srv.URL + "/iframe.html?id=" + id, Width: 400, Height: 300,
			Ready: Ready{Storybook: true, Timeout: timeout}})
		return png, time.Since(start), err
	}
	for _, id := range []string{"ok", "old"} {
		png, _, err := shot(id, 5*time.Second)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if r, g, bl := pixel(t, png, 50, 50); r != 0 || g != 255 || bl != 0 {
			t.Fatalf("%s: captured %d,%d,%d, want the rendered story", id, r, g, bl)
		}
	}
	// A story that failed to render fails at once, with Storybook's message; it is not waited
	// for until the timeout, nor opened again.
	var se *StoryError
	png, took, err := shot("broken", 10*time.Second)
	if !errors.As(err, &se) || png != nil || err.Error() != "the story failed to render: Cannot read properties of undefined" {
		t.Fatalf("got %d bytes, err %v; want a StoryError with the story's message", len(png), err)
	}
	if took > 5*time.Second {
		t.Fatalf("a broken story took %s to fail", took)
	}
	if _, _, err := shot("missing", 10*time.Second); !errors.As(err, &se) || !strings.Contains(err.Error(), "no story") {
		t.Fatalf("err %v, want a StoryError for an unknown story", err)
	}
	// A story whose render never completes is not ready, and says where it stopped.
	var nr *NotReadyError
	if _, _, err := shot("stuck", 500*time.Millisecond); !errors.As(err, &nr) || !strings.Contains(err.Error(), "still rendering the story (playing)") {
		t.Fatalf("err %v, want not ready while the story plays", err)
	}
}
