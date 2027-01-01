// Package storetest is the conformance suite for store.Store implementations.
package storetest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// Factory opens an empty store using now as its clock and waiting for the machines with an
// open lease poll.
type Factory func(t *testing.T, now func() time.Time, waiting store.WaitingFunc) store.Store

// Clock is a manual clock.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

func NewClock() *Clock { return &Clock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)} }

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

const org = api.DefaultOrg

// Run runs every conformance test against stores from open.
func Run(t *testing.T, open Factory) {
	tests := []struct {
		name string
		fn   func(t *testing.T, e *env)
	}{
		{"Tokens", testTokens},
		{"Projects", testProjects},
		{"Settings", testSettings},
		{"SubmitAndDedupe", testSubmitAndDedupe},
		{"RequestID", testRequestID},
		{"ClaimConcurrent", testClaimConcurrent},
		{"ClaimRules", testClaimRules},
		{"ClaimAfterRejoin", testClaimAfterRejoin},
		{"LogAndFencing", testLogAndFencing},
		{"HeartbeatExtends", testHeartbeatExtends}, {"StallKeepsLeases", testStallKeepsLeases}, {"LateMachineNeverOverwrites", testLateMachineNeverOverwrites},
		{"ReaperRequeueThenLost", testReaperRequeueThenLost},
		{"Cancel", testCancel},
		{"Withdraw", testWithdraw},
		{"Prioritize", testPrioritize},
		{"ReportOutputs", testReportOutputs},
		{"Machines", testMachines},
		{"MachineBudget", testMachineBudget},
		{"MachineJobLimit", testMachineJobLimit},
		{"MachineClassLimits", testMachineClassLimits},
		{"MachineClassLimitZeroHealth", testMachineClassLimitZeroHealth},
		{"EventsAndChanges", testEventsAndChanges},
		{"Usage", testUsage},
		{"Runs", testRuns},
		{"IfIdle", testIfIdle},
		{"ServiceCost", testServiceCost},
		{"LogCap", testLogCap},
		{"Purge", testPurge},
		{"ShardProfiles", testShardProfiles},
		{"ShardPurge", testShardPurge},
		{"Reservation", testReservation},
		{"Profiles", testProfiles},
		{"MemoryPressure", testMemoryPressure},
		{"Preemption", testPreemption},
		{"PreemptCancel", testPreemptCancel},
		{"WaitReasons", testWaitReasons},
		{"FairShare", testFairShareStore},
		{"SchedChanges", testSchedChanges},
		{"StopRequest", testStopRequest},
		{"ReapUndeliveredPreempt", testReapUndeliveredPreempt},
		{"OOMRetry", testOOMRetry},
		{"SnapshotCache", testSnapshotCache},
		{"PreemptAfterOffline", testPreemptAfterOffline},
		{"Sessions", testSessions},
		{"JobStats", testJobStats},
		{"JobContext", testJobContext},
		{"Agents", testAgents},
		{"JoinRequests", testJoinRequests},
		{"JoinRequestExpiry", testJoinRequestExpiry},
		{"JoinRequestLimits", testJoinRequestLimits},
		{"JoinRequestFormats", testJoinRequestFormats},
		{"JoinCollectRace", testJoinCollectRace},
		{"Work", testWork},
		{"HostStats", testHostStats},
		{"QuietExtra", testQuietExtra},
		{"OwnerAvailability", testOwnerAvailability},
		{"HostDisk", testHostDisk},
		{"Health", testHealth},
		{"InfraRetry", testInfraRetry},
		{"NoBuilderHandBack", testNoBuilderHandBack},
		{"InfraRetryShard", testInfraRetryShard},
		{"Quarantine", testQuarantine},
		{"Approvals", testApprovals},
		{"ApprovalWithdrawal", testApprovalWithdrawal},
		{"ApprovalSyncWithdrawal", testApprovalSyncWithdrawal},
		{"ApprovalBranch", testApprovalBranch},
		{"ApprovalLabel", testApprovalLabel},
		{"ApprovalLimits", testApprovalLimits},
		{"ApprovalRetention", testApprovalRetention},
		{"ApprovalMarks", testApprovalMarks},
		{"ApprovalMarkedLimits", testApprovalMarkedLimits},
		{"Issues", testIssues},
		{"IssueKeys", testIssueKeys},
		{"IssueLinks", testIssueLinks},
		{"IssueAttachments", testIssueAttachments},
		{"IssueImport", testIssueImport},
		{"IssueReimport", testIssueReimport},
		{"IssuePaging", testIssuePaging},
		{"IssueApprovals", testIssueApprovals},
		{"IssueMentions", testIssueMentions},
		{"IssueDeps", testIssueDeps},
		{"IssueDepsState", testIssueDepsState},
		{"IssueDepsConcurrent", testIssueDepsConcurrent},
		{"IssueDepsSnapshot", testIssueDepsSnapshot},
		{"CacheHit", testCacheHit},
		{"CacheMiss", testCacheMiss},
		{"CacheFailures", testCacheFailures},
		{"CacheOptOutAndBypass", testCacheOptOutAndBypass},
		{"CacheTTL", testCacheTTL},
		{"PurgeOutputs", testPurgeOutputs},
		{"CacheShards", testCacheShards},
		{"CacheRetry", testCacheRetry},
		{"Supersede", testSupersede},
		{"SupersedeShards", testSupersedeShards},
		{"SupersedeShared", testSupersedeShared},
		{"Flaky", testFlaky}, {"OverflowCountsEarlierWaits", testOverflowCountsEarlierWaits},
		{"FairShareSessions", testFairShareSessions},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock := NewClock()
			e := &env{t: t, clock: clock, ctx: context.Background()}
			e.s = open(t, clock.Now, e.waitingNow)
			if tc.name != "Settings" { // that test checks the production defaults
				e.baseline()
			}
			tc.fn(t, e)
		})
	}
}

type env struct {
	t       *testing.T
	s       store.Store
	clock   *Clock
	ctx     context.Context
	commits int

	mu      sync.Mutex
	waiting []string // machines with an open lease poll
}

// baseline is the policy every test starts from: first fit, no CPU overcommit, no packing, no
// learned costs, no holds, fair share, starvation tier, preemption or backfill (the v0.1
// scheduler: the reserve_after reservation stays). Tests opt into what they test; the policy's
// behaviour itself is tested in package sched.
func (e *env) baseline() {
	e.settings(func(s *api.Settings) {
		s.CPUOvercommit, s.PackWindow, s.ProfileWindow = 1, 1, -1
		s.HoldMax, s.FairHalflife, s.StarveAfter, s.PreemptAfter, s.Backfill = "0", "0", "0", "0", "off"
	})
}

func (e *env) waitingNow(string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.waiting
}

// setWaiting sets the machines with an open lease poll.
func (e *env) setWaiting(machines ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.waiting = machines
}

func demoSpec() api.ProjectSpec {
	return api.ProjectSpec{
		Project: "demo",
		Image:   "registry.example.com/demo:1",
		Env:     map[string]string{"CI": "true"},
		Scopes: map[string]api.ScopeSpec{
			"unit": {Command: "make unit", Cost: api.Cost{CPUs: 2, Memory: "4GiB"}},
			"full": {Command: "make full", Cost: api.Cost{CPUs: 4, Memory: "8GiB", Class: "full"}},
			"arm":  {Command: "make arm", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}, Requires: []string{"arm64"}},
			"run":  {AllowCommand: true, Cost: api.Cost{CPUs: 1, Memory: "1GiB"}},
		},
	}
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) wantCode(err error, code string) {
	e.t.Helper()
	if !api.IsCode(err, code) {
		e.t.Fatalf("want error %s, got %v", code, err)
	}
}

func (e *env) project() {
	e.t.Helper()
	_, err := e.s.ApplyProject(e.ctx, org, demoSpec(), false, "admin")
	e.must(err)
}

func (e *env) commit() string {
	e.commits++
	return fmt.Sprintf("%040x", e.commits)
}

// join registers a machine through an invite and returns its name.
func (e *env) join(name string, cpus float64, mem string, labels ...string) string {
	e.t.Helper()
	code := "code-" + name + fmt.Sprint(e.commits)
	e.commits++
	e.must(e.s.CreateInvite(e.ctx, org, code, e.clock.Now().Add(time.Hour), nil, "admin"))
	m, err := e.s.Join(e.ctx, org, code, api.JoinRequest{Name: name, Budget: api.Budget{CPUs: cpus, Memory: mem},
		Labels: labels, Platform: "linux/amd64", Version: "test"}, "tok-"+code)
	e.must(err)
	return m.Name
}

type sub func(*store.Submission)

func handoff(s *store.Submission) { s.Request.Handoff = true }
func prio(p int) sub              { return func(s *store.Submission) { s.Request.Priority = p } }
func label(k, v string) sub {
	return func(s *store.Submission) { s.Request.Labels = map[string]string{k: v} }
}
func by(actor string) sub        { return func(s *store.Submission) { s.Actor = actor } }
func onCommit(c string) sub      { return func(s *store.Submission) { s.Request.Commit = c } }
func command(c string) sub       { return func(s *store.Submission) { s.Request.Command = c } }
func requestID(id string) sub    { return func(s *store.Submission) { s.Request.RequestID = id } }
func ifIdle(s *store.Submission) { s.Request.IfIdle = true }
func withEnv(k, v string) sub {
	return func(s *store.Submission) {
		if s.Request.Env == nil {
			s.Request.Env = map[string]string{}
		}
		s.Request.Env[k] = v
	}
}
func dedupeKey(k string) sub { return func(s *store.Submission) { s.Request.DedupeKey = &k } }

func (e *env) submitErr(scope string, opts ...sub) (api.SubmitResult, error) {
	s := store.Submission{Request: api.SubmitRequest{Project: "demo", Scope: scope, Commit: e.commit()}, Actor: "alice"}
	for _, o := range opts {
		o(&s)
	}
	return e.s.Submit(e.ctx, org, s)
}

func (e *env) submit(scope string, opts ...sub) api.Job {
	e.t.Helper()
	res, err := e.submitErr(scope, opts...)
	e.must(err)
	return res.Job
}

func (e *env) claim(machine string) *api.Lease {
	e.t.Helper()
	c, err := e.s.Claim(e.ctx, org, machine, "")
	e.must(err)
	return c.Lease
}

func (e *env) job(id string) api.Job {
	e.t.Helper()
	j, err := e.s.Job(e.ctx, org, id)
	e.must(err)
	return j
}

// shown is the job as jobs.get shows it: read, then annotated.
func (e *env) shown(id string) api.Job {
	e.t.Helper()
	js := []api.Job{e.job(id)}
	e.must(e.s.Annotate(e.ctx, org, js))
	return js[0]
}

func (e *env) log(id string) string {
	e.t.Helper()
	b, _, _, err := e.s.ReadLog(e.ctx, org, id, 0, 1<<20)
	e.must(err)
	return string(b)
}

func (e *env) settings(mut func(*api.Settings)) {
	e.t.Helper()
	s, err := e.s.Settings(e.ctx, org)
	e.must(err)
	mut(&s)
	_, err = e.s.PutSettings(e.ctx, org, s, "admin")
	e.must(err)
}

func (e *env) events(types ...string) []api.Event {
	e.t.Helper()
	evs, err := e.s.Events(e.ctx, org, store.EventQuery{Types: types})
	e.must(err)
	return evs
}
