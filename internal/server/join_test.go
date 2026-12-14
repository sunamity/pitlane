package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

// fakeTailscale is the Tailscale API: an OAuth token exchange and auth key creation that checks
// what the server asks for.
func fakeTailscale(t *testing.T) (*TailscaleConfig, *atomic.Int32) {
	t.Helper()
	var keys atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "csecret" {
			http.Error(w, `{"message":"bad client"}`, 401)
			return
		}
		w.Write([]byte(`{"access_token":"tok","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("POST /api/v2/tailnet/-/keys", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, `{"message":"unauthorized"}`, 401)
			return
		}
		var body struct {
			KeyType      string `json:"keyType"`
			Capabilities struct {
				Devices struct {
					Create struct {
						Reusable, Ephemeral, Preauthorized bool
						Tags                               []string
					}
				}
			}
			ExpirySeconds int `json:"expirySeconds"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		c := body.Capabilities.Devices.Create
		if body.KeyType != "auth" || c.Reusable || c.Ephemeral || !c.Preauthorized || strings.Join(c.Tags, ",") != "tag:pitlane-machine" || body.ExpirySeconds != 600 {
			t.Errorf("key request: %+v", body)
		}
		keys.Add(1)
		w.Write([]byte(`{"id":"k1","key":"tskey-auth-test"}`))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("csecret\n"), 0o600)
	return &TailscaleConfig{OAuthClientID: "cid", OAuthClientSecretFile: secret, Tags: []string{"tag:pitlane-machine"}, APIURL: ts.URL}, &keys
}

func post(t *testing.T, url string, body any) (*http.Response, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

func TestJoinLink(t *testing.T) {
	tsc, keys := fakeTailscale(t)
	h := newHarnessWith(t, Options{PublicURL: "http://pitlane.example.ts.net:7420", JoinURL: "https://pitlane.example.com", Tailscale: tsc})
	// The public address is the tunnel's listener.
	ui := httptest.NewServer(h.srv.UIHandler())
	t.Cleanup(ui.Close)

	var inv api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{CPUs: 4, Memory: "8GiB"}, &inv)
	if !strings.HasPrefix(inv.JoinLink, "https://pitlane.example.com/join#code="+inv.Code) || !strings.Contains(inv.JoinLink, "cpus=4") || !inv.TailnetKeys {
		t.Fatalf("join link: %+v", inv)
	}
	for _, want := range []string{"$env:PITLANE_JOIN_CODE='" + inv.Code + "'", "$env:PITLANE_SERVER='http://pitlane.example.ts.net:7420'",
		"$env:PITLANE_INSTALL_ARGS='--cpus 4 --memory 8GiB'", "irm 'https://pitlane.example.com/join/install.ps1' | iex", "-bor 3072"} {
		if !strings.Contains(inv.WindowsCommand, want) {
			t.Fatalf("windows command lacks %q: %s", want, inv.WindowsCommand)
		}
	}
	if !strings.Contains(inv.PublicInstallCommand, "curl -fsSL https://pitlane.example.com/join/install.sh | PITLANE_JOIN_CODE=") ||
		!strings.Contains(inv.PublicInstallCommand, "PITLANE_JOIN_URL=https://pitlane.example.com sh -s -- --server http://pitlane.example.ts.net:7420") {
		t.Fatalf("public install command: %s", inv.PublicInstallCommand)
	}

	// The page and its files, without a login, on the public listener.
	for path, want := range map[string]string{"/join": `data-server="http://pitlane.example.ts.net:7420"`, "/join/join.js": "location.hash",
		"/join/install.sh": "#!/bin/sh", "/join/install.ps1": "PITLANE_JOIN_CODE"} {
		resp, err := http.Get(ui.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(data), want) {
			t.Fatalf("%s: %d %.200s", path, resp.StatusCode, data)
		}
	}
	if resp, _ := http.Get(ui.URL + "/join/other"); resp.StatusCode != 404 {
		t.Fatalf("other join file: %d", resp.StatusCode)
	}
	// Nothing else public opens up on the tunnel's listener.
	for _, path := range []string{"/install.sh", "/dl/SHA256SUMS", "/v1/schema"} {
		if resp, _ := http.Get(ui.URL + path); resp.StatusCode != 404 {
			t.Fatalf("%s on ui_listen: %d", path, resp.StatusCode)
		}
	}

	// A key for the unused code, a few times; the code still joins afterwards.
	resp, data := post(t, ui.URL+"/join/tailnet-key", api.TailnetKeyRequest{Code: inv.Code})
	var key api.TailnetKey
	if resp.StatusCode != 200 || json.Unmarshal(data, &key) != nil || key.AuthKey != "tskey-auth-test" || key.ExpiresAt.IsZero() {
		t.Fatalf("tailnet key: %d %s", resp.StatusCode, data)
	}
	post(t, ui.URL+"/join/tailnet-key", api.TailnetKeyRequest{Code: inv.Code})
	post(t, ui.URL+"/join/tailnet-key", api.TailnetKeyRequest{Code: inv.Code})
	resp, data = post(t, ui.URL+"/join/tailnet-key", api.TailnetKeyRequest{Code: inv.Code})
	h.wantError("fourth key", resp, data, api.CodeBusy)
	if keys.Load() != 3 {
		t.Fatalf("keys minted: %d", keys.Load())
	}
	resp, data = post(t, ui.URL+"/join/tailnet-key", api.TailnetKeyRequest{Code: "plj_nope"})
	h.wantError("unknown code", resp, data, api.CodeInviteInvalid)
	// Requests without a valid code do not spend the server-wide limit (6 at once): a real
	// code still gets a key after many of them.
	for range 20 {
		post(t, ui.URL+"/join/tailnet-key", api.TailnetKeyRequest{Code: "plj_nope"})
	}
	var inv2 api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{}, &inv2)
	for range 3 {
		if resp, data := post(t, ui.URL+"/join/tailnet-key", api.TailnetKeyRequest{Code: inv2.Code}); resp.StatusCode != 200 {
			t.Fatalf("key after junk requests: %d %s", resp.StatusCode, data)
		}
	}
	// The 7th valid request server-wide waits, and does not use up one of the code's tries.
	var inv3 api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{}, &inv3)
	resp, data = post(t, ui.URL+"/join/tailnet-key", api.TailnetKeyRequest{Code: inv3.Code})
	h.wantError("rate limit", resp, data, api.CodeBusy)
	if !strings.Contains(string(data), "too many") || keys.Load() != 6 {
		t.Fatalf("limit: %s, keys %d", data, keys.Load())
	}
	var m api.JoinResult
	h.call("POST", "/v1/machines/join", "", api.JoinRequest{Code: inv.Code, Name: "pc", Budget: api.Budget{CPUs: 4, Memory: "8GiB"}, Platform: "linux/amd64", Version: "test"}, &m)
	if m.Machine.Name != "pc" {
		t.Fatalf("join after keys: %+v", m)
	}
}

func TestJoinPageOff(t *testing.T) {
	h := newHarness(t)
	ui := httptest.NewServer(h.srv.UIHandler())
	t.Cleanup(ui.Close)
	for _, path := range []string{"/join", "/join/install.ps1"} {
		if resp, _ := http.Get(ui.URL + path); resp.StatusCode != 404 {
			t.Fatalf("%s without join_url: %d", path, resp.StatusCode)
		}
	}
	resp, data := post(t, ui.URL+"/join/tailnet-key", api.TailnetKeyRequest{Code: "plj_x"})
	h.wantError("key without join_url", resp, data, api.CodeNotFound)
	var inv api.InviteResult
	h.call("POST", "/v1/machines/invites", h.admin, api.InviteRequest{}, &inv)
	if inv.JoinLink != "" || inv.WindowsCommand != "" {
		t.Fatalf("join link without join_url: %+v", inv)
	}

	// join_url without tailscale: the page, but no keys.
	h2 := newHarnessWith(t, Options{JoinURL: "https://pitlane.example.com"})
	resp, data = h2.do("POST", "/join/tailnet-key", "", api.TailnetKeyRequest{Code: "plj_x"})
	h2.wantError("key without tailscale", resp, data, api.CodeNotFound)
	resp, data = h2.do("GET", "/join", "", nil)
	if resp.StatusCode != 200 || !strings.Contains(string(data), `data-keys="false"`) {
		t.Fatalf("page: %d", resp.StatusCode)
	}
}

func TestLoadConfigJoin(t *testing.T) {
	dir := t.TempDir()
	for body, want := range map[string]string{
		"join_url: http://x.example.com\n":                                    "join_url",
		"join_url: https://x.example.com/sub\n":                               "join_url",
		"tailscale: {oauth_client_id: a}\n":                                   "needs join_url",
		"join_url: https://x.example.com\n":                                   "needs public_url",
		"public_url: http://p:7420\njoin_url: https://a$(calc).example.com\n": "join_url",
		"public_url: http://p:7420\njoin_url: https://x.example.com\ntailscale: {oauth_client_id: a, oauth_client_secret_file: /f}\n":                                   "tags",
		"public_url: http://p:7420\njoin_url: https://x.example.com\ntailscale: {oauth_client_id: a, oauth_client_secret_file: /f, tags: [pitlane]}\n":                  "tag:",
		"public_url: http://p:7420\njoin_url: https://x.example.com:8443\ntailscale: {oauth_client_id: a, oauth_client_secret_file: /f, tags: [tag:pitlane-machine]}\n": "",
	} {
		p := filepath.Join(dir, "serve.yaml")
		os.WriteFile(p, []byte(body), 0o644)
		_, err := LoadConfig(p, true)
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Fatalf("%q: %v", body, err)
		}
	}
}
