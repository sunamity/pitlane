package store

import (
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

func snapSpec(sn *api.SnapshotSpec, scope string) api.ProjectSpec {
	return api.ProjectSpec{Project: "p", Image: "x:1", Snapshots: sn,
		Scopes: map[string]api.ScopeSpec{"e2e": {Command: "t", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}, Snapshots: scope}}}
}

func TestValidateSnapshots(t *testing.T) {
	ok := []api.ProjectSpec{
		snapSpec(nil, ""),
		snapSpec(&api.SnapshotSpec{}, api.SnapshotRead),
		snapSpec(&api.SnapshotSpec{Name: "e2e", TrustedRef: "release/1", EntryMax: "1GiB", Keep: 3, TTL: "48h"}, api.SnapshotWrite),
	}
	for _, s := range ok {
		if err := ValidateSpec(s); err != nil {
			t.Errorf("%+v: %v", s.Snapshots, err)
		}
	}
	bad := map[string]api.ProjectSpec{
		"needs the project's snapshots block": snapSpec(nil, api.SnapshotRead),
		"must be read or write":               snapSpec(&api.SnapshotSpec{}, "all"),
		"snapshots.name":                      snapSpec(&api.SnapshotSpec{Name: "e2e-x"}, ""),
		"snapshots.trusted_ref":               snapSpec(&api.SnapshotSpec{TrustedRef: "a b"}, ""),
		"snapshots.entry_max":                 snapSpec(&api.SnapshotSpec{EntryMax: "64GiB"}, ""),
		"snapshots.keep":                      snapSpec(&api.SnapshotSpec{Keep: 21}, ""),
		"snapshots.ttl":                       snapSpec(&api.SnapshotSpec{TTL: "10m"}, ""),
	}
	for want, s := range bad {
		if err := ValidateSpec(s); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

func TestSnapshotLimitsAndAccess(t *testing.T) {
	entryMax, keep, ttl, ok := SnapshotLimits(snapSpec(&api.SnapshotSpec{}, ""))
	if !ok || entryMax != 512<<20 || keep != 2 || ttl != 24*time.Hour {
		t.Fatalf("defaults: %d %d %s %v", entryMax, keep, ttl, ok)
	}
	if _, _, _, ok := SnapshotLimits(snapSpec(nil, "")); ok {
		t.Fatal("no block, no limits")
	}
	if r := TrustedRef(api.ProjectSpec{}); r != "main" {
		t.Fatal(r)
	}
	if r := TrustedRef(api.ProjectSpec{VCS: &api.VCSSpec{DefaultBranch: "trunk"}}); r != "trunk" {
		t.Fatal(r)
	}
	if r := TrustedRef(api.ProjectSpec{VCS: &api.VCSSpec{DefaultBranch: "trunk"}, Snapshots: &api.SnapshotSpec{TrustedRef: "stable"}}); r != "stable" {
		t.Fatal(r)
	}
	p := api.Project{Name: "p", Spec: snapSpec(&api.SnapshotSpec{Name: "e2e"}, api.SnapshotRead)}
	if a := SnapshotAccess(p, "e2e", SnapshotGrant{Write: true, Why: "x"}); a == nil || a.Write || a.Name != "e2e" {
		t.Fatalf("a read scope never writes: %+v", a)
	}
	p.Spec = snapSpec(&api.SnapshotSpec{}, api.SnapshotWrite)
	if a := SnapshotAccess(p, "e2e", SnapshotGrant{Write: true, Why: "commit on main"}); a == nil || !a.Write || a.Why != "commit on main" {
		t.Fatalf("write: %+v", a)
	}
	p.Spec = snapSpec(&api.SnapshotSpec{}, "")
	if a := SnapshotAccess(p, "e2e", SnapshotGrant{Write: true}); a != nil {
		t.Fatalf("no access: %+v", a)
	}
}
