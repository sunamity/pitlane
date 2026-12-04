package server

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestAllowedListen(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "::1", "100.100.1.2", "100.64.0.1", "fd7a:115c:a1e0::1", "::ffff:127.0.0.1"} {
		if !allowedListen(netip.MustParseAddr(a)) {
			t.Errorf("%s should be allowed", a)
		}
	}
	for _, a := range []string{"192.0.2.10", "0.0.0.0", "::", "2001:db8::1", "::ffff:192.0.2.1", "100.128.0.1", "fd7a:115c:a1e1::1"} {
		if allowedListen(netip.MustParseAddr(a)) {
			t.Errorf("%s should be refused", a)
		}
	}
	ctx := context.Background()
	if addr, err := ListenAddr(ctx, Config{Listen: "100.101.102.103", Port: 7420}); err != nil || addr != "100.101.102.103:7420" {
		t.Errorf("IP: %q %v", addr, err)
	}
	if addr, err := ListenAddr(ctx, Config{Listen: "[::1]:9000", Port: 7420}); err != nil || addr != "[::1]:9000" {
		t.Errorf("IP:PORT: %q %v", addr, err)
	}
	for _, bad := range []string{"192.0.2.10:7420", "0.0.0.0", "example.com", ""} {
		if _, err := ListenAddr(ctx, Config{Listen: bad, Port: 7420}); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	cfg, err := LoadConfig(filepath.Join(dir, "missing.yaml"), false)
	if err != nil || cfg.Port != 7420 || cfg.Listen != "tailscale" || cfg.DataDir != "/var/lib/pitlane" {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	if _, err := LoadConfig(filepath.Join(dir, "missing.yaml"), true); err == nil {
		t.Fatal("an explicit config must exist")
	}
	path := filepath.Join(dir, "serve.yaml")
	os.WriteFile(path, []byte("listen: 127.0.0.1\ndata_dir: /tmp/x\npublic_url: http://pitlane.example.com:7420\n"), 0o644)
	cfg, err = LoadConfig(path, true)
	if err != nil || cfg.Listen != "127.0.0.1" || cfg.Port != 7420 || cfg.PublicURL != "http://pitlane.example.com:7420" {
		t.Fatalf("config: %+v %v", cfg, err)
	}
	if cfg.Downloads() != "/tmp/x/downloads" {
		t.Fatalf("default downloads dir %q", cfg.Downloads())
	}
	os.WriteFile(path, []byte("downloads_dir: /srv/dl\nrelease_repo: example-org/pitlane\n"), 0o644)
	if cfg, err = LoadConfig(path, true); err != nil || cfg.Downloads() != "/srv/dl" || cfg.ReleaseRepo != "example-org/pitlane" {
		t.Fatalf("downloads_dir, release_repo: %+v %v", cfg, err)
	}
	os.WriteFile(path, []byte("listen: 127.0.0.1\nlease_ttl: 30s\n"), 0o644)
	if _, err := LoadConfig(path, true); err == nil {
		t.Fatal("unknown keys must be refused")
	}
}

func TestServeMain(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	uln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	uiAddr := uln.Addr().String()
	uln.Close()

	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	cfgPath := filepath.Join(dir, "serve.yaml")
	os.WriteFile(cfgPath, []byte("listen: 127.0.0.1\nport: "+strconv.Itoa(port)+"\ndata_dir: "+dataDir+"\nui_listen: "+uiAddr+"\n"), 0o644)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Main(ctx, []string{"--config", cfgPath}, Build{Version: "v9.9.9"}) }()

	// No keep-alives: a pooled connection that never sends a request would count as new, and
	// http.Server.Shutdown waits up to 5s for those.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	waitUntil(t, func() bool {
		resp, err := client.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
		}
		return err == nil && resp.StatusCode == 200
	})
	secret, err := os.ReadFile(filepath.Join(dataDir, "admin.token"))
	if err != nil || len(secret) == 0 {
		t.Fatalf("admin.token: %v", err)
	}

	// ui_listen serves the UI, not the installer's endpoints. It starts listening just after the
	// API does, so wait for it too.
	waitUntil(t, func() bool {
		resp, err := client.Get("http://" + uiAddr + "/")
		if err == nil {
			resp.Body.Close()
		}
		return err == nil
	})
	for path, want := range map[string]int{"/": 200, "/healthz": 404} {
		resp, err := client.Get("http://" + uiAddr + path)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("ui_listen %s: %v %v", path, resp, err)
		}
		resp.Body.Close()
	}

	// An open long poll must not hold up shutdown.
	req, _ := http.NewRequest("GET", base+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+string(secret))
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("events: %v", err)
	}
	defer resp.Body.Close()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Main: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Main did not return after ctx was cancelled")
	}

	if err := Main(context.Background(), []string{"--config", filepath.Join(dir, "nope.yaml")}, Build{}); err == nil {
		t.Fatal("a missing explicit config must fail")
	}
}

func TestLoopbackAlso(t *testing.T) {
	for addr, want := range map[string]string{
		"100.101.102.103:7420":     "127.0.0.1:7420",
		"[fd7a:115c:a1e0::1]:7420": "127.0.0.1:7420",
		"127.0.0.1:7420":           "",
		"[::1]:7420":               "",
	} {
		if got := loopbackAlso(addr, false); got != want {
			t.Errorf("loopbackAlso(%s) = %q, want %q", addr, got, want)
		}
	}
	if got := loopbackAlso("100.101.102.103:7420", true); got != "" {
		t.Errorf("unsafe: got %q", got)
	}
}
