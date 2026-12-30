package sqlite

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
	"github.com/sunamity/pitlane/internal/store/storetest"
)

func TestConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T, now func() time.Time, waiting store.WaitingFunc) store.Store {
		dir := t.TempDir()
		s, err := Open(context.Background(), Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs"), Now: now,
			Waiting: waiting})
		if err != nil {
			t.Fatal(err)
		}
		// The stall measurement runs on a wall clock that stands still: a slow test machine is no
		// server stall. StallKeepsLeases moves its own.
		s.SetWallClock(func() time.Time { return time.Time{} })
		t.Cleanup(func() {
			slimRows(t, s) // whatever the scenario did
			s.Close()
		})
		return s
	})
}

func TestReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateToken(ctx, "default", "admin", []string{"admin"}, "h", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Authenticate(ctx, "default", "h"); err != nil {
		t.Fatal(err)
	}
}

// A database from before a column was added gets it when opened, filled from the columns it
// replaces (an in-flight cancel of v0.1 becomes a stop request). Pre-release columns are
// dropped; released ones stay, so the release can still open the database.
func TestOpenMigratesOldDatabase(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, m := range regexp.MustCompile(`CREATE INDEX IF NOT EXISTS (\w+)`).FindAllStringSubmatch(addedIndexes, -1) {
		exec(`DROP INDEX ` + m[1]) // indexes on added columns go before their columns
	}
	for _, c := range addedColumns {
		exec(`ALTER TABLE ` + c.table + ` DROP COLUMN ` + c.column)
	}
	exec(`INSERT INTO machines (org, name, cpus, memory, labels, platform, version, state, last_seen, joined_at)
		VALUES ('default', 'm1', 4, '8GiB', '[]', '', '', 'active', 0, 0)`)
	exec(`ALTER TABLE jobs ADD COLUMN preempt_for TEXT NOT NULL DEFAULT ''`) // as a pre-release build had it
	exec(`CREATE INDEX jobs_profile ON jobs (org, created_at)`)              // indexes this version replaced
	exec(`CREATE INDEX jobs_profile_passed ON jobs (org, finished_at) WHERE state = 'passed'`)
	for i, st := range []string{"running", "queued"} {
		exec(`INSERT INTO jobs (id, org, project, scope, commit_sha, project_ver, spec, labels, priority, dedupe_key, handoff,
			state, submitted_by, created_at, class, cpus, mem, requires, cancel_req) VALUES (?, 'default', 'p', 's', 'c', 1, '{}', '{}',
			0, '', 0, ?, 'alice', ?, '', 1, 1, '[]', ?)`, "j"+st, st, 1000+i, 1-i)
	}
	s.Close()
	s, err = Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	has := func(table, column string) bool {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	for _, c := range addedColumns {
		if !has(c.table, c.column) {
			t.Fatalf("%s.%s not added", c.table, c.column)
		}
	}
	for _, c := range droppedColumns {
		if has(c.table, c.column) {
			t.Fatalf("%s.%s not dropped", c.table, c.column)
		}
	}
	if !has("jobs", "cancel_req") {
		t.Fatal("v0.1's cancel_req stays")
	}
	ms, err := s.Machines(ctx, "default")
	if err != nil || len(ms) != 1 || ms[0].Budget != (api.Budget{CPUs: 4, Memory: "8GiB"}) || ms[0].FreeJobs != nil || ms[0].BudgetOverride != nil {
		t.Fatalf("migrated budget: %+v %v", ms, err)
	}
	j, err := s.Job(ctx, "default", "jrunning")
	if err != nil || !j.CancelReq || j.PreemptReq {
		t.Fatalf("the cancel carried over: %+v %v", j, err)
	}
	var queuedAt int64
	if err := s.db.QueryRowContext(ctx, `SELECT queued_at FROM jobs WHERE id = 'jqueued'`).Scan(&queuedAt); err != nil || queuedAt != 1001 {
		t.Fatalf("queued_at from created_at: %d %v", queuedAt, err)
	}
	var idx int
	s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name IN ('jobs_profile', 'jobs_profile_passed')`).Scan(&idx)
	if idx != 0 {
		t.Fatal("the old profile indexes are dropped")
	}
	// The profile query reads only the covering index of the runs it learns from.
	if plan := queryPlan(t, s, samplesQuery(1), "default", "p/s", 20); !strings.Contains(plan, "USING COVERING INDEX jobs_profile_samples") {
		t.Fatalf("profile query plan: %v", plan)
	}
	if _, err := s.SetMachineBudget(ctx, "default", "m1", &api.BudgetUpdate{Jobs: new(1)}, "admin"); err != nil {
		t.Fatal(err)
	}
	// A row a pre-release build queued without queued_at is repaired at the next open.
	if _, err := s.db.ExecContext(ctx, `UPDATE jobs SET queued_at = 0 WHERE id = 'jqueued'`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT queued_at FROM jobs WHERE id = 'jqueued'`).Scan(&queuedAt); err != nil || queuedAt != 1001 {
		t.Fatalf("queued_at repaired: %d %v", queuedAt, err)
	}
	if b, err := s.BudgetOverride(ctx, "default", "m1"); err != nil || b == nil || *b != (api.Budget{Jobs: 1}) {
		t.Fatalf("job limit after reopen: %+v %v", b, err)
	}
}

// Bytes a rolled-back transaction left at the end of a log file are overwritten, not kept.
func TestLogTailFromRollback(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s, err := Open(ctx, Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	spec := api.ProjectSpec{Project: "demo", Image: "registry.example.com/demo:1",
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "make", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}
	if _, err := s.ApplyProject(ctx, api.DefaultOrg, spec, false, "admin"); err != nil {
		t.Fatal(err)
	}
	res, err := s.Submit(ctx, api.DefaultOrg, store.Submission{Actor: "alice",
		Request: api.SubmitRequest{Project: "demo", Scope: "unit", Commit: strings.Repeat("a", 40)}})
	if err != nil {
		t.Fatal(err)
	}
	id := res.Job.ID
	f, err := os.OpenFile(s.logPath(api.DefaultOrg, id), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("JUNK FROM A ROLLED BACK WRITE\n")
	f.Close()

	if b, _, _, _ := s.ReadLog(ctx, api.DefaultOrg, id, 0, 1<<20); strings.Contains(string(b), "JUNK") {
		t.Fatalf("uncommitted bytes are visible: %q", b)
	}
	if _, err := s.Cancel(ctx, api.DefaultOrg, id, "", "alice", true); err != nil {
		t.Fatal(err)
	}
	b, _, size, err := s.ReadLog(ctx, api.DefaultOrg, id, 0, 1<<20)
	if err != nil || strings.Contains(string(b), "JUNK") || !strings.Contains(string(b), "cancelled by alice") || int64(len(b)) != size {
		t.Fatalf("log after append: %q (size %d) %v", b, size, err)
	}
}

// agents.list and work.list read recent and active jobs through indexes only, never a scan of jobs.
func TestAgentsQueryPlan(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "p.db"), LogDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkPlan(t, s, agentsQuery, "default", 0, agentsMaxJobs)
	checkPlan(t, s, workJobsQuery, "default", 0, "demo", workMaxJobs)
	checkPlanUses(t, s, "jobs_commit", workHeadJobsQuery, "default", "demo", 0, `["`+strings.Repeat("a", 40)+`"]`, workMaxJobs)
}

func checkPlan(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	checkPlanUses(t, s, "jobs_created jobs_finished jobs_state", query, args...)
}

// checkPlanUses fails when the query plan scans jobs or does not use each named index.
func checkPlanUses(t *testing.T, s *Store, indexes, query string, args ...any) {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), `EXPLAIN QUERY PLAN `+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	all := strings.Join(plan, "\n")
	if strings.Contains(all, "SCAN jobs") || slices.ContainsFunc(strings.Fields(indexes), func(ix string) bool { return !strings.Contains(all, ix) }) {
		t.Fatalf("plan:\n%s", all)
	}
}

// Unauthenticated join requests and polls that are refused, or still pending, never take the
// write lock: a flood of them cannot hold up the store.
func TestJoinRefusalsTakeNoWriteLock(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(context.Background(), Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	ask := func(name string) api.JoinAsk {
		return api.JoinAsk{Name: name, Budget: api.Budget{CPUs: 1, Memory: "1GiB"}, Platform: "linux/amd64", Version: "dev",
			TokenHash: api.HashSecret(api.NewSecret("plm_"))}
	}
	var reqs []api.MachineRequest
	for i := range store.MaxPendingJoinRequestsPerSource {
		r, err := s.RequestJoin(ctx, api.DefaultOrg, ask(fmt.Sprint("m", i)), "100.64.0.1", fmt.Sprint("s", i))
		if err != nil {
			t.Fatal(err)
		}
		reqs = append(reqs, r)
	}
	before := s.WriteTransactions()
	if _, err := s.RequestJoin(ctx, api.DefaultOrg, ask("over"), "100.64.0.1", "s"); !api.IsCode(err, api.CodeBusy) {
		t.Fatalf("over the cap: %v", err)
	}
	if _, err := s.RequestJoin(ctx, api.DefaultOrg, api.JoinAsk{Name: "bad name"}, "100.64.0.1", "s"); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("bad request: %v", err)
	}
	if _, err := s.CollectJoin(ctx, api.DefaultOrg, reqs[0].ID, "wrong"); !api.IsCode(err, api.CodeJoinExpired) {
		t.Fatalf("wrong secret: %v", err)
	}
	if st, err := s.CollectJoin(ctx, api.DefaultOrg, reqs[0].ID, "s0"); err != nil || st.State != api.RequestPending {
		t.Fatalf("pending: %+v %v", st, err)
	}
	if n := s.WriteTransactions() - before; n != 0 {
		t.Fatalf("%d write transactions for refused or pending calls", n)
	}
}

func TestReopenWithdrawnApproval(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	open := func() *Store {
		t.Helper()
		s, err := Open(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	const org = api.DefaultOrg
	spec := api.ProjectSpec{Project: "demo", Image: "example.org/demo:1", Scopes: map[string]api.ScopeSpec{"test": {Command: "test", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}
	if _, err := s.ApplyProject(ctx, org, spec, false, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestApproval(ctx, org, store.ApprovalInput{Project: "demo", Subject: "pr:1", Actor: "agent", Summary: "Original"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "ALTER TABLE approval_entries DROP COLUMN reason"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open()
	if _, err := s.WithdrawApproval(ctx, org, "demo", "pr:1", api.WithdrawRequest{Reason: "Incomplete"}, "admin", true); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open()
	defer s.Close()
	a, err := s.Approval(ctx, org, "demo", "pr:1")
	if err != nil || a.State != api.ApprovalDraft || len(a.History) != 2 || a.History[0].Summary != "Original" || a.History[1].Reason != "Incomplete" || a.History[1].By != "admin" {
		t.Fatalf("reopened: %+v %v", a, err)
	}
}

// A machine low on disk is told once: a restart of the server does not tell it again.
func TestDiskLowSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateInvite(ctx, "default", "code", time.Now().Add(time.Hour), nil, "admin"); err != nil {
		t.Fatal(err)
	}
	m, err := s.Join(ctx, "default", "code", api.JoinRequest{Name: "mac", Budget: api.Budget{CPUs: 4, Memory: "8GiB"},
		Platform: "darwin/arm64", Version: "test"}, "tok")
	if err != nil {
		t.Fatal(err)
	}
	free := int64(2 << 30)
	low := api.HostStats{DiskTotal: 60 << 30, DiskFree: &free}
	count := func(s *Store) int {
		evs, err := s.Events(ctx, "default", store.EventQuery{Types: []string{api.EvMachineDiskLow}})
		if err != nil {
			t.Fatal(err)
		}
		return len(evs)
	}
	for range 2 {
		if err := s.SetHostStats(ctx, "default", m.Name, low); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(s); n != 1 {
		t.Fatalf("%d disk_low events", n)
	}
	s.Close()
	if s, err = Open(ctx, opts); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetHostStats(ctx, "default", m.Name, low); err != nil {
		t.Fatal(err)
	}
	if n := count(s); n != 1 {
		t.Fatalf("after a restart: %d disk_low events", n)
	}
}

// u_p95 added to a database with measured runs is filled from their usage JSON, so profiles
// learn CPU from p95 at once; a run whose usage has none (or no usage at all) keeps 0 and
// learning falls back to its average.
func TestMigrateFillsP95(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`DROP INDEX jobs_profile_samples`) // a column an index holds cannot be dropped
	exec(`ALTER TABLE jobs DROP COLUMN u_p95`)
	for i, usage := range []string{`{"peak_memory":1073741824,"avg_cpus":2,"p95_cpus":5,"duration_ms":60000,"samples":10}`,
		`{"peak_memory":1073741824,"avg_cpus":3,"duration_ms":60000,"samples":10}`, ``} {
		samples := 10
		if usage == "" {
			samples = 0
		}
		exec(`INSERT INTO jobs (id, org, project, scope, commit_sha, project_ver, spec, labels, priority, dedupe_key, handoff,
			state, submitted_by, created_at, finished_at, class, cpus, mem, requires, profile_key, usage, u_samples, u_peak, u_cpu, u_ms)
			VALUES (?, 'default', 'p', 's', 'c', 1, '{}', '{}', 0, '', 0, 'passed', 'alice', ?, ?, '', 1, 1, '[]', 'p/s', ?, ?, 1073741824, ?, 60000)`,
			fmt.Sprint("j", i), 1000+i, 2000+i, usage, samples, 2+i)
	}
	s.Close()
	s, err = Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := map[string]float64{}
	rows, err := s.db.QueryContext(ctx, `SELECT id, u_p95 FROM jobs`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var p95 float64
		if err := rows.Scan(&id, &p95); err != nil {
			t.Fatal(err)
		}
		got[id] = p95
	}
	rows.Close()
	if got["j0"] != 5 || got["j1"] != 0 || got["j2"] != 0 {
		t.Fatalf("u_p95 filled from usage: %v", got)
	}
	ss, err := samplesByKey(ctx, s.db, "default", []string{"p/s"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	s2 := ss["p/s"]
	slices.SortFunc(s2, func(a, b sched.Sample) int { return cmp.Compare(a.AvgCPUs, b.AvgCPUs) })
	if len(s2) != 2 || s2[0].AvgCPUs != 2 || s2[0].P95CPUs != 5 || s2[1].AvgCPUs != 3 || s2[1].P95CPUs != 0 {
		t.Fatalf("samples carry p95: %+v", s2)
	}
}

// A machine whose container runtime broke is told once: a restart of the server does not tell
// it again.
func TestUnhealthySurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateInvite(ctx, "default", "code", time.Now().Add(time.Hour), nil, "admin"); err != nil {
		t.Fatal(err)
	}
	m, err := s.Join(ctx, "default", "code", api.JoinRequest{Name: "mac", Budget: api.Budget{CPUs: 4, Memory: "8GiB"},
		Platform: "darwin/arm64", Version: "test"}, "tok")
	if err != nil {
		t.Fatal(err)
	}
	sick := api.HostStats{RuntimeError: "Docker not responding: 503"}
	count := func(s *Store) int {
		evs, err := s.Events(ctx, "default", store.EventQuery{Types: []string{api.EvMachineUnhealthy}})
		if err != nil {
			t.Fatal(err)
		}
		return len(evs)
	}
	for range 2 {
		if err := s.SetHostStats(ctx, "default", m.Name, sick); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(s); n != 1 {
		t.Fatalf("%d unhealthy events", n)
	}
	s.Close()
	if s, err = Open(ctx, opts); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetHostStats(ctx, "default", m.Name, sick); err != nil {
		t.Fatal(err)
	}
	if n := count(s); n != 1 {
		t.Fatalf("after a restart: %d unhealthy events", n)
	}
}

// Removed workers are pruned by when they went, not when they started.
func TestPruneCloudWorkersByGoneAt(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s, err := Open(ctx, Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	put := func(name string, created, gone time.Time) {
		w := api.CloudWorker{Name: name, Provider: "p", State: api.WorkerGone, CreatedAt: created, GoneAt: &gone}
		if err := s.CreateCloudWorker(ctx, "default", w, nil); err != nil {
			t.Fatal(err)
		}
	}
	put("long-lived", now.Add(-30*24*time.Hour), now.Add(-time.Hour))
	put("old", now.Add(-10*24*time.Hour), now.Add(-9*24*time.Hour+123456789))
	if err := s.PruneCloudWorkers(ctx, "default", now.Add(-7*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	ws, err := s.CloudWorkers(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 1 || ws[0].Name != "long-lived" {
		t.Fatalf("after prune: %+v", ws)
	}
}

// TestBakeJoin: the VM of a release image's bake never joins; a prepared disk's build joins only
// as the machine of its record, and a refused join leaves its code unused.
func TestBakeJoin(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, err := Open(ctx, Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const org = api.DefaultOrg
	for _, w := range []api.CloudWorker{{Name: "vm-img", Bake: true}, {Name: "vm-warm", Bake: true, Warm: "demo"}} {
		w.Provider, w.State, w.CreatedAt = "p", api.WorkerStarting, time.Now()
		if err := s.CreateCloudWorker(ctx, org, w, nil); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateWorkerInvite(ctx, org, "code-"+w.Name, time.Now().Add(time.Hour), w.Name); err != nil {
			t.Fatal(err)
		}
	}
	join := func(code, name string) error {
		_, err := s.Join(ctx, org, code, api.JoinRequest{Name: name, Budget: api.Budget{CPUs: 2, Memory: "4GiB"}, Platform: "linux/amd64", Version: "test"}, "tok-"+name)
		return err
	}
	if err := join("code-vm-img", "vm-img"); err == nil || !strings.Contains(err.Error(), "image bake: it does not join") {
		t.Fatalf("release image's bake VM: %v", err)
	}
	if err := join("code-vm-warm", "elsewhere"); err == nil || !strings.Contains(err.Error(), "joins as machine vm-warm only") {
		t.Fatalf("a build under another name: %v", err)
	}
	if err := join("code-vm-warm", "vm-warm"); err != nil {
		t.Fatalf("a build as its record's machine: %v", err)
	}
}

// TestPinnedJob: a machine joined for an image build (its cloud record is a bake) takes only the
// job pinned to it (store.Submission.Pin), and that job goes to no other machine.
func TestPinnedJob(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, err := Open(ctx, Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const org = api.DefaultOrg
	spec := api.ProjectSpec{Project: "demo", Image: "example.org/demo:1", Scopes: map[string]api.ScopeSpec{
		"warm": {Command: "warm", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}},
		"test": {Command: "test", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}, Warm: &api.WarmSpec{Scope: "warm"}}
	if _, err := s.ApplyProject(ctx, org, spec, false, "admin"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"base", "vm-bake-1"} {
		if err := s.CreateInvite(ctx, org, "code-"+name, time.Now().Add(time.Hour), nil, "admin"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Join(ctx, org, "code-"+name, api.JoinRequest{Name: name, Budget: api.Budget{CPUs: 4, Memory: "8GiB"},
			Platform: "linux/amd64", Version: "test", Labels: []string{"linux"}}, "tok-"+name); err != nil {
			t.Fatal(err)
		}
	}
	// The server joins an image build's VM as its record's machine; the record is a bake.
	if err := s.CreateCloudWorker(ctx, org, api.CloudWorker{Name: "vm-bake-1", Provider: "p", State: api.WorkerJoined, Bake: true,
		CreatedAt: time.Now()}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE machines SET cloud_worker = 'vm-bake-1' WHERE name = 'vm-bake-1'`); err != nil {
		t.Fatal(err)
	}
	submit := func(scope, pin string) string {
		t.Helper()
		// One supersede key for all: a pinned job cancels no queued job, and none cancels it.
		req := api.SubmitRequest{Project: "demo", Scope: scope, Commit: strings.Repeat("a", 40), SupersedeKey: "branch=main"}
		if pin == "" && scope == "warm" {
			req.DedupeKey = new("demo/warm/" + strings.Repeat("a", 40) + "\x00pin=vm-bake-1") // what a pinned key once was
		}
		r, err := s.Submit(ctx, org, store.Submission{Request: req, Actor: "admin", Pin: pin, Tree: strings.Repeat("b", 40)})
		if err != nil {
			t.Fatal(err)
		}
		return r.Job.ID
	}
	// A pin names a joined image build's record of this org, or the job is refused.
	if err := s.CreateCloudWorker(ctx, org, api.CloudWorker{Name: "vm-overflow", Provider: "p", State: api.WorkerJoined, CreatedAt: time.Now()}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateCloudWorker(ctx, org, api.CloudWorker{Name: "vm-bake-0", Provider: "p", State: api.WorkerGone, Bake: true, CreatedAt: time.Now()}, nil); err != nil {
		t.Fatal(err)
	}
	// Draining: its build ended, and retire cancels what is pinned to it; nothing may be pinned after.
	if err := s.CreateCloudWorker(ctx, org, api.CloudWorker{Name: "vm-bake-2", Provider: "p", State: api.WorkerDraining, Bake: true, CreatedAt: time.Now()}, nil); err != nil {
		t.Fatal(err)
	}
	for pin, want := range map[string]string{"base": "no cloud worker base", "vm-overflow": "is no image build", "vm-bake-0": "is gone", "vm-bake-2": "is draining"} {
		req := api.SubmitRequest{Project: "demo", Scope: "warm", Commit: strings.Repeat("a", 40)}
		if _, err := s.Submit(ctx, org, store.Submission{Request: req, Actor: "admin", Pin: pin}); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("pinned to %s: %v, want %q", pin, err, want)
		}
	}
	if _, err := s.ApplyProject(ctx, "other", spec, false, "admin"); err != nil {
		t.Fatal(err)
	}
	req := api.SubmitRequest{Project: "demo", Scope: "warm", Commit: strings.Repeat("a", 40)}
	if _, err := s.Submit(ctx, "other", store.Submission{Request: req, Actor: "admin", Pin: "vm-bake-1"}); err == nil || !strings.Contains(err.Error(), "no cloud worker vm-bake-1") {
		t.Fatalf("pinned to another org's build: %v", err)
	}
	plain := submit("test", "")
	leases := map[string]string{}
	claim := func(m string) string {
		t.Helper()
		c, err := s.Claim(ctx, org, m, "")
		if err != nil {
			t.Fatal(err)
		}
		if c.Lease == nil {
			return ""
		}
		leases[c.Lease.JobID] = c.Lease.LeaseID
		return c.Lease.JobID
	}
	if got := claim("vm-bake-1"); got != "" {
		t.Fatalf("the build's machine took %s, a job not pinned to it", got)
	}
	unpinned := submit("warm", "")
	warm := submit("warm", "vm-bake-1")
	if warm == unpinned || submit("warm", "") != unpinned {
		t.Fatalf("a pinned submission joined an identical job, or one joined it: %s %s", warm, unpinned)
	}
	for _, want := range []string{plain, unpinned} {
		if got := claim("base"); got != want {
			t.Fatalf("base took %q, want %s", got, want)
		}
	}
	if got := claim("base"); got != "" {
		t.Fatalf("base took %s, a job pinned to another machine", got)
	}
	if got := claim("vm-bake-1"); got != warm {
		t.Fatalf("the build's machine took %q, want its pinned job %s", got, warm)
	}
	j, err := s.Job(ctx, org, warm)
	if err != nil || j.Pin != "vm-bake-1" || len(j.Spec.Requires) != 0 || j.DedupeKey != "" {
		t.Fatalf("pinned job: pin %q, requires %v, %v", j.Pin, j.Spec.Requires, err)
	}
	// A passed run is no result for a pinned job: it runs anyway, on its machine.
	if err := s.Report(ctx, org, "vm-bake-1", warm, leases[warm], api.Report{State: api.StatePassed, ExitCode: new(0)}); err != nil {
		t.Fatal(err)
	}
	again := submit("warm", "vm-bake-1")
	if j, err := s.Job(ctx, org, again); err != nil || j.State != api.StateQueued {
		t.Fatalf("a pinned job after a passed run of the same: %s %v", j.State, err)
	}
}
