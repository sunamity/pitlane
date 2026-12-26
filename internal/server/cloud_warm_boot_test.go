package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// warm_boot is off by default and when the stored config has no such key (as every config
// stored before it): a worker boots from the release image though a ready prepared disk is
// there, and pitlane cloud says why. On, new workers boot from that disk; the setting survives
// a restart; off again, only workers started after the change boot from the release image, and
// one already booted from the disk is left as it is.
func TestCloudWarmBootSwitch(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	h.releaseServer()
	h.bakeWhileOff()
	v := prepared("demo", warmVersion(warmRelease, 1), true)
	h.seedWarm("demo", v)

	// The stored config has no warm_boot key, as one saved before the setting.
	body, err := h.srv.store.CloudConfig(context.Background(), api.DefaultOrg)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(body); strings.Contains(string(raw), "warm_boot") {
		t.Fatalf("an off warm_boot is stored: %s", raw)
	}

	// started submits n jobs and returns the workers the next pass starts for them.
	started := func(n int) []api.CloudWorker {
		t.Helper()
		h.clk.Add(4 * time.Minute) // past the cooldown after the last start
		before := map[string]bool{}
		for _, w := range live(h.tick()) {
			before[w.Name] = true
		}
		h.submitTo("demo", n, true)
		var out []api.CloudWorker
		for _, w := range live(h.tick()) {
			if !before[w.Name] {
				out = append(out, w)
			}
		}
		if len(out) == 0 {
			t.Fatalf("no worker started for %d jobs", n)
		}
		return out
	}
	w1 := started(1)[0]
	if w1.Image != relImage || w1.Warm != "" {
		t.Fatalf("warm_boot off, the worker booted from %q (warm %q)", w1.Image, w1.Warm)
	}
	h.clk.Add(warmListTTL) // the loop's next listing, which warm_boot does not stop
	st := h.tick()
	if p := st.Providers[0]; p.WarmBoot || len(p.Warm) != 1 || len(p.Warm[0].Versions) != 1 {
		t.Fatalf("status with warm_boot off: %+v", p)
	}

	// On, after a restart: the next worker boots from the disk. w1 goes first, so one is needed.
	h.call("POST", "/v1/cloud/workers/remove", h.admin, api.CloudRemoveRequest{Name: w1.Name, Force: true}, &api.CloudStatus{})
	h.setWarmBoot(true)
	h.restartCloud()       // what the loop holds in memory goes; the config is stored
	var w2 api.CloudWorker // the worker for w1's job, which went back to the queue
	for _, w := range live(h.tick()) {
		if w.Name != w1.Name {
			w2 = w
		}
	}
	if w2.Image != v.Ref || w2.Warm != "demo" {
		t.Fatalf("warm_boot on, after a restart: %+v", w2)
	}
	h.call("GET", "/v1/cloud", h.admin, nil, &st)
	if !st.Providers[0].WarmBoot {
		t.Fatalf("status with warm_boot on: %+v", st.Providers[0])
	}

	// Off again: new workers boot from the release image; w2 is left as it is.
	h.setWarmBoot(false)
	for _, w := range started(8) {
		if w.Image != relImage || w.Warm != "" {
			t.Fatalf("warm_boot off again, a new worker: %+v", w)
		}
	}
	i := slices.IndexFunc(live(h.tick()), func(w api.CloudWorker) bool { return w.Name == w2.Name })
	if i < 0 {
		t.Fatal("the worker booted from the disk was removed when warm_boot went off")
	}
	if w := live(h.tick())[i]; w.Image != v.Ref || w.Warm != "demo" {
		t.Fatalf("the worker booted from the disk was changed: %+v", w)
	}
}
