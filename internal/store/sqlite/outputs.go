package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// A job's outputs are a row of job_outputs, a table of their own: they can be tens of MiB, and
// in the job's row every read of a column behind them walked them all. jobs.outputs stays '{}';
// only releases before job_outputs wrote it, and MoveOutputs moves what they left. This file has
// the only statements that read or write either. Empty files ('') say the outputs were purged.

// movedOutputs is a job's outputs (j: its row), wherever they are: MoveOutputs may not have
// come to it yet. A cache hit without any has its source's: v0.12, run again after a downgrade,
// finds none to copy from a job already moved.
const movedOutputs = `COALESCE((SELECT files FROM job_outputs WHERE job = j.id), NULLIF(j.outputs, '{}'),
	(SELECT files FROM job_outputs WHERE job = j.cached_from), '{}')`

func (s *Store) Outputs(ctx context.Context, org, id string) (map[string][]byte, error) {
	var out string
	err := s.db.QueryRowContext(ctx, `SELECT `+movedOutputs+` FROM jobs j WHERE org = ? AND id = ?`, org, id).Scan(&out)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("job", id, "jobs.list")
	}
	m := fromJSON[map[string][]byte](out)
	if m == nil {
		m = map[string][]byte{}
	}
	return m, err
}

// putOutputs stores what a job wrote; a job without outputs has no row.
func (t *txn) putOutputs(ctx context.Context, id string, files map[string][]byte) error {
	if len(files) == 0 {
		return nil
	}
	_, err := t.ExecContext(ctx, `INSERT OR REPLACE INTO job_outputs (job, files) VALUES (?, ?)`, id, toJSON(files))
	return err
}

// copyOutputs gives job id the outputs of job from (a cache hit).
func (t *txn) copyOutputs(ctx context.Context, id, from string) error {
	_, err := t.ExecContext(ctx, `INSERT OR REPLACE INTO job_outputs (job, files)
		SELECT ?, files FROM (SELECT `+movedOutputs+` AS files FROM jobs j WHERE id = ?) WHERE files != '{}'`, id, from)
	return err
}

// moveSpan is how many jobs one MoveOutputs call looks at.
const moveSpan = 200

// unmovedQuery finds the newest job of a span with outputs in its row. octet_length reads a
// value's size from the row's header, not the value.
const unmovedQuery = `SELECT seq FROM jobs WHERE seq < ? AND seq >= ? AND octet_length(outputs) > 2 ORDER BY seq DESC LIMIT 1`

func (s *Store) MoveOutputs(ctx context.Context, before int64) (next int64, moved bool, err error) {
	if before <= 0 {
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM jobs`).Scan(&before); err != nil {
			return 0, false, err
		}
	}
	var seq int64
	err = s.db.QueryRowContext(ctx, unmovedQuery, before, before-moveSpan).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return max(before-moveSpan, 0), false, nil
	}
	if err != nil {
		return before, false, err
	}
	// One job per transaction: it holds the only connection for no longer than that job's size
	// takes, and the pages it frees hold the next one, so the file grows by one job at most.
	err = s.tx(ctx, func(t *txn) error {
		if _, err := t.ExecContext(ctx, `INSERT OR REPLACE INTO job_outputs (job, files) SELECT id, outputs FROM jobs WHERE seq = ?`, seq); err != nil {
			return err
		}
		_, err := t.ExecContext(ctx, `UPDATE jobs SET outputs = '{}' WHERE seq = ?`, seq)
		return err
	})
	if err != nil {
		return seq, false, fmt.Errorf("job seq %d: %w", seq, err)
	}
	return seq, true, nil
}

// purgeableQuery finds the jobs whose outputs PurgeOutputs deletes: ?2 and ?3 are its cutoffs.
// The last term keeps a source that a hit without a copy of its own still shows (movedOutputs).
const purgeableQuery = `SELECT id FROM jobs INDEXED BY jobs_finished WHERE org = ?1 AND finished_at < ?2
	AND (finished_at < ?3 OR state != 'passed' OR fingerprint = '' OR cached_from != '')
	AND EXISTS (SELECT 1 FROM job_outputs o WHERE o.job = jobs.id AND octet_length(o.files) > 0)
	AND id NOT IN (SELECT cached_from FROM jobs h INDEXED BY jobs_finished WHERE org = ?1 AND finished_at >= ?2 AND cached_from != ''
		AND NOT EXISTS (SELECT 1 FROM job_outputs o WHERE o.job = h.id))
	ORDER BY finished_at`

func (s *Store) PurgeOutputs(ctx context.Context, org string, before, cachedBefore time.Time) (int, error) {
	ids, err := s.purgeableOutputs(ctx, org, before, cachedBefore)
	if err != nil {
		return 0, err
	}
	for n, id := range ids {
		// One job at a time, with a rest as long as it took: freeing large outputs reads them, and
		// the first pass after outputs_retention is set may free most of the database.
		at := time.Now()
		if _, err := s.db.ExecContext(ctx, `UPDATE job_outputs SET files = '' WHERE job = ?`, id); err != nil {
			return n, err
		}
		select {
		case <-ctx.Done():
			return n + 1, ctx.Err()
		case <-time.After(time.Since(at)):
		}
	}
	return len(ids), nil
}

func (s *Store) purgeableOutputs(ctx context.Context, org string, before, cachedBefore time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, purgeableQuery, org, ms(before), ms(cachedBefore))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
