package server

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// The embedded UI: deep links get index.html, hashed assets are immutable, everything else is
// revalidated, missing files are 404s, /v1 keeps its JSON errors, and every response has the CSP.
func TestWebUIServing(t *testing.T) {
	h := newHarness(t)
	get := func(method, path string) (*http.Response, string) {
		t.Helper()
		resp, data := h.do(method, path, "", nil)
		return resp, string(data)
	}
	resp, index := get("GET", "/")
	if resp.StatusCode != 200 || !strings.Contains(index, `<div id="root">`) || resp.Header.Get("Cache-Control") != "no-cache" ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("index: %d %v", resp.StatusCode, resp.Header)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	for _, d := range []string{"script-src 'self'", "style-src 'self' 'unsafe-inline'", "img-src 'self' data:", "connect-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, d) {
			t.Fatalf("CSP lacks %q: %s", d, csp)
		}
	}
	if !strings.Contains(csp, "script-src 'self';") || strings.Contains(csp, "unsafe-eval") || strings.Count(csp, "'unsafe-inline'") != 1 {
		t.Fatalf("scripts must be 'self' only (inline styles are the one exception): %s", csp)
	}
	for _, p := range []string{"/jobs/j0123456789abcdef", "/machines", "/login?next=/", "/projects/demo/history", "/projects/my.app"} {
		resp, body := get("GET", p)
		if resp.StatusCode != 200 || body != index || resp.Header.Get("Cache-Control") != "no-cache" {
			t.Fatalf("deep link %s: %d %v", p, resp.StatusCode, resp.Header)
		}
	}
	asset := regexp.MustCompile(`/assets/[^"]+\.js`).FindString(index)
	if asset == "" {
		t.Fatalf("no script in index.html: %s", index)
	}
	resp, _ = get("GET", asset)
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" ||
		!strings.Contains(resp.Header.Get("Content-Type"), "javascript") {
		t.Fatalf("asset %s: %d %v", asset, resp.StatusCode, resp.Header)
	}
	resp, _ = get("GET", "/theme.js")
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("theme.js: %d %v", resp.StatusCode, resp.Header)
	}
	for _, p := range []string{"/assets/nope-123.js", "/assets/old-chunk.css"} {
		if resp, _ := get("GET", p); resp.StatusCode != 404 {
			t.Fatalf("missing %s: %d", p, resp.StatusCode)
		}
	}
	resp, body := get("GET", "/v1/nope")
	if resp.StatusCode != 404 || !strings.Contains(body, `"code":"not_found"`) || resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("unknown /v1 path: %d %s", resp.StatusCode, body)
	}
	if resp, _ := get("POST", "/machines"); resp.StatusCode != 405 {
		t.Fatalf("POST to a UI path: %d", resp.StatusCode)
	}
	if resp, body := get("HEAD", "/jobs/x"); resp.StatusCode != 200 || body != "" {
		t.Fatalf("HEAD: %d %q", resp.StatusCode, body)
	}
}
