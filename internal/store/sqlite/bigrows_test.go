package sqlite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// Reads on hot paths use an index, never every job: the learned-profile query reads only its
// covering index, and the pin filter and the lookups by group, dedupe, supersede key and
// fingerprint use their own.
func TestHotReadsUseIndexes(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "p.db"), LogDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	plan := queryPlan(t, s, samplesQuery(2), "default", "a", "b", 20)
	if !strings.Contains(plan, "USING COVERING INDEX jobs_profile_samples") || strings.Contains(plan, "SCAN jobs") {
		t.Fatalf("plan:\n%s", plan)
	}
	// The pin filter of job lists has an index of its own.
	where, args := jobFilterWhere("default", api.JobFilter{Pin: "w"})
	plan = queryPlan(t, s, `SELECT seq FROM jobs WHERE `+where+` ORDER BY seq DESC`, args...)
	if !strings.Contains(plan, "jobs_pin") {
		t.Fatalf("pin plan:\n%s", plan)
	}
	// Lookups by a key on the submit, join and finish paths use that key's partial index.
	for _, c := range []struct {
		name, query string
		args        []any
		want        []string
	}{
		{"active group", activeGroupQuery, []any{"default", "k"}, []string{"job_groups_dedupe", "jobs_group"}},
		{"group jobs", groupJobsQuery, []any{"default", "g"}, []string{"jobs_group"}},
		{"share group", shareGroupQuery, []any{"default", "g"}, []string{"jobs_group"}},
		{"group queued", groupQueuedQuery, []any{"default", "g", "j"}, []string{"jobs_group"}},
		{"supersede", supersedeQuery, []any{"default", "k", "j", "g", "g"}, []string{"jobs_supersede"}},
		{"active job", activeJobQuery, []any{"default", "k"}, []string{"jobs_dedupe"}},
		{"cache source", cacheSourceQuery, []any{"default", "f", 0}, []string{"jobs_fingerprint"}},
		{"flaky passed", flakyQuery[api.StatePassed], []any{"default", "f", "j"}, []string{"jobs_fingerprint"}},
		{"flaky failed", flakyQuery[api.StateFailed], []any{"default", "f", "j"}, []string{"jobs_fingerprint_failed"}},
		{"mark flaky passed", flakyMarkQuery[api.StatePassed], []any{"default", "f"}, []string{"jobs_fingerprint"}},
		{"mark flaky failed", flakyMarkQuery[api.StateFailed], []any{"default", "f"}, []string{"jobs_fingerprint_failed"}},
	} {
		plan := queryPlan(t, s, c.query, c.args...)
		for _, idx := range c.want {
			if !strings.Contains(plan, "INDEX "+idx+" ") {
				t.Errorf("%s: plan does not use %s:\n%s", c.name, idx, plan)
			}
		}
		if strings.Contains(plan, "AUTOMATIC") || strings.Contains(plan, "SCAN") {
			t.Errorf("%s: plan scans:\n%s", c.name, plan)
		}
	}
	// The Work view's jobs come in seq order, unsorted, down to a bound the indexes alone give.
	plan = queryPlan(t, s, workJobsQuery, "default", 0, "p", workMaxJobs)
	for _, want := range []string{"SEARCH jobs USING INTEGER PRIMARY KEY", "COVERING INDEX jobs_created", "COVERING INDEX jobs_finished", "COVERING INDEX jobs_state"} {
		if !strings.Contains(plan, want) {
			t.Errorf("work: plan lacks %s:\n%s", want, plan)
		}
	}
	if strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("work: plan sorts:\n%s", plan)
	}
}

func queryPlan(t *testing.T, s *Store, query string, args ...any) string {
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
	return strings.Join(plan, "\n")
}

const (
	bigJobs   = 40
	bigOutput = 512 << 10
)

// openBig opens a store with bigJobs jobs of project p, oldest first (j0000 …), whose outputs of
// bigOutput bytes are still in their rows, as releases before job_outputs left them.
func openBig(t *testing.T) (*Store, Options) {
	t.Helper()
	ctx := context.Background()
	opts := Options{Path: filepath.Join(t.TempDir(), "p.db"), LogDir: t.TempDir(), Now: func() time.Time { return time.UnixMilli(10_000) }}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range bigJobs {
		labels := `{}`
		if i == 0 {
			labels = `{"requester":"oldest"}` // a label filter that matches only the oldest job
		}
		state := "passed"
		if i%5 == 0 {
			state = "failed"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO jobs (id, org, project, scope, commit_sha, project_ver, spec, labels, priority,
			dedupe_key, handoff, state, submitted_by, created_at, started_at, finished_at, class, cpus, mem, requires, profile_key,
			usage, u_samples, u_peak, u_cpu, u_p95, u_ms, group_id, title, branch, outputs)
			VALUES (?, 'default', 'p', 'e2e', 'c', 1, '{}', ?, 0, '', 0, ?, 'alice', ?, ?, ?, '', 1, 1, '[]', ?, '{}', 10, ?, 2, 3, 60000, 'g', 'title', 'main', ?)`,
			bigJob(i), labels, state, 1000+i, 1500+i, 2000+i, fmt.Sprintf("p/e2e/%d", i%3), int64(1<<30)+int64(i), toJSON(bigFiles(i))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_groups (id, org, project, scope, commit_sha, project_ver, labels, priority, dedupe_key,
		submitted_by, created_at, shards, title, description, branch, repo) VALUES ('g', 'default', 'p', 'e2e', 'c', 1, '{}', 0, '', 'alice', 1000, 2, '', '', '', '')`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return s, opts
}

func bigJob(i int) string { return fmt.Sprintf("j%04d", i) }

func bigFiles(i int) map[string][]byte {
	return map[string][]byte{"shot.png": bytes.Repeat([]byte{byte(i)}, bigOutput*3/4)}
}

func wantBigOutputs(t *testing.T, s *Store) {
	t.Helper()
	for i := range bigJobs {
		out, err := s.Outputs(context.Background(), "default", bigJob(i))
		if err != nil || len(out) != 1 || !bytes.Equal(out["shot.png"], bigFiles(i)["shot.png"]) {
			t.Fatalf("outputs of %s: %d files, %v", bigJob(i), len(out), err)
		}
	}
}

// moveSome calls MoveOutputs until it moved n jobs or none is left.
func moveSome(t *testing.T, s *Store, n int) (moved int) {
	t.Helper()
	next := int64(0)
	for moved < n {
		var one bool
		var err error
		if next, one, err = s.MoveOutputs(context.Background(), next); err != nil {
			t.Fatal(err)
		}
		if one {
			moved++
		}
		if next == 0 {
			break
		}
	}
	return moved
}

// slimRows fails when a job's row holds outputs, or anything else large: reading a column walks
// the row up to it, so with a large value in jobs any query on the table can become slow.
func slimRows(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	var size string
	if err := s.db.QueryRowContext(ctx, `SELECT group_concat('COALESCE(octet_length("' || name || '"), 0)', ' + ') FROM pragma_table_info('jobs')`).Scan(&size); err != nil {
		t.Fatal(err)
	}
	var filled, largest int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE outputs != '{}'), COALESCE(MAX(`+size+`), 0) FROM jobs`).Scan(&filled, &largest); err != nil {
		t.Fatal(err)
	}
	if filled > 0 || largest > 64<<10 {
		t.Errorf("%d jobs have outputs in their row, the largest row has %d bytes: large values belong in a table of their own (outputs.go)", filled, largest)
	}
}

// Outputs that an earlier release left in the job rows move out one job at a time, newest first,
// across a restart, and can be read at every point. The file does not grow by a second copy.
func TestMoveOutputs(t *testing.T) {
	ctx := context.Background()
	s, opts := openBig(t)
	defer func() { s.Close() }()
	pages := func() (n int64) {
		t.Helper()
		if err := s.db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n * 4096
	}
	before := pages()
	wantBigOutputs(t, s)
	if n := moveSome(t, s, bigJobs/2); n != bigJobs/2 {
		t.Fatalf("moved %d", n)
	}
	wantBigOutputs(t, s)
	s.Close()
	var err error
	if s, err = Open(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if n := moveSome(t, s, bigJobs); n != bigJobs-bigJobs/2 {
		t.Fatalf("moved %d after a restart, want the other half", n)
	}
	slimRows(t, s)
	wantBigOutputs(t, s)
	if grown := pages() - before; grown > 4*bigOutput {
		t.Errorf("the database grew by %d bytes", grown)
	}
	if n := moveSome(t, s, 1); n != 0 {
		t.Fatal("moved a job again")
	}
	// A purge takes the outputs along.
	if n, err := s.Purge(ctx, "default", s.now()); err != nil || n != bigJobs {
		t.Fatalf("purged %d, %v", n, err)
	}
	var left int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_outputs`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d outputs left, %v", left, err)
	}
}

// After a downgrade, v0.12 copies nothing to a cache hit of a job whose outputs moved: the hit
// shows its source's. A hit with its own outputs, in the row or moved, keeps them.
func TestOutputsOfDowngradedCacheHit(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "p.db"), LogDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, j := range []struct{ id, from, outputs string }{
		{"source", "", `{"a.txt":"aGk="}`}, {"hit", "source", `{}`}, {"own", "source", `{"b.txt":"aGk="}`}, {"none", "", `{}`},
	} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO jobs (id, org, project, scope, commit_sha, project_ver, spec, labels, priority,
			dedupe_key, handoff, state, submitted_by, created_at, finished_at, class, cpus, mem, requires, cached_from, outputs)
			VALUES (?, 'default', 'p', 's', 'c', 1, '{}', '{}', 0, '', 0, 'passed', 'alice', 1, 2, '', 1, 1, '[]', ?, ?)`, j.id, j.from, j.outputs); err != nil {
			t.Fatal(err)
		}
	}
	check := func() {
		t.Helper()
		for id, want := range map[string]string{"source": "a.txt", "hit": "a.txt", "own": "b.txt", "none": ""} {
			out, err := s.Outputs(ctx, "default", id)
			if err != nil || len(out) != min(len(want), 1) || want != "" && string(out[want]) != "hi" {
				t.Errorf("outputs of %s: %v, %v; want %q", id, out, err, want)
			}
		}
	}
	// "source" moved, then v0.12 added the hits.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO job_outputs SELECT id, outputs FROM jobs WHERE id = 'source';
		UPDATE jobs SET outputs = '{}' WHERE id = 'source'`); err != nil {
		t.Fatal(err)
	}
	check()
	moveSome(t, s, 10)
	check()
	// "source" is past every cutoff, but "hit" is not and has no copy: its source's stay.
	if _, err := s.db.ExecContext(ctx, `UPDATE jobs SET finished_at = 100 WHERE id IN ('hit', 'own')`); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PurgeOutputs(ctx, "default", time.UnixMilli(50), time.UnixMilli(50)); err != nil || n != 0 {
		t.Fatalf("purged %d, %v", n, err)
	}
	check()
	if n, err := s.PurgeOutputs(ctx, "default", time.UnixMilli(200), time.UnixMilli(200)); err != nil || n != 2 {
		t.Fatalf("purged %d, %v; want source and own", n, err)
	}
}

// readBytes is how much this process has read so far, page cache included.
func readBytes(t *testing.T) (n int64) {
	t.Helper()
	b, err := os.ReadFile("/proc/self/io")
	if err != nil {
		t.Skip("counts bytes read in /proc/self/io: ", err)
	}
	if _, err := fmt.Sscanf(string(b), "rchar: %d", &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// No read of jobs but Outputs reads their outputs: each of these reads a small part of the
// bigJobs * bigOutput bytes there are, opening the database included.
func TestJobReadsSkipOutputs(t *testing.T) {
	ctx := context.Background()
	s, opts := openBig(t)
	defer func() { s.Close() }()
	moveSome(t, s, bigJobs)
	s.Close()
	cheap := func(what string, f func() error) {
		t.Helper()
		start := readBytes(t)
		if err := f(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if n := readBytes(t) - start; n > 2*bigOutput {
			t.Errorf("%s read %d bytes", what, n)
		}
	}
	cheap("open", func() (err error) {
		s, err = Open(ctx, opts)
		return err
	})
	from, until := time.UnixMilli(0), time.UnixMilli(10_000)
	cheap("work", func() error {
		w, err := s.Work(ctx, "default", api.Project{Name: "p"})
		if err == nil && len(w) == 0 {
			err = errors.New("no stages")
		}
		return err
	})
	cheap("agents", func() error {
		a, err := s.Agents(ctx, "default", from)
		if err == nil && len(a) == 0 {
			err = errors.New("no session")
		}
		return err
	})
	cheap("savings", func() error {
		r, err := s.Runs(ctx, "default", from, until)
		if err == nil && len(r) == 0 {
			err = errors.New("no runs")
		}
		return err
	})
	cheap("first run", func() error { _, err := s.FirstRun(ctx, "default"); return err })
	cheap("groups", func() error {
		g, err := s.Groups(ctx, "default", api.JobFilter{})
		if err == nil && len(g) != 1 {
			err = fmt.Errorf("%d groups", len(g))
		}
		return err
	})
	cheap("stats", func() error { _, err := s.JobStats(ctx, "default", api.JobFilter{Project: "p"}, from); return err })
	cheap("usage", func() error { _, err := s.Usage(ctx, "default", from, until); return err })
	cheap("profiles", func() error { _, err := s.Profiles(ctx, "default", ""); return err })
	cheap("commits", func() error { _, err := s.Commits(ctx, "default"); return err })
	cheap("scheduler", func() error {
		return s.tx(ctx, func(t *txn) error { _, err := t.loadBase(ctx, "default"); return err })
	})
	cheap("purgeable outputs", func() error {
		ids, err := s.purgeableOutputs(ctx, "default", until, until)
		if err == nil && len(ids) != bigJobs {
			err = fmt.Errorf("%d jobs", len(ids))
		}
		return err
	})
	cheap("reaper", func() error { _, err := s.Reap(ctx, "default"); return err })
	cheap("every job", func() error {
		jobs, err := s.Jobs(ctx, "default", api.JobFilter{Limit: bigJobs})
		if err == nil && (len(jobs) != bigJobs || jobs[0].ID != bigJob(bigJobs-1)) {
			err = fmt.Errorf("got %d jobs", len(jobs))
		}
		return err
	})
	cheap("newest 5 failed jobs", func() error {
		jobs, err := s.Jobs(ctx, "default", api.JobFilter{States: []string{api.StateFailed}, Limit: 5})
		if err == nil && (len(jobs) != 5 || jobs[0].ID != bigJob(bigJobs-5) || jobs[0].State != api.StateFailed) {
			err = fmt.Errorf("got %d jobs", len(jobs))
		}
		return err
	})
	cheap("label filter matching the oldest job only", func() error {
		jobs, err := s.Jobs(ctx, "default", api.JobFilter{Labels: map[string]string{"requester": "oldest"}, Limit: 5})
		if err == nil && (len(jobs) != 1 || jobs[0].ID != bigJob(0)) {
			err = fmt.Errorf("got %v", jobs)
		}
		return err
	})
	cheap("learned profiles of every key after a job end", func() error {
		s.invalidate(true)
		ss, err := samplesByKey(ctx, s.db, "default", []string{"p/e2e/0", "p/e2e/1", "p/e2e/2"}, 10)
		if err != nil {
			return err
		}
		for k, v := range ss {
			if len(v) != 10 {
				return fmt.Errorf("%s: %d samples, want 10", k, len(v))
			}
		}
		// Key 2's runs are j0002, j0005 … j0038: its newest 10 are j0011 … j0038, and each run's
		// peak is 1 GiB + its number.
		lo, hi := int64(1<<62), int64(0)
		for _, v := range ss["p/e2e/2"] {
			lo, hi = min(lo, v.PeakMem), max(hi, v.PeakMem)
		}
		if lo != int64(1<<30)+11 || hi != int64(1<<30)+38 {
			return fmt.Errorf("p/e2e/2 samples span peaks %d to %d", lo, hi)
		}
		return nil
	})
}
