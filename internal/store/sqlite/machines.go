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
		spec, preemptible, preempt_for, cancel_req, profile_key, fair_key, mem_now FROM jobs WHERE org = ? AND state = 'running' ORDER BY seq`, org)
	if err != nil {
		return nil, info, err
	}
	defer rows.Close()
	for rows.Next() {
		var r runningRow
		var machine, spec string
		var started sql.NullInt64
		var declared, frozen sched.Resources
		var memNow int64
		var preemptFor string
		var cancelling bool
		if err := rows.Scan(&r.run.ID, &machine, &r.run.Project, &r.run.Priority, &declared.CPUs, &declared.Mem, &frozen.CPUs,
			&frozen.Mem, &r.run.Class, &started, &spec, &r.run.Preemptible, &preemptFor, &cancelling, &r.key, &r.fair, &memNow); err != nil {
			return nil, info, err
		}
		switch {
		case cancelling:
			r.run.Stop = sched.Stop{Reason: sched.StopCancel}
		case preemptFor != "":
			r.run.Stop = sched.Stop{Reason: sched.StopPreempt, For: preemptFor}
		}
		r.run.Need = declared
		if frozen.CPUs > 0 {
			r.run.Need = frozen
		}
		if started.Valid {
			r.run.Started = fromMs(started.Int64)
		}
		r.run.Timeout = time.Duration(fromJSON[api.JobSpec](spec).TimeoutSec) * time.Second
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
	name := strings.ToLower(strings.TrimSpace(req.Name))
	if !store.ValidName(name) {
		return api.Machine{}, api.E(api.CodeBadRequest, "", "machine name %q must match ^[a-z0-9][a-z0-9-_.]{0,62}$", req.Name)
	}
	if err := validBudget(req.Budget); err != nil {
		return api.Machine{}, err
	}
	var out api.Machine
	err := s.tx(ctx, func(t *txn) error {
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
		if name, err = t.freeMachineName(ctx, org, name); err != nil {
			return err
		}
		labels := append(slices.Clone(req.Labels), fromJSON[[]string](inviteLabels)...)
		labels = slices.Compact(slices.Sorted(slices.Values(labels)))
		if labels == nil {
			labels = []string{}
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO machines (org, name, cpus, memory, labels, platform, version, state, last_seen, joined_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, org, name, req.Budget.CPUs, req.Budget.Memory, toJSON(labels),
			req.Platform, req.Version, sched.Active, ms(t.now), ms(t.now)); err != nil {
			return err
		}
		tokName := store.MachineTokenPrefix + name
		if _, err := t.ExecContext(ctx, `DELETE FROM tokens WHERE org = ? AND name = ?`, org, tokName); err != nil {
			return err
		}
		tok := api.Token{Org: org, Name: tokName, Scopes: []string{api.ScopeMachine}}
		if err := t.insertToken(ctx, tok, tokenHash, name, tokName); err != nil {
			return err
		}
		if out, err = t.s.machine(ctx, t, org, name); err != nil {
			return err
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvMachineJoined, Actor: tokName, Machine: name,
			Data: map[string]any{"budget": out.Budget, "labels": out.Labels, "platform": out.Platform, "version": out.Version}})
	})
	return out, err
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
	budget, labels, version := tm.Budget, tm.Labels, tm.Version
	if budget != (api.Budget{}) {
		if err := validBudget(budget); err != nil {
			return err
		}
	}
	return s.tx(ctx, func(t *txn) error {
		t.sched = true // budget, labels or the memory in use may have moved
		q := `UPDATE machines SET last_seen = ?`
		args := []any{ms(t.now)}
		if budget != (api.Budget{}) {
			q += `, cpus = ?, memory = ?`
			args = append(args, budget.CPUs, budget.Memory)
		}
		if labels != nil {
			labels = slices.Compact(slices.Sorted(slices.Values(labels)))
			q += `, labels = ?`
			args = append(args, toJSON(labels))
		}
		if version != "" {
			q += `, version = ?`
			args = append(args, version)
		}
		res, err := t.ExecContext(ctx, q+` WHERE org = ? AND name = ?`, append(args, org, name)...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return notFound("machine", name, "machines.list")
		}
		for id, mem := range tm.JobMemory {
			if _, err := t.ExecContext(ctx, `UPDATE jobs SET mem_now = ? WHERE org = ? AND id = ? AND machine = ? AND state = 'running'`,
				max(mem, 0), org, id, name); err != nil {
				return err
			}
		}
		return nil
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
