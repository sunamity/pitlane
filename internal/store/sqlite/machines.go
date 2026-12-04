package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

type machineView struct {
	api     api.Machine
	sched   sched.Machine
	running []runningRow
}

// runningRow is a running job as the scheduler sees it.
type runningRow struct {
	run  sched.Running
	key  string // profile key
	fair string // fairness key
}

type runningInfo struct {
	classes map[string]int // running jobs per class, all machines
}

// machineViews loads every machine of the org with its running jobs and the capacity they take:
// their scheduling cost, frozen when they were leased (the declared cost for jobs leased before
// costs were learned).
func machineViews(ctx context.Context, q querier, org string) (map[string]*machineView, runningInfo, error) {
	info := runningInfo{classes: map[string]int{}}
	rows, err := q.QueryContext(ctx, `SELECT name, cpus, memory, labels, platform, version, state, last_seen
		FROM machines WHERE org = ?`, org)
	if err != nil {
		return nil, info, err
	}
	views := map[string]*machineView{}
	for rows.Next() {
		m := api.Machine{Org: org, Jobs: []string{}}
		var labels string
		var seen int64
		if err := rows.Scan(&m.Name, &m.Budget.CPUs, &m.Budget.Memory, &labels, &m.Platform, &m.Version, &m.State, &seen); err != nil {
			rows.Close()
			return nil, info, err
		}
		m.Labels, m.LastSeen = fromJSON[[]string](labels), fromMs(seen)
		if m.Labels == nil {
			m.Labels = []string{}
		}
		mem, _ := api.ParseSize(m.Budget.Memory)
		views[m.Name] = &machineView{api: m, sched: sched.Machine{Name: m.Name, State: m.State,
			Budget: sched.Resources{CPUs: m.Budget.CPUs, Mem: mem}, Labels: m.Labels}}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, info, err
	}

	rows, err = q.QueryContext(ctx, `SELECT id, machine, project, priority, cpus, mem, sched_cpus, sched_mem, class, started_at,
		COALESCE(json_extract(spec, '$.timeout_s'), 0), preemptible, stop, stop_for, profile_key, fair_key, mem_now
		FROM jobs WHERE org = ? AND state = 'running' ORDER BY seq`, org)
	if err != nil {
		return nil, info, err
	}
	defer rows.Close()
	for rows.Next() {
		var r runningRow
		var machine string
		var started sql.NullInt64
		var declared, frozen sched.Resources
		var memNow, timeout int64
		if err := rows.Scan(&r.run.ID, &machine, &r.run.Project, &r.run.Priority, &declared.CPUs, &declared.Mem, &frozen.CPUs,
			&frozen.Mem, &r.run.Class, &started, &timeout, &r.run.Preemptible, &r.run.Stop.Reason, &r.run.Stop.For, &r.key, &r.fair, &memNow); err != nil {
			return nil, info, err
		}
		r.run.Need = declared
		if frozen.CPUs > 0 {
			r.run.Need = frozen
		}
		if started.Valid {
			r.run.Started = fromMs(started.Int64)
		}
		r.run.Timeout = time.Duration(timeout) * time.Second
		if r.run.Class != "" {
			info.classes[r.run.Class]++
		}
		r.run.Mem = max(r.run.Need.Mem, memNow) // it holds the larger of its scheduled and measured memory
		if v, ok := views[machine]; ok {
			v.sched.Used.CPUs += r.run.Need.CPUs
			v.sched.Used.Mem += r.run.Mem
			v.api.Jobs = append(v.api.Jobs, r.run.ID)
			v.running = append(v.running, r)
		}
	}
	return views, info, rows.Err()
}

func (s *Store) Machines(ctx context.Context, org string) ([]api.Machine, error) {
	views, _, err := machineViews(ctx, s.db, org)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]api.Machine, 0, len(views))
	for _, v := range views {
		out = append(out, v.export(now))
	}
	slices.SortFunc(out, func(a, b api.Machine) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (v *machineView) export(now time.Time) api.Machine {
	m := v.api
	free := v.sched.Free()
	m.FreeCPUs, m.FreeMem = free.CPUs, free.Mem
	m.Online = now.Sub(m.LastSeen) < store.OnlineWindow
	return m
}

func (s *Store) machine(ctx context.Context, q querier, org, name string) (api.Machine, error) {
	views, _, err := machineViews(ctx, q, org)
	if err != nil {
		return api.Machine{}, err
	}
	v, ok := views[name]
	if !ok {
		return api.Machine{}, notFound("machine", name, "machines.list")
	}
	return v.export(s.now()), nil
}

func validBudget(b api.Budget) error {
	if mem, err := api.ParseSize(b.Memory); b.CPUs <= 0 || err != nil || mem <= 0 {
		return api.E(api.CodeBadRequest, "", "budget needs cpus > 0 and a memory size like 16GiB (got %v cpus, %q)", b.CPUs, b.Memory)
	}
	return nil
}

func (s *Store) CreateInvite(ctx context.Context, org, hash string, expires time.Time, labels []string, actor string) error {
	if labels == nil {
		labels = []string{}
	}
	return s.tx(ctx, func(t *txn) error {
		if _, err := t.ExecContext(ctx, `INSERT INTO invites (hash, org, expires_at, labels, created_by) VALUES (?, ?, ?, ?, ?)`,
			hash, org, ms(expires), toJSON(labels), actor); err != nil {
			return err
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvMachineInvited, Actor: actor,
			Data: map[string]any{"expires_at": expires.UTC(), "labels": labels}})
	})
}

func (s *Store) Join(ctx context.Context, org, codeHash string, req api.JoinRequest, tokenHash string) (api.Machine, error) {
	name, err := machineName(req.Name)
	if err != nil {
		return api.Machine{}, err
	}
	if err := validBudget(req.Budget); err != nil {
		return api.Machine{}, err
	}
	var out api.Machine
	err = s.tx(ctx, func(t *txn) error {
		var expires int64
		var used sql.NullInt64
		var inviteLabels string
		err := t.QueryRowContext(ctx, `SELECT expires_at, used_at, labels FROM invites WHERE hash = ? AND org = ?`, codeHash, org).
			Scan(&expires, &used, &inviteLabels)
		if errors.Is(err, sql.ErrNoRows) || used.Valid || (err == nil && ms(t.now) >= expires) {
			return api.E(api.CodeInviteInvalid, "ask an admin for a new code (machines.invite)", "the join code is unknown, used or expired")
		}
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE invites SET used_at = ? WHERE hash = ?`, ms(t.now), codeHash); err != nil {
			return err
		}
		req.Name, req.Labels = name, append(slices.Clone(req.Labels), fromJSON[[]string](inviteLabels)...)
		out, err = t.addMachine(ctx, org, req, tokenHash)
		return err
	})
	return out, err
}

// addMachine creates a joined machine and its token, under req.Name or the next free variant of
// it, and emits machine.joined: the end of an invite join and of an approved join request.
func (t *txn) addMachine(ctx context.Context, org string, req api.JoinRequest, tokenHash string) (api.Machine, error) {
	name, err := t.freeMachineName(ctx, org, req.Name)
	if err != nil {
		return api.Machine{}, err
	}
	labels := slices.Compact(slices.Sorted(slices.Values(req.Labels)))
	if labels == nil {
		labels = []string{}
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO machines (org, name, cpus, memory, labels, platform, version, state, last_seen, joined_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, org, name, req.Budget.CPUs, req.Budget.Memory, toJSON(labels),
		req.Platform, req.Version, sched.Active, ms(t.now), ms(t.now)); err != nil {
		return api.Machine{}, err
	}
	tokName := store.MachineTokenPrefix + name
	if _, err := t.ExecContext(ctx, `DELETE FROM tokens WHERE org = ? AND name = ?`, org, tokName); err != nil {
		return api.Machine{}, err
	}
	tok := api.Token{Org: org, Name: tokName, Scopes: []string{api.ScopeMachine}}
	if err := t.insertToken(ctx, tok, tokenHash, name, tokName); err != nil {
		return api.Machine{}, err
	}
	m, err := t.s.machine(ctx, t, org, name)
	if err != nil {
		return api.Machine{}, err
	}
	return m, t.emit(ctx, api.Event{Org: org, Type: api.EvMachineJoined, Actor: tokName, Machine: name,
		Data: map[string]any{"budget": m.Budget, "labels": m.Labels, "platform": m.Platform, "version": m.Version}})
}

// freeMachineName returns name, or name-2, name-3… if it is taken.
func (t *txn) freeMachineName(ctx context.Context, org, name string) (string, error) {
	for i := 1; ; i++ {
		candidate := name
		if i > 1 {
			candidate = fmt.Sprintf("%s-%d", name, i)
		}
		var n int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM machines WHERE org = ? AND name = ?`, org, candidate).Scan(&n); err != nil {
			return "", err
		}
		if n == 0 {
			return candidate, nil
		}
	}
}

func (s *Store) TouchMachine(ctx context.Context, org, name string, tm store.Touch) error {
	if tm.Budget != (api.Budget{}) {
		if err := validBudget(tm.Budget); err != nil {
			return err
		}
	}
	return s.tx(ctx, func(t *txn) error {
		var old struct {
			budget       api.Budget
			labels, vers string
			last         int64
		}
		err := t.QueryRowContext(ctx, `SELECT cpus, memory, labels, version, last_seen FROM machines WHERE org = ? AND name = ?`, org, name).
			Scan(&old.budget.CPUs, &old.budget.Memory, &old.labels, &old.vers, &old.last)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound("machine", name, "machines.list")
		}
		if err != nil {
			return err
		}
		budget, labels, version := old.budget, old.labels, old.vers
		if tm.Budget != (api.Budget{}) {
			budget = tm.Budget
		}
		if tm.Labels != nil {
			labels = toJSON(slices.Compact(slices.Sorted(slices.Values(tm.Labels))))
		}
		if tm.Version != "" {
			version = tm.Version
		}
		// A scheduling change only if something the scheduler uses moved, or the machine is
		// back online.
		t.sched = budget != old.budget || labels != old.labels || version != old.vers ||
			t.now.Sub(fromMs(old.last)) >= store.OnlineWindow
		_, err = t.ExecContext(ctx, `UPDATE machines SET last_seen = ?, cpus = ?, memory = ?, labels = ?, version = ? WHERE org = ? AND name = ?`,
			ms(t.now), budget.CPUs, budget.Memory, labels, version, org, name)
		return err
	})
}

func (t *txn) seen(ctx context.Context, org, machine string) error {
	_, err := t.ExecContext(ctx, `UPDATE machines SET last_seen = ? WHERE org = ? AND name = ?`, ms(t.now), org, machine)
	return err
}

func (s *Store) SetMachineState(ctx context.Context, org, name, state, actor string) (api.Machine, error) {
	if state != sched.Active && state != sched.Draining && state != sched.Paused {
		return api.Machine{}, api.E(api.CodeBadRequest, "", "unknown machine state %q", state)
	}
	var out api.Machine
	err := s.tx(ctx, func(t *txn) error {
		res, err := t.ExecContext(ctx, `UPDATE machines SET state = ? WHERE org = ? AND name = ?`, state, org, name)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return notFound("machine", name, "machines.list")
		}
		if out, err = t.s.machine(ctx, t, org, name); err != nil {
			return err
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvMachineState, Actor: actor, Machine: name, Data: map[string]any{"state": state}})
	})
	return out, err
}

func (s *Store) RemoveMachine(ctx context.Context, org, name, actor string) error {
	return s.tx(ctx, func(t *txn) error {
		res, err := t.ExecContext(ctx, `DELETE FROM machines WHERE org = ? AND name = ?`, org, name)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return notFound("machine", name, "machines.list")
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM tokens WHERE org = ? AND machine = ?`, org, name); err != nil {
			return err
		}
		jobs, err := selectJobs(ctx, t, org, api.JobFilter{States: []string{api.StateRunning}}, 0)
		if err != nil {
			return err
		}
		for _, j := range jobs {
			if j.Machine != name {
				continue
			}
			if err := t.requeue(ctx, j, name+" was removed", actor); err != nil {
				return err
			}
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvMachineRemoved, Actor: actor, Machine: name})
	})
}
