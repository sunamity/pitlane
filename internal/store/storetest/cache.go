package storetest

import (
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func tree(t string) sub           { return func(s *store.Submission) { s.Tree = t } }
func noCache(s *store.Submission) { s.Request.NoCache = true }

func (e *env) finishJob(machine, state string, exit int, log string, outputs map[string][]byte) api.Job {
	e.t.Helper()
	l := e.claim(machine)
	if l == nil {
		e.t.Fatal("nothing to claim")
	}
	e.finishLease(machine, l, state, exit, log, outputs)
	return e.job(l.JobID)
}

func (e *env) finishLease(machine string, l *api.Lease, state string, exit int, log string, outputs map[string][]byte) {
	e.t.Helper()
	if log != "" {
		_, err := e.s.AppendLog(e.ctx, org, machine, l.JobID, l.LeaseID, 0, []byte(log), 0, "")
		e.must(err)
	}
	e.must(e.s.Report(e.ctx, org, machine, l.JobID, l.LeaseID, api.Report{State: state, ExitCode: &exit, Outputs: outputs}))
}

func (e *env) wantHit(j api.Job, from string) {
	e.t.Helper()
	if j.State != api.StatePassed || j.CachedFrom != from || j.ExitCode == nil || *j.ExitCode != 0 || j.FinishedAt == nil || j.Machine != "" {
		e.t.Fatalf("want a cache hit from %s: %+v", from, j)
	}
}

func (e *env) wantMiss(j api.Job, why string) {
	e.t.Helper()
	if j.State != api.StateQueued || j.CachedFrom != "" {
		e.t.Fatalf("%s: want a queued job, got %+v", why, j)
	}
}

func testCacheHit(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 8, "32GiB")
	first := e.submit("unit", tree("t1"))
	e.wantMiss(first, "first run")
	if first.Fingerprint == "" {
		t.Fatalf("no fingerprint: %+v", first)
	}
	ran := e.finishJob(m, api.StatePassed, 0, "ok 42 tests\n", map[string][]byte{"report.xml": []byte("<ok/>")})

	hit := e.submit("unit", tree("t1"))
	e.wantHit(hit, ran.ID)
	if hit.Commit == ran.Commit || hit.Fingerprint != ran.Fingerprint || !strings.HasPrefix(hit.Reason, "cached from job "+ran.ID) {
		t.Fatalf("hit: %+v", hit)
	}
	out, err := e.s.Outputs(e.ctx, org, hit.ID)
	e.must(err)
	if string(out["report.xml"]) != "<ok/>" {
		t.Fatalf("outputs: %v", out)
	}
	log := e.log(hit.ID)
	if !strings.Contains(log, "[pitlane] cached from job "+ran.ID) || !strings.Contains(log, "ok 42 tests") ||
		strings.Index(log, "cached from") > strings.Index(log, "ok 42 tests") {
		t.Fatalf("log: %q", log)
	}
	found := false
	for _, ev := range e.events(api.EvJobFinished) {
		if ev.JobID == hit.ID {
			found = ev.Data["cached_from"] == ran.ID && ev.Data["state"] == api.StatePassed
		}
	}
	if !found {
		t.Fatalf("job.finished of the hit: %+v", e.events(api.EvJobFinished))
	}
	again := e.submit("unit", tree("t1"))
	e.wantHit(again, ran.ID)
	if c, err := e.s.Claim(e.ctx, org, m, ""); err != nil || c.Lease != nil {
		t.Fatalf("a hit queues nothing: %+v %v", c, err)
	}
}

func testCacheMiss(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 8, "32GiB")
	e.submit("run", tree("t1"), command("make a"), withEnv("A", "1"))
	ran := e.finishJob(m, api.StatePassed, 0, "", nil)
	e.wantHit(e.submit("run", tree("t1"), command("make a"), withEnv("A", "1")), ran.ID)

	for name, opts := range map[string][]sub{
		"other tree":    {tree("t2"), command("make a"), withEnv("A", "1")},
		"other command": {tree("t1"), command("make b"), withEnv("A", "1")},
		"other env":     {tree("t1"), command("make a"), withEnv("A", "2")},
		"more env":      {tree("t1"), command("make a"), withEnv("A", "1"), withEnv("B", "1")},
		"no tree":       {command("make a"), withEnv("A", "1")},
	} {
		j := e.submit("run", opts...)
		e.wantMiss(j, name)
		e.must(e.cancelJob(j.ID))
	}
	e.wantMiss(e.submit("unit", tree("t1")), "other scope")

	spec := demoSpec()
	spec.Image = "registry.example.com/demo:2"
	_, err := e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	e.must(err)
	e.wantMiss(e.submit("run", tree("t1"), command("make a"), withEnv("A", "1")), "new project version")
}

func (e *env) cancelJob(id string) error {
	_, err := e.s.Cancel(e.ctx, org, id, "", "admin", false)
	return err
}

func testCacheFailures(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 8, "32GiB")
	e.submit("unit", tree("t1"))
	failed := e.finishJob(m, api.StateFailed, 1, "FAIL\n", nil)
	again := e.submit("unit", tree("t1"))
	e.wantMiss(again, "after a failure")
	if again.Fingerprint != failed.Fingerprint {
		t.Fatalf("same inputs, same fingerprint: %s %s", again.Fingerprint, failed.Fingerprint)
	}
	e.must(e.cancelJob(again.ID))
	e.wantMiss(e.submit("unit", tree("t1")), "after a cancel")
	e.must(e.cancelJob(e.job(e.lastQueued()).ID))
	e.submit("unit", tree("t1"))
	e.finishJob(m, api.StateError, 0, "", nil)
	e.wantMiss(e.submit("unit", tree("t1")), "after an error")
}

func (e *env) lastQueued() string {
	e.t.Helper()
	js, err := e.s.Jobs(e.ctx, org, api.JobFilter{States: []string{api.StateQueued}, Limit: 1})
	e.must(err)
	if len(js) == 0 {
		e.t.Fatal("no queued job")
	}
	return js[0].ID
}

func testCacheOptOutAndBypass(t *testing.T, e *env) {
	spec := demoSpec()
	off := false
	sc := spec.Scopes["full"]
	sc.Cache = &off
	spec.Scopes["full"] = sc
	_, err := e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	e.must(err)
	m := e.join("m", 8, "32GiB")

	e.submit("full", tree("t1"))
	e.finishJob(m, api.StatePassed, 0, "", nil)
	optOut := e.submit("full", tree("t1"))
	e.wantMiss(optOut, "cache: false")
	if optOut.Fingerprint != "" {
		t.Fatalf("an opted-out scope keeps no fingerprint: %+v", optOut)
	}
	e.must(e.cancelJob(optOut.ID))

	e.submit("unit", tree("t1"))
	ran := e.finishJob(m, api.StatePassed, 0, "", nil)
	bypass := e.submit("unit", tree("t1"), noCache)
	e.wantMiss(bypass, "no_cache")
	if bypass.Fingerprint != ran.Fingerprint {
		t.Fatalf("a bypass keeps its fingerprint: %+v", bypass)
	}
	e.clock.Advance(time.Second)
	fresh := e.finishJob(m, api.StatePassed, 0, "", nil)
	e.wantHit(e.submit("unit", tree("t1")), fresh.ID)
}

func testCacheTTL(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 8, "32GiB")
	e.settings(func(s *api.Settings) { s.CacheTTL = "1h" })
	e.submit("unit", tree("t1"))
	ran := e.finishJob(m, api.StatePassed, 0, "", nil)
	e.clock.Advance(59 * time.Minute)
	hit := e.submit("unit", tree("t1"))
	e.wantHit(hit, ran.ID)
	e.clock.Advance(2 * time.Minute)
	e.wantMiss(e.submit("unit", tree("t1")), "expired")
	e.finishJob(m, api.StatePassed, 0, "", nil)
	e.settings(func(s *api.Settings) { s.CacheTTL = "0" })
	e.wantMiss(e.submit("unit", tree("t1")), "cache_ttl 0")

	st, err := e.s.Settings(e.ctx, org)
	e.must(err)
	st.CacheTTL = "10s"
	_, err = e.s.PutSettings(e.ctx, org, st, "admin")
	e.wantCode(err, api.CodeBadRequest)
}

func testCacheShards(t *testing.T, e *env) {
	e.shardedProject()
	m := e.join("m", 8, "32GiB")
	g := e.submitGroup("split", tree("t1"))
	fps := map[string]bool{}
	for _, j := range g.Jobs {
		e.wantMiss(j, "first run")
		fps[j.Fingerprint] = true
	}
	if len(fps) != 3 {
		t.Fatalf("one fingerprint per shard: %v", fps)
	}
	leases := map[int]*api.Lease{}
	for range 3 {
		l := e.claim(m)
		leases[e.job(l.JobID).Shard] = l
	}
	e.finishLease(m, leases[1], api.StatePassed, 0, "shard one\n", nil)
	e.finishLease(m, leases[2], api.StatePassed, 0, "", nil)
	e.finishLease(m, leases[3], api.StateFailed, 1, "", nil)

	again := e.submitGroup("split", tree("t1"))
	byShard := map[int]api.Job{}
	for _, j := range again.Jobs {
		byShard[j.Shard] = j
	}
	e.wantHit(byShard[1], leases[1].JobID)
	e.wantHit(byShard[2], leases[2].JobID)
	e.wantMiss(byShard[3], "failed shard")
	if again.State != api.StateRunning && again.State != api.StateQueued {
		t.Fatalf("group: %+v", again)
	}
	if !strings.Contains(e.log(byShard[1].ID), "shard one") {
		t.Fatalf("shard log: %q", e.log(byShard[1].ID))
	}
	third := e.finishJob(m, api.StatePassed, 0, "", nil)
	if third.ID != byShard[3].ID || e.group(again.ID).State != api.StatePassed {
		t.Fatalf("group after shard 3: %+v", e.group(again.ID))
	}
	if !third.Flaky || !e.job(leases[3].JobID).Flaky || e.job(leases[1].JobID).Flaky {
		t.Fatalf("shard 3 failed, then passed with the same inputs: flaky, the others not: %+v", third)
	}

	all := e.submitGroup("split", tree("t1"))
	if all.State != api.StatePassed || all.Counts[api.StatePassed] != 3 {
		t.Fatalf("every shard cached: %+v", all)
	}
	for _, j := range all.Jobs {
		if j.CachedFrom == "" {
			t.Fatalf("shard %d not cached: %+v", j.Shard, j)
		}
	}
	for _, j := range e.submitGroup("split", tree("t1"), shards(2)).Jobs {
		e.wantMiss(j, "other shard count")
	}
}

func testCacheRetry(t *testing.T, e *env) {
	e.shardedProject()
	m := e.join("m", 8, "32GiB")
	g := e.submitGroup("split", tree("t1"), shards(2))
	e.finishJob(m, api.StatePassed, 0, "", nil)
	failed := e.finishJob(m, api.StateFailed, 1, "", nil)
	r, err := e.s.RetryGroup(e.ctx, org, g.ID, 0, "alice")
	e.must(err)
	var retried api.Job
	for _, j := range r.Jobs {
		if j.Shard == failed.Shard {
			retried = j
		}
	}
	if retried.ID == failed.ID || retried.Fingerprint != failed.Fingerprint || retried.State != api.StateQueued {
		t.Fatalf("retry: %+v", retried)
	}
	passed := e.finishJob(m, api.StatePassed, 0, "", nil)
	if !passed.Flaky {
		t.Fatalf("the retry passed what failed with the same inputs: %+v", passed)
	}
	for _, j := range e.submitGroup("split", tree("t1"), shards(2)).Jobs {
		if j.Shard == failed.Shard {
			e.wantHit(j, passed.ID)
			if !j.Flaky {
				t.Fatalf("a hit of a flaky pass says so: %+v", j)
			}
		}
	}
}

// PurgeOutputs deletes old outputs and nothing else: those of a job that may still answer later
// ones stay, a cache hit keeps its own, and a job whose outputs went answers none.
func testPurgeOutputs(t *testing.T, e *env) {
	e.project()
	m := e.join("m", 8, "32GiB")
	files := map[string][]byte{"report.xml": []byte("<ok/>")}
	has := func(j api.Job, want bool, why string) {
		t.Helper()
		out, err := e.s.Outputs(e.ctx, org, j.ID)
		e.must(err)
		if got := string(out["report.xml"]) == "<ok/>"; got != want || !want && len(out) != 0 {
			t.Fatalf("%s: outputs %v, want them: %v", why, out, want)
		}
	}
	purge := func(keep, cached time.Duration, want int) {
		t.Helper()
		now := e.clock.Now()
		n, err := e.s.PurgeOutputs(e.ctx, org, now.Add(-keep), now.Add(-cached))
		e.must(err)
		if n != want {
			t.Fatalf("purged %d, want %d", n, want)
		}
	}
	const day = 24 * time.Hour
	e.submit("unit", tree("t1"))
	source := e.finishJob(m, api.StatePassed, 0, "ok\n", files)
	e.submit("unit", tree("t2"))
	failed := e.finishJob(m, api.StateFailed, 1, "", files)
	e.clock.Advance(2 * day)
	hit := e.submit("unit", tree("t1"))
	e.wantHit(hit, source.ID)
	recent := e.submit("unit", tree("t3"))
	e.finishJob(m, api.StateFailed, 1, "", files)

	purge(3*day, 7*day, 0)
	purge(day, 7*day, 1)
	has(failed, false, "a failed job answers no later one")
	has(source, true, "a source within the cache's time")
	has(hit, true, "a hit younger than the cutoff")
	has(recent, true, "a job younger than the cutoff")
	e.wantHit(e.submit("unit", tree("t1")), source.ID)

	purge(day, 2*day-time.Hour, 1)
	has(source, false, "a source past the cache's time")
	has(hit, true, "a hit whose source's outputs went")
	purge(day, 2*day-time.Hour, 0)
	e.wantMiss(e.submit("unit", tree("t1")), "the source's outputs are gone")
	if j := e.job(source.ID); j.State != api.StatePassed || !strings.Contains(e.log(source.ID), "ok\n") {
		t.Fatalf("the job and its log stay: %+v", j)
	}
}
