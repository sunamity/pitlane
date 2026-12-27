package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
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
	quar    quarantine // health.go
	disk    string     // a cloud worker's: the project whose prepared disk it booted from
}

// runningRow is a running job as the scheduler sees it.
type runningRow struct {
	run  sched.Running
	key  string // profile key
	fair string // fairness key
}

// machineViews loads every machine of the org with its running jobs and the capacity they take:
// their scheduling cost, frozen when they were leased (the declared cost for jobs leased before
// costs were learned).
func machineViews(ctx context.Context, q querier, org string) (map[string]*machineView, error) {
	// A cloud worker's record says whether it is an image build's VM, and which project's
	// prepared disk it booted from (a build's warm is the project it builds for: none).
	rows, err := q.QueryContext(ctx, `SELECT m.name, cpus, memory, job_limit, `+overrideCols+`, server_budget, labels, platform, version,
		state, last_seen, infra_streak, quarantine_since, quarantine_until, quarantine_wait, quarantine_reason, state_by, state_at, cloud_worker,
		coalesce(json_extract(w.body, '$.bake'), 0),
		CASE WHEN coalesce(json_extract(w.body, '$.bake'), 0) THEN '' ELSE coalesce(json_extract(w.body, '$.warm'), '') END,
		m.class_limits, coalesce(json_extract(w.body, '$.provider'), ''), coalesce(json_extract(w.body, '$.size'), '')
		FROM machines m LEFT JOIN cloud_workers w ON w.org = m.org AND w.name = m.cloud_worker WHERE m.org = ?`, org)
	if err != nil {
		return nil, err
	}
	views := map[string]*machineView{}
	sizeOf := map[string][2]string{} // a cloud worker's machine -> its provider and size
	for rows.Next() {
		m := api.Machine{Org: org, Jobs: []string{}}
		var own api.Budget
		var set api.Budget
		var labels string
		var seen, qSince, qUntil, qWait, stateAt int64
		var q quarantine
		var pinned bool // the VM of an image build: it runs its one pinned job (api.Job.Pin)
		var disk, limits, provider, size string
		if err := rows.Scan(&m.Name, &own.CPUs, &own.Memory, &own.Jobs, &set.CPUs, &set.Memory, &set.Jobs, &m.ServerBudget, &labels, &m.Platform, &m.Version,
			&m.State, &seen, &m.InfraErrors, &qSince, &qUntil, &qWait, &q.reason, &m.StateBy, &stateAt, &m.CloudWorker, &pinned, &disk,
			&limits, &provider, &size); err != nil {
			rows.Close()
			return nil, err
		}
		m.LimitsOverride = fromJSON[map[string]int](limits)
		m.ClassLimits = m.LimitsOverride
		if m.CloudWorker != "" && size != "" {
			sizeOf[m.Name] = [2]string{provider, size}
		}
		m.Budget, m.MachineBudget = own, &own
		if set != (api.Budget{}) {
			m.BudgetOverride = &set
			m.Budget = inForce(set, own, m.ServerBudget)
		}
		m.Labels, m.LastSeen = emptyIfNil(fromJSON[[]string](labels)), fromMs(seen)
		if stateAt > 0 {
			m.StateAt = new(fromMs(stateAt))
		}
		if qSince > 0 {
			q.since, q.until, q.wait = fromMs(qSince), fromMs(qUntil), time.Duration(qWait)*time.Millisecond
		}
		mem, _ := api.ParseSize(m.Budget.Memory)
		views[m.Name] = &machineView{api: m, quar: q, sched: sched.Machine{Name: m.Name, State: m.State,
			Budget: sched.Resources{CPUs: m.Budget.CPUs, Mem: mem}, JobLimit: m.Budget.Jobs, Labels: m.Labels,
			Provisioned: m.CloudWorker != "" && !pinned, Pinned: pinned, Limits: m.ClassLimits}, disk: disk}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(sizeOf) > 0 {
		if err := sizeLimits(ctx, q, org, views, sizeOf); err != nil {
			return nil, err
		}
	}

	rows, err = q.QueryContext(ctx, `SELECT id, machine, project, priority, cpus, mem, sched_cpus, sched_mem, class, started_at,
		COALESCE(json_extract(spec, '$.timeout_s'), 0), preemptible, stop, stop_for, profile_key, fair_key, mem_now
		FROM jobs WHERE org = ? AND state = 'running' ORDER BY seq`, org)
	if err != nil {
		return nil, err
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
			return nil, err
		}
		r.run.Need = declared
		if frozen.CPUs > 0 {
			r.run.Need = frozen
		}
		if started.Valid {
			r.run.Started = fromMs(started.Int64)
		}
		r.run.Timeout = time.Duration(timeout) * time.Second
		r.run.Mem = max(r.run.Need.Mem, memNow) // it holds the larger of its scheduled and measured memory
		r.run.MemNow = memNow
		if v, ok := views[machine]; ok {
			v.sched.Used.CPUs += r.run.Need.CPUs
			v.sched.Used.Mem += r.run.Mem
			v.api.Jobs = append(v.api.Jobs, r.run.ID)
			v.running = append(v.running, r)
		}
	}
	return views, rows.Err()
}

// inForce is the budget a machine is counted at when one is set on the server: that one, if its
// agent applies it; else no more than the machine's own, per CPU and memory, since that agent
// asks for work up to its own budget only.
func inForce(set, own api.Budget, applied bool) api.Budget {
	b := own.WithOverride(set)
	if applied || set.CPUs == 0 {
		return b
	}
	b.CPUs = min(set.CPUs, own.CPUs)
	setMem, err1 := api.ParseSize(set.Memory)
	ownMem, err2 := api.ParseSize(own.Memory)
	if err1 == nil && err2 == nil && ownMem < setMem {
		b.Memory = own.Memory
	}
	return b
}

func (s *Store) Machines(ctx context.Context, org string) ([]api.Machine, error) {
	views, err := machineViews(ctx, s.db, org)
	if err != nil {
		return nil, err
	}
	set, err := settings(ctx, s.db, org)
	if err != nil {
		return nil, err
	}
	now, floor := s.now(), store.MinFreeDisk(set)
	out := make([]api.Machine, 0, len(views))
	for _, v := range views {
		out = append(out, s.export(org, v, now, floor))
	}
	slices.SortFunc(out, func(a, b api.Machine) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// sizeLimits puts the class limits of each cloud worker's size (the cloud config's, as it is now)
// under the limits set on the server for its machine: sizeOf maps the machine to its provider and
// size.
func sizeLimits(ctx context.Context, q querier, org string, views map[string]*machineView, sizeOf map[string][2]string) error {
	c, err := cloudConfig(ctx, q, org)
	if err != nil {
		return err
	}
	bySize := map[[2]string]map[string]int{}
	for _, p := range c.Providers {
		for _, sz := range p.Sizes {
			if len(sz.Limits) > 0 {
				bySize[[2]string{p.Name, sz.Name}] = sz.Limits
			}
		}
	}
	for name, ps := range sizeOf {
		v, ok := views[name]
		if !ok || bySize[ps] == nil {
			continue
		}
		in := maps.Clone(bySize[ps])
		maps.Copy(in, v.api.LimitsOverride)
		v.api.ClassLimits, v.sched.Limits = in, in
	}
	return nil
}

func (s *Store) export(org string, v *machineView, now time.Time, floor int64) api.Machine {
	m := v.api
	free := v.sched.Free()
	m.FreeCPUs, m.FreeMem = free.CPUs, free.Mem
	if m.Budget.Jobs > 0 {
		m.FreeJobs = new(max(0, m.Budget.Jobs-len(m.Jobs)))
	}
	m.Online = now.Sub(m.LastSeen) < store.OnlineWindow
	m.Host = s.hostStats(org, m.Name, now)
	m.MinFreeDisk, m.DiskState = floor, api.DiskStateOf(m.Host, floor)
	if m.Host != nil && !m.Host.Stale {
		m.Unhealthy = m.Host.RuntimeError
	}
	m.Quarantine = v.quar.export(now)
	return m
}

func (s *Store) machine(ctx context.Context, q querier, org, name string) (api.Machine, error) {
	views, err := machineViews(ctx, q, org)
	if err != nil {
		return api.Machine{}, err
	}
	v, ok := views[name]
	if !ok {
		return api.Machine{}, notFound("machine", name, "machines.list")
	}
	set, err := settings(ctx, q, org)
	if err != nil {
		return api.Machine{}, err
	}
	return s.export(org, v, s.now(), store.MinFreeDisk(set)), nil
}

func (s *Store) CreateWorkerInvite(ctx context.Context, org, hash string, expires time.Time, worker string) error {
	return s.tx(ctx, func(t *txn) error { return insertInvite(ctx, t, org, hash, expires, nil, "cloud", worker) })
}

func insertInvite(ctx context.Context, t *txn, org, hash string, expires time.Time, labels []string, actor, worker string) error {
	_, err := t.ExecContext(ctx, `INSERT INTO invites (hash, org, expires_at, labels, created_by, cloud_worker) VALUES (?, ?, ?, ?, ?, ?)`,
		hash, org, ms(expires), toJSON(emptyIfNil(labels)), actor, worker)
	return err
}

func (s *Store) CreateInvite(ctx context.Context, org, hash string, expires time.Time, labels []string, actor string) error {
	labels = emptyIfNil(labels)
	return s.tx(ctx, func(t *txn) error {
		if err := insertInvite(ctx, t, org, hash, expires, labels, actor, ""); err != nil {
			return err
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvMachineInvited, Actor: actor,
			Data: map[string]any{"expires_at": expires.UTC(), "labels": labels}})
	})
}

func (s *Store) Join(ctx context.Context, org, codeHash string, req api.JoinRequest, tokenHash string) (api.Machine, error) {
	name, err := store.MachineName(req.Name)
	if err != nil {
		return api.Machine{}, err
	}
	if err := store.ValidBudget(req.Budget); err != nil {
		return api.Machine{}, err
	}
	var out api.Machine
	err = s.tx(ctx, func(t *txn) error {
		var expires int64
		var used sql.NullInt64
		var inviteLabels, worker string
		err := t.QueryRowContext(ctx, `SELECT expires_at, used_at, labels, cloud_worker FROM invites WHERE hash = ? AND org = ?`, codeHash, org).
			Scan(&expires, &used, &inviteLabels, &worker)
		if errors.Is(err, sql.ErrNoRows) || used.Valid || (err == nil && ms(t.now) >= expires) {
			return api.E(api.CodeInviteInvalid, "ask an admin for a new code (machines.invite)", "the join code is unknown, used or expired")
		}
		if err != nil {
			return err
		}
		if worker != "" {
			// A cloud worker joins only while its record waits for it: one the loop gave up on
			// (boot timeout, refused, removed) gets no machine token, whatever its code says. A
			// bake's VM never joins, but a prepared disk's build: that one joins under its record's
			// name only, the machine its pinned job runs on (sched.Machine.Pinned).
			w, err := t.cloudWorker(ctx, org, worker)
			if err == nil && w.Bake && w.Warm == "" {
				return api.E(api.CodeInviteInvalid, "", "%s is the VM of an image bake: it does not join", worker)
			}
			if err == nil && w.Bake {
				if free, ferr := t.freeMachineName(ctx, org, name); ferr != nil {
					return ferr
				} else if name != worker || free != name {
					return api.E(api.CodeInviteInvalid, "", "%s builds a prepared disk: it joins as machine %s only", worker, worker)
				}
			}
			if api.IsCode(err, api.CodeNotFound) || err == nil && w.State != api.WorkerCreating && w.State != api.WorkerStarting {
				return api.E(api.CodeInviteInvalid, "", "cloud worker %s is not waiting to join (it was removed)", worker)
			}
			if err != nil {
				return err
			}
		}
		if _, err := t.ExecContext(ctx, `UPDATE invites SET used_at = ? WHERE hash = ?`, ms(t.now), codeHash); err != nil {
			return err
		}
		req.Name, req.Labels = name, append(slices.Clone(req.Labels), fromJSON[[]string](inviteLabels)...)
		out, err = t.addMachine(ctx, org, req, tokenHash, worker)
		return err
	})
	return out, err
}

func (s *Store) TailnetKey(ctx context.Context, org, codeHash string, max int) error {
	return s.tx(ctx, func(t *txn) error {
		var expires int64
		var used sql.NullInt64
		var keys int
		// A cloud worker's code joins over the public listener only: it gets no Tailscale key.
		err := t.QueryRowContext(ctx, `SELECT expires_at, used_at, tailnet_keys FROM invites WHERE hash = ? AND org = ? AND cloud_worker = ''`, codeHash, org).
			Scan(&expires, &used, &keys)
		if errors.Is(err, sql.ErrNoRows) || used.Valid || (err == nil && ms(t.now) >= expires) {
			return api.E(api.CodeInviteInvalid, "ask an admin for a new join link (machines.invite)", "the join code is unknown, used or expired")
		}
		if err != nil {
			return err
		}
		if keys >= max {
			return api.E(api.CodeBusy, "ask an admin for a new join link (machines.invite)", "this join code already got %d Tailscale keys", keys)
		}
		if _, err := t.ExecContext(ctx, `UPDATE invites SET tailnet_keys = tailnet_keys + 1 WHERE hash = ? AND org = ?`, codeHash, org); err != nil {
			return err
		}
		return t.emit(ctx, api.Event{Org: org, Type: api.EvMachineTailnetKey, Actor: "join", Data: map[string]any{"n": keys + 1}})
	})
}

func (s *Store) UntailnetKey(ctx context.Context, org, codeHash string) error {
	return s.tx(ctx, func(t *txn) error {
		_, err := t.ExecContext(ctx, `UPDATE invites SET tailnet_keys = tailnet_keys - 1 WHERE hash = ? AND org = ? AND tailnet_keys > 0`, codeHash, org)
		return err
	})
}

// addMachine creates a joined machine and its token, under req.Name or the next free variant of
// it, and emits machine.joined: the end of an invite join and of an approved join request.
func (t *txn) addMachine(ctx context.Context, org string, req api.JoinRequest, tokenHash, worker string) (api.Machine, error) {
	name, err := t.freeMachineName(ctx, org, req.Name)
	if err != nil {
		return api.Machine{}, err
	}
	labels := emptyIfNil(slices.Compact(slices.Sorted(slices.Values(req.Labels))))
	if _, err := t.ExecContext(ctx, `INSERT INTO machines (org, name, cpus, memory, job_limit, labels, platform, version, state, last_seen, joined_at, cloud_worker)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, org, name, req.Budget.CPUs, req.Budget.Memory, req.Budget.Jobs, toJSON(labels),
		req.Platform, req.Version, sched.Active, ms(t.now), ms(t.now), worker); err != nil {
		return api.Machine{}, err
	}
	if worker != "" { // its joined_at, boot time and state, in this transaction
		if err := t.joinedCloudWorker(ctx, org, worker, name); err != nil {
			return api.Machine{}, err
		}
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
	if tm.Budget != (api.BudgetUpdate{}) {
		if err := store.ValidBudget(tm.Budget.Apply(api.Budget{})); err != nil {
			return err
		}
	}
	return s.tx(ctx, func(t *txn) error {
		var old struct {
			budget       api.Budget
			labels, vers string
			last         int64
			applied      bool
		}
		err := t.QueryRowContext(ctx, `SELECT cpus, memory, job_limit, labels, version, last_seen, server_budget FROM machines WHERE org = ? AND name = ?`, org, name).
			Scan(&old.budget.CPUs, &old.budget.Memory, &old.budget.Jobs, &old.labels, &old.vers, &old.last, &old.applied)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound("machine", name, "machines.list")
		}
		if err != nil {
			return err
		}
		// Older agents report CPU and memory only. Keep the approved job limit.
		budget, labels, version := tm.Budget.Apply(old.budget), old.labels, old.vers
		if tm.Labels != nil {
			labels = toJSON(slices.Compact(slices.Sorted(slices.Values(tm.Labels))))
		}
		if tm.Version != "" {
			version = tm.Version
		}
		// A scheduling change only if something the scheduler uses moved, or the machine is
		// back online.
		t.sched = budget != old.budget || labels != old.labels || version != old.vers || tm.ServerBudget != old.applied ||
			t.now.Sub(fromMs(old.last)) >= store.OnlineWindow
		_, err = t.ExecContext(ctx, `UPDATE machines SET last_seen = ?, cpus = ?, memory = ?, job_limit = ?, labels = ?, version = ?, server_budget = ?
			WHERE org = ? AND name = ?`, ms(t.now), budget.CPUs, budget.Memory, budget.Jobs, labels, version, tm.ServerBudget, org, name)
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
		if state != sched.Draining {
			// A cloud worker's machine works only while its worker does: once the worker drains
			// (it is being removed) nothing resumes it.
			worker, wstate, err := t.workerOf(ctx, org, name)
			if err != nil {
				return err
			}
			if worker != "" && wstate != api.WorkerJoined && wstate != api.WorkerStarting {
				return api.E(api.CodeConflict, "", "machine %s is cloud worker %s, which is %s: it is being removed", name, worker, cmp.Or(wstate, "gone"))
			}
		}
		if err := t.setMachineState(ctx, org, name, state, actor); err != nil {
			return err
		}
		if state == sched.Active { // a resume lifts a quarantine too
			if err := t.infraReset(ctx, org, name, actor, "resumed by "+actor); err != nil {
				return err
			}
		}
		var err error
		out, err = t.s.machine(ctx, t, org, name)
		return err
	})
	return out, err
}

// setMachineState sets a machine's state and emits machine.state.
func (t *txn) setMachineState(ctx context.Context, org, name, state, actor string) error {
	res, err := t.ExecContext(ctx, `UPDATE machines SET state = ?, state_by = ?, state_at = ? WHERE org = ? AND name = ?`,
		state, actor, ms(t.now), org, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return notFound("machine", name, "machines.list")
	}
	return t.emit(ctx, api.Event{Org: org, Type: api.EvMachineState, Actor: actor, Machine: name, Data: map[string]any{"state": state}})
}

func (s *Store) SetMachineBudget(ctx context.Context, org, name string, b *api.BudgetUpdate, actor string) (api.Machine, error) {
	query := `UPDATE machines SET cpus_override = NULL, memory_override = NULL, job_limit_override = NULL, class_limits = '' WHERE org = ? AND name = ?`
	args := []any{org, name}
	if b != nil {
		if b.CPUs != 0 || b.Memory != "" {
			if err := store.CheckBudget(b.Apply(api.Budget{})); err != nil {
				return api.Machine{}, err
			}
		} else if b.Jobs == nil || *b.Jobs < 0 {
			return api.Machine{}, api.E(api.CodeBadRequest, "", "give a non-negative jobs count")
		}
		query = `UPDATE machines SET cpus_override = COALESCE(NULLIF(?, 0), cpus_override),
			memory_override = COALESCE(NULLIF(?, ''), memory_override),
			job_limit_override = NULLIF(COALESCE(?, job_limit_override), 0) WHERE org = ? AND name = ?`
		args = []any{b.CPUs, b.Memory, b.Jobs, org, name}
	}
	var out api.Machine
	err := s.tx(ctx, func(t *txn) error {
		res, err := t.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return notFound("machine", name, "machines.list")
		}
		if out, err = t.s.machine(ctx, t, org, name); err != nil {
			return err
		}
		return t.emitBudget(ctx, org, name, out, actor)
	})
	return out, err
}

// emitBudget records machine.budget with what out has set on the server now.
func (t *txn) emitBudget(ctx context.Context, org, name string, out api.Machine, actor string) error {
	data := map[string]any{"machine_budget": out.MachineBudget}
	if out.BudgetOverride == nil && len(out.LimitsOverride) == 0 {
		data["reset"] = true
	}
	if out.BudgetOverride != nil {
		data["budget"] = *out.BudgetOverride
	}
	if len(out.LimitsOverride) > 0 {
		data["limits"] = out.LimitsOverride
	}
	return t.emit(ctx, api.Event{Org: org, Type: api.EvMachineBudget, Actor: actor, Machine: name, Data: data})
}

// SetMachineLimits changes the class limits set on the server for a machine: each class of limits
// gets its count (0: the machine never takes it), and a negative count removes the machine's own
// limit for that class. It emits machine.budget.
func (s *Store) SetMachineLimits(ctx context.Context, org, name string, limits map[string]int, actor string) (api.Machine, error) {
	for class := range limits {
		if !store.ValidName(class) {
			return api.Machine{}, api.E(api.CodeBadRequest, "", "limit %s: not a class name", class)
		}
	}
	var out api.Machine
	err := s.tx(ctx, func(t *txn) error {
		var raw string
		err := t.QueryRowContext(ctx, `SELECT class_limits FROM machines WHERE org = ? AND name = ?`, org, name).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound("machine", name, "machines.list")
		}
		if err != nil {
			return err
		}
		own := fromJSON[map[string]int](raw)
		if own == nil {
			own = map[string]int{}
		}
		for class, n := range limits {
			if n < 0 {
				delete(own, class)
			} else {
				own[class] = n
			}
		}
		raw = ""
		if len(own) > 0 {
			raw = toJSON(own)
		}
		if _, err := t.ExecContext(ctx, `UPDATE machines SET class_limits = ? WHERE org = ? AND name = ?`, raw, org, name); err != nil {
			return err
		}
		if out, err = t.s.machine(ctx, t, org, name); err != nil {
			return err
		}
		return t.emitBudget(ctx, org, name, out, actor)
	})
	return out, err
}

const overrideCols = `COALESCE(cpus_override, 0), COALESCE(memory_override, ''), COALESCE(job_limit_override, 0)`

func (s *Store) BudgetOverride(ctx context.Context, org, name string) (*api.Budget, error) {
	var b api.Budget
	err := s.db.QueryRowContext(ctx, `SELECT `+overrideCols+` FROM machines WHERE org = ? AND name = ?`, org, name).
		Scan(&b.CPUs, &b.Memory, &b.Jobs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("machine", name, "machines.list")
	}
	if err != nil || b == (api.Budget{}) {
		return nil, err
	}
	return &b, nil
}

func (s *Store) RemoveMachine(ctx context.Context, org, name, actor string) error {
	err := s.tx(ctx, func(t *txn) error { return t.removeMachine(ctx, org, name, actor) })
	if err == nil {
		s.forgetHost(org, name)
	}
	return err
}

// removeMachine deletes a machine and its token and requeues its running jobs; the caller
// forgets its host stats once the transaction is done.
func (t *txn) removeMachine(ctx context.Context, org, name, actor string) error {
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
}
