package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// TestCloudSizeLimits: a cloud worker's machine has its size's class limits from the cloud config
// as it is now, with limits set on the machine over them.
func TestCloudSizeLimits(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, err := Open(ctx, Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const org = api.DefaultOrg
	config := func(n int) {
		t.Helper()
		c := api.CloudConfig{Providers: []api.CloudProvider{{Name: "p", Kind: "ubicloud",
			Sizes: []api.CloudSize{{Name: "big", Limits: map[string]int{"full": n}}, {Name: "small"}}}}}
		if _, err := s.PutCloudConfig(ctx, org, c, "admin", nil); err != nil {
			t.Fatal(err)
		}
	}
	config(2)
	for _, w := range []api.CloudWorker{{Name: "vm-big", Size: "big"}, {Name: "vm-small", Size: "small"}} {
		w.Provider, w.State, w.CreatedAt = "p", api.WorkerStarting, time.Now()
		if err := s.CreateCloudWorker(ctx, org, w, nil); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateWorkerInvite(ctx, org, "code-"+w.Name, time.Now().Add(time.Hour), w.Name); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Join(ctx, org, "code-"+w.Name, api.JoinRequest{Name: w.Name, Budget: api.Budget{CPUs: 16, Memory: "64GiB"},
			Platform: "linux/amd64", Version: "test"}, "tok-"+w.Name); err != nil {
			t.Fatal(err)
		}
	}
	limits := func() map[string]map[string]int {
		t.Helper()
		ms, err := s.Machines(ctx, org)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]int{}
		for _, m := range ms {
			out[m.Name] = m.ClassLimits
		}
		return out
	}
	if got := limits(); got["vm-big"]["full"] != 2 || got["vm-small"] != nil {
		t.Fatalf("size limits: %v", got)
	}
	// A limit set on the machine wins over its size's.
	m, err := s.SetMachineLimits(ctx, org, "vm-big", map[string]int{"full": 1}, "admin")
	if err != nil || m.ClassLimits["full"] != 1 || m.LimitsOverride["full"] != 1 {
		t.Fatalf("override: %+v %v", m, err)
	}
	// Removed, the size's applies again, as the config is now: a change reaches running workers.
	config(3)
	if _, err := s.SetMachineLimits(ctx, org, "vm-big", map[string]int{"full": -1}, "admin"); err != nil {
		t.Fatal(err)
	}
	if got := limits(); got["vm-big"]["full"] != 3 {
		t.Fatalf("after the config change: %v", got)
	}
}
