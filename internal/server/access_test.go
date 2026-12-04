package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/proxyauth"
	"github.com/sunamity/pitlane/internal/proxyauth/accesstest"
)

const (
	accessTeam = "example.cloudflareaccess.com"
	accessAud  = "test-aud-tag"
)

// accessHarness is a server that logs people in through Cloudflare Access, with a test issuer
// and the UI listener's handler on its own test server.
func accessHarness(t *testing.T, opts ...func(*proxyauth.CloudflareAccessConfig)) (*harness, *accesstest.Issuer, string) {
	t.Helper()
	iss := accesstest.New(t, accessTeam)
	cfg := proxyauth.CloudflareAccessConfig{TeamDomain: accessTeam, Audience: accessAud, CertsURL: iss.CertsURL(),
		ScopeMap: proxyauth.ScopeMap{DefaultScope: "read", Scopes: map[string]proxyauth.Members{
			"operate": {Emails: []string{"alice@example.com"}}, "admin": {Emails: []string{"owner@example.com"}},
			"submit": {Groups: []string{"testers"}}}}}
	for _, o := range opts {
		o(&cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	h := newHarnessWith(t, Options{Login: cfg.Login(nil)})
	ui := httptest.NewServer(h.srv.UIHandler())
	t.Cleanup(ui.Close)
	return h, iss, ui.URL
}

func accessBrowser(h *harness, base, assertion string) *browser {
	return &browser{h: h, base: base, always: map[string]string{proxyauth.CloudflareHeader: assertion}}
}

func TestCloudflareAccessLogin(t *testing.T) {
	h, iss, uiURL := accessHarness(t)
	sign := func(email string, groups ...string) string {
		return iss.Sign(accesstest.Claims{Email: email, Groups: groups, Aud: accessAud, IssuedAt: time.Now()})
	}

	// A verified assertion is a logged-in person on the UI listener; the main listener ignores it.
	resp, data := accessBrowser(h, h.ts.URL, sign("alice@example.com")).do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 401)
	{
		base := uiURL
		b := accessBrowser(h, base, sign("alice@example.com"))
		resp, data := b.do("GET", "/v1/me", nil, nil)
		wantStatus(t, resp, data, 200, `"name":"alice@example.com"`, `"auth":"proxy"`, `"via":"Cloudflare Access"`, `"scopes":["operate"]`)
		resp, data = b.do("GET", "/v1/session", nil, nil)
		wantStatus(t, resp, data, 200, `"user":"alice@example.com"`, `"via":"Cloudflare Access"`, `"logout_url":"/cdn-cgi/access/logout"`)
		var info api.SessionInfo
		json.Unmarshal(data, &info)
		b.csrf = info.CSRF

		// Writes need the CSRF token and the same origin, as with a session cookie.
		resp, data = b.do("POST", "/v1/machines/nope/drain", nil, nil)
		wantStatus(t, resp, data, 403, "X-Pitlane-CSRF")
		resp, data = b.do("POST", "/v1/machines/nope/drain", nil, map[string]string{api.HeaderCSRF: b.csrf, "Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"})
		wantStatus(t, resp, data, 403, "cross-origin")
		resp, data = b.write("POST", "/v1/machines/nope/drain", nil)
		wantStatus(t, resp, data, 404) // authorized (operate); the machine does not exist
		// Scope: operate, not admin.
		resp, data = b.write("POST", "/v1/tokens", api.TokenRequest{Name: "x", Scopes: []string{"read"}})
		wantStatus(t, resp, data, 403, "needs scope admin")
		// A reissued assertion keeps the same CSRF token.
		b.always[proxyauth.CloudflareHeader] = sign("alice@example.com")
		resp, data = b.write("POST", "/v1/machines/nope/drain", nil)
		wantStatus(t, resp, data, 404)
	}

	// The cookie Access sets in the browser works too.
	b := &browser{h: h, base: uiURL}
	resp, data = b.do("GET", "/v1/me", nil, map[string]string{"Cookie": proxyauth.CloudflareCookie + "=" + sign("owner@example.com")})
	wantStatus(t, resp, data, 200, `"scopes":["admin"]`)

	// Mapping: default read, by group, and no access without a default.
	resp, data = accessBrowser(h, uiURL, sign("bob@example.com")).do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200, `"scopes":["read"]`)
	resp, data = accessBrowser(h, uiURL, sign("carol@example.com", "testers")).do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200, `"scopes":["submit"]`)
	reader := accessBrowser(h, uiURL, sign("bob@example.com"))
	_, data = reader.do("GET", "/v1/session", nil, nil)
	var info api.SessionInfo
	json.Unmarshal(data, &info)
	reader.csrf = info.CSRF
	resp, data = reader.write("POST", "/v1/machines/nope/drain", nil)
	wantStatus(t, resp, data, 403, "needs scope operate")

	// A bad or foreign assertion is refused; the email header alone is never trusted.
	forged := accesstest.New(t, accessTeam)
	forged.Kid = iss.Kid
	for name, hdr := range map[string]map[string]string{
		"bad signature": {proxyauth.CloudflareHeader: forged.Sign(accesstest.Claims{Email: "owner@example.com", Aud: accessAud, IssuedAt: time.Now()})},
		"wrong aud":     {proxyauth.CloudflareHeader: iss.Sign(accesstest.Claims{Email: "owner@example.com", Aud: "other", IssuedAt: time.Now()})},
		"expired":       {proxyauth.CloudflareHeader: iss.Sign(accesstest.Claims{Email: "owner@example.com", Aud: accessAud, IssuedAt: time.Now().Add(-3 * time.Hour)})},
		"email header":  {"Cf-Access-Authenticated-User-Email": "owner@example.com"},
	} {
		resp, data := (&browser{h: h, base: uiURL, always: hdr}).do("GET", "/v1/me", nil, nil)
		if resp.StatusCode != 401 {
			t.Errorf("%s: %d %s", name, resp.StatusCode, data)
		}
	}

	// A bearer token wins over an assertion.
	b = accessBrowser(h, uiURL, sign("bob@example.com"))
	resp, data = b.do("GET", "/v1/me", nil, map[string]string{"Authorization": "Bearer " + h.admin})
	wantStatus(t, resp, data, 200, `"name":"admin"`, `"auth":"bearer"`)
}

// A shared browser: on ui_listen, the person Access signed in wins over a token session the
// browser still holds; without an assertion the token session works there as before.
func TestAccessWinsOverTokenSessionOnUI(t *testing.T) {
	h, iss, uiURL := accessHarness(t, func(c *proxyauth.CloudflareAccessConfig) { c.DefaultScope = "" })
	sign := func(email string) string {
		return iss.Sign(accesstest.Claims{Email: email, Aud: accessAud, IssuedAt: time.Now()})
	}
	adminCookie := h.login(h.admin).cookie

	b := accessBrowser(h, uiURL, sign("alice@example.com"))
	b.cookie = adminCookie
	resp, data := b.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200, `"name":"alice@example.com"`, `"auth":"proxy"`, `"scopes":["operate"]`)
	resp, data = b.do("GET", "/v1/session", nil, nil)
	wantStatus(t, resp, data, 200, `"user":"alice@example.com"`, `"via":"Cloudflare Access"`)
	// The token session is ignored, not ended: the admin's own browser keeps it.
	if b.cookie != adminCookie {
		t.Fatalf("the token session cookie changed: %q", b.cookie)
	}
	// Logging out there ends nothing here (Access's login ends at Access), least of all the
	// token session, which is someone else's.
	var info api.SessionInfo
	json.Unmarshal(data, &info)
	b.csrf = info.CSRF
	resp, data = b.write("DELETE", "/v1/session", nil)
	wantStatus(t, resp, data, 204)
	if len(resp.Header.Values("Set-Cookie")) != 0 {
		t.Fatalf("logout under Access touched cookies: %v", resp.Header.Values("Set-Cookie"))
	}
	resp, data = (&browser{h: h, cookie: adminCookie}).do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200, `"name":"admin"`, `"auth":"session"`)
	// Someone Access admits but serve.yaml does not list gets 403, even with a token session.
	stranger := accessBrowser(h, uiURL, sign("mallory@example.com"))
	stranger.cookie = adminCookie
	resp, data = stranger.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 403, "no access")
	// An assertion that does not verify falls back to the token session.
	broken := accessBrowser(h, uiURL, "not.a.jwt")
	broken.cookie = adminCookie
	resp, data = broken.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200, `"name":"admin"`, `"auth":"session"`)
	// Without an assertion, the token session works on ui_listen.
	plain := &browser{h: h, base: uiURL, cookie: adminCookie}
	resp, data = plain.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200, `"name":"admin"`, `"auth":"session"`)
	// The main listener ignores the assertion: the token session it carries is the caller.
	main := accessBrowser(h, h.ts.URL, sign("alice@example.com"))
	main.cookie = adminCookie
	resp, data = main.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200, `"name":"admin"`, `"auth":"session"`)
}

// apply_on_main honours Access assertions on the main listener too.
func TestAccessApplyOnMain(t *testing.T) {
	h, iss, _ := accessHarness(t, func(c *proxyauth.CloudflareAccessConfig) { c.ApplyOnMain = true })
	b := accessBrowser(h, h.ts.URL, iss.Sign(accesstest.Claims{Email: "alice@example.com", Aud: accessAud, IssuedAt: time.Now()}))
	resp, data := b.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200, `"name":"alice@example.com"`, `"auth":"proxy"`)
	// The session still wins there, as before.
	b.cookie = h.login(h.admin).cookie
	resp, data = b.do("GET", "/v1/me", nil, nil)
	wantStatus(t, resp, data, 200, `"name":"admin"`, `"auth":"session"`)
}

func TestUIListener(t *testing.T) {
	h, _, uiURL := accessHarness(t)
	anon := &browser{h: h, base: uiURL}
	// The UI itself loads (its login page); the API wants a login.
	resp, data := anon.do("GET", "/machines", nil, nil)
	wantStatus(t, resp, data, 200, "<div id=\"root\">")
	resp, data = anon.do("GET", "/v1/jobs", nil, nil)
	wantStatus(t, resp, data, 401)
	resp, data = anon.do("GET", "/v1/session", nil, nil)
	wantStatus(t, resp, data, 401)
	// Logging in with a token works there too.
	b := h.login(h.admin)
	b.base = uiURL
	resp, data = b.do("GET", "/v1/jobs", nil, nil)
	wantStatus(t, resp, data, 200)
	// Nothing for machines or anonymous callers: no installer, downloads, schema, health or join.
	_, mtok := h.joinMachine("m1")
	for _, c := range []struct{ method, path, token string }{
		{"GET", "/install.sh", ""}, {"GET", "/dl/SHA256SUMS", ""}, {"GET", "/v1/schema", ""}, {"GET", "/healthz", ""},
		{"POST", "/v1/machines/join", ""}, {"GET", "/v1/machine", mtok}, {"POST", "/v1/machine/lease", mtok},
	} {
		hdr := map[string]string{}
		if c.token != "" {
			hdr["Authorization"] = "Bearer " + c.token
		}
		resp, data := anon.do(c.method, c.path, nil, hdr)
		if resp.StatusCode != 404 || strings.Contains(string(data), "<div id=\"root\">") {
			t.Errorf("%s %s on the UI listener: %d %.80s", c.method, c.path, resp.StatusCode, data)
		}
	}
	// The main listener still serves them.
	resp, data = h.do("GET", "/v1/schema", "", nil)
	wantStatus(t, resp, data, 200)
}

func TestUIListenConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "serve.yaml")
	for body, ok := range map[string]bool{
		"ui_listen: 127.0.0.1:3391\n":  true,
		"ui_listen: '[::1]:3391'\n":    true,
		"ui_listen: 0.0.0.0:3391\n":    false,
		"ui_listen: 100.64.0.1:3391\n": false,
		"ui_listen: 127.0.0.1\n":       false,
		"ui_listen: localhost:3391\n":  false,
		"auth:\n  cloudflare_access:\n    team_domain: example.cloudflareaccess.com\n    audience: aud\n    default_scope: read\n    scopes:\n      operate: [alice@example.com]\n":                          true,
		"auth:\n  cloudflare_access:\n    team_domain: example.cloudflareaccess.com\n":                                                                                                                       false,
		"auth:\n  cloudflare_access:\n    team_domain: example.cloudflareaccess.com\n    audience: aud\n    default_scope: root\n":                                                                           false,
		"auth:\n  cloudflare_access:\n    team_domain: example.cloudflareaccess.com\n    audience: aud\n    sopes: {}\n":                                                                                     false,
		"auth:\n  cloudflare_access:\n    team_domain: example.cloudflareaccess.com\n    audience: aud\n    apply_on_main: true\n    scopes:\n      operate: {emails: [alice@example.com], groups: [ops]}\n": true,
		"auth:\n  cloudflare_access:\n    team_domain: example.cloudflareaccess.com\n    audience: aud\n    scopes:\n      operate: {mails: [alice@example.com]}\n":                                          false,
		"auth:\n  cloudflare_access:\n    team_domain: example.cloudflareaccess.com\n    audience: aud\n    certs_url: http://example.cloudflareaccess.com/certs\n":                                          false,
	} {
		os.WriteFile(path, []byte(body), 0o644)
		cfg, err := LoadConfig(path, true)
		if (err == nil) != ok {
			t.Errorf("%q: %v", body, err)
		}
		if ok && strings.HasPrefix(body, "auth") && (cfg.Auth.Login() == nil || cfg.Auth.CloudflareAccess.Scopes["operate"].Emails[0] != "alice@example.com") {
			t.Errorf("%q: %+v", body, cfg.Auth)
		}
	}
}

// The CSRF key is kept in the data dir: a proxy login's CSRF token survives a restart.
func TestCSRFKeyPersists(t *testing.T) {
	dir := t.TempDir()
	open := func() *Server {
		s, err := New(context.Background(), Options{DataDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	a := open().proxyCSRF("alice@example.com")
	if b := open().proxyCSRF("alice@example.com"); a != b || a == "" {
		t.Fatalf("csrf %q then %q", a, b)
	}
	if st, err := os.Stat(filepath.Join(dir, "csrf.key")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("csrf.key: %v %v", st, err)
	}
}

// The budget of an invite goes into its commands, quoted.
func TestInviteBudget(t *testing.T) {
	h := newHarness(t)
	var inv api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{CPUs: 4, Memory: "8GiB"}, &inv)
	for _, cmd := range []string{inv.InstallCommand, inv.JoinCommand} {
		if !strings.HasSuffix(cmd, " --cpus 4 --memory 8GiB") {
			t.Fatalf("command %q", cmd)
		}
	}
	h.fail("POST", "/v1/machines/invites", h.admin, api.InviteRequest{Memory: "lots; rm -rf /"}, api.CodeBadRequest)
}

// An invite made through ui_listen never points machines at the tunnel's host: it uses
// public_url, and without one it is refused with what to set.
func TestInviteThroughUIListen(t *testing.T) {
	h, _, uiURL := accessHarness(t)
	b := h.login(h.admin)
	b.base = uiURL
	_, data := b.do("GET", "/v1/session", nil, nil)
	var info api.SessionInfo
	json.Unmarshal(data, &info)
	b.csrf = info.CSRF
	resp, data := b.write("POST", "/v1/machines/invites", api.InviteRequest{})
	wantStatus(t, resp, data, 400, "set public_url in serve.yaml so machines know the server's tailnet address")
	// No invite was created.
	var evs []api.Event
	h.call("GET", "/v1/events/list?types="+api.EvMachineInvited, h.admin, nil, &evs)
	if len(evs) != 0 {
		t.Fatalf("invite events %+v", evs)
	}
	// The main listener still falls back to the request's address.
	var inv api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{}, &inv)
	if inv.Server != h.ts.URL {
		t.Fatalf("main listener invite server %q", inv.Server)
	}

	// With public_url, ui_listen invites use it.
	h.srv.opts.PublicURL = "http://pitlane.example.ts.net:7420"
	resp, data = b.write("POST", "/v1/machines/invites", api.InviteRequest{})
	wantStatus(t, resp, data, 200, `"server":"http://pitlane.example.ts.net:7420"`, "http://pitlane.example.ts.net:7420/install.sh")
	if strings.Contains(string(data), uiURL) {
		t.Fatalf("the invite names the tunnel's host: %s", data)
	}
}
