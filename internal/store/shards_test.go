package store

import (
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

func TestValidateShards(t *testing.T) {
	ok := validSpec()
	ok.Scopes["unit"] = api.ScopeSpec{Command: "make test", Cost: api.Cost{CPUs: 4, Memory: "8GiB", Class: "heavy"}, Shards: 4,
		ShardCost: &api.Cost{CPUs: 2, Memory: "3GiB"}}
	if err := ValidateSpec(ok); err != nil {
		t.Fatalf("valid shards rejected: %v", err)
	}
	for name, sc := range map[string]api.ScopeSpec{
		"shards 1":           {Shards: 1},
		"shards 99":          {Shards: api.MaxShards + 1},
		"shard_cost.cpus":    {Shards: 2, ShardCost: &api.Cost{Memory: "1GiB"}},
		"shard_cost.memory":  {Shards: 2, ShardCost: &api.Cost{CPUs: 1, Memory: "lots"}},
		"shard_cost.class":   {Shards: 2, ShardCost: &api.Cost{CPUs: 1, Memory: "1GiB", Class: "x"}},
		"shards -2":          {Shards: -2},
		"shard_cost no size": {ShardCost: &api.Cost{CPUs: 1}},
	} {
		s := validSpec()
		sc.Command, sc.Cost.CPUs, sc.Cost.Memory = "make", 1, "1GiB"
		s.Scopes["unit"] = sc
		err := ValidateSpec(s)
		if !api.IsCode(err, api.CodeInvalidSpec) {
			t.Errorf("%s: want invalid_spec, got %v", name, err)
		}
	}
}

func TestShardCount(t *testing.T) {
	for _, c := range []struct {
		scope, req, want int
		err              bool
	}{
		{0, 0, 0, false}, {4, 0, 4, false}, {4, 2, 2, false}, {4, 4, 4, false}, {4, 1, 1, false}, {4, 5, 0, true},
		{0, 8, 8, false}, {0, api.MaxShards, api.MaxShards, false}, {0, api.MaxShards + 1, 0, true}, {0, -1, 0, true},
	} {
		got, err := ShardCount(api.ScopeSpec{Shards: c.scope}, c.req)
		if (err != nil) != c.err || got != c.want || err != nil && !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("scope %d request %d: %d %v, want %d (error %v)", c.scope, c.req, got, err, c.want, c.err)
		}
	}
}

func TestApplyShard(t *testing.T) {
	spec := api.JobSpec{Env: map[string]string{"A": "1", api.EnvShard: "forged"}, Cost: api.Cost{CPUs: 8, Memory: "8GiB", Class: "heavy"}}
	sc := api.ScopeSpec{Shards: 4, ShardCost: &api.Cost{CPUs: 2, Memory: "3GiB"}}
	a, b := spec, spec
	ApplyShard(&a, sc, 1, 4)
	ApplyShard(&b, api.ScopeSpec{}, 4, 4)
	if a.Env[api.EnvShard] != "1" || a.Env[api.EnvShards] != "4" || a.Env["A"] != "1" || a.Cost != (api.Cost{CPUs: 2, Memory: "3GiB", Class: "heavy"}) {
		t.Fatalf("shard 1: %+v", a)
	}
	if b.Env[api.EnvShard] != "4" || b.Cost.CPUs != 8 || spec.Env[api.EnvShard] != "forged" {
		t.Fatalf("shard 4 keeps the scope's cost and the original env: %+v %+v", b, spec.Env)
	}
	var none api.JobSpec
	ApplyShard(&none, sc, 2, 3)
	if none.Env[api.EnvShards] != "3" {
		t.Fatalf("nil env: %+v", none)
	}
}

func TestShardKeys(t *testing.T) {
	if ShardProfileKey("demo/full", 4) != "demo/full#4" || ShardProfileKey("demo/full", 1) != "demo/full" || ShardProfileKey("demo/run/ab12", 2) != "demo/run/ab12#2" {
		t.Fatal("ShardProfileKey")
	}
	if GroupDedupeKey("p/s/c", 4) != "p/s/c/shards:4" || GroupDedupeKey("", 4) != "" {
		t.Fatal("GroupDedupeKey")
	}
}

func TestResolveShardedScopeKeepsDedupeKey(t *testing.T) {
	p := api.Project{Name: "demo", Spec: api.ProjectSpec{Image: "i:1", Scopes: map[string]api.ScopeSpec{
		"full": {Command: "make", Shards: 2, Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}}
	spec, key, err := Resolve(p, api.SubmitRequest{Project: "demo", Scope: "full", Commit: strings.Repeat("a", 40)}, ImageInputs{})
	if err != nil || spec.Env[api.EnvShard] != "" || key == "" {
		t.Fatalf("Resolve builds the unsharded spec: %+v %q %v", spec, key, err)
	}
}

func TestCollapseGroups(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(m int) *time.Time { t := t0.Add(time.Duration(m) * time.Minute); return &t }
	job := func(id string, seq int64, group string, shard int, state string, start, end *time.Time) api.Job {
		return api.Job{ID: id, Seq: seq, Group: group, Shard: shard, Shards: 2, State: state, StartedAt: start, FinishedAt: end, CreatedAt: t0, Machine: "m"}
	}
	plain := api.Job{ID: "jplain", Seq: 9, State: api.StatePassed}
	jobs := []api.Job{
		job("j4", 8, "g1", 2, api.StateFailed, at(1), at(5)),
		plain,
		job("j3", 7, "g1", 1, api.StatePassed, at(0), at(4)),
		job("j2", 3, "g1", 2, api.StateFailed, at(1), at(2)), // an older attempt of shard 2
		job("j1", 2, "g2", 1, api.StateRunning, at(1), nil),
		job("j0", 1, "g2", 2, api.StateQueued, nil, nil),
	}
	got := CollapseGroups(jobs)
	if len(got) != 3 || got[0].ID != "g1" || got[1].ID != "jplain" || got[2].ID != "g2" {
		t.Fatalf("one entry per group at its newest job: %+v", got)
	}
	g1, g2 := got[0], got[2]
	if g1.State != api.StateFailed || g1.StartedAt == nil || !g1.StartedAt.Equal(*at(0)) || g1.FinishedAt == nil || !g1.FinishedAt.Equal(*at(5)) || g1.Machine != "" {
		t.Fatalf("finished group: %+v", g1)
	}
	if g2.State != api.StateRunning || g2.FinishedAt != nil {
		t.Fatalf("running group: %+v", g2)
	}
	if plainOnly := []api.Job{plain}; len(CollapseGroups(plainOnly)) != 1 {
		t.Fatal("plain jobs pass through")
	}
}
