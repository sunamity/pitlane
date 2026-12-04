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
		rows, err := t.QueryContext(ctx, `SELECT id FROM jobs WHERE org = ? AND finished_at IS NOT NULL AND finished_at < ?
			AND state IN ('passed', 'failed', 'cancelled', 'withdrawn', 'lost', 'error')`, org, ms(before))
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
			if _, err := t.ExecContext(ctx, `DELETE FROM jobs WHERE org = ? AND id = ?`, org, id); err != nil {
				return err
			}
		}
		return nil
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
