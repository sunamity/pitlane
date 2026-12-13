package agent

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// upgradeAgent is an agent whose binary is a file in a temp dir, talking to a server that
// serves a signed release of one binary (a script that prints its version).
func upgradeAgent(t *testing.T, says string, tamper bool) (*Agent, string) {
	t.Helper()
	dir := t.TempDir()
	file := api.BinaryFile(runtime.GOOS, runtime.GOARCH)
	script := []byte("#!/bin/sh\necho pitlane " + says + " " + runtime.GOOS + "/" + runtime.GOARCH + "\n")
	pub := testRelease(t, dir, map[string][]byte{file: script})
	if tamper {
		os.WriteFile(filepath.Join(dir, file), []byte("#!/bin/sh\necho evil\n"), 0o644)
	}
	srv := httptest.NewServer(http.StripPrefix("/dl/", http.FileServer(http.Dir(dir))))
	t.Cleanup(srv.Close)
	exe := filepath.Join(t.TempDir(), "pitlane")
	os.WriteFile(exe, []byte("old binary"), 0o755)
	a := &Agent{cfg: &Config{Server: srv.URL, WorkDir: t.TempDir()}, mc: newMachineClient(srv.URL, "token"), releaseKey: pub,
		exe: exe, logger: log.New(io.Discard, "", 0), running: map[string]*runningJob{}, wake: make(chan struct{}, 1)}
	return a, exe
}

func TestInstallRelease(t *testing.T) {
	a, exe := upgradeAgent(t, "v1.2.0", false)
	got, err := a.installRelease(context.Background(), "v1.2.0")
	if err != nil || got != exe {
		t.Fatalf("install: %q %v", got, err)
	}
	if b, _ := os.ReadFile(exe); !strings.Contains(string(b), "echo pitlane v1.2.0") {
		t.Fatalf("binary: %q", b)
	}
	if ents, _ := os.ReadDir(filepath.Dir(exe)); len(ents) != 1 {
		t.Fatalf("left behind: %v", ents)
	}

	for name, tc := range map[string]struct {
		says   string
		tamper bool
		want   string
	}{
		"another version": {"v1.1.0", false, "VERSION disagree"},
		"tampered":        {"v1.2.0", true, "does not match"},
	} {
		a, exe := upgradeAgent(t, tc.says, tc.tamper)
		if _, err := a.installRelease(context.Background(), "v1.2.0"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", name, err)
		}
		if b, _ := os.ReadFile(exe); string(b) != "old binary" {
			t.Fatalf("%s: the binary changed: %q", name, b)
		}
		if ents, _ := os.ReadDir(filepath.Dir(exe)); len(ents) != 1 {
			t.Fatalf("%s: left behind: %v", name, ents)
		}
	}
}

func TestUpgradeDrainsThenRestarts(t *testing.T) {
	oldVersion, oldSettle, oldCheck := Version, upgradeSettle, upgradeCheck
	Version, upgradeSettle, upgradeCheck = "v1.0.0", 0, 10*time.Millisecond
	t.Cleanup(func() { Version, upgradeSettle, upgradeCheck = oldVersion, oldSettle, oldCheck })

	a, exe := upgradeAgent(t, "v1.2.0", false)
	stopped := make(chan struct{})
	a.stopRun = func() { close(stopped) }
	a.running["j1"] = &runningJob{}
	ctx := context.Background()

	a.learnUpgrade(ctx, &api.AgentUpgrade{Version: "v0.9.0"}) // older: ignored
	if a.upgradeStatus() != nil {
		t.Fatalf("an older version started an upgrade: %+v", a.upgradeStatus())
	}
	a.learnUpgrade(ctx, &api.AgentUpgrade{Version: "v1.2.0"})
	if u := a.upgradeStatus(); u == nil || u.State != api.UpgradeDraining {
		t.Fatalf("status: %+v", u)
	}
	select {
	case <-stopped:
		t.Fatal("restarted while a job runs")
	case <-time.After(100 * time.Millisecond):
	}
	a.mu.Lock()
	delete(a.running, "j1")
	a.mu.Unlock()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatalf("no restart; status %+v", a.upgradeStatus())
	}
	if a.Reexec() != exe {
		t.Fatalf("reexec %q", a.Reexec())
	}
}

func TestUpgradeFailureResumes(t *testing.T) {
	oldVersion, oldSettle := Version, upgradeSettle
	Version, upgradeSettle = "v1.0.0", 0
	t.Cleanup(func() { Version, upgradeSettle = oldVersion, oldSettle })

	a, exe := upgradeAgent(t, "v1.1.0", false) // the server's binary is not what VERSION says
	a.stopRun = func() { t.Error("restarted after a failed upgrade") }
	a.learnUpgrade(context.Background(), &api.AgentUpgrade{Version: "v1.2.0"})
	deadline := time.Now().Add(10 * time.Second)
	for a.upgradeStatus().State != api.UpgradeFailed {
		if time.Now().After(deadline) {
			t.Fatalf("status: %+v", a.upgradeStatus())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if u := a.upgradeStatus(); !strings.Contains(u.Error, "VERSION disagree") || a.Reexec() != "" {
		t.Fatalf("status %+v reexec %q", u, a.Reexec())
	}
	if b, _ := os.ReadFile(exe); string(b) != "old binary" {
		t.Fatalf("binary: %q", b)
	}
	// It takes jobs again, and does not try the same version again right away.
	a.mu.Lock()
	draining := a.upgrade != nil && a.upgrade.State != api.UpgradeFailed
	a.mu.Unlock()
	a.learnUpgrade(context.Background(), &api.AgentUpgrade{Version: "v1.2.0"})
	if draining || a.upgradeStatus().State != api.UpgradeFailed {
		t.Fatalf("after failure: draining %v status %+v", draining, a.upgradeStatus())
	}
}
