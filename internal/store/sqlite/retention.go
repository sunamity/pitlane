package sqlite

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"
)

func (s *Store) Purge(ctx context.Context, org string, before time.Time) (int, error) {
	var ids []string
	err := s.tx(ctx, func(t *txn) error {
		// A group's jobs go together, once every one of them has ended before the cutoff.
		rows, err := t.QueryContext(ctx, `SELECT id FROM jobs WHERE org = ?1 AND finished_at IS NOT NULL AND finished_at < ?2
			AND state IN ('passed', 'failed', 'cancelled', 'withdrawn', 'lost', 'error')
			AND (group_id = '' OR group_id NOT IN (SELECT group_id FROM jobs WHERE org = ?1 AND group_id != ''
				AND (finished_at IS NULL OR finished_at >= ?2 OR state IN ('queued', 'running'))))`, org, ms(before))
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := t.ExecContext(ctx, `DELETE FROM requests WHERE org = ? AND job_id = ?`, org, id); err != nil {
				return err
			}
			t.learned = true // a purged run may have fed a profile
			// Its run outlives it as a daily total, so savings.report covers the whole history.
			if _, err := t.ExecContext(ctx, `INSERT INTO run_days (org, day, machine, cpus, mem, jobs, minutes)
				SELECT org, `+runDay+`, machine, cpus, mem, 1, `+runMinutes+` FROM jobs WHERE org = ? AND id = ? AND `+runCounted+`
				ON CONFLICT (org, day, machine, cpus, mem) DO UPDATE SET jobs = jobs + excluded.jobs, minutes = minutes + excluded.minutes`,
				org, id); err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `DELETE FROM jobs WHERE org = ? AND id = ?`, org, id); err != nil {
				return err
			}
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM job_groups WHERE org = ? AND id NOT IN (SELECT group_id FROM jobs WHERE group_id != '')`, org); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM requests WHERE org = ? AND job_id LIKE 'g%' AND job_id NOT IN (SELECT id FROM job_groups)`, org); err != nil {
			return err
		}
		// Fair-share usage no job added to since the cutoff has decayed away (one row per
		// requester, agent session or token, so sessions come and go).
		_, err = t.ExecContext(ctx, `DELETE FROM fair_usage WHERE org = ? AND at < ?`, org, ms(before))
		return err
	})
	if err != nil {
		return 0, err
	}
	// Log files go only after the rows are gone for good: a rolled-back purge keeps its logs.
	var errs []error
	for _, id := range ids {
		if err := os.Remove(s.logPath(org, id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return len(ids), errors.Join(errs...)
}

func (s *Store) Commits(ctx context.Context, org string) (map[string]map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT project, commit_sha FROM jobs WHERE org = ?`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var p, c string
		if err := rows.Scan(&p, &c); err != nil {
			return nil, err
		}
		if out[p] == nil {
			out[p] = map[string]bool{}
		}
		out[p][c] = true
	}
	return out, rows.Err()
}
