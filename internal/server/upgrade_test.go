package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// stats reports a machine's host with its agent's version and upgrade; it returns the upgrade
// the server asks for (nil when none).
func (h *harness) stats(tok, version string, up *api.UpgradeStatus) *api.AgentUpgrade {
	h.t.Helper()
	resp, data := h.do("POST", "/v1/machine/stats", tok, api.HostStats{CPUs: 4, AgentVersion: version, Upgrade: up})
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	var r api.StatsReply
	if resp.StatusCode != http.StatusOK || json.Unmarshal(data, &r) != nil {
		h.t.Fatalf("stats: %d %s", resp.StatusCode, data)
	}
	return r.Upgrade
}

func (h *harness) upgradeOf(name string) *api.MachineUpgrade {
	h.t.Helper()
	var ms []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	for _, m := range ms {
		if m.Name == name {
			if m.Host != nil && (m.Host.AgentVersion != "" || m.Host.Upgrade != nil) {
				h.t.Fatalf("the agent's fields leaked into host: %+v", m.Host)
			}
			return m.Upgrade
		}
	}
	h.t.Fatalf("no machine %s", name)
	return nil
}

func TestRollingUpgrade(t *testing.T) {
	clock := &fakeClock{now: time.Now()}
	h := newHarnessAt(t, clock.Now)
	m1, t1 := h.joinMachine("m1")
	m2, t2 := h.joinMachine("m2")
	m3, t3 := h.joinMachine("m3")

	// No release version known: nothing to upgrade to.
	if u := h.stats(t1, "v1.0.0", nil); u != nil {
		t.Fatalf("without VERSION: %+v", u)
	}
	dir := h.srv.opts.DownloadsDir
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, api.VersionFile), []byte("v1.2.0\n"), 0o644)

	// Not before the server itself runs the release.
	h.srv.opts.Version = "v1.1.0"
	if u := h.stats(t1, "v1.0.0", nil); u != nil {
		t.Fatalf("ahead of the server: %+v", u)
	}
	h.srv.opts.Version = "v1.2.0+abc"

	// One machine at a time: m1 drains; m2 waits and keeps taking jobs.
	if u := h.stats(t1, "v1.0.0", nil); u == nil || u.Version != "v1.2.0" {
		t.Fatalf("m1: %+v", u)
	}
	if u := h.stats(t2, "v1.1.0", nil); u != nil {
		t.Fatalf("m2 upgrades alongside m1: %+v", u)
	}
	if u := h.upgradeOf(m2); u == nil || u.State != api.UpgradeWaiting {
		t.Fatalf("m2 state: %+v", u)
	}
	// Up to date, newer, or a development build of the same release: nothing to do.
	for _, v := range []string{"v1.2.0", "v1.3.0", "v1.2.0+abc123", "dev"} {
		if u := h.stats(t3, v, nil); u != nil {
			t.Fatalf("m3 on %s: %+v", v, u)
		}
	}
	if u := h.upgradeOf(m1); u == nil || u.State != api.UpgradeDownloading {
		t.Fatalf("m1 state: %+v", u)
	}
	// m1 keeps its slot while it reports progress; once it runs v1.2.0, m2 goes.
	if u := h.stats(t1, "v1.0.0", &api.UpgradeStatus{Version: "v1.2.0", State: api.UpgradeInstalling}); u == nil {
		t.Fatal("m1 lost its slot while installing")
	}
	if u := h.upgradeOf(m1); u == nil || u.State != api.UpgradeInstalling {
		t.Fatalf("m1 state: %+v", u)
	}
	if u := h.stats(t2, "v1.1.0", nil); u != nil {
		t.Fatalf("m2 while m1 installs: %+v", u)
	}
	// A machine that installed holds its turn even when it stops reporting: a release that
	// does not start halts the rollout at the first machine.
	clock.Add(upgradeStale * 2)
	if u := h.stats(t2, "v1.1.0", nil); u != nil {
		t.Fatalf("m2 while m1 is silent after installing: %+v", u)
	}
	if u := h.stats(t1, "v1.2.0", nil); u != nil || h.upgradeOf(m1) != nil {
		t.Fatalf("m1 after its upgrade: %+v", u)
	}
	if u := h.stats(t2, "v1.1.0", nil); u == nil {
		t.Fatal("m2 not upgraded once m1 was done")
	}

	// A failure frees the slot and is not asked again (for an hour).
	if u := h.stats(t2, "v1.1.0", &api.UpgradeStatus{Version: "v1.2.0", State: api.UpgradeFailed, Error: "cannot write"}); u != nil {
		t.Fatalf("m2 after failing: %+v", u)
	}
	if u := h.upgradeOf(m2); u == nil || u.State != api.UpgradeFailed || u.Error != "cannot write" {
		t.Fatalf("m2 state: %+v", u)
	}

	// agent_upgrades off: no new upgrades.
	var set api.Settings
	h.call("GET", "/v1/settings", h.admin, nil, &set)
	if set.AgentUpgrades != "on" || set.UpgradeParallel != 1 {
		t.Fatalf("defaults: %q %d", set.AgentUpgrades, set.UpgradeParallel)
	}
	clock.Add(api.UpgradeRetry)
	if u := h.stats(t3, "v1.0.0", nil); u == nil {
		t.Fatal("m3 not upgraded")
	}
	set.AgentUpgrades = "off"
	h.call("PUT", "/v1/settings", h.admin, set, &set)
	// Turning it off cancels an upgrade still downloading or draining, and starts none.
	if u := h.stats(t3, "v1.0.0", &api.UpgradeStatus{Version: "v1.2.0", State: api.UpgradeDraining}); u != nil {
		t.Fatalf("m3 draining with agent_upgrades off: %+v", u)
	}
	if u := h.upgradeOf(m3); u == nil || u.State != api.UpgradeWaiting {
		t.Fatalf("m3 state: %+v", u)
	}
	if u := h.stats(t2, "v1.1.0", nil); u != nil {
		t.Fatalf("with agent_upgrades off: %+v", u)
	}
	h.fail("PUT", "/v1/settings", h.admin, api.Settings{AgentUpgrades: "sometimes"}, api.CodeBadRequest)
}

// The owner's pause or schedule the agent reports shows on the machine's host.
func TestOwnerAvailabilityShown(t *testing.T) {
	h := newHarness(t)
	name, tok := h.joinMachine("pc")
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	h.do("POST", "/v1/machine/stats", tok, api.HostStats{CPUs: 4, Availability: &api.Availability{State: "off_schedule", Until: &until}})
	var ms []api.Machine
	h.call("GET", "/v1/machines", h.admin, nil, &ms)
	for _, m := range ms {
		if m.Name == name && (m.Host == nil || m.Host.Availability == nil || m.Host.Availability.State != "off_schedule" || !m.Host.Availability.Until.Equal(until)) {
			t.Fatalf("host: %+v", m.Host)
		}
	}
}
