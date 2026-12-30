package sqlite

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// emit appends an event in the transaction and marks it as a change the scheduler decides on:
// a job, machine, project, settings or token change.
func (t *txn) emit(ctx context.Context, ev api.Event) error {
	t.sched = true
	return t.record(ctx, ev)
}

// record appends an event in the transaction and marks it as a change, but not one the
// scheduler decides on (join requests, work.updated, images): lease polls are not woken.
func (t *txn) record(ctx context.Context, ev api.Event) error {
	t.changed = true
	if ev.Labels == nil {
		ev.Labels = map[string]string{}
	}
	if ev.Data == nil {
		ev.Data = map[string]any{}
	}
	_, err := t.ExecContext(ctx, `INSERT INTO events (org, type, at, actor, job_id, machine, project, labels, data)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.Org, ev.Type, ms(t.now), ev.Actor, ev.JobID, ev.Machine, ev.Project, toJSON(ev.Labels), toJSON(ev.Data))
	return err
}

// jobEvent is an event about a job, carrying its labels (so consumers filter without a lookup)
// and its title, if any, in data.
func jobEvent(typ, actor string, j api.Job, data map[string]any) api.Event {
	if data == nil {
		data = map[string]any{}
	}
	if j.Title != "" {
		data["title"] = j.Title
	}
	if j.Group != "" {
		data["group"], data["shard"], data["shards"] = j.Group, j.Shard, j.Shards
	}
	if j.CachedFrom != "" {
		data["cached_from"] = j.CachedFrom
	}
	return api.Event{Org: j.Org, Type: typ, Actor: actor, JobID: j.ID, Machine: j.Machine, Project: j.Project, Labels: j.Labels, Data: data}
}

func (s *Store) Events(ctx context.Context, org string, q store.EventQuery) ([]api.Event, error) {
	return s.events(ctx, org, q, "ASC")
}

func (s *Store) LatestEvents(ctx context.Context, org string, q store.EventQuery) ([]api.Event, error) {
	return s.events(ctx, org, q, "DESC")
}

func (s *Store) events(ctx context.Context, org string, eq store.EventQuery, order string) ([]api.Event, error) {
	limit := eq.Limit
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	q := `SELECT seq, org, type, at, actor, job_id, machine, project, labels, data FROM events WHERE org = ? AND seq > ?`
	args := []any{org, eq.Since}
	if eq.Before > 0 {
		q += ` AND seq < ?`
		args = append(args, eq.Before)
	}
	if len(eq.Types) > 0 {
		q += ` AND type IN (` + placeholders(len(eq.Types)) + `)`
		for _, t := range eq.Types {
			args = append(args, t)
		}
	}
	if eq.Job != "" {
		q += ` AND job_id = ?`
		args = append(args, eq.Job)
	}
	q += ` ORDER BY seq ` + order + ` LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Event{}
	for rows.Next() {
		var ev api.Event
		var at int64
		var labels, data string
		if err := rows.Scan(&ev.Seq, &ev.Org, &ev.Type, &at, &ev.Actor, &ev.JobID, &ev.Machine, &ev.Project, &labels, &data); err != nil {
			return nil, err
		}
		ev.At = fromMs(at)
		ev.Labels = fromJSON[map[string]string](labels)
		ev.Data = fromJSON[map[string]any](data)
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *Store) Usage(ctx context.Context, org string, from, until time.Time) (api.Usage, error) {
	u := api.Usage{Since: from.UTC(), Until: until.UTC()}
	rows, err := s.db.QueryContext(ctx, `SELECT cpus, mem, started_at, finished_at, log_size, machine
		FROM jobs WHERE org = ? AND finished_at >= ? AND finished_at < ?`, org, ms(from), ms(until))
	if err != nil {
		return u, err
	}
	defer rows.Close()
	machines := map[string]bool{}
	for rows.Next() {
		var cpus float64
		var mem, finished, logSize int64
		var started sql.NullInt64
		var machine string
		if err := rows.Scan(&cpus, &mem, &started, &finished, &logSize, &machine); err != nil {
			return u, err
		}
		u.Jobs++
		u.LogBytes += logSize
		if machine != "" {
			machines[machine] = true
		}
		if started.Valid && finished > started.Int64 {
			secs := float64(finished-started.Int64) / 1000
			u.JobSeconds += secs
			u.CPUSeconds += cpus * secs
			u.GiBSeconds += float64(mem) / (1 << 30) * secs
		}
	}
	u.Machines = len(machines)
	return u, rows.Err()
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
