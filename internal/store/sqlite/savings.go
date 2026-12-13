package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/savings"
)

// A run counts once it started and finished, unless it was served from the cache. Its minutes are
// its run time rounded up to whole minutes, as hosted runners bill; its day is the UTC day it ended.
const (
	runCounted = `started_at IS NOT NULL AND finished_at IS NOT NULL AND finished_at > started_at AND cached_from = ''`
	runMinutes = `(finished_at - started_at + 59999) / 60000`
	runDay     = `date(finished_at / 1000, 'unixepoch')`
)

// Runs totals the runs that ended in [from, until): those of jobs still kept, by their end time,
// and those of purged jobs, by day (run_days). A zero from means the whole history.
func (s *Store) Runs(ctx context.Context, org string, from, until time.Time) ([]savings.Run, error) {
	var out []savings.Run
	scan := func(rows *sql.Rows, err error) error {
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r savings.Run
			if err := rows.Scan(&r.Day, &r.Machine, &r.CPUs, &r.Mem, &r.Jobs, &r.Minutes); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	}
	fromMs := int64(0)
	fromDay := ""
	if !from.IsZero() {
		fromMs, fromDay = ms(from), from.UTC().Format(time.DateOnly)
	}
	if err := scan(s.db.QueryContext(ctx, `SELECT `+runDay+`, machine, cpus, mem, COUNT(*), SUM(`+runMinutes+`)
		FROM jobs WHERE org = ? AND finished_at >= ? AND finished_at < ? AND `+runCounted+`
		GROUP BY 1, machine, cpus, mem`, org, fromMs, ms(until))); err != nil {
		return nil, err
	}
	err := scan(s.db.QueryContext(ctx, `SELECT day, machine, cpus, mem, jobs, minutes FROM run_days
		WHERE org = ? AND day >= ? AND day <= ?`, org, fromDay, until.UTC().Format(time.DateOnly)))
	return out, err
}

func (s *Store) FirstRun(ctx context.Context, org string) (time.Time, error) {
	var day sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT MIN(d) FROM (
		SELECT MIN(day) AS d FROM run_days WHERE org = ?1
		UNION ALL SELECT `+runDay+` FROM (SELECT MIN(finished_at) AS finished_at FROM jobs WHERE org = ?1 AND `+runCounted+`))`, org).Scan(&day)
	if err != nil || !day.Valid {
		return time.Time{}, err
	}
	return time.Parse(time.DateOnly, day.String)
}

func (s *Store) SavingsConfig(ctx context.Context, org string) (api.SavingsConfig, error) {
	var body string
	err := s.db.QueryRowContext(ctx, `SELECT body FROM savings_config WHERE org = ?`, org).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return api.SavingsConfig{}, nil
	}
	if err != nil {
		return api.SavingsConfig{}, err
	}
	return fromJSON[api.SavingsConfig](body), nil
}

func (s *Store) PutSavingsConfig(ctx context.Context, org string, c api.SavingsConfig, actor string) error {
	return s.tx(ctx, func(t *txn) error {
		if _, err := t.ExecContext(ctx, `INSERT INTO savings_config (org, body) VALUES (?, ?)
			ON CONFLICT (org) DO UPDATE SET body = excluded.body`, org, toJSON(c)); err != nil {
			return err
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvSavingsChanged, Actor: actor})
	})
}
