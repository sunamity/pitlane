package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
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

func (s *Store) PutCloudConfig(ctx context.Context, org string, c api.CloudConfig, actor string, prepare func(api.CloudConfig, []api.CloudWorker) (api.CloudConfig, error)) (api.CloudConfig, error) {
	err := s.tx(ctx, func(t *txn) error {
		if prepare != nil {
			err := t.checkCloud(ctx, org, func(old api.CloudConfig, live []api.CloudWorker) error {
				var err error
				c, err = prepare(old, live)
				return err
			})
			if err != nil {
				return err
			}
		}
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
	return c, err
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

// cloudWorker reads a worker record in t.
func (t *txn) cloudWorker(ctx context.Context, org, name string) (api.CloudWorker, error) {
	var body string
	err := t.QueryRowContext(ctx, `SELECT body FROM cloud_workers WHERE org = ? AND name = ?`, org, name).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return api.CloudWorker{}, notFound("cloud worker", name, "cloud.status")
	}
	return fromJSON[api.CloudWorker](body), err
}

func (t *txn) putCloudWorker(ctx context.Context, org string, w api.CloudWorker) error {
	_, err := t.ExecContext(ctx, `UPDATE cloud_workers SET body = ? WHERE org = ? AND name = ?`, toJSON(w), org, w.Name)
	return err
}

// liveCloudWorkers are the org's worker records that are not gone.
func (t *txn) liveCloudWorkers(ctx context.Context, org string) ([]api.CloudWorker, error) {
	rows, err := t.QueryContext(ctx, `SELECT body FROM cloud_workers WHERE org = ? AND json_extract(body, '$.state') != ?`, org, api.WorkerGone)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.CloudWorker
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		out = append(out, fromJSON[api.CloudWorker](body))
	}
	return out, rows.Err()
}

func (t *txn) emitCloud(ctx context.Context, org string, ev *api.Event) error {
	if ev == nil {
		return nil
	}
	ev.Org = org
	return t.emit(ctx, *ev)
}

// checkCloud calls check, if any, with the org's config and live workers as they are in t.
func (t *txn) checkCloud(ctx context.Context, org string, check func(api.CloudConfig, []api.CloudWorker) error) error {
	if check == nil {
		return nil
	}
	c, err := cloudConfig(ctx, t, org)
	if err != nil {
		return err
	}
	live, err := t.liveCloudWorkers(ctx, org)
	if err != nil {
		return err
	}
	return check(c, live)
}

func (s *Store) CreateCloudWorker(ctx context.Context, org string, w api.CloudWorker, admit func(api.CloudConfig, []api.CloudWorker) error) error {
	return s.tx(ctx, func(t *txn) error {
		if err := t.checkCloud(ctx, org, admit); err != nil {
			return err
		}
		res, err := t.ExecContext(ctx, `INSERT INTO cloud_workers (org, name, created_at, body) VALUES (?, ?, ?, ?) ON CONFLICT (org, name) DO NOTHING`,
			org, w.Name, ms(w.CreatedAt), toJSON(w))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return api.E(api.CodeConflict, "", "cloud worker %s exists already", w.Name)
		}
		return nil
	})
}

// stepRefused is a step that does not fit the record as it is now.
func stepRefused(w api.CloudWorker, what string) error {
	return api.E(api.CodeConflict, "", "cloud worker %s is %s: %s", w.Name, w.State, what)
}

func (s *Store) CloudWorkerStep(ctx context.Context, org, name string, st store.WorkerStep) (api.CloudWorker, error) {
	var out api.CloudWorker
	var forget string
	err := s.tx(ctx, func(t *txn) error {
		w, err := t.cloudWorker(ctx, org, name)
		if err != nil {
			return err
		}
		out = w
		var machine, mstate string
		if err := t.QueryRowContext(ctx, `SELECT name, state FROM machines WHERE org = ? AND cloud_worker = ?`, org, name).Scan(&machine, &mstate); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		was := toJSON(w)
		if w.State == api.WorkerGone {
			return stepRefused(w, "gone is final")
		}
		switch st.Kind {
		case store.StepNote:
			state, id, gone := w.State, w.ID, w.GoneAt
			if st.Note != nil {
				st.Note(&w)
			}
			w.State, w.ID, w.GoneAt = state, id, gone
		case store.StepStarted:
			if w.ID != "" && w.ID != st.ID {
				return stepRefused(w, "it has VM "+w.ID+" already")
			}
			w.ID = st.ID
			if w.State == api.WorkerCreating {
				w.State = api.WorkerStarting
			}
		case store.StepJoined:
			if w.State != api.WorkerStarting || machine == "" || w.Bake {
				return stepRefused(w, "not a started worker with a machine")
			}
			w.State = api.WorkerJoined
		case store.StepDrain:
			w.State, w.Reason = api.WorkerDraining, st.Reason
			if machine != "" && mstate != sched.Draining {
				if err := t.setMachineState(ctx, org, machine, sched.Draining, cloudActorName); err != nil {
					return err
				}
			}
		case store.StepRelease:
			if w.State != api.WorkerDraining {
				return stepRefused(w, "release needs draining first")
			}
			if machine != "" {
				running := 0
				if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE org = ? AND machine = ? AND state = ?`, org, machine, api.StateRunning).Scan(&running); err != nil {
					return err
				}
				if running > 0 && !st.Force {
					return api.E(api.CodeBusy, "", "cloud worker %s runs %d job(s)", name, running)
				}
				if err := t.removeMachine(ctx, org, machine, cloudActorName); err != nil {
					return err
				}
				forget = machine
			}
		case store.StepGone:
			if w.State != api.WorkerDraining || machine != "" {
				return stepRefused(w, "gone needs draining and its machine released first")
			}
			w.State, w.Reason, w.LastError, w.GoneAt = api.WorkerGone, st.Reason, "", new(t.now)
		default:
			return fmt.Errorf("unknown worker step %d", st.Kind)
		}
		out = w
		if toJSON(w) == was && st.Event == nil {
			return nil // nothing changed: a pass that finds a draining worker still busy writes nothing
		}
		if err := t.putCloudWorker(ctx, org, w); err != nil {
			return err
		}
		return t.emitCloud(ctx, org, st.Event)
	})
	if forget != "" {
		s.forgetHost(org, forget)
	}
	return out, err
}

// workerOf is the cloud worker of machine and its record's state ("" for a machine that is no
// cloud worker; state "" when the record is missing).
func (t *txn) workerOf(ctx context.Context, org, machine string) (worker, state string, err error) {
	err = t.QueryRowContext(ctx, `SELECT m.cloud_worker, coalesce(json_extract(w.body, '$.state'), '') FROM machines m
		LEFT JOIN cloud_workers w ON w.org = m.org AND w.name = m.cloud_worker WHERE m.org = ? AND m.name = ?`, org, machine).Scan(&worker, &state)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return worker, state, err
}

// cloudActorName is the actor of what the cloud loop's steps do to machines.
const cloudActorName = "cloud"

// joinedCloudWorker marks the worker of a machine that just joined as joined, in the join's
// transaction: the machine may take jobs at once.
func (t *txn) joinedCloudWorker(ctx context.Context, org, worker, machine string) error {
	w, err := t.cloudWorker(ctx, org, worker)
	if err != nil {
		return err
	}
	if w.Bake {
		return api.E(api.CodeInviteInvalid, "", "%s is the VM of an image bake: it does not join", worker)
	}
	if w.State != api.WorkerCreating && w.State != api.WorkerStarting {
		return nil
	}
	w.State, w.JoinedAt = api.WorkerJoined, new(t.now)
	w.BootS = w.JoinedAt.Sub(w.CreatedAt).Seconds()
	if err := t.putCloudWorker(ctx, org, w); err != nil {
		return err
	}
	return t.emit(ctx, api.Event{Org: org, Type: api.EvCloudWorkerJoined, Actor: cloudActorName, Machine: machine,
		Data: map[string]any{"provider": w.Provider, "size": w.Size, "boot_s": w.BootS, "image": w.Image}})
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
