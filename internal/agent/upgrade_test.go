package agent

import (
	"context"
	"encoding/json"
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
// serves a signed release of one binary (a script that prints its version). The channel gets
// the upgrade states the agent reports.
func upgradeAgent(t *testing.T, says string, tamper bool) (*Agent, string, chan string) {
	t.Helper()
	dir := t.TempDir()
	file := api.BinaryFile(runtime.GOOS, runtime.GOARCH)
	script := []byte("#!/bin/sh\necho pitlane " + says + " " + runtime.GOOS + "/" + runtime.GOARCH + "\n")
	pub := testRelease(t, dir, map[string][]byte{file: script})
	if tamper {
		os.WriteFile(filepath.Join(dir, file), []byte("#!/bin/sh\necho evil\n"), 0o644)
	}
	reported := make(chan string, 16)
	mux := http.NewServeMux()
	mux.Handle("/dl/", http.StripPrefix("/dl/", http.FileServer(http.Dir(dir))))
	mux.HandleFunc("/v1/machine/stats", func(w http.ResponseWriter, r *http.Request) {
		var h api.HostStats
		json.NewDecoder(r.Body).Decode(&h)
		if h.Upgrade != nil {
			reported <- h.Upgrade.State
		}
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	exe := filepath.Join(t.TempDir(), "pitlane")
	os.WriteFile(exe, []byte("old binary"), 0o755)
	a := &Agent{cfg: &Config{Server: srv.URL, WorkDir: t.TempDir()}, mc: newMachineClient(srv.URL, "token", ""), releaseKey: pub,
		exe: exe, logger: log.New(io.Discard, "", 0), running: map[string]*runningJob{}, wake: make(chan struct{}, 1)}
	return a, exe, reported
}

func onlyExe(t *testing.T, name, exe string) {
	t.Helper()
	if ents, _ := os.ReadDir(filepath.Dir(exe)); len(ents) != 1 {
		t.Fatalf("%s: left behind: %v", name, ents)
	}
}

func TestStageRelease(t *testing.T) {
	a, exe, _ := upgradeAgent(t, "v1.2.0", false)
	gotExe, staged, err := a.stageRelease(context.Background(), "v1.2.0")
	if err != nil || gotExe != exe {
		t.Fatalf("stage: %q %v", gotExe, err)
	}
	if b, _ := os.ReadFile(staged); !strings.Contains(string(b), "echo pitlane v1.2.0") {
		t.Fatalf("staged: %q", b)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old binary" {
		t.Fatalf("staging replaced the binary: %q", b)
	}

	for name, tc := range map[string]struct {
		says   string
		tamper bool
		want   string
	}{
		"another version": {"v1.1.0", false, "VERSION disagree"},
		"tampered":        {"v1.2.0", true, "does not match"},
	} {
		a, exe, _ := upgradeAgent(t, tc.says, tc.tamper)
		_, staged, err := a.stageRelease(context.Background(), "v1.2.0")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", name, err)
		}
		os.Remove(staged) // runUpgrade's job
		if b, _ := os.ReadFile(exe); string(b) != "old binary" {
			t.Fatalf("%s: the binary changed: %q", name, b)
		}
		onlyExe(t, name, exe)
	}
}

func TestUpgradeDrainsThenRestarts(t *testing.T) {
	oldVersion, oldCheck := Version, upgradeCheck
	Version, upgradeCheck = "v1.0.0", 10*time.Millisecond
	t.Cleanup(func() { Version, upgradeCheck = oldVersion, oldCheck })

	a, exe, reported := upgradeAgent(t, "v1.2.0", false)
	stopped := make(chan struct{})
	a.stopRun = func() { close(stopped) }
	a.running["j1"] = &runningJob{}
	ctx := context.Background()

	a.learnUpgrade(ctx, &api.AgentUpgrade{Version: "v0.9.0"}) // older: ignored
	if a.upgradeStatus() != nil {
		t.Fatalf("an older version started an upgrade: %+v", a.upgradeStatus())
	}
	a.learnUpgrade(ctx, &api.AgentUpgrade{Version: "v1.2.0"})
	if u := a.upgradeStatus(); u == nil || u.State != api.UpgradeDownloading {
		t.Fatalf("status: %+v", u)
	}
	// Once downloaded it drains: no new lease polls; a poll already open holds the restart.
	waitState(t, a, api.UpgradeDraining)
	if a.beginLease() {
		t.Fatal("a lease poll opened while draining")
	}
	a.mu.Lock()
	a.leasing = true
	delete(a.running, "j1")
	a.mu.Unlock()
	select {
	case <-stopped:
		t.Fatal("restarted while a lease poll was open")
	case <-time.After(100 * time.Millisecond):
	}
	a.endLease()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatalf("no restart; status %+v", a.upgradeStatus())
	}
	a.upDone.Wait()
	if a.Reexec() != exe {
		t.Fatalf("reexec %q", a.Reexec())
	}
	if b, _ := os.ReadFile(exe); !strings.Contains(string(b), "echo pitlane v1.2.0") {
		t.Fatalf("binary: %q", b)
	}
	onlyExe(t, "installed", exe)
	select {
	case st := <-reported:
		if st != api.UpgradeInstalling {
			t.Fatalf("reported %q", st)
		}
	default:
		t.Fatal("the server was not told before the swap")
	}
}

func TestUpgradeCancelledWhileDraining(t *testing.T) {
	oldVersion, oldCheck := Version, upgradeCheck
	Version, upgradeCheck = "v1.0.0", 10*time.Millisecond
	t.Cleanup(func() { Version, upgradeCheck = oldVersion, oldCheck })

	a, exe, _ := upgradeAgent(t, "v1.2.0", false)
	a.stopRun = func() { t.Error("restarted after a cancelled upgrade") }
	a.running["j1"] = &runningJob{}
	ctx := context.Background()
	a.learnUpgrade(ctx, &api.AgentUpgrade{Version: "v1.2.0"})
	waitState(t, a, api.UpgradeDraining)
	a.learnUpgrade(ctx, nil) // agent_upgrades turned off
	a.upDone.Wait()
	if u := a.upgradeStatus(); u != nil || !a.beginLease() {
		t.Fatalf("after cancel: %+v", u)
	}
	a.endLease()
	a.mu.Lock()
	delete(a.running, "j1")
	a.mu.Unlock()
	if b, _ := os.ReadFile(exe); string(b) != "old binary" || a.Reexec() != "" {
		t.Fatalf("binary %q reexec %q", b, a.Reexec())
	}
	onlyExe(t, "cancelled", exe)
}

func waitState(t *testing.T, a *Agent, state string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if u := a.upgradeStatus(); u != nil && u.State == state {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %s: %+v", state, a.upgradeStatus())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestUpgradeFailureResumes(t *testing.T) {
	oldVersion := Version
	Version = "v1.0.0"
	t.Cleanup(func() { Version = oldVersion })

	a, exe, _ := upgradeAgent(t, "v1.1.0", false) // the server's binary is not what VERSION says
	a.stopRun = func() { t.Error("restarted after a failed upgrade") }
	a.running["j1"] = &runningJob{}
	a.learnUpgrade(context.Background(), &api.AgentUpgrade{Version: "v1.2.0"})
	waitState(t, a, api.UpgradeFailed)
	if u := a.upgradeStatus(); !strings.Contains(u.Error, "VERSION disagree") || a.Reexec() != "" {
		t.Fatalf("status %+v reexec %q", u, a.Reexec())
	}
	if b, _ := os.ReadFile(exe); string(b) != "old binary" {
		t.Fatalf("binary: %q", b)
	}
	a.upDone.Wait()
	onlyExe(t, "failed", exe)
	// It never stopped taking jobs, and does not try the same version again right away.
	a.learnUpgrade(context.Background(), &api.AgentUpgrade{Version: "v1.2.0"})
	if a.upgradeStatus().State != api.UpgradeFailed || !a.beginLease() {
		t.Fatalf("after failure: status %+v", a.upgradeStatus())
	}
}
