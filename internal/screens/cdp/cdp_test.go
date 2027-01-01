package cdp

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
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

// skipScreens skips a test that needs a browser or node, or fails it where
// PITLANE_TEST_SCREENS=required (CI): there a skip would hide that it did not run.
func skipScreens(t *testing.T, why any) {
	t.Helper()
	if os.Getenv("PITLANE_TEST_SCREENS") == "required" {
		t.Fatalf("PITLANE_TEST_SCREENS=required: %v", why)
	}
	t.Skip(why)
}
