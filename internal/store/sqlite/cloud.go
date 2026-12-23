package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

func (s *Store) CloudConfig(ctx context.Context, org string) (api.CloudConfig, error) {
	return cloudConfig(ctx, s.db, org)
}

func cloudConfig(ctx context.Context, q querier, org string) (api.CloudConfig, error) {
	var body string
	err := q.QueryRowContext(ctx, `SELECT body FROM cloud_config WHERE org = ?`, org).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return api.CloudConfig{Providers: []api.CloudProvider{}}, nil
	}
	if err != nil {
		return api.CloudConfig{}, err
	}
	return fromJSON[api.CloudConfig](body), nil
}

// overflowAfter is the scheduler's Policy.OverflowAfter: the org's scale_up_when_wait_exceeds
// while its cloud workers are on, else 0.
func overflowAfter(ctx context.Context, q querier, org string) (time.Duration, error) {
	c, err := cloudConfig(ctx, q, org)
	if err != nil || !c.Enabled {
		return 0, err
	}
	d, _ := c.WaitExceeds() // the server stores only a config that parses
	return d, nil
}

func (s *Store) PutCloudConfig(ctx context.Context, org string, c api.CloudConfig, actor string) error {
	return s.tx(ctx, func(t *txn) error {
		t.sched = true // the scheduler's OverflowAfter
		if _, err := t.ExecContext(ctx, `INSERT INTO cloud_config (org, body) VALUES (?, ?)
			ON CONFLICT (org) DO UPDATE SET body = excluded.body`, org, toJSON(c)); err != nil {
			return err
		}
		names := []string{}
		for _, p := range c.Providers {
			names = append(names, p.Name)
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvCloudConfigChanged, Actor: actor,
			Data: map[string]any{"enabled": c.Enabled, "providers": names}})
	})
}

func (s *Store) CloudWorkers(ctx context.Context, org string) ([]api.CloudWorker, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT body FROM cloud_workers WHERE org = ? ORDER BY created_at DESC, name`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.CloudWorker{}
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		w := fromJSON[api.CloudWorker](body)
		if w.JoinedAt != nil {
			w.BootS = w.JoinedAt.Sub(w.CreatedAt).Seconds()
		}
		if w.FirstLeaseAt != nil {
			w.FirstLeaseS = w.FirstLeaseAt.Sub(w.CreatedAt).Seconds()
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// markCloudWorker records, the first time, when the cloud worker whose machine is machine
// joined or got its first job (field joined_at or first_lease_at), as it happens rather than
// when the cloud loop next looks.
func (t *txn) markCloudWorker(ctx context.Context, org, machine, field string) error {
	_, err := t.ExecContext(ctx, `UPDATE cloud_workers SET body = json_set(body, '$.'||?, ?)
		WHERE org = ? AND name = (SELECT cloud_worker FROM machines WHERE org = ? AND name = ? AND cloud_worker != '')
		AND coalesce(json_type(body, '$.'||?), 'null') = 'null'`, field, t.now.UTC().Format(time.RFC3339Nano), org, org, machine, field)
	return err
}

func (s *Store) PutCloudWorker(ctx context.Context, org string, w api.CloudWorker, ev *api.Event) error {
	return s.tx(ctx, func(t *txn) error {
		if _, err := t.ExecContext(ctx, `INSERT INTO cloud_workers (org, name, created_at, body) VALUES (?, ?, ?, ?)
			ON CONFLICT (org, name) DO UPDATE SET body = json_set(excluded.body,
				'$.joined_at', coalesce(json_extract(cloud_workers.body, '$.joined_at'), json_extract(excluded.body, '$.joined_at')),
				'$.first_lease_at', coalesce(json_extract(cloud_workers.body, '$.first_lease_at'), json_extract(excluded.body, '$.first_lease_at')))`,
			org, w.Name, ms(w.CreatedAt), toJSON(w)); err != nil {
			return err
		}
		if ev == nil {
			return nil
		}
		ev.Org = org
		return t.emit(ctx, *ev)
	})
}

func (s *Store) PruneCloudWorkers(ctx context.Context, org string, before time.Time) error {
	// By when it went, not when it started: a worker that ran for days stays in the history.
	_, err := s.db.ExecContext(ctx, `DELETE FROM cloud_workers WHERE org = ? AND json_extract(body, '$.state') = ?
		AND json_extract(body, '$.gone_at') IS NOT NULL AND unixepoch(json_extract(body, '$.gone_at')) < ?`, org, api.WorkerGone, before.Unix())
	return err
}

func (s *Store) CloudEvent(ctx context.Context, ev api.Event) error {
	return s.tx(ctx, func(t *txn) error { return t.emit(ctx, ev) })
}
