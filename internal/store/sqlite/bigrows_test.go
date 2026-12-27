package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// Reads on hot paths use an index, never every job: the learned-profile query reads only its
// covering index, and the pin filter and the lookups by group, dedupe, supersede key and
// fingerprint use their own. Columns added later (u_*, pin, group_id, ...) sit after outputs in
// the row, so a read from the table walks each job's outputs.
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
	// The pin filter of job lists has an index of its own (pin sits after outputs too).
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

// With hundreds of jobs holding large outputs, job lists, label filters and the learned
// profiles read after a job ends stay cheap: none of them reads the rows' outputs, except the
// full rows of the page a list returns.
func TestBigOutputsReadsStayCheap(t *testing.T) {
	if testing.Short() || race {
		t.Skip("writes 2.5 GB and times reads: not under -short or -race")
	}
	const n, size = 500, 5 << 20
	ctx := context.Background()
	s, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "p.db"), LogDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	big := `{"build.tar.xz":"` + strings.Repeat("A", size) + `"}`
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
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
			usage, u_samples, u_peak, u_cpu, u_p95, u_ms, outputs)
			VALUES (?, 'default', 'p', 'e2e', 'c', 1, '{}', ?, 0, '', 0, ?, 'alice', ?, ?, ?, '', 1, 1, '[]', ?, '{}', 10, ?, 2, 3, 60000, ?)`,
			fmt.Sprintf("j%04d", i), labels, state, 1000+i, 1500+i, 2000+i, fmt.Sprintf("p/e2e/%d", i%3), int64(1<<30)+int64(i), big); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	cheap := func(what string, limit time.Duration, f func() error) {
		t.Helper()
		start := time.Now()
		if err := f(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if d := time.Since(start); d > limit {
			t.Errorf("%s took %s, want at most %s", what, d, limit)
		} else {
			t.Logf("%s: %s", what, d)
		}
	}
	cheap("newest 5 jobs", time.Second, func() error {
		jobs, err := s.Jobs(ctx, "default", api.JobFilter{Limit: 5})
		if err == nil && (len(jobs) != 5 || jobs[0].ID != "j0499" || jobs[4].ID != "j0495") {
			err = fmt.Errorf("got %d jobs, first %v", len(jobs), jobs)
		}
		return err
	})
	cheap("newest 5 failed jobs", time.Second, func() error {
		jobs, err := s.Jobs(ctx, "default", api.JobFilter{States: []string{api.StateFailed}, Limit: 5})
		if err == nil && (len(jobs) != 5 || jobs[0].ID != "j0495" || jobs[0].State != api.StateFailed) {
			err = fmt.Errorf("got %d jobs", len(jobs))
		}
		return err
	})
	cheap("label filter matching the oldest job only", time.Second, func() error {
		jobs, err := s.Jobs(ctx, "default", api.JobFilter{Labels: map[string]string{"requester": "oldest"}, Limit: 5})
		if err == nil && (len(jobs) != 1 || jobs[0].ID != "j0000") {
			err = fmt.Errorf("got %v", jobs)
		}
		return err
	})
	cheap("learned profiles of every key after a job end", 500*time.Millisecond, func() error {
		s.invalidate(true)
		ss, err := samplesByKey(ctx, s.db, "default", []string{"p/e2e/0", "p/e2e/1", "p/e2e/2"}, 20)
		if err == nil {
			for k, v := range ss {
				if len(v) != 20 {
					err = fmt.Errorf("%s: %d samples, want 20", k, len(v))
				}
			}
			// Key 2's runs are j0002, j0005 … j0497: its newest 20 are j0440 … j0497, and each
			// run's peak is 1 GiB + its number.
			lo, hi := int64(1<<62), int64(0)
			for _, v := range ss["p/e2e/2"] {
				lo, hi = min(lo, v.PeakMem), max(hi, v.PeakMem)
			}
			if err == nil && (lo != int64(1<<30)+440 || hi != int64(1<<30)+497) {
				err = fmt.Errorf("p/e2e/2 samples span peaks %d to %d", lo, hi)
			}
		}
		return err
	})
}
