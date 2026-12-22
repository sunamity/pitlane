package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
)

func (s *Store) CloudConfig(ctx context.Context, org string) (api.CloudConfig, error) {
	var body string
	err := s.db.QueryRowContext(ctx, `SELECT body FROM cloud_config WHERE org = ?`, org).Scan(&body)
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
	var body string
	err := q.QueryRowContext(ctx, `SELECT body FROM cloud_config WHERE org = ?`, org).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	c := fromJSON[api.CloudConfig](body)
	if !c.Enabled {
		return 0, nil
	}
	p, err := cloud.ParsePolicy(c)
	if err != nil {
		return 0, nil // the server refuses a config that does not parse; none is stored
	}
	return p.WaitExceeds, nil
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
		out = append(out, fromJSON[api.CloudWorker](body))
	}
	return out, rows.Err()
}

func (s *Store) PutCloudWorker(ctx context.Context, org string, w api.CloudWorker, ev *api.Event) error {
	return s.tx(ctx, func(t *txn) error {
		if _, err := t.ExecContext(ctx, `INSERT INTO cloud_workers (org, name, created_at, body) VALUES (?, ?, ?, ?)
			ON CONFLICT (org, name) DO UPDATE SET body = excluded.body`, org, w.Name, ms(w.CreatedAt), toJSON(w)); err != nil {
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
	_, err := s.db.ExecContext(ctx, `DELETE FROM cloud_workers WHERE org = ? AND json_extract(body, '$.state') = ?
		AND json_extract(body, '$.gone_at') IS NOT NULL AND created_at < ?`, org, api.WorkerGone, ms(before))
	return err
}

func (s *Store) CloudEvent(ctx context.Context, ev api.Event) error {
	return s.tx(ctx, func(t *txn) error { return t.emit(ctx, ev) })
}
