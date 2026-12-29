package server

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/proxyauth"
	"github.com/sunamity/pitlane/internal/proxyauth/accesstest"
)

func (b *browser) pairStart() api.DevicePairing {
	b.h.t.Helper()
	resp, data := b.write("POST", "/v1/devices/pair/start", nil)
	wantStatus(b.h.t, resp, data, 200)
	var p api.DevicePairing
	if err := json.Unmarshal(data, &p); err != nil {
		b.h.t.Fatal(err)
	}
	return p
}

// A person in the web UI starts a pairing; the phone exchanges the code once for a token of its
// own, scoped at most operate, which works as a bearer token and registers for push.
func TestDevicePairing(t *testing.T) {
	h := newHarnessWith(t, Options{PublicURL: "https://pitlane.example.com", PublicTLS: true, ServerPin: "sha256/abc"})
	b := h.login(h.admin)
	p := b.pairStart()
	if len(p.Code) != 11 || p.Code[5] != '-' || p.Server != "https://pitlane.example.com" || p.Pin != "sha256/abc" ||
		len(p.Scopes) != 1 || p.Scopes[0] != api.ScopeOperate || p.ExpiresAt.Sub(h.srv.now()) > api.DevicePairTTL || p.ExpiresAt.Sub(h.srv.now()) < api.DevicePairTTL-time.Minute {
		t.Fatalf("pairing: %+v", p)
	}
	link, err := url.Parse(p.Link)
	if err != nil || link.Scheme != "pitlane" || link.Host != "pair" || link.Query().Get("code") != p.Code ||
		link.Query().Get("server") != p.Server || link.Query().Get("pin") != p.Pin {
		t.Fatalf("link %q", p.Link)
	}

	// A bearer token may not start one, whatever its scope.
	h.fail("POST", "/v1/devices/pair/start", h.admin, nil, api.CodePersonRequired)

	// Typed sloppily: lower case, no dash, O for 0.
	typed := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(p.Code, "-", ""), "0", "o"))
	h.fail("POST", "/v1/devices/pair", "", api.DevicePairRequest{Code: typed, Name: "", Platform: "ios"}, api.CodeBadRequest)
	var paired api.DevicePaired
	h.call("POST", "/v1/devices/pair", "", api.DevicePairRequest{Code: typed, Name: "Jaroslav's iPhone", Platform: "iOS"}, &paired)
	d := paired.Device
	if paired.Token == "" || d.Person != "admin" || d.Platform != "ios" || !strings.HasPrefix(d.TokenName, api.DeviceTokenPrefix) ||
		d.Notify != api.DefaultDeviceNotify || d.Push != nil {
		t.Fatalf("paired: %+v", paired)
	}
	h.fail("POST", "/v1/devices/pair", "", api.DevicePairRequest{Code: p.Code, Name: "again", Platform: "ios"}, api.CodeNotFound) // once
	h.fail("POST", "/v1/devices/pair", "", api.DevicePairRequest{Code: "ABCDE-FGHJ", Name: "x", Platform: "ios"}, api.CodeBadRequest)

	// The token works at operate, never admin.
	phone := paired.Token
	h.call("GET", "/v1/jobs", phone, nil, &[]api.Job{})
	h.fail("GET", "/v1/tokens", phone, nil, api.CodeForbidden)

	// Push registration with its own token only.
	h.fail("PUT", "/v1/devices/self", h.admin, api.DeviceUpdate{}, api.CodeForbidden)
	tok, sandbox := "a1b2c3d4e5f60718293a4b5c6d7e8f90", api.PushSandbox
	notify := api.DeviceNotify{Failed: true, Passed: true}
	var got api.Device
	h.call("PUT", "/v1/devices/self", phone, api.DeviceUpdate{PushToken: &tok, PushEnv: &sandbox, Notify: &notify}, &got)
	if got.Push == nil || got.Push.Env != api.PushSandbox || got.Notify != notify || got.LastSeen == nil {
		t.Fatalf("update: %+v", got)
	}
	bad := "not hex"
	h.fail("PUT", "/v1/devices/self", phone, api.DeviceUpdate{PushToken: &bad}, api.CodeBadRequest)
	if data, _ := json.Marshal(got); strings.Contains(string(data), tok) {
		t.Fatalf("the push token is shown: %s", data)
	}

	// Lists: the device sees itself, its person and an admin see it, another person does not.
	var list []api.Device
	h.call("GET", "/v1/devices", phone, nil, &list)
	if len(list) != 1 || list[0].ID != d.ID {
		t.Fatalf("device's own list: %+v", list)
	}
	other := h.token("bob", api.ScopeOperate)
	h.call("GET", "/v1/devices", other, nil, &list)
	if len(list) != 0 {
		t.Fatalf("bob sees %+v", list)
	}
	h.fail("DELETE", "/v1/devices/"+d.ID, other, nil, api.CodeNotFound)

	// Revoking it ends its token at once.
	resp, data := b.write("DELETE", "/v1/devices/"+d.ID, nil)
	wantStatus(t, resp, data, 204)
	h.fail("GET", "/v1/jobs", phone, nil, api.CodeUnauthorized)
	h.call("GET", "/v1/devices", h.admin, nil, &list)
	if len(list) != 0 {
		t.Fatalf("revoked device still listed: %+v", list)
	}
	var evs []api.Event
	h.call("GET", "/v1/events/list?types="+api.EvDevicePaired+","+api.EvDeviceRevoked, h.admin, nil, &evs)
	if len(evs) != 2 || evs[0].Actor != "admin" || evs[1].Type != api.EvDeviceRevoked {
		t.Fatalf("events %+v", evs)
	}
}

// The device's scope is its person's, at most operate; a code expires; tokens.revoke of a
// device's token removes the device; a device unpairs itself.
func TestDevicePairingLimits(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	h := newHarnessAt(t, clk.Now)
	viewer := h.login(h.token("viewer", api.ScopeRead))
	if p := viewer.pairStart(); len(p.Scopes) != 1 || p.Scopes[0] != api.ScopeRead {
		t.Fatalf("a read person's device: %+v", p.Scopes)
	}

	b := h.login(h.admin)
	p := b.pairStart()
	clk.now = clk.now.Add(api.DevicePairTTL)
	h.fail("POST", "/v1/devices/pair", "", api.DevicePairRequest{Code: p.Code, Name: "late", Platform: "ios"}, api.CodeNotFound)

	for range 4 { // one expired and cleared; five may wait
		b.pairStart()
	}
	p = b.pairStart()
	resp, data := b.write("POST", "/v1/devices/pair/start", nil)
	wantStatus(t, resp, data, 409)

	var one, two api.DevicePaired
	h.call("POST", "/v1/devices/pair", "", api.DevicePairRequest{Code: p.Code, Name: "one", Platform: "ios"}, &one)
	h.call("DELETE", "/v1/tokens/"+url.PathEscape(one.Device.TokenName), h.admin, nil, nil)
	var list []api.Device
	h.call("GET", "/v1/devices", h.admin, nil, &list)
	if len(list) != 0 {
		t.Fatalf("tokens.revoke left the device: %+v", list)
	}

	p = viewer.pairStart()
	h.call("POST", "/v1/devices/pair", "", api.DevicePairRequest{Code: p.Code, Name: "two", Platform: "ios"}, &two)
	h.call("DELETE", "/v1/devices/"+two.Device.ID, two.Token, nil, nil)
	h.fail("GET", "/v1/devices", two.Token, nil, api.CodeUnauthorized)
}

// A device token is no person: it opens no web session, so it cannot pair more devices or
// decide approvals. Revoking its person's token ends it, also when a token of that name is
// made again.
func TestDeviceIsNoPerson(t *testing.T) {
	h := newHarness(t)
	alice := h.token("alice", api.ScopeOperate)
	b := h.login(alice)
	var dev api.DevicePaired
	h.call("POST", "/v1/devices/pair", "", api.DevicePairRequest{Code: b.pairStart().Code, Name: "phone", Platform: "ios"}, &dev)
	pending := b.pairStart()

	resp, data := (&browser{h: h}).do("POST", "/v1/session", api.LoginRequest{Token: dev.Token}, nil)
	wantStatus(t, resp, data, 403)
	h.fail("POST", "/v1/devices/pair/start", dev.Token, nil, api.CodePersonRequired)

	h.call("GET", "/v1/jobs", dev.Token, nil, &[]api.Job{})
	h.call("DELETE", "/v1/tokens/alice", h.admin, nil, nil)
	h.fail("GET", "/v1/jobs", dev.Token, nil, api.CodeUnauthorized)
	h.token("alice", api.ScopeOperate)
	h.fail("GET", "/v1/jobs", dev.Token, nil, api.CodeUnauthorized)
	h.fail("POST", "/v1/devices/pair", "", api.DevicePairRequest{Code: pending.Code, Name: "late", Platform: "ios"}, api.CodeNotFound)
	var list []api.Device
	h.call("GET", "/v1/devices", h.admin, nil, &list)
	if len(list) != 0 {
		t.Fatalf("alice's devices outlived her token: %+v", list)
	}
}

// On the public address a phone pairs with its code, and wrong codes run out of tries like any
// call without a token.
func TestDevicePairPublic(t *testing.T) {
	h := newHarnessWith(t, Options{PublicURL: "https://203.0.113.7", PublicTLS: true})
	url, hc, _ := publicTLS(t, h)
	pair := func(code string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(api.DevicePairRequest{Code: code, Name: "phone", Platform: "ios"})
		resp, err := hc.Post(url+"/v1/devices/pair", "application/json", strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	p := h.login(h.admin).pairStart()
	if code, body := pair(p.Code); code != 200 || !strings.Contains(body, `"token"`) {
		t.Fatalf("pair over TLS: %d %s", code, body)
	}
	busy := false
	for range 200 {
		if _, body := pair("ZZZZZ-ZZZZZ"); strings.Contains(body, api.CodeBusy) {
			busy = true
			break
		}
	}
	if !busy {
		t.Fatal("200 wrong codes from one address were all answered")
	}
}

// Through Cloudflare Access: a person pairs on the UI listener, the device holds what the email
// itself is given; a person whose only access is a group cannot pair (the phone's calls carry no
// groups); and without a public TLS listener pairing through the tunnel is refused.
func TestDevicePairingThroughAccess(t *testing.T) {
	iss := accesstest.New(t, accessTeam)
	cfg := proxyauth.CloudflareAccessConfig{TeamDomain: accessTeam, Audience: accessAud, CertsURL: iss.CertsURL(),
		ScopeMap: proxyauth.ScopeMap{Scopes: map[string]proxyauth.Members{
			"admin": {Emails: []string{"owner@example.com"}}, "operate": {Groups: []string{"ops"}}}}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	person := func(h *harness, base, email string, groups ...string) *browser {
		b := accessBrowser(h, base, iss.Sign(accesstest.Claims{Email: email, Groups: groups, Aud: accessAud, IssuedAt: time.Now()}))
		resp, data := b.do("GET", "/v1/session", nil, nil)
		wantStatus(t, resp, data, 200)
		var info api.SessionInfo
		json.Unmarshal(data, &info)
		b.csrf = info.CSRF
		return b
	}

	h := newHarnessWith(t, Options{Login: cfg.Login(nil), PublicURL: "https://pitlane.example.com", PublicTLS: true})
	ui := httptest.NewServer(h.srv.UIHandler())
	t.Cleanup(ui.Close)
	owner := person(h, ui.URL, "owner@example.com")
	p := owner.pairStart()
	if p.Server != "https://pitlane.example.com" || len(p.Scopes) != 1 || p.Scopes[0] != api.ScopeOperate {
		t.Fatalf("owner's pairing: %+v", p)
	}
	var dev api.DevicePaired
	h.call("POST", "/v1/devices/pair", "", api.DevicePairRequest{Code: p.Code, Name: "phone", Platform: "ios"}, &dev)
	if dev.Device.Person != "owner@example.com" {
		t.Fatalf("person %q", dev.Device.Person)
	}
	var mine []api.Device // its person's access holds on the phone's own calls
	h.call("GET", "/v1/devices", dev.Token, nil, &mine)
	if len(mine) != 1 || mine[0].Scopes[0] != api.ScopeOperate {
		t.Fatalf("device's view of itself: %+v", mine)
	}
	resp, data := person(h, ui.URL, "grouped@example.com", "ops").write("POST", "/v1/devices/pair/start", nil)
	wantStatus(t, resp, data, 403, "email itself")

	plain := newHarnessWith(t, Options{Login: cfg.Login(nil)})
	ui2 := httptest.NewServer(plain.srv.UIHandler())
	t.Cleanup(ui2.Close)
	resp, data = person(plain, ui2.URL, "owner@example.com").write("POST", "/v1/devices/pair/start", nil)
	wantStatus(t, resp, data, 409, "public TLS")
}
