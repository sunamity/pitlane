package server

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/tlspin"
)

func TestSelfSignedKeepsItsPin(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	cert, pin, err := selfSigned(dir, []string{"203.0.113.7", "pitlane.example.com"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := tlspin.Valid(pin); err != nil || tlspin.Of(cert.Leaf) != pin {
		t.Fatalf("pin %q: %v", pin, err)
	}
	if !strings.Contains(fmt.Sprint(cert.Leaf.IPAddresses), "203.0.113.7") || !strings.Contains(fmt.Sprint(cert.Leaf.DNSNames), "pitlane.example.com") {
		t.Fatalf("names: %v %v", cert.Leaf.IPAddresses, cert.Leaf.DNSNames)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "key.pem")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", fi.Mode())
	}
	// A restart loads the same certificate.
	again, pin2, err := selfSigned(dir, nil, now)
	if err != nil || pin2 != pin || again.Leaf.SerialNumber.Cmp(cert.Leaf.SerialNumber) != 0 {
		t.Fatalf("reload: %v %q", err, pin2)
	}
	// Close to expiry (or deleted), the certificate is made again with the same key: same pin.
	renewed, pin3, err := selfSigned(dir, nil, cert.Leaf.NotAfter.Add(-24*time.Hour))
	if err != nil || pin3 != pin || renewed.Leaf.SerialNumber.Cmp(cert.Leaf.SerialNumber) == 0 {
		t.Fatalf("renewal: %v %q", err, pin3)
	}
	os.Remove(filepath.Join(dir, "cert.pem"))
	if _, pin4, err := selfSigned(dir, nil, now); err != nil || pin4 != pin {
		t.Fatalf("after delete: %v %q", err, pin4)
	}
	// A new key is a new pin.
	os.Remove(filepath.Join(dir, "key.pem"))
	if _, pin5, err := selfSigned(dir, nil, now); err != nil || pin5 == pin {
		t.Fatalf("new key: %v %q", err, pin5)
	}
}

func TestCertReloader(t *testing.T) {
	dir := t.TempDir()
	write := func(sub string) string {
		c, _, err := selfSigned(filepath.Join(dir, sub), nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return tlspin.Of(c.Leaf)
	}
	pinA := write("a")
	r := &certReloader{certFile: filepath.Join(dir, "live.crt"), keyFile: filepath.Join(dir, "live.key")}
	cp := func(sub string) {
		for from, to := range map[string]string{"cert.pem": r.certFile, "key.pem": r.keyFile} {
			b, _ := os.ReadFile(filepath.Join(dir, sub, from))
			os.WriteFile(to, b, 0o600)
		}
	}
	if _, err := r.get(time.Now()); err == nil {
		t.Fatal("no files: no error")
	}
	cp("a")
	now := time.Now()
	c, err := r.get(now)
	if err != nil || tlspin.Of(leaf(t, c)) != pinA {
		t.Fatalf("first: %v", err)
	}
	pinB := write("b")
	cp("b")
	future := time.Now().Add(time.Hour)
	os.Chtimes(r.certFile, future, future)
	if c, _ := r.get(now.Add(30 * time.Second)); tlspin.Of(leaf(t, c)) != pinA {
		t.Fatal("reloaded before a minute passed")
	}
	if c, _ := r.get(now.Add(2 * time.Minute)); tlspin.Of(leaf(t, c)) != pinB {
		t.Fatal("not reloaded after the files changed")
	}
}

func leaf(t *testing.T, c *tls.Certificate) *x509.Certificate {
	t.Helper()
	if c.Leaf != nil {
		return c.Leaf
	}
	l, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestTLSConfigValidation(t *testing.T) {
	for yml, want := range map[string]string{
		"listen: 127.0.0.1\npublic_url: https://p\ntls: {self_signed: true}\n":                                            "",
		"listen: 127.0.0.1\ntls: {self_signed: true}\n":                                                                   "public_url",
		"public_url: https://p\ntls: {self_signed: true}\n":                                                               "set listen",
		"listen: 127.0.0.1\npublic_url: https://p\ntls: {}\n":                                                             "exactly one",
		"listen: 127.0.0.1\npublic_url: https://p\ntls: {self_signed: true, acme: {domains: [p]}}\n":                      "exactly one",
		"listen: 127.0.0.1\npublic_url: https://p\ntls: {cert_file: /c}\n":                                                "go together",
		"listen: 127.0.0.1\npublic_url: https://p\ntls: {acme: {}}\n":                                                     "domains",
		"listen: 127.0.0.1\npublic_url: https://p\ntls: {self_signed: true, listen: nope}\n":                              "listen",
		"listen: 127.0.0.1\npublic_url: https://p\ntls: {self_signed: true, admin_from: [10.0.0.0/8, 203.0.113.7]}\n":     "",
		"listen: 127.0.0.1\npublic_url: https://p\ntls: {self_signed: true, admin_from: [lan]}\n":                         "admin_from",
		"listen: 127.0.0.1\npublic_url: https://p\ntls: {acme: {domains: [pitlane.example.com], email: a@example.com}}\n": "",
	} {
		path := filepath.Join(t.TempDir(), "serve.yaml")
		os.WriteFile(path, []byte(yml), 0o600)
		cfg, err := LoadConfig(path, true)
		switch {
		case want == "" && err != nil:
			t.Errorf("%q: %v", yml, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%q: want %q, got %v", yml, want, err)
		case want == "" && cfg.Listen != "127.0.0.1":
			t.Errorf("%q: listen %q, want loopback next to tls", yml, cfg.Listen)
		}
	}
	// An explicit listen stays (a tailnet address next to the TLS listener, during a move).
	path := filepath.Join(t.TempDir(), "serve.yaml")
	os.WriteFile(path, []byte("listen: tailscale\npublic_url: https://p\ntls: {self_signed: true}\n"), 0o600)
	if cfg, err := LoadConfig(path, true); err != nil || cfg.Listen != "tailscale" || cfg.TLS.listen() != DefaultTLSListen {
		t.Fatalf("%+v %v", cfg, err)
	}
}

// publicTLS serves h's server as the public TLS listener with a self-signed certificate and
// returns its URL and a client that pins its key.
func publicTLS(t *testing.T, h *harness) (string, *http.Client, string) {
	t.Helper()
	ts := httptest.NewUnstartedServer(h.srv.PublicHandler())
	ts.StartTLS()
	t.Cleanup(ts.Close)
	pin := tlspin.Of(ts.Certificate())
	return ts.URL, &http.Client{Transport: tlspin.Transport(pin)}, pin
}

func TestPublicListener(t *testing.T) {
	h := newHarnessWith(t, Options{PublicURL: "https://203.0.113.7", ServerPin: "sha256//" + strings.Repeat("A", 43) + "="})
	url, hc, _ := publicTLS(t, h)
	do := func(method, path, token string, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, url+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// Reads and machine operations work; admin operations do not, not even with the admin token.
	if code, body := do("GET", "/v1/machines", h.admin, ""); code != 200 {
		t.Fatalf("machines.list: %d %s", code, body)
	}
	if code, body := do("POST", "/v1/machines/invites", h.admin, "{}"); code != 403 || !strings.Contains(body, "admin_from") {
		t.Fatalf("machines.invite on the public listener: %d %s", code, body)
	}
	// Joining with a code works there; asking to join without one does not (tls.join_requests).
	var inv api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{}, &inv)
	if code, body := do("POST", "/v1/machines/join", "", `{"code":"`+inv.Code+`","name":"far","budget":{"cpus":2,"memory":"4GiB"},"platform":"linux/amd64","version":"test"}`); code != 200 || !strings.Contains(body, `"token"`) {
		t.Fatalf("join over TLS: %d %s", code, body)
	}
	if code, body := do("POST", "/v1/machines/requests", "", `{}`); code != 403 || !strings.Contains(body, api.CodeJoinRequestsOff) {
		t.Fatalf("join request on the public listener: %d %s", code, body)
	}
	// Refused tokens run out: further ones are answered busy, but a good token from the same
	// address (machines behind one NAT) is still served.
	for i := range publicAuthBurst {
		if code, _ := do("GET", "/v1/machines", fmt.Sprintf("plt_wrong%d", i), ""); code != 401 {
			t.Fatalf("wrong token %d: %d", i, code)
		}
	}
	if code, body := do("GET", "/v1/machines", "plt_wrong_again", ""); !strings.Contains(body, api.CodeBusy) {
		t.Fatalf("after %d refused tokens: %d %s", publicAuthBurst, code, body)
	}
	if code, body := do("GET", "/v1/machines", h.admin, ""); code != 200 {
		t.Fatalf("a good token after refused ones: %d %s", code, body)
	}
	// The main listener knows no such limits.
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{}, &inv)
}

func TestPublicListenerOptions(t *testing.T) {
	h := newHarnessWith(t, Options{PublicURL: "https://203.0.113.7", AdminFrom: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, PublicJoinRequests: true})
	url, hc, _ := publicTLS(t, h)
	req, _ := http.NewRequest("POST", url+"/v1/machines/invites", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+h.admin)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("admin from an admin_from address: %d", resp.StatusCode)
	}
	resp, err = hc.Post(url+"/v1/machines/requests", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(b), api.CodeJoinRequestsOff) {
		t.Fatalf("join requests with tls.join_requests: %s", b)
	}
}

func TestInviteForTLSServer(t *testing.T) {
	pin := "sha256//" + strings.Repeat("B", 43) + "="
	h := newHarnessWith(t, Options{PublicURL: "https://203.0.113.7", ServerPin: pin, PublicTLS: true, JoinURL: "https://pitlane.example.com", ReleaseRepo: "o/r"})
	var inv api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{CPUs: 4}, &inv)
	if inv.ServerPin != pin || !inv.PublicTLS {
		t.Fatalf("server_pin %q", inv.ServerPin)
	}
	for what, got := range map[string]string{"install": inv.InstallCommand, "join": inv.JoinCommand, "public install": inv.PublicInstallCommand} {
		if !strings.Contains(got, "--server https://203.0.113.7 --pin "+pin) {
			t.Errorf("%s command lacks the pin: %s", what, got)
		}
	}
	if !strings.HasPrefix(inv.InstallCommand, "curl -fsSLk --pinnedpubkey "+pin+" https://203.0.113.7/install.sh | ") {
		t.Errorf("install command: %s", inv.InstallCommand)
	}
	if !strings.Contains(inv.WindowsCommand, "$env:PITLANE_SERVER_PIN='"+pin+"';") || !strings.Contains(inv.WindowsCommand, "$env:PITLANE_INSTALL_ARGS='--cpus 4';") {
		t.Errorf("windows command: %s", inv.WindowsCommand)
	}
	all := strings.Join(inv.Steps, " ") + inv.AgentPrompt
	if strings.Contains(all, "Tailscale") || strings.Contains(all, "tailnet") || inv.TailnetKeys {
		t.Errorf("a TLS server's invite mentions Tailscale: %q", all)
	}
	// The join page carries the pin, and drops the Tailscale notes.
	resp, data := h.do("GET", "/join", "", nil)
	if resp.StatusCode != 200 || !strings.Contains(string(data), `data-pin="`+pin+`"`) || !strings.Contains(string(data), `data-direct="true"`) || strings.Contains(string(data), "and Tailscale") {
		t.Fatalf("join page: %d %s", resp.StatusCode, data)
	}

	// A publicly trusted certificate (no pin): plain curl, no --pin.
	h2 := newHarnessWith(t, Options{PublicURL: "https://pitlane.example.com", PublicTLS: true})
	inv = api.InviteResult{}
	h2.call("POST", "/v1/machines/invites", h2.admin, api.InviteRequest{}, &inv)
	if inv.ServerPin != "" || strings.Contains(inv.InstallCommand, "--pin") || !strings.HasPrefix(inv.InstallCommand, "curl -fsSL https://pitlane.example.com/install.sh") {
		t.Fatalf("trusted certificate: %+v", inv)
	}
}

// An https public URL on a tailnet (tailscale serve) without the TLS listener keeps the tailnet
// steps.
func TestInviteHTTPSOnTailnet(t *testing.T) {
	h := newHarnessWith(t, Options{PublicURL: "https://pitlane.example.ts.net"})
	var inv api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{}, &inv)
	if inv.PublicTLS || !strings.Contains(strings.Join(inv.Steps, " "), "Tailscale") {
		t.Fatalf("%+v", inv)
	}
}
