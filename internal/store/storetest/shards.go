package storetest

import (
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func (e *env) shardedProject() {
	e.t.Helper()
	spec := demoSpec()
	spec.Scopes["split"] = api.ScopeSpec{Command: "make split", Cost: api.Cost{CPUs: 4, Memory: "8GiB"}, Shards: 3,
		ShardCost: &api.Cost{CPUs: 1, Memory: "2GiB"}}
	_, err := e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	e.must(err)
}

func (e *env) group(id string) api.Group {
	e.t.Helper()
	g, err := e.s.Group(e.ctx, org, id)
	e.must(err)
	return g
}

func shards(n int) sub { return func(s *store.Submission) { s.Request.Shards = n } }

func (e *env) submitGroup(scope string, opts ...sub) api.Group {
	e.t.Helper()
	res, err := e.submitErr(scope, opts...)
	e.must(err)
	if res.Group == nil {
		e.t.Fatalf("not a group: %+v", res)
	}
	return *res.Group
}

// A sharded scope learns a profile of its own per shard count, apart from the scope's plain
// runs; shard jobs are scheduled at their shard cost, lowered by what was learned.
func testShardProfiles(t *testing.T, e *env) {
	e.shardedProject()
	e.settings(func(s *api.Settings) { s.ProfileWindow = 20 })
	m := e.join("m", 8, "32GiB")
	for range 3 {
		g := e.submitGroup("split")
		for range g.Jobs {
			e.run(m, api.StatePassed, usage(gib/2, 0.25, time.Minute))
		}
		if got := e.group(g.ID); got.State != api.StatePassed {
			t.Fatalf("group: %+v", got)
		}
	}
	plain := e.submit("split", shards(1))
	if plain.Group != "" || plain.Spec.Cost.CPUs != 4 || plain.Spec.Env[api.EnvShards] != "" {
		t.Fatalf("shards 1 is a plain job: %+v", plain)
	}
	e.run(m, api.StatePassed, usage(gib, 2, time.Minute))

	ps, err := e.s.Profiles(e.ctx, org, "demo")
	e.must(err)
	var sharded, whole *api.Profile
	for i, p := range ps {
		if p.Scope != "split" {
			continue
		}
		if p.Shards == 3 {
			sharded = &ps[i]
		} else if p.Shards == 0 {
			whole = &ps[i]
		}
	}
	if sharded == nil || whole == nil {
		t.Fatalf("one profile per kind of run: %+v", ps)
	}
	if !sharded.Active || sharded.Estimate.Samples != 9 || sharded.Declared != (api.Resources{CPUs: 1, Memory: 2 * gib}) || sharded.SchedCost.CPUs >= 1 {
		t.Fatalf("shard profile: %+v", sharded)
	}
	if whole.Active || whole.Estimate.Samples != 1 || whole.Declared.CPUs != 4 {
		t.Fatalf("plain profile: %+v", whole)
	}

	g := e.submitGroup("split")
	if got := e.shown(g.Jobs[0].ID); got.Estimate == nil || got.Estimate.Samples != 9 || got.SchedCost == nil || got.SchedCost.CPUs >= 1 {
		t.Fatalf("a shard is scheduled at the learned shard cost: %+v %+v", got.Estimate, got.SchedCost)
	}
}

// Retention removes a group with its shards once every shard ended before the cutoff, and
// keeps one that still has a shard queued, with all of its shards.
func testShardPurge(t *testing.T, e *env) {
	e.shardedProject()
	m := e.join("m", 8, "32GiB")
	old := e.submitGroup("split", requestID("r-old"))
	for range old.Jobs {
		e.run(m, api.StatePassed, usage(gib, 1, time.Minute))
	}
	half := e.submitGroup("split")
	e.run(m, api.StatePassed, usage(gib, 1, time.Minute))
	e.clock.Advance(40 * 24 * time.Hour)
	fresh := e.submitGroup("split")
	_, err := e.s.CancelGroup(e.ctx, org, fresh.ID, "", "alice", true)
	e.must(err)

	n, err := e.s.Purge(e.ctx, org, e.clock.Now().Add(-30*24*time.Hour))
	e.must(err)
	if n != 3 {
		t.Fatalf("purged %d jobs, want the old group's three", n)
	}
	if _, err := e.s.Group(e.ctx, org, old.ID); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("old group kept: %v", err)
	}
	for _, id := range []string{half.ID, fresh.ID} {
		if g := e.group(id); len(g.Jobs) != 3 {
			t.Fatalf("group %s lost shards: %+v", id, g)
		}
	}
	again, err := e.submitErr("split", requestID("r-old"))
	e.must(err)
	if again.Group == nil || again.Group.ID == old.ID {
		t.Fatalf("a request id of a purged group is free: %+v", again)
	}
}
