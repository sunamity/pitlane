package server

import (
	"context"
	"testing"

	"github.com/sunamity/pitlane/internal/api"
)

// An operate token turns overflow off and on; the rest of the config, the sealed credential
// included, stays as stored. A read token may not.
func TestCloudPauseResume(t *testing.T) {
	h := newCloudHarness(t, api.CloudConfig{})
	op := h.token("phone", api.ScopeOperate)
	ro := h.token("viewer", api.ScopeRead)
	before, _ := h.srv.store.CloudConfig(context.Background(), api.DefaultOrg)

	h.fail("POST", "/v1/cloud/pause", ro, nil, api.CodeForbidden)

	var st api.CloudStatus
	h.call("POST", "/v1/cloud/pause", op, nil, &st)
	if st.Enabled {
		t.Fatalf("pause left overflow on: %+v", st)
	}
	after, _ := h.srv.store.CloudConfig(context.Background(), api.DefaultOrg)
	if after.Enabled || len(after.Providers) != 1 || after.Providers[0].Credential != before.Providers[0].Credential {
		t.Fatalf("pause changed more than the switch:\nbefore %+v\nafter  %+v", before, after)
	}
	h.call("POST", "/v1/cloud/pause", op, nil, &st) // already off: no error
	if st.Enabled {
		t.Fatal("a second pause turned it on")
	}

	h.call("POST", "/v1/cloud/resume", op, nil, &st)
	if !st.Enabled {
		t.Fatalf("resume left overflow off: %+v", st)
	}
	after, _ = h.srv.store.CloudConfig(context.Background(), api.DefaultOrg)
	if !after.Enabled || after.Providers[0].Credential != before.Providers[0].Credential {
		t.Fatalf("resume changed more than the switch: %+v", after)
	}

	var evs []api.Event
	h.call("GET", "/v1/events/list?types="+api.EvCloudConfigChanged, h.admin, nil, &evs)
	var actors []string
	for _, ev := range evs {
		actors = append(actors, ev.Actor)
	}
	if len(actors) < 3 || actors[len(actors)-1] != "phone" || actors[len(actors)-2] != "phone" {
		t.Fatalf("config change events by %v, want the last two by phone", actors)
	}
}

// Resume refuses a config with no provider to turn on.
func TestCloudResumeWithoutProvider(t *testing.T) {
	h := newHarness(t)
	op := h.token("phone", api.ScopeOperate)
	h.fail("POST", "/v1/cloud/resume", op, nil, api.CodeConflict)
	var st api.CloudStatus
	h.call("POST", "/v1/cloud/pause", op, nil, &st)
	if st.Enabled {
		t.Fatal("pause of an empty config turned overflow on")
	}
}
