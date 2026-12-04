package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

func TestProfilesEndpoint(t *testing.T) {
	h := newHarness(t)
	dev := h.token("dev", api.ScopeSubmit)
	var ps []api.Profile
	h.call("GET", "/v1/profiles?project=demo", dev, nil, &ps)
	if ps == nil || len(ps) != 0 {
		t.Fatalf("profiles: %#v", ps)
	}
	var doc api.Doctor
	h.call("GET", "/v1/doctor", dev, nil, &doc)
	found := false
	for _, c := range doc.Checks {
		if c.Name == "costs" {
			found = c.OK && !c.Warn
		}
	}
	if !found {
		t.Fatalf("doctor costs check: %+v", doc.Checks)
	}
}

func TestCostCheck(t *testing.T) {
	ok := api.Profile{Project: "demo", Scope: "unit", Declared: api.Resources{CPUs: 2, Memory: 4 << 30},
		Estimate: api.Estimate{CPUs: 1.5, Memory: 3 << 30, Samples: 5}}
	padded := api.Profile{Project: "demo", Scope: "full", Declared: api.Resources{CPUs: 8, Memory: 32 << 30},
		Estimate: api.Estimate{CPUs: 1, Memory: 4 << 30, Samples: 5}}
	young := padded
	young.Scope, young.Estimate.Samples = "new", 2
	if c := costCheck([]api.Profile{ok, young}); !c.OK || c.Warn {
		t.Fatalf("no warning: %+v", c)
	}
	c := costCheck([]api.Profile{ok, padded, padded})
	if !c.OK || !c.Warn || c.Next != "lower cost in project config" || !strings.Contains(c.Detail, "demo/full declares 8 cpus") ||
		!strings.Contains(c.Detail, "1 more") {
		t.Fatalf("warning: %+v", c)
	}
}

// A claim that holds a job back names a recheck time; the long poll checks again then even if
// nothing changes.
func TestPollRecheck(t *testing.T) {
	h := newHarness(t)
	calls := 0
	start := time.Now()
	err := h.srv.pollUntil(context.Background(), 5*time.Second, func() (bool, time.Time, error) {
		calls++
		return calls == 2, time.Now().Add(50 * time.Millisecond), nil
	})
	if err != nil || calls != 2 || time.Since(start) > 2*time.Second {
		t.Fatalf("calls %d after %s: %v", calls, time.Since(start), err)
	}
}
