package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
)

// A cloud worker booted from a project's prepared disk is warm for that project to the
// scheduler from its join on; one from the release image is not, nor is the VM of a prepared
// disk's build (it joins too) for the project it builds for.
func TestPreparedDiskWarm(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, err := Open(ctx, Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const org = api.DefaultOrg
	for _, w := range []api.CloudWorker{
		{Name: "vm-warm", Warm: "demo", Image: "warm-demo@v1"},
		{Name: "vm-release", Image: "img@v1"},
		{Name: "vm-bake", Warm: "demo", Bake: true},
	} {
		w.Provider, w.State, w.CreatedAt = "p", api.WorkerStarting, time.Now()
		if err := s.CreateCloudWorker(ctx, org, w, nil); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateWorkerInvite(ctx, org, "code-"+w.Name, time.Now().Add(time.Hour), w.Name); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Join(ctx, org, "code-"+w.Name, api.JoinRequest{Name: w.Name, Budget: api.Budget{CPUs: 4, Memory: "8GiB"},
			Platform: "linux/amd64", Version: "test"}, "tok-"+w.Name); err != nil {
			t.Fatal(err)
		}
	}
	var st *sched.State
	if err := s.tx(ctx, func(t *txn) error {
		st, _, _, err = t.schedState(ctx, org, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	warm := map[string]bool{}
	for _, m := range st.Machines {
		warm[m.Name] = m.Warm["demo"]
	}
	if len(warm) != 3 || !warm["vm-warm"] || warm["vm-release"] || warm["vm-bake"] {
		t.Fatalf("warm for demo: %v", warm)
	}
}
