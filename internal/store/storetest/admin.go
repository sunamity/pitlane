package storetest

import (
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func testTokens(t *testing.T, e *env) {
	tok, err := e.s.CreateToken(e.ctx, org, "ci", []string{"submit", "operate"}, "hash-ci", "admin")
	e.must(err)
	if tok.Secret != "" || len(tok.Scopes) != 2 {
		t.Fatalf("token %+v", tok)
	}
	p, err := e.s.Authenticate(e.ctx, org, "hash-ci")
	e.must(err)
	if p.Name != "ci" || p.Org != org || !api.ScopeAllows(p.Scopes, api.ScopeOperate) || p.Machine != "" {
		t.Fatalf("principal %+v", p)
	}
	_, err = e.s.CreateToken(e.ctx, org, "ci", []string{"submit"}, "hash-other", "admin")
	e.wantCode(err, api.CodeConflict)
	_, err = e.s.CreateToken(e.ctx, org, "m", []string{"machine"}, "hash-m", "admin")
	e.wantCode(err, api.CodeBadRequest)
	_, err = e.s.CreateToken(e.ctx, org, "Bad Name", []string{"submit"}, "hash-b", "admin")
	e.wantCode(err, api.CodeBadRequest)

	if ok, _ := e.s.HasScope(e.ctx, org, api.ScopeAdmin); ok {
		t.Fatal("no admin token yet")
	}
	_, err = e.s.CreateToken(e.ctx, org, "admin", []string{"admin"}, "hash-admin", "")
	e.must(err)
	if ok, _ := e.s.HasScope(e.ctx, org, api.ScopeAdmin); !ok {
		t.Fatal("admin token exists")
	}
	list, err := e.s.ListTokens(e.ctx, org)
	e.must(err)
	if len(list) != 2 {
		t.Fatalf("tokens: %+v", list)
	}
	e.must(e.s.RevokeToken(e.ctx, org, "ci", "admin"))
	_, err = e.s.Authenticate(e.ctx, org, "hash-ci")
	e.wantCode(err, api.CodeUnauthorized)
	e.wantCode(e.s.RevokeToken(e.ctx, org, "ci", "admin"), api.CodeNotFound)
	if evs := e.events(api.EvTokenCreated, api.EvTokenRevoked); len(evs) != 3 || evs[2].Actor != "admin" {
		t.Fatalf("token events: %+v", evs)
	}
}

func testProjects(t *testing.T, e *env) {
	_, err := e.s.Project(e.ctx, org, "demo")
	e.wantCode(err, api.CodeUnknownProject)

	spec := demoSpec()
	res, err := e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	e.must(err)
	if !res.Changed || res.Project.Version != 1 || !strings.HasPrefix(res.Diff, "--- /dev/null\n+++ demo@v1\n") {
		t.Fatalf("first apply: %+v", res)
	}
	res, err = e.s.ApplyProject(e.ctx, org, spec, false, "admin")
	e.must(err)
	if res.Changed || res.Project.Version != 1 || res.Diff != "" {
		t.Fatalf("unchanged apply: %+v", res)
	}

	spec.Image = "registry.example.com/demo:2"
	res, err = e.s.ApplyProject(e.ctx, org, spec, true, "admin")
	e.must(err)
	if !res.Changed || !res.DryRun || res.Project.Version != 2 ||
		!strings.Contains(res.Diff, "-image: registry.example.com/demo:1\n+image: registry.example.com/demo:2\n") {
		t.Fatalf("dry run: %+v", res)
	}
	if p, _ := e.s.Project(e.ctx, org, "demo"); p.Version != 1 {
		t.Fatalf("dry run stored a version: %d", p.Version)
	}
	res, err = e.s.ApplyProject(e.ctx, org, spec, false, "bob")
	e.must(err)
	if res.Project.Version != 2 || res.Project.AppliedBy != "bob" {
		t.Fatalf("second apply: %+v", res.Project)
	}

	res, err = e.s.RollbackProject(e.ctx, org, "demo", 1, "admin")
	e.must(err)
	if !res.Changed || res.Project.Version != 3 || res.Project.Spec.Image != "registry.example.com/demo:1" {
		t.Fatalf("rollback: %+v", res)
	}
	_, err = e.s.RollbackProject(e.ctx, org, "demo", 99, "admin")
	e.wantCode(err, api.CodeNotFound)

	hist, err := e.s.ProjectHistory(e.ctx, org, "demo")
	e.must(err)
	if len(hist) != 3 || hist[0].Version != 3 || hist[2].Version != 1 {
		t.Fatalf("history: %+v", hist)
	}
	list, err := e.s.Projects(e.ctx, org)
	e.must(err)
	if len(list) != 1 || list[0].Version != 3 {
		t.Fatalf("list: %+v", list)
	}

	bad := demoSpec()
	bad.Image = ""
	_, err = e.s.ApplyProject(e.ctx, org, bad, false, "admin")
	e.wantCode(err, api.CodeInvalidSpec)

	evs := e.events(api.EvProjectApplied)
	if len(evs) != 3 || evs[2].Data["rollback_of"] == nil || evs[0].Project != "demo" {
		t.Fatalf("events: %+v", evs)
	}
}

func testSettings(t *testing.T, e *env) {
	s, err := e.s.Settings(e.ctx, org)
	e.must(err)
	if s.LeaseTTL != "30s" || s.MaxAttempts != 2 || s.Limits == nil || s.RespectHostMemory != "on" || s.MinFreeDisk != "15GiB" {
		t.Fatalf("defaults: %+v", s)
	}
	s, err = e.s.PutSettings(e.ctx, org, api.Settings{Limits: map[string]int{"full": 1}, LeaseTTL: "1m"}, "admin")
	e.must(err)
	if s.MaxAttempts != 2 {
		t.Fatalf("put fills defaults: %+v", s)
	}
	got, _ := e.s.Settings(e.ctx, org)
	if got.LeaseTTL != "1m" || got.Limits["full"] != 1 {
		t.Fatalf("stored: %+v", got)
	}
	_, err = e.s.PutSettings(e.ctx, org, api.Settings{LeaseTTL: "forever"}, "admin")
	e.wantCode(err, api.CodeBadRequest)
	_, err = e.s.PutSettings(e.ctx, org, api.Settings{RespectHostMemory: "yes"}, "admin")
	e.wantCode(err, api.CodeBadRequest)
	_, err = e.s.PutSettings(e.ctx, org, api.Settings{MinFreeDisk: "lots"}, "admin")
	e.wantCode(err, api.CodeBadRequest)
	if len(e.events(api.EvSettingsChanged)) != 1 {
		t.Fatal("settings.changed event")
	}
	// memory_limit_factor: absent is the default, 0 is a value (declared limits), else 1..10.
	if f := got.MemoryLimitFactor; f == nil || *f != api.DefaultMemoryLimitFactor {
		t.Fatalf("memory_limit_factor default: %v", f)
	}
	zero, half := 0.0, 0.5
	if s, err = e.s.PutSettings(e.ctx, org, api.Settings{MemoryLimitFactor: &zero}, "admin"); err != nil || *s.MemoryLimitFactor != 0 {
		t.Fatalf("memory_limit_factor 0: %v %v", s.MemoryLimitFactor, err)
	}
	if got, _ := e.s.Settings(e.ctx, org); *got.MemoryLimitFactor != 0 {
		t.Fatalf("memory_limit_factor 0 stored: %v", *got.MemoryLimitFactor)
	}
	_, err = e.s.PutSettings(e.ctx, org, api.Settings{MemoryLimitFactor: &half}, "admin")
	e.wantCode(err, api.CodeBadRequest)
}

func testMachines(t *testing.T, e *env) {
	e.project()
	e.must(e.s.CreateInvite(e.ctx, org, "code1", e.clock.Now().Add(time.Hour), []string{"linux"}, "admin"))
	// Tailscale keys: a few per unused code, which stays usable.
	for range 2 {
		e.must(e.s.TailnetKey(e.ctx, org, "code1", 2))
	}
	e.wantCode(e.s.TailnetKey(e.ctx, org, "code1", 2), api.CodeBusy)
	e.must(e.s.UntailnetKey(e.ctx, org, "code1")) // no key came of one
	e.must(e.s.TailnetKey(e.ctx, org, "code1", 2))
	e.wantCode(e.s.TailnetKey(e.ctx, org, "code1", 2), api.CodeBusy)
	e.wantCode(e.s.TailnetKey(e.ctx, org, "nope", 2), api.CodeInviteInvalid)
	e.wantCode(e.s.TailnetKey(e.ctx, "other-org", "code1", 2), api.CodeInviteInvalid)
	req := api.JoinRequest{Name: "Builder", Budget: api.Budget{CPUs: 8, Memory: "16GiB"}, Labels: []string{"arm64"}, Platform: "linux/arm64", Version: "v0"}
	m, err := e.s.Join(e.ctx, org, "code1", req, "mtok1")
	e.must(err)
	if m.Name != "builder" || m.State != "active" || !m.Online || strings.Join(m.Labels, ",") != "arm64,linux" || m.FreeCPUs != 8 {
		t.Fatalf("joined: %+v", m)
	}
	p, err := e.s.Authenticate(e.ctx, org, "mtok1")
	e.must(err)
	if p.Machine != "builder" || p.Name != store.MachineTokenPrefix+"builder" || !api.ScopeAllows(p.Scopes, api.ScopeMachine) {
		t.Fatalf("machine principal: %+v", p)
	}

	_, err = e.s.Join(e.ctx, org, "code1", req, "mtok2")
	e.wantCode(err, api.CodeInviteInvalid)
	e.wantCode(e.s.TailnetKey(e.ctx, org, "code1", 9), api.CodeInviteInvalid) // used
	_, err = e.s.Join(e.ctx, org, "nope", req, "mtok2")
	e.wantCode(err, api.CodeInviteInvalid)
	e.must(e.s.CreateInvite(e.ctx, org, "code-expired", e.clock.Now().Add(time.Minute), nil, "admin"))
	e.clock.Advance(2 * time.Minute)
	_, err = e.s.Join(e.ctx, org, "code-expired", req, "mtok2")
	e.wantCode(err, api.CodeInviteInvalid)

	e.must(e.s.CreateInvite(e.ctx, org, "code2", e.clock.Now().Add(time.Hour), nil, "admin"))
	m2, err := e.s.Join(e.ctx, org, "code2", req, "mtok2")
	e.must(err)
	if m2.Name != "builder-2" {
		t.Fatalf("duplicate name: %s", m2.Name)
	}

	e.must(e.s.TouchMachine(e.ctx, org, "builder", store.Touch{Budget: api.BudgetUpdate{CPUs: 6, Memory: "12GiB"}, Version: "v1"}))
	j := e.submit("unit")
	l := e.claim("builder")
	if l == nil || l.JobID != j.ID {
		t.Fatalf("claim: %+v", l)
	}
	list, err := e.s.Machines(e.ctx, org)
	e.must(err)
	if len(list) != 2 || list[0].Name != "builder" || list[0].FreeCPUs != 4 || list[0].FreeMem != 8<<30 ||
		len(list[0].Jobs) != 1 || list[0].Version != "v1" || len(list[1].Jobs) != 0 {
		t.Fatalf("machines: %+v", list)
	}

	e.clock.Advance(3 * time.Minute)
	list, _ = e.s.Machines(e.ctx, org)
	if list[1].Online {
		t.Fatal("machine silent for 3 minutes is offline")
	}

	dm, err := e.s.SetMachineState(e.ctx, org, "builder-2", "draining", "ops")
	e.must(err)
	if dm.State != "draining" {
		t.Fatalf("drain: %+v", dm)
	}
	_, err = e.s.SetMachineState(e.ctx, org, "ghost", "paused", "ops")
	e.wantCode(err, api.CodeNotFound)

	e.must(e.s.RemoveMachine(e.ctx, org, "builder", "admin"))
	if j := e.job(j.ID); j.State != api.StateQueued || j.Machine != "" {
		t.Fatalf("job of removed machine: %+v", j)
	}
	if !strings.Contains(e.log(j.ID), "builder was removed; requeued") {
		t.Fatalf("log: %s", e.log(j.ID))
	}
	_, err = e.s.Authenticate(e.ctx, org, "mtok1")
	e.wantCode(err, api.CodeUnauthorized)
	e.wantCode(e.s.RemoveMachine(e.ctx, org, "builder", "admin"), api.CodeNotFound)
	if len(e.events(api.EvMachineJoined)) != 2 || len(e.events(api.EvMachineRemoved)) != 1 || len(e.events(api.EvMachineInvited)) != 3 {
		t.Fatal("machine events")
	}
}

// A budget set on the server wins over the machine's own until reset, through the machine's later
// reports, and the scheduler counts by it; the machine's own stays visible.
func testMachineBudget(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 1, "8GiB")
	j := e.submit("unit") // 2 CPU / 4GiB: more than the machine's own 1 CPU
	if l := e.claim(m); l != nil {
		t.Fatalf("leased beyond the machine's own budget: %+v", l)
	}
	own, set := api.Budget{CPUs: 1, Memory: "8GiB"}, api.Budget{CPUs: 2, Memory: "6GiB"}
	ch := e.s.SchedChanges()
	got, err := e.s.SetMachineBudget(e.ctx, org, m, new(set.Report()), "admin")
	e.must(err)
	if !fired(ch) {
		t.Fatal("a budget set on the server is a scheduling change")
	}
	// Its agent never said it applies a budget set on the server (an older agent, or one that has
	// not polled since its upgrade): it is counted at no more than its own, per CPU and memory.
	if got.ServerBudget || got.Budget != (api.Budget{CPUs: 1, Memory: "6GiB"}) || got.BudgetOverride == nil || *got.BudgetOverride != set ||
		got.MachineBudget == nil || *got.MachineBudget != own || got.FreeCPUs != 1 || got.FreeMem != 6<<30 {
		t.Fatalf("set, older agent: %+v", got)
	}
	if l := e.claim(m); l != nil {
		t.Fatalf("an older agent's machine got a lease beyond its own budget: %+v", l)
	}

	// Its next poll says its agent applies the budget set on the server (and reports its own
	// budget): the budget set on the server is in force, whole.
	reported := api.Budget{CPUs: 1, Memory: "4GiB"}
	ch = e.s.SchedChanges()
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{Budget: reported.Report(), Version: "test", ServerBudget: true}))
	if !fired(ch) {
		t.Fatal("an agent that applies the server's budget is a scheduling change")
	}
	if l := e.claim(m); l == nil || l.JobID != j.ID {
		t.Fatalf("the scheduler counts by the budget set on the server: %+v", l)
	}
	list, err := e.s.Machines(e.ctx, org)
	e.must(err)
	if len(list) != 1 || !list[0].ServerBudget || list[0].Budget != set || *list[0].MachineBudget != reported || list[0].FreeCPUs != 0 || list[0].FreeMem != 2<<30 {
		t.Fatalf("machines: %+v", list)
	}
	if b, err := e.s.BudgetOverride(e.ctx, org, m); err != nil || b == nil || *b != set {
		t.Fatalf("override: %v %v", b, err)
	}
	// Back on an older agent (a downgrade): its own budget caps it again.
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{Budget: reported.Report()}))
	if list, _ = e.s.Machines(e.ctx, org); list[0].ServerBudget || list[0].Budget != (api.Budget{CPUs: 1, Memory: "4GiB"}) {
		t.Fatalf("older agent again: %+v", list[0])
	}

	// Reset: the machine's own budget, as it last reported it, applies again.
	got, err = e.s.SetMachineBudget(e.ctx, org, m, nil, "admin")
	e.must(err)
	if got.Budget != reported || got.BudgetOverride != nil || *got.MachineBudget != reported {
		t.Fatalf("reset: %+v", got)
	}
	if b, err := e.s.BudgetOverride(e.ctx, org, m); err != nil || b != nil {
		t.Fatalf("override after reset: %v %v", b, err)
	}

	for _, b := range []api.Budget{{CPUs: 0, Memory: "8GiB"}, {CPUs: 2, Memory: "lots"}, {CPUs: 2}} {
		_, err = e.s.SetMachineBudget(e.ctx, org, m, new(b.Report()), "admin")
		e.wantCode(err, api.CodeBadRequest)
	}
	_, err = e.s.SetMachineBudget(e.ctx, org, "ghost", new(set.Report()), "admin")
	e.wantCode(err, api.CodeNotFound)
	_, err = e.s.BudgetOverride(e.ctx, org, "ghost")
	e.wantCode(err, api.CodeNotFound)
	evs := e.events(api.EvMachineBudget)
	if len(evs) != 2 || evs[0].Machine != m || evs[0].Actor != "admin" || evs[0].Data["budget"] == nil || evs[1].Data["reset"] != true {
		t.Fatalf("events: %+v", evs)
	}
}

func testMachineJobLimit(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 8, "16GiB")
	e.submit("unit")
	second := e.submit("unit")
	// The server enforces a jobs-only override even on an older agent.
	got, err := e.s.SetMachineBudget(e.ctx, org, m, &api.BudgetUpdate{Jobs: new(1)}, "admin")
	e.must(err)
	if got.Budget != (api.Budget{CPUs: 8, Memory: "16GiB", Jobs: 1}) || got.FreeJobs == nil || *got.FreeJobs != 1 {
		t.Fatalf("jobs only: %+v", got)
	}
	if e.claim(m) == nil || e.claim(m) != nil || e.job(second.ID).State != api.StateQueued {
		t.Fatal("only the first job should start")
	}
	e.setWaiting(m)
	_, err = e.submitErr("unit", handoff, ifIdle)
	e.wantCode(err, api.CodeNoIdleMachine)
	list, err := e.s.Machines(e.ctx, org)
	e.must(err)
	if list[0].FreeJobs == nil || *list[0].FreeJobs != 0 || list[0].FreeCPUs != 6 {
		t.Fatalf("full despite spare CPU: %+v", list[0])
	}
	if l := e.claim(e.join("m2", 8, "16GiB")); l == nil || l.JobID != second.ID {
		t.Fatal("the second machine should take the waiting job")
	}

	own := api.Budget{CPUs: 6, Memory: "12GiB", Jobs: 2}
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{Budget: own.Report(), ServerBudget: true}))
	e.submit("unit")
	if e.claim(m) != nil {
		t.Fatal("a new agent report must not displace the server limit")
	}
	got, err = e.s.SetMachineBudget(e.ctx, org, m, nil, "admin")
	e.must(err)
	if got.Budget != own || e.claim(m) == nil {
		t.Fatalf("reset should free a slot: %+v", got)
	}
	e.submit("unit")
	if e.claim(m) != nil {
		t.Fatal("the agent limit applies after reset")
	}
	own.Jobs = 0
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{Budget: own.Report(), ServerBudget: true}))
	if e.claim(m) == nil {
		t.Fatal("without a limit a third job fits")
	}
	got, err = e.s.SetMachineBudget(e.ctx, org, m, &api.BudgetUpdate{Jobs: new(1)}, "admin")
	e.must(err)
	if len(got.Jobs) != 3 || got.FreeJobs == nil || *got.FreeJobs != 0 {
		t.Fatalf("lowering the limit leaves running jobs alone: %+v", got)
	}
}

// testMachineClassLimits: class limits set on one machine stand in for the settings' there: one
// raises it, 0 keeps the class off, a negative count removes one, and reset clears them all.
func testMachineClassLimits(t *testing.T, e *env) {
	e.project()
	e.settings(func(s *api.Settings) { s.Limits = map[string]int{"full": 1} })
	m1 := e.join("m1", 16, "64GiB")
	got, err := e.s.SetMachineLimits(e.ctx, org, m1, map[string]int{"full": 2}, "admin")
	e.must(err)
	if got.ClassLimits["full"] != 2 || got.LimitsOverride["full"] != 2 || got.BudgetOverride != nil {
		t.Fatalf("set: %+v", got)
	}
	a, b, c := e.submit("full"), e.submit("full"), e.submit("full")
	if l := e.claim(m1); l == nil || l.JobID != a.ID {
		t.Fatalf("first: %+v", l)
	}
	if l := e.claim(m1); l == nil || l.JobID != b.ID {
		t.Fatalf("its own limit 2 lets it take a second: %+v", l)
	}
	if l := e.claim(m1); l != nil {
		t.Fatalf("a third is past its own limit: %+v", l)
	}
	// Limit 0: the machine never takes the class, other work still runs there.
	m2 := e.join("m2", 16, "64GiB")
	_, err = e.s.SetMachineLimits(e.ctx, org, m2, map[string]int{"full": 0}, "admin")
	e.must(err)
	if l := e.claim(m2); l != nil {
		t.Fatalf("m2 took a full job: %+v", l)
	}
	u := e.submit("unit")
	if l := e.claim(m2); l == nil || l.JobID != u.ID {
		t.Fatalf("m2 takes the unit job: %+v", l)
	}
	if e.job(c.ID).State != api.StateQueued {
		t.Fatalf("the full job waits: %+v", e.job(c.ID))
	}
	// Lowering a limit leaves the running jobs alone.
	got, err = e.s.SetMachineLimits(e.ctx, org, m1, map[string]int{"full": 1}, "admin")
	e.must(err)
	if len(got.Jobs) != 2 || got.ClassLimits["full"] != 1 {
		t.Fatalf("lowered: %+v", got)
	}
	// A negative count removes one; the settings limit applies again.
	got, err = e.s.SetMachineLimits(e.ctx, org, m1, map[string]int{"full": -1}, "admin")
	e.must(err)
	if got.ClassLimits != nil || got.LimitsOverride != nil {
		t.Fatalf("removed: %+v", got)
	}
	// Reset clears them, with the budget.
	got, err = e.s.SetMachineBudget(e.ctx, org, m2, nil, "admin")
	e.must(err)
	if got.ClassLimits != nil {
		t.Fatalf("reset: %+v", got)
	}
	if l := e.claim(m2); l == nil || l.JobID != c.ID {
		t.Fatalf("after reset m2 takes the full job: %+v", l)
	}
	_, err = e.s.SetMachineLimits(e.ctx, org, m1, map[string]int{"not a class": 1}, "admin")
	e.wantCode(err, api.CodeBadRequest)
	_, err = e.s.SetMachineLimits(e.ctx, org, "ghost", map[string]int{"full": 1}, "admin")
	e.wantCode(err, api.CodeNotFound)
	evs := e.events(api.EvMachineBudget)
	if len(evs) != 5 || evs[0].Data["limits"] == nil || evs[3].Data["reset"] != true || evs[4].Data["reset"] != true {
		t.Fatalf("events: %+v", evs)
	}
}

// testMachineClassLimitZeroHealth: a job that failed with an infrastructure error is not kept
// for a machine whose own limit is 0 for its class: with no other machine, it ends at once.
func testMachineClassLimitZeroHealth(t *testing.T, e *env) {
	e.project()
	x := e.join("x", 16, "64GiB")
	y := e.join("y", 16, "64GiB")
	_, err := e.s.SetMachineLimits(e.ctx, org, y, map[string]int{"full": 0}, "admin")
	e.must(err)
	j := e.submit("full")
	e.infraFail(x, "dial unix docker.sock: no such file")
	if got := e.job(j.ID); got.State != api.StateError || got.Reason != "dial unix docker.sock: no such file (no other machine can run it)" {
		t.Fatalf("limit 0 on the only other machine: %s %q", got.State, got.Reason)
	}
}

func testEventsAndChanges(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 1, "1GiB")
	ch := e.s.Changes()
	if l := e.claim(m); l != nil {
		t.Fatal("nothing to claim")
	}
	select {
	case <-ch:
		t.Fatal("an empty claim must not wake waiters")
	default:
	}
	e.must(e.s.TouchMachine(e.ctx, org, m, store.Touch{}))
	select {
	case <-ch:
		t.Fatal("a touch must not wake waiters")
	default:
	}
	j := e.submit("arm", label("branch", "x"))
	select {
	case <-ch:
	default:
		t.Fatal("submit must wake waiters")
	}
	evs := e.events(api.EvJobQueued)
	if len(evs) != 1 || evs[0].JobID != j.ID || evs[0].Labels["branch"] != "x" || evs[0].Actor != "alice" || evs[0].Seq == 0 {
		t.Fatalf("events: %+v", evs)
	}
	all := e.events()
	after, err := e.s.Events(e.ctx, org, store.EventQuery{Since: all[len(all)-2].Seq, Limit: 10})
	e.must(err)
	if len(after) != 1 || after[0].Seq != all[len(all)-1].Seq {
		t.Fatalf("since: %+v", after)
	}
}

func testUsage(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 8, "16GiB")
	start := e.clock.Now()
	j := e.submit("unit")
	l := e.claim(m)
	_, err := e.s.AppendLog(e.ctx, org, m, j.ID, l.LeaseID, 0, []byte("0123456789"), 0, "")
	e.must(err)
	e.clock.Advance(10 * time.Second)
	exit := 0
	e.must(e.s.Report(e.ctx, org, m, j.ID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: &exit}))
	u, err := e.s.Usage(e.ctx, org, start, e.clock.Now().Add(time.Second))
	e.must(err)
	if u.Jobs != 1 || u.JobSeconds != 10 || u.CPUSeconds != 20 || u.GiBSeconds != 40 || u.Machines != 1 || u.LogBytes < 10 {
		t.Fatalf("usage: %+v", u)
	}
	u, _ = e.s.Usage(e.ctx, org, e.clock.Now().Add(time.Hour), e.clock.Now().Add(2*time.Hour))
	if u.Jobs != 0 {
		t.Fatalf("window: %+v", u)
	}
}

func testRuns(t *testing.T, e *env) {
	e.project()
	m := e.join("m1", 8, "16GiB")
	if first, err := e.s.FirstRun(e.ctx, org); err != nil || !first.IsZero() {
		t.Fatalf("first run of none: %v %v", first, err)
	}
	start := e.clock.Now()
	exit := 0
	finish := func(d time.Duration) {
		e.submit("unit")
		l := e.claim(m)
		e.clock.Advance(d)
		e.must(e.s.Report(e.ctx, org, m, l.JobID, l.LeaseID, api.Report{State: api.StatePassed, ExitCode: &exit}))
	}
	finish(90 * time.Second) // 2 minutes, rounded up
	e.clock.Advance(40 * 24 * time.Hour)
	finish(30 * time.Second) // 1 minute
	total := func(from time.Time) (jobs int, minutes int64) {
		runs, err := e.s.Runs(e.ctx, org, from, e.clock.Now().Add(time.Second))
		e.must(err)
		for _, r := range runs {
			if r.Machine != m || r.CPUs != 2 || r.Mem != 4<<30 {
				t.Fatalf("run: %+v", r)
			}
			jobs, minutes = jobs+r.Jobs, minutes+r.Minutes
		}
		return
	}
	if j, min := total(time.Time{}); j != 2 || min != 3 {
		t.Fatalf("whole history: %d runs, %d minutes", j, min)
	}
	// The first job is purged; its run stays, as a daily total.
	if n, err := e.s.Purge(e.ctx, org, e.clock.Now().Add(-30*24*time.Hour)); err != nil || n != 1 {
		t.Fatalf("purge: %d %v", n, err)
	}
	if j, min := total(time.Time{}); j != 2 || min != 3 {
		t.Fatalf("after purge: %d runs, %d minutes", j, min)
	}
	if first, err := e.s.FirstRun(e.ctx, org); err != nil || !first.Equal(start.UTC().Truncate(24*time.Hour)) {
		t.Fatalf("first run: %v %v, want the day of %v", first, err, start)
	}
	if j, min := total(e.clock.Now().Add(-24 * time.Hour)); j != 1 || min != 1 {
		t.Fatalf("last day: %d runs, %d minutes", j, min)
	}

	if c, err := e.s.SavingsConfig(e.ctx, org); err != nil || c.Currency != "" || c.Providers != nil {
		t.Fatalf("no config: %+v %v", c, err)
	}
	in := api.SavingsConfig{Currency: "USD", Machines: map[string]api.MachineCost{"m1": {Monthly: 1900, Currency: "CZK"}}, Rates: map[string]float64{"CZK": 21}}
	e.must(e.s.PutSavingsConfig(e.ctx, org, in, "admin"))
	if c, err := e.s.SavingsConfig(e.ctx, org); err != nil || c.Machines["m1"].Monthly != 1900 || c.Rates["CZK"] != 21 || c.Providers != nil {
		t.Fatalf("config: %+v %v", c, err)
	}
}
