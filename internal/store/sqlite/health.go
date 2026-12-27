package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
	"github.com/sunamity/pitlane/internal/store"
)

// A machine's health (issue #57): whether its container runtime works, by its agent's check in
// each host sample (HostStats.RuntimeError); its infrastructure errors in a row (Report.Infra)
// and the quarantine they lead to; and the automatic retry, elsewhere, of a job that hit one.
// An unhealthy or quarantined machine takes no jobs, the way one its owner paused takes none:
// Claim gives it nothing, the scheduler counts it offline, if_idle does not count it.

// sickOf is why a fresh sample says its machine's container runtime does not work, "" if it
// works or the sample is stale.
func sickOf(h api.HostStats, now time.Time) string {
	if now.Sub(h.SampledAt) >= api.HostStatsStale {
		return ""
	}
	return h.RuntimeError
}

// unhealthy is the machines of the org whose fresh samples say their container runtime does not
// work, with why.
func (s *Store) unhealthy(org string, now time.Time) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out map[string]string
	for name, h := range s.host[org] {
		if why := sickOf(h, now); why != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[name] = why
		}
	}
	return out
}

// latchHealth records a machine's container runtime breaking or working again in its unhealthy
// column, with its event: once per change, not per sample, and not again after a restart. was is
// the column as last read (known: read at all).
func (s *Store) latchHealth(ctx context.Context, org, name string, h api.HostStats, was, known bool) error {
	if !known {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT unhealthy FROM machines WHERE org = ? AND name = ?`, org, name).Scan(&n)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // removed meanwhile
		}
		if err != nil {
			return err
		}
		was = n == 1
		s.rememberSick(org, name, was)
	}
	sick := h.RuntimeError != ""
	if sick == was {
		return nil
	}
	err := s.tx(ctx, func(t *txn) error {
		res, err := t.ExecContext(ctx, `UPDATE machines SET unhealthy = ? WHERE org = ? AND name = ? AND unhealthy = ?`,
			boolInt(sick), org, name, boolInt(was))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil // removed, or another sample recorded it
		}
		ev := api.Event{Org: org, Type: api.EvMachineHealthy, Machine: name, Data: map[string]any{}}
		if sick {
			ev.Type, ev.Data["reason"] = api.EvMachineUnhealthy, h.RuntimeError
		}
		return t.emit(ctx, ev)
	})
	if err == nil {
		s.rememberSick(org, name, sick)
	}
	return err
}

func (s *Store) rememberSick(org, name string, sick bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sick[org] == nil {
		s.sick[org] = map[string]bool{}
	}
	s.sick[org][name] = sick
}

// quarantine is a machine's quarantine as stored (machines.quarantine_*); since is zero when it
// is not quarantined.
type quarantine struct {
	since, until time.Time
	wait         time.Duration
	reason       string
}

func (q quarantine) on() bool { return !q.since.IsZero() }

// holds reports whether the quarantine keeps its machine from every job at now: until its trial.
func (q quarantine) holds(now time.Time) bool { return q.on() && now.Before(q.until) }

// apply takes a quarantined machine offline until its trial; then it may take one job, while it
// runs none (the trial).
func (q quarantine) apply(m *sched.Machine, now time.Time) {
	switch {
	case q.holds(now):
		if m.Online {
			m.Held = fmt.Sprintf("%s is quarantined for %s after infrastructure errors", m.Name, api.FormatWait(q.until.Sub(now)))
		}
		m.Online = false
	case q.on():
		m.JobLimit = 1
	}
}

func (q quarantine) export(now time.Time) *api.Quarantine {
	if !q.on() {
		return nil
	}
	return &api.Quarantine{Reason: q.reason, Since: q.since, Until: q.until, Wait: api.FormatWait(q.wait), Trial: !q.holds(now)}
}

// quarantineEnds is when the first quarantine of the org gives its machine a trial job (zero:
// none to come).
func (b *base) quarantineEnds(now time.Time) time.Time {
	var at time.Time
	for _, v := range b.views {
		if v.quar.holds(now) {
			at = earliest(at, v.quar.until)
		}
	}
	return at
}

// infraStrike counts an infrastructure error on machine, on an attempt claimed at claimed: the
// QuarantineAfter-th in a row quarantines it for QuarantineFirst; one on its trial job (claimed
// once the wait was over) quarantines it again for twice as long, at most QuarantineMax. An
// attempt claimed before the quarantine ended (one that was running when it began) is no trial.
func (t *txn) infraStrike(ctx context.Context, org, machine, reason string, claimed time.Time) error {
	var streak int
	var since, until, wait int64
	err := t.QueryRowContext(ctx, `SELECT infra_streak, quarantine_since, quarantine_until, quarantine_wait FROM machines
		WHERE org = ? AND name = ?`, org, machine).Scan(&streak, &since, &until, &wait)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // removed meanwhile
	}
	if err != nil {
		return err
	}
	streak++
	start := time.Duration(0)
	switch {
	case since > 0 && !t.now.Before(fromMs(until)) && !claimed.Before(fromMs(until)): // its trial failed
		start = min(2*time.Duration(wait)*time.Millisecond, api.QuarantineMax)
	case since == 0 && streak >= api.QuarantineAfter:
		start, since = api.QuarantineFirst, ms(t.now)
	}
	if start > 0 {
		until, wait = ms(t.now.Add(start)), start.Milliseconds()
	}
	if _, err := t.ExecContext(ctx, `UPDATE machines SET infra_streak = ?, quarantine_since = ?, quarantine_until = ?,
		quarantine_wait = ?, quarantine_reason = CASE WHEN ? > 0 THEN ? ELSE quarantine_reason END WHERE org = ? AND name = ?`,
		streak, since, until, wait, since, reason, org, machine); err != nil {
		return err
	}
	if start == 0 {
		return nil
	}
	return t.emit(ctx, api.Event{Org: org, Type: api.EvMachineQuarantined, Machine: machine, Data: map[string]any{
		"reason": reason, "errors": streak, "wait": api.FormatWait(start), "until": fromMs(until)}})
}

// infraReset records that machine works (a command started there, or someone resumed it): its
// infrastructure errors in a row start again from 0, and a quarantine lifts.
func (t *txn) infraReset(ctx context.Context, org, machine, actor, why string) error {
	var streak int
	var since int64
	err := t.QueryRowContext(ctx, `SELECT infra_streak, quarantine_since FROM machines WHERE org = ? AND name = ?`, org, machine).
		Scan(&streak, &since)
	if errors.Is(err, sql.ErrNoRows) || err == nil && streak == 0 && since == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE machines SET infra_streak = 0, quarantine_since = 0, quarantine_until = 0,
		quarantine_wait = 0, quarantine_reason = '' WHERE org = ? AND name = ?`, org, machine); err != nil {
		return err
	}
	if since == 0 {
		return nil
	}
	return t.emit(ctx, api.Event{Org: org, Type: api.EvMachineUnquarantined, Actor: actor, Machine: machine,
		Data: map[string]any{"reason": why}})
}

// infraError ends an attempt that failed with an infrastructure error on machine (Report.Infra):
// it counts toward the machine's quarantine (with strike), and the job runs again on a machine that has not
// failed it so, up to infra_retries times. The attempt stays in the job's history (its log
// marker and job.requeued). When it may not run again, or no other machine could ever run it, it
// ends in error with the reason; a cancel wins.
func (t *txn) infraError(ctx context.Context, j api.Job, machine, reason string, strike bool) error {
	actor := store.MachineTokenPrefix + machine
	claimed := t.now
	if j.StartedAt != nil {
		claimed = *j.StartedAt
	}
	if strike {
		if err := t.infraStrike(ctx, j.Org, machine, reason, claimed); err != nil {
			return err
		}
	}
	if j.CancelReq {
		return t.finish(ctx, j, api.StateCancelled, nil, j.Reason, actor)
	}
	set, err := settings(ctx, t, j.Org)
	if err != nil {
		return err
	}
	limit := store.InfraRetries(set)
	if j.InfraRetries >= limit {
		return t.finish(ctx, j, api.StateError, nil, reason, actor)
	}
	excluded := slices.Clone(j.InfraExcluded)
	if !slices.Contains(excluded, machine) {
		excluded = append(excluded, machine)
	}
	other, err := t.anotherMachine(ctx, j, excluded, store.SchedSettings(set).Policy.CPUOvercommit)
	if err != nil {
		return err
	}
	if other == "" {
		return t.finish(ctx, j, api.StateError, nil, reason+" (no other machine can run it)", actor)
	}
	if err := t.toQueue(ctx, j.ID); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `UPDATE jobs SET infra_retries = infra_retries + 1, infra_excluded = ? WHERE id = ?`,
		toJSON(excluded), j.ID); err != nil {
		return err
	}
	if err := t.marker(ctx, j.Org, j.ID, "infrastructure error on %s: %s; requeued for another machine (retry %d of %d; the attempt does not count)",
		machine, reason, j.InfraRetries+1, limit); err != nil {
		return err
	}
	return t.emit(ctx, jobEvent(api.EvJobRequeued, actor, j, map[string]any{"state": api.StateQueued, "attempt": j.Attempt,
		"reason": "infrastructure error on " + machine + ": " + reason, "infra": true, "excluded": excluded}))
}

// anotherMachine names a machine, other than the excluded ones, that could ever run j (its
// labels; a budget, CPU times the overcommit, that holds the cost it ran at), whatever its state
// or health now; "" when none.
func (t *txn) anotherMachine(ctx context.Context, j api.Job, excluded []string, overcommit float64) (string, error) {
	views, err := machineViews(ctx, t, j.Org)
	if err != nil {
		return "", err
	}
	need := j.SchedCost
	if need == nil {
		cpus, mem := j.Spec.Total()
		need = &api.Resources{CPUs: cpus, Memory: mem}
	}
	sj := sched.Job{Class: j.Spec.Cost.Class, Requires: j.Spec.Requires, Exclude: excluded, Pin: j.Pin}
	for _, name := range slices.Sorted(maps.Keys(views)) {
		m := views[name].sched
		if sj.May(&m) && m.Budget.CPUs*max(overcommit, 1) >= need.CPUs-1e-9 && m.Budget.Mem >= need.Memory {
			return name, nil
		}
	}
	return "", nil
}
