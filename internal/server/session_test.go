package server

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/gitrelay/gittest"
)

// browser is a client that keeps the session cookie and sends what a same-origin page sends.
type browser struct {
	h      *harness
	cookie string
	name   string // the session cookie's name (default api.SessionCookie)
	csrf   string
	base   string            // default the harness's server
	always map[string]string // headers on every request (e.g. a proxy's assertion)
}

func (b *browser) do(method, path string, body any, hdr map[string]string) (*http.Response, []byte) {
	b.h.t.Helper()
	var r io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		r = bytes.NewReader(data)
	}
	base := b.base
	if base == "" {
		base = b.h.ts.URL
	}
	req, _ := http.NewRequest(method, base+path, r)
	if b.cookie != "" {
		req.AddCookie(&http.Cookie{Name: cmp.Or(b.name, api.SessionCookie), Value: b.cookie})
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	for k, v := range b.always {
		req.Header.Set(k, v)
	}
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.h.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	for _, c := range resp.Cookies() {
		if c.Name != api.SessionCookie && c.Name != api.SecureSessionCookie {
			continue
		}
		switch {
		case c.MaxAge >= 0:
			b.cookie, b.name = c.Value, c.Name
		case c.Name == cmp.Or(b.name, api.SessionCookie):
			b.cookie = ""
		}
	}
	return resp, data
}

// write sends a state-changing request with the session's CSRF token.
func (b *browser) write(method, path string, body any) (*http.Response, []byte) {
	return b.do(method, path, body, map[string]string{api.HeaderCSRF: b.csrf})
}

func (h *harness) login(token string) *browser {
	h.t.Helper()
	b := &browser{h: h}
	resp, data := b.do("POST", "/v1/session", api.LoginRequest{Token: token}, nil)
	var info api.SessionInfo
	if resp.StatusCode != 200 || json.Unmarshal(data, &info) != nil || b.cookie == "" || info.CSRF == "" {
		h.t.Fatalf("login: %d %s", resp.StatusCode, data)
	}
	b.csrf = info.CSRF
	return b
}

func wantStatus(t *testing.T, resp *http.Response, data []byte, status int, substr ...string) {
	t.Helper()
	if resp.StatusCode != status {
		t.Fatalf("%s %s: status %d, want %d: %s", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, status, data)
	}
	for _, s := range substr {
		if !strings.Contains(string(data), s) {
			t.Fatalf("%s %s: body lacks %q: %s", resp.Request.Method, resp.Request.URL.Path, s, data)
		}
	}
}

func TestSessionLoginAndCookieAuth(t *testing.T) {
	h := newHarness(t)
	anon := &browser{h: h}
	resp, data := anon.do("GET", "/v1/session", nil, nil)
	wantStatus(t, resp, data, 401, `"unauthorized"`)
	resp, data = anon.do("POST", "/v1/session", api.LoginRequest{Token: "plt_nope"}, nil)
	wantStatus(t, resp, data, 401, "unknown or was revoked")
	resp, data = anon.do("POST", "/v1/session", api.LoginRequest{}, nil)
	wantStatus(t, resp, data, 400)
	if anon.cookie != "" {
		t.Fatal("a failed login set a cookie")
	}
	_, mtok := h.joinMachine("m1")
	resp, data = anon.do("POST", "/v1/session", api.LoginRequest{Token: mtok}, nil)
	wantStatus(t, resp, data, 403, "cannot open the web UI")
	// Logging in from another site is refused.
	resp, data = anon.do("POST", "/v1/session", api.LoginRequest{Token: h.admin}, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"})
	wantStatus(t, resp, data, 403, "cross-origin")

	b := &browser{h: h}
	resp, data = b.do("POST", "/v1/session", api.LoginRequest{Token: h.admin}, nil)
	wantStatus(t, resp, data, 200, `"user":"admin"`, `"csrf":"`)
	set := resp.Header.Get("Set-Cookie")
	for _, attr := range []string{"HttpOnly", "SameSite=Strict", "Path=/", "Max-Age="} {
		if !strings.Contains(set, attr) {
			t.Fatalf("cookie lacks %s: %s", attr, set)
		}
	}
	if strings.Contains(set, "Secure") || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("plain http must not set Secure; no-store: %s / %s", set, resp.Header.Get("Cache-Control"))
	}
	var info api.SessionInfo
	json.Unmarshal(data, &info)
	b.csrf = info.CSRF
	resp, data = b.do("GET", "/v1/session", nil, nil)
	wantStatus(t, resp, data, 200, `"csrf":"`+b.csrf+`"`)

	// The cookie authenticates /v1 reads, and says so in session.me.
	var me api.Me
	resp, data = b.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200)
	json.Unmarshal(data, &me)
	if me.Name != "admin" || me.Kind != "token" || me.Auth != "session" || len(me.Scopes) == 0 {
		t.Fatalf("me %+v", me)
	}
	resp, data = b.do("GET", "/v1/jobs", nil, nil)
	wantStatus(t, resp, data, 200)

	// Writes need the CSRF header: missing, wrong or from another site fails; the right one works.
	tok := api.TokenRequest{Name: "dev", Scopes: []string{"submit"}}
	for name, hdr := range map[string]map[string]string{
		"missing":    {},
		"wrong":      {api.HeaderCSRF: strings.Repeat("0", 64)},
		"cross-site": {api.HeaderCSRF: b.csrf, "Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"},
	} {
		resp, data := b.do("POST", "/v1/tokens", tok, hdr)
		if resp.StatusCode != 403 {
			t.Fatalf("%s CSRF: %d %s", name, resp.StatusCode, data)
		}
	}
	resp, data = b.write("POST", "/v1/tokens", tok)
	wantStatus(t, resp, data, 200, `"name":"dev"`)
	// A bearer token needs no CSRF header, even alongside a cookie.
	resp, data = b.do("POST", "/v1/tokens", api.TokenRequest{Name: "ci", Scopes: []string{"submit"}}, map[string]string{"Authorization": "Bearer " + h.admin})
	wantStatus(t, resp, data, 200)
	var meBearer api.Me
	h.call("GET", "/v1/me", mtok, nil, &meBearer)
	if meBearer.Kind != "machine" || meBearer.Machine != "m1" || meBearer.Auth != "bearer" {
		t.Fatalf("machine me %+v", meBearer)
	}
	h.fail("GET", "/v1/me", "", nil, api.CodeUnauthorized)

	// Scope gating applies to the session's token.
	dev := h.login(h.token("dev2", "submit"))
	resp, data = dev.do("GET", "/v1/tokens", nil, nil)
	wantStatus(t, resp, data, 403, "admin")

	// Logout needs the CSRF token, then ends the session.
	c := h.login(h.admin)
	old := c.cookie
	resp, data = c.do("DELETE", "/v1/session", nil, nil)
	wantStatus(t, resp, data, 403)
	resp, data = c.write("DELETE", "/v1/session", nil)
	wantStatus(t, resp, data, 204)
	c.cookie = old
	resp, data = c.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 401)

	// Revoking the token ends its sessions at once.
	d := h.login(h.token("dev3", "submit"))
	h.call("DELETE", "/v1/tokens/dev3", h.admin, nil, nil)
	resp, data = d.do("GET", "/v1/jobs", nil, nil)
	wantStatus(t, resp, data, 401)
}

// Sliding expiry: the cookie is re-sent when the expiry moves; 30 days without a visit end it.
func TestSessionSlidingExpiry(t *testing.T) {
	var mu sync.Mutex
	clock := time.Now()
	h := newHarnessAt(t, func() time.Time { mu.Lock(); defer mu.Unlock(); return clock })
	advance := func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() }
	b := h.login(h.admin)
	advance(20 * 24 * time.Hour)
	before := b.cookie
	resp, data := b.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200)
	if !strings.Contains(resp.Header.Get("Set-Cookie"), api.SessionCookie) || b.cookie != before {
		t.Fatalf("an extended session re-sends the same cookie: %v", resp.Header)
	}
	advance(20 * 24 * time.Hour)
	resp, data = b.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200)
	advance(31 * 24 * time.Hour)
	resp, data = b.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 401)
	if b.cookie != "" {
		t.Fatal("an expired session's cookie was not cleared")
	}
}

// The event stream works with the cookie, so a browser's EventSource can use it.
func TestSessionEventStream(t *testing.T) {
	h := newHarness(t)
	b := h.login(h.admin)
	req, _ := http.NewRequest("GET", h.ts.URL+"/v1/events?since=0", nil)
	req.AddCookie(&http.Cookie{Name: api.SessionCookie, Value: b.cookie})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %v", resp.StatusCode, resp.Header)
	}
}

// Queued jobs carry a wait reason; events.list selects one job's events; titles round-trip.
func TestWaitReasonAndJobEvents(t *testing.T) {
	h := newHarness(t)
	h.applyDemo()
	dev := h.token("dev", "submit")
	src := gittest.New(t)
	c1 := src.Commit()
	h.call("POST", "/v1/projects/demo/git/upload", dev, src.Bundle("HEAD"), &api.UploadResult{})
	var res api.SubmitResult
	h.call("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "unit", Commit: c1, Title: "Add VAT export",
		Description: "Adds **VAT**."}, &res)
	if res.Job.Title != "Add VAT export" || res.Job.Description != "Adds **VAT**." {
		t.Fatalf("submit %+v", res.Job)
	}
	var j api.Job
	h.call("GET", "/v1/jobs/"+res.Job.ID, dev, nil, &j)
	if j.WaitReason != "no machine online" {
		t.Fatalf("wait reason %q", j.WaitReason)
	}
	h.joinMachine("small")
	var jobs []api.Job
	h.call("GET", "/v1/jobs?state=queued", dev, nil, &jobs)
	if len(jobs) != 1 || jobs[0].Title != "Add VAT export" || jobs[0].WaitReason != "starting" {
		t.Fatalf("listed %+v", jobs)
	}
	h.fail("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "run", Commit: c1, Command: "true", Title: "x\ny"}, api.CodeBadRequest)

	var other api.SubmitResult
	h.call("POST", "/v1/jobs", dev, api.SubmitRequest{Project: "demo", Scope: "run", Commit: c1, Command: "true"}, &other)
	var evs []api.Event
	h.call("GET", "/v1/events/list?job="+res.Job.ID, dev, nil, &evs)
	if len(evs) != 1 || evs[0].JobID != res.Job.ID || evs[0].Data["title"] != "Add VAT export" {
		t.Fatalf("events of the job: %+v", evs)
	}
	h.call("GET", "/v1/events/list?newest=true&job="+other.Job.ID, dev, nil, &evs)
	if len(evs) != 1 || evs[0].JobID != other.Job.ID {
		t.Fatalf("newest events of the other job: %+v", evs)
	}
}

// projects.apply takes YAML (parsed like the CLI does); projects.history returns YAML and diffs.
func TestProjectApplyYAMLAndHistory(t *testing.T) {
	h := newHarness(t)
	h.applyDemo()
	yml := "project: demo\nimage: registry.example.com/demo:2\nscopes:\n  unit:\n    command: make unit\n    cost: { cpus: 2, memory: 2GiB }\nlimits: { full: 1 }\n"
	var dry api.ApplyResult
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{YAML: yml, DryRun: true}, &dry)
	if !dry.DryRun || !dry.Changed || !strings.Contains(dry.Diff, "+image: registry.example.com/demo:2") || !strings.Contains(dry.Note, "limits") {
		t.Fatalf("dry run: %+v", dry)
	}
	var res api.ApplyResult
	h.call("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{YAML: yml}, &res)
	if res.Project.Version != 2 {
		t.Fatalf("apply: %+v", res)
	}
	h.fail("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{YAML: "project: demo\nimage: x\nscopes: {}\nbogus: 1\n"}, api.CodeInvalidSpec)
	h.fail("POST", "/v1/projects/demo/apply", h.admin, api.ApplyRequest{YAML: "project: other\nimage: x\nscopes: {}\n"}, api.CodeBadRequest)
	var hist []api.ProjectVersion
	h.call("GET", "/v1/projects/demo/history", h.admin, nil, &hist)
	if len(hist) != 2 || hist[0].Version != 2 || !strings.Contains(hist[0].YAML, "demo:2") ||
		!strings.Contains(hist[0].Diff, "-image: registry.example.com/demo:1") || !strings.Contains(hist[1].Diff, "+++ demo@v1") {
		t.Fatalf("history: %+v", hist)
	}
}

// A read token logs in to the UI and sees everything, but a write through its session is refused.
func TestReadScopeSession(t *testing.T) {
	h := newHarness(t)
	b := h.login(h.token("viewer", "read"))
	resp, data := b.do("GET", "/v1/jobs", nil, nil)
	wantStatus(t, resp, data, 200)
	resp, data = b.write("POST", "/v1/jobs", api.SubmitRequest{Project: "demo", Scope: "unit"})
	wantStatus(t, resp, data, 403, "needs scope submit")
}

// setCookies returns the response's Set-Cookie headers by cookie name.
func setCookies(resp *http.Response) map[string]string {
	out := map[string]string{}
	for _, v := range resp.Header.Values("Set-Cookie") {
		name, _, _ := strings.Cut(v, "=")
		out[name] = v
	}
	return out
}

// On ui_listen (a tunnel terminates TLS in front of it) the session cookie is always Secure and
// named __Host-pitlane_session; the main listener over plain http keeps the old name, and does
// not believe forwarded-proto headers.
func TestSessionCookieSecure(t *testing.T) {
	// A clock far from the real one: Max-Age must come from the server's clock.
	clock := time.Now().Add(-400 * 24 * time.Hour)
	h := newHarnessAt(t, func() time.Time { return clock })
	ui := httptest.NewServer(h.srv.UIHandler())
	t.Cleanup(ui.Close)

	b := &browser{h: h, base: ui.URL}
	resp, data := b.do("POST", "/v1/session", api.LoginRequest{Token: h.admin}, nil)
	wantStatus(t, resp, data, 200)
	set := setCookies(resp)[api.SecureSessionCookie]
	for _, attr := range []string{"Secure", "HttpOnly", "SameSite=Strict", "Path=/", "Max-Age=2592000"} {
		if !strings.Contains(set, attr) {
			t.Fatalf("ui_listen cookie lacks %s: %s", attr, set)
		}
	}
	if strings.Contains(set, "Domain") || setCookies(resp)[api.SessionCookie] != "" || b.name != api.SecureSessionCookie {
		t.Fatalf("ui_listen cookies: %v", resp.Header.Values("Set-Cookie"))
	}
	resp, data = b.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200, `"auth":"session"`)
	var info api.SessionInfo
	_, data = b.do("GET", "/v1/session", nil, nil)
	json.Unmarshal(data, &info)
	b.csrf = info.CSRF

	// Both names: the __Host- one is read.
	resp, data = b.do("GET", "/v1/me", nil, map[string]string{"Cookie": api.SessionCookie + "=pls_bogus; " + api.SecureSessionCookie + "=" + b.cookie})
	wantStatus(t, resp, data, 200, `"name":"admin"`)

	// A cookie under the old name still works on ui_listen and is reissued under the new one.
	old := h.login(h.admin) // on the main listener: the old name
	if old.name != api.SessionCookie {
		t.Fatalf("main listener cookie %q", old.name)
	}
	old.base = ui.URL
	resp, data = old.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200, `"name":"admin"`)
	cs := setCookies(resp)
	if !strings.Contains(cs[api.SecureSessionCookie], "Secure") || !strings.Contains(cs[api.SessionCookie], "Max-Age=0") || old.name != api.SecureSessionCookie {
		t.Fatalf("legacy cookie not migrated: %v", resp.Header.Values("Set-Cookie"))
	}

	// Logging out clears both names; the __Host- one with Secure.
	resp, data = b.write("DELETE", "/v1/session", nil)
	wantStatus(t, resp, data, 204)
	cs = setCookies(resp)
	if !strings.Contains(cs[api.SecureSessionCookie], "Max-Age=0") || !strings.Contains(cs[api.SecureSessionCookie], "Secure") || !strings.Contains(cs[api.SessionCookie], "Max-Age=0") {
		t.Fatalf("logout cookies: %v", resp.Header.Values("Set-Cookie"))
	}

	// The main listener ignores the tunnel's hints: anyone on the tailnet could send them.
	m := &browser{h: h}
	resp, data = m.do("POST", "/v1/session", api.LoginRequest{Token: h.admin}, map[string]string{"X-Forwarded-Proto": "https", "Cf-Visitor": `{"scheme":"https"}`})
	wantStatus(t, resp, data, 200)
	cs = setCookies(resp)
	if cs[api.SecureSessionCookie] != "" || strings.Contains(cs[api.SessionCookie], "Secure") || !strings.Contains(cs[api.SessionCookie], "Max-Age=2592000") {
		t.Fatalf("main listener cookies: %v", resp.Header.Values("Set-Cookie"))
	}
}
